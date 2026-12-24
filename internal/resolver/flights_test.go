package resolver

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"vrcvh/internal/config"
	"vrcvh/internal/credentials"
	"vrcvh/internal/egress"
)

const (
	flightURL   = "https://example.test/watch?v=id&auth=a"
	flightReply = `{"id":"first","url":"https://cdn.test/video","http_headers":{"User-Agent":"original"},"fragments":[{"path":"segment"}]}`
)

type flightFixture struct {
	*Resolver
	route *egress.Route
	t     *testing.T
}

func newFlightFixture(t *testing.T) *flightFixture {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires a POSIX shell")
	}
	route, err := egress.New(egress.Profile{Name: "direct", Type: "direct"}, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(route.Close)
	dir := t.TempDir()
	tool := filepath.Join(dir, "extractor")
	// Snapshot the reply before signalling, so a replacement job can finish
	// with a different result while the first one is still blocked.
	script := "#!" + sh + `
set -eu
reply=$(cat ../reply)
printf x >> ../calls
if [ "${reply#*first}" != "$reply" ]; then
    while [ -f ../hold ]; do sleep 0.01; done
fi
printf '%s\n' "$reply"
`
	if err := os.WriteFile(tool, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	f := &flightFixture{New(config.Tools{YtDlp: tool}, dir), route, t}
	f.write("reply", flightReply)
	t.Cleanup(func() {
		if dirs, err := filepath.Glob(filepath.Join(dir, "extract-*")); err != nil || len(dirs) != 0 {
			t.Error("private extractor workspace not cleaned")
		}
	})
	t.Cleanup(f.Close)
	return f
}

func (f *flightFixture) write(name, data string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.temp, name), []byte(data), 0600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *flightFixture) calls() int64 {
	stat, err := os.Stat(filepath.Join(f.temp, "calls"))
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return stat.Size()
}

func (f *flightFixture) get(raw, exit string, sel credentials.Selection) Source {
	f.t.Helper()
	src, err := f.shared(f.t.Context(), raw, exit, f.route, sel)
	if err != nil {
		f.t.Fatal(err)
	}
	return src
}

func TestExtractionScopeAndIsolation(t *testing.T) {
	f := newFlightFixture(t)
	sel := credentials.Selection{Scope: "server", Profile: "p", Service: "video", Generation: 1, Cookies: []byte("a")}
	first := f.get(flightURL, "one", sel)
	first.Formats[0].Headers["User-Agent"][0] = "changed"
	first.Formats[0].Fragments[0].URL = "changed"
	first.Formats[0].URL = "changed"
	again := f.get(flightURL, "one", sel)
	got := again.Formats[0]
	if f.calls() != 1 || got.URL != "https://cdn.test/video" || got.Fragments[0].URL != "https://cdn.test/segment" || got.Headers.Get("User-Agent") != "original" {
		t.Fatal("result was not reused or mutations escaped to another caller")
	}
	f.get(flightURL+"b", "one", sel)
	f.get(flightURL, "two", sel)
	for _, change := range []func(*credentials.Selection){
		func(s *credentials.Selection) { s.Scope = "private" },
		func(s *credentials.Selection) { s.Profile = "q" },
		func(s *credentials.Selection) { s.Service = "other" },
		func(s *credentials.Selection) { s.Generation++ },
		func(s *credentials.Selection) { s.Cookies = []byte("b") },
	} {
		other := sel
		change(&other)
		f.get(flightURL, "one", other)
	}
	if f.calls() != 8 {
		t.Fatal("a result crossed authorization, URL or route boundaries")
	}
}

func TestExtractionRecovery(t *testing.T) {
	f := newFlightFixture(t)
	var sel credentials.Selection
	f.write("reply", "invalid")
	if _, err := f.shared(t.Context(), flightURL, "one", f.route, sel); err != upstream {
		t.Fatalf("unexpected command error: %v", err)
	}
	for _, reply := range []string{
		`{"is_live":true,"url":"https://cdn.test/live"}`,
		`{"url":"https://cdn.test/video?expire=1"}`,
		flightReply,
	} {
		f.write("reply", reply)
		f.get(flightURL, "one", sel)
	}
	f.Invalidate(flightURL, "one", sel)
	f.write("reply", `{"id":"fresh","url":"https://cdn.test/new"}`)
	if src := f.get(flightURL, "one", sel); src.VideoID != "fresh" || f.calls() != 5 {
		t.Fatal("failure, live, expired or invalidated metadata was reused")
	}
}

type flightResult struct {
	src Source
	err error
}

func (f *flightFixture) start(ctx context.Context, waiters int) <-chan flightResult {
	f.t.Helper()
	out := make(chan flightResult, 1)
	var sel credentials.Selection
	go func() {
		src, err := f.shared(ctx, flightURL, "one", f.route, sel)
		out <- flightResult{src, err}
	}()
	key := keyForExtraction(flightURL, "one", sel)
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		f.flights.mu.Lock()
		job := f.flights.entries[key]
		joined := job != nil && job.waiters == waiters
		f.flights.mu.Unlock()
		if joined && f.calls() > 0 {
			return out
		}
		time.Sleep(time.Millisecond)
	}
	f.t.Fatal("extractor did not start or waiter did not join")
	return nil
}

func (f *flightFixture) release() {
	if err := os.Remove(filepath.Join(f.temp, "hold")); err != nil {
		f.t.Fatal(err)
	}
}

func TestExtractionIndependentCancellation(t *testing.T) {
	f := newFlightFixture(t)
	f.write("hold", "")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	leader := f.start(ctx, 1)
	follower := f.start(t.Context(), 2)
	cancel()
	if err := (<-leader).err; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader: %v", err)
	}
	f.route.Close()
	short, stop := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer stop()
	if _, err := f.shared(short, flightURL, "one", f.route, credentials.Selection{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("short waiter: %v", err)
	}
	f.release()
	if got := <-follower; got.err != nil || got.src.VideoID != "first" || f.calls() != 1 {
		t.Fatalf("follower lost shared extraction: %v", got.err)
	}
}

func TestExtractionLastCancellation(t *testing.T) {
	f := newFlightFixture(t)
	f.write("hold", "")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	leader := f.start(ctx, 1)
	cancel()
	if err := (<-leader).err; !errors.Is(err, context.Canceled) {
		t.Fatalf("last waiter: %v", err)
	}
	if dirs, err := filepath.Glob(filepath.Join(f.temp, "extract-*")); err != nil || len(dirs) != 0 {
		t.Fatal("cancellation returned before cleanup")
	}
	f.release()
	if src := f.get(flightURL, "one", credentials.Selection{}); src.VideoID != "first" || f.calls() != 2 {
		t.Fatal("new request could not recover after cancellation")
	}
}

func TestExtractionClose(t *testing.T) {
	f := newFlightFixture(t)
	f.write("hold", "")
	first := f.start(t.Context(), 1)
	f.Invalidate(flightURL, "one", credentials.Selection{})
	f.Close()
	if err := (<-first).err; !errors.Is(err, context.Canceled) {
		t.Fatalf("close did not stop detached extractor: %v", err)
	}
	if _, err := f.shared(t.Context(), flightURL, "one", f.route, credentials.Selection{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("closed resolver started new work: %v", err)
	}
}

func TestExtractionInvalidateRunning(t *testing.T) {
	f := newFlightFixture(t)
	f.write("hold", "")
	first := f.start(t.Context(), 1)
	var sel credentials.Selection
	f.Invalidate(flightURL, "one", sel)
	f.write("reply", `{"id":"fresh","url":"https://cdn.test/new"}`)
	f.get(flightURL, "one", sel)
	f.release()
	if got := <-first; got.err != nil || got.src.VideoID != "first" {
		t.Fatal("invalidation disrupted the existing caller")
	}
	if src := f.get(flightURL, "one", sel); src.VideoID != "fresh" || f.calls() != 2 {
		t.Fatal("invalidated job replaced fresh result")
	}
}

func TestExtractionExpiryAndBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var p extractionPool
		for i := 0; i <= extractionLimit; i++ {
			key := extractionKey{generation: int64(i)}
			f := &extraction{done: make(chan struct{})}
			if !p.makeRoom() {
				t.Fatal("finished entries blocked admission")
			}
			p.entries[key] = f
			expiry := time.Now().Add(time.Hour)
			if i == extractionLimit {
				expiry = time.Now().Add(time.Second)
			}
			p.finish(key, f, Source{ExpiresAt: expiry}, nil)
		}
		count := func() int {
			p.mu.Lock()
			defer p.mu.Unlock()
			return len(p.entries)
		}
		if count() != extractionLimit {
			t.Fatal("cache exceeded capacity")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if count() != extractionLimit-1 {
			t.Fatal("signed link survived expiry")
		}
		time.Sleep(extractionTTL - time.Second)
		synctest.Wait()
		if count() != 0 {
			t.Fatal("idle cache retained expired metadata")
		}
	})
}

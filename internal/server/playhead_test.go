package server

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"vrcvh/internal/demand"
	"vrcvh/internal/virtualmp4"
)

const burstConfig = `[download]
connections_per_video=2
[bandwidth]
download='32Mbps'
[playback]
ahead='20s'`
const burstCount = 120

func burstTick(ctx context.Context, start time.Time, i int) error {
	d := time.Until(start.Add(time.Duration(i) * time.Second / burstCount))
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type burstResult struct {
	code int
	body []byte
	span string
	err  error
}

func burstFetch(ctx context.Context, client *http.Client, url, method, span string) burstResult {
	r, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return burstResult{err: err}
	}
	if span != "" {
		r.Header.Set("Range", span)
	}
	res, err := client.Do(r)
	if err != nil {
		return burstResult{err: err}
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	return burstResult{res.StatusCode, body, res.Header.Get("Content-Range"), err}
}

func burstURL(s *Server, player *httptest.Server, raw string) string {
	return player.URL + strings.TrimPrefix(raw, s.C.Server.PublicURL)
}

type burstWriter struct {
	http.ResponseWriter
	n int64
}

func (w *burstWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	w.n += int64(n)
	return n, err
}
func (w *burstWriter) Flush() { w.ResponseWriter.(http.Flusher).Flush() }

type burstMetrics struct {
	mu                           sync.Mutex
	active, peak, gets, canceled int
	bytes                        int64
	ranges                       map[string]int
	idle                         chan struct{}
}

func (m *burstMetrics) wrap(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		if m.active == 0 {
			m.idle = make(chan struct{})
		}
		m.active++
		m.peak = max(m.peak, m.active)
		if r.Method == "GET" {
			m.gets++
			if m.ranges == nil {
				m.ranges = make(map[string]int)
			}
			m.ranges[r.URL.Path+":"+r.Header.Get("Range")]++
		}
		m.mu.Unlock()
		out := &burstWriter{ResponseWriter: w}
		defer func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			m.bytes += out.n
			if r.Context().Err() != nil {
				m.canceled++
			}
			m.active--
			if m.active == 0 {
				close(m.idle)
			}
		}()
		next(out, r)
	})
}
func (m *burstMetrics) finish(t *testing.T, ctx context.Context) {
	t.Helper()
	m.mu.Lock()
	idle := m.idle
	m.mu.Unlock()
	select {
	case <-idle:
	case <-ctx.Done():
		t.Fatal("active origin requests", ctx.Err())
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active != 0 {
		t.Fatal("origin did not drain", m.active)
	}
	t.Logf("origin: GET=%d bytes=%d canceled=%d peak=%d distinct ranges=%d", m.gets, m.bytes, m.canceled, m.peak, len(m.ranges))
}
func checkBurstReleased(t *testing.T, s *Server) {
	t.Helper()
	s.pool.mu.Lock()
	tasks, sessions := len(s.pool.tasks), len(s.pool.sessions)
	s.pool.mu.Unlock()
	s.pool.sources.mu.Lock()
	tracks := len(s.pool.sources.tracks)
	s.pool.sources.mu.Unlock()
	if tasks+sessions+tracks != 0 || s.pool.temporary.Load() != 0 {
		t.Fatal("retained playback", tasks, sessions, tracks, s.pool.temporary.Load())
	}
	if entries, err := os.ReadDir(s.workDir()); err != nil || len(entries) != 0 {
		t.Fatal("work directory", entries, err)
	}
}
func checkBurstClosed(t *testing.T, s *Server) {
	t.Helper()
	checkBurstReleased(t, s)
	if q, err := s.queue.List(); err != nil || len(q) != 0 {
		t.Fatal("unexpected completion jobs", q, err)
	}
}

func TestPlaybackHTTPSeekBurst(t *testing.T) {
	t.Run("same", func(t *testing.T) { mp4Burst(t, true) })
	t.Run("far", func(t *testing.T) { mp4Burst(t, false) })
	files := fragmentedTracks(t, "12.375")
	for _, shared := range []bool{false, true} {
		t.Run(fmt.Sprintf("hls-shared=%t", shared), func(t *testing.T) { hlsBurst(t, files, shared) })
	}
	t.Run("policy", func(t *testing.T) { windowPolicy(t, files) })
}

type burstTrack []byte

func (b burstTrack) ReadAt(_ context.Context, p []byte, off int64) (int, error) {
	return bytes.NewReader(b).ReadAt(p, off)
}
func (b burstTrack) ReadIndex(ctx context.Context, p []byte, off int64) (int, error) {
	return b.ReadAt(ctx, p, off)
}

// Locate the payloads independently of the cache and the virtual mapper.
func burstExtents(t *testing.T, data []byte) [][2]int {
	t.Helper()
	var spans [][2]int
	for pos := 0; pos < len(data); {
		n := int(binary.BigEndian.Uint32(data[pos:]))
		if n < 8 || n > len(data)-pos {
			t.Fatal("invalid fixture box", pos, n)
		}
		if string(data[pos+4:pos+8]) == "mdat" {
			spans = append(spans, [2]int{pos + 8, pos + n})
		}
		pos += n
	}
	return spans
}

func hlsBurst(t *testing.T, files map[string][]byte, shared bool) {
	ctx, stop := context.WithTimeout(t.Context(), 12*time.Second)
	defer stop()
	const final = 14
	video := files["/video"]
	parts := burstExtents(t, video)
	input := func(name string) virtualmp4.Input {
		b := burstTrack(files[name])
		return virtualmp4.Input{Source: b, Size: int64(len(b))}
	}
	ref, err := virtualmp4.NewLazy(ctx, input("/video"), input("/audio"), 0)
	if err != nil || ref == nil {
		t.Fatal(err)
	}
	compare := func(i int, res burstResult) {
		t.Helper()
		w := httptest.NewRecorder()
		if err := ref.Serve(w, httptest.NewRequest("GET", "/", nil), fmt.Sprintf("%d.m4s", i)); err != nil || res.err != nil || res.code != 200 || !bytes.Equal(w.Body.Bytes(), res.body) {
			t.Fatalf("segment %d: %v %v status=%d bytes=%d want=%d", i, err, res.err, res.code, len(res.body), w.Body.Len())
		}
	}
	var metrics burstMetrics
	var settling atomic.Bool
	var oldCalls, nextCalls, unexpected, suffixes atomic.Int32
	var oldBytes, nextBytes atomic.Int64
	oldStart, oldCancel, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	jump := make(chan struct{}, 1)
	nextStart := make(chan time.Time, 1)
	handler := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/watch" {
			w.Header().Set("Content-Type", "text/html")
			return
		}
		data := files[r.URL.Path]
		w.Header().Set("ETag", `"stable"`)
		serve := func() { http.ServeContent(w, r, "movie.mp4", time.Time{}, bytes.NewReader(data)) }
		if r.URL.Path != "/video" {
			serve()
			return
		}
		var lo, hi int
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &lo, &hi); err != nil {
			t.Error(err)
			return
		}
		span := [2]int{lo, hi + 1}
		switch {
		case span == parts[1]:
			if oldCalls.Add(1) != 1 {
				w.WriteHeader(400)
				return
			}
			close(oldStart)
			select {
			case <-release:
				serve()
				n := w.(*burstWriter).n
				oldBytes.Add(int64(n))
			case <-r.Context().Done():
				close(oldCancel)
			case <-ctx.Done():
			}
		case span == parts[final+1]:
			if nextCalls.Add(1) == 1 {
				nextStart <- time.Now()
			}
			serve()
			n := w.(*burstWriter).n
			nextBytes.Add(int64(n))
		case hi+1 == len(data):
			// Aligned video GET. Never send the following GOP: only
			// speculative ranges may fetch either measured window.
			end := parts[0][1]
			if lo != 0 {
				suffixes.Add(1)
				select {
				case jump <- struct{}{}:
				default:
				}
				if !settling.Load() {
					select {
					case <-r.Context().Done():
					case <-ctx.Done():
					}
					return
				}
				end = parts[final][1]
			}
			if lo >= end {
				t.Errorf("unexpected aligned range %d-%d", lo, hi)
				return
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", lo, hi, len(data)))
			w.Header().Set("Content-Length", fmt.Sprint(len(data)-lo))
			w.WriteHeader(206)
			w.Write(data[lo:end])
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-ctx.Done():
			}
		default:
			if hi-lo+1 > 4096 {
				unexpected.Add(1)
			}
			serve()
		}
	}
	s, token := fixtureServer(t, metrics.wrap(handler), temporaryCache, burstConfig)
	hostedFormats(t, s, splitHigh)
	// Client cancellation can return before the server admits or retires
	// the request. Observe both edges before waiting on a transfer's readers.
	entered, returned := make(chan struct{}, burstCount+2), make(chan struct{}, burstCount+2)
	player := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		s.Mux.ServeHTTP(w, r)
		returned <- struct{}{}
	}))
	defer player.Close()
	defer stop()
	client := player.Client()
	a := resolveFixture(t, s, token, watchURL)
	ss := s.pool.sessions[a.SessionID]
	segments := lazySegments(t, s, a.PlaybackURL)
	for i, url := range segments {
		segments[i] = burstURL(s, player, url)
	}
	var sibling, siblingID string
	if shared {
		b := resolveFixture(t, s, token, watchURL)
		siblingID = b.SessionID
		sibling = burstURL(s, player, lazySegments(t, s, b.PlaybackURL)[1])
		if s.pool.sessions[b.SessionID].task != ss.task {
			t.Fatal("not a shared layout")
		}
	}
	wait := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	compare(0, burstFetch(ctx, client, segments[0], "GET", ""))
	wait(entered)
	wait(returned)
	wait(oldStart)
	other := make(chan burstResult, 1)
	if shared {
		viewer := s.pool.sessions[siblingID]
		go func() { other <- burstFetch(ctx, client, sibling, "GET", "") }()
		wait(entered)
		for {
			viewer.head.mu.Lock()
			joined := viewer.head.current != nil
			viewer.head.mu.Unlock()
			if joined {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(time.Millisecond):
			}
		}
	}
	start := time.Now()
	results := make(chan burstResult, burstCount)
	var previous context.CancelFunc
	for i := range burstCount - 1 {
		if err := burstTick(ctx, start, i); err != nil {
			t.Fatal(err)
		}
		if previous != nil {
			previous()
		}
		req, cancel := context.WithCancel(ctx)
		previous = cancel
		go func() { results <- burstFetch(req, client, segments[5+4*(i%2)], "GET", "") }()
		wait(entered)
		if i == 0 {
			wait(jump)
			if shared {
				close(release)
				compare(1, <-other)
				wait(returned)
				privateRequest(t, s, token, "DELETE", "/sessions/"+siblingID, nil, 204)
			} else {
				wait(oldCancel)
			}
		}
	}
	previous()
	for range burstCount - 1 {
		if res := <-results; res.err == nil {
			t.Fatal("obsolete response completed", res.code)
		}
		wait(returned)
	}
	if err := burstTick(ctx, start, burstCount-1); err != nil {
		t.Fatal(err)
	}
	settling.Store(true)
	sent := time.Now()
	compare(final, burstFetch(ctx, client, segments[final], "GET", ""))
	wait(returned)
	ss.task.readers.Wait()
	var quiet time.Duration
	select {
	case at := <-nextStart:
		quiet = at.Sub(sent)
	default:
		t.Fatal("missing settled preview")
	}
	want := int64(0)
	if shared {
		want = int64(parts[1][1] - parts[1][0])
	}
	if oldCalls.Load() != 1 || oldBytes.Load() != want || nextCalls.Load() != 1 || nextBytes.Load() != int64(parts[final+1][1]-parts[final+1][0]) || unexpected.Load() != 0 || quiet < seekQuiet {
		t.Fatal("wrong preview traffic", oldCalls.Load(), oldBytes.Load(), nextCalls.Load(), nextBytes.Load(), unexpected.Load(), quiet)
	}
	t.Logf("%d scheduled GETs in %v; suffixes=%d old=%d next=%d settled after %v", burstCount, sent.Sub(start), suffixes.Load(), oldBytes.Load(), nextBytes.Load(), quiet)
	privateRequest(t, s, token, "DELETE", "/sessions/"+a.SessionID, nil, 204)
	metrics.finish(t, ctx)
	checkBurstClosed(t, s)
}

func TestViewerPositions(t *testing.T) {
	tr := &transfer{name: "media.mp4"}
	tr.v.Size = 64 << 20
	a, b := &session{task: tr}, &session{task: tr}
	at := func(ss *session, method, value string) *position {
		r := httptest.NewRequest(method, "/stream/opaque/media.mp4", nil)
		r.SetPathValue("name", tr.name)
		r.Header.Set("Range", value)
		return ss.position(r)
	}
	full := at(a, "GET", "")
	if !full.urgent {
		t.Fatal("first read not urgent")
	}
	full.delivered.Store(4 << 20)
	if at(a, "HEAD", "bytes=33554432-") != nil || at(a, "GET", "bytes=-32") != nil || at(a, "GET", "bytes=67108864-") != nil {
		t.Fatal("probe moved playhead")
	}
	if at(a, "GET", "bytes=4194304-6291455").urgent || at(a, "GET", "bytes=6291456-7340031").urgent {
		t.Fatal("sequential ranges classified as jumps")
	}
	if !at(a, "GET", "bytes=33554432-").urgent || at(a, "GET", "bytes=33554432-").urgent || !at(b, "GET", "bytes=33554432-").urgent {
		t.Fatal("jump classification leaked between readers")
	}
	full.delivered.Store(20 << 20)
	if !at(a, "GET", "bytes=20971520-").urgent {
		t.Fatal("old GET moved the new target")
	}
}

func TestViewerSeekBurst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := &transfer{}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		a, b := &session{task: tr, ctx: ctx}, &session{task: tr, ctx: ctx}
		results := make(chan int64, 128)
		request := func(ss *session, i int64) *position {
			pos := ss.head.move(i, i+1, true)
			ss.schedule(pos, func(ctx context.Context) {
				if !demand.Speculative(ctx) || demand.Urgent(ctx) {
					t.Error("wrong priority")
				}
				results <- i
			})
			return pos
		}
		request(b, 2)
		first := request(a, 0)
		for i := int64(1); i <= 120; i++ {
			time.Sleep(time.Second / 120)
			request(a, 3*i)
		}
		a.schedule(first, func(context.Context) { t.Error("old handler replaced current target") })
		synctest.Wait()
		if len(results) != 1 || <-results != 2 {
			t.Fatal("burst speculated early or starved other session")
		}
		time.Sleep(seekQuiet)
		synctest.Wait()
		if len(results) != 1 || <-results != 360 {
			t.Fatal("wrong settled target")
		}
		pos := request(a, 361)
		if !pos.sequential || pos.urgent {
			t.Fatal("adjacent segment classified as seek")
		}
		cancel()
		tr.readers.Wait()
		if len(results) != 0 {
			t.Fatal("closed session prefetched")
		}
	})
}

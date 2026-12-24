package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"vrcvh/internal/cache"
)

func mp4Burst(t *testing.T, identical bool) {
	const (
		size  = 32 << 20
		block = 4 << 20
		chunk = 32 << 10
		seek  = 4096
		tag   = `"burst"`
	)
	// Include the high offset bits: even aligned blocks must differ.
	payload := func(off int64, n int) []byte {
		p := make([]byte, n)
		for i := range p {
			p[i] = byte(uint32(off+int64(i)) * 2654435761 >> 24)
		}
		return p
	}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	type request struct {
		start     int64
		send      chan struct{}
		cancelled chan struct{}
	}
	requests := make(chan request, burstCount+2)
	var m burstMetrics
	origin := m.wrap(func(w http.ResponseWriter, r *http.Request) {
		span, status := cache.Selection(r.Header.Get("Range"), size)
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("ETag", tag)
		w.Header().Set("Content-Length", strconv.FormatInt(span.End-span.Start, 10))
		if status == 206 {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", span.Start, span.End-1, size))
		}
		w.WriteHeader(status)
		if r.Method == http.MethodHead {
			return
		}
		if span.Start == 0 && span.End == 4096 { // resolver probe
			w.Write(payload(0, 4096))
			return
		}
		if status != 206 || span.End-span.Start != block || r.Header.Get("If-Range") != tag {
			t.Errorf("unexpected origin request: %v", r.Header)
			return
		}
		w.(http.Flusher).Flush()
		q := request{span.Start, make(chan struct{}), make(chan struct{})}
		select {
		case requests <- q:
		case <-ctx.Done():
			return
		}
		// Serve only explicitly released chunks. Even a successful 4 KiB
		// seek must stop the rest of the 4 MiB download on disconnect.
		for off := span.Start; off < span.End; off += chunk {
			select {
			case <-ctx.Done():
				return
			case <-r.Context().Done():
				close(q.cancelled)
				return
			case <-q.send:
				if _, err := w.Write(payload(off, chunk)); err != nil {
					return
				}
				w.(http.Flusher).Flush()
			}
		}
	})
	// Wait for accounting to retire the cancelled handler too, so a
	// replacement GET cannot inflate the observed peak during teardown.
	retired := make(chan struct{}, burstCount+2)
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin.ServeHTTP(w, r)
		if r.Header.Get("If-Range") == tag {
			retired <- struct{}{}
		}
	}), temporaryCache, burstConfig)
	player := httptest.NewServer(s.Mux)
	defer player.Close()
	defer cancel() // unblock clients before closing the listener on failure
	client := player.Client()
	const raw = "http://media.example.org/clip.mp4"
	a := resolveFixture(t, s, token, raw)
	url := burstURL(s, player, a.PlaybackURL)
	next := func(start int64) request {
		t.Helper()
		select {
		case q := <-requests:
			if q.start != start {
				t.Fatalf("origin GET at %d, want %d", q.start, start)
			}
			return q
		case <-ctx.Done():
			t.Fatalf("waiting for origin GET at %d: %v", start, ctx.Err())
			return request{}
		}
	}
	send := func(q request) {
		t.Helper()
		select {
		case q.send <- struct{}{}:
		case <-q.cancelled:
			t.Fatalf("origin GET at %d lost its readers", q.start)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	stopped := func(q request) {
		t.Helper()
		select {
		case <-q.cancelled:
		case <-ctx.Done():
			t.Fatalf("origin GET at %d not cancelled", q.start)
		}
		select {
		case <-retired:
		case <-ctx.Done():
			t.Fatalf("origin GET at %d did not return", q.start)
		}
	}
	fetch := func(url string, off int64, n int) (context.CancelFunc, <-chan burstResult) {
		child, stop := context.WithCancel(ctx)
		result := make(chan burstResult, 1)
		go func() {
			span := fmt.Sprintf("bytes=%d-%d", off, off+int64(n)-1)
			result <- burstFetch(child, client, url, "GET", span)
			stop()
		}()
		return stop, result
	}
	check := func(r burstResult, off int64, n int) {
		t.Helper()
		want := fmt.Sprintf("bytes %d-%d/%d", off, off+int64(n)-1, size)
		if r.err != nil || r.code != 206 || r.span != want || !bytes.Equal(r.body, payload(off, n)) {
			t.Fatalf("want %s, got %d %q (%d bytes): %v", want, r.code, r.span, len(r.body), r.err)
		}
	}
	abort := func(stop context.CancelFunc, result <-chan burstResult) {
		t.Helper()
		stop()
		if r := <-result; !errors.Is(r.err, context.Canceled) || len(r.body) != 0 {
			t.Fatalf("cancelled reader: %d (%d bytes), %v", r.code, len(r.body), r.err)
		}
	}
	// Observe the server side, not just clients queued in the transport.
	waitReader := func(id string, readers int, delivered int64) {
		t.Helper()
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			s.pool.mu.Lock()
			ss := s.pool.sessions[id]
			n := ss.readers
			s.pool.mu.Unlock()
			ss.head.mu.Lock()
			pos := ss.head.current
			ss.head.mu.Unlock()
			if n == readers && pos != nil && pos.delivered.Load() >= delivered {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("waiting for %d readers and %d delivered bytes; active=%d", readers, delivered, n)
			case <-tick.C:
			}
		}
	}
	if identical {
		const off = 3*block + 1337
		start := time.Now()
		stop, leader := fetch(url, off, seek)
		q := next(3 * block)
		var followers [burstCount - 1]<-chan burstResult
		for i := range followers {
			if err := burstTick(ctx, start, i+1); err != nil {
				t.Fatal(err)
			}
			_, followers[i] = fetch(url, off, seek)
		}
		waitReader(a.SessionID, burstCount, 0)
		abort(stop, leader)
		waitReader(a.SessionID, burstCount-1, 0)
		send(q)
		for _, result := range followers {
			check(<-result, off, seek)
		}
		stopped(q)
	} else {
		b := resolveFixture(t, s, token, raw)
		s.pool.mu.Lock()
		shared := a.SessionID != b.SessionID && s.pool.sessions[a.SessionID].task == s.pool.sessions[b.SessionID].task
		s.pool.mu.Unlock()
		if !shared {
			t.Fatal("expected two tickets for one transfer")
		}
		_, sequential := fetch(burstURL(s, player, b.PlaybackURL), block, 3*chunk)
		viewer := next(block)
		send(viewer)
		waitReader(b.SessionID, 1, chunk)
		start := time.Now()
		for i := range burstCount {
			if err := burstTick(ctx, start, i); err != nil {
				t.Fatal(err)
			}
			base := int64(2+5*(i%2)) * block
			off := base + int64(1337+i)
			stop, result := fetch(url, off, seek)
			q := next(base)
			if i == burstCount/2 {
				send(viewer)
				waitReader(b.SessionID, 1, 2*chunk)
			}
			if i == burstCount-1 {
				send(q)
				check(<-result, off, seek)
			} else {
				abort(stop, result)
			}
			stopped(q)
		}
		send(viewer)
		check(<-sequential, block, 3*chunk)
		stopped(viewer)
		privateRequest(t, s, token, "DELETE", "/sessions/"+b.SessionID, nil, 204)
	}
	privateRequest(t, s, token, "DELETE", "/sessions/"+a.SessionID, nil, 204)
	checkBurstClosed(t, s)
	m.finish(t, ctx)
	if len(requests) != 0 {
		t.Fatalf("%d extra origin GETs", len(requests))
	}
	if identical && m.peak != 1 || !identical && m.peak != 2 {
		t.Fatalf("unexpected peak origin concurrency: %d", m.peak)
	}
}

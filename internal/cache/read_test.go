package cache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"vrcvh/internal/bandwidth"
	"vrcvh/internal/demand"
	"vrcvh/internal/settings"
)

type pipeOrigin func(*http.Request) (*http.Response, error)

func (p pipeOrigin) RoundTrip(r *http.Request) (*http.Response, error) { return p(r) }

func TestReadPromotion(t *testing.T) {
	for _, mode := range []string{"handoff", "prefetch", "index", "background", "promoted200"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				values, err := settings.New(map[string]any{})
				if err != nil {
					t.Fatal(err)
				}
				m := bandwidth.New(values)
				defer m.Close()
				pr, pw := io.Pipe()
				var calls atomic.Int32
				client := &http.Client{Transport: pipeOrigin(func(r *http.Request) (*http.Response, error) {
					if calls.Add(1) == 1 && mode == "promoted200" {
						return &http.Response{StatusCode: 200, Body: http.NoBody, ContentLength: 4, Header: http.Header{"Etag": {validator}}}, nil
					}
					return &http.Response{StatusCode: 206, Body: pr, ContentLength: 4, Header: http.Header{"Content-Range": {"bytes 0-3/4"}, "Etag": {validator}}}, nil
				})}
				flow := func(ctx context.Context) bandwidth.Flow {
					return bandwidth.Flow{Stream: "a", Background: demand.Speculative(ctx)}
				}
				f := openFile(t, Options{URL: "http://localhost", Client: client, Dir: t.TempDir(), Size: 4, Seekable: true, ETag: validator,
					Acquire: func(ctx context.Context, _ bool) (func(), error) { return m.Acquire(ctx, flow(ctx)) },
					Wait:    func(ctx context.Context, n int, _ bool) error { return m.Wait(ctx, flow(ctx), n) },
				})
				defer f.Close()
				var p [4]byte
				result := make(chan error, 1)
				if mode == "handoff" {
					go func() { _, err := f.ReadAt(t.Context(), p[:2], 0); result <- err }()
					pw.Write([]byte("ab"))
					if err := <-result; err != nil || string(p[:2]) != "ab" {
						t.Fatal(err, p)
					}
					m.Pause(true)
					pw.Write([]byte("cd"))
					pw.Close()
					synctest.Wait()
					if m.Stats().DownloadBytes != 2 {
						t.Fatal("background bypassed pause")
					}
					if _, err := f.ReadAt(t.Context(), p[2:], 2); err != nil {
						t.Fatal(err)
					}
				} else {
					m.Pause(true)
					go func() {
						if mode == "index" {
							_, err := f.ReadIndex(demand.With(t.Context(), false, true), make([]byte, 4), 0)
							result <- err
							return
						}
						result <- f.Prefetch(t.Context(), 0, 4)
					}()
					synctest.Wait()
					if calls.Load() != 0 {
						t.Fatal("paused acquire passed")
					}
					if mode == "background" {
						m.Pause(false)
					}
					go func() { pw.Write([]byte("abcd")); pw.Close() }()
					if mode == "background" {
						if err := <-result; err != nil {
							t.Fatal(err)
						}
					}
					read := f.ReadAt
					if mode == "index" {
						read = f.ReadIndex
					}
					if _, err := read(t.Context(), p[:], 0); err != nil {
						t.Fatal(err)
					}
					if mode == "promoted200" {
						if err := <-result; err != upstream || f.Failed() {
							t.Fatal("preview rejection poisoned playback", err)
						}
					} else if mode != "background" {
						if err := <-result; err != nil {
							t.Fatal(err)
						}
					}
				}
				want := int32(1)
				if mode == "promoted200" {
					want++ // one aligned, mandatory GET after the preview miss
				}
				if string(p[:]) != "abcd" || calls.Load() != want || m.Stats().DownloadBytes != 4 {
					t.Fatal(p, calls.Load(), m.Stats())
				}
			})
		})
	}
}
func TestReadIndexAndCachedPayload(t *testing.T) {
	data := make([]byte, blockSize+4)
	copy(data[blockSize-4:], "headtail")
	for _, chunks := range []bool{false, true} {
		t.Run(fmt.Sprintf("chunks=%t", chunks), func(t *testing.T) {
			var calls, active, charged atomic.Int64
			o := origin(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Accept-Encoding") != "identity" || r.Header.Get("If-Range") != validator {
					t.Error("missing identity encoding or validator")
				}
				if calls.Add(1) == 1 && r.Header.Get("Range") != "bytes=4194302-4194305" {
					t.Error("overfetched index", r.Header.Get("Range"))
				}
				w.Header().Set("ETag", validator)
				http.ServeContent(w, r, "media.mp4", time.Time{}, bytes.NewReader(data))
			}, int64(len(data)))
			o.Acquire = func(ctx context.Context, seek bool) (func(), error) {
				if seek {
					t.Error("ordinary read treated as seek")
				}
				active.Add(1)
				return func() { active.Add(-1) }, nil
			}
			o.Wait = func(ctx context.Context, n int, seek bool) error {
				if seek || active.Load() == 0 {
					t.Error("missing bandwidth admission")
				}
				charged.Add(int64(n))
				return nil
			}
			f := openFile(t, o)
			f.chunks = chunks
			var buf [9]byte
			if n, err := f.ReadIndex(t.Context(), buf[:4], blockSize-2); n != 4 || err != nil || string(buf[:4]) != "adta" {
				t.Fatal(n, err, buf)
			}
			if done, _ := f.Progress(); done != 0 || charged.Load() != 4 || active.Load() != 0 {
				t.Fatal("index published or mischarged", done, charged.Load(), active.Load())
			}
			if n, err := f.ReadAt(t.Context(), buf[:], blockSize-4); n != 8 || err != io.EOF || string(buf[:8]) != "headtail" {
				t.Fatal(n, err, buf)
			}
			if n, err := f.ReadAt(t.Context(), buf[:4], blockSize-2); n != 4 || err != nil || string(buf[:4]) != "adta" {
				t.Fatal(n, err, buf)
			}
			if !f.Ready() || calls.Load() != 3 || charged.Load() != o.Size+4 {
				t.Fatal("payload not shared", calls.Load(), charged.Load())
			}
		})
	}
}

func TestReadIndexInvalidResponse(t *testing.T) {
	for _, reason := range []string{"ignored", "offset", "total", "duplicate", "encoding", "etag", "missing", "length", "truncated", "oversized"} {
		t.Run(reason, func(t *testing.T) {
			o := origin(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("ETag", validator)
				if reason == "ignored" {
					w.WriteHeader(200)
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					return
				}
				w.Header().Set("Content-Range", "bytes 1-2/4")
				body := "bc"
				switch reason {
				case "offset":
					w.Header().Set("Content-Range", "bytes 2-3/4")
				case "total":
					w.Header().Set("Content-Range", "bytes 1-2/5")
				case "duplicate":
					w.Header().Add("Content-Range", "bytes 2-3/4")
				case "encoding":
					w.Header().Set("Content-Encoding", "gzip")
				case "etag":
					w.Header().Set("ETag", `"other"`)
				case "missing":
					w.Header().Del("ETag")
				case "length":
					w.Header().Set("Content-Length", "3")
				case "truncated":
					body = "b"
				case "oversized":
					body = "bcd"
				}
				w.WriteHeader(206)
				w.(http.Flusher).Flush()
				io.WriteString(w, body)
			}, 4)
			f := openFile(t, o)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			if n, err := f.ReadIndex(ctx, make([]byte, 2), 1); n != 0 || err == nil || ctx.Err() != nil {
				t.Fatal("invalid index accepted or awaited", n, err)
			}
		})
	}
}

func TestIndexPinsPayload(t *testing.T) {
	for _, downgrade := range []bool{true, false} {
		t.Run(fmt.Sprintf("downgrade=%t", downgrade), func(t *testing.T) {
			o := origin(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("ETag", validator)
				if r.Header.Get("Range") == "bytes=1-2" {
					w.Header().Set("Content-Range", "bytes 1-2/4")
					w.WriteHeader(206)
					io.WriteString(w, "bc")
					return
				}
				if r.Header.Get("If-Range") != validator {
					t.Error("index ETag was not pinned")
				}
				if !downgrade {
					w.Header().Set("ETag", `"other"`)
					w.Header().Set("Content-Range", "bytes 0-3/4")
					w.WriteHeader(206)
				}
				io.WriteString(w, "abcd")
			}, 4)
			o.ETag = ""
			f := openFile(t, o)
			if _, err := f.ReadIndex(t.Context(), make([]byte, 2), 1); err != nil {
				t.Fatal(err)
			}
			if _, err := f.ReadAt(t.Context(), make([]byte, 4), 0); !errors.Is(err, changed) || !f.Failed() {
				t.Fatal("payload changed after indexing", err)
			}
		})
	}
}

func TestReadCancelAndClose(t *testing.T) {
	for _, index := range []bool{true, false} {
		for _, closeFile := range []bool{true, false} {
			t.Run(fmt.Sprintf("index=%t/close=%t", index, closeFile), func(t *testing.T) {
				started, gate := make(chan struct{}), make(chan struct{})
				stopped := make(chan struct{})
				var attempts atomic.Int32
				o := origin(t, func(w http.ResponseWriter, r *http.Request) {
					if attempts.Add(1) == 1 {
						close(started)
						<-r.Context().Done()
						close(stopped)
						return
					}
					select {
					case <-r.Context().Done():
						return
					case <-gate:
					}
					w.Header().Set("ETag", validator)
					w.Header().Set("Content-Range", "bytes 0-3/4")
					w.WriteHeader(206)
					io.WriteString(w, "data")
				}, 4)
				f := openFile(t, o)
				read := f.ReadAt
				if index {
					read = f.ReadIndex
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				result := make(chan error, 1)
				go func() {
					_, err := read(ctx, make([]byte, 4), 0)
					result <- err
				}()
				select {
				case <-started:
				case <-time.After(2 * time.Second):
					t.Fatal("no request")
				}
				if closeFile {
					if err := f.Close(); err != nil {
						t.Fatal(err)
					}
					if _, err := read(ctx, make([]byte, 1), 0); !errors.Is(err, os.ErrClosed) {
						t.Fatal("accepted reader after close", err)
					}
				} else {
					cancel()
				}
				select {
				case err := <-result:
					if !errors.Is(err, context.Canceled) {
						t.Fatal(err)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("reader blocked")
				}
				select {
				case <-stopped:
				case <-time.After(2 * time.Second):
					t.Fatal("abandoned request still running")
				}
				close(gate)
				if !closeFile && !index {
					if err := f.Complete(t.Context()); err != nil || !f.Ready() || attempts.Load() != 2 {
						t.Fatal("failed to restart abandoned download", err)
					}
				}
			})
		}
	}
}

func TestSharedSeekLeaderLeaves(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var calls atomic.Int32
	first, rest := make(chan struct{}), make(chan struct{})
	o := origin(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) != 1 {
			t.Error("duplicate request for shared range")
			w.WriteHeader(500)
			return
		}
		w.Header().Set("ETag", validator)
		w.Header().Set("Content-Range", "bytes 0-3/4")
		w.WriteHeader(206)
		io.WriteString(w, "a")
		w.(http.Flusher).Flush()
		close(first)
		select {
		case <-rest:
			io.WriteString(w, "bcd")
		case <-r.Context().Done():
		}
	}, 4)
	var charged atomic.Int64
	o.Wait = func(ctx context.Context, n int, seek bool) error {
		if seek != (charged.Add(int64(n)) == int64(n)) || demand.Speculative(ctx) {
			t.Error("seek boost did not end after first payload")
		}
		return nil
	}
	f := openFile(t, o)
	leader, stop := context.WithCancel(demand.With(ctx, true, false))
	defer stop()
	left := make(chan error, 1)
	go func() {
		_, err := f.ReadAt(leader, make([]byte, 4), 0)
		left <- err
	}()
	select {
	case <-first:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	player := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := f.Serve(w, r, "video/mp4"); err != nil {
			t.Error(err)
		}
	}))
	defer player.Close()
	req, err := http.NewRequestWithContext(ctx, "GET", player.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=0-3")
	resp, err := player.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	stop()
	if err := <-left; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	close(rest)
	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != "abcd" || charged.Load() != 4 {
		t.Fatal("follower lost shared bytes", body, err)
	}
}

func TestReadAtHandoffAndRestart(t *testing.T) {
	for _, mode := range []string{"suffix", "replay", "changed"} {
		t.Run(mode, func(t *testing.T) {
			var calls, reserved atomic.Int64
			stopped := make(chan struct{})
			o := origin(t, func(w http.ResponseWriter, r *http.Request) {
				if mode == "suffix" {
					w.Header().Set("ETag", validator)
				}
				if calls.Add(1) == 1 {
					w.Header().Set("Content-Range", "bytes 0-3/4")
					w.WriteHeader(206)
					io.WriteString(w, "ab")
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					close(stopped)
					return
				}
				data := "abcd"
				if mode == "changed" {
					data = "xyzw"
				}
				if mode == "suffix" && (r.Header.Get("Range") != "bytes=2-3" || r.Header.Get("If-Range") != validator) {
					t.Error("missing validated suffix request")
				}
				http.ServeContent(w, r, "media.mp4", time.Time{}, bytes.NewReader([]byte(data)))
			}, 4)
			if mode != "suffix" {
				o.ETag = ""
			}
			o.Reserve = func(n int64) error { reserved.Add(n); return nil }
			o.Acquire = func(ctx context.Context, seek bool) (func(), error) {
				if seek || demand.Speculative(ctx) != (calls.Load() == 0) {
					t.Error("incorrect prefetch admission")
				}
				return func() {}, nil
			}
			f := openFile(t, o)
			f.chunks = true
			ctx, cancel := context.WithCancel(demand.With(t.Context(), false, true))
			defer cancel()
			var buf [4]byte
			for i := range 2 {
				if _, err := f.ReadAt(ctx, buf[i:i+1], int64(i)); err != nil {
					t.Fatal(err)
				}
			}
			cancel()
			select {
			case <-stopped:
			case <-time.After(2 * time.Second):
				t.Fatal("abandoned producer retained")
			}
			_, err := f.ReadAt(t.Context(), buf[:], 0)
			if mode == "changed" {
				if !errors.Is(err, changed) || f.Ready() {
					t.Fatal("mixed different representations", err)
				}
			} else if err != nil || string(buf[:]) != "abcd" || !f.Ready() || reserved.Load() != 4 || calls.Load() != 2 {
				t.Fatal(buf, err, reserved.Load(), calls.Load())
			}
		})
	}
}

func TestSeekBurstBoundsProducers(t *testing.T) {
	const events = 24
	const size = events*blockSize + 1
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	var active, peak, calls atomic.Int32
	full := make(chan struct{})
	o := origin(t, func(w http.ResponseWriter, r *http.Request) {
		window, status := Selection(r.Header.Get("Range"), size)
		if status != 206 {
			t.Errorf("bad range %q", r.Header.Get("Range"))
			w.WriteHeader(400)
			return
		}
		w.Header().Set("ETag", validator)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", window.Start, window.End-1, size))
		w.WriteHeader(206)
		w.(http.Flusher).Flush()
		if window.Start == events*blockSize {
			io.WriteString(w, "z")
			return
		}
		if calls.Add(1) == maxProducers {
			close(full)
		}
		<-r.Context().Done()
	}, size)
	o.Acquire = func(ctx context.Context, seek bool) (func(), error) {
		n := active.Add(1)
		for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
		}
		return func() { active.Add(-1) }, nil
	}
	f := openFile(t, o)
	burst, stop := context.WithCancel(ctx)
	defer stop()
	tick := time.NewTicker(time.Second / 120)
	defer tick.Stop()
	var wg sync.WaitGroup
	for i := range events {
		<-tick.C
		wg.Go(func() {
			if _, err := f.ReadAt(demand.With(burst, true, false), make([]byte, 1), int64(i)*blockSize); !errors.Is(err, context.Canceled) {
				t.Errorf("offset %d: %v", i, err)
			}
		})
	}
	select {
	case <-full:
	case <-ctx.Done():
		t.Fatal("independent seeks did not run concurrently")
	}
	stop()
	wg.Wait()
	var last [1]byte
	if _, err := f.ReadAt(demand.With(ctx, true, false), last[:], events*blockSize); err != nil || last[0] != 'z' {
		t.Fatal("final target lost", last, err)
	}
	if err := f.Close(); err != nil || active.Load() != 0 || peak.Load() != maxProducers || calls.Load() != maxProducers {
		t.Fatal("unbounded or leaked producers", err, active.Load(), peak.Load(), calls.Load())
	}
}

func TestConcurrentIndexRefresh(t *testing.T) {
	var refresh, denied atomic.Int32
	both := make(chan struct{})
	o := origin(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/fresh" || r.Header.Get("X-Test") != "fresh" {
			if denied.Add(1) == 2 {
				close(both)
			}
			select {
			case <-both:
			case <-r.Context().Done():
				return
			}
			w.WriteHeader(403)
			return
		}
		w.Header().Set("ETag", validator)
		http.ServeContent(w, r, "media.mp4", time.Time{}, bytes.NewReader([]byte("data")))
	}, 4)
	o.Refresh = func(ctx context.Context) (string, http.Header, string, error) {
		refresh.Add(1)
		return o.URL + "/fresh", http.Header{"X-Test": {"fresh"}}, validator, nil
	}
	f := openFile(t, o)
	var wg sync.WaitGroup
	for _, off := range []int64{0, 2} {
		wg.Go(func() {
			var p [2]byte
			if _, err := f.ReadIndex(t.Context(), p[:], off); err != nil || string(p[:]) != "data"[off:off+2] {
				t.Error(p, err)
			}
		})
	}
	wg.Wait()
	if err := f.Complete(t.Context()); err != nil || refresh.Load() != 1 || denied.Load() != 2 {
		t.Fatal("refresh not shared with payload", err, refresh.Load(), denied.Load())
	}
}

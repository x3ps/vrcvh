package cache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"vrcvh/internal/api"
	"vrcvh/internal/demand"
)

func TestRetryPartialGET(t *testing.T) {
	for _, mode := range []string{"index", "payload", "changed", "unvalidated", "private"} {
		t.Run(mode, func(t *testing.T) {
			var calls, charged, reserved, commits atomic.Int64
			validated := mode != "unvalidated" && mode != "private"
			o := origin(t, func(w http.ResponseWriter, r *http.Request) {
				if validated {
					w.Header().Set("ETag", validator)
				}
				switch calls.Add(1) {
				case 1:
					w.Header().Set("Content-Range", "bytes 0-3/4")
					w.Header().Set("Content-Length", "4")
					w.WriteHeader(206)
					io.WriteString(w, "ab")
				case 2:
					if mode == "private" {
						if r.Header.Get("Range") != "bytes=0-3" {
							t.Error("unvalidated index was spliced")
						}
						w.Header().Set("Content-Range", "bytes 0-3/4")
						w.WriteHeader(206)
						io.WriteString(w, "wxyz")
						return
					}
					if r.Header.Get("If-Range") != validator || r.Header.Get("Range") != "bytes=2-3" {
						t.Error("missing validated resume")
					}
					if mode == "changed" {
						w.Header().Set("ETag", `"other"`)
					}
					w.Header().Set("Content-Range", "bytes 2-3/4")
					w.WriteHeader(206)
					io.WriteString(w, "cd")
				default:
					t.Error("unexpected retry")
					w.WriteHeader(400)
				}
			}, 4)
			if !validated {
				o.ETag = ""
			}
			o.Wait = func(_ context.Context, n int, _ bool) error { charged.Add(int64(n)); return nil }
			o.Reserve = func(n int64) error { reserved.Add(n); return nil }
			o.Commit = func(r Range) error {
				if r != (Range{0, 4}) {
					t.Errorf("committed suffix only: %v", r)
				}
				commits.Add(1)
				return nil
			}
			f := openFile(t, o)
			f.chunks = true
			var buf [4]byte
			read := f.ReadAt
			if mode == "index" || mode == "private" {
				read = f.ReadIndex
			}
			n, err := read(t.Context(), buf[:], 0)
			switch mode {
			case "unvalidated":
				if err == nil || calls.Load() != 1 || commits.Load() != 0 || f.Failed() {
					t.Fatal("resumed without a validator", n, err, calls.Load())
				}
			case "changed":
				if !errors.Is(err, changed) || !f.Failed() || commits.Load() != 0 || calls.Load() != 2 {
					t.Fatal("accepted changed suffix", n, err)
				}
			case "private":
				if err != nil || string(buf[:]) != "wxyz" || charged.Load() != 6 {
					t.Fatal("failed to replace private window", buf, err)
				}
			default:
				if err != nil || n != 4 || string(buf[:]) != "abcd" || calls.Load() != 2 || charged.Load() != 4 {
					t.Fatal(buf, err, calls.Load(), charged.Load())
				}
				if mode == "payload" && (!f.Ready() || commits.Load() != 1 || reserved.Load() != 4) {
					t.Fatal("incorrect publication or reservation", commits.Load(), reserved.Load())
				}
			}
		})
	}
}

func TestRetryRefreshFlight(t *testing.T) {
	for name, failure := range map[string]error{
		"timeout": context.DeadlineExceeded,
		"broken":  fmt.Errorf("refresh: %w", io.ErrUnexpectedEOF),
		"502":     api.Err(502, "upstream_error", "failed"),
		"503":     api.Err(503, "unavailable", "failed"),
		"504":     api.Err(504, "timeout", "failed"),
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const url = "http://localhost"
				var denied, fresh, calls atomic.Int32
				client := &http.Client{Transport: pipeOrigin(func(r *http.Request) (*http.Response, error) {
					w := httptest.NewRecorder()
					if r.Header.Get("If-Range") != validator {
						t.Error("lost validator")
					}
					switch r.URL.Path {
					case "":
						denied.Add(1)
						if r.Header.Get("X-Test") != "original" {
							t.Error("failed refresh replaced original credentials")
						}
						w.WriteHeader(403)
					case "/fresh":
						fresh.Add(1)
						if r.Header.Get("X-Test") != "renewed" {
							t.Error("lost replacement headers")
						}
						w.Header().Set("ETag", validator)
						http.ServeContent(w, r, "media.mp4", time.Time{}, strings.NewReader("abcd"))
					default:
						t.Error("used rejected replacement")
						w.WriteHeader(400)
					}
					return w.Result(), nil
				})}
				release := make(chan struct{})
				f := openFile(t, Options{URL: url, Client: client, Headers: http.Header{"X-Test": {"original"}},
					Dir: t.TempDir(), Size: 4, Seekable: true, ETag: validator,
					Refresh: func(ctx context.Context) (string, http.Header, string, error) {
						n := calls.Add(1)
						select {
						case <-release:
						case <-ctx.Done():
							return "", nil, "", ctx.Err()
						}
						if n == 1 {
							return url + "/wrong", nil, `"other"`, failure
						}
						return url + "/fresh", http.Header{"X-Test": {"renewed"}}, validator, nil
					},
				})
				defer f.Close()
				type result struct {
					data string
					err  error
				}
				start := func(ctx context.Context, read func(context.Context, []byte, int64) (int, error), off int64) <-chan result {
					out := make(chan result, 1)
					go func() {
						var p [2]byte
						n, err := read(ctx, p[:], off)
						out <- result{string(p[:n]), err}
					}()
					return out
				}
				for attempt := range 2 {
					// Distinct producers, not just subscribers to the same block.
					var index, payload <-chan result
					if attempt == 0 {
						index = start(t.Context(), f.ReadIndex, 2)
						synctest.Wait()
						payload = start(t.Context(), f.ReadAt, 0)
					} else {
						payload = start(t.Context(), f.ReadAt, 0)
						synctest.Wait()
						index = start(t.Context(), f.ReadIndex, 2)
					}
					ctx, cancel := context.WithCancel(t.Context())
					abandoned := start(ctx, f.ReadIndex, 1)
					synctest.Wait()
					cancel()
					if got := <-abandoned; got.err != context.Canceled {
						t.Fatal("canceled waiter", got)
					}
					synctest.Wait()
					if calls.Load() != int32(attempt+1) || denied.Load() != calls.Load() || fresh.Load() != 0 {
						t.Fatal("unshared refresh", calls.Load(), denied.Load(), fresh.Load())
					}
					close(release)
					a, b := <-payload, <-index
					// The payload reader only requests the prefix. It can finish
					// before the producer syncs and publishes the final byte.
					synctest.Wait()
					if attempt == 0 {
						if a != (result{"", upstream}) || b != a || f.Failed() || calls.Load() != 1 || denied.Load() != 1 {
							t.Fatal("failed refresh leaked across attempts", a, b, f.Failed(), calls.Load(), denied.Load())
						}
						release = make(chan struct{})
					} else if a != (result{"ab", nil}) || b != (result{"cd", nil}) || !f.Ready() || calls.Load() != 2 || denied.Load() != 2 || fresh.Load() != 2 {
						t.Fatal("replacement not shared", a, b, calls.Load(), denied.Load(), fresh.Load())
					}
				}
			})
		})
	}
}

func TestRetryRefreshAdmission(t *testing.T) {
	for _, index := range []bool{false, true} {
		t.Run(fmt.Sprintf("index=%t", index), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const url = "http://localhost"
				permit := make(chan struct{}, 1)
				resume := make(chan struct{})
				var admissions, calls, gets atomic.Int32
				f := openFile(t, Options{
					URL: url, Dir: t.TempDir(), Size: 4, Seekable: true, ETag: validator,
					Acquire: func(ctx context.Context, _ bool) (func(), error) {
						admissions.Add(1)
						select {
						case permit <- struct{}{}:
							return func() { <-permit }, nil
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					},
					Refresh: func(ctx context.Context) (string, http.Header, string, error) {
						calls.Add(1)
						select {
						case <-resume:
							return url + "/fresh", nil, validator, nil
						case <-ctx.Done():
							return "", nil, "", ctx.Err()
						}
					},
					Client: &http.Client{Transport: pipeOrigin(func(r *http.Request) (*http.Response, error) {
						gets.Add(1)
						w := httptest.NewRecorder()
						if r.URL.Path != "/fresh" {
							w.WriteHeader(403)
						} else {
							w.Header().Set("ETag", validator)
							http.ServeContent(w, r, "media.mp4", time.Time{}, strings.NewReader("abcd"))
						}
						return w.Result(), nil
					})},
				})
				defer f.Close()
				read, next := f.ReadAt, f.ReadIndex
				if index {
					read, next = next, read
				}
				ctx, cancel := context.WithCancel(t.Context())
				result := make(chan error, 1)
				go func() {
					_, err := read(ctx, make([]byte, 2), 0)
					result <- err
				}()
				synctest.Wait()
				if calls.Load() != 1 || len(permit) != 1 {
					t.Fatal("refresh did not acquire its own permit", calls.Load(), len(permit))
				}
				cancel()
				if err := <-result; !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				synctest.Wait()
				if len(permit) != 1 {
					t.Fatal("cancelled initiator released a running refresh")
				}
				var tail [2]byte
				go func() {
					_, err := next(t.Context(), tail[:], 2)
					result <- err
				}()
				synctest.Wait()
				if admissions.Load() != 2 || gets.Load() != 1 {
					t.Fatal("waiter competed with refresh", admissions.Load(), gets.Load())
				}
				close(resume)
				if err := <-result; err != nil || string(tail[:]) != "cd" {
					t.Fatal(err, tail)
				}
				synctest.Wait()
				if len(permit) != 0 || admissions.Load() != 3 || gets.Load() != 2 || calls.Load() != 1 {
					t.Fatal("unexpected admission or GET", len(permit), admissions.Load(), gets.Load(), calls.Load())
				}
			})
		})
	}
}

func TestRetryRefreshRejected(t *testing.T) {
	forbidden := api.Err(403, "forbidden", "denied")
	gone := api.Err(410, "gone", "unavailable")
	for _, tc := range []struct {
		name, tag string
		err, want error
	}{
		{"policy", validator, forbidden, forbidden},
		{"gone", validator, gone, gone},
		{"identity", validator, api.Err(502, "representation_changed", "changed"), changed},
		{"etag", `"v2"`, nil, changed},
		{"weak", `W/"v1"`, nil, changed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gets, calls atomic.Int32
			o := origin(t, func(w http.ResponseWriter, _ *http.Request) {
				gets.Add(1)
				w.WriteHeader(403)
			}, 4)
			o.Refresh = func(context.Context) (string, http.Header, string, error) {
				calls.Add(1)
				return o.URL + "/replacement", nil, tc.tag, tc.err
			}
			f := openFile(t, o)
			var p [4]byte
			_, first := f.ReadIndex(t.Context(), p[:], 0)
			_, next := f.ReadAt(t.Context(), p[:], 0)
			if !errors.Is(first, tc.want) || !errors.Is(next, tc.want) || !f.Failed() || gets.Load() != 1 || calls.Load() != 1 {
				t.Fatal(first, next, f.Failed(), gets.Load(), calls.Load())
			}
		})
	}
}

func TestRetryRefreshLateDenial(t *testing.T) {
	var gets, calls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	o := origin(t, func(w http.ResponseWriter, r *http.Request) {
		gets.Add(1)
		if r.URL.Path != "/fresh" {
			if r.Header.Get("Range") == "bytes=0-1" {
				close(started)
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			}
			w.WriteHeader(403)
			return
		}
		w.Header().Set("ETag", validator)
		http.ServeContent(w, r, "media.mp4", time.Time{}, strings.NewReader("abcd"))
	}, 4)
	o.Refresh = func(context.Context) (string, http.Header, string, error) {
		calls.Add(1)
		return o.URL + "/fresh", nil, validator, nil
	}
	f := openFile(t, o)
	var a, b [2]byte
	done := make(chan error, 1)
	go func() {
		_, err := f.ReadIndex(t.Context(), a[:], 0)
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatal("first GET did not reach origin", err)
	}
	_, err := f.ReadIndex(t.Context(), b[:], 2)
	close(release)
	if late := <-done; err != nil || late != nil || string(a[:]) != "ab" || string(b[:]) != "cd" || gets.Load() != 4 || calls.Load() != 1 {
		t.Fatal(a, b, late, err, gets.Load(), calls.Load())
	}
}

func TestGETRetryBudget(t *testing.T) {
	for _, index := range []bool{false, true} {
		t.Run(fmt.Sprintf("index=%t", index), func(t *testing.T) {
			var calls, admissions atomic.Int32
			o := origin(t, func(w http.ResponseWriter, r *http.Request) {
				switch calls.Add(1) {
				case 1:
					w.WriteHeader(502)
				case 2:
					w.WriteHeader(403)
				case 3:
					if r.URL.Path != "/fresh" {
						t.Error("missed checked refresh")
					}
					w.WriteHeader(504)
				default:
					w.Header().Set("ETag", validator)
					w.Header().Set("Content-Range", "bytes 0-3/4")
					w.WriteHeader(206)
					io.WriteString(w, "data")
				}
			}, 4)
			o.Refresh = func(context.Context) (string, http.Header, string, error) {
				return o.URL + "/fresh", nil, validator, nil
			}
			o.Acquire = func(context.Context, bool) (func(), error) {
				admissions.Add(1)
				return func() {}, nil
			}
			f := openFile(t, o)
			read := f.ReadAt
			if index {
				read = f.ReadIndex
			}
			var buf [4]byte
			if _, err := read(demand.With(t.Context(), false, true), buf[:], 0); err == nil || calls.Load() != 3 || admissions.Load() != 4 || f.Failed() {
				t.Fatal(err, calls.Load(), admissions.Load(), f.Failed())
			}
			if _, err := read(t.Context(), buf[:], 0); err != nil || string(buf[:]) != "data" || calls.Load() != 4 {
				t.Fatal("later reader poisoned", err, buf, calls.Load())
			}
		})
	}
}

func TestReadWeakValidator(t *testing.T) {
	const weak = `W/"v1"`
	for _, tc := range []struct {
		name, original string
		tags           []string
	}{
		{"weak", weak, []string{weak}},
		{"downgrade", validator, []string{weak}},
		{"malformed", weak, []string{`W/v1`}},
		{"duplicate", weak, []string{weak, weak}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			o := origin(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if got := r.Header.Get("If-Range"); got != StrongETag(tc.original) {
					t.Error("unexpected If-Range", got)
				}
				for _, tag := range tc.tags {
					w.Header().Add("ETag", tag)
				}
				http.ServeContent(w, r, "media.mp4", time.Time{}, strings.NewReader("abcd"))
			}, 4)
			o.ETag = tc.original
			f := openFile(t, o)
			var buf [4]byte
			n, err := f.ReadIndex(t.Context(), buf[:2], 1)
			if tc.name != "weak" {
				if !errors.Is(err, changed) || !f.Failed() || n != 0 {
					t.Fatal("invalid validator accepted", err, n)
				}
				return
			}
			if err != nil || n != 2 || string(buf[:2]) != "bc" {
				t.Fatal(n, err, buf)
			}
			if err := f.Prefetch(t.Context(), 2, 4); err != nil || calls.Load() != 1 {
				t.Fatal("weak validator authorized speculative GET", err, calls.Load())
			}
			if n, err := f.ReadAt(t.Context(), buf[:], 0); err != nil || n != 4 || string(buf[:]) != "abcd" || calls.Load() != 2 {
				t.Fatal(n, err, buf, calls.Load())
			}
		})
	}
}

type cancelPrefixWriter struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
}

func (w cancelPrefixWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(p)
	w.cancel()
	return n, err
}

func TestRangeLinearRefreshReplay(t *testing.T) {
	for _, tc := range []struct{ name, tag, body string }{
		{"strong", validator, "abcd"},
		{"unvalidated", "", "abcd"},
		{"changed", "", "xbcd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gets, calls atomic.Int32
			o := origin(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") != "" {
					t.Error("linear replay attempted a suffix")
				}
				if tc.tag != "" {
					w.Header().Set("ETag", tc.tag)
				}
				switch gets.Add(1) {
				case 1:
					io.WriteString(w, "ab")
					w.(http.Flusher).Flush()
					<-r.Context().Done()
				case 2:
					w.WriteHeader(403)
				case 3:
					if r.URL.Path != "/fresh" {
						t.Error("reused expired URL")
					}
					io.WriteString(w, tc.body)
				default:
					t.Error("unexpected retry")
					w.WriteHeader(400)
				}
			}, 4)
			o.Seekable, o.ETag = false, tc.tag
			o.Refresh = func(context.Context) (string, http.Header, string, error) {
				calls.Add(1)
				return o.URL + "/fresh", nil, tc.tag, nil
			}
			f := openFile(t, o)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			w := cancelPrefixWriter{httptest.NewRecorder(), cancel}
			r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil)
			if err := f.Serve(w, r, "video/mp4"); !errors.Is(err, context.Canceled) || w.Body.String() != "ab" {
				t.Fatal("prefix not exposed before cancellation", err, w.Body)
			}
			err := f.Complete(t.Context())
			if calls.Load() != 1 || gets.Load() != 3 {
				t.Fatal("failed to renew after denial", err, calls.Load(), gets.Load())
			}
			if tc.name == "changed" {
				if !errors.Is(err, changed) || !f.Failed() {
					t.Fatal("accepted mismatched prefix", err)
				}
			} else if err != nil || !f.Ready() || serve(t, f, "GET", "").Body.String() != "abcd" {
				t.Fatal("replay failed", err)
			}
		})
	}
}

func TestRetryShortReplay(t *testing.T) {
	for _, linear := range []bool{false, true} {
		t.Run(fmt.Sprintf("linear=%t", linear), func(t *testing.T) {
			var calls atomic.Int32
			o := origin(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("ETag", `W/"v1"`)
				if !linear {
					if r.Header.Get("If-Range") != "" || r.Header.Get("Range") != "bytes=0-3" {
						t.Error("attempted weakly validated splice")
					}
					w.Header().Set("Content-Range", "bytes 0-3/4")
					w.WriteHeader(206)
				}
				w.(http.Flusher).Flush()
				switch calls.Add(1) {
				case 1:
					io.WriteString(w, "abc")
				case 2:
					io.WriteString(w, "ab")
				case 3:
					io.WriteString(w, "abcd")
				default:
					t.Error("unexpected retry")
				}
			}, 4)
			o.Seekable, o.ETag = !linear, `W/"v1"`
			f := openFile(t, o)
			for i := int32(1); i <= 2; i++ {
				if err := f.Complete(t.Context()); !errors.Is(err, upstream) || f.Failed() || calls.Load() != i {
					t.Fatal("short replay was terminal or spliced", err, f.Failed(), calls.Load())
				}
			}
			if err := f.Complete(t.Context()); err != nil || !f.Ready() || calls.Load() != 3 || serve(t, f, "GET", "").Body.String() != "abcd" {
				t.Fatal("later replay failed", err, calls.Load())
			}
		})
	}
}

func TestGETRetryRefused(t *testing.T) {
	for _, status := range []int{400, 429, 503, 206} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var calls atomic.Int32
			o := origin(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				switch status {
				case 429:
					w.Header().Set("Retry-After", "60")
				case 503:
					w.Header().Set("Retry-After", time.Now().UTC().Add(time.Minute).Format(http.TimeFormat))
				case 206:
					w.Header().Set("Content-Range", "bytes 0-3/4")
					w.Header().Set("ETag", `"other"`)
				}
				w.WriteHeader(status)
			}, 4)
			f := openFile(t, o)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			_, err := f.ReadIndex(ctx, make([]byte, 4), 0)
			if err == nil || ctx.Err() != nil || calls.Load() != 1 || f.Failed() != (status == 206) {
				t.Fatal(err, ctx.Err(), calls.Load(), f.Failed())
			}
		})
	}
}

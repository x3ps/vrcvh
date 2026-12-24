package manifest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"vrcvh/internal/resolver"
	"vrcvh/internal/settings"
)

const vodPlaylist = "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\npart.ts\n#EXT-X-ENDLIST\n"

func TestManifestGETRestartsBeforePublication(t *testing.T) {
	for _, tc := range []struct{ protocol, doc, name, data string }{
		{"m3u8", vodPlaylist, "t0-s0.ts", "G-new-segment-01"},
		{"dash", segmentBaseMPD, "t0-s1.m4s", "0000moof01234567"},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			var docs, indexes, segments, held, released atomic.Int64
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.Header.Get("Accept-Encoding") != "identity" {
					t.Errorf("unexpected request: %s %v", r.Method, r.Header)
				}
				switch r.URL.Path + " " + r.Header.Get("Range") {
				case "/index ":
					switch docs.Add(1) {
					case 1:
						w.WriteHeader(503)
					case 2:
						w.Header().Set("Content-Length", strconv.Itoa(len(tc.doc)))
						io.WriteString(w, "broken")
					default:
						io.WriteString(w, tc.doc)
					}
				case "/file.mp4 bytes=12-55":
					n := indexes.Add(1)
					if n == 1 {
						w.WriteHeader(429)
						return
					}
					w.Header().Set("Content-Range", "bytes 12-55/78")
					w.WriteHeader(206)
					if n == 2 {
						// Clean chunked EOF, but shorter than the requested interval.
						w.(http.Flusher).Flush()
						io.WriteString(w, "stale")
						return
					}
					w.Write(segmentBaseIndex())
				case "/part.ts ", "/file.mp4 bytes=62-77":
					n := segments.Add(1)
					if n == 1 {
						w.WriteHeader(503)
						return
					}
					if held.Load() != 0 {
						t.Error("retry still charged for abandoned segment")
					}
					w.Header().Set("Content-Length", "16")
					if tc.protocol == "dash" {
						w.Header().Set("Content-Range", "bytes 62-77/78")
						w.WriteHeader(206)
					}
					if n == 2 {
						io.WriteString(w, "G-stale-data")
						return
					}
					io.WriteString(w, tc.data)
				default:
					t.Error("unexpected URL or resume offset", r.URL.Path, r.Header.Get("Range"))
					w.WriteHeader(416)
				}
			}))
			defer origin.Close()
			s, err := New(t.Context(), Options{Dir: t.TempDir(), Client: origin.Client(), Format: resolver.Format{URL: origin.URL + "/index", Protocol: tc.protocol},
				Reserve: func(n int64) error { held.Add(n); return nil },
				Release: func(n int64) { held.Add(-n); released.Add(n) },
			})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			var wg sync.WaitGroup
			for range 4 {
				wg.Go(func() {
					w := httptest.NewRecorder()
					err := s.Serve(w, httptest.NewRequest("GET", "/", nil), tc.name)
					if err != nil || w.Code != 200 || w.Body.String() != tc.data {
						t.Errorf("segment = %q, HTTP %d: %v", w.Body, w.Code, err)
					}
				})
			}
			wg.Wait()
			if got := readLocal(t, s, tc.name); got != tc.data {
				t.Fatalf("cached segment = %q", got)
			}
			if docs.Load() != 3 || segments.Load() != 3 || tc.protocol == "dash" && indexes.Load() != 3 {
				t.Fatal("GET counts", docs.Load(), indexes.Load(), segments.Load())
			}
			files, err := os.ReadDir(s.dir)
			if err != nil || len(files) != 1 || held.Load() != 16 || released.Load() != 16 || s.Usage() != 16 || len(s.slots) != 0 {
				t.Fatal("incorrect accounting", files, err, held.Load(), released.Load(), s.Usage(), len(s.slots))
			}
			if err := s.Close(); err != nil || held.Load() != 0 || s.Usage() != 0 {
				t.Fatal("leaked storage", err, held.Load(), s.Usage())
			}
		})
	}
}

func TestLiveGETBrokenFraming(t *testing.T) {
	values, err := settings.New(map[string]any{"live": map[string]any{"storage": "memory", "max_buffer_size": "32B"}})
	if err != nil {
		t.Fatal(err)
	}
	baseline := memory.Load()
	var hits atomic.Int32
	const data = "G-fresh-payload"
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/part.ts" {
			t.Error("unexpected path", r.URL.Path)
			w.WriteHeader(404)
			return
		}
		if memory.Load() != baseline {
			t.Error("incomplete frame retained between attempts")
		}
		switch hits.Add(1) {
		case 1:
			w.Header().Set("Content-Length", "16")
			io.WriteString(w, "G-old") // short even during Peek(8)
		case 2:
			io.WriteString(w, "G-incomplete")
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler) // no final chunk; not a valid unknown-length EOF
		default:
			w.(http.Flusher).Flush()
			io.WriteString(w, data)
		}
	}))
	defer origin.Close()
	const live = "#EXTM3U\n#EXT-X-TARGETDURATION:30\n#EXTINF:30,\npart.ts\n"
	s, err := New(t.Context(), Options{Settings: values, Client: origin.Client(), Format: resolver.Format{URL: origin.URL + "/index", Protocol: "m3u8", Manifest: []byte(live)}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := readLocal(t, s, "t0-s0.ts"); got != data || hits.Load() != 3 || s.Usage() != int64(len(data)) || memory.Load()-baseline > 32 {
		t.Fatal("live payload", got, hits.Load(), s.Usage(), memory.Load()-baseline)
	}
	if err := s.Close(); err != nil || memory.Load() != baseline || s.Usage() != 0 {
		t.Fatal("leaked live buffer", err, memory.Load()-baseline, s.Usage())
	}
}

type manifestTransport func(*http.Request) (*http.Response, error)

func (f manifestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type countedBody struct {
	io.Reader
	open *atomic.Int32
}

func (b countedBody) Close() error {
	b.open.Add(-1)
	return nil
}

func TestManifestGETFailures(t *testing.T) {
	for _, tc := range []struct {
		name          string
		code          int
		header, value string
		body          string
		want          int32
	}{
		{"budget", 502, "", "", "", 3},
		{"timeout", 504, "", "", "", 3},
		{"throttle", 429, "Retry-After", "600", "", 1},
		{"unavailable", 503, "Retry-After", "600", "", 1},
		{"unauthorized", 401, "", "", "", 1},
		{"forbidden", 403, "", "", "", 1},
		{"gone", 410, "", "", "", 1},
		{"redirect-policy", 302, "Location", "/denied", "", 1},
		{"wrong-range", 206, "Content-Range", "bytes 1-8/16", "G-abcdef", 1},
		{"encoded", 206, "Content-Encoding", "gzip", "G-abcdef", 1},
		{"extra", 206, "", "", "G-abcdefg", 1},
		{"short", 206, "", "", "G-abc", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var hits, open atomic.Int32
				client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("blocked") }, Transport: manifestTransport(func(r *http.Request) (*http.Response, error) {
					hits.Add(1)
					if open.Add(1) != 1 {
						t.Error("previous response still open")
					}
					h := http.Header{"Content-Range": {"bytes 0-7/16"}}
					if tc.header != "" {
						h.Set(tc.header, tc.value)
					}
					return &http.Response{Request: r, StatusCode: tc.code, Header: h, ContentLength: -1, Body: countedBody{strings.NewReader(tc.body), &open}}, nil
				})}
				s := &Stream{ctx: t.Context(), o: Options{Client: client}, slots: make(chan struct{}, 1), dir: t.TempDir()}
				v := resource{uri: "http://127.0.0.1/part", length: 8}
				if body, _, err := s.document(v); err == nil || len(body) != 0 || hits.Load() != tc.want || open.Load() != 0 {
					t.Errorf("document = %q: %v, GETs %d, open %d", body, err, hits.Load(), open.Load())
				}
				hits.Store(0)
				path, data, size, err := s.download(&object{resource: v})
				if err == nil || path != "" || data != nil || size != 0 || hits.Load() != tc.want || open.Load() != 0 || len(s.slots) != 0 {
					t.Errorf("segment = %q/%d: %v, GETs %d, open %d, slots %d", path, size, err, hits.Load(), open.Load(), len(s.slots))
				}
				if files, err := os.ReadDir(s.dir); err != nil || len(files) != 0 {
					t.Fatal("abandoned segments", files, err)
				}
			})
		})
	}
}

func TestManifestGETBackoff(t *testing.T) {
	for _, document := range []bool{false, true} {
		t.Run(fmt.Sprintf("document=%t", document), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var hits, open atomic.Int32
				client := &http.Client{Transport: manifestTransport(func(r *http.Request) (*http.Response, error) {
					switch hits.Add(1) {
					case 1:
						return nil, io.ErrUnexpectedEOF
					case 2:
						open.Add(1)
						return &http.Response{Request: r, StatusCode: 503, Header: http.Header{"Retry-After": {"1"}}, Body: countedBody{strings.NewReader(""), &open}}, nil
					default:
						return nil, errors.New("unexpected third request")
					}
				})}
				s := &Stream{ctx: ctx, o: Options{Client: client}, slots: make(chan struct{}, 1)}
				done := make(chan error, 1)
				go func() {
					v := resource{uri: "http://127.0.0.1/part"}
					if document {
						_, _, err := s.document(v)
						done <- err
					} else {
						_, _, _, err := s.download(&object{resource: v})
						done <- err
					}
				}()
				time.Sleep(500 * time.Millisecond)
				synctest.Wait()
				if hits.Load() != 2 || open.Load() != 0 || len(s.slots) != 0 {
					t.Fatalf("backoff: %d attempts, %d bodies, %d slots", hits.Load(), open.Load(), len(s.slots))
				}
				cancel()
				synctest.Wait()
				select {
				case err := <-done:
					if !errors.Is(err, context.Canceled) || hits.Load() != 2 {
						t.Fatal("cancellation", err, hits.Load())
					}
				default:
					t.Fatal("backoff ignored cancellation")
				}
			})
		})
	}
}

func TestManifestGETDeadline(t *testing.T) {
	for _, budget := range []time.Duration{15 * time.Second, 2 * time.Minute} {
		t.Run(budget.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				hits := 0
				client := &http.Client{Transport: manifestTransport(func(r *http.Request) (*http.Response, error) {
					hits++
					if hits == 1 {
						time.Sleep(budget / 2)
						return nil, io.ErrClosedPipe
					}
					<-r.Context().Done()
					return nil, r.Context().Err()
				})}
				s := &Stream{ctx: t.Context(), o: Options{Client: client}, slots: make(chan struct{}, 1)}
				v := resource{uri: "http://127.0.0.1/part"}
				var err error
				if budget == 15*time.Second {
					_, _, err = s.document(v)
				} else {
					_, _, _, err = s.download(&object{resource: v})
				}
				if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != budget || hits != 2 || len(s.slots) != 0 {
					t.Fatal("shared deadline", err, time.Since(start), hits, len(s.slots))
				}
			})
		})
	}
}

func TestManifestGETLimits(t *testing.T) {
	var hits atomic.Int32
	client := &http.Client{Transport: manifestTransport(func(r *http.Request) (*http.Response, error) {
		hits.Add(1)
		return &http.Response{Request: r, StatusCode: 200, ContentLength: -1, Body: io.NopCloser(strings.NewReader("G-abcdefg"))}, nil
	})}
	s := &Stream{ctx: t.Context(), o: Options{Client: client}, slots: make(chan struct{}, 1), live: true, mode: "memory", limit: 8}
	v := resource{uri: "http://127.0.0.1/part", length: maxManifest + 1}
	if _, _, err := s.document(v); err != unsupported || hits.Load() != 0 {
		t.Fatal("oversized index requested", err, hits.Load())
	}
	if _, _, _, err := s.download(&object{resource: v}); err != full || hits.Load() != 0 {
		t.Fatal("oversized segment requested", err, hits.Load())
	}
	v.length = 0
	before := memory.Load()
	if _, data, _, err := s.download(&object{resource: v}); err != full || data != nil || hits.Load() != 1 || memory.Load() != before {
		t.Fatal("unknown-length live segment exceeded limit", err, hits.Load(), memory.Load()-before)
	}
}

// Restrict writes only in a child test process: the directory and temporary
// file can be created, but the first payload write fails with EFBIG.
func TestManifestGETDiskWrite(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux file size limits")
	}
	if os.Getenv("VRCVH_TEST_FILE_LIMIT") == "" {
		cmd := exec.CommandContext(t.Context(), "sh", "-c", `ulimit -f 0 && exec "$@"`, "sh", os.Args[0], "-test.run=^TestManifestGETDiskWrite$")
		cmd.Env = append(os.Environ(), "VRCVH_TEST_FILE_LIMIT=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("limited writer: %v: %s", err, out)
		}
		return
	}
	var held, released, hits atomic.Int64
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		io.WriteString(w, "G-on-disk")
	}))
	defer origin.Close()
	s, err := New(t.Context(), Options{Dir: t.TempDir(), Client: origin.Client(),
		Format:  resolver.Format{URL: origin.URL, Protocol: "m3u8", Manifest: []byte(vodPlaylist)},
		Reserve: func(n int64) error { held.Add(n); return nil },
		Release: func(n int64) { released.Add(n) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	w := httptest.NewRecorder()
	err = s.Serve(w, httptest.NewRequest("GET", "/", nil), "t0-s0.ts")
	if err != full || hits.Load() != 1 || w.Body.Len() != 0 || s.Usage() != 0 || held.Load() != int64(len("G-on-disk")) || released.Load() != held.Load() {
		t.Fatal("disk write failure", err, hits.Load(), w.Body.Len(), s.Usage(), held.Load(), released.Load())
	}
	if files, err := os.ReadDir(s.dir); err != nil || len(files) != 0 {
		t.Fatal("abandoned segment", files, err)
	}
}

func TestManifestGETStorageFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{
		{"signature", unsupported}, {"oversize", full}, {"quota", full}, {"directory", full},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits, reserved, released atomic.Int64
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				switch tc.name {
				case "signature":
					io.WriteString(w, "#EXTM3U\npart.ts\n")
				case "oversize":
					w.Header().Set("Content-Length", strconv.Itoa(maxSegment+1))
				case "quota":
					w.(http.Flusher).Flush()
					io.WriteString(w, "G-unknown-size")
				default:
					io.WriteString(w, "G-on-disk")
				}
			}))
			defer origin.Close()
			s, err := New(t.Context(), Options{Dir: t.TempDir(), Client: origin.Client(), Format: resolver.Format{URL: origin.URL + "/", Protocol: "m3u8", Manifest: []byte(vodPlaylist)},
				Reserve: func(n int64) error {
					if tc.name == "quota" {
						return full
					}
					reserved.Add(n)
					return nil
				},
				Release: func(n int64) { released.Add(n) },
			})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if tc.name == "directory" {
				// A regular file in place of the segment directory fails even as root.
				if err := os.Remove(s.dir); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(s.dir, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			w := httptest.NewRecorder()
			err = s.Serve(w, httptest.NewRequest("GET", "/", nil), "t0-s0.ts")
			if err != tc.want || hits.Load() != 1 || w.Body.Len() != 0 || s.Usage() != 0 || reserved.Load() != released.Load() || len(s.slots) != 0 {
				t.Fatal("failed publication", err, hits.Load(), w.Body.Len(), s.Usage(), reserved.Load(), released.Load(), len(s.slots))
			}
			if tc.name == "directory" {
				if released.Load() != int64(len("G-on-disk")) {
					t.Fatal("missing disk rollback", released.Load())
				}
			} else if files, err := os.ReadDir(s.dir); err != nil || len(files) != 0 {
				t.Fatal("abandoned segment", files, err)
			}
		})
	}
}

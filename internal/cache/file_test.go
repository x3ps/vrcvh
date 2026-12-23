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
	"time"
)

const validator = `"v1"`

func origin(t *testing.T, handler http.HandlerFunc, size int64) Options {
	t.Helper()
	s := httptest.NewServer(handler)
	t.Cleanup(s.Close)
	s.Client().Timeout = 5 * time.Second
	return Options{Dir: t.TempDir(), URL: s.URL, Client: s.Client(), Size: size, Seekable: true, ETag: validator}
}

func openFile(t *testing.T, o Options) *File {
	t.Helper()
	f, err := Open(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	})
	return f
}

func serve(t *testing.T, f *File, method, rng string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(method, "/", nil)
	r.Header.Set("Range", rng)
	if err := f.Serve(w, r, "video/mp4"); err != nil {
		t.Fatal(err)
	}
	return w
}

func TestRangeEarlySharedAndSeek(t *testing.T) {
	const size = blockSize*2 + 4
	var first, last, prioritized atomic.Int32
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	o := origin(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-Range") != validator {
			t.Error("missing validator")
		}
		w.Header().Set("ETag", validator)
		switch r.Header.Get("Range") {
		case "bytes=0-4194303":
			first.Add(1)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-4194303/%d", size))
			w.WriteHeader(206)
			io.WriteString(w, "start")
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-gate:
			}
			w.Write(make([]byte, blockSize-5))
		case "bytes=8388608-8388611":
			last.Add(1)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 8388608-8388611/%d", size))
			w.WriteHeader(206)
			io.WriteString(w, "tail")
		default:
			t.Errorf("unexpected block: %s", r.Header.Get("Range"))
			w.WriteHeader(500)
		}
	}, size)
	o.Acquire = func(ctx context.Context, seek bool) (func(), error) {
		if seek {
			prioritized.Add(1)
		}
		return func() {}, nil
	}
	f := openFile(t, o)
	head := serve(t, f, "HEAD", "")
	if head.Header().Get("Content-Length") != "8388612" || head.Body.Len() != 0 || first.Load() != 0 {
		t.Fatal("HEAD downloaded media or had wrong headers")
	}
	player := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _ = f.Serve(w, r, "video/mp4") }))
	defer player.Close()
	defer release()
	player.Client().Timeout = 3 * time.Second
	a, err := player.Client().Get(player.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Body.Close()
	buf := make([]byte, 5)
	if _, err := io.ReadFull(a.Body, buf); err != nil || string(buf) != "start" {
		t.Fatal("no early prefix", err)
	}
	b := serve(t, f, "GET", "bytes=1-3")
	if b.Code != 206 || b.Body.String() != "tar" || b.Header().Get("Content-Range") != "bytes 1-3/8388612" {
		t.Fatal(b)
	}
	a.Body.Close()
	c := serve(t, f, "GET", "bytes=-3")
	if c.Code != 206 || c.Body.String() != "ail" || c.Header().Get("Content-Length") != "3" {
		t.Fatal(c)
	}
	if d := serve(t, f, "GET", "bytes=8388608-"); d.Body.String() != "tail" {
		t.Fatal(d)
	}
	if d := serve(t, f, "GET", "bytes=8388612-"); d.Code != 416 || d.Header().Get("Content-Range") != "bytes */8388612" {
		t.Fatal(d)
	}
	if first.Load() != 1 || last.Load() != 1 || prioritized.Load() != 2 {
		t.Fatal("duplicate or unprioritized request")
	}
	release()
	if d := serve(t, f, "GET", "bytes=4194303-4194303"); !bytes.Equal(d.Body.Bytes(), []byte{0}) {
		t.Fatal("reader cancellation interrupted shared download")
	}
}

func TestRangeLinearFallback(t *testing.T) {
	for _, size := range []int64{0, 6} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			var calls atomic.Int32
			o := origin(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("ETag", validator)
				w.WriteHeader(200)
				w.(http.Flusher).Flush()
				io.WriteString(w, "abcdef")
			}, size)
			f := openFile(t, o)
			w := serve(t, f, "GET", "bytes=4-")
			if w.Code != 200 || w.Body.String() != "abcdef" || w.Header().Get("Accept-Ranges") != "none" || w.Header().Get("Content-Range") != "" {
				t.Fatal(w)
			}
			if err := f.Complete(t.Context()); err != nil {
				t.Fatal(err)
			}
			w = serve(t, f, "GET", "bytes=1-2")
			if w.Code != 206 || w.Body.String() != "bc" || calls.Load() != 1 {
				t.Fatal(w)
			}
		})
	}
}

func TestRangeResumeAndValidate(t *testing.T) {
	var first, last atomic.Int32
	var version atomic.Value
	version.Store(validator)
	data := make([]byte, blockSize+4)
	copy(data, "head")
	copy(data[blockSize:], "tail")
	o := origin(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "bytes=0-4194303" {
			first.Add(1)
		} else {
			last.Add(1)
		}
		w.Header().Set("ETag", version.Load().(string))
		http.ServeContent(w, r, "media.mp4", time.Time{}, bytes.NewReader(data))
	}, int64(len(data)))
	var ranges []Range
	o.Commit = func(r Range) error { ranges = append(ranges, r); return nil }
	f := openFile(t, o)
	if w := serve(t, f, "GET", "bytes=-4"); w.Body.String() != "tail" {
		t.Fatal(w)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if len(ranges) != 1 || ranges[0] != (Range{blockSize, blockSize + 4}) {
		t.Fatal(ranges)
	}
	o.Ranges = ranges
	version.Store(`"v2"`)
	f = openFile(t, o)
	if err := f.Complete(t.Context()); !errors.Is(err, changed) || f.Ready() {
		t.Fatal("accepted different version", err)
	}
	f.Close()
	version.Store(validator)
	f = openFile(t, o)
	if err := f.Complete(t.Context()); err != nil || !f.Ready() {
		t.Fatal("resume", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(f.Path())
	if err != nil || !bytes.Equal(got, data) {
		t.Fatal("wrong final bytes", err)
	}
	o.Ranges = ranges
	f = openFile(t, o)
	if w := serve(t, f, "GET", "bytes=0-3"); w.Body.String() != "head" || first.Load() != 2 || last.Load() != 1 {
		t.Fatal("unexpected refetch", first.Load(), last.Load())
	}
}

func TestRangeFailedPublication(t *testing.T) {
	for _, reason := range []string{"commit", "space", "short", "offset", "etag"} {
		t.Run(reason, func(t *testing.T) {
			o := origin(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("ETag", validator)
				w.Header().Set("Content-Range", "bytes 0-3/4")
				if reason == "offset" {
					w.Header().Set("Content-Range", "bytes 1-4/5")
				}
				if reason == "etag" {
					w.Header().Set("ETag", `W/"v1"`)
				}
				w.WriteHeader(206)
				w.(http.Flusher).Flush()
				if reason != "short" {
					io.WriteString(w, "test")
				} else {
					io.WriteString(w, "t")
				}
			}, 4)
			if reason == "space" {
				o.Reserve = func(int64) error { return storageFull }
			}
			o.Commit = func(Range) error {
				if reason != "commit" {
					t.Error("committed invalid block")
				}
				return errors.New("commit failed")
			}
			f := openFile(t, o)
			if err := f.Complete(t.Context()); err == nil || f.Ready() {
				t.Fatal("invalid block published")
			}
			if done, _ := f.Progress(); done != 0 {
				t.Fatal("invalid progress", done)
			}
		})
	}
}

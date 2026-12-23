package cache

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

func TestRangeRefresh(t *testing.T) {
	for _, same := range []bool{false, true} {
		var refresh, requests atomic.Int32
		o := origin(t, func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			if r.URL.Path != "/fresh" || r.Header.Get("X-Test") != "fresh" {
				w.WriteHeader(403)
				return
			}
			w.Header().Set("ETag", validator)
			w.Header().Set("Content-Range", "bytes 0-3/4")
			w.WriteHeader(206)
			io.WriteString(w, "test")
		}, 4)
		o.Refresh = func(ctx context.Context) (string, http.Header, string, error) {
			refresh.Add(1)
			etag := validator
			if !same {
				etag = `"other"`
			}
			return o.URL + "/fresh", http.Header{"X-Test": {"fresh"}}, etag, nil
		}
		f := openFile(t, o)
		err := f.Complete(t.Context())
		if refresh.Load() != 1 || same && (err != nil || requests.Load() != 2 || !f.Ready()) || !same && (!errors.Is(err, changed) || requests.Load() != 1 || f.Ready()) {
			t.Fatalf("same=%t: %v, %d requests, %d refreshes", same, err, requests.Load(), refresh.Load())
		}
	}
}

func TestRangeCloseCancelsPending(t *testing.T) {
	o := origin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", validator)
		w.Header().Set("Content-Range", "bytes 0-3/4")
		w.WriteHeader(206)
		io.WriteString(w, "test")
	}, 4)
	waiting := make(chan struct{})
	o.Wait = func(ctx context.Context, n int, seek bool) error { close(waiting); <-ctx.Done(); return ctx.Err() }
	f := openFile(t, o)
	result := make(chan error, 1)
	go func() { result <- f.Complete(t.Context()) }()
	select {
	case <-waiting:
	case <-time.After(3 * time.Second):
		t.Fatal("download never started")
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, context.Canceled) || f.Ready() {
		t.Fatal("blocked transfer was not cancelled", err)
	}
	if err := os.Remove(f.Path()); err != nil {
		t.Fatal(err)
	}
}

func TestRangeChunkRestart(t *testing.T) {
	data := make([]byte, blockSize+4)
	copy(data, "head")
	copy(data[blockSize:], "tail")
	o := origin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", validator)
		http.ServeContent(w, r, "movie.mp4", time.Time{}, bytes.NewReader(data))
	}, int64(len(data)))
	f := openFile(t, o)
	f.chunks = true
	if w := serve(t, f, "GET", "bytes=-4"); w.Body.String() != "tail" {
		t.Fatal(w)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	f = openFile(t, o)
	f.chunks = true
	if err := f.restore([]Range{{blockSize, blockSize + 4}}); err != nil {
		t.Fatal(err)
	}
	if done, _ := f.Progress(); done != 4 {
		t.Fatal("missing chunk")
	}
	if err := f.Complete(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(f.Path())
	if err != nil || !bytes.Equal(got, data) {
		t.Fatal("incorrect assembled output", err)
	}
}

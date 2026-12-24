package cache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"vrcvh/internal/demand"
	"vrcvh/internal/observe"
)

func TestPrefetchIdentity(t *testing.T) {
	for _, tag := range []string{"", `W/"v1"`} {
		t.Run(tag, func(t *testing.T) {
			var calls atomic.Int32
			data := "abcd"
			o := origin(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				http.ServeContent(w, r, "x.mp4", time.Time{}, strings.NewReader(data))
			}, 4)
			o.ETag = tag
			f := openFile(t, o)
			if err := f.Prefetch(t.Context(), 2, 4); err != nil || calls.Load() != 0 {
				t.Fatal(err, calls.Load())
			}
			data = "WXYZ"
			for _, off := range []int{0, 2} {
				p := make([]byte, 4-off)
				if _, err := f.ReadAt(t.Context(), p, int64(off)); err != nil || string(p) != data[off:] {
					t.Fatal(err, string(p))
				}
			}
		})
	}
}

func TestPrefetchJoin(t *testing.T) {
	for _, mode := range []string{"leader", "reader", "both", "ignored", "changed", "length"} {
		t.Run(mode, func(t *testing.T) {
			start, release, stopped := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			o := origin(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("ETag", validator)
				if calls.Add(1) == 1 {
					close(start)
					select {
					case <-release:
					case <-r.Context().Done():
						close(stopped)
						return
					}
					switch mode {
					case "changed":
						w.Header().Set("ETag", `"v2"`)
						fallthrough
					case "ignored":
						io.WriteString(w, "abcd")
						return
					case "length":
						io.WriteString(w, "abc")
						return
					}
				}
				http.ServeContent(w, r, "x.mp4", time.Time{}, strings.NewReader("abcd"))
			}, 4)
			o.Client.Transport = &http.Transport{MaxConnsPerHost: 1}
			f := openFile(t, o)
			a, cancelA := context.WithCancel(t.Context())
			defer cancelA()
			b, cancelB := context.WithCancel(t.Context())
			defer cancelB()
			first, second := make(chan error, 1), make(chan error, 1)
			go func() { first <- f.Prefetch(a, 1, 4) }()
			<-start
			waiter := &joinedReader{b, make(chan struct{}, 1)}
			off := int64(2)
			if mode == "reader" || mode == "ignored" {
				off = 1
			}
			p := make([]byte, 4-off)
			go func() { _, err := f.ReadAt(waiter, p, off); second <- err }()
			<-waiter.joined
			if mode == "leader" || mode == "both" {
				cancelA()
				if err := <-first; err != context.Canceled {
					t.Fatal(err)
				}
			}
			if mode == "reader" || mode == "both" {
				cancelB()
				if err := <-second; err != context.Canceled {
					t.Fatal(err)
				}
			}
			if mode == "both" {
				<-stopped
				return
			}
			close(release)
			if mode == "changed" || mode == "length" {
				if <-first != changed || <-second != changed || !f.Failed() {
					t.Fatal("version change not terminal")
				}
				return
			}
			want := int32(1)
			if mode == "ignored" {
				want++
				if <-first != upstream || f.Failed() {
					t.Fatal("ignored range poisoned file")
				}
			} else if mode == "reader" && <-first != nil {
				t.Fatal("reader canceled prefetch")
			}
			if mode != "reader" {
				if err := <-second; err != nil || string(p) != "abcd"[off:] {
					t.Fatal(err, string(p))
				}
			}
			if _, err := f.ReadAt(t.Context(), p, off); err != nil || string(p) != "abcd"[off:] || calls.Load() != want {
				t.Fatal(err, string(p), calls.Load())
			}
		})
	}
}

func TestIndexPartialBlocks(t *testing.T) {
	for _, chunks := range []bool{false, true} {
		t.Run(fmt.Sprintf("chunks=%t", chunks), func(t *testing.T) {
			const size = 3 * blockSize
			var calls atomic.Int32
			o := origin(t, func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) != 1 || r.Header.Get("Range") != fmt.Sprintf("bytes=%d-%d", blockSize+1, blockSize+4) {
					t.Error("unexpected index request", r.Header.Get("Range"))
				}
				w.Header().Set("ETag", validator)
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", blockSize+1, blockSize+4, size))
				w.WriteHeader(206)
				io.WriteString(w, "efgh")
			}, size)
			f := openFile(t, o)
			f.chunks = chunks
			// Simulate a durable first block, a published two-byte prefix
			// of the next, and a hole before more bytes on disk.
			for i, data := range []string{"abc", "de"} {
				start := int64(i) * blockSize
				out, base := f.disk, int64(0)
				if chunks {
					var err error
					out, err = openData(f.chunk(start))
					if err != nil {
						t.Fatal(err)
					}
					defer out.Close()
					base = start
				}
				end := blockSize + int64(2*i)
				if _, err := out.WriteAt([]byte(data), end-int64(len(data))-base); err != nil {
					t.Fatal(err)
				}
				if i == 1 {
					if _, err := out.WriteAt([]byte("later"), end+8-base); err != nil {
						t.Fatal(err)
					}
				}
				f.blocks[start] = &block{available: end, durable: i == 0}
			}
			f.done = blockSize
			checkIndex(t, f, blockSize-3, "abcde", "hit")
			checkIndex(t, f, blockSize+1, "efgh", "miss")
			checkIndex(t, f, blockSize+2, "fg", "hit")
			if done, _ := f.Progress(); done != blockSize || calls.Load() != 1 {
				t.Fatal("index filled a gap or re-fetched a window", done, calls.Load())
			}
		})
	}
}

func checkIndex(t *testing.T, f *File, off int64, want, cache string) {
	t.Helper()
	ctx := observe.WithStream(demand.With(t.Context(), true, false))
	p := make([]byte, len(want))
	n, err := f.ReadIndex(ctx, p, off)
	if err != nil || n != len(p) || string(p) != want {
		t.Fatal(off, n, err, string(p))
	}
	if got, _ := observe.StreamCache(ctx); got != cache || !demand.Urgent(ctx) {
		t.Fatal("incorrect cache result or seek satisfied by metadata", got, demand.Urgent(ctx))
	}
}

func TestIndexProbePrefix(t *testing.T) {
	for _, tag := range []string{validator, "", `W/"v1"`} {
		t.Run("probe="+tag, func(t *testing.T) {
			o := origin(t, func(w http.ResponseWriter, r *http.Request) {
				if tag == validator && (r.Header.Get("Range") != "bytes=3-5" || r.Header.Get("If-Range") != validator) {
					t.Error("probe bytes fetched again or identity not pinned")
				}
				w.Header().Set("ETag", validator)
				http.ServeContent(w, r, "media.mp4", time.Time{}, strings.NewReader("abcdef"))
			}, 6)
			o.ETag, o.Prefix = tag, []byte("abc")
			if tag != validator {
				o.Prefix = []byte("old")
			}
			f := openFile(t, o)
			if tag == validator {
				checkIndex(t, f, 1, "bc", "hit")
			} else {
				// Learning the ETag later must not authenticate an old probe.
				checkIndex(t, f, 5, "f", "miss")
			}
			checkIndex(t, f, 1, "bcdef", "miss")
			checkIndex(t, f, 1, "bcdef", "hit")
		})
	}
}

func TestIndexEvictsColdWindows(t *testing.T) {
	const width = windowBytes / 2
	data := strings.Repeat("a", width) + strings.Repeat("b", width) + strings.Repeat("c", width)
	o := origin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", validator)
		http.ServeContent(w, r, "media.mp4", time.Time{}, strings.NewReader(data))
	}, int64(len(data)))
	f := openFile(t, o)
	checkIndex(t, f, 0, data[:width], "miss")
	checkIndex(t, f, width, data[width:2*width], "miss")
	checkIndex(t, f, 7, "a", "hit")
	checkIndex(t, f, 2*width, data[2*width:], "miss")
	checkIndex(t, f, 15, "a", "hit")
	checkIndex(t, f, width, "b", "miss")
}

// Signal once the reader is selecting on the shared fetch, so cancellation
// cannot race ahead of the second reader joining it.
type joinedReader struct {
	context.Context
	joined chan struct{}
}

func (r *joinedReader) Done() <-chan struct{} {
	select {
	case r.joined <- struct{}{}:
	default:
	}
	return r.Context.Done()
}

func TestSharedIndexCancellation(t *testing.T) {
	for _, leader := range []bool{true, false} {
		t.Run(fmt.Sprintf("cancelLeader=%t", leader), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			var calls atomic.Int32
			started, release := make(chan struct{}), make(chan struct{})
			o := origin(t, func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					close(started)
				}
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				w.Header().Set("ETag", validator)
				http.ServeContent(w, r, "media.mp4", time.Time{}, strings.NewReader("data"))
			}, 4)
			f := openFile(t, o)
			read := func(ctx context.Context) <-chan error {
				result := make(chan error, 1)
				go func() {
					var p [4]byte
					n, err := f.ReadIndex(ctx, p[:], 0)
					if err == nil && (n != 4 || string(p[:]) != "data") {
						err = fmt.Errorf("short or corrupt shared result: %d %q", n, p)
					}
					result <- err
				}()
				return result
			}
			a, stopA := context.WithCancel(ctx)
			defer stopA()
			b, stopB := context.WithCancel(ctx)
			defer stopB()
			first := read(a)
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			waiter := &joinedReader{b, make(chan struct{}, 1)}
			second := read(waiter)
			select {
			case <-waiter.joined:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if leader {
				stopA()
			} else {
				stopB()
				first, second = second, first
			}
			if err := <-first; !errors.Is(err, context.Canceled) {
				t.Fatal("canceled reader blocked", err)
			}
			close(release)
			if err := <-second; err != nil || calls.Load() != 1 {
				t.Fatal("surviving reader lost shared request", err, calls.Load())
			}
			checkIndex(t, f, 0, "data", "hit")
		})
	}
}

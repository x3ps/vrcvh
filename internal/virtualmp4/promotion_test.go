package virtualmp4

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"vrcvh/internal/bandwidth"
	"vrcvh/internal/cache"
	"vrcvh/internal/demand"
	"vrcvh/internal/settings"
)

type indexTransport func(*http.Request) (*http.Response, error)

func (fn indexTransport) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestLazyIndexPromotion(t *testing.T) {
	v, a, _, _ := indexedTracks(t)
	data := a.Source.(*loggedSource).data
	for _, mode := range []string{"permit", "payment", "adjacent", "cancel", "miss"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				values, err := settings.New(map[string]any{})
				if err != nil {
					t.Fatal(err)
				}
				m := bandwidth.New(values)
				defer m.Close()
				flow := func(ctx context.Context) bandwidth.Flow {
					return bandwidth.Flow{Stream: "audio", Background: demand.Speculative(ctx)}
				}
				var calls, charges int
				var armed bool
				promoted := make(chan struct{})
				client := &http.Client{Transport: indexTransport(func(r *http.Request) (*http.Response, error) {
					w := httptest.NewRecorder()
					w.Header().Set("ETag", `"aac"`)
					if armed {
						calls++
						if mode == "cancel" && calls == 1 {
							close(promoted)
							<-r.Context().Done()
							return nil, r.Context().Err()
						}
						if mode == "miss" && calls == 1 {
							w.Write(data)
							return w.Result(), nil
						}
					}
					http.ServeContent(w, r, "audio.mp4", time.Time{}, bytes.NewReader(data))
					return w.Result(), nil
				})}
				src, err := cache.Open(cache.Options{
					Dir: t.TempDir(), URL: "http://localhost/audio", Client: client,
					Seekable: true, Size: a.Size, ETag: `"aac"`,
					Acquire: func(ctx context.Context, _ bool) (func(), error) {
						return m.Acquire(ctx, flow(ctx))
					},
					Wait: func(ctx context.Context, n int, _ bool) error {
						if armed {
							charges++
							if mode == "payment" {
								m.Pause(true)
							}
						}
						return m.Wait(ctx, flow(ctx), n)
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				defer src.Close()
				l, err := NewLazy(t.Context(), v, Input{src, a.Size}, 0)
				if err != nil {
					t.Fatal(err)
				}
				// Two distinct GOPs sharing exactly one cold AAC table.
				i := 1
				for ; i+1 < len(l.parts); i++ {
					x, y := l.parts[i], l.parts[i+1]
					if x.audioStart > 0 && x.audioStart == y.audioStart && x.audioEnd == x.audioStart+1 && x.audioEnd == y.audioEnd {
						break
					}
				}
				if i+1 >= len(l.parts) {
					t.Fatal("no shared AAC reference")
				}
				armed = true
				m.Pause(mode != "payment")
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				read := func(ctx context.Context, i int) <-chan error {
					done := make(chan error, 1)
					go func() {
						var b [8]byte
						_, err := l.Reader(ctx).ReadAt(b[:], l.parts[i].start)
						if err == nil && string(b[4:]) != "moof" {
							err = errors.New("bad fragment")
						}
						done <- err
					}()
					return done
				}
				first := read(demand.With(ctx, false, true), i)
				synctest.Wait()
				select {
				case err := <-first:
					t.Fatal("preview bypassed pause", err)
				default:
				}
				if mode == "payment" && charges != 1 || mode != "payment" && calls != 0 {
					t.Fatal("wrong pause boundary", calls, charges)
				}
				if mode == "adjacent" {
					i++
				}
				second := read(t.Context(), i)
				synctest.Wait()
				if mode == "cancel" {
					select {
					case <-promoted:
						cancel()
					default:
						t.Fatal("leader not promoted")
					}
					synctest.Wait()
				}
				select {
				case err := <-second:
					if err != nil || !m.Paused() || l.Failed() || src.Failed() {
						t.Fatal("foreground blocked or poisoned", err)
					}
				default:
					t.Fatal("foreground still blocked behind paused preview")
				}
				err = <-first
				want := 1
				switch mode {
				case "miss":
					want++
					if err == nil {
						t.Fatal("preview did not miss")
					}
				case "cancel":
					want++
					if !errors.Is(err, context.Canceled) {
						t.Fatal("leader not cancelled", err)
					}
				default:
					if err != nil {
						t.Fatal(err)
					}
				}
				if calls != want || charges != 1 {
					t.Fatal("unexpected index GETs or charges", calls, charges)
				}
			})
		})
	}
}

func TestLazyMalformedPreview(t *testing.T) {
	v, a, _, _ := indexedTracks(t)
	data := bytes.Clone(v.Source.(*loggedSource).data)
	at := bytes.LastIndex(data, []byte("trun"))
	clear(data[at+8 : at+12])
	l, err := NewLazy(t.Context(), Input{&measuredSource{data: data}, v.Size}, a, 0)
	if err != nil {
		t.Fatal(err)
	}
	last := len(l.parts) - 1
	if _, err := l.part(demand.With(t.Context(), false, true), last); !errors.Is(err, unsupported) || l.Failed() {
		t.Fatal("speculation retired layout", err)
	}
	if _, err := l.part(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := l.part(t.Context(), last); !errors.Is(err, unsupported) || !l.Failed() {
		t.Fatal("mandatory rejection did not retire layout", err)
	}
}

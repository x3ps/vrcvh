package server

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"vrcvh/internal/api"
	"vrcvh/internal/cache"
	"vrcvh/internal/rules"
)

func TestDirectIndexAdmission(t *testing.T) {
	movie := heightMovie(t, 720)
	moov := bytes.Index(movie, []byte("moov")) - 4
	end := moov + int(binary.BigEndian.Uint32(movie[moov:]))
	for _, tc := range []struct {
		client string
		closed bool
	}{{"wrapper", false}, {"cli", false}, {"wrapper", true}} {
		t.Run(fmt.Sprintf("%s/closed=%t", tc.client, tc.closed), func(t *testing.T) {
			var pages, indexes, payloads atomic.Int32
			s, _ := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("ETag", `"one"`)
				switch r.Header.Get("Range") {
				case "bytes=0-4095":
					pages.Add(1)
					// Return only the start of moov, forcing an extended probe.
					r.Header.Set("Range", fmt.Sprintf("bytes=0-%d", moov+31))
				case fmt.Sprintf("bytes=0-%d", end-1):
					indexes.Add(1)
				case "bytes=6000-6003":
					if payloads.Add(1) == 1 {
						w.WriteHeader(http.StatusForbidden)
						return
					}
				default:
					t.Errorf("unexpected range %q", r.Header.Get("Range"))
				}
				http.ServeContent(w, r, "movie.mp4", time.Time{}, bytes.NewReader(movie))
			}), temporaryCache, "[download]\nconnections_per_video=1")
			if tc.closed {
				s.bandwidth.Close()
			}
			p, err := s.plan(rules.Input{Client: tc.client, Player: "unity", URL: watchURL + ".mp4"})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			up, _, err := s.extract(ctx, p, "")
			if err != nil {
				t.Fatal(err)
			}
			defer up.Route.Close()
			f := up.Source.Formats[0]
			if pages.Load() != 1 {
				t.Fatalf("page requests: %d", pages.Load())
			}
			if tc.closed {
				if f.Progressive || indexes.Load() != 0 {
					t.Fatal("index request bypassed admission")
				}
				return
			}
			if got := s.bandwidth.Stats().DownloadBytes; got != int64(end) || indexes.Load() != 1 || f.ProgressiveHeight != 720 {
				t.Fatalf("metered %d, want %d; index requests=%d height=%d", got, end, indexes.Load(), f.ProgressiveHeight)
			}
			f.Height = f.ProgressiveHeight // newTransfer pins verified dimensions before opening the cache.
			// A cache refresh already owns the only permit. Re-entering the
			// scheduler here would block the refresh or lose its index.
			file, err := cache.Open(s.cacheOptions(ctx, up, f, t.TempDir(), func() bool { return false }, nil))
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			var data [4]byte
			if n, err := file.ReadIndex(ctx, data[:], 6000); err != nil || n != 4 || !bytes.Equal(data[:], movie[6000:6004]) {
				t.Fatalf("read after refresh: %d %x %v", n, data, err)
			}
			if pages.Load() != 2 || indexes.Load() != 2 || payloads.Load() != 2 {
				t.Fatalf("requests page/index/payload: %d/%d/%d", pages.Load(), indexes.Load(), payloads.Load())
			}
		})
	}
}

func TestDirectRefreshRefusal(t *testing.T) {
	for _, status := range []int{401, 403, 410} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var calls atomic.Int32
			s, _ := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					w.Header().Set("ETag", `"one"`)
					w.Header().Set("Content-Type", "video/mp4")
					w.Header().Set("Content-Range", "bytes 0-3/8")
					w.WriteHeader(http.StatusPartialContent)
					w.Write([]byte("abcd"))
					return
				}
				w.WriteHeader(status)
			}), temporaryCache, "[download]\nconnections_per_video=1")
			p, err := s.plan(rules.Input{Client: "wrapper", Player: "avpro", URL: watchURL + ".mp4"})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			up, _, err := s.extract(ctx, p, "")
			if err != nil {
				t.Fatal(err)
			}
			defer up.Route.Close()
			file, err := cache.Open(s.cacheOptions(ctx, up, up.Source.Formats[0], t.TempDir(), func() bool { return false }, nil))
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			for range 2 {
				_, err := file.ReadIndex(ctx, make([]byte, 4), 4)
				var e *api.Error
				if !errors.As(err, &e) || e.Status != 403 || !file.Failed() || calls.Load() != 3 {
					t.Fatalf("refresh: err=%v terminal=%t GETs=%d", err, file.Failed(), calls.Load())
				}
			}
			_, _, err = s.extract(ctx, p, "")
			var e *api.Error
			if !errors.As(err, &e) || e.Status != 502 || e.Code != "upstream" || calls.Load() != 4 {
				t.Fatalf("ordinary resolve: %v GETs=%d", err, calls.Load())
			}
		})
	}
}

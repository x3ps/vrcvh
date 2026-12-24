package server

import (
	"bytes"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"vrcvh/internal/api"
)

func TestUnityPreparedRoutes(t *testing.T) {
	dir := t.TempDir()
	flags := "+empty_moov+default_base_moof+global_sidx"
	cmd := exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "color=size=1920x1080:rate=60:duration=2", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=2",
		"-map", "0:v", "-c:v", "libx264", "-threads", "2", "-preset", "ultrafast", "-g", "4", "-movflags", flags+"+frag_keyframe", "video.mp4",
		"-map", "1:a", "-c:a", "aac", "-movflags", flags, "-frag_duration", "400000", "audio.mp4",
		"-map", "0:v", "-s", "1280x720", "-c:v", "libx264", "-threads", "2", "-preset", "ultrafast", "-g", "60", "-movflags", flags+"+frag_keyframe", "middle.mp4",
		"-map", "0:v", "-map", "1:a", "-s", "1280x720", "-c:v", "libx264", "-threads", "2", "-preset", "ultrafast", "-c:a", "aac", "-movflags", "+faststart", "hd.mp4",
		"-map", "0:v", "-map", "1:a", "-s", "640x360", "-c:v", "libx264", "-threads", "2", "-preset", "ultrafast", "-c:a", "aac", "-movflags", "+faststart", "low.mp4")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	data := map[string][]byte{}
	for _, name := range []string{"video", "audio", "middle", "hd", "low"} {
		b, err := os.ReadFile(filepath.Join(dir, name+".mp4"))
		if err != nil {
			t.Fatal(err)
		}
		data["/"+name] = b
	}
	hd := strings.NewReplacer("higher", "hd", "/high", "/hd", "1080", "720").Replace(combinedHigh)
	unknown := strings.Replace(hd, `"height":720,`, "", 1)
	broken := bytes.Clone(data["/hd"])
	stsc := bytes.Index(broken, []byte("stsc"))
	if stsc < 0 {
		t.Fatal("missing sample-to-chunk table")
	}
	clear(broken[stsc+12 : stsc+16]) // first_chunk must be one
	data["/broken"] = broken
	t.Run("measured split policy", func(t *testing.T) {
		understated := strings.Replace(splitHigh, "1080", "720", 1)
		for _, tc := range []struct {
			rule   string
			status int
		}{
			{"action='deny'", 403},
			{"max_height=720", 422},
		} {
			for _, lazy := range []bool{false, true} {
				s, token := lazyServer(t, data, "[playback]\nunity_lazy_mp4="+strconv.FormatBool(lazy)+"\n[[rules]]\nname='measured'\nmatch.height_gt=720\n"+tc.rule)
				hostedFormats(t, s, understated)
				for _, player := range []string{"unity", "avpro"} {
					privateRequest(t, s, token, "POST", "/resolve", api.ResolveRequest{URL: watchURL, Player: player}, tc.status)
				}
				if len(s.sessionList()) != 0 || s.pool.temporary.Load() != 0 {
					t.Fatal("denied split retained a ticket or workspace")
				}
			}
		}
	})
	t.Run("recheck retained lazy", func(t *testing.T) {
		data["/high"] = heightMovie(t, 1440)
		s, token := lazyServer(t, data, "[[rules]]\nname='measured'\nmatch.height_gt=1080\nmax_height=360")
		hostedFormats(t, s, splitHigh+","+strings.Replace(combinedHigh, `"height":1080,`, "", 1))
		privateRequest(t, s, token, "POST", "/resolve", api.ResolveRequest{URL: watchURL, Player: "unity"}, 422)
		if len(s.pool.tasks) != 0 || s.pool.temporary.Load() != 0 {
			t.Fatal("retained lazy transfer outlived its policy")
		}
	})
	t.Run("fresh index budget on reuse", func(t *testing.T) {
		var available atomic.Bool
		s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/watch" {
				w.Header().Set("Content-Type", "text/html")
				return
			}
			if r.URL.Path == "/hd" && !available.Load() {
				w.WriteHeader(404)
				return
			}
			w.Header().Set("ETag", strconv.Quote(r.URL.Path))
			http.ServeContent(w, r, "movie.mp4", time.Time{}, bytes.NewReader(data[r.URL.Path]))
		}), temporaryCache)
		hostedFormats(t, s, splitHigh+","+hd)
		s.budget.index = 500 * time.Millisecond
		first := resolvePlayer(t, s, token, watchURL, "unity")
		task := s.pool.sessions[first.SessionID].task
		if route, _ := task.representation(); route != "lazy_mp4" {
			t.Fatalf("first route: %s", route)
		}
		<-time.After(time.Until(task.up.indexDeadline))
		available.Store(true)
		second := resolvePlayer(t, s, token, watchURL, "unity")
		if route, h := s.pool.sessions[second.SessionID].task.representation(); route != "progressive_mp4" || h != 720 {
			t.Fatalf("old ticket consumed the new budget: %s %dp", route, h)
		}
		if w := ticketRange(s, first.PlaybackURL, "GET", "bytes=0-7"); w.Code != 206 || w.Body.String()[4:] != "ftyp" {
			t.Fatal("original layout lost")
		}
	})
	for _, tc := range []struct {
		name, formats, route string
		height, maxHeight    int
	}{
		{"progressive over lazy", splitHigh + "," + hd, "progressive_mp4", 720, 0},
		{"indexed over lazy", splitHigh + "," + splitMiddle, "virtual_mp4", 720, 0},
		{"indexed before SD", splitHigh + "," + splitMiddle + "," + combinedLow, "virtual_mp4", 720, 0},
		{"second split fails", splitHigh + "," + splitMiddle + "," + combinedLow, "lazy_mp4", 1080, 0},
		{"bad sample table", splitHigh + "," + hd, "lazy_mp4", 1080, 0},
		{"unknown HD", splitHigh + "," + unknown, "progressive_mp4", 720, 0},
		{"unknown HD over cache", splitHigh + "," + unknown, "progressive_mp4", 720, 0},
		{"lazy over SD", splitHigh + "," + combinedLow, "lazy_mp4", 1080, 0},
		{"SD only", combinedLow, "progressive_mp4", 360, 0},
		{"no range", splitHigh + "," + hd, "lazy_mp4", 1080, 0},
		{"both HD unavailable", splitHigh + "," + hd + "," + combinedLow, "progressive_mp4", 360, 0},
		{"height ceiling", splitHigh + "," + hd + "," + combinedLow, "progressive_mp4", 360, 360},
		{"actual SD", splitHigh + "," + hd, "lazy_mp4", 1080, 0},
		{"full index", splitHigh + "," + hd, "virtual_mp4", 1080, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var low, high, middle, combined atomic.Int32
			pinned := tc.name == "unknown HD over cache"
			cache := temporaryCache
			if pinned {
				cache = "[cache]\npolicy='manual'"
			}
			s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				path := r.URL.Path
				if path == "/watch" {
					w.Header().Set("Content-Type", "text/html")
					return
				}
				if path == "/low" {
					low.Add(1)
				} else {
					high.Add(1)
				}
				if tc.name == "both HD unavailable" && path != "/low" {
					w.WriteHeader(502)
					return
				}
				if path == "/video" && strings.HasPrefix(tc.name, "unknown HD") {
					w.WriteHeader(http.StatusOK) // no ranges for the split candidate
					return
				}
				if path == "/middle" {
					middle.Add(1)
					if tc.name == "second split fails" {
						w.WriteHeader(http.StatusOK)
						return
					}
				}
				if path == "/hd" {
					combined.Add(1)
					switch tc.name {
					case "bad sample table":
						path = "/broken"
					case "no range":
						w.Write(data[path])
						return
					case "actual SD":
						path = "/low"
					}
				}
				http.ServeContent(w, r, "movie.mp4", time.Time{}, bytes.NewReader(data[path]))
			}), cache, "[transcode]\nmode='never'\n[playback]\nunity_lazy_mp4="+strconv.FormatBool(tc.name != "full index"))
			if pinned {
				cacheLow(t, s)
				low.Store(0)
			}
			hostedFormats(t, s, tc.formats)
			privateRequest(t, s, token, "POST", "/resolve", api.ResolveRequest{URL: watchURL, Player: "unity", MaxHeight: tc.maxHeight}, 200)
			for _, ss := range s.pool.sessions {
				route, h := ss.task.representation()
				if route != tc.route || h != tc.height {
					t.Fatalf("got %s %dp, want %s %dp", route, h, tc.route, tc.height)
				}
				switch tc.name {
				case "indexed over lazy", "indexed before SD":
					if ss.reason != "indexed_hd" {
						t.Fatalf("indexed selection reason: %q", ss.reason)
					}
				case "progressive over lazy":
					if ss.reason != "progressive_hd" {
						t.Fatalf("progressive selection reason: %q", ss.reason)
					}
				case "second split fails", "bad sample table":
					if ss.reason != "" || middle.Load()+combined.Load() == 0 {
						t.Fatalf("optional attempt: reason=%q middle=%d combined=%d", ss.reason, middle.Load(), combined.Load())
					}
				case "unknown HD", "unknown HD over cache":
					if ss.reason != "range_unavailable" {
						t.Fatalf("failed split reason: %q", ss.reason)
					}
				}
			}
			if len(s.pool.sessions) != 1 || len(s.pool.tasks) != 1 || tc.maxHeight > 0 && high.Load() != 0 || tc.height >= 720 && low.Load() != 0 {
				t.Fatal("wrong requests or retained transfer", high.Load(), low.Load(), len(s.pool.tasks))
			}
			if !pinned {
				noPersistentMedia(t, s)
			}
		})
	}
}

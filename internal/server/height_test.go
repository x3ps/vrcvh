package server

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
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
	"vrcvh/internal/jobs"
)

func heightMovie(t *testing.T, height int) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "movie.mp4")
	size := strconv.Itoa(height*16/9) + "x" + strconv.Itoa(height)
	cmd := exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-v", "error",
		"-f", "lavfi", "-i", "color=size="+size+":rate=10:duration=1",
		"-f", "lavfi", "-i", "sine=sample_rate=48000:duration=1",
		"-c:v", "libx264", "-threads", "2", "-preset", "ultrafast", "-c:a", "aac", "-movflags", "+faststart", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("MP4 fixture: %v %s", err, out)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestHeightRefresh(t *testing.T) {
	lo, hi := heightMovie(t, 720), heightMovie(t, 1080)
	// Equal sized, valid files without validators. A version change can
	// happen before the very first payload has established file identity.
	size := max(len(lo), len(hi)) + 8
	pad := func(data []byte) []byte {
		n := len(data)
		data = append(data, make([]byte, size-n)...)
		binary.BigEndian.PutUint32(data[n:], uint32(size-n))
		copy(data[n+4:], "free")
		return data
	}
	lo, hi = pad(lo), pad(hi)
	for _, change := range []bool{false, true} {
		t.Run(strconv.FormatBool(change), func(t *testing.T) {
			var expired atomic.Bool
			var payload atomic.Int32
			s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/watch" {
					w.Header().Set("Content-Type", "text/html")
					return
				}
				if r.Header.Get("Range") == "bytes=0-"+strconv.Itoa(size-1) {
					if !expired.Swap(true) {
						w.WriteHeader(403)
						return
					}
					payload.Add(1)
				}
				data := lo
				if expired.Load() && change {
					data = hi
				}
				http.ServeContent(w, r, "clip.mp4", time.Time{}, bytes.NewReader(data))
			}), temporaryCache)
			hostedFormats(t, s, strings.Replace(combinedHigh, "1080", "720", 1))
			var res api.Resolution
			body := privateRequest(t, s, token, "POST", "/resolve", api.ResolveRequest{URL: watchURL, Player: "unity", MaxHeight: 720}, 200)
			if err := json.Unmarshal(body, &res); err != nil {
				t.Fatal(err)
			}
			w := getStream(s, res.PlaybackURL)
			if !expired.Load() {
				t.Fatal("expected payload rejection before negotiation")
			}
			if change {
				if w.Code != 502 || payload.Load() != 0 || getStream(s, res.PlaybackURL).Code != 404 {
					t.Fatalf("changed format accepted: HTTP %d, payload GETs %d", w.Code, payload.Load())
				}
			} else if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), lo) || payload.Load() != 1 {
				t.Fatalf("valid renewal failed: HTTP %d, payload GETs %d", w.Code, payload.Load())
			}
		})
	}
}

func TestHeightLimits(t *testing.T) {
	high := heightMovie(t, 1080)
	// The same 1080p input with moov after mdat leaves the probe without dimensions.
	path := filepath.Join(t.TempDir(), "tail.mp4")
	cmd := exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-v", "error", "-i", "pipe:0", "-c", "copy", path)
	cmd.Stdin = bytes.NewReader(high)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("tail index: %v %s", err, out)
	}
	tail, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{"/high": high, "/low": heightMovie(t, 360), "/tail": tail}
	origin := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/watch" {
			w.Header().Set("Content-Type", "text/html")
			return
		}
		path := strings.TrimSuffix(r.URL.Path, ".mp4")
		data := files[path]
		if data == nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("ETag", strconv.Quote(path))
		http.ServeContent(w, r, "movie.mp4", time.Time{}, bytes.NewReader(data))
	})
	const direct = "http://media.example.org/high.mp4"
	const never = "[transcode]\nmode='never'"
	const always = "[transcode]\nmode='always'"
	const ceiling = "[[rules]]\nname='ceiling'\nmatch.host='media.example.org'\nmax_height=720"
	const conditional = "[[rules]]\nname='ceiling'\nmatch.height_gt=720\nmax_height=720"
	const deny = "[[rules]]\nname='blocked'\nmatch.height_gt=720\naction='deny'"
	const hdOnly = `[quality]
default='hd'
[quality.profiles.hd]
min_height=720
target_height=1080
max_height=1080
max_fps=60
max_bitrate='unlimited'
video_codecs=['h264']
audio_codecs=['aac']
cached_higher='accept'
cached_lower='upgrade'`
	understated := strings.Replace(combinedHigh, "1080", "720", 1)
	unknown := strings.Replace(combinedHigh, `"height":1080,`, "", 1)
	overstated := strings.Replace(combinedHigh, "/high", "/low", 1)

	t.Run("inspect", func(t *testing.T) {
		s, token := fixtureServer(t, origin, temporaryCache, never)
		body := privateRequest(t, s, token, "POST", "/inspect", map[string]any{"url": direct, "resolve": true}, 200)
		var preview struct{ Height int }
		if err := json.Unmarshal(body, &preview); err != nil || preview.Height != 1080 {
			t.Fatalf("direct preview: %s, %v", body, err)
		}
	})
	for _, tc := range []struct {
		name, formats, config string
		limit, status         int
	}{
		{"direct/request", "", "", 720, 422},
		{"direct/rule", "", ceiling, 0, 422},
		{"direct/deny", "", deny, 0, 403},
		{"hosted/request", understated, "", 720, 422},
		{"hosted/rule", understated, ceiling, 0, 422},
		{"hosted/conditional", understated, conditional, 0, 422},
		{"hosted/deny", understated, deny, 0, 403},
		{"hosted/unknown", unknown, "", 720, 422},
		{"hosted/minimum", overstated, hdOnly, 0, 422},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, token := fixtureServer(t, origin, temporaryCache, never, tc.config)
			raw := direct
			if tc.formats != "" {
				hostedFormats(t, s, tc.formats)
				raw = watchURL
			}
			for _, player := range []string{"avpro", "unity", "web"} {
				t.Run(player, func(t *testing.T) {
					body := privateRequest(t, s, token, "POST", "/resolve", api.ResolveRequest{URL: raw, Player: player, MaxHeight: tc.limit}, tc.status)
					var result struct{ Error api.Error }
					if err := json.Unmarshal(body, &result); err != nil || tc.status == 422 && result.Error.Code != "no_compatible_format" {
						t.Fatalf("wrong rejection: %s, %v", body, err)
					}
				})
			}
			if len(s.sessionList()) != 0 || s.pool.temporary.Load() != 0 {
				t.Fatal("rejected media retained a ticket or reservation")
			}
		})
	}
	t.Run("fallback", func(t *testing.T) {
		s, token := fixtureServer(t, origin, temporaryCache, never)
		hostedFormats(t, s, understated+","+combinedLow)
		for _, player := range []string{"avpro", "unity"} {
			body := privateRequest(t, s, token, "POST", "/resolve", api.ResolveRequest{URL: watchURL, Player: player, MaxHeight: 720}, 200)
			var res api.Resolution
			if err := json.Unmarshal(body, &res); err != nil {
				t.Fatal(err)
			}
			if w := getStream(s, res.PlaybackURL); w.Code != 200 || !bytes.Equal(w.Body.Bytes(), files["/low"]) {
				t.Fatalf("%s did not fall back to the compatible 360p file: HTTP %d", player, w.Code)
			}
			privateRequest(t, s, token, "DELETE", "/sessions/"+res.SessionID, nil, 204)
		}
	})
	t.Run("recheck pinned cache", func(t *testing.T) {
		pinned := sampleMovie(t)
		s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/low" {
				http.ServeContent(w, r, "movie.mp4", time.Time{}, bytes.NewReader(pinned))
				return
			}
			origin.ServeHTTP(w, r)
		}), "[cache]\npolicy='manual'", never, "[[rules]]\nname='limit'\nmatch.height_gt=720\nmax_height=360")
		id := cacheLow(t, s)
		if v, err := s.library.Get(id); err != nil || v.Height != 480 {
			t.Fatal("expected pinned 480p file", v.Height, err)
		}
		hostedFormats(t, s, understated)
		for _, player := range []string{"avpro", "unity"} {
			privateRequest(t, s, token, "POST", "/resolve", api.ResolveRequest{URL: watchURL, Player: player}, 422)
		}
		if len(s.pool.tasks) != 0 {
			t.Fatal("forbidden cached fallback still held")
		}
		s.resolver.Close()
		hostedFormats(t, s, understated+","+strings.Replace(combinedLow, "/low", "/low.mp4", 1))
		for _, player := range []string{"avpro", "unity"} {
			res := resolvePlayer(t, s, token, watchURL, player)
			if w := getStream(s, res.PlaybackURL); w.Code != 200 || !bytes.Equal(w.Body.Bytes(), files["/low"]) {
				t.Fatalf("%s: invalid cache floor suppressed 360p alternative", player)
			}
			privateRequest(t, s, token, "DELETE", "/sessions/"+res.SessionID, nil, 204)
		}
	})
	t.Run("job", func(t *testing.T) {
		s, _ := fixtureServer(t, origin, never, ceiling)
		hostedFormats(t, s, understated)
		for _, raw := range []string{direct, watchURL} {
			id, err := s.runJob(t.Context(), jobs.Job{Scope: "public"}, raw, func(int64, int64) {})
			var problem *api.Error
			if id != "" || !errors.As(err, &problem) || problem.Status != 422 || problem.Code != "no_compatible_format" {
				t.Fatalf("over-limit download: id=%q err=%v", id, err)
			}
		}
		noPersistentMedia(t, s)
	})
	for _, tc := range []struct {
		name, raw, formats, config string
		limit, want                int
	}{
		{"direct", direct, "", "", 720, 720},
		{"rule", direct, "", ceiling, 0, 720},
		{"unknown", "http://media.example.org/tail.mp4", "", "", 720, 720},
		{"hosted", watchURL, understated, "", 720, 720},
		{"no upscale", watchURL, overstated, "", 0, 360},
	} {
		t.Run("always/"+tc.name, func(t *testing.T) {
			s, token := fixtureServer(t, origin, temporaryCache, always, tc.config)
			if tc.formats != "" {
				hostedFormats(t, s, tc.formats)
			}
			body := privateRequest(t, s, token, "POST", "/resolve", api.ResolveRequest{URL: tc.raw, Player: "unity", MaxHeight: tc.limit}, 200)
			var res api.Resolution
			if err := json.Unmarshal(body, &res); err != nil {
				t.Fatal(err)
			}
			w := getStream(s, res.PlaybackURL)
			if w.Code != 200 {
				t.Fatalf("playback: HTTP %d", w.Code)
			}
			probe := exec.CommandContext(t.Context(), "ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=height", "-of", "csv=p=0", "pipe:0")
			probe.Stdin = w.Body
			out, err := probe.CombinedOutput()
			if err != nil || strings.TrimSpace(string(out)) != strconv.Itoa(tc.want) {
				t.Fatalf("expected %dp, ffprobe: %q, %v", tc.want, out, err)
			}
			body = privateRequest(t, s, token, "GET", "/sessions", nil, 200)
			var page api.Page[struct {
				ID     string
				Height int
			}]
			if err := json.Unmarshal(body, &page); err != nil || len(page.Items) != 1 || page.Items[0].ID != res.SessionID || page.Items[0].Height != tc.want {
				t.Fatalf("session does not describe the encoded output: %+v, %v", page.Items, err)
			}
		})
	}
}

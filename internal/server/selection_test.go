package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"vrcvh/internal/api"
	"vrcvh/internal/jobs"
	"vrcvh/internal/resolver"
)

const watchURL = "http://media.example.org/watch"
const splitHigh = `{"format_id":"picture","ext":"mp4","url":"http://media.example.org/video","height":1080,"vcodec":"avc1.640028","acodec":"none"},{"format_id":"sound","ext":"m4a","url":"http://media.example.org/audio","vcodec":"none","acodec":"mp4a.40.2"}`
const splitMiddle = `{"format_id":"middle","ext":"mp4","url":"http://media.example.org/middle","height":720,"vcodec":"avc1.64001f","acodec":"none"}`
const combinedLow = `{"format_id":"combined","ext":"mp4","url":"http://media.example.org/low","height":360,"vcodec":"h264","acodec":"aac"}`
const combinedHigh = `{"format_id":"higher","ext":"mp4","url":"http://media.example.org/high","height":1080,"vcodec":"avc1","acodec":"mp4a"}`

// Feed deterministic extractor metadata through the normal child-process boundary.
func hostedFormats(t *testing.T, s *Server, formats string) {
	t.Helper()
	hostedDuration(t, s, formats, "1")
}

func hostedDuration(t *testing.T, s *Server, formats, duration string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX shell")
	}
	tools := s.C.Tools
	tools.YtDlp = filepath.Join(t.TempDir(), "extract")
	body := "#!/bin/sh\ncat <<'EOF'\n" + `{"id":"movie","extractor":"hosted","duration":` + duration + `,"formats":[` + formats + "]}\nEOF\n"
	if err := os.WriteFile(tools.YtDlp, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	s.resolver = resolver.New(tools, s.workDir())
}

func cacheLow(t *testing.T, s *Server) string {
	t.Helper()
	hostedFormats(t, s, combinedLow)
	id, err := s.runJob(t.Context(), jobs.Job{Scope: "public"}, watchURL, func(int64, int64) {})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestInteractiveLocalRules(t *testing.T) {
	movie := sampleMovie(t)
	var calls atomic.Int32
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path == "/watch" {
			w.Header().Set("Content-Type", "text/html")
			return
		}
		http.ServeContent(w, r, "movie.mp4", time.Time{}, bytes.NewReader(movie))
	}))
	id := cacheLow(t, s)
	before := calls.Load()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"cache_only", "serve_local"} {
		doc := "[[rules]]\nname='local'\nmatch.host='media.example.org'\naction='" + action + "'\n"
		if action == "serve_local" {
			doc += "local_id='" + id + "'\n"
		}
		local, err := New(fixtureConfig(t, filepath.Dir(s.C.Storage.Data), doc), token)
		if err != nil {
			t.Fatal(err)
		}
		local.newRoute = s.newRoute
		res := resolvePlayer(t, local, token, watchURL, "unity")
		if w := getStream(local, res.PlaybackURL); !bytes.Equal(w.Body.Bytes(), movie) || calls.Load() != before {
			t.Fatalf("%s fetched upstream or served different bytes", action)
		}
		privateRequest(t, local, token, "POST", "/resolve", api.ResolveRequest{URL: watchURL, Player: "unity", MaxHeight: 360}, 404)
		if err := local.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPlaybackDiagnostics(t *testing.T) {
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/watch":
			w.Header().Set("Content-Type", "text/html")
		case "/video":
			w.WriteHeader(http.StatusOK)
		case "/audio":
			http.ServeContent(w, r, "audio.m4a", time.Time{}, bytes.NewReader([]byte("audio")))
		case "/low":
			http.ServeContent(w, r, "movie.mp4", time.Time{}, bytes.NewReader([]byte("low")))
		default:
			t.Error("unexpected request", r.URL.Path)
		}
	}), temporaryCache)
	hostedFormats(t, s, splitHigh+","+combinedLow)
	raw := privateRequest(t, s, token, "POST", "/inspect", map[string]any{"url": watchURL, "resolve": true, "player": "unity"}, 200)
	var preview struct {
		Stage, Route string
		Height       int
	}
	if err := json.Unmarshal(raw, &preview); err != nil || preview.Stage != "preliminary" || preview.Route != "virtual_mp4" || preview.Height != 1080 || len(s.pool.sessions) != 0 {
		t.Fatal("inspect must report a candidate without issuing a ticket", err)
	}
	resolvePlayer(t, s, token, watchURL, "unity")
	body := privateRequest(t, s, token, "GET", "/sessions", nil, 200)
	var sessions api.Page[struct {
		Route  string
		Height int
		Reason string `json:"fallback_reason"`
	}]
	if err := json.Unmarshal(body, &sessions); err != nil || len(sessions.Items) != 1 {
		t.Fatal("session diagnostics unavailable", err)
	}
	item := sessions.Items[0]
	if item.Route != "direct" || item.Height != 360 || item.Reason != "range_unavailable" {
		t.Fatalf("prepared session did not explain fallback: %+v", item)
	}
	for _, secret := range []string{token, "http://", "/video", "picture", s.workDir()} {
		if bytes.Contains(body, []byte(secret)) || bytes.Contains(raw, []byte(secret)) {
			t.Fatal("diagnostics exposed a private capability")
		}
	}
}

func TestPreparationFallback(t *testing.T) {
	for _, mode := range []string{"timeout", "ignore-range", "unavailable"} {
		t.Run(mode, func(t *testing.T) {
			var pages, probes atomic.Int32
			s, _ := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/watch":
					pages.Add(1)
					w.Header().Set("Content-Type", "text/html")
				case "/video":
					probes.Add(1)
					switch mode {
					case "timeout":
						<-r.Context().Done()
					case "ignore-range":
						w.WriteHeader(200)
					default:
						w.WriteHeader(503)
					}
				case "/audio":
					http.ServeContent(w, r, "audio.m4a", time.Time{}, bytes.NewReader([]byte("audio")))
				case "/low":
					http.ServeContent(w, r, "movie.mp4", time.Time{}, bytes.NewReader([]byte("ready")))
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
				}
			}), temporaryCache)
			formats := splitHigh + "," + combinedLow
			if mode == "timeout" {
				formats += "," + splitMiddle
			}
			hostedFormats(t, s, formats)
			ctx, cancel := context.WithTimeout(t.Context(), fallbackReserve+300*time.Millisecond)
			tr, input, err := s.obtain(ctx, api.ResolveRequest{URL: watchURL, Player: "unity"}, "wrapper", false, "")
			cancel()
			if err != nil {
				t.Fatal(err)
			}
			res, err := s.issue(t.Context(), tr, input)
			if err != nil {
				t.Fatal(err)
			}
			wantProbes := int32(1)
			if mode == "unavailable" {
				wantProbes = 3
			}
			if w := getStream(s, res.PlaybackURL); w.Code != 200 || w.Body.String() != "ready" || pages.Load() != 1 || probes.Load() != wantProbes {
				t.Fatalf("fallback: %d %q pages=%d probes=%d", w.Code, w.Body, pages.Load(), probes.Load())
			}
		})
	}
}

func TestVirtualQualityStep(t *testing.T) {
	files := splitMovie(t)
	middle, err := exec.CommandContext(t.Context(), "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=15:duration=1",
		"-c:v", "libx264", "-threads", "2", "-preset", "veryfast", "-movflags", "+empty_moov+default_base_moof", "-f", "mp4", "pipe:1").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, player string
		want         int
	}{
		{"middle", "unity", 720}, {"direct-failed", "unity", 720}, {"both-failed", "unity", 360}, {"audio-range", "avpro", 360},
		{"audio-index", "avpro", 360}, {"pinned", "unity", 360}, {"high-minimum", "unity", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pages, high, mid, low, audio atomic.Int32
			s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data := files[r.URL.Path]
				probe := r.Header.Get("Range") == "bytes=0-4095"
				switch r.URL.Path {
				case "/watch":
					pages.Add(1)
					w.Header().Set("Content-Type", "text/html")
					return
				case "/high":
					high.Add(1)
					w.WriteHeader(503)
					return
				case "/video":
					if probe {
						high.Add(1)
					}
					if tc.name != "audio-range" && tc.name != "audio-index" {
						w.WriteHeader(200)
						return
					}
				case "/middle":
					if probe {
						mid.Add(1)
					}
					if tc.want != 720 {
						w.WriteHeader(503)
						return
					}
					data = middle
				case "/audio":
					if probe {
						audio.Add(1)
					}
					switch tc.name {
					case "audio-range":
						w.WriteHeader(200)
						return
					case "audio-index":
						data = []byte("bad audio index")
					}
				case "/low":
					low.Add(1)
				default:
					t.Errorf("unexpected third candidate: %s", r.URL.Path)
					http.NotFound(w, r)
					return
				}
				http.ServeContent(w, r, "track.mp4", time.Time{}, bytes.NewReader(data))
			}), "[cache]\npolicy='manual'")
			var id string
			if tc.name == "pinned" {
				id = cacheLow(t, s)
			}
			beforePages, beforeLow := pages.Load(), low.Load()
			const extra = `{"format_id":"another","ext":"mp4","url":"http://media.example.org/another","height":480,"vcodec":"h264","acodec":"none"}`
			formats := splitHigh + "," + splitMiddle + "," + extra + "," + combinedLow
			if tc.name == "direct-failed" {
				formats += "," + combinedHigh
			}
			hostedFormats(t, s, formats)
			if tc.want == 0 {
				privateRequest(t, s, token, "POST", "/resolve", api.ResolveRequest{URL: watchURL, Player: tc.player, Quality: "high"}, 502)
			} else {
				res := resolvePlayer(t, s, token, watchURL, tc.player)
				tr := s.pool.sessions[res.SessionID].task
				if _, height := tr.representation(); height != tc.want || id != "" && tr.v.ID != id {
					t.Fatalf("wrong replacement: height=%d, id=%s", height, tr.v.ID)
				}
				if got := getStream(s, res.PlaybackURL); got.Code != 200 || got.Body.Len() == 0 {
					t.Fatalf("prepared ticket did not play: %d", got.Code)
				}
			}
			wantMid := int32(1)
			if tc.want != 720 {
				wantMid = 3
			}
			if tc.name == "audio-range" || tc.name == "audio-index" {
				wantMid = 0
				if audio.Load() != 1 {
					t.Fatalf("shared audio probes: %d", audio.Load())
				}
			}
			wantHigh := int32(1)
			if tc.name == "direct-failed" {
				wantHigh = 4
			} // 3 combined attempts, then the split 1080p track
			// A rejected audio probe can cancel video before it reaches the handler.
			gotHigh := high.Load()
			if pages.Load() != beforePages+1 || gotHigh != wantHigh && !(tc.name == "audio-range" && gotHigh == 0) || mid.Load() != wantMid {
				t.Fatalf("extractions=%d, high=%d, middle=%d", pages.Load()-beforePages, high.Load(), mid.Load())
			}
			if (tc.want != 360 || id != "") && low.Load() != beforeLow {
				t.Fatal("downloaded a forbidden, redundant or cached fallback")
			}
		})
	}
}

func TestPreparationCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s, _ := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/watch":
			w.Header().Set("Content-Type", "text/html")
		case "/video":
			cancel()
			<-r.Context().Done()
		case "/audio":
			http.ServeContent(w, r, "audio.m4a", time.Time{}, bytes.NewReader([]byte("audio")))
		default:
			t.Error("attempted fallback after viewer left")
		}
	}), temporaryCache)
	hostedFormats(t, s, splitHigh+","+splitMiddle+","+combinedLow)
	_, _, err := s.obtain(ctx, api.ResolveRequest{URL: watchURL, Player: "unity"}, "wrapper", false, "")
	if !errors.Is(err, context.Canceled) || len(s.pool.tasks) != 0 {
		t.Fatal("canceled preparation leaked a transfer", err)
	}
}

func TestPreparationRevokedGeneration(t *testing.T) {
	profile := make(chan string, 1)
	s, _ := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/watch":
			w.Header().Set("Content-Type", "text/html")
		case "/audio":
			http.ServeContent(w, r, "audio.m4a", time.Time{}, bytes.NewReader([]byte("audio")))
		case "/video":
			if err := os.Remove(<-profile); err != nil {
				t.Error(err)
			}
			w.WriteHeader(503)
		default:
			t.Error("attempted another track after credentials were revoked")
			w.WriteHeader(403)
		}
	}), temporaryCache, defaultProfile(t, "private"))
	profile <- s.C.Profiles["media"].Source
	close(profile)
	hostedFormats(t, s, splitHigh+","+splitMiddle+","+combinedLow)
	_, _, err := s.obtain(t.Context(), api.ResolveRequest{URL: watchURL, Player: "unity"}, "wrapper", false, "")
	var status *api.Error
	if !errors.As(err, &status) || status.Status != 403 && status.Status != 404 {
		t.Fatalf("profile revocation did not stop preparation: %v", err)
	}
}

func TestPreparationDenial(t *testing.T) {
	movie := sampleMovie(t)
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/watch" {
			w.Header().Set("Content-Type", "text/html")
			return
		}
		http.ServeContent(w, r, "movie.mp4", time.Time{}, bytes.NewReader(movie))
	}), "[[rules]]\nname='blocked'\naction='deny'\nmatch.height_gt=720")
	cacheLow(t, s)
	hostedFormats(t, s, splitHigh+","+combinedLow)
	privateRequest(t, s, token, "POST", "/resolve", api.ResolveRequest{URL: watchURL, Player: "unity"}, 403)
	if len(s.pool.tasks) != 0 {
		t.Fatal("retained cache reference after denial")
	}
}

func TestInteractiveCacheChoice(t *testing.T) {
	movie := sampleMovie(t)
	hd := heightMovie(t, 1080)
	var low, high, pages atomic.Int32
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/watch":
			pages.Add(1)
			w.Header().Set("Content-Type", "text/html")
			return
		case "/low":
			low.Add(1)
		case "/high":
			high.Add(1)
			http.ServeContent(w, r, "hd.mp4", time.Time{}, bytes.NewReader(hd))
			return
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		http.ServeContent(w, r, "movie.mp4", time.Time{}, bytes.NewReader(movie))
	}), "[cache]\npolicy='manual'")
	id := cacheLow(t, s)
	before := low.Load()
	hostedFormats(t, s, combinedLow+","+combinedHigh)
	privateRequest(t, s, token, "POST", "/resolve", api.ResolveRequest{URL: watchURL, Player: "unity", MaxHeight: 720}, 200)
	if low.Load() != before || high.Load() != 0 || pages.Load() != 2 {
		t.Fatal("redownloaded lower quality or exceeded player ceiling")
	}
	res := resolvePlayer(t, s, token, watchURL, "unity")
	if high.Load() != 1 || low.Load() != before || s.pool.sessions[res.SessionID].task.v.ID == id {
		t.Fatal("did not synchronously upgrade")
	}
	if list, err := s.queue.List(); err != nil || len(list) != 0 {
		t.Fatal("queued duplicate upgrade", err)
	}
}

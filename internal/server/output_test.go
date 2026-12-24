package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"vrcvh/internal/api"
	"vrcvh/internal/jobs"
	"vrcvh/internal/quality"
	"vrcvh/internal/rules"
)

const unknownMKV = `{"format_id":"mux","ext":"mkv","url":"http://media.example.org/input","vcodec":"h264","acodec":"aac"}`

func outputOrigin(t *testing.T, size, video, audio string, cached []byte) http.Handler {
	t.Helper()
	data, err := exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-v", "error",
		"-f", "lavfi", "-i", "color=size="+size+":rate=10:duration=1",
		"-f", "lavfi", "-i", "sine=sample_rate=48000:duration=1",
		"-c:v", video, "-threads", "2", "-c:a", audio, "-f", "matroska", "pipe:1").Output()
	if err != nil {
		t.Fatal(err)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/watch":
			w.Header().Set("Content-Type", "text/html")
		case "/input":
			w.Header().Set("ETag", `"mkv"`)
			http.ServeContent(w, r, "input.mkv", time.Time{}, bytes.NewReader(data))
		case "/low":
			http.ServeContent(w, r, "low.mp4", time.Time{}, bytes.NewReader(cached))
		default:
			http.NotFound(w, r)
		}
	})
}

func checkEncodedHeight(t *testing.T, s *Server, segment []byte, height int) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=height", "-of", "csv=p=0", "pipe:0")
	cmd.Stdin = bytes.NewReader(segment)
	out, err := cmd.CombinedOutput()
	if err != nil || len(out) == 0 {
		t.Fatalf("no encoded video: %q, %v", out, err)
	}
	for _, got := range strings.Fields(string(out)) {
		if got != strconv.Itoa(height) {
			t.Fatalf("wanted %dp, encoded %q", height, out)
		}
	}
	if rows := s.sessionList(); len(rows) != 1 || rows[0]["route"] != "ffmpeg_hls" || rows[0]["height"] != height {
		t.Fatalf("session does not describe encoded bytes: %+v", rows)
	}
}

func TestHeightGeneratedHLS(t *testing.T) {
	for _, audio := range []string{"aac", "ac3"} {
		t.Run(audio, func(t *testing.T) {
			s, token := fixtureServer(t, outputOrigin(t, "1920x1080", "libx264", audio, nil), temporaryCache)
			hostedFormats(t, s, strings.Replace(unknownMKV, "aac", audio, 1))
			body := privateRequest(t, s, token, "POST", "/resolve", api.ResolveRequest{URL: watchURL, Player: "avpro", MaxHeight: 720}, 200)
			var res api.Resolution
			if err := json.Unmarshal(body, &res); err != nil {
				t.Fatal(err)
			}
			checkEncodedHeight(t, s, firstHLSResource(t, s, res.PlaybackURL, token), 720)
		})
	}
}

func TestHeightMeasuredSelection(t *testing.T) {
	cached := sampleMovie(t)
	origin := outputOrigin(t, "640x360", "libvpx-vp9", "aac", cached)
	format := strings.Replace(unknownMKV, "h264", "vp9", 1)
	for _, player := range []string{"avpro", "web"} {
		t.Run(player, func(t *testing.T) {
			s, token := fixtureServer(t, origin, temporaryCache)
			hostedFormats(t, s, format)
			res := resolvePlayer(t, s, token, watchURL, player)
			if player == "web" {
				checkEncodedHeight(t, s, firstHLSResource(t, s, res.PlaybackURL, token), 360)
			}
			segment := getStream(s, strings.TrimSuffix(res.PlaybackURL, "master.m3u8")+"target-0.ts")
			checkEncodedHeight(t, s, segment.Body.Bytes(), 360)
		})
	}
	t.Run("cache", func(t *testing.T) {
		s, token := fixtureServer(t, origin)
		cacheLow(t, s)
		hostedFormats(t, s, format)
		res := resolvePlayer(t, s, token, watchURL, "avpro")
		if rows := s.sessionList(); len(rows) != 1 || rows[0]["route"] != "cache" || rows[0]["height"] != 480 || !bytes.Equal(getStream(s, res.PlaybackURL).Body.Bytes(), cached) {
			t.Fatalf("360p displaced ready 480p: %+v", rows)
		}
	})
}

func TestHeightRemuxLimits(t *testing.T) {
	const ceiling = "[[rules]]\nname='ceiling'\nmatch.host='media.example.org'\nmax_height=720"
	for _, size := range []string{"1920x1080", "320x180"} {
		t.Run(size, func(t *testing.T) {
			s, token := fixtureServer(t, outputOrigin(t, size, "libx264", "aac", nil), ceiling, "[transcode]\nmode='never'")
			hostedFormats(t, s, unknownMKV)
			body := privateRequest(t, s, token, "POST", "/resolve", api.ResolveRequest{URL: watchURL, Player: "unity"}, 422)
			if !bytes.Contains(body, []byte("no_compatible_format")) {
				t.Fatalf("wrong rejection %s", body)
			}
			_, err := s.runJob(t.Context(), jobs.Job{Scope: "public"}, watchURL, func(int64, int64) {})
			var problem *api.Error
			if !errors.As(err, &problem) || problem.Code != "no_compatible_format" {
				t.Fatalf("download accepted out-of-policy remux: %v", err)
			}
			noPersistentMedia(t, s)
		})
	}
}

func TestHeightCachedRemux(t *testing.T) {
	movie := sampleMovie(t)
	s, _ := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/watch" {
			w.Header().Set("Content-Type", "text/html")
			return
		}
		http.ServeContent(w, r, "movie.mp4", time.Time{}, bytes.NewReader(movie))
	}))
	v, err := s.library.Get(cacheLow(t, s))
	if err != nil {
		t.Fatal(err)
	}
	input := rules.Input{Player: "unity"}
	c := quality.Choice{Name: "test", Remux: true, MinHeight: 360, TargetHeight: 720, MaxHeight: 720}
	tr, _, err := s.processCached(t.Context(), v, input, c)
	if err != nil {
		t.Fatal(err)
	}
	defer s.release(tr)
	for _, limit := range []int{360, 720} {
		c.MinHeight, c.TargetHeight, c.MaxHeight = limit, limit, limit
		_, _, err := s.processCached(t.Context(), v, input, c)
		var problem *api.Error
		if !errors.As(err, &problem) || problem.Code != "no_compatible_format" {
			t.Fatalf("cached remux outside %dp accepted: %v", limit, err)
		}
	}
}

func TestMediaGeneratedSegmentReservation(t *testing.T) {
	s, token := fixtureServer(t, outputOrigin(t, "640x360", "libx264", "aac", nil), "[cache]\npolicy='always'\nmin_free_space='0'\nmax_size='4MiB'")
	hostedFormats(t, s, unknownMKV)
	res := resolvePlayer(t, s, token, watchURL, "avpro")
	segment := firstHLSResource(t, s, res.PlaybackURL, token)
	jobs, err := s.queue.List()
	if err != nil || len(jobs) != 1 {
		t.Fatal(jobs, err)
	}
	if err := s.startWorkers(); err != nil {
		t.Fatal(err)
	}
	id := privateReady(t, s, token, jobs[0].ID)
	v, err := s.library.Get(id)
	if err != nil || v.Height != 360 {
		t.Fatal(v, err)
	}
	if err := s.library.Pin(id, true); err != nil {
		t.Fatal(err)
	}
	free := s.C.Settings.Int("cache.max_size") - v.Bytes
	if s.library.Reserve(free-int64(len(segment))+1) == nil || s.library.Reserve(free-int64(len(segment))) != nil {
		t.Fatal("generated TS charge lost or duplicated at publication")
	}
	if !bytes.Equal(segment, firstHLSResource(t, s, res.PlaybackURL, token)) {
		t.Fatal("generated segment changed after publication")
	}
	privateRequest(t, s, token, "DELETE", "/sessions/"+res.SessionID, nil, 204)
	if err := s.library.Reserve(free); err != nil {
		t.Fatal("generated segment charge outlived its ticket", err)
	}
}

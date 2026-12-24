package server

import (
	"bytes"
	"net/http"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"vrcvh/internal/api"
	"vrcvh/internal/quality"
	"vrcvh/internal/resolver"
	"vrcvh/internal/rules"
)

func TestMediaSplitVODStartsBeforeAssembly(t *testing.T) {
	video, err := exec.CommandContext(t.Context(), "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=5", "-t", "1", "-c:v", "libx264", "-f", "mpegts", "pipe:1").Output()
	if err != nil {
		t.Fatal(err)
	}
	audio := sampleMovie(t)
	var fetched atomic.Bool
	s, _ := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/video.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:1\n#EXTINF:1,\npart.ts\n#EXT-X-ENDLIST\n"))
		case "/part.ts":
			fetched.Store(true)
			w.Write(video)
		case "/audio.mp4":
			http.ServeContent(w, r, "audio.mp4", time.Time{}, bytes.NewReader(audio))
		default:
			http.NotFound(w, r)
		}
	}), temporaryCache)
	p, err := s.plan(rules.Input{URL: "http://media.example.org/video.m3u8", Player: "avpro"})
	if err != nil {
		t.Fatal(err)
	}
	up, _, err := s.extract(t.Context(), p, "")
	if err != nil {
		t.Fatal(err)
	}
	// A hosted video-only manifest paired with a separate range-capable file.
	up.Source.Extractor = "hosted"
	up.Source.Formats[0].AudioCodec = "none"
	up.Source.Formats = append(up.Source.Formats, resolver.Format{
		ID: "audio", URL: "http://media.example.org/audio.mp4", Protocol: "http",
		Ext: "mp4", AudioCodec: "aac", VideoCodec: "none",
	})
	choice, _, err := s.choices(up.Source.Formats, api.ResolveRequest{Player: p.Input.Player}, p.Decision, quality.Playback, false, false)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := s.newTransfer(t.Context(), up, choice, false)
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.issue(t.Context(), tr, playback{input: p.Input})
	if err != nil {
		t.Fatal(err)
	}
	if fetched.Load() {
		t.Fatal("downloaded video before issuing the playback ticket")
	}
	segment := firstHLSResource(t, s, res.PlaybackURL, fixtureToken)
	probe := exec.CommandContext(t.Context(), "ffprobe", "-v", "error", "-show_entries", "stream=codec_name", "-of", "csv=p=0", "pipe:0")
	probe.Stdin = bytes.NewReader(segment)
	codecs, err := probe.Output()
	if err != nil || !bytes.Contains(codecs, []byte("h264")) || !bytes.Contains(codecs, []byte("aac")) {
		t.Fatalf("first segment: codecs %q, %v", codecs, err)
	}
}

func TestAVProMandatoryProcessing(t *testing.T) {
	files := splitMovie(t)
	var payload atomic.Int32
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/watch" {
			w.Header().Set("Content-Type", "text/html")
			return
		}
		if r.Header.Get("Range") != "bytes=0-4095" {
			payload.Add(1)
		}
		http.ServeContent(w, r, "track.mp4", time.Time{}, bytes.NewReader(files[r.URL.Path]))
	}), temporaryCache, "[transcode]\nmode='always'")
	hostedFormats(t, s, splitHigh)
	res := resolvePlayer(t, s, token, watchURL, "avpro")
	before := payload.Load()
	if before == 0 || !strings.HasSuffix(res.PlaybackURL, "/master.m3u8") {
		t.Fatal("mandatory AVPro processing bypassed first segment preparation")
	}
	if len(firstHLSResource(t, s, res.PlaybackURL, token)) == 0 || payload.Load() != before {
		t.Fatal("first segment not reusable")
	}
	if rows := s.sessionList(); len(rows) != 1 || rows[0]["route"] != "ffmpeg_hls" || rows[0]["height"] != 1080 {
		t.Fatal("missing prepared route")
	}
}

func TestAVProUnsupportedIndex(t *testing.T) {
	files := splitMovie(t)
	// Preserve the video and offsets. An unknown optional sample-entry box
	// is outside the virtual parser's allowlist but playable by FFmpeg.
	files["/video"] = bytes.Replace(files["/video"], []byte("pasp"), []byte("Xtra"), 1)
	for _, mode := range []string{"auto", "never"} {
		t.Run(mode, func(t *testing.T) {
			var pages, low, payload atomic.Int32
			s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/watch":
					pages.Add(1)
					w.Header().Set("Content-Type", "text/html")
					return
				case "/low":
					low.Add(1)
				case "/video", "/audio":
					if r.Header.Get("Range") != "bytes=0-4095" {
						payload.Add(1)
					}
				}
				http.ServeContent(w, r, "track.mp4", time.Time{}, bytes.NewReader(files[r.URL.Path]))
			}), temporaryCache, "[transcode]\nmode='"+mode+"'")
			hostedFormats(t, s, splitHigh+","+combinedLow)
			res := resolvePlayer(t, s, token, watchURL, "avpro")
			route, height := s.pool.sessions[res.SessionID].task.representation()
			if pages.Load() != 1 {
				t.Fatal("repeated extraction")
			}
			if mode == "never" {
				if route != "direct" || height != 360 {
					t.Fatalf("encoding disabled: %s %dp", route, height)
				}
				return
			}
			if route != "ffmpeg_hls" || height != 1080 || low.Load() != 0 {
				t.Fatalf("lost compatible processing route: %s %dp", route, height)
			}
			before := payload.Load()
			if len(firstHLSResource(t, s, res.PlaybackURL, token)) == 0 || payload.Load() != before {
				t.Fatal("first segment not verified and retained before ticket")
			}
		})
	}
}

func TestAVProMasterAndLive(t *testing.T) {
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		switch r.URL.Path {
		case "/master.m3u8":
			w.Write([]byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=1920x1080\nhigh.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=1280x720\nlive.m3u8\n"))
		case "/live.m3u8":
			w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:10,\nlive.ts\n"))
		case "/live.ts":
			w.Write([]byte("live"))
		default:
			t.Error("unexpected or over-limit request", r.URL.Path)
			w.WriteHeader(404)
		}
	}), "[transcode]\nmode='never'", "[[rules]]\nname='ceiling'\nmatch.host='media.example.org'\nmax_height=720")
	res := resolveFixture(t, s, token, "http://media.example.org/master.m3u8")
	if rows := s.sessionList(); len(rows) != 1 || rows[0]["route"] != "native_hls" || rows[0]["height"] != 720 || rows[0]["live"] != true {
		t.Fatalf("wrong live representation: %+v", rows)
	}
	if body := getStream(s, res.PlaybackURL).Body.String(); !strings.HasPrefix(body, "#EXTM3U") || strings.Contains(body, "live.ts") {
		t.Fatal("live stream was not localized")
	}
	privateRequest(t, s, token, "POST", "/resolve", api.ResolveRequest{URL: "http://media.example.org/live.m3u8", Player: "unity"}, 422)
	noPersistentMedia(t, s)
}

func TestMediaSegmentReservation(t *testing.T) {
	segment, err := exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "color=size=640x360:rate=10", "-f", "lavfi", "-i", "sine", "-t", "1", "-c:v", "libx264", "-threads", "1", "-c:a", "aac", "-f", "mpegts", "pipe:1").Output()
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/vod.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:1\n#EXTINF:1,\npart.ts\n#EXT-X-ENDLIST\n"))
		case "/part.ts":
			w.Header().Set("Content-Length", strconv.Itoa(len(segment)))
			if calls.Add(1) == 1 {
				w.Write(segment[:512])
				return
			}
			w.Write(segment)
		default:
			http.NotFound(w, r)
		}
	}), "[cache]\npolicy='always'\nmin_free_space='0'\nmax_size='4MiB'")
	res := resolveFixture(t, s, token, "http://media.example.org/vod.m3u8")
	if !bytes.Equal(firstHLSResource(t, s, res.PlaybackURL, token), segment) || calls.Load() != 2 {
		t.Fatal("failed retry", calls.Load())
	}
	limit := s.C.Settings.Int("cache.max_size")
	if err := s.library.Reserve(limit - int64(len(segment))); err != nil {
		t.Fatal("failed attempt retained disk", err)
	}
	jobs, err := s.queue.List()
	if err != nil || len(jobs) != 1 {
		t.Fatal(jobs, err)
	}
	if err := s.startWorkers(); err != nil {
		t.Fatal(err)
	}
	id := privateReady(t, s, token, jobs[0].ID)
	v, err := s.library.Get(id)
	if err != nil || v.State != "ready" {
		t.Fatal(v, err)
	}
	if err := s.library.Pin(id, true); err != nil {
		t.Fatal(err)
	}
	free := limit - v.Bytes
	if s.library.Reserve(free) == nil || s.library.Reserve(free-int64(len(segment))) != nil {
		t.Fatal("wrong segment charge after publication")
	}
	if !bytes.Equal(firstHLSResource(t, s, res.PlaybackURL, token), segment) || calls.Load() != 2 {
		t.Fatal("stream changed after publication")
	}
	privateRequest(t, s, token, "DELETE", "/sessions/"+res.SessionID, nil, 204)
	if err := s.library.Reserve(free); err != nil {
		t.Fatal("segment retained on close", err)
	}
}
func TestMediaLocalPlaylist(t *testing.T) {
	segment, err := exec.CommandContext(t.Context(), "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=128x72:rate=5", "-t", "2", "-c:v", "libx264", "-f", "mpegts", "pipe:1").Output()
	if err != nil {
		t.Fatal(err)
	}
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/vod.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\npart.ts?token=origin-secret\n#EXT-X-ENDLIST\n"))
		case "/part.ts":
			w.Write(segment)
		default:
			http.NotFound(w, r)
		}
	}))
	res := resolveFixture(t, s, token, "http://media.example.org/vod.m3u8")
	if !bytes.Equal(firstHLSResource(t, s, res.PlaybackURL, token), segment) {
		t.Fatal("passthrough changed the media segment")
	}
}

func firstHLSResource(t *testing.T, s *Server, address, token string) []byte {
	t.Helper()
	for depth := range 4 {
		w := getStream(s, address)
		if w.Code != 200 {
			t.Fatalf("resource returned %d: %s", w.Code, w.Body.String())
		}
		if !bytes.HasPrefix(w.Body.Bytes(), []byte("#EXTM3U")) {
			if depth == 0 {
				t.Fatal("expected a playlist before media")
			}
			return w.Body.Bytes()
		}
		if strings.Contains(w.Body.String(), "origin-secret") || strings.Contains(w.Body.String(), "example.org") || strings.Contains(w.Body.String(), token) {
			t.Fatal("playlist leaks upstream URL")
		}
		base, _ := url.Parse(address)
		found := false
		for line := range strings.SplitSeq(w.Body.String(), "\n") {
			if line != "" && !strings.HasPrefix(line, "#") {
				next, err := base.Parse(line)
				if err != nil || next.Host != base.Host {
					t.Fatal("foreign resource")
				}
				address = next.String()
				found = true
				break
			}
		}
		if !found {
			t.Fatal("missing playlist URI")
		}
	}
	t.Fatal("playlist recursion")
	return nil
}

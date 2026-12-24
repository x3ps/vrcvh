package server

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
	"vrcvh/internal/api"
)

func fragmentedTracks(t *testing.T, duration string) map[string][]byte {
	t.Helper()
	const flags = "+empty_moov+default_base_moof+global_sidx"
	cmd := exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-v", "error",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=24:duration="+duration,
		"-f", "lavfi", "-i", "sine=sample_rate=48000:duration="+duration,
		"-map", "0:v", "-c:v", "libx264", "-threads", "2", "-preset", "ultrafast", "-bf", "2", "-g", "12", "-sc_threshold", "0", "-movflags", flags+"+frag_keyframe", "video.mp4",
		"-map", "1:a", "-c:a", "aac", "-movflags", flags, "-frag_duration", "1000000", "audio.mp4")
	return generateLazyTracks(t, cmd)
}

func generateLazyTracks(t *testing.T, cmd *exec.Cmd) map[string][]byte {
	t.Helper()
	dir := t.TempDir()
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generating fragments: %v: %s", err, out)
	}
	files := make(map[string][]byte)
	for _, name := range []string{"video", "audio"} {
		data, err := os.ReadFile(filepath.Join(dir, name+".mp4"))
		if err != nil {
			t.Fatal(err)
		}
		files["/"+name] = data
	}
	return files
}

func lazyServer(t *testing.T, files map[string][]byte, settings string) (*Server, string) {
	t.Helper()
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/watch" {
			w.Header().Set("Content-Type", "text/html")
			return
		}
		w.Header().Set("ETag", `"stable"`)
		http.ServeContent(w, r, "track.mp4", time.Time{}, bytes.NewReader(files[r.URL.Path]))
	}), temporaryCache, settings)
	// The declared height deliberately differs from the MP4 dimensions.
	hostedFormats(t, s, splitHigh)
	return s, token
}

func checkLazyRoute(t *testing.T, s *Server, res api.Resolution, route string) {
	t.Helper()
	for _, row := range s.sessionList() {
		if row["id"] == res.SessionID {
			if row["route"] != route || row["height"] != 360 {
				t.Fatalf("expected %s at actual height, got %v", route, row)
			}
			return
		}
	}
	t.Fatal("missing session")
}

func checkLazyRanges(t *testing.T, s *Server, url string) {
	t.Helper()
	head := ticketRange(s, url, "HEAD", "")
	if head.Code != 200 || head.Body.Len() != 0 || head.Header().Get("Accept-Ranges") != "bytes" || head.Header().Get("Content-Type") != "video/mp4" {
		t.Fatal("bad HEAD", head.Code, head.Header())
	}
	suffix := ticketRange(s, url, "GET", "bytes=-37")
	full := getStream(s, url)
	body := full.Body.Bytes()
	if full.Code != 200 || len(body) < 37 || head.Header().Get("Content-Length") != strconv.Itoa(len(body)) || suffix.Code != 206 || !bytes.Equal(suffix.Body.Bytes(), body[len(body)-37:]) {
		t.Fatal("inconsistent HEAD, suffix or full MP4", head.Header(), suffix.Code, full.Code, len(body))
	}
	if w := ticketRange(s, url, "GET", fmt.Sprintf("bytes=%d-", len(body))); w.Code != 416 || w.Header().Get("Content-Range") != fmt.Sprintf("bytes */%d", len(body)) {
		t.Fatal("bad unsatisfiable range", w.Code, w.Header())
	}
	start := 0
	for _, name := range []string{"ftyp", "moov", "sidx", "moof", "mdat", "free", "moof"} {
		h, err := mp4.DecodeHeader(bytes.NewReader(body[start:]))
		if err != nil || h.Name != name || h.Size > uint64(len(body)-start) {
			t.Fatalf("expected %s at %d: %+v %v", name, start, h, err)
		}
		if name == "moof" || name == "mdat" || name == "free" {
			lo, hi := start-12, start+h.Hdrlen+12
			w := ticketRange(s, url, "GET", fmt.Sprintf("bytes=%d-%d", lo, hi-1))
			if w.Code != 206 || !bytes.Equal(w.Body.Bytes(), body[lo:hi]) || w.Header().Get("Content-Range") != fmt.Sprintf("bytes %d-%d/%d", lo, hi-1, len(body)) {
				t.Fatal("invalid range across", name, start, w.Code, w.Header())
			}
		}
		start += int(h.Size)
	}
}

func lazySegments(t *testing.T, s *Server, url string) []string {
	t.Helper()
	return playlistSegments(t, s, url, 25)
}

func playlistSegments(t *testing.T, s *Server, url string, count int) []string {
	t.Helper()
	w := getStream(s, url)
	text := w.Body.String()
	if w.Code != 200 || !strings.HasSuffix(url, "/master.m3u8") || strings.Contains(text, "://") || strings.Contains(text, "media.example.org") || !strings.Contains(text, `#EXT-X-MAP:URI="init.mp4"`) || !strings.HasSuffix(strings.TrimSpace(text), "#EXT-X-ENDLIST") {
		t.Fatal("invalid local VOD playlist", w.Code, text)
	}
	base := strings.TrimSuffix(url, "master.m3u8")
	var segments []string
	for _, line := range strings.Split(text, "\n") {
		if strings.HasSuffix(line, ".m4s") {
			segments = append(segments, base+line)
		}
	}
	if len(segments) != count || strings.Count(text, "#EXTINF:") != len(segments) {
		t.Fatal("missing video interval", text)
	}
	return segments
}

func TestLazySharedShortGOP(t *testing.T) {
	const flags = "+empty_moov+default_base_moof+global_sidx"
	cmd := exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-v", "error",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=60:duration=5",
		"-f", "lavfi", "-i", "sine=sample_rate=44100:duration=5",
		"-map", "0:v", "-c:v", "libx264", "-threads", "2", "-preset", "ultrafast", "-bf", "0",
		"-g", "180", "-sc_threshold", "0", "-force_key_frames", "expr:eq(n,60)+eq(n,61)",
		"-movflags", flags+"+frag_keyframe", "video.mp4",
		"-map", "1:a", "-c:a", "aac", "-movflags", flags, "-frag_duration", "700000", "audio.mp4")
	s, token := lazyServer(t, generateLazyTracks(t, cmd), "[transcode]\nmode='never'")
	a := resolvePlayer(t, s, token, watchURL, "avpro")
	b := resolvePlayer(t, s, token, watchURL, "avpro")
	checkLazyRoute(t, s, a, "lazy_hls")
	checkLazyRoute(t, s, b, "lazy_hls")
	if a.PlaybackURL == b.PlaybackURL || len(s.pool.tasks) != 1 {
		t.Fatal("expected independent tickets sharing one layout")
	}
	first := playlistSegments(t, s, a.PlaybackURL, 4)
	second := playlistSegments(t, s, b.PlaybackURL, 4)
	read := func(url string, tracks int) []byte {
		t.Helper()
		w := getStream(s, url)
		data := w.Body.Bytes()
		if w.Code != 200 || w.Header().Get("Content-Length") != strconv.Itoa(len(data)) {
			t.Fatal("incomplete HLS segment", w.Code, w.Header(), len(data))
		}
		r := bytes.NewReader(data)
		box, err := mp4.DecodeBox(0, r)
		moof, ok := box.(*mp4.MoofBox)
		if err != nil || !ok || len(moof.Trafs) != tracks {
			t.Fatalf("expected moof with %d tracks: %T, %v", tracks, box, err)
		}
		size := r.Len()
		h, err := mp4.DecodeHeader(r)
		if err != nil || h.Name != "mdat" || h.Size != uint64(size) || r.Len() == 0 {
			t.Fatal("invalid segment payload", h, err)
		}
		return data
	}
	// Seek back from the final GOP to frame 60. No AAC packet ends in
	// (1, 61/60]; the other ticket must still get both tracks at frame 61.
	read(first[3], 2)
	short := read(first[1], 1)
	next := read(second[2], 2)
	if !bytes.Equal(next, read(first[2], 2)) || !bytes.Equal(short, read(second[1], 1)) {
		t.Fatal("segment bytes changed between tickets")
	}
}

func TestLazyPlayback(t *testing.T) {
	t.Run("short", func(t *testing.T) {
		s, token := lazyServer(t, fragmentedTracks(t, "1.375"), "[transcode]\nmode='never'")
		checkLazyRoute(t, s, resolvePlayer(t, s, token, watchURL, "unity"), "virtual_mp4")
		checkLazyRoute(t, s, resolvePlayer(t, s, token, watchURL, "avpro"), "lazy_hls")
	})
	files := fragmentedTracks(t, "12.375")
	t.Run("players", func(t *testing.T) {
		s, token := lazyServer(t, files, "[transcode]\nmode='never'")
		u := resolvePlayer(t, s, token, watchURL, "unity")
		a := resolvePlayer(t, s, token, watchURL, "avpro")
		b := resolvePlayer(t, s, token, watchURL, "avpro")
		checkLazyRoute(t, s, u, "lazy_mp4")
		checkLazyRoute(t, s, a, "lazy_hls")
		if len(s.pool.tasks) != 2 || a.PlaybackURL == b.PlaybackURL || !strings.HasSuffix(u.PlaybackURL, "/media.mp4") {
			t.Fatal("expected isolated players and shared AVPro processing with separate tickets")
		}
		checkLazyRanges(t, s, u.PlaybackURL)
		segments := lazySegments(t, s, a.PlaybackURL)
		for _, name := range []string{"999999.m4s", "-1.m4s", "01.m4s", "media.mp4", "private.key"} {
			if getStream(s, strings.TrimSuffix(a.PlaybackURL, "master.m3u8")+name).Code != 404 {
				t.Fatal("unknown segment served", name)
			}
		}
		for _, url := range []string{segments[0], segments[len(segments)-1]} {
			w := getStream(s, url)
			data := w.Body.Bytes()
			for _, box := range []string{"moof", "mdat"} {
				h, err := mp4.DecodeHeader(bytes.NewReader(data))
				if err != nil || h.Name != box || h.Size > uint64(len(data)) {
					t.Fatal("bad HLS segment", h, err)
				}
				data = data[h.Size:]
			}
			if len(data) != 0 {
				t.Fatal("padded HLS segment")
			}
		}
		privateRequest(t, s, token, "DELETE", "/sessions/"+a.SessionID, nil, 204)
		if getStream(s, segments[0]).Code != 404 {
			t.Fatal("closed ticket still serves segments")
		}
		local := httptest.NewServer(s.Mux)
		defer local.Close()
		for _, res := range []api.Resolution{b, u} {
			url := local.URL + strings.TrimPrefix(res.PlaybackURL, s.C.Server.PublicURL)
			cmd := exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-v", "error", "-xerror", "-threads", "2", "-i", url, "-map", "0:v:0", "-map", "0:a:0", "-f", "null", "-")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("decoding %s: %v: %s", url, err, out)
			}
		}
		noPersistentMedia(t, s)
	})
	t.Run("disabled", func(t *testing.T) {
		s, token := lazyServer(t, files, "[playback]\nunity_lazy_mp4=false")
		checkLazyRoute(t, s, resolvePlayer(t, s, token, watchURL, "unity"), "virtual_mp4")
		checkLazyRoute(t, s, resolvePlayer(t, s, token, watchURL, "avpro"), "lazy_hls")
	})
	t.Run("forced-encoder", func(t *testing.T) {
		s, token := lazyServer(t, files, "[transcode]\nmode='always'")
		res := resolvePlayer(t, s, token, watchURL, "avpro")
		task := s.pool.sessions[res.SessionID].task
		if route, _ := task.representation(); route != "ffmpeg_hls" || !task.processing.options.TranscodeVideo || !task.processing.options.TranscodeAudio {
			t.Fatal("indexed inputs bypassed mandatory encoding", route)
		}
	})
	// Damage only the final fragment. Neither startup nor an unrelated segment
	// should need its sample table, but reading it must revoke both tickets.
	video := files["/video"]
	pos := bytes.LastIndex(video, []byte("trun"))
	if pos < 0 {
		t.Fatal("missing video sample table")
	}
	clear(video[pos+8 : pos+12])
	for _, player := range []string{"unity", "avpro"} {
		t.Run("late-"+player, func(t *testing.T) {
			s, token := lazyServer(t, files, "[transcode]\nmode='never'")
			a := resolvePlayer(t, s, token, watchURL, player)
			b := resolvePlayer(t, s, token, watchURL, player)
			if player == "avpro" {
				segments := lazySegments(t, s, a.PlaybackURL)
				if getStream(s, segments[0]).Code != 200 || getStream(s, segments[len(segments)-1]).Code < 400 {
					t.Fatal("expected only the final segment to fail")
				}
			} else {
				getStream(s, a.PlaybackURL)
			}
			if getStream(s, b.PlaybackURL).Code != 404 || len(s.pool.tasks) != 0 || s.pool.temporary.Load() != 0 {
				t.Fatal("failed layout still active")
			}
		})
	}
}

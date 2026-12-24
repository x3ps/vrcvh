package server

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
	"vrcvh/internal/api"
	"vrcvh/internal/jobs"
)

func splitMovie(t *testing.T) map[string][]byte {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=1920x1080:rate=15:duration=1", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=1",
		"-map", "0:v", "-c:v", "libx264", "-threads", "2", "-preset", "veryfast", "-bf", "2", "-movflags", "+empty_moov+default_base_moof+global_sidx", "-frag_duration", "200000", "video.mp4",
		"-map", "1:a", "-c:a", "aac", "-b:a", "192k", "-movflags", "+faststart", "audio.mp4",
		"-map", "0:v", "-map", "1:a", "-vf", "scale=640:360", "-c:v", "libx264", "-threads", "1", "-c:a", "aac", "low.mp4")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generating media: %v: %s", err, out)
	}
	files := make(map[string][]byte)
	for _, name := range []string{"video", "audio", "low"} {
		data, err := os.ReadFile(filepath.Join(dir, name+".mp4"))
		if err != nil {
			t.Fatal(err)
		}
		files["/"+name] = data
	}
	return files
}

func ticketRange(s *Server, url, method, value string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, url, nil)
	if value != "" {
		r.Header.Set("Range", value)
	}
	w := httptest.NewRecorder()
	s.Mux.ServeHTTP(w, r)
	return w
}

func TestVirtualTicket(t *testing.T) {
	files := splitMovie(t)
	var video, audio, low atomic.Int64
	var pages atomic.Int32
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/watch" {
			pages.Add(1)
			w.Header().Set("Content-Type", "text/html")
			return
		}
		data := files[r.URL.Path]
		if data == nil || r.Header.Get("Range") == "" || r.Header.Get("Accept-Encoding") != "identity" {
			t.Errorf("unexpected origin request: %s %s", r.URL.Path, r.Header.Get("Range"))
			http.Error(w, "missing", 404)
			return
		}
		var start, end int64
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
			t.Error(err)
		}
		switch r.URL.Path {
		case "/video":
			video.Add(end - start + 1)
		case "/audio":
			audio.Add(end - start + 1)
		case "/low":
			low.Add(end - start + 1)
		}
		w.Header().Set("ETag", `"stable"`)
		http.ServeContent(w, r, "track.mp4", time.Time{}, bytes.NewReader(data))
	}), "[cache]\npolicy='always'\nmin_free_space='0'")
	cacheLow(t, s)
	before := low.Load()
	hostedFormats(t, s, splitHigh+","+combinedLow)
	a := resolvePlayer(t, s, token, watchURL, "unity")
	tr := s.pool.sessions[a.SessionID].task
	if tr.processing == nil || tr.processing.movie == nil || !strings.HasSuffix(a.PlaybackURL, "/media.mp4") || low.Load() != before {
		t.Fatal("online 1080p split variant lost to 360p cache")
	}
	if video.Load() >= int64(len(files["/video"])) || audio.Load() >= int64(len(files["/audio"])) {
		t.Fatalf("full track downloaded at resolve: video %d/%d audio %d/%d", video.Load(), len(files["/video"]), audio.Load(), len(files["/audio"]))
	}
	b := resolvePlayer(t, s, token, watchURL, "unity")
	if a.PlaybackURL == b.PlaybackURL || s.pool.sessions[b.SessionID].task != tr {
		t.Fatal("expected separate capabilities sharing the indexed representation")
	}
	v, err := s.library.Get(tr.v.ID)
	if err != nil || v.State != "partial" || v.Bytes != 0 {
		t.Fatal("virtual index was persisted as media", err)
	}
	head := ticketRange(s, a.PlaybackURL, "HEAD", "")
	if head.Code != 200 || head.Body.Len() != 0 || head.Header().Get("Content-Type") != "video/mp4" || head.Header().Get("Accept-Ranges") != "bytes" {
		t.Fatal("bad HEAD", head.Code, head.Header())
	}
	w := getStream(s, b.PlaybackURL)
	body := w.Body.Bytes()
	if w.Code != 200 || head.Header().Get("Content-Length") != strconv.Itoa(len(body)) {
		t.Fatal("GET disagreed with HEAD", w.Code, len(body), head.Header())
	}
	decoded, err := mp4.DecodeFile(bytes.NewReader(body))
	if err != nil || decoded.Mdat == nil || len(decoded.Moov.Traks) != 2 {
		t.Fatal("invalid progressive ticket", err)
	}
	payload := int(decoded.Mdat.PayloadAbsoluteOffset())
	boundary := payload
	for _, trak := range decoded.Moov.Traks {
		span, err := trak.GetRangesForSampleInterval(1, 1)
		if err != nil {
			t.Fatal(err)
		}
		boundary = max(boundary, int(span[0].Offset))
	}
	if boundary <= payload || boundary >= len(body) {
		t.Fatal("missing track boundary")
	}
	checkRanges := func() {
		t.Helper()
		for _, i := range []int{boundary, payload, len(body) - 40, payload + 3} {
			w := ticketRange(s, a.PlaybackURL, "GET", fmt.Sprintf("bytes=%d-%d", i-8, i+7))
			if w.Code != 206 || !bytes.Equal(w.Body.Bytes(), body[i-8:i+8]) {
				t.Fatal("changed range", i, w.Code)
			}
		}
		if w := ticketRange(s, a.PlaybackURL, "GET", "bytes=-37"); w.Code != 206 || !bytes.Equal(w.Body.Bytes(), body[len(body)-37:]) {
			t.Fatal("bad suffix")
		}
		if w := ticketRange(s, a.PlaybackURL, "GET", fmt.Sprintf("bytes=%d-", len(body))); w.Code != 416 || w.Header().Get("Content-Range") != fmt.Sprintf("bytes */%d", len(body)) {
			t.Fatal("bad unsatisfiable range")
		}
	}
	checkRanges()
	queue, err := s.queue.List()
	if err != nil || len(queue) != 1 || !queue[0].Auto {
		t.Fatal("expected one completion job", err)
	}
	if err := s.startWorkers(); err != nil {
		t.Fatal(err)
	}
	if id := privateReady(t, s, token, queue[0].ID); id != tr.v.ID {
		t.Fatal("did not reuse playing tracks")
	}
	checkRanges()
	count := pages.Load()
	ready := resolvePlayer(t, s, token, watchURL, "unity")
	if pages.Load() != count || s.pool.sessions[ready.SessionID].task.processing != nil {
		t.Fatal("published file not used on repeat")
	}
	privateRequest(t, s, token, "DELETE", "/sessions/"+a.SessionID, nil, 204)
	if getStream(s, a.PlaybackURL).Code != 404 || !bytes.Equal(getStream(s, b.PlaybackURL).Body.Bytes(), body) {
		t.Fatal("closing a viewer invalidated a shared representation")
	}
}

func TestVirtualInputReservations(t *testing.T) {
	files := splitMovie(t)
	for _, tag := range []string{"", `"stable"`} {
		t.Run(tag, func(t *testing.T) {
			s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/watch" {
					w.Header().Set("Content-Type", "text/html")
					return
				}
				if tag != "" {
					w.Header().Set("ETag", tag)
				}
				http.ServeContent(w, r, "track.mp4", time.Time{}, bytes.NewReader(files[r.URL.Path]))
			}), "[cache]\npolicy='always'\nmin_free_space='0'\nmax_size='16MiB'")
			hostedFormats(t, s, splitHigh)
			a := resolvePlayer(t, s, token, watchURL, "unity")
			tr := s.pool.sessions[a.SessionID].task
			body := getStream(s, a.PlaybackURL).Body.Bytes()
			movie, err := mp4.DecodeFile(bytes.NewReader(body))
			if err != nil || movie.Mdat == nil {
				t.Fatal(err)
			}
			boundary := int(movie.Mdat.PayloadAbsoluteOffset())
			other, _, err := s.obtain(t.Context(), api.ResolveRequest{URL: watchURL, Player: "avpro"}, "wrapper", false, "")
			if err != nil {
				t.Fatal(err)
			}
			for i, file := range other.processing.files {
				if (file == tr.processing.files[i]) != (tag != "") {
					t.Fatal("wrong source sharing")
				}
				if err := file.Complete(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			q, err := s.queue.List()
			if err != nil || len(q) != 1 {
				t.Fatal(q, err)
			}
			if err := s.startWorkers(); err != nil {
				t.Fatal(err)
			}
			id := privateReady(t, s, token, q[0].ID)
			v, err := s.library.Get(id)
			if err != nil || id != tr.v.ID || v.State != "ready" {
				t.Fatal(v, err)
			}
			if err := s.library.Pin(id, true); err != nil {
				t.Fatal(err)
			}
			for _, off := range []int{boundary - 8, len(body) - 16} {
				w := ticketRange(s, a.PlaybackURL, "GET", fmt.Sprintf("bytes=%d-%d", off, off+15))
				if w.Code != 206 || !bytes.Equal(w.Body.Bytes(), body[off:off+16]) {
					t.Fatal("published layout changed", off, w.Code)
				}
			}
			free := s.C.Settings.Int("cache.max_size") - v.Bytes
			inputs := int64(len(files["/audio"]) + len(files["/video"]))
			copies := int64(1)
			if tag == "" {
				copies++
			}
			check := func(n int64) {
				t.Helper()
				if err := s.library.Reserve(free - n); err != nil {
					t.Fatal("excess reservation", n, err)
				}
				if n > 0 && s.library.Reserve(free-n+1) == nil {
					t.Fatal("unaccounted input", n)
				}
			}
			check(inputs * copies)
			s.release(other)
			check(inputs)
			privateRequest(t, s, token, "DELETE", "/sessions/"+a.SessionID, nil, 204)
			check(0)
		})
	}
}

func TestVirtualCacheFallback(t *testing.T) {
	files := splitMovie(t)
	for _, mode := range []string{"timeout", "corrupt"} {
		t.Run(mode, func(t *testing.T) {
			var indexes, low atomic.Int32
			s, _ := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/watch" {
					w.Header().Set("Content-Type", "text/html")
					return
				}
				data := files[r.URL.Path]
				if r.URL.Path == "/low" {
					low.Add(1)
				} else if r.Header.Get("Range") != "bytes=0-4095" {
					indexes.Add(1)
					if mode == "timeout" {
						<-r.Context().Done()
						return
					}
					data = make([]byte, len(data))
				}
				http.ServeContent(w, r, "track.mp4", time.Time{}, bytes.NewReader(data))
			}), "[cache]\npolicy='always'")
			id := cacheLow(t, s)
			before := low.Load()
			hostedFormats(t, s, splitHigh+","+combinedLow)
			ctx, cancel := context.WithTimeout(t.Context(), fallbackReserve+400*time.Millisecond)
			defer cancel()
			tr, _, err := s.obtain(ctx, api.ResolveRequest{URL: watchURL, Player: "unity"}, "wrapper", false, "")
			if err != nil {
				t.Fatal(err)
			}
			defer s.release(tr)
			if tr.v.ID != id || indexes.Load() == 0 || low.Load() != before {
				t.Fatalf("cache fallback: %s, indexes=%d, low=%d/%d", tr.v.ID, indexes.Load(), low.Load(), before)
			}
			if list, err := s.queue.List(); err != nil || len(list) != 0 {
				t.Fatal("queued failed attempt", err)
			}
			if vs, err := s.library.List(); err != nil || len(vs) != 1 || vs[0].ID != id {
				t.Fatal("partial variant retained", err)
			}
		})
	}
}

func TestVirtualFailureAndRevocation(t *testing.T) {
	files := splitMovie(t)
	var corrupt atomic.Bool
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/watch" {
			w.Header().Set("Content-Type", "text/html")
			return
		}
		if corrupt.Load() && r.URL.Path == "/audio" {
			w.Header().Set("ETag", `"changed"`)
		} else {
			w.Header().Set("ETag", `"stable"`)
		}
		http.ServeContent(w, r, "track.mp4", time.Time{}, bytes.NewReader(files[r.URL.Path]))
	}), temporaryCache, defaultProfile(t, "private"))
	hostedFormats(t, s, splitHigh)
	a := resolvePlayer(t, s, token, watchURL, "unity")
	b := resolvePlayer(t, s, token, watchURL, "unity")
	size := s.pool.sessions[a.SessionID].task.processing.movie.Size()
	corrupt.Store(true)
	w := getStream(s, a.PlaybackURL)
	if int64(w.Body.Len()) >= size || len(s.pool.tasks) != 0 {
		t.Fatal("broken track retained")
	}
	if getStream(s, b.PlaybackURL).Code != 404 || s.pool.temporary.Load() != 0 {
		t.Fatal("terminal failure did not revoke shared tickets or release storage")
	}
	corrupt.Store(false)
	fresh := resolvePlayer(t, s, token, watchURL, "unity")
	if got := getStream(s, fresh.PlaybackURL); got.Code != 200 || got.Body.Len() != int(s.pool.sessions[fresh.SessionID].task.processing.movie.Size()) {
		t.Fatal("new resolve reused failed tracks")
	}
	if err := os.Remove(s.C.Profiles["media"].Source); err != nil {
		t.Fatal(err)
	}
	if ticketRange(s, fresh.PlaybackURL, "HEAD", "").Code != 404 {
		t.Fatal("revoked scope still authorized the virtual ticket")
	}
}

func TestVirtualAVProNoEncoder(t *testing.T) {
	files := splitMovie(t)
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/watch" {
			w.Header().Set("Content-Type", "text/html")
			return
		}
		http.ServeContent(w, r, "track.mp4", time.Time{}, bytes.NewReader(files[r.URL.Path]))
	}), temporaryCache, "[transcode]\nmode='never'")
	hostedFormats(t, s, splitHigh+","+combinedLow)
	res := resolvePlayer(t, s, token, watchURL, "avpro")
	if !strings.HasSuffix(res.PlaybackURL, "/media.mp4") {
		t.Fatal("expected a seekable AVPro file")
	}
	w := getStream(s, res.PlaybackURL)
	movie, err := mp4.DecodeFile(bytes.NewReader(w.Body.Bytes()))
	if err != nil || movie.Moov == nil || len(movie.Moov.Traks) != 2 || movie.Moov.Traks[0].Tkhd.Height != 1080<<16 {
		t.Fatal("AVPro did not get both tracks at 1080p", err)
	}
	noPersistentMedia(t, s)
}

func TestVirtualManualAssembly(t *testing.T) {
	files := splitMovie(t)
	s, _ := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/watch" {
			w.Header().Set("Content-Type", "text/html")
			return
		}
		http.ServeContent(w, r, "track.mp4", time.Time{}, bytes.NewReader(files[r.URL.Path]))
	}), "[transcode]\nmode='never'")
	hostedFormats(t, s, splitHigh)
	id, err := s.runJob(t.Context(), jobs.Job{Scope: "public"}, watchURL, func(int64, int64) {})
	if err != nil {
		t.Fatal(err)
	}
	v, err := s.library.Get(id)
	if err != nil || v.Height != 1080 || v.VideoCodec != "h264" || v.AudioCodec != "aac" || v.State != "ready" {
		t.Fatal("manual download did not publish verified MP4", err)
	}
}

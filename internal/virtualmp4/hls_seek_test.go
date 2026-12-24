package virtualmp4

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

type seekMovie struct {
	video                string
	key, next, last, end int
	long                 bool
}

func seconds(frame int) string { return fmt.Sprintf("%.6f", float64(frame)/60) }

func (m seekMovie) at(frame int) string {
	if frame == m.key+225 {
		return fmt.Sprintf("%.2f", float64(m.key)/60+3.74)
	}
	return seconds(frame)
}

func (m seekMovie) frames() []int {
	frames := []int{m.key - 1, m.key, m.key + 1, m.key + 225}
	if m.long {
		frames = append(frames, m.next-1, m.next, m.next+1, m.last-1, m.last, m.last+1)
	} else {
		frames = append(frames, m.last)
	}
	return append(frames, m.end-1)
}

func seekVideo(t *testing.T) seekMovie {
	// Each 316-frame GOP rounds up by 1/3 us when formatted independently.
	// After 150 of them and a 282-frame GOP the 794.700 boundary was 50 us late.
	prefix := 3 * 316
	long := os.Getenv("VRCVH_LONG_SEEK") == "1"
	if long {
		prefix = 150 * 316
	}
	key := prefix + 282
	next := key + 416
	last := next + 448
	end := last + 90
	video := filepath.Join(t.TempDir(), "v.mp4")
	flags := "+default_base_moof+global_sidx"
	keys := fmt.Sprintf("expr:if(lte(n,%d),eq(mod(n,316),0),eq(n,%d)+eq(n,%d)+eq(n,%d))", prefix, key, next, last)
	toolOutput(t, "ffmpeg", "-nostdin", "-v", "error", "-filter_threads", "1",
		"-f", "lavfi", "-i", "nullsrc=size=16x16:rate=60",
		"-map", "0:v", "-vf", `geq=lum=16+mod(N+X*Y\,220):cb=128:cr=128`, "-frames:v", strconv.Itoa(end),
		"-c:v", "libx264", "-threads", "1", "-preset", "ultrafast", "-g", "500", "-bf", "1", "-b_strategy", "0",
		"-force_key_frames", keys, "-video_track_timescale", "15360", "-movflags", flags+"+delay_moov+frag_keyframe", video)
	return seekMovie{video, key, next, last, end, long}
}

func (m seekMovie) audio(t *testing.T, rate int) string {
	path := filepath.Join(t.TempDir(), "a.mp4")
	toolOutput(t, "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", fmt.Sprintf("anoisesrc=r=%d:seed=42:amplitude=0.25", rate), "-t", seconds(m.end), "-c:a", "aac", "-aac_pns", "0", "-movflags", "+default_base_moof+global_sidx+empty_moov", "-frag_duration", "4700000", path)
	return path
}

func seekServer(t *testing.T, v, a Input) *httptest.Server {
	l, err := NewLazy(t.Context(), v, a, 0)
	if err != nil || l == nil {
		t.Fatal("lazy init", err)
	}
	track := l.tracks[0]
	if track.mediaScale() != 15360 || track.movie.Trak.Edts == nil || track.movie.Trak.Edts.Elst[0].Entries[0].MediaTime != 256 {
		t.Fatal("expected one B-frame of edit trim at 60 fps")
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := l.Serve(w, r, strings.TrimPrefix(r.URL.Path, "/")); err != nil && r.Context().Err() == nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	}))
}

func TestHLSVideoSeek(t *testing.T) {
	m := seekVideo(t)
	key, end, video := m.key, m.end, m.video
	v, a := seekInput(t, video), seekInput(t, m.audio(t, 44100))
	serve := func(t *testing.T) *httptest.Server { return seekServer(t, v, a) }
	// Decode the original continuously across all tested boundaries. Keep the
	// original PTS and disable frame-rate conversion so it can't hide drops.
	start := key - 60
	original := decodedVideoRows(t, video, seconds(start))
	if len(original) != end-start {
		t.Fatalf("original: decoded %d frames, want %d", len(original), end-start)
	}
	for i, row := range original {
		fields := bytes.Split(row, []byte(","))
		if len(fields) != 6 || string(bytes.TrimSpace(fields[2])) != strconv.Itoa((start+i)*256) {
			t.Fatalf("unexpected original frame %d: %s", start+i, row)
		}
	}
	seekTime := m.at
	check := func(t *testing.T, s *httptest.Server, frame int) {
		at := seekTime(frame)
		got := decodedVideoRows(t, s.URL+"/master.m3u8", at)
		want := original[frame-start:]
		for i := range min(len(got), len(want)) {
			if !bytes.Equal(got[i], want[i]) {
				t.Errorf("seek %s frame +%d: got %s, want %s", at, i, got[i], want[i])
				return
			}
		}
		if len(got) != len(want) {
			t.Errorf("seek %s: decoded %d frames, want %d", at, len(got), len(want))
		}
	}
	frames := m.frames()
	if m.long {
		for _, frame := range frames {
			t.Run("cold/"+seekTime(frame), func(t *testing.T) {
				s := serve(t)
				defer s.Close()
				check(t, s, frame)
			})
		}
	}
	s := serve(t)
	defer s.Close()
	for i := len(frames) - 1; i >= 0; i-- {
		check(t, s, frames[i])
	}
	for _, frame := range frames {
		check(t, s, frame)
	}
}

// Demux both tracks so that the HLS seek uses the video clock. Match a
// contiguous run of compressed packets to the original, including preroll.
func seekPreroll(t *testing.T, path, at string, rate int, original []packet) int {
	t.Helper()
	// The initial key has negative DTS after edit trim. Read from the
	// beginning: a forward demux seek to zero would skip that key.
	if at == seconds(0) {
		at = ""
	}
	data := toolOutput(t, "ffprobe", "-v", "error", "-read_intervals", at+"%+#140", "-show_packets", "-show_data_hash", "sha256", "-show_entries", "packet=stream_index,pts_time,dts_time,data_hash", "-of", "json", path)
	var result struct {
		Packets []struct {
			packet
			Stream int `json:"stream_index"`
		}
	}
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	first, n := -1, 0
	for _, p := range result.Packets {
		if p.Stream != 1 {
			continue
		}
		if first < 0 {
			first = int(math.Round(packetTime(t, p.DTS)*float64(rate))) / 1024
		}
		i := first + n
		if i < 0 || i >= len(original) || p.Hash == "" || p.Hash != original[i].Hash || p.DTS != original[i].DTS || p.PTS != original[i].PTS {
			t.Fatalf("seek %s packet %d: %+v", at, i, p)
		}
		n++
	}
	if n == 0 {
		t.Fatalf("no audio packets after seek %s", at)
	}
	return first * 1024
}

func decodedSeek(t *testing.T, path, at string, rate int) (int, int, int, int, []byte) {
	t.Helper()
	pcm := filepath.Join(t.TempDir(), "window.pcm")
	// Limit only the end of each output. Preserve input timestamps and let
	// the demuxer and decoder choose the first sample, not a filter.
	trim := "atrim=end_sample=" + strconv.Itoa(rate)
	stop := fmt.Sprintf("%.6f", packetTime(t, at)+1.25) // also bound the copied preroll report
	crc := toolOutput(t, "ffmpeg", "-nostdin", "-v", "error", "-filter_threads", "1", "-copyts", "-ss", at, "-threads", "1", "-i", path,
		"-map", "0:v", "-map", "0:a", "-map", "0:v", "-map", "0:a",
		"-fps_mode:v:0", "passthrough", "-enc_time_base:v:0", "1:15360", "-threads:v:0", "1", "-filter:v:0", "trim=end_frame=60", "-filter:a:0", trim, "-c:a:0", "pcm_s16le", "-enc_time_base:a:0", "1:"+strconv.Itoa(rate),
		// Stream-copy into the checksum report to observe input preroll. The
		// CLI may seek an earlier GOP for B-frames than an exact demux seek.
		"-c:v:1", "copy", "-c:a:1", "copy", "-copypriorss:v:1", "1", "-copypriorss:a:1", "1", "-to", stop, "-f", "framecrc", "pipe:1",
		"-map", "0:a", "-af", trim, "-c:a", "pcm_s16le", "-f", "s16le", pcm)
	video, start, count := -1, -1, 0
	key, preroll := -1, -1
	for row := range strings.Lines(string(crc)) {
		if strings.HasPrefix(row, "#") {
			continue
		}
		var stream, dts, pts, n, size int
		if _, err := fmt.Sscanf(row, "%d, %d, %d, %d, %d,", &stream, &dts, &pts, &n, &size); err != nil {
			t.Fatal(row, err)
		}
		if stream == 2 || stream == 3 {
			if stream == 2 && key < 0 {
				key = pts
			}
			if stream == 3 && preroll < 0 {
				preroll = dts
			}
			continue
		}
		if stream == 0 {
			if video < 0 {
				video = pts
			}
			continue
		}
		if start < 0 {
			start = pts
		}
		if stream != 1 || pts != start+count || dts != pts || n <= 0 || size != 2*n {
			t.Fatalf("seek %s discontinuous PCM after %d: %s", at, start+count, row)
		}
		count += n
	}
	data, err := os.ReadFile(pcm)
	if err != nil || video < 0 || start < 0 || count == 0 || len(data) != count*2 {
		t.Fatalf("seek %s: video=%d start=%d samples=%d bytes=%d: %v", at, video, start, count, len(data), err)
	}
	return video, start, key, preroll, data
}

func TestHLSDecodedAudioSeek(t *testing.T) {
	m := seekVideo(t)
	v := seekInput(t, m.video)
	for _, rate := range []int{44100, 48000} {
		t.Run(strconv.Itoa(rate), func(t *testing.T) {
			audio := m.audio(t, rate)
			a := seekInput(t, audio)
			ref := filepath.Join(t.TempDir(), "continuous.pcm")
			toolOutput(t, "ffmpeg", "-nostdin", "-v", "error", "-i", audio, "-map", "0:a", "-c:a", "pcm_s16le", "-f", "s16le", ref)
			file, err := os.Open(ref)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			st, err := file.Stat()
			if err != nil {
				t.Fatal(err)
			}
			original := packets(t, audio, "a")
			check := func(server *httptest.Server, frame int) {
				t.Helper()
				path, at := server.URL+"/master.m3u8", m.at(frame)
				video, start, key, preroll, data := decodedSeek(t, path, at, rate)
				want := int(math.Round(packetTime(t, at) * float64(rate)))
				n := min(rate, int(st.Size()/2)-start)
				if video != frame*256 || start < want-1 || start > want+1 || len(data) != 2*n || math.Abs(float64(start-frame*(rate/60))) > float64(rate/60+1) {
					t.Fatalf("seek %s: video=%d want %d audio=%d want %d count=%d want %d", at, video, frame*256, start, want, len(data)/2, n)
				}
				if key < 0 || key%256 != 0 || key > video || preroll < 0 || preroll > start {
					t.Fatalf("seek %s: start %d, CLI key %d preroll %d", at, start, key, preroll)
				}
				// ffprobe seeks forward to a random access point (and cannot
				// seek past the final key). Check the exact demux seek at the
				// observed input key, and independently at each requested key.
				exact := func(frame int) int {
					first := seekPreroll(t, path, seconds(frame), rate, original)
					if want := max(0, frame-1) * (rate / 60) / 1024 * 1024; first != want {
						t.Fatalf("key %d: AAC preroll %d want %d", frame, first, want)
					}
					return first
				}
				first := exact(key / 256)
				if first != preroll {
					t.Fatalf("seek %s: CLI key %d has AAC DTS %d, demux seek %d", at, key, preroll, first)
				}
				if key != video && (frame == m.key || frame == m.next || frame == m.last) {
					exact(frame)
				}
				expected := make([]byte, len(data))
				if _, err := file.ReadAt(expected, int64(start)*2); err != nil {
					t.Fatal(err)
				}
				// Only the first AAC block can depend on missing overlap-add
				// history. Decode from the same original packet, not HLS bytes.
				overlap := min(n, 1024)
				if !bytes.Equal(data[2*overlap:], expected[2*overlap:]) {
					t.Fatalf("seek %s: continuous PCM mismatch at %d", at, start)
				}
				from := fmt.Sprintf("%.9f", float64(first)/float64(rate))
				prefix := toolOutput(t, "ffmpeg", "-nostdin", "-v", "error", "-copyts", "-ss", from, "-i", audio, "-map", "0:a", "-af", fmt.Sprintf("atrim=end_sample=%d", start-first+overlap), "-c:a", "pcm_s16le", "-f", "s16le", "pipe:1")
				if len(prefix) != 2*(start-first+overlap) || !bytes.Equal(prefix[2*(start-first):], data[:2*overlap]) {
					t.Fatalf("seek %s: first block mismatch, preroll=%d start=%d prefix=%d", at, first, start, len(prefix)/2)
				}
				t.Logf("seek %s: video=%d audio=%d samples=%d first packet=%d", at, video, start, n, first)
			}
			cold := seekServer(t, v, a)
			defer cold.Close()
			check(cold, m.key)
			shared := seekServer(t, v, a)
			defer shared.Close()
			check(shared, 0)
			frames := m.frames()
			for i := len(frames) - 1; i >= 0; i-- {
				check(shared, frames[i])
			}
			for _, frame := range frames {
				check(shared, frame)
			}
		})
	}
}

func decodedVideoRows(t *testing.T, path, at string) [][]byte {
	t.Helper()
	data := toolOutput(t, "ffmpeg", "-nostdin", "-v", "error", "-filter_threads", "1", "-copyts", "-ss", at, "-threads", "1", "-i", path,
		"-map", "0:v", "-fps_mode", "passthrough", "-enc_time_base", "1:15360", "-threads", "1", "-f", "framemd5", "-")
	rows := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	for len(rows) > 0 && bytes.HasPrefix(rows[0], []byte("#")) {
		rows = rows[1:]
	}
	return rows
}

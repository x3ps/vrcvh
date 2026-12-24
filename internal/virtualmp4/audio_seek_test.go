package virtualmp4

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"

	"vrcvh/internal/demand"
)

func seekInput(t *testing.T, path string) Input {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return Input{&measuredSource{data: data}, int64(len(data))}
}

func seekResource(t *testing.T, l *Lazy, name string) []byte {
	t.Helper()
	w := httptest.NewRecorder()
	if err := l.Serve(w, httptest.NewRequest("GET", "/"+name, nil), name); err != nil || w.Code != 200 {
		t.Fatalf("%s: HTTP %d: %v", name, w.Code, err)
	}
	return w.Body.Bytes()
}

func seekPCM(t *testing.T, path string) []byte {
	t.Helper()
	return toolOutput(t, "ffmpeg", "-v", "error", "-nostdin", "-i", path, "-map", "0:a", "-f", "s16le", "pipe:1")
}

func TestHLSAudioSeek(t *testing.T) {
	for _, rate := range []int{44100, 48000} {
		t.Run(strconv.Itoa(rate), func(t *testing.T) {
			dir := t.TempDir()
			video, audio := filepath.Join(dir, "video.mp4"), filepath.Join(dir, "audio.mp4")
			const flags = "+default_base_moof+global_sidx"
			toolOutput(t, "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=128x72:duration=3:rate=60",
				"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=733:sample_rate=%d:duration=3", rate),
				"-map", "0:v", "-c:v", "libx264", "-threads", "1", "-g", "75", "-bf", "1", "-video_track_timescale", "15360", "-movflags", flags+"+delay_moov+frag_keyframe", video,
				"-map", "1:a", "-c:a", "aac", "-movflags", flags+"+empty_moov", "-frag_duration", "700000", audio)
			l, err := NewLazy(t.Context(), seekInput(t, video), seekInput(t, audio), 0)
			if err != nil || l == nil {
				t.Fatal("lazy init", err)
			}
			serve := func(name string) {
				if err := os.WriteFile(filepath.Join(dir, name), seekResource(t, l, name), 0600); err != nil {
					t.Fatal(err)
				}
			}
			serve("master.m3u8")
			serve("init.mp4")
			serve("1.m4s")
			serve("0.m4s")
			serve("2.m4s")
			playlist := filepath.Join(dir, "master.m3u8")
			continuous := verifyPackets(t, audio, playlist, "a")
			if !bytes.Equal(seekPCM(t, audio), seekPCM(t, playlist)) {
				t.Fatal("continuous decoded samples differ from source")
			}

			// The first AAC packet must cover the edited keyframe's DTS:
			// (75 - 1) frames at 60 fps, with 1024 samples per AAC packet.
			checkAudioSeek(t, playlist, "1.25", continuous[74*rate/(60*1024):])
		})
	}
}

// -read_intervals exercises the demuxer's exact seek. The ffmpeg CLI can
// seek earlier for B-frames and mask dropped AAC preroll. Keep both streams
// selected so the seek targets video, not AAC.
func checkAudioSeek(t *testing.T, playlist, at string, want []packet) {
	t.Helper()
	data := toolOutput(t, "ffprobe", "-v", "error", "-read_intervals", at+"%",
		"-show_packets", "-show_data_hash", "sha256", "-show_entries", "packet=stream_index,pts_time,dts_time,data_hash", "-of", "json", playlist)
	var seek struct {
		Packets []struct {
			packet
			Stream int `json:"stream_index"`
		}
	}
	if err := json.Unmarshal(data, &seek); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, p := range seek.Packets {
		if p.Stream != 1 {
			continue
		}
		if n == len(want) {
			t.Fatalf("extra AAC packet at %s", p.PTS)
		}
		q := want[n]
		if p.Hash != q.Hash || p.PTS != q.PTS || p.DTS != q.DTS {
			t.Fatalf("seek packet %d: %+v, want %+v", n, p, q)
		}
		n++
	}
	if n != len(want) {
		t.Fatalf("seek returned %d AAC packets, want %d", n, len(want))
	}
}

func TestHLSFractionalAudioSeek(t *testing.T) {
	dir := t.TempDir()
	video, audio := filepath.Join(dir, "video.mp4"), filepath.Join(dir, "audio.mp4")
	const flags = "+global_sidx+empty_moov+default_base_moof"
	// 142 AAC packets per fragment put the end of packet 1561 on an
	// index boundary. It is 0.11 audio ticks AFTER frame 1087, so the
	// packet must still be available when seeking to that frame.
	toolOutput(t, "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=64x48:duration=37:rate=30000/1001",
		"-f", "lavfi", "-i", "sine=frequency=733:sample_rate=44100:duration=37",
		"-map", "0:v", "-c:v", "libx264", "-threads", "1", "-g", "180", "-bf", "0", "-sc_threshold", "0",
		"-force_key_frames", "expr:eq(n,1087)", "-video_track_timescale", "90000", "-movflags", flags+"+frag_keyframe", video,
		"-map", "1:a", "-c:a", "aac", "-movflags", flags, "-frag_duration", "3280000", audio)
	v, a := seekInput(t, video), seekInput(t, audio)
	l, err := NewLazy(t.Context(), v, a, 0)
	if err != nil || l == nil {
		t.Fatal("lazy init", err)
	}
	const key = 1087 * 3003
	const first = key * 44100 / (90000 * 1024)
	last := len(l.parts) - 1
	refs := l.tracks[1].refs
	if l.tracks[0].refs[last].from != key || len(refs) < 12 || refs[10].to != (first+1)*1024 {
		t.Fatal("fixture lacks the fractional keyframe or adjacent audio index boundary")
	}
	save := func(name string) []byte {
		t.Helper()
		data := seekResource(t, l, name)
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
		return data
	}
	tail := save(fmt.Sprintf("%d.m4s", last))
	checkSegmentAAC(t, tail, first, (37*44100+1023)/1024+1)
	save("master.m3u8")
	save("init.mp4")
	for i := range last {
		save(fmt.Sprintf("%d.m4s", i))
	}
	playlist := filepath.Join(dir, "master.m3u8")
	verifyPackets(t, video, playlist, "v")
	continuous := verifyPackets(t, audio, playlist, "a")
	checkAudioSeek(t, playlist, "36.269567", continuous[first:])
	if !bytes.Equal(seekPCM(t, audio), seekPCM(t, playlist)) {
		t.Fatal("fractional GOP decoded samples differ from source")
	}

	// Rescale only the zero-origin AAC index; the packet ownership
	// and payload of a cold seek must be independent of its clock.
	idx, entries, _ := rawReferences(t, a.Source.(*measuredSource).data)
	be := binary.BigEndian
	be.PutUint32(idx[16:], 2*44100)
	for i := 0; i < len(entries); i += 12 {
		be.PutUint32(entries[i+4:], 2*be.Uint32(entries[i+4:]))
	}
	rescaled, err := NewLazy(t.Context(), v, a, 0)
	if err != nil || rescaled == nil {
		t.Fatal("rescaled audio index", err)
	}
	if !bytes.Equal(tail, seekResource(t, rescaled, fmt.Sprintf("%d.m4s", last))) {
		t.Fatal("audio index clock changed packets at seek")
	}
}

func TestHLSAdjacentKeyframes(t *testing.T) {
	const flags = "+global_sidx+empty_moov+default_base_moof"
	video := filepath.Join(t.TempDir(), "video.mp4")
	// Frames 60 and 61 enclose no AAC packet end at 44100 Hz, but one
	// at 48000 Hz. Frame 96 coincides exactly with end 75 at 48000 Hz.
	toolOutput(t, "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=128x72:duration=2:rate=60",
		"-c:v", "libx264", "-threads", "1", "-g", "180", "-bf", "0", "-sc_threshold", "0",
		"-force_key_frames", "expr:eq(n,60)+eq(n,61)+eq(n,96)", "-video_track_timescale", "15360", "-movflags", flags+"+frag_keyframe", video)
	v := seekInput(t, video)
	for _, rate := range []int{44100, 48000} {
		t.Run(strconv.Itoa(rate), func(t *testing.T) {
			dir := t.TempDir()
			audio := filepath.Join(dir, "audio.mp4")
			toolOutput(t, "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=733:sample_rate=%d:duration=2", rate),
				"-c:a", "aac", "-movflags", flags, "-frag_duration", "700000", audio)
			a := seekInput(t, audio)
			probe := &aheadProbe{Source: a.Source, gate: make(chan struct{})}
			close(probe.gate)
			a.Source = probe
			l, err := NewLazy(t.Context(), v, a, 0)
			if err != nil || l == nil {
				t.Fatal("lazy init", err)
			}
			refs := l.tracks[0].refs
			short := -1
			for i, ref := range refs {
				if ref.to-ref.from == 256 {
					short = i
				}
			}
			if short < 1 || short+2 >= len(refs) || refs[short].from != 60*256 || refs[short+1].to != 96*256 {
				t.Fatal("missing adjacent keys or exact AAC boundary", refs)
			}

			r := l.Reader(t.Context())
			read := func(start, end int64) []byte {
				t.Helper()
				buf := make([]byte, end-start)
				if n, err := r.ReadAt(buf, start); err != nil || n != len(buf) {
					t.Fatalf("slot [%d,%d): %d bytes: %v", start, end, n, err)
				}
				return buf
			}
			name := fmt.Sprintf("%d.m4s", short)
			first := seekResource(t, l, name)
			p := l.parts[short]
			slot := read(p.start, p.end)
			l.PrepareNext(demand.With(t.Context(), false, true), short-1, false, time.Second)
			var wantRanges int32
			if rate == 48000 {
				wantRanges = 1
			}
			if got := probe.calls.Load(); got != wantRanges {
				t.Fatalf("short GOP prefetched %d audio ranges, want %d", got, wantRanges)
			}
			next := seekResource(t, l, fmt.Sprintf("%d.m4s", short+1))
			body := read(0, l.Size())
			if !bytes.Equal(slot, body[p.start:p.end]) {
				t.Fatal("short slot changed on sequential read")
			}
			write := func(name string, data []byte) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range []string{"master.m3u8", "init.mp4"} {
				write(name, seekResource(t, l, name))
			}
			_, sizes, pos := rawReferences(t, body)
			for i, ref := range refs {
				name := fmt.Sprintf("%d.m4s", i)
				data := seekResource(t, l, name)
				if i == short && !bytes.Equal(first, data) || i == short+1 && !bytes.Equal(next, data) {
					t.Fatalf("segment %d changed on replay", i)
				}
				write(name, data)
				end := pos + int(binary.BigEndian.Uint32(sizes[i*12:])&0x7fffffff)
				padding := end - pos - len(data)
				if padding < 8 || end > len(body) || !bytes.Equal(body[pos:end-padding], data) ||
					int(binary.BigEndian.Uint32(body[end-padding:])) != padding || string(body[end-padding+4:end-padding+8]) != "free" {
					t.Fatalf("segment %d does not fit its advertised MP4 slot", i)
				}
				pos = end

				// Count complete source packets up to each video boundary.
				// The last fragment also owns the encoder's partial tail.
				begin := ref.from * uint64(rate) / (15360 * 1024)
				endPacket := ref.to * uint64(rate) / (15360 * 1024)
				if i == len(refs)-1 {
					endPacket = uint64((2*rate+1023)/1024 + 1) // AAC priming packet
				}
				checkSegmentAAC(t, data, begin, endPacket)
			}
			if pos != len(body) || l.Failed() {
				t.Fatalf("slots end at %d/%d, failed=%v", pos, len(body), l.Failed())
			}
			write("joined.mp4", body)
			pcm := seekPCM(t, audio)
			for _, name := range []string{"master.m3u8", "joined.mp4"} {
				path := filepath.Join(dir, name)
				verifyPackets(t, video, path, "v")
				verifyPackets(t, audio, path, "a")
				if !bytes.Equal(pcm, seekPCM(t, path)) {
					t.Fatalf("%s decoded samples differ from source", name)
				}
			}
		})
	}
}

func checkSegmentAAC(t *testing.T, data []byte, begin, end uint64) {
	t.Helper()
	box, err := mp4.DecodeBox(0, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	moof := box.(*mp4.MoofBox)
	if begin == end {
		if len(moof.Trafs) != 1 || moof.Traf.Tfhd.TrackID != 1 {
			t.Fatal("expected video only between AAC packet ends")
		}
		return
	}
	if len(moof.Trafs) != 2 {
		t.Fatalf("missing AAC packets [%d,%d)", begin, end)
	}
	a := moof.Trafs[1]
	var count uint64
	for _, run := range a.Truns {
		count += uint64(len(run.Samples))
	}
	if a.Tfhd.TrackID != 2 || a.Tfdt.BaseMediaDecodeTime() != begin*1024 || count != end-begin {
		t.Fatalf("AAC DTS %d, count %d; want packets [%d,%d)", a.Tfdt.BaseMediaDecodeTime(), count, begin, end)
	}
}

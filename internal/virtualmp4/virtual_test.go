package virtualmp4

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

type measuredSource struct {
	data                     []byte
	indexBytes, payloadBytes atomic.Int64
}

func (s *measuredSource) ReadIndex(ctx context.Context, p []byte, off int64) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.indexBytes.Add(int64(len(p)))
	return bytes.NewReader(s.data).ReadAt(p, off)
}

func (s *measuredSource) ReadAt(ctx context.Context, p []byte, off int64) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.payloadBytes.Add(int64(len(p)))
	return bytes.NewReader(s.data).ReadAt(p, off)
}

func toolOutput(t *testing.T, name string, args ...string) []byte {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), name, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	data, err := cmd.Output()
	if err != nil || stderr.Len() != 0 {
		t.Fatalf("%s %v: %v: %s", name, args, err, &stderr)
	}
	return data
}

type packet struct {
	Hash  string `json:"data_hash"`
	PTS   string `json:"pts_time"`
	DTS   string `json:"dts_time"`
	Flags string `json:"flags"`
	Pos   string `json:"pos"`
}

func packets(t *testing.T, path, stream string) []packet {
	t.Helper()
	data := toolOutput(t, "ffprobe", "-v", "error", "-select_streams", stream, "-show_packets", "-show_data_hash", "sha256", "-show_entries", "packet=pts_time,dts_time,flags,pos,data_hash", "-of", "json", path)
	var result struct{ Packets []packet }
	if err := json.Unmarshal(data, &result); err != nil || len(result.Packets) < 10 {
		t.Fatal("missing packets", stream, err)
	}
	return result.Packets
}

func packetTime(t *testing.T, raw string) float64 {
	t.Helper()
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func verifyPackets(t *testing.T, original, joined, stream string) []packet {
	t.Helper()
	before, after := packets(t, original, stream), packets(t, joined, stream)
	if len(before) != len(after) {
		t.Fatalf("%s: %d packets became %d", stream, len(before), len(after))
	}
	for i, p := range before {
		q := after[i]
		if p.Hash == "" || p.Hash != q.Hash || p.Flags != q.Flags || math.Abs(packetTime(t, p.PTS)-packetTime(t, q.PTS)) > .001 || math.Abs(packetTime(t, p.DTS)-packetTime(t, q.DTS)) > .001 {
			t.Fatalf("%s packet %d: %+v became %+v", stream, i, p, q)
		}
	}
	return after
}

func TestVirtualRoundTrip(t *testing.T) {
	for _, tc := range []struct{ name, flags string }{
		{"tail-moov", ""}, {"faststart", "+faststart"},
		{"indexed", "+empty_moov+frag_keyframe+default_base_moof+global_sidx"},
		{"fragments", "+empty_moov+frag_keyframe+default_base_moof"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			video, audio, joined := filepath.Join(dir, "picture.mp4"), filepath.Join(dir, "sound.mp4"), filepath.Join(dir, "movie.mp4")
			makeTrack := func(path string, args ...string) Input {
				args = append([]string{"-nostdin", "-v", "error", "-f", "lavfi"}, args...)
				if tc.flags != "" {
					args = append(args, "-movflags", tc.flags)
				}
				if strings.Contains(tc.flags, "frag_keyframe") {
					args = append(args, "-frag_duration", "400000")
				}
				toolOutput(t, "ffmpeg", append(args, "-t", "4", path)...)
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				return Input{Source: &measuredSource{data: data}, Size: int64(len(data))}
			}
			v := makeTrack(video, "-i", "testsrc2=size=480x360:rate=24", "-c:v", "libx264", "-threads", "1", "-g", "12", "-bf", "2", "-video_track_timescale", "90000")
			audioArgs := []string{"-i", "sine=frequency=700:sample_rate=48000", "-c:a", "aac", "-b:a", "192k"}
			if tc.name == "faststart" {
				audioArgs = append([]string{"-itsoffset", "0.125"}, audioArgs...)
			}
			a := makeTrack(audio, audioArgs...)
			movie, err := New(t.Context(), v, a)
			if err != nil {
				t.Fatal(err)
			}
			for _, in := range []Input{v, a} {
				s := in.Source.(*measuredSource)
				if s.payloadBytes.Load() != 0 || s.indexBytes.Load() >= in.Size {
					t.Fatalf("preparation consumed track: index=%d, payload=%d, total=%d", s.indexBytes.Load(), s.payloadBytes.Load(), in.Size)
				}
			}
			data, err := io.ReadAll(io.NewSectionReader(movie.Reader(t.Context()), 0, movie.Size()))
			if err != nil || int64(len(data)) != movie.Size() || movie.Height() != 360 {
				t.Fatal("incomplete mux", len(data), movie.Size(), movie.Height(), err)
			}
			if err := os.WriteFile(joined, data, 0600); err != nil {
				t.Fatal(err)
			}
			vp, ap := verifyPackets(t, video, joined, "v"), verifyPackets(t, audio, joined, "a")
			for _, pair := range [][2][]packet{{vp, ap}, {ap, vp}} {
				i := 0
				for _, p := range pair[0] {
					for i+1 < len(pair[1]) && packetTime(t, pair[1][i+1].Pos) < packetTime(t, p.Pos) {
						i++
					}
					if math.Abs(packetTime(t, pair[1][i].DTS)-packetTime(t, p.DTS)) > .55 {
						t.Fatalf("poor interleaving: %s vs %s", p.DTS, pair[1][i].DTS)
					}
				}
			}
			for _, at := range []string{"0", "2.25", "3.8"} {
				out := toolOutput(t, "ffmpeg", "-nostdin", "-v", "error", "-xerror", "-ss", at, "-i", joined, "-t", "0.15", "-map", "0:v", "-map", "0:a", "-threads", "1", "-f", "framecrc", "pipe:1")
				if !bytes.Contains(out, []byte("\n0,")) || !bytes.Contains(out, []byte("\n1,")) {
					t.Fatalf("missing decoded track at %s: %s", at, out)
				}
			}
		})
	}
}

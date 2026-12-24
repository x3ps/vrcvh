package resolver

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestProgressiveProbe(t *testing.T) {
	path := filepath.Join(t.TempDir(), "combined.mp4")
	cmd := exec.CommandContext(t.Context(), "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "color=size=320x180:rate=10", "-f", "lavfi", "-i", "sine", "-t", "0.5", "-c:v", "libx264", "-c:a", "aac", "-movflags", "+faststart", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, out)
	}
	movie, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	moov := bytes.Index(movie, []byte("moov")) - 4
	end := moov + int(binary.BigEndian.Uint32(movie[moov:]))
	if end > 4096 {
		t.Fatal("expected compact front index")
	}
	// The interleaved AAC track has several runs with different chunk sizes.
	// Offsets here point to the first entry of each table, past its count.
	table := func(name string) int {
		at := bytes.LastIndex(movie[:end], []byte(name))
		if at < 0 {
			t.Fatal("missing fixture box", name)
		}
		return at + 12
	}
	stsc, stco, stts, stsz := table("stsc"), table("stco"), table("stts"), table("stsz")+4
	word := func(at int) uint32 { return binary.BigEndian.Uint32(movie[at:]) }
	runs, chunks := word(stsc-4), word(stco-4)
	if runs < 3 || word(stsc+16) < 2 || word(stts-4) != 2 || word(stsz-8) != 0 {
		t.Fatal("expected multiple AAC chunk mappings, variable sizes and a short final packet")
	}
	last := stsc + 12*int(runs-1)
	lastOffset := stco + 4*int(chunks-1)
	for _, tc := range []struct {
		name, replace string
		short, direct bool
		want          int
		mutate        func([]byte)
	}{
		{name: "hosted", want: 180}, // Valid multi-run mapping, last AAC chunk ends at EOF.
		{name: "zero first chunk", mutate: func(data []byte) {
			binary.BigEndian.PutUint32(data[stsc:], 0)
		}},
		{name: "duplicate chunk", mutate: func(data []byte) {
			binary.BigEndian.PutUint32(data[stsc+12:], 1)
		}},
		{name: "decreasing chunk", mutate: func(data []byte) {
			binary.BigEndian.PutUint32(data[stsc+24:], word(stsc+12)-1)
		}},
		{name: "past last chunk", mutate: func(data []byte) {
			binary.BigEndian.PutUint32(data[last:], chunks+1)
		}},
		{name: "zero samples per chunk", mutate: func(data []byte) {
			binary.BigEndian.PutUint32(data[stsc+4:], 0)
		}},
		{name: "bad description", mutate: func(data []byte) {
			binary.BigEndian.PutUint32(data[last+8:], 2)
		}},
		{name: "too few samples", mutate: func(data []byte) {
			binary.BigEndian.PutUint32(data[stsc+16:], word(stsc+16)-1)
		}},
		{name: "too many samples", mutate: func(data []byte) {
			binary.BigEndian.PutUint32(data[last+4:], word(last+4)+1)
		}},
		{name: "oversized run", mutate: func(data []byte) {
			binary.BigEndian.PutUint32(data[stsc+4:], ^uint32(0))
		}},
		{name: "zero timing count", mutate: func(data []byte) {
			binary.BigEndian.PutUint32(data[stts:], word(stsz-4))
			binary.BigEndian.PutUint32(data[stts+8:], 0)
		}},
		{name: "zero timing delta", mutate: func(data []byte) {
			binary.BigEndian.PutUint32(data[stts+4:], 0)
		}},
		{name: "empty sample", mutate: func(data []byte) {
			binary.BigEndian.PutUint32(data[stsz:], 0)
		}},
		{name: "overlapping chunks", mutate: func(data []byte) {
			binary.BigEndian.PutUint32(data[stco+4:], word(stco)+1)
		}},
		{name: "chunk crosses EOF", mutate: func(data []byte) {
			binary.BigEndian.PutUint32(data[lastOffset:], word(lastOffset)+1)
		}},
		{name: "direct", direct: true, want: 180},
		{name: "extended", short: true, want: 180},
		{name: "direct extended", short: true, direct: true, want: 180},
		{name: "different validator", short: true},
		{name: "duplicate extension validator", short: true},
		{name: "refused refresh extension", short: true},
		{name: "duplicate initial validator"},
		{name: "duplicate direct validator", direct: true},
		{name: "changed prefix", short: true},
		{name: "ignored extension", short: true},
		{name: "ignored range", direct: true},
		{name: "oversize moov"},
		{name: "mdat first"},
		{name: "no audio", replace: "soun"},
		{name: "no video", replace: "vide"},
		{name: "no timing", replace: "stts"},
		{name: "no sizes", replace: "stsz"},
		{name: "no mapping", replace: "stsc"},
		{name: "no offsets", replace: "stco"},
		{name: "encrypted", replace: "mp4a"},
		{name: "fragmented", replace: "udta"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := bytes.Clone(movie)
			if tc.mutate != nil {
				tc.mutate(data)
			}
			if tc.replace != "" {
				at := bytes.Index(data, []byte(tc.replace))
				if at < 0 {
					t.Fatal("missing fixture box", tc.replace)
				}
				copy(data[at:], "free")
				if tc.name == "fragmented" {
					copy(data[at:], "mvex")
				}
			}
			total := len(data)
			switch tc.name {
			case "oversize moov":
				binary.BigEndian.PutUint32(data[moov:], 32<<20)
				total = 64 << 20
			case "mdat first":
				copy(data[moov+4:], "mdat")
			}
			first := min(4096, len(data))
			if tc.short {
				first = moov + 32
			}
			var calls atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !tc.direct && r.Header.Get("Referer") != "https://example.org/" || r.Header.Get("Accept-Encoding") != "identity" {
					t.Error("lost route headers")
				}
				w.Header().Set("Accept-Ranges", "bytes")
				w.Header().Set("ETag", `"one"`)
				w.Header().Set("Content-Type", "application/octet-stream")
				body, wantRange := data[:first], "bytes=0-4095"
				if tc.name == "duplicate initial validator" || tc.name == "duplicate direct validator" {
					w.Header().Add("ETag", `"other"`)
				}
				if calls.Add(1) > 1 {
					body, wantRange = data[:end], fmt.Sprintf("bytes=0-%d", end-1)
					switch tc.name {
					case "refused refresh extension":
						w.WriteHeader(http.StatusGone)
						return
					case "duplicate extension validator":
						w.Header().Add("ETag", `"other"`)
					case "different validator":
						w.Header().Set("ETag", `"two"`)
					case "changed prefix":
						body = bytes.Clone(body)
						body[8] ^= 1
					case "ignored extension":
						w.Write(data)
						return
					}
				}
				if got := r.Header.Get("Range"); got != wantRange {
					t.Errorf("unexpected range %q, want %q", got, wantRange)
				}
				if tc.name == "ignored range" {
					w.Write(data)
					return
				}
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(body)-1, total))
				w.WriteHeader(http.StatusPartialContent)
				w.Write(body)
			}))
			defer s.Close()
			f := Format{URL: s.URL, Height: 1080, Headers: http.Header{"Referer": {"https://example.org/"}}}
			if tc.direct {
				src, direct, err := probe(t.Context(), s.URL, s.Client(), s.Client(), false)
				if tc.name == "duplicate direct validator" {
					if err != upstream || direct || len(src.Formats) != 0 || calls.Load() != 1 {
						t.Fatalf("ambiguous direct validator: direct=%v err=%v requests=%d", direct, err, calls.Load())
					}
					return
				}
				if err != nil || !direct {
					t.Fatal("lost direct media", err)
				}
				f = src.Formats[0]
			} else {
				if tc.name == "refused refresh extension" {
					err := ProbeTrack(WithRefresh(t.Context()), s.Client(), &f, false)
					if err != refused || f.Progressive || calls.Load() != 2 {
						t.Fatalf("refused extension: err=%v requests=%d", err, calls.Load())
					}
					return
				}
				err := ProbeTrack(t.Context(), s.Client(), &f, false)
				if tc.name == "duplicate initial validator" {
					if err != upstream || f.ETag != "" || f.Prefix != nil || calls.Load() != 1 {
						t.Fatalf("ambiguous hosted validator: tag=%q err=%v requests=%d", f.ETag, err, calls.Load())
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			wantCalls := int32(1)
			if tc.short {
				wantCalls++
			}
			wantPrefix := data[:first]
			if tc.name == "ignored range" {
				wantPrefix = nil
			}
			if f.ProgressiveHeight != tc.want || f.Progressive != (tc.want > 0) || calls.Load() != wantCalls || !bytes.Equal(f.Prefix, wantPrefix) {
				t.Fatalf("progressive=%v height=%d requests=%d prefix=%d", f.Progressive, f.ProgressiveHeight, calls.Load(), len(f.Prefix))
			}
		})
	}
}

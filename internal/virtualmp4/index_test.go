package virtualmp4

import (
	"bytes"
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/Eyevinn/mp4ff/mp4"
)

func TestIndexRejectsMalformedTables(t *testing.T) {
	type change struct {
		box    string
		offset int
		value  uint32
	}
	for _, tc := range []struct {
		name, flags string
		changes     []change
	}{
		{"classic", "+faststart", []change{
			{"url ", 0, 0}, // not self-contained
			{"stsz", 8, math.MaxUint32},
			{"stts", 8, math.MaxUint32},
			{"stsc", 12, 0},
			{"stsc", 16, 2},
			{"stco", 8, 1}, // inside ftyp
			{"stco", 8, math.MaxUint32},
			{"mp4a", -4, 0x656e6361}, // enca
		}},
		{"fragments", "+empty_moov+default_base_moof+global_sidx", []change{
			{"sidx", 8, 0},
			{"trun", 4, maxSamples + 1},
			{"trun", 8, math.MaxUint32}, // data before moof
			{"tfhd", 4, 0},
			{"tfdt", 4, math.MaxUint32},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "test.mp4")
			args := []string{"-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=duration=0.5", "-c:a", "aac", "-movflags", tc.flags}
			if tc.name == "fragments" {
				args = append(args, "-frag_duration", "200000")
			}
			toolOutput(t, "ffmpeg", append(args, path)...)
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			parse := func(data []byte) error {
				_, err := index(t.Context(), Input{Source: &measuredSource{data: data}, Size: int64(len(data))}, false)
				return err
			}
			if err := parse(original); err != nil {
				t.Fatalf("valid track: %v", err)
			}
			for _, m := range tc.changes {
				data := bytes.Clone(original)
				pos := bytes.Index(data, []byte(m.box))
				if pos < 0 {
					t.Fatalf("fixture missing %q", m.box)
				}
				binary.BigEndian.PutUint32(data[pos+4+m.offset:], m.value)
				if err := parse(data); err != unsupported {
					t.Errorf("%q offset %d value %d: %v", m.box, m.offset, m.value, err)
				}
			}
		})
	}
}

func TestIndexLargeChunkAndSignedComposition(t *testing.T) {
	trak := mp4.CreateEmptyTrak(1, 1000, "video", "und")
	table := trak.Mdia.Minf.Stbl
	const pos = 1<<32 + 64
	*table = mp4.StblBox{
		Co64: &mp4.Co64Box{ChunkOffset: []uint64{pos}},
		Stsc: &mp4.StscBox{Entries: []mp4.StscEntry{{FirstChunk: 1, SamplesPerChunk: 2}}},
		Stsz: &mp4.StszBox{SampleNumber: 2, SampleUniformSize: 100},
		Stts: &mp4.SttsBox{SampleCount: []uint32{2}, SampleTimeDelta: []uint32{40}},
		Ctts: &mp4.CttsBox{Version: 1, EndSampleNr: []uint32{0, 1, 2}, SampleOffset: []int32{40, -40}},
	}
	tr := &track{trak: trak}
	media := []extent{{pos, pos + 200}}
	if !tr.classic(media) || tr.samples[1].offset != pos+100 || tr.samples[1].cto != -40 {
		t.Fatal("lost 64-bit offset or signed PTS displacement")
	}
	if tr.classic([]extent{{pos, pos + 199}}) {
		t.Fatal("accepted sample crossing mdat boundary")
	}
	table.Ctts.Version = 0
	if tr.classic(media) {
		t.Fatal("accepted unsigned composition offset as a negative displacement")
	}
	table.Ctts.Version = 1
	table.Ctts.EndSampleNr[2] = 0
	if tr.classic(media) {
		t.Fatal("accepted wrapped ctts run")
	}
}

func TestIndexBoundsBeforeReading(t *testing.T) {
	for _, size := range []uint32{maxMoov + 1, math.MaxUint32} {
		p := make([]byte, 2048)
		binary.BigEndian.PutUint32(p, size)
		copy(p[4:], "moov")
		s := &measuredSource{data: p}
		if _, err := index(t.Context(), Input{Source: s, Size: int64(size)}, true); err != unsupported || s.indexBytes.Load() > int64(len(p)) {
			t.Fatalf("moov size %d: %v, read %d", size, err, s.indexBytes.Load())
		}
	}
}

func TestIndexSegmentOffsets(t *testing.T) {
	p := make([]byte, 44)
	p[0], p[11], p[31], p[35], p[39] = 1, 1, 1, 40, 10
	binary.BigEndian.PutUint64(p[20:], 1<<32)
	ranges, err := segmentRanges(p, 100, 1<<32+140, 1)
	if err != nil || len(ranges) != 1 || ranges[0] != (reference{extent: extent{1<<32 + 100, 1<<32 + 140}, to: 10}) {
		t.Fatalf("64-bit first offset: %v, %v", ranges, err)
	}
	binary.BigEndian.PutUint64(p[12:], math.MaxInt64-9)
	if _, err := segmentRanges(p, 100, math.MaxInt64, 1); err != unsupported {
		t.Fatal("accepted wrapped sidx presentation time")
	}
	binary.BigEndian.PutUint64(p[12:], 0)
	p[32] = 0x80
	if _, err := segmentRanges(p, 100, math.MaxInt64, 1); err != unsupported {
		t.Fatal("accepted hierarchical sidx")
	}
	p[32] = 0
	binary.BigEndian.PutUint64(p[20:], math.MaxUint64)
	if _, err := segmentRanges(p, 100, math.MaxInt64, 1); err != unsupported {
		t.Fatal("accepted wrapped sidx offset")
	}
}

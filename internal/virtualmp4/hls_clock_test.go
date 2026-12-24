package virtualmp4

import (
	"bytes"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/Eyevinn/mp4ff/mp4"
)

func playlistEnds(t *testing.T, data []byte) []int64 {
	t.Helper()
	var ends []int64
	var total int64
	for line := range strings.Lines(string(data)) {
		raw, ok := strings.CutPrefix(line, "#EXTINF:")
		if !ok {
			continue
		}
		sec, frac, ok := strings.Cut(strings.TrimSuffix(raw, ",\n"), ".")
		us, err := strconv.ParseInt(sec+frac, 10, 64)
		if !ok || len(frac) != 6 || err != nil || us <= 0 {
			t.Fatal("bad segment duration", line)
		}
		total += us
		ends = append(ends, total)
	}
	return ends
}

func TestHLSAbsoluteClock(t *testing.T) {
	const origin = uint64(1<<58 + 256)
	v := &timeline{scale: 15360}
	pos := origin
	for i := range 1601 {
		// 3.183333... and 3.216666... durations accumulate opposite rounding errors.
		frames := uint64(193)
		if i%4 == 0 {
			frames = 191
		}
		if i == 1600 {
			frames = 1
		}
		end := pos + 256*frames
		v.refs = append(v.refs, reference{from: pos, to: end})
		pos = end
	}
	l := Lazy{}
	l.tracks[0] = v
	data := l.playlist()
	ends := playlistEnds(t, data)
	if !bytes.Contains(data, []byte("#EXT-X-TARGETDURATION:4\n")) || len(ends) != len(v.refs) {
		t.Fatal("missing interval or wrong target")
	}
	for i, us := range ends {
		residual := int64(v.refs[i].to-origin)*1_000_000 - us*15360
		if residual < 0 || residual >= 15360 {
			t.Fatalf("segment %d: error %d/15360 us", i, residual)
		}
	}
	v.scale = 1
	if _, ok := v.boundary(math.MaxInt64); ok {
		t.Fatal("accepted microsecond overflow")
	}
}

func TestHLSDecodeBoundaries(t *testing.T) {
	video, audio, _, _ := indexedTracks(t)
	l, err := NewLazy(t.Context(), video, audio, 0)
	if err != nil {
		t.Fatal(err)
	}
	ends := playlistEnds(t, l.playlist())
	init, err := mp4.DecodeFile(bytes.NewReader(l.init))
	if err != nil {
		t.Fatal(err)
	}
	track := init.Moov.Traks[0]
	scale := int64(track.Mdia.Mdhd.Timescale)
	var start, prev int64
	for i := range l.parts {
		part, err := l.part(t.Context(), i)
		if err != nil {
			t.Fatal(err)
		}
		box, err := mp4.DecodeBox(0, bytes.NewReader(part.header))
		if err != nil {
			t.Fatal(err)
		}
		traf := box.(*mp4.MoofBox).Trafs[0]
		dts := int64(traf.Tfdt.BaseMediaDecodeTime())
		if i == 0 {
			start = dts
		} else if dts != prev {
			t.Fatalf("decode discontinuity at %d", i)
		}
		for _, run := range traf.Truns {
			for _, s := range run.Samples {
				dts += int64(s.Dur)
			}
		}
		if got := (dts - start) * 1_000_000 / scale; got != ends[i] {
			t.Fatalf("tfdt end %d != playlist %d at %d", got, ends[i], i)
		}
		prev = dts
	}
}

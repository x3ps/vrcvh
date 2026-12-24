package virtualmp4

import (
	"context"
	"encoding/binary"
	"math"
	"sync"

	"github.com/Eyevinn/mp4ff/mp4"
)

type fragment struct {
	moof  int64
	traf  *mp4.TrafBox
	media extent
}

func (c *indexCursor) fragment(b boxRange) (fragment, error) {
	box, err := c.decode(b, maxMoof)
	if err != nil {
		return fragment{}, err
	}
	m := box.(*mp4.MoofBox)
	if m.Mfhd == nil || m.Traf == nil || m.Traf.Tfhd == nil || m.Traf.Tfdt == nil || len(m.Traf.Truns) == 0 {
		return fragment{}, unsupported
	}
	data, err := c.header(b.end)
	if err != nil {
		return fragment{}, err
	}
	if data.name != "mdat" {
		return fragment{}, unsupported
	}
	return fragment{b.start, m.Traf, extent{data.body, data.end}}, nil
}

// Like manifest's sidx parser, offsets are relative to the END of sidx.
// A hierarchical reference is not a byte range of media samples.
type reference struct {
	extent
	from, to uint64 // absolute sidx presentation ticks
	sap      uint32 // starts_with_SAP, SAP_type and SAP_delta_time
}

func segmentRanges(p []byte, end, size int64, remaining int) ([]reference, error) {
	u32 := binary.BigEndian.Uint32
	if end < 0 || size < end || len(p) < 24 || u32(p[8:]) == 0 || u32(p)&0xffffff != 0 {
		return nil, unsupported
	}
	var first, start uint64
	switch p[0] {
	case 0:
		start = uint64(u32(p[12:]))
		first = uint64(u32(p[16:]))
		p = p[20:]
	case 1:
		if len(p) < 32 {
			return nil, unsupported
		}
		start = binary.BigEndian.Uint64(p[12:])
		first = binary.BigEndian.Uint64(p[20:])
		p = p[28:]
	default:
		return nil, unsupported
	}
	n := int(binary.BigEndian.Uint16(p[2:]))
	p = p[4:]
	if first > uint64(size-end) || n == 0 || n > remaining || len(p) != 12*n {
		return nil, unsupported
	}
	pos := end + int64(first)
	ranges := make([]reference, n)
	for i := range ranges {
		length := int64(u32(p))
		duration := uint64(u32(p[4:]))
		if length == 0 || length > math.MaxInt32 || length > size-pos || duration == 0 || start > math.MaxInt64-duration {
			return nil, unsupported
		}
		ranges[i] = reference{extent{pos, pos + length}, start, start + duration, u32(p[8:])}
		start += duration
		pos += length
		p = p[12:]
	}
	return ranges, nil
}

// Only the lazy route relies on the index clock and access points. The
// ordinary scanner uses byte ranges alone and checks every tfhd instead.
func (c *indexCursor) references(b boxRange, remaining int, trak *mp4.TrakBox) ([]reference, uint32, error) {
	if b.end-b.body > 32+12*maxFragments {
		return nil, 0, unsupported
	}
	data, err := c.read(b.body, b.end-b.body)
	if err != nil {
		return nil, 0, err
	}
	ranges, err := segmentRanges(data, b.end, c.Size, remaining)
	if err != nil {
		return nil, 0, err
	}
	if trak != nil && binary.BigEndian.Uint32(data[4:]) != trak.Tkhd.TrackID {
		return nil, 0, unsupported
	}
	// Do not silently skip a second init, media fragment or protection box.
	for pos := b.end; pos < ranges[0].start; {
		h, err := c.header(pos)
		if err != nil {
			return nil, 0, err
		}
		if h.end > ranges[0].start || h.name != "free" && h.name != "styp" && h.name != "skip" {
			return nil, 0, unsupported
		}
		pos = h.end
	}
	return ranges, binary.BigEndian.Uint32(data[8:]), nil
}

func (c *indexCursor) indexSegments(b boxRange, prev []fragment) ([]fragment, int64, error) {
	ranges, _, err := c.references(b, maxFragments-len(prev), nil)
	if err != nil {
		return nil, 0, err
	}
	out := append(prev, make([]fragment, len(ranges))...)
	ctx, cancel := context.WithCancelCause(c.ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	workers := min(4, len(ranges))
	for w := range workers {
		wg.Go(func() {
			for i := w; i < len(ranges); i += workers {
				r := ranges[i]
				cur := indexCursor{indexReader: c.indexReader, ctx: ctx, limit: r.end, segmentWindow: true}
				f, err := cur.segment(r.start)
				if err != nil {
					cancel(err)
					return
				}
				out[len(prev)+i] = f
			}
		})
	}
	wg.Wait()
	if err := context.Cause(ctx); err != nil {
		return nil, 0, err
	}
	return out, ranges[len(ranges)-1].end, nil
}

func (c *indexCursor) segment(pos int64) (fragment, error) {
	for pos < c.limit {
		b, err := c.header(pos)
		if err != nil {
			return fragment{}, err
		}
		switch b.name {
		case "styp", "emsg", "prft", "free":
			pos = b.end
		case "moof":
			f, err := c.fragment(b)
			if err != nil {
				return fragment{}, err
			}
			if f.media.end != c.limit {
				return fragment{}, unsupported
			}
			return f, nil
		default:
			return fragment{}, unsupported
		}
	}
	return fragment{}, unsupported
}

func (t *track) fragmented(trex *mp4.TrexBox, parts []fragment, count int) bool {
	s := t.trak.Mdia.Minf.Stbl
	if count == 0 || trex == nil || trex.TrackID != t.trak.Tkhd.TrackID || trex.DefaultSampleDescriptionIndex != 1 ||
		s.Stsz.SampleNumber != 0 || chunkCount(s) != 0 || len(s.Stts.SampleCount) != 0 || len(s.Stsc.Entries) != 0 ||
		s.Ctts != nil && len(s.Ctts.SampleOffset) != 0 || s.Stss != nil && len(s.Stss.SampleNumber) != 0 {
		return false
	}
	t.samples = make([]sample, 0, count)
	t.baseDTS = parts[0].traf.Tfdt.BaseMediaDecodeTime()
	dts := t.baseDTS
	for _, part := range parts {
		h := part.traf.Tfhd
		if h.TrackID != trex.TrackID || h.Flags &^ 0x02003b != 0 || h.HasSampleDescriptionIndex() && h.SampleDescriptionIndex != 1 ||
			part.traf.Tfdt.BaseMediaDecodeTime() != dts {
			return false
		}
		base := part.moof
		if h.HasBaseDataOffset() {
			if h.BaseDataOffset > math.MaxInt64 || h.Flags&mp4.TfhdDefaultBaseIsMoofFlag != 0 {
				return false
			}
			base = int64(h.BaseDataOffset)
		}
		off := base
		for _, run := range part.traf.Truns {
			if run.Flags &^ 0xf05 != 0 || run.HasFirstSampleFlags() && run.HasSampleFlags() {
				return false
			}
			if run.HasDataOffset() {
				delta := int64(run.DataOffset)
				if delta > math.MaxInt64-base {
					return false
				}
				off = base + delta
			}
			if off < part.media.start {
				return false
			}
			run.AddSampleDefaultValues(h, trex)
			for _, item := range run.Samples {
				if item.Size == 0 || int64(item.Size) > part.media.end-off || item.Dur == 0 ||
					dts > math.MaxInt64-math.MaxInt32-uint64(item.Dur) || run.Version == 0 && item.CompositionTimeOffset < 0 {
					return false
				}
				// sample_depends_on=0 is unknown. A clear non-sync bit
				// still means sync unless dependency is explicit.
				sync := item.Flags&mp4.NonSyncSampleFlags == 0 && item.Flags>>24&3 != 1
				t.samples = append(t.samples, sample{off, item.Size, item.Dur, item.CompositionTimeOffset, sync})
				off += int64(item.Size)
				dts += uint64(item.Dur)
			}
			part.media.start = off
		}
	}
	return true
}

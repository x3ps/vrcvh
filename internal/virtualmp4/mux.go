package virtualmp4

import (
	"context"
	"math"

	"github.com/Eyevinn/mp4ff/bits"
	"github.com/Eyevinn/mp4ff/mp4"
)

const (
	movieTicks      = 90000
	maxOutputHeader = 32 << 20
	maxOutputSpans  = 1 << 18
)

// A cursor owns the progressive tables for one track during muxing only.
type cursor struct {
	trak    *mp4.TrakBox
	samples []sample
	shift   int64 // decode origin on the edited movie timeline
	dts     uint64
	chunks  uint32
}

func mux(ctx context.Context, tracks [2]*track, sources [2]Source) (*File, error) {
	mvhd := mp4.CreateMvhd()
	mvhd.Timescale, mvhd.NextTrackID = movieTicks, 3
	moov := &mp4.MoovBox{}
	moov.AddChild(mvhd)
	var cursors [2]cursor
	var payload int64
	for i, t := range tracks {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c := &cursors[i]
		if err := c.prepare(t, uint32(i+1), &payload); err != nil {
			return nil, err
		}
		moov.AddChild(c.trak)
		mvhd.Duration = max(mvhd.Duration, c.trak.Tkhd.Duration)
	}
	if mvhd.Duration >= math.MaxUint32 {
		mvhd.Version = 1
	}
	f := &File{sources: sources, height: int(moov.Trak.Mdia.Minf.Stbl.Stsd.AvcX.Height)}
	// Use a conservative bound before the exact number of chunks is known.
	// This also handles a short mdat whose last chunk crosses 4 GiB after moov.
	wide := payload > math.MaxUint32-maxOutputHeader
	for _, c := range cursors {
		stbl := c.trak.Mdia.Minf.Stbl
		if wide {
			stbl.AddChild(&mp4.Co64Box{})
		} else {
			stbl.AddChild(&mp4.StcoBox{})
		}
	}
	var pos int64
	for len(cursors[0].samples)+len(cursors[1].samples) != 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		i := 0
		if cursors[1].nextTime() < cursors[0].nextTime() {
			i = 1
		}
		if err := cursors[i].appendChunk(f, i, &pos); err != nil {
			return nil, err
		}
	}
	if err := f.encodeHeader(moov, payload); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f, nil
}

func (c *cursor) prepare(t *track, id uint32, payload *int64) error {
	// Keep the codec description, dimensions, transform and media language,
	// but never propagate stale chunk tables, data references or track IDs.
	kind := "video"
	if id == 2 {
		kind = "audio"
	}
	scale := t.trak.Mdia.Mdhd.Timescale
	mdia := mp4.CreateEmptyTrak(id, scale, kind, "und").Mdia
	mdia.Mdhd.Language = t.trak.Mdia.Mdhd.Language
	tkhd := *t.trak.Tkhd
	tkhd.TrackID, tkhd.AlternateGroup = id, 0
	tkhd.Flags |= 3
	c.trak = &mp4.TrakBox{}
	c.trak.AddChild(&tkhd)
	c.samples = t.samples
	stbl := mdia.Minf.Stbl
	*stbl = mp4.StblBox{}
	stbl.AddChild(t.trak.Mdia.Minf.Stbl.Stsd)

	var duration uint64
	var presentationEnd int64
	var nSync, nDelta, nOffset int
	for i, s := range t.samples {
		if int64(s.size) > math.MaxInt64-maxOutputHeader-*payload || duration > math.MaxInt64-math.MaxInt32-uint64(s.duration) {
			return unsupported
		}
		*payload += int64(s.size)
		duration += uint64(s.duration)
		presentationEnd = max(presentationEnd, int64(duration)+int64(s.cto))
		if s.sync {
			nSync++
		}
		if i == 0 || s.duration != t.samples[i-1].duration {
			nDelta++
		}
		if i == 0 || s.cto != t.samples[i-1].cto {
			nOffset++
		}
	}
	if id == 1 && nSync == 0 || presentationEnd <= 0 || movieTime(duration, scale) < 0 {
		return unsupported
	}
	mdia.Mdhd.Duration = duration
	if duration >= math.MaxUint32 {
		mdia.Mdhd.Version = 1
	}
	if err := c.edits(t, uint64(presentationEnd)); err != nil {
		return err
	}
	c.trak.AddChild(mdia)

	n := len(t.samples)
	if nSync == n {
		nSync = 0 // No stss means every sample is independently accessible.
	}
	if n*4+nSync*4+nDelta*8+nOffset*8 > maxOutputHeader {
		return unsupported
	}
	stts := &mp4.SttsBox{SampleCount: make([]uint32, nDelta), SampleTimeDelta: make([]uint32, nDelta)}
	stbl.AddChild(stts)
	if nOffset > 1 || t.samples[0].cto != 0 {
		stbl.AddChild(&mp4.CttsBox{EndSampleNr: make([]uint32, nOffset+1), SampleOffset: make([]int32, nOffset)})
	}
	if nSync != 0 {
		stbl.AddChild(&mp4.StssBox{SampleNumber: make([]uint32, 0, nSync)})
	}
	stbl.AddChild(&mp4.StscBox{})
	stbl.AddChild(&mp4.StszBox{SampleNumber: uint32(n), SampleSize: make([]uint32, n)})
	d, o := -1, -1
	for i, s := range t.samples {
		stbl.Stsz.SampleSize[i] = s.size
		if d < 0 || stts.SampleTimeDelta[d] != s.duration {
			d++
			stts.SampleTimeDelta[d] = s.duration
		}
		stts.SampleCount[d]++
		if box := stbl.Ctts; box != nil {
			if o < 0 || box.SampleOffset[o] != s.cto {
				o++
				box.SampleOffset[o] = s.cto
			}
			box.EndSampleNr[o+1] = uint32(i + 1)
			if s.cto < 0 {
				box.Version = 1
			}
		}
		if s.sync && stbl.Stss != nil {
			stbl.Stss.SampleNumber = append(stbl.Stss.SampleNumber, uint32(i+1))
		}
	}
	return nil
}

// Convert absolute endpoints (not individual sample durations) to avoid drift.
// Leave headroom for adding an initial gap and comparing shifted timestamps.
func movieTime(t uint64, scale uint32) int64 {
	s := uint64(scale)
	if s == 0 || t/s >= math.MaxInt64/4/movieTicks {
		return -1
	}
	return int64(t/s*movieTicks + (t%s*movieTicks+s/2)/s)
}

// Progressive stts starts at zero. Move a nonzero tfdt into the leading
// empty edit, or consume it from an existing trim before adding any gap.
func (c *cursor) edits(t *track, end uint64) error {
	var gap, length, trim int64
	if edts := t.trak.Edts; edts != nil {
		if len(edts.Elst) != 1 {
			return unsupported
		}
		e := edts.Elst[0].Entries
		if len(e) == 2 && e[0].MediaTime == -1 {
			gap = movieTime(e[0].SegmentDuration, t.movieScale)
			e = e[1:]
		}
		if len(e) != 1 || e[0].MediaTime < 0 || e[0].MediaRateInteger != 1 || e[0].MediaRateFraction != 0 {
			return unsupported
		}
		trim = e[0].MediaTime
		length = movieTime(e[0].SegmentDuration, t.movieScale)
	}
	scale := t.trak.Mdia.Mdhd.Timescale
	if gap < 0 || length < 0 || t.baseDTS > math.MaxInt64 || movieTime(end, scale) < 0 {
		return unsupported
	}
	trim -= int64(t.baseDTS)
	if trim < 0 {
		delay := movieTime(uint64(-trim), scale)
		if delay < 0 || length != 0 && delay >= length {
			return unsupported
		}
		gap += delay
		if length != 0 {
			length -= delay
		}
		trim = 0
	}
	if uint64(trim) >= end {
		return unsupported
	}
	if length == 0 {
		length = movieTime(end-uint64(trim), scale)
	}
	if length <= 0 {
		return unsupported
	}
	c.shift = gap - movieTime(uint64(trim), scale)
	c.trak.Tkhd.Duration = uint64(gap + length)
	if c.trak.Tkhd.Duration >= math.MaxUint32 {
		c.trak.Tkhd.Version = 1
	}
	if gap != 0 || t.trak.Edts != nil {
		elst := &mp4.ElstBox{}
		if gap > math.MaxUint32 || length > math.MaxUint32 || trim > math.MaxInt32 {
			elst.Version = 1
		}
		if gap != 0 {
			elst.Entries = append(elst.Entries, mp4.ElstEntry{SegmentDuration: uint64(gap), MediaTime: -1, MediaRateInteger: 1})
		}
		elst.Entries = append(elst.Entries, mp4.ElstEntry{SegmentDuration: uint64(length), MediaTime: trim, MediaRateInteger: 1})
		edts := &mp4.EdtsBox{}
		edts.AddChild(elst)
		c.trak.AddChild(edts)
	}
	return nil
}

func (c *cursor) nextTime() int64 {
	if len(c.samples) == 0 {
		return math.MaxInt64
	}
	return c.shift + movieTime(c.dts, c.trak.Mdia.Mdhd.Timescale)
}

func (c *cursor) appendChunk(f *File, stream int, pos *int64) error {
	stbl := c.trak.Mdia.Minf.Stbl
	if stbl.Co64 != nil {
		stbl.Co64.ChunkOffset = append(stbl.Co64.ChunkOffset, uint64(*pos))
	} else {
		stbl.Stco.ChunkOffset = append(stbl.Stco.ChunkOffset, uint32(*pos))
	}
	start := c.dts
	var count uint32
	for _, s := range c.samples {
		if !f.appendSample(stream, s, pos) {
			return unsupported
		}
		c.dts += uint64(s.duration)
		count++
		if (c.dts-start)*4 >= uint64(c.trak.Mdia.Mdhd.Timescale) {
			break
		}
	}
	c.samples = c.samples[count:]
	c.chunks++
	if entries := stbl.Stsc.Entries; len(entries) == 0 || entries[len(entries)-1].SamplesPerChunk != count {
		return stbl.Stsc.AddEntry(c.chunks, count, 1)
	}
	return nil
}

func (f *File) encodeHeader(moov *mp4.MoovBox, payload int64) error {
	ftyp := mp4.NewFtyp("isom", 512, []string{"isom", "iso2", "avc1", "mp41"})
	mdat := uint64(payload) + 8
	large := mdat > math.MaxUint32
	if large {
		mdat += 8
	}
	size := ftyp.Size() + moov.Size() + (mdat - uint64(payload))
	if size > maxOutputHeader {
		return unsupported
	}
	for _, t := range moov.Traks {
		stbl := t.Mdia.Minf.Stbl
		if stbl.Co64 != nil {
			for i := range stbl.Co64.ChunkOffset {
				stbl.Co64.ChunkOffset[i] += size
			}
		} else {
			for i := range stbl.Stco.ChunkOffset {
				stbl.Stco.ChunkOffset[i] += uint32(size)
			}
		}
	}
	sw := bits.NewFixedSliceWriter(int(size))
	if err := ftyp.EncodeSW(sw); err != nil {
		return err
	}
	if err := moov.EncodeSW(sw); err != nil {
		return err
	}
	if err := mp4.EncodeHeaderWithSizeSW("mdat", mdat, large, sw); err != nil {
		return err
	}
	if sw.AccError() != nil || sw.Offset() != int(size) {
		return unsupported
	}
	f.header = sw.Bytes()
	return nil
}

package virtualmp4

import (
	"context"
	"math"
	"math/big"
	"sort"

	"github.com/Eyevinn/mp4ff/bits"
	"github.com/Eyevinn/mp4ff/mp4"
)

func encodeBoxes(boxes ...mp4.Box) ([]byte, error) {
	var n uint64
	for _, b := range boxes {
		n += b.Size()
	}
	if n > maxOutputHeader {
		return nil, unsupported
	}
	w := bits.NewFixedSliceWriter(int(n))
	for _, b := range boxes {
		if err := b.EncodeSW(w); err != nil {
			return nil, unsupported
		}
	}
	if w.AccError() != nil || w.Offset() != int(n) {
		return nil, unsupported
	}
	return w.Bytes(), nil
}

// Start from empty tables and local references. tfdt remains on the original
// media clock; only edit durations change units in the new movie.
func (l *Lazy) initSegment() ([]byte, error) {
	moov := &mp4.MoovBox{}
	mvhd := mp4.CreateMvhd()
	mvhd.Timescale, mvhd.NextTrackID = movieTicks, 3
	moov.AddChild(mvhd)
	mvex := mp4.NewMvexBox()
	for i, t := range l.tracks {
		id := uint32(i + 1)
		orig := t.movie.Trak
		md := mp4.CreateEmptyTrak(id, t.mediaScale(), [2]string{"video", "audio"}[i], "und").Mdia
		md.Mdhd.Language = orig.Mdia.Mdhd.Language
		*md.Minf.Stbl.Stsd = *orig.Mdia.Minf.Stbl.Stsd
		k := *orig.Tkhd
		k.TrackID, k.AlternateGroup, k.Duration = id, 0, 0
		k.Flags |= 3
		trak := &mp4.TrakBox{}
		trak.AddChild(&k)
		if orig.Edts != nil {
			list := &mp4.ElstBox{Version: 1}
			for _, entry := range orig.Edts.Elst[0].Entries {
				entry.SegmentDuration = uint64(movieTime(entry.SegmentDuration, t.movie.Mvhd.Timescale))
				list.Entries = append(list.Entries, entry)
			}
			e := &mp4.EdtsBox{}
			e.AddChild(list)
			trak.AddChild(e)
		}
		trak.AddChild(md)
		moov.AddChild(trak)
		mvex.AddChild(mp4.CreateTrex(id))
	}
	moov.AddChild(mvex)
	return encodeBoxes(mp4.NewFtyp("iso6", 1, []string{"iso6", "isom", "avc1", "mp41"}), moov)
}

type section struct {
	from, to             int64 // edited movie ticks for slot sizing
	aacFrom, aacTo       int64 // packet ends in (aacFrom, aacTo] on the audio media clock
	audioStart, audioEnd int
	extent               // fixed MP4 slot
}

func mediaTrim(t *timeline) int64 {
	if e := t.movie.Trak.Edts; e != nil {
		entries := e.Elst[0].Entries
		return entries[len(entries)-1].MediaTime
	}
	return 0
}

// Express each video decode boundary on the audio media and index clocks.
// Keep trims in media ticks and gaps in the emitted edit list's movie ticks.
// The products of a timestamp and two timescales can exceed 64 bits. Reuse
// the scratch integers for the whole index, never in the sample loop.
func audioCuts(v, a *timeline) func(uint64) (media, index int64, exact, ok bool) {
	var num, den, offset, q, rem, tmp big.Int
	den.SetInt64(int64(v.scale) * movieTicks)
	offset.Mul(offset.SetInt64(v.gap-a.gap), tmp.SetInt64(int64(v.scale)))
	base := v.firstDTS - mediaTrim(v)
	trim := mediaTrim(a)
	return func(tick uint64) (int64, int64, bool, bool) {
		num.SetInt64(base)
		num.Add(&num, tmp.SetUint64(tick-v.refs[0].from))
		num.Mul(&num, tmp.SetInt64(movieTicks))
		num.Add(&num, &offset)
		num.Mul(&num, tmp.SetInt64(int64(a.mediaScale())))
		q.DivMod(&num, &den, &rem)
		q.Add(&q, tmp.SetInt64(trim))
		if !q.IsInt64() {
			return 0, 0, false, false
		}
		media := q.Int64()
		// The first audio tfdt anchors the sidx, even for an edited
		// presentation origin or an index with a different timescale.
		q.Sub(&q, tmp.SetInt64(a.firstDTS))
		if a.scale != a.mediaScale() {
			num.Mul(&q, &den)
			num.Add(&num, &rem)
			num.Mul(&num, tmp.SetInt64(int64(a.scale)))
			tmp.Mul(tmp.SetInt64(int64(a.mediaScale())), &den)
			q.DivMod(&num, &tmp, &rem)
		}
		q.Add(&q, tmp.SetUint64(a.refs[0].from))
		return media, q.Int64(), rem.Sign() == 0, q.IsInt64()
	}
}

func (l *Lazy) sections() error {
	v, a := l.tracks[0], l.tracks[1]
	begin, end := a.at(a.refs[0].from), a.at(a.refs[len(a.refs)-1].to)
	if !near(begin, v.at(v.refs[0].from), movieTicks) || !near(end, v.at(v.refs[len(v.refs)-1].to), movieTicks) {
		return unsupported
	}
	l.parts = make([]section, len(v.refs))
	cut := audioCuts(v, a)
	var audioStart int
	var aacFrom int64
	for i, r := range v.refs {
		p := &l.parts[i]
		// Demuxers seek the other track at the key frame's DTS, not its
		// PTS. Keep the AAC frame covering that instant in this fragment.
		p.from, p.to = v.at(r.from)-v.delay, v.at(r.to)-v.delay
		if i == 0 {
			p.from = min(p.from, begin)
		}
		p.audioStart, p.aacFrom = audioStart, aacFrom
		if i == len(v.refs)-1 {
			p.to = max(p.to, end)
			p.audioEnd, p.aacTo = len(a.refs), math.MaxInt64
		} else {
			media, index, exact, ok := cut(r.to)
			if !ok {
				return unsupported
			}
			p.aacTo, aacFrom = media, media
			audioStart = sort.Search(len(a.refs), func(j int) bool { return int64(a.refs[j].to) > index })
			p.audioEnd = audioStart
			// Share a reference only if the cut is strictly inside it.
			if audioStart < len(a.refs) {
				from := int64(a.refs[audioStart].from)
				if from < index || from == index && !exact {
					p.audioEnd++
				}
			}
		}
		if p.audioStart >= p.audioEnd || p.audioEnd-p.audioStart > 32 {
			return unsupported
		}
	}
	return nil
}

func (l *Lazy) audio(ctx context.Context, p section, initial *track) (*track, error) {
	a := l.tracks[1]
	out := &track{trak: a.movie.Trak}
	var next uint64
	for j := p.audioStart; j < p.audioEnd; j++ {
		tr := initial
		if j != 0 || tr == nil {
			var err error
			tr, err = a.metadata(ctx, j, false)
			if err != nil {
				return nil, err
			}
		}
		if j > p.audioStart && next != tr.baseDTS {
			return nil, unsupported
		}
		next = tr.baseDTS
		for _, s := range tr.samples {
			end := int64(next + uint64(s.duration))
			if end > p.aacFrom && end <= p.aacTo {
				if len(out.samples) == 0 {
					out.baseDTS = next
				}
				out.samples = append(out.samples, s)
			}
			next += uint64(s.duration)
		}
	}
	return out, nil
}

func (l *Lazy) build(ctx context.Context, i int, initial [2]*track) (*File, error) {
	video := initial[0]
	var audio *track
	if video == nil {
		err := pair(ctx, func(ctx context.Context, j int) error {
			var err error
			if j == 0 {
				video, err = l.tracks[0].metadata(ctx, i, false)
			} else {
				audio, err = l.audio(ctx, l.parts[i], nil)
			}
			return err
		})
		if err != nil {
			return nil, err
		}
	} else {
		var err error
		audio, err = l.audio(ctx, l.parts[i], initial[1])
		if err != nil {
			return nil, trackError(1, err)
		}
	}
	moof := &mp4.MoofBox{}
	moof.AddChild(mp4.CreateMfhd(uint32(i + 1)))
	var cursors [2]cursor
	f := &File{}
	for j, tr := range [2]*track{video, audio} {
		// A short GOP may span no AAC packet end. The next fragment
		// owns that packet, still at its original decode timestamp.
		if j == 1 && len(tr.samples) == 0 {
			continue
		}
		traf := &mp4.TrafBox{}
		traf.AddChild(mp4.CreateTfhd(uint32(j + 1)))
		traf.AddChild(mp4.CreateTfdt(tr.baseDTS))
		moof.AddChild(traf)
		cursors[j] = cursor{trak: tr.trak, dts: tr.baseDTS, shift: l.tracks[j].shift, samples: tr.samples}
		f.sources[j] = l.tracks[j].input.Source
	}
	var pos int64
	for len(cursors[0].samples)+len(cursors[1].samples) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		j := 0
		// On HLS seek FFmpeg drops everything before the video keyframe,
		// including a whole AAC run if its preroll puts it first in mdat.
		// Lead later fragments with video, then resume normal DTS order.
		if len(cursors[1].samples) > 0 && (len(cursors[0].samples) == 0 ||
			(i == 0 || pos != 0) && cursors[1].nextTime() < cursors[0].nextTime()) {
			j = 1
		}
		c := &cursors[j]
		run := mp4.CreateTrun(0)
		run.DataOffset = int32(pos)
		start := c.dts
		for _, s := range c.samples {
			if !f.appendSample(j, s, &pos) || pos > math.MaxInt32 {
				return nil, unsupported
			}
			flags := uint32(mp4.NonSyncSampleFlags)
			if s.sync {
				flags = mp4.SyncSampleFlags
			}
			run.AddSample(mp4.NewSample(flags, s.duration, s.size, s.cto))
			c.dts += uint64(s.duration)
			if (c.dts-start)*4 >= uint64(l.tracks[j].mediaScale()) {
				break
			}
		}
		c.samples = c.samples[len(run.Samples):]
		moof.Trafs[j].AddChild(run)
	}
	header := int64(moof.Size()) + 8
	if header > maxMoof || header+pos+8 > l.parts[i].end-l.parts[i].start {
		return nil, unsupported
	}
	for _, traf := range moof.Trafs {
		for _, run := range traf.Truns {
			run.DataOffset += int32(header)
		}
	}
	w := bits.NewFixedSliceWriter(int(header))
	if moof.EncodeSW(w) != nil || mp4.EncodeHeaderWithSizeSW("mdat", uint64(pos+8), false, w) != nil || w.AccError() != nil || w.Offset() != int(header) {
		return nil, unsupported
	}
	f.header = w.Bytes()
	return f, nil
}

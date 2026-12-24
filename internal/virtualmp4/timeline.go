package virtualmp4

import (
	"context"
	"math"
	"sync"
	"unsafe"

	"github.com/Eyevinn/mp4ff/mp4"
)

// A timeline owns the global index and its own bounded sample table cache.
type timeline struct {
	delay              int64 // presentation start minus decode start, in movie ticks
	input              Input
	movie              *mp4.MoovBox
	refs               []reference
	scale              uint32
	video              bool
	shift, gap, length int64 // edited movie ticks
	origin             int64 // adjustment from sidx to the media presentation clock
	firstPTS, firstDTS int64 // unrounded video media ticks
	budget             *indexReader
	mu                 sync.Mutex
	charged            []bool
	cache              lazyCache[track]
}

// A nil timeline is not a corrupt index: the file needs the ordinary scanner.
func globalIndex(ctx context.Context, in Input, video bool) (*timeline, error) {
	if in.Source == nil || in.Size < 8 {
		return nil, unsupported
	}
	t := &timeline{input: in, video: video, budget: &indexReader{Input: in}}
	c := indexCursor{indexReader: t.budget, ctx: ctx, limit: in.Size}
	for pos := int64(0); pos < in.Size; {
		b, err := c.header(pos)
		if err != nil {
			return nil, err
		}
		pos = b.end
		switch b.name {
		case "free", "skip", "wide", "mfra":
		case "ftyp", "styp", "emsg", "prft":
			if t.refs != nil {
				return nil, unsupported
			}
		case "moov":
			if t.movie != nil {
				return nil, unsupported
			}
			t.movie, err = c.movie(b, video)
			if err != nil {
				return nil, err
			}
			if t.movie.Mvex == nil {
				return nil, nil
			}
		case "sidx":
			if t.movie == nil {
				return nil, unsupported
			}
			if t.refs != nil { // multiple local indexes
				return nil, nil
			}
			t.refs, t.scale, err = c.references(b, maxFragments, t.movie.Trak)
			if err != nil {
				return nil, err
			}
			pos = t.refs[len(t.refs)-1].end
		case "moof", "mdat":
			if t.refs != nil {
				return nil, unsupported
			}
			return nil, nil
		default:
			return nil, unsupported
		}
	}
	if len(t.refs) == 0 || !t.edits() {
		return nil, unsupported
	}
	var prev int64
	for _, r := range t.refs {
		if movieTime(r.to, t.scale) <= movieTime(r.from, t.scale) {
			return nil, unsupported
		}
		if video {
			end, ok := t.boundary(r.to)
			if !ok || end <= prev {
				return nil, unsupported
			}
			prev = end
		}
	}
	t.charged = make([]bool, len(t.refs))
	return t, nil
}

func (t *timeline) mediaScale() uint32 { return t.movie.Trak.Mdia.Mdhd.Timescale }

func (t *timeline) edits() bool {
	e := t.movie.Trak.Edts
	if e == nil {
		return true
	}
	if len(e.Elst) != 1 {
		return false
	}
	entries := e.Elst[0].Entries
	for _, entry := range entries {
		if entry.MediaRateInteger != 1 || entry.MediaRateFraction != 0 {
			return false
		}
	}
	if len(entries) == 2 && entries[0].MediaTime == -1 {
		t.gap = movieTime(entries[0].SegmentDuration, t.movie.Mvhd.Timescale)
		entries = entries[1:]
	}
	if len(entries) != 1 || entries[0].MediaTime < 0 {
		return false
	}
	trim := movieTime(uint64(entries[0].MediaTime), t.mediaScale())
	t.length = movieTime(entries[0].SegmentDuration, t.movie.Mvhd.Timescale)
	t.shift = t.gap - trim
	return trim >= 0 && t.gap >= 0 && t.length >= 0
}

func (t *timeline) at(ticks uint64) int64 {
	return movieTime(ticks, t.scale) + t.origin + t.shift
}

// Count each source reference once, not every seek back to an evicted part.
func (t *timeline) charge(i int, r *indexReader) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.charged[i] {
		return true
	}
	b := t.budget
	if b.bytes.Add(r.bytes.Load()) > maxMetadata || b.requests.Add(r.requests.Load()) > 3*maxFragments ||
		b.boxes.Add(r.boxes.Load()) > 16*maxFragments || b.samples.Add(r.samples.Load()) > maxSamples {
		return false
	}
	t.charged[i] = true
	return true
}

func (tr *track) retainedBytes() int {
	return int(unsafe.Sizeof(*tr)) + cap(tr.samples)*int(unsafe.Sizeof(sample{}))
}

// Adjacent output parts can use different slices of the same AAC reference.
// The cached table stays immutable; audio cuts are made in a separate track.
func (t *timeline) metadata(ctx context.Context, i int, first bool) (*track, error) {
	return t.cache.get(ctx, i, trackCacheBytes, (*track).retainedBytes, func(ctx context.Context) (*track, error) {
		return t.read(ctx, i, first)
	})
}

// Only the first reference may establish the relationship between the movie,
// media and index clocks. All later cold seeks must satisfy the same relation.
func (t *timeline) read(ctx context.Context, i int, first bool) (*track, error) {
	r := t.refs[i]
	c := indexCursor{indexReader: &indexReader{Input: t.input}, ctx: ctx, limit: r.end, segmentWindow: true}
	part, err := c.segment(r.start)
	if err != nil {
		return nil, err
	}
	tr := &track{trak: t.movie.Trak, movieScale: t.movie.Mvhd.Timescale}
	if !t.charge(i, c.indexReader) || !tr.fragmented(t.movie.Mvex.Trex, []fragment{part}, int(c.samples.Load())) || !tr.samples[0].sync {
		return nil, unsupported
	}
	dts := int64(tr.baseDTS)
	lo, hi := int64(math.MaxInt64), int64(0)
	for _, s := range tr.samples {
		if !t.video && s.cto != 0 {
			return nil, unsupported
		}
		pts := dts + int64(s.cto)
		lo, hi = min(lo, pts), max(hi, pts+int64(s.duration))
		dts += int64(s.duration)
	}
	scale := t.mediaScale()
	start, end := movieTime(uint64(lo), scale), movieTime(uint64(hi), scale)
	base := movieTime(tr.baseDTS, scale)
	if lo < 0 || start < 0 || end <= start || base < 0 || movieTime(uint64(dts), scale) < 0 {
		return nil, unsupported
	}
	if first {
		idx := movieTime(r.from, t.scale)
		if t.video {
			if r.from != uint64(lo) && r.from != tr.baseDTS && (t.movie.Trak.Edts == nil || idx != start+t.shift) {
				return nil, unsupported
			}
		} else if idx != start && idx != start+t.shift {
			return nil, unsupported
		}
		t.firstPTS, t.firstDTS = lo, int64(tr.baseDTS)
		t.origin = start - idx
		t.delay = start - base
		if t.length != 0 && !near(t.gap+t.length, t.at(t.refs[len(t.refs)-1].to), 1+movieTicks/int64(t.movie.Mvhd.Timescale)) {
			return nil, unsupported
		}
	}
	if t.video {
		// Copying SAP deltas requires one unchanged presentation interval per
		// reference. Even a single media tick can disappear at movie precision.
		from, to := int64(r.from-t.refs[0].from), int64(r.to-t.refs[0].from)
		if lo-t.firstPTS != from || hi-t.firstPTS != to ||
			int64(tr.baseDTS)-t.firstDTS != from || dts-t.firstDTS != to {
			return nil, unsupported
		}
		// Type 1 at the start rules out earlier-presented leading pictures.
		if r.sap == 0x90000000 && int64(tr.baseDTS)+int64(tr.samples[0].cto) != lo {
			return nil, unsupported
		}
	} else if start+t.shift != t.at(r.from) || end+t.shift != t.at(r.to) {
		// An approximate audio boundary can put the same frame on both
		// sides of a cold seek or omit the last frame.
		return nil, unsupported
	}
	return tr, nil
}

func near(a, b, delta int64) bool { return a >= b-delta && a <= b+delta }

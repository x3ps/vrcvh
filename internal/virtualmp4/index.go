package virtualmp4

import (
	"context"
	"encoding/binary"
	"io"
	"sync/atomic"

	"github.com/Eyevinn/mp4ff/bits"
	"github.com/Eyevinn/mp4ff/mp4"
)

// Limits are per input, shared by every sidx worker. Bound the expanded
// sample count separately: both stsz and trun can describe it in a few bytes.
const (
	maxSamples   = 1_000_000
	maxFragments = 2048
	maxMetadata  = 24 << 20
	maxMoov      = 16 << 20
	maxMoof      = 1 << 20
)

type indexReader struct {
	Input
	requests atomic.Int64
	bytes    atomic.Int64
	boxes    atomic.Int64
	samples  atomic.Int64
}

type extent struct{ start, end int64 }

type boxRange struct {
	extent
	body int64
	name string
}

// A small forward window keeps typical moof + mdat headers in one request.
// Never reuse its storage: mp4ff can retain slices of a decoded box.
type indexCursor struct {
	*indexReader
	ctx           context.Context
	limit         int64
	offset        int64
	window        []byte
	segmentWindow bool
}

func (c *indexCursor) read(off, size int64) ([]byte, error) {
	if err := c.ctx.Err(); err != nil {
		return nil, err
	}
	if size > c.limit-off {
		return nil, unsupported
	}
	skip := off - c.offset
	if skip >= 0 && skip+size <= int64(len(c.window)) {
		return c.window[skip : skip+size], nil
	}
	// Scale down for small references (in particular, short audio
	// fragments). The initial read should not swallow an entire segment.
	window := int64(1536)
	if c.segmentWindow {
		window = 4096
	}
	window = min(window, (c.limit-off)/4)
	n := max(size, window)
	if c.requests.Add(1) > 3*maxFragments || c.bytes.Add(n) > maxMetadata {
		return nil, unsupported
	}
	c.offset, c.window = off, make([]byte, n)
	got, err := c.Source.ReadIndex(c.ctx, c.window, off)
	if err != nil && !(err == io.EOF && got == len(c.window)) {
		return nil, err
	}
	if got != len(c.window) {
		return nil, io.ErrUnexpectedEOF
	}
	return c.window[:size], nil
}

func (c *indexCursor) header(off int64) (boxRange, error) {
	if c.boxes.Add(1) > 16*maxFragments {
		return boxRange{}, unsupported
	}
	p, err := c.read(off, 8)
	if err != nil {
		return boxRange{}, err
	}
	name := string(p[4:8])
	n, header := int64(binary.BigEndian.Uint32(p)), int64(8)
	switch n {
	case 0:
		if name != "mdat" || c.limit != c.Size {
			return boxRange{}, unsupported
		}
		n = c.Size - off
	case 1:
		p, err = c.read(off, 16)
		if err != nil {
			return boxRange{}, err
		}
		n, header = int64(binary.BigEndian.Uint64(p[8:])), 16
	}
	if n < header || n > c.limit-off {
		return boxRange{}, unsupported
	}
	return boxRange{extent{off, off + n}, off + header, name}, nil
}

func (c *indexCursor) decode(b boxRange, limit int64) (mp4.Box, error) {
	if b.end-b.start > limit || b.body-b.start != 8 {
		return nil, unsupported
	}
	data, err := c.read(b.start, b.end-b.start)
	if err != nil {
		return nil, err
	}
	if !c.validateChildren(b.name, data[8:]) {
		return nil, unsupported
	}
	box, err := mp4.DecodeBoxSR(uint64(b.start), bits.NewFixedSliceReader(data))
	if err != nil {
		return nil, unsupported
	}
	return box, nil
}

func (c *indexCursor) movie(b boxRange, video bool) (*mp4.MoovBox, error) {
	box, err := c.decode(b, maxMoov)
	if err != nil {
		return nil, err
	}
	movie := box.(*mp4.MoovBox)
	if !validMovie(movie, video) {
		return nil, unsupported
	}
	return movie, nil
}

func index(ctx context.Context, in Input, video bool) (*track, error) {
	if in.Source == nil || in.Size < 8 {
		return nil, unsupported
	}
	c := indexCursor{indexReader: &indexReader{Input: in}, ctx: ctx, limit: in.Size}
	var movie *mp4.MoovBox
	var media []extent
	var fragments []fragment
	for pos := int64(0); pos < in.Size; {
		b, err := c.header(pos)
		if err != nil {
			return nil, err
		}
		pos = b.end
		switch b.name {
		case "ftyp", "free", "skip", "wide", "styp", "mfra", "emsg", "prft":
		case "moov":
			if movie != nil {
				return nil, unsupported
			}
			movie, err = c.movie(b, video)
			if err != nil {
				return nil, err
			}
		case "mdat":
			media = append(media, extent{b.body, b.end})
		case "moof", "sidx":
			if movie == nil || movie.Mvex == nil || len(media) != 0 || len(fragments) >= maxFragments {
				return nil, unsupported
			}
			if b.name == "moof" {
				c.segmentWindow = true
				f, err := c.fragment(b)
				if err != nil {
					return nil, err
				}
				fragments = append(fragments, f)
				pos = f.media.end
			} else {
				fragments, pos, err = c.indexSegments(b, fragments)
				if err != nil {
					return nil, err
				}
			}
		default:
			return nil, unsupported
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if movie == nil {
		return nil, unsupported
	}
	t := &track{trak: movie.Trak, movieScale: movie.Mvhd.Timescale}
	if movie.Mvex == nil {
		if !t.classic(media) {
			return nil, unsupported
		}
	} else if len(media) != 0 || !t.fragmented(movie.Mvex.Trex, fragments, int(c.samples.Load())) {
		return nil, unsupported
	}
	if !t.samples[0].sync {
		return nil, unsupported
	}
	return t, nil
}

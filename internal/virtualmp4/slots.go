package virtualmp4

import (
	"context"
	"encoding/binary"
	"io"
	"math"
	"sort"

	"github.com/Eyevinn/mp4ff/mp4"
)

// A slot includes all source bytes that could contribute samples. Reserve a
// bounded header for two trafs, up to 256 samples/s combined, and one trun per
// quarter-second per track. Never spend the last 8 bytes on sample data.
func (l *Lazy) layout() error {
	v, a := l.tracks[0], l.tracks[1]
	idx := &mp4.SidxBox{Version: 1, ReferenceID: 1, Timescale: v.scale, EarliestPresentationTime: v.refs[0].from, SidxRefs: make([]mp4.SidxRef, len(l.parts))}
	pos := int64(len(l.init)) + int64(idx.Size())
	for i, r := range v.refs {
		p := &l.parts[i]
		ticks := p.to - p.from
		if ticks <= 0 || ticks > math.MaxUint32 {
			return unsupported
		}
		quarters := (ticks*4 + movieTicks - 1) / movieTicks
		header := min(int64(maxMoof), 256+quarters*(64*16+2*20))
		n := r.end - r.start + header + 8
		for _, ref := range a.refs[p.audioStart:p.audioEnd] {
			n += ref.end - ref.start
		}
		if n > math.MaxInt32 {
			return unsupported
		}
		p.extent = extent{pos, pos + n}
		pos += n
		// Each slot retains all video samples in decode order. AAC is recut
		// independently and says nothing about the video random access point.
		ref := mp4.SidxRef{
			ReferencedSize:     uint32(n),
			SubSegmentDuration: uint32(r.to - r.from),
			StartsWithSAP:      uint8(r.sap >> 31),
			SAPType:            uint8(r.sap >> 28 & 7),
			SAPDeltaTime:       r.sap & 0x0fffffff,
		}
		// Zero means unknown. Never infer a SAP type from the sync flag.
		if ref.SAPType == 7 || ref.SAPDeltaTime >= ref.SubSegmentDuration || ref.StartsWithSAP != 0 && ref.SAPDeltaTime != 0 {
			return unsupported
		}
		idx.SidxRefs[i] = ref
	}
	var err error
	l.sidx, err = encodeBoxes(idx)
	return err
}

func (l *Lazy) Size() int64                            { return l.parts[len(l.parts)-1].end }
func (l *Lazy) Reader(ctx context.Context) io.ReaderAt { return &lazyReader{l, ctx} }

type lazyReader struct {
	*Lazy
	ctx context.Context
}

func (r *lazyReader) ReadAt(buf []byte, off int64) (int, error) {
	if off < 0 {
		return 0, io.ErrUnexpectedEOF
	}
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n := 0
	if off < int64(len(r.init)) {
		n = copy(buf, r.init[off:])
		off += int64(n)
	}
	if n < len(buf) && off < int64(len(r.init)+len(r.sidx)) {
		m := copy(buf[n:], r.sidx[off-int64(len(r.init)):])
		n += m
		off += int64(m)
	}
	i := sort.Search(len(r.parts), func(i int) bool { return r.parts[i].end > off })
	for n < len(buf) {
		if i == len(r.parts) {
			return n, io.EOF
		}
		p := r.parts[i]
		f, err := r.part(r.ctx, i)
		if err != nil {
			return n, err
		}
		end := p.start + f.Size()
		if off < end {
			want := min(end-off, int64(len(buf)-n))
			m, err := f.Reader(r.ctx).ReadAt(buf[n:n+int(want)], off-p.start)
			n += m
			off += int64(m)
			if err != nil {
				return n, err
			}
		}
		if n < len(buf) {
			m := min(int(p.end-off), len(buf)-n)
			out := buf[n : n+m]
			if off < end+8 {
				var h [8]byte
				binary.BigEndian.PutUint32(h[:], uint32(p.end-end))
				copy(h[4:], "free")
				out = out[copy(out, h[off-end:]):]
			}
			clear(out)
			n += m
			off += int64(m)
		}
		i++
	}
	return n, nil
}

package virtualmp4

import (
	"context"
	"io"
	"sort"
)

// File is an immutable progressive MP4. The caller retains ownership of both
// sources and must keep them open for the lifetime of all readers.
type File struct {
	header  []byte
	sources [2]Source
	spans   []span
	height  int
}

// Both ends are exclusive. end is relative to the first byte of mdat payload,
// so choosing a longer header (co64) never invalidates the read map.
type span struct {
	end, sourceEnd int64
	stream         int
}

// New reads only the indexes. Cancellation during preparation does not bind
// the resulting file to the lifetime of the first viewer.
func New(ctx context.Context, video, audio Input) (*File, error) {
	var tracks [2]*track
	err := pair(ctx, func(ctx context.Context, i int) error {
		var err error
		tracks[i], err = index(ctx, [2]Input{video, audio}[i], i == 0)
		return err
	})
	if err != nil {
		return nil, err
	}
	return mux(ctx, tracks, [2]Source{video.Source, audio.Source})
}

func (f *File) appendSample(stream int, s sample, pos *int64) bool {
	last := len(f.spans) - 1
	if last < 0 || f.spans[last].stream != stream || f.spans[last].sourceEnd != s.offset {
		if len(f.spans) == maxOutputSpans {
			return false
		}
		f.spans = append(f.spans, span{stream: stream})
		last++
	}
	*pos += int64(s.size)
	f.spans[last].end = *pos
	f.spans[last].sourceEnd = s.offset + int64(s.size)
	return true
}

func (f *File) Size() int64 { return int64(len(f.header)) + f.spans[len(f.spans)-1].end }
func (f *File) Height() int { return f.height }

func (f *File) Reader(ctx context.Context) io.ReaderAt {
	return &reader{f, ctx}
}

type reader struct {
	file *File
	ctx  context.Context
}

func (r *reader) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, io.ErrUnexpectedEOF
	}
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	f := r.file
	n := 0
	if off < int64(len(f.header)) {
		n = copy(p, f.header[off:])
		if n == len(p) {
			return n, nil
		}
		off += int64(n)
	}
	off -= int64(len(f.header))
	i := sort.Search(len(f.spans), func(i int) bool { return f.spans[i].end > off })
	for n < len(p) {
		if i == len(f.spans) {
			return n, io.EOF
		}
		if err := r.ctx.Err(); err != nil {
			return n, err
		}
		s := f.spans[i]
		remaining := s.end - off
		want := int(min(remaining, int64(len(p)-n)))
		got, err := f.sources[s.stream].ReadAt(r.ctx, p[n:n+want], s.sourceEnd-remaining)
		n += got
		if err != nil && err != io.EOF {
			return n, err
		}
		if got != want {
			return n, io.ErrUnexpectedEOF
		}
		off = s.end
		i++
	}
	return n, nil
}

package virtualmp4

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"vrcvh/internal/api"
)

// FFmpeg accumulates EXTINF in microseconds. Floor absolute boundaries from
// the same presentation origin so rounding can never push a seek past its GOP.
func (v *timeline) boundary(ticks uint64) (int64, bool) {
	scale := uint64(v.scale)
	elapsed := ticks - v.refs[0].from
	seconds := elapsed / scale
	if seconds > math.MaxInt64/1_000_000 {
		return 0, false
	}
	// The remainder is below the uint32 timescale.
	us := seconds*1_000_000 + elapsed%scale*1_000_000/scale
	return int64(us), us <= math.MaxInt64
}

func (l *Lazy) playlist() []byte {
	v := l.tracks[0]
	var longest uint64
	for _, r := range v.refs {
		longest = max(longest, r.to-r.from)
	}
	scale := uint64(v.scale)
	var b bytes.Buffer
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MAP:URI=\"init.mp4\"\n", (longest+scale-1)/scale)
	var prev int64
	for i, r := range v.refs {
		end, _ := v.boundary(r.to) // validated before ticket issuance
		d := end - prev
		fmt.Fprintf(&b, "#EXTINF:%d.%06d,\n%d.m4s\n", d/1_000_000, d%1_000_000, i)
		prev = end
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.Bytes()
}

func (l *Lazy) MediaIndex(name string) (int, bool) {
	n, ok := strings.CutSuffix(name, ".m4s")
	i, err := strconv.Atoi(n)
	return i, ok && err == nil && i >= 0 && i < len(l.parts) && strconv.Itoa(i) == n
}

// PrepareNext is called only after a successful media GET. Stop at a whole
// segment boundary; never round a time or byte budget up to a large GOP.
func (l *Lazy) PrepareNext(ctx context.Context, i int, sequential bool, ahead time.Duration) {
	count := 1
	if sequential {
		count = 3
	}
	v := l.tracks[0]
	start, _ := v.boundary(v.refs[i].to)
	limit := min(ahead, 30*time.Second).Microseconds()
	var payload int64
	for j := i + 1; j < len(l.parts) && j <= i+count; j++ {
		end, _ := v.boundary(v.refs[j].to)
		if end-start > limit {
			return
		}
		f, err := l.part(ctx, j)
		if err != nil {
			return
		}
		payload += f.Size() - int64(len(f.header))
		if payload > 8<<20 {
			return
		}
		if err = f.prefetch(ctx); err != nil {
			return
		}
	}
}

// Interleaving splits a contiguous input into many short output runs. Fetch
// one interval per source rather than issuing a GET per trun.
func (f *File) prefetch(ctx context.Context) error {
	var ranges [2]extent
	var prev int64
	for _, s := range f.spans {
		r := &ranges[s.stream]
		if r.end == 0 {
			r.start = s.sourceEnd - (s.end - prev)
		}
		r.end = s.sourceEnd
		prev = s.end
	}
	return pair(ctx, func(ctx context.Context, i int) error {
		if ranges[i].start == ranges[i].end {
			return nil
		}
		if src, ok := f.sources[i].(interface {
			Prefetch(context.Context, int64, int64) error
		}); ok {
			return src.Prefetch(ctx, ranges[i].start, ranges[i].end)
		}
		return nil
	})
}

// Serve accepts only canonical names produced by the local media playlist.
func (l *Lazy) Serve(w http.ResponseWriter, r *http.Request, name string) error {
	var body io.ReadSeeker
	mime := "video/mp4"
	switch name {
	case "master.m3u8":
		mime = "application/vnd.apple.mpegurl"
		l.playlistOnce.Do(func() { l.vod = l.playlist() })
		body = bytes.NewReader(l.vod)
	case "init.mp4":
		body = bytes.NewReader(l.init)
	default:
		i, ok := l.MediaIndex(name)
		if !ok {
			return api.Err(404, "not_found", "resource not found")
		}
		f, err := l.part(r.Context(), i)
		if err != nil {
			return err
		}
		body = io.NewSectionReader(f.Reader(r.Context()), 0, f.Size())
	}
	w.Header().Set("Content-Type", mime)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.ServeContent(w, r, name, time.Time{}, body)
	return nil
}

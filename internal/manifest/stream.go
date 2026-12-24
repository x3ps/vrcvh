// Package manifest translates untrusted segmented sources into a closed set of
// local HLS resources. Only the egress client ever sees an origin URI.
package manifest

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"vrcvh/internal/api"
	"vrcvh/internal/observe"
	"vrcvh/internal/resolver"
	"vrcvh/internal/settings"
)

const (
	maxManifest = 4 << 20
	maxSegments = 50000
	maxSegment  = 128 << 20
	maxDuration = time.Hour
	maxTracks   = 10
)

var (
	unsupported  = api.Err(422, "unsupported_format", "Invalid, encrypted or unsupported manifest")
	incompatible = api.Err(422, "no_compatible_format", "No compatible rendition")
	upstream     = api.Err(502, "upstream", "Media source unavailable")
	missing      = api.Err(404, "not_found", "Unknown stream resource")
	gone         = api.Err(410, "expired_segment", "Segment outside the live window; reload the playlist")
	full         = api.Err(507, "storage_full", "Insufficient segment storage")
)

type Options struct {
	Dir                          string
	Client                       *http.Client
	Format                       resolver.Format
	Height, MinHeight, MaxHeight int
	MaxFPS                       float64
	HDR                          bool
	AllowsCodec                  func(string) bool
	MaxBitrate                   int64
	Adaptive                     bool
	Settings                     *settings.Values
	Reserve                      func(int64) error
	Release                      func(int64)
}

type resource struct {
	uri            string
	offset, length int64
}

type segment struct {
	resource
	init               resource
	duration           time.Duration
	discontinuity, gap bool
}

type track struct {
	audio, live               bool
	excluded                  bool
	width, height, bandwidth  int
	sequence, discontinuities int64
	target                    time.Duration
	segments                  []segment
}

// A window consists only of references. Objects stay pinned separately while
// readers use them, even if a playlist update has made them unreachable.
type item struct {
	data, init         *object
	duration           time.Duration
	discontinuity, gap bool
}
type window struct {
	first, discontinuities int64
	target, duration       time.Duration
	items                  []item
}

type Stream struct {
	o         Options
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	live      bool
	height    int
	mode      string
	duration  time.Duration
	limit     int64
	timeshift bool
	root      string
	mu        sync.Mutex
	closed    bool
	windows   []window
	playlists map[string][]byte
	objects   map[string]*object
	used      int64
	dir       string
	slots     chan struct{}
}

func New(ctx context.Context, o Options) (*Stream, error) {
	if o.Client == nil || len(o.Format.Manifest) > maxManifest || len(o.Format.Fragments) > maxSegments+1 {
		return nil, unsupported
	}
	root, err := resolve(o.Format.URL, "")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	s := &Stream{o: o, ctx: ctx, cancel: cancel, root: root, mode: "auto", duration: 5 * time.Minute, limit: 512 << 20, timeshift: true, playlists: make(map[string][]byte), objects: make(map[string]*object), slots: make(chan struct{}, 4)}
	if r := o.Settings; r != nil {
		s.mode = r.Get("live.storage")
		s.duration = r.Duration("live.buffer_duration")
		s.limit = r.Int("live.max_buffer_size")
		s.timeshift = r.Bool("live.allow_timeshift")
	}
	tracks, err := s.load(o.Format.Manifest)
	if err != nil {
		cancel()
		return nil, err
	}
	s.live = tracks[0].live
	for _, track := range tracks {
		if !track.audio {
			s.height = max(s.height, track.height)
		}
	}
	if !s.live || s.mode != "memory" {
		if o.Dir == "" || os.MkdirAll(o.Dir, 0700) != nil {
			cancel()
			return nil, full
		}
		s.dir, err = os.MkdirTemp(o.Dir, "segments-")
		if err != nil {
			cancel()
			return nil, full
		}
	}
	s.windows = make([]window, len(tracks))
	if len(tracks) > 1 {
		s.playlists[s.Index()] = master(tracks)
	}
	s.update(tracks)
	if s.live {
		s.wg.Add(1)
		go s.refresh()
	}
	return s, nil
}

func (s *Stream) Live() bool    { return s.live }
func (s *Stream) Height() int   { return s.height }
func (s *Stream) Index() string { return "master.m3u8" }
func (s *Stream) Usage() int64  { s.mu.Lock(); defer s.mu.Unlock(); return s.used }
func (s *Stream) Close() error {
	s.mu.Lock()
	s.closed = true
	s.cancel()
	s.mu.Unlock()
	s.wg.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, obj := range s.objects {
		s.release(obj)
	}
	if s.dir != "" {
		return os.RemoveAll(s.dir)
	}
	return nil
}

func (s *Stream) load(body []byte) ([]track, error) {
	f := s.o.Format
	if len(f.Fragments) > 0 {
		var t track
		var init resource
		for i, frag := range f.Fragments {
			raw, err := resolve(s.root, frag.URL)
			if err != nil {
				return nil, err
			}
			if frag.Duration == 0 && i == 0 {
				init = resource{uri: raw}
				continue
			}
			t.segments = append(t.segments, segment{resource: resource{uri: raw}, init: init, duration: time.Duration(frag.Duration * float64(time.Second))})
		}
		return validate([]track{t})
	}
	base := s.root
	if len(body) == 0 {
		var err error
		body, base, err = s.document(resource{uri: base})
		if err != nil {
			return nil, err
		}
	}
	var tracks []track
	var err error
	switch f.Protocol {
	case "dash":
		tracks, err = s.dash(body, base)
	case "m3u8":
		tracks, err = s.hls(body, base)
	default:
		return nil, unsupported
	}
	if err != nil {
		return nil, err
	}
	return validate(tracks)
}

func validate(tracks []track) ([]track, error) {
	if len(tracks) == 0 || len(tracks) > maxTracks {
		return nil, unsupported
	}
	total := 0
	for i := range tracks {
		t := &tracks[i]
		total += len(t.segments)
		if total > maxSegments || len(t.segments) == 0 || t.live != tracks[0].live || t.sequence < 0 || t.sequence > math.MaxInt64-maxSegments || t.discontinuities < 0 || t.discontinuities > math.MaxInt64-maxSegments || t.target < 0 || t.target > maxDuration {
			return nil, unsupported
		}
		for _, seg := range t.segments {
			if seg.duration <= 0 || seg.duration > maxDuration {
				return nil, unsupported
			}
			t.target = max(t.target, seg.duration)
		}
	}
	return tracks, nil
}

func aligned(a, b track) bool {
	if a.live || b.live || len(a.segments) != len(b.segments) {
		return false
	}
	for i, v := range a.segments {
		if v.duration != b.segments[i].duration || v.discontinuity != b.segments[i].discontinuity {
			return false
		}
	}
	return true
}

func master(tracks []track) []byte {
	var b bytes.Buffer
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n")
	audio := ""
	for i, t := range tracks {
		if t.audio {
			def := "NO"
			if audio == "" {
				def = "YES"
			}
			fmt.Fprintf(&b, "#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"Audio %d\",DEFAULT=%s,AUTOSELECT=YES,URI=\"t%d.m3u8\"\n", i, def, i)
			audio = `,AUDIO="a"`
		}
	}
	for i, t := range tracks {
		if !t.audio {
			rate := t.bandwidth
			if rate <= 0 {
				rate = 4000000
			}
			fmt.Fprintf(&b, "#EXT-X-STREAM-INF:BANDWIDTH=%d%s", rate, audio)
			if t.width > 0 && t.height > 0 {
				fmt.Fprintf(&b, ",RESOLUTION=%dx%d", t.width, t.height)
			}
			fmt.Fprintf(&b, "\nt%d.m3u8\n", i)
		}
	}
	return b.Bytes()
}

func (s *Stream) render(i int) {
	w := &s.windows[i]
	var b bytes.Buffer
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:%d\n", (w.target+time.Second-1)/time.Second, w.first)
	if !s.live {
		b.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	}
	if w.discontinuities > 0 {
		fmt.Fprintf(&b, "#EXT-X-DISCONTINUITY-SEQUENCE:%d\n", w.discontinuities)
	}
	var last *object
	for _, seg := range w.items {
		if seg.discontinuity {
			b.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		if seg.init != nil && seg.init != last {
			fmt.Fprintf(&b, "#EXT-X-MAP:URI=\"%s\"\n", seg.init.name)
			last = seg.init
		}
		if seg.gap {
			b.WriteString("#EXT-X-GAP\n")
		}
		fmt.Fprintf(&b, "#EXTINF:%.6f,\n%s\n", seg.duration.Seconds(), seg.data.name)
	}
	if !s.live {
		b.WriteString("#EXT-X-ENDLIST\n")
	}
	name := s.Index()
	if len(s.windows) > 1 {
		name = fmt.Sprintf("t%d.m3u8", i)
	}
	s.playlists[name] = b.Bytes()
}

func (s *Stream) update(tracks []track) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, t := range tracks {
		w := &s.windows[i]
		if w.target == 0 || t.sequence > w.first+int64(len(w.items)) {
			for len(w.items) > 0 {
				s.pop(w)
			}
			w.first = t.sequence
			w.discontinuities = t.discontinuities
		}
		w.target = max(w.target, t.target)
		start := w.first + int64(len(w.items)) - t.sequence
		if start >= int64(len(t.segments)) {
			continue
		}
		for j := start; j < int64(len(t.segments)); j++ {
			seg := t.segments[j]
			part := item{duration: seg.duration, discontinuity: seg.discontinuity, gap: seg.gap}
			ext := "ts"
			if seg.init.uri != "" {
				ext = "m4s"
				key := api.Digest(fmt.Sprintf("%s:%d:%d", seg.init.uri, seg.init.offset, seg.init.length))
				part.init = s.add("init-"+key+".mp4", seg.init)
			} else if strings.HasSuffix(strings.SplitN(seg.uri, "?", 2)[0], ".aac") {
				ext = "aac"
			}
			part.data = s.add(fmt.Sprintf("t%d-s%d.%s", i, t.sequence+j, ext), seg.resource)
			w.items = append(w.items, part)
			w.duration += seg.duration
		}
		if s.live {
			for len(w.items) > 1 && (w.duration > s.duration || !s.timeshift && len(w.items) > 3 || len(w.items) > maxSegments) {
				s.pop(w)
			}
		}
		s.render(i)
	}
}

func (s *Stream) pop(w *window) {
	v := w.items[0]
	w.items[0] = item{}
	w.items = w.items[1:]
	w.first++
	w.duration -= v.duration
	if v.discontinuity {
		w.discontinuities++
	}
	s.drop(v.data)
	if v.init != nil {
		s.drop(v.init)
	}
}

// Refresh the index independently of segment transfers. A slow DVR backfill
// must not strand viewers waiting for the next playlist at the live edge.
func (s *Stream) refresh() {
	defer s.wg.Done()
	wake := make(chan struct{}, 1)
	s.wg.Go(func() {
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-wake:
				s.prefetch()
			}
		}
	})
	for s.ctx.Err() == nil {
		select {
		case wake <- struct{}{}:
		default:
		}
		s.mu.Lock()
		interval := s.windows[0].target / 2
		s.mu.Unlock()
		timer := time.NewTimer(max(250*time.Millisecond, min(interval, 5*time.Second)))
		select {
		case <-s.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		tracks, err := s.load(nil)
		if err == nil && len(tracks) == len(s.windows) {
			s.update(tracks)
		}
	}
}

func (s *Stream) prefetch() {
	s.mu.Lock()
	var todo []*object
	for i := range s.windows {
		var init *object
		age := s.windows[i].duration
		for _, part := range s.windows[i].items {
			age -= part.duration
			if s.mode == "auto" && age >= 20*time.Second {
				part.data.cold = true
				if part.data.readers == 0 && part.data.path != "" {
					part.data.freeRAM()
				}
			}
			if part.gap {
				continue
			}
			if part.init != nil && part.init != init && part.init.size == 0 {
				todo = append(todo, part.init)
				init = part.init
			}
			if part.data.size == 0 {
				todo = append(todo, part.data)
			}
		}
	}
	s.mu.Unlock()
	for _, v := range todo {
		s.mu.Lock()
		if s.ctx.Err() != nil {
			s.mu.Unlock()
			return
		}
		if v.refs == 0 || v.size > 0 {
			s.mu.Unlock()
			continue
		}
		done := s.start(v)
		s.mu.Unlock()
		select {
		case <-s.ctx.Done():
			return
		case <-done:
		}
	}
}

// Serve accepts only exact names minted by this stream. It never uses a client
// supplied path to open a file, build a URL, or choose an origin byte range.
func (s *Stream) Serve(w http.ResponseWriter, r *http.Request, name string) error {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return api.Err(405, "method_not_allowed", "GET or HEAD required")
	}
	s.mu.Lock()
	if s.closed || s.ctx.Err() != nil {
		s.mu.Unlock()
		return gone
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if p, ok := s.playlists[name]; ok {
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Content-Length", strconv.Itoa(len(p)))
		if r.Method == http.MethodGet {
			_, err := w.Write(p)
			return err
		}
		return nil
	}
	v := s.objects[name]
	if v == nil {
		s.mu.Unlock()
		if s.live && (strings.HasPrefix(name, "t") && strings.Contains(name, "-s") || strings.HasPrefix(name, "init-")) {
			return gone
		}
		return missing
	}
	v.readers++
	s.wg.Add(1)
	defer func() {
		s.mu.Lock()
		v.readers--
		if v.readers == 0 && v.refs == 0 {
			s.release(v)
		}
		s.mu.Unlock()
		s.wg.Done()
	}()
	if v.size == 0 {
		waited := observe.NetworkWait(r.Context())
		done := s.start(v)
		s.mu.Unlock()
		select {
		case <-r.Context().Done():
			waited()
			return r.Context().Err()
		case <-s.ctx.Done():
			waited()
			return gone
		case <-done:
			waited()
		}
		s.mu.Lock()
		if v.size == 0 {
			err := v.err
			s.mu.Unlock()
			return err
		}
	}
	data, path := v.data, v.path
	s.mu.Unlock()
	observe.CacheRead(r.Context())
	switch {
	case strings.HasSuffix(name, ".ts"):
		w.Header().Set("Content-Type", "video/mp2t")
	case strings.HasSuffix(name, ".aac"):
		w.Header().Set("Content-Type", "audio/aac")
	default:
		w.Header().Set("Content-Type", "video/mp4")
	}
	if data != nil {
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
		return nil
	}
	file, err := os.Open(path)
	if err != nil {
		return full
	}
	defer file.Close()
	http.ServeContent(w, r, name, time.Time{}, file)
	return nil
}

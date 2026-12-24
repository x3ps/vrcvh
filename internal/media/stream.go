package media

import (
	"container/list"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"vrcvh/internal/api"
)

// A single request claims up to playback.ahead of contiguous, unclaimed
// segments. Readers of that window wake as soon as their own file closes.
type segment struct {
	done    chan struct{}
	err     error
	readers int
	size    int64
	last    time.Time
	idle    *list.Element
}

type rendition struct {
	prefix   string
	height   int
	rate     int64
	measured atomic.Int32
}

type Stream struct {
	e            *Engine
	o            Options
	ctx          context.Context
	cancel       context.CancelFunc
	dir          string
	interval     float64
	count, ahead int
	variants     []*rendition
	mu           sync.Mutex
	files        map[string]*segment
	idle         list.List
	wg           sync.WaitGroup
}

func (e *Engine) Segments(ctx context.Context, o Options) (*Stream, error) {
	// A virtual timeline needs random-access frames at exactly the advertised
	// boundaries. Source-aligned copy is handled by the manifest path instead.
	o.TranscodeVideo = true
	if err := e.allowed(o); err != nil {
		return nil, err
	}
	interval := e.reg.Duration("playback.segment_duration").Seconds()
	count := math.Ceil(o.Duration / interval)
	if !(count > 0 && count <= 100000) || interval < 0.25 || o.Video.Handler == nil {
		return nil, unsupported()
	}
	dir, err := os.MkdirTemp(o.Dir, "segments-")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	s := &Stream{e: e, o: o, ctx: ctx, cancel: cancel, dir: dir, interval: interval, count: int(count), files: make(map[string]*segment)}
	s.ahead = max(2, int(math.Ceil(e.reg.Duration("playback.ahead").Seconds()/interval)))
	rate := o.Bitrate
	if rate <= 0 {
		rate = 8000000
	}
	if o.Adaptive && o.MinHeight <= 480 && o.Height > 480 && rate > 1600000 {
		s.variants = append(s.variants, &rendition{prefix: "low", height: 480, rate: 1600000})
	}
	s.variants = append(s.variants, &rendition{prefix: "target", height: o.Height, rate: rate})
	s.wg.Add(1)
	go s.expire()
	return s, nil
}

// Report the best measured rendition. A web player may have requested
// only the low tier; a playlist alone proves nothing about dimensions.
func (s *Stream) Height() int {
	for i := len(s.variants) - 1; i >= 0; i-- {
		if h := s.variants[i].measured.Load(); h > 0 {
			return int(h)
		}
	}
	return 0
}

func (s *Stream) Close() error {
	s.mu.Lock()
	s.cancel()
	s.mu.Unlock()
	s.wg.Wait()
	return os.RemoveAll(s.dir)
}

func (s *Stream) playlist(w http.ResponseWriter, r *http.Request, v *rendition) error {
	var p strings.Builder
	p.WriteString("#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-INDEPENDENT-SEGMENTS\n")
	if v == nil {
		for _, variant := range s.variants {
			fmt.Fprintf(&p, "#EXT-X-STREAM-INF:BANDWIDTH=%d\n%s.m3u8\n", variant.rate, variant.prefix)
		}
	} else {
		fmt.Fprintf(&p, "#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n", int(math.Ceil(s.interval)))
		for i := range s.count {
			fmt.Fprintf(&p, "#EXTINF:%.6f,\n%s-%d.ts\n", min(s.interval, s.o.Duration-float64(i)*s.interval), v.prefix, i)
		}
		p.WriteString("#EXT-X-ENDLIST\n")
	}
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Content-Length", strconv.Itoa(p.Len()))
	if r.Method == http.MethodHead {
		return nil
	}
	_, err := io.WriteString(w, p.String())
	return err
}

func (s *Stream) Serve(w http.ResponseWriter, r *http.Request, name string) error {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return api.Err(405, "method_not_allowed", "GET or HEAD required")
	}
	w.Header().Set("Cache-Control", "private, no-store")
	if name == "master.m3u8" {
		return s.playlist(w, r, nil)
	}
	for _, v := range s.variants {
		if name == v.prefix+".m3u8" {
			return s.playlist(w, r, v)
		}
		tail, ok := strings.CutPrefix(name, v.prefix+"-")
		if !ok {
			continue
		}
		digits, ok := strings.CutSuffix(tail, ".ts")
		if !ok {
			break
		}
		n, err := strconv.Atoi(digits)
		if err != nil || n < 0 || n >= s.count || strconv.Itoa(n) != digits {
			break
		}
		return s.serveSegment(w, r, name, v, n)
	}
	return api.Err(404, "not_found", "Unknown media resource")
}

// Prepare verifies one target segment while a fallback is still possible.
// Leave normal read-ahead to the player, and reuse the completed segment.
func (s *Stream) Prepare(ctx context.Context) error {
	v := s.variants[len(s.variants)-1]
	s.mu.Lock()
	if err := s.ctx.Err(); err != nil {
		s.mu.Unlock()
		return err
	}
	item := s.claim(v.prefix+"-0.ts", v, 0, 1)
	s.mu.Unlock()
	select {
	case <-item.done:
		return item.err
	case <-ctx.Done():
		return ctx.Err()
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

// Caller holds mu.
func (s *Stream) claim(name string, v *rendition, n, ahead int) *segment {
	if item := s.files[name]; item != nil {
		return item
	}
	end := n
	for ; end < min(s.count, n+ahead); end++ {
		key := v.prefix + "-" + strconv.Itoa(end) + ".ts"
		if s.files[key] != nil {
			break
		}
		s.files[key] = &segment{done: make(chan struct{})}
	}
	s.wg.Add(1)
	go s.generate(v, n, end)
	return s.files[name]
}

func (s *Stream) serveSegment(w http.ResponseWriter, r *http.Request, name string, v *rendition, n int) error {
	s.mu.Lock()
	if err := s.ctx.Err(); err != nil {
		s.mu.Unlock()
		return err
	}
	s.wg.Add(1)
	defer s.wg.Done()
	item := s.claim(name, v, n, s.ahead)
	if item.idle != nil {
		s.idle.Remove(item.idle)
		item.idle = nil
	}
	item.readers++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		item.readers--
		s.markIdle(name, item)
		s.mu.Unlock()
	}()
	select {
	case <-item.done:
		if item.err != nil {
			return item.err
		}
	case <-s.ctx.Done():
		return s.ctx.Err()
	case <-r.Context().Done():
		return r.Context().Err()
	}
	f, err := os.Open(filepath.Join(s.dir, name))
	if err != nil {
		return err
	}
	defer f.Close()
	w.Header().Set("Content-Type", "video/mp2t")
	http.ServeContent(w, r, name, time.Time{}, f)
	return nil
}

// Only complete, closed files enter the eviction queue. A concurrent reader
// removes its file from the queue before opening it, including on Windows.
func (s *Stream) markIdle(name string, item *segment) {
	if item.readers == 0 && item.size > 0 {
		item.last = time.Now()
		item.idle = s.idle.PushBack(name)
	}
}

func (s *Stream) evict(before time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	first := s.idle.Front()
	if first == nil {
		return false
	}
	name := first.Value.(string)
	item := s.files[name]
	if !item.last.Before(before) || os.Remove(filepath.Join(s.dir, name)) != nil {
		return false
	}
	delete(s.files, name)
	s.idle.Remove(first)
	if s.o.Release != nil {
		s.o.Release(item.size)
	}
	return true
}

func (s *Stream) expire() {
	defer s.wg.Done()
	tick := time.NewTicker(min(time.Minute, max(time.Second, s.e.reg.Duration("cache.segment_ttl"))))
	defer tick.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case now := <-tick.C:
			before := now.Add(-s.e.reg.Duration("cache.segment_ttl"))
			for s.evict(before) {
			}
		}
	}
}

func (s *Stream) reserve(size int64) error {
	if s.o.Reserve == nil {
		return nil
	}
	for {
		err := s.o.Reserve(size)
		if err == nil || s.o.Release == nil || !s.evict(time.Now()) {
			return err
		}
	}
}

func (s *Stream) generate(v *rendition, start, end int) {
	defer s.wg.Done()
	next := start
	err := s.encode(v, start, end, func(name string) error {
		if next >= end || name != v.prefix+"-"+strconv.Itoa(next)+".ts" {
			return unsupported()
		}
		path := filepath.Join(s.dir, name)
		info, err := os.Stat(path)
		if err != nil || info.Size() == 0 || info.Size()%188 != 0 {
			return unsupported()
		}
		// The scale filter never upscales. Measure the first completed
		// segment, not the requested ceiling or the extractor's guess.
		if v.measured.Load() == 0 {
			video, err := s.e.Probe(s.ctx, path)
			if err != nil {
				return err
			}
			if err := s.o.checkHeight(video.Height); err != nil {
				return err
			}
			v.measured.Store(int32(video.Height))
		}
		if err = s.reserve(info.Size()); err != nil {
			return err
		}
		s.mu.Lock()
		item := s.files[name]
		item.size = info.Size()
		s.markIdle(name, item)
		close(item.done)
		s.mu.Unlock()
		next++
		return nil
	})
	if err == nil {
		err = unsupported()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for ; next < end; next++ {
		key := v.prefix + "-" + strconv.Itoa(next) + ".ts"
		os.Remove(filepath.Join(s.dir, key))
		item := s.files[key]
		item.err = err
		close(item.done)
		delete(s.files, key)
	}
}

func (s *Stream) encode(v *rendition, start, end int, line func(string) error) error {
	e := s.e
	if err := e.acquire(s.ctx); err != nil {
		return err
	}
	defer e.release()
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Minute)
	defer cancel()
	o := s.o
	o.Height = v.height
	o.Bitrate = v.rate
	a, err := connect(ctx, o)
	if err != nil {
		return err
	}
	defer a.close()
	seek := float64(start) * s.interval
	span := min(o.Duration, float64(end)*s.interval) - seek
	args := a.appendInputs(e.args(), seek, e.reg.Get("transcode.threads"))
	args = e.codecs(args, o)
	// Decode from the preceding keyframe, trim preroll and preserve the same
	// MPEG-TS timestamp epoch across independently requested windows and tiers.
	args = append(args, "-ss", "0", "-t", decimal(span), "-bf", "0", "-sc_threshold", "0", "-force_key_frames", "expr:gte(t,n_forced*"+decimal(s.interval)+")", "-avoid_negative_ts", "disabled", "-f", "segment", "-segment_format", "mpegts", "-segment_format_options", "mpegts_copyts=1", "-initial_offset", decimal(seek+1.4), "-segment_time", decimal(s.interval), "-segment_start_number", strconv.Itoa(start), "-segment_list", "pipe:1", "-segment_list_type", "flat", v.prefix+"-%d.ts")
	return e.run(ctx, a, s.dir, args, line)
}

package manifest

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"vrcvh/internal/retry"
)

func resolve(base, raw string) (string, error) {
	if len(raw) > 16384 {
		return "", unsupported
	}
	b, err := url.Parse(base)
	if err != nil {
		return "", unsupported
	}
	u, err := b.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Scheme != "https" && u.Scheme != "http" {
		return "", unsupported
	}
	u.Fragment = ""
	out := u.String()
	if len(out) > 16384 {
		return "", unsupported
	}
	return out, nil
}

func (s *Stream) request(ctx context.Context, v resource, a *retry.Attempt) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.uri, nil)
	if err != nil {
		return nil, unsupported
	}
	for k, values := range s.o.Format.Headers {
		switch http.CanonicalHeaderKey(k) {
		case "User-Agent", "Accept", "Accept-Language", "Referer", "Origin":
			for _, value := range values {
				req.Header.Add(k, value)
			}
		}
	}
	req.Header.Set("Accept-Encoding", "identity")
	if v.length > 0 {
		if v.offset < 0 || v.offset > math.MaxInt64-v.length {
			return nil, unsupported
		}
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", v.offset, v.offset+v.length-1))
	}
	resp, err := s.o.Client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if resp != nil {
			return nil, upstream
		} // redirect rejected by policy
		return nil, retry.Transport(err, upstream)
	}
	switch resp.StatusCode {
	case 429, 503:
		a.After = retry.After(resp.Header.Get("Retry-After"))
		fallthrough
	case 502, 504:
		resp.Body.Close()
		return nil, retry.Interrupted
	}
	if enc := resp.Header.Values("Content-Encoding"); resp.Uncompressed || len(enc) > 1 || len(enc) == 1 && !strings.EqualFold(enc[0], "identity") {
		resp.Body.Close()
		return nil, upstream
	}
	ranges := resp.Header.Values("Content-Range")
	if v.length > 0 && len(ranges) == 1 {
		prefix := fmt.Sprintf("bytes %d-%d/", v.offset, v.offset+v.length-1)
		total, ok := strings.CutPrefix(resp.Header.Get("Content-Range"), prefix)
		size, err := strconv.ParseInt(total, 10, 64)
		if ok && err == nil && size >= v.offset+v.length && resp.StatusCode == 206 && (resp.ContentLength < 0 || resp.ContentLength == v.length) {
			return resp, nil
		}
	} else if v.length == 0 && resp.StatusCode == 200 && len(ranges) == 0 {
		return resp, nil
	}
	resp.Body.Close()
	return nil, upstream
}

func (s *Stream) document(v resource) ([]byte, string, error) {
	if v.length > maxManifest {
		return nil, "", unsupported
	}
	ctx, cancel := context.WithTimeout(s.ctx, 15*time.Second)
	defer cancel()
	var body []byte
	var base string
	err := retry.GET(ctx, upstream, func(a *retry.Attempt) error {
		r, err := s.request(ctx, v, a)
		if err != nil {
			return err
		}
		defer r.Body.Close()
		expected := r.ContentLength
		if v.length > 0 {
			expected = v.length
		}
		if expected > maxManifest {
			return unsupported
		}
		data, err := io.ReadAll(io.LimitReader(r.Body, maxManifest+1))
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if len(data) > maxManifest {
			return unsupported
		}
		if expected >= 0 && int64(len(data)) > expected {
			return upstream
		}
		if err != nil {
			return retry.Transport(err, upstream)
		}
		if int64(len(data)) < expected {
			return retry.Interrupted
		}
		body, base = data, r.Request.URL.String()
		return nil
	})
	return body, base, err
}

// All object state except an in-flight download's private buffer is protected
// by Stream.mu. refs counts playlist entries, readers counts active responses.
type object struct {
	cold bool
	resource
	name, path    string
	data          []byte
	size          int64
	refs, readers int
	done          chan struct{}
	err           error
}

func (s *Stream) add(name string, r resource) *object {
	v := s.objects[name]
	if v == nil {
		v = &object{resource: r, name: name}
		s.objects[name] = v
	}
	v.refs++
	return v
}
func (s *Stream) drop(v *object) {
	v.refs--
	if v.refs == 0 {
		delete(s.objects, v.name)
		if v.readers == 0 && v.done == nil {
			s.release(v)
		}
	}
}
func (v *object) freeRAM() {
	if v.data != nil {
		memory.Add(-int64(cap(v.data)))
		v.data = nil
	}
}
func (s *Stream) release(v *object) {
	v.freeRAM()
	if v.path != "" {
		os.Remove(v.path)
		if s.o.Release != nil {
			s.o.Release(v.size)
		}
		v.path = ""
	}
	s.used -= v.size
	v.size = 0
}

const ramLimit = 512 << 20

var memory atomic.Int64

func allocate(n int64) bool {
	if memory.Add(n) > ramLimit {
		memory.Add(-n)
		return false
	}
	return true
}

// Expire the oldest position across tracks first. Pinned readers can finish;
// accounting remains charged until their file handles have closed.
func (s *Stream) trim(incoming int64) {
	var dirty [maxTracks]bool
	for s.used+incoming > s.limit {
		oldest := -1
		for i, w := range s.windows {
			if len(w.items) > 1 && (oldest < 0 || w.duration > s.windows[oldest].duration) {
				oldest = i
			}
		}
		if oldest < 0 {
			break
		}
		s.pop(&s.windows[oldest])
		dirty[oldest] = true
	}
	for i, d := range dirty {
		if d {
			s.render(i)
		}
	}
}

func (s *Stream) start(v *object) chan struct{} {
	if v.done != nil {
		return v.done
	}
	done := make(chan struct{})
	v.done = done
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		path, data, size, err := s.download(v)
		s.mu.Lock()
		defer s.mu.Unlock()
		if err == nil {
			if s.live {
				s.trim(size)
			}
			v.path, v.data, v.size = path, data, size
			s.used += size
			if s.live && s.used > s.limit {
				s.release(v)
				err = full
			}
		}
		if v.refs == 0 && v.readers == 0 {
			s.release(v)
		}
		v.err = err
		v.done = nil
		close(done)
	}()
	return done
}

// Recognize binary media, not just the filename. In particular a malicious
// nested playlist must never become input to FFmpeg's own URL resolver.
func mediaPrefix(b []byte) bool {
	if len(b) < 8 {
		return false
	}
	if b[0] == 0x47 || b[0] == 0xff && b[1]&0xe0 == 0xe0 || string(b[:3]) == "ID3" {
		return true
	}
	switch string(b[4:8]) {
	case "styp", "ftyp", "sidx", "moof", "moov", "emsg", "free", "prft":
		return true
	}
	return false
}

func (s *Stream) download(v *object) (string, []byte, int64, error) {
	ctx, cancel := context.WithTimeout(s.ctx, 2*time.Minute)
	defer cancel()
	var path string
	var data []byte
	var size int64
	err := retry.GET(ctx, upstream, func(a *retry.Attempt) error {
		select {
		case s.slots <- struct{}{}:
			defer func() { <-s.slots }()
		case <-ctx.Done():
			return ctx.Err()
		}
		var err error
		path, data, size, err = s.downloadOnce(ctx, v, a)
		if err != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	})
	return path, data, size, err
}

func (s *Stream) downloadOnce(ctx context.Context, v *object, a *retry.Attempt) (string, []byte, int64, error) {
	limit := int64(maxSegment)
	if s.live {
		limit = min(limit, s.limit)
	}
	if v.length > limit {
		return "", nil, 0, full
	}
	resp, err := s.request(ctx, v.resource, a)
	if err != nil {
		return "", nil, 0, err
	}
	defer resp.Body.Close()
	expected := resp.ContentLength
	if v.length > 0 {
		expected = v.length
	}
	if expected > limit {
		return "", nil, 0, full
	}
	reader := bufio.NewReader(resp.Body)
	head, err := reader.Peek(8)
	if err != nil && (err != io.EOF || int64(len(head)) < expected) {
		return "", nil, 0, retry.Transport(err, upstream)
	}
	if !mediaPrefix(head) {
		return "", nil, 0, unsupported
	}
	if s.live && s.mode == "memory" {
		if expected > 0 {
			s.mu.Lock()
			s.trim(expected)
			s.mu.Unlock()
		}
		data, err := readMemory(reader, expected, limit)
		return "", data, int64(len(data)), err
	}
	path := ""
	var reserved int64
	defer func() {
		if path == "" && reserved > 0 && s.o.Release != nil {
			s.o.Release(reserved)
		}
	}()
	reserve := func(n int64) error {
		if s.o.Reserve != nil {
			if err := s.o.Reserve(n); err != nil {
				return err
			}
		}
		reserved += n
		return nil
	}
	if expected > 0 {
		if err := reserve(expected); err != nil {
			return "", nil, 0, err
		}
	}
	file, err := os.CreateTemp(s.dir, "object-")
	if err != nil {
		return "", nil, 0, full
	}
	defer func() {
		if path == "" {
			file.Close()
			os.Remove(file.Name())
		}
	}()
	var size int64
	var buf [64 << 10]byte
	for {
		n, err := reader.Read(buf[:])
		if n > 0 {
			size += int64(n)
			if size > limit {
				return "", nil, 0, full
			}
			if expected >= 0 && size > expected {
				return "", nil, 0, upstream
			}
			if expected < 0 {
				if err := reserve(int64(n)); err != nil {
					return "", nil, 0, err
				}
			}
			if _, err := file.Write(buf[:n]); err != nil {
				return "", nil, 0, full
			}
		}
		if err == io.EOF {
			if size < expected {
				return "", nil, 0, retry.Interrupted
			}
			break
		}
		if err != nil {
			return "", nil, 0, retry.Transport(err, upstream)
		}
	}
	if file.Close() != nil {
		return "", nil, 0, full
	}
	path = filepath.Clean(file.Name())
	var data []byte
	if s.live && s.mode == "auto" {
		s.mu.Lock()
		cold := v.cold
		s.mu.Unlock()
		if cold || !allocate(size) {
			return path, nil, size, nil
		}
		data = make([]byte, size)
		f, err := os.Open(path)
		if err == nil {
			_, err = io.ReadFull(f, data)
			f.Close()
		}
		if err != nil {
			data = nil
			memory.Add(-size)
		}
	}
	return path, data, size, nil
}

func readMemory(r io.Reader, expected, limit int64) ([]byte, error) {
	n := expected
	if n <= 0 {
		n = min(limit, 64<<10)
	}
	if !allocate(n) {
		return nil, full
	}
	b := make([]byte, n)
	used := 0
	var extra [1]byte
	for {
		dst := b[used:]
		if len(dst) == 0 {
			dst = extra[:]
		}
		count, err := r.Read(dst)
		if used == len(b) && count > 0 {
			if expected >= 0 {
				memory.Add(-n)
				return nil, upstream
			}
			larger := min(limit, n*2)
			if larger <= n || !allocate(larger) {
				memory.Add(-n)
				return nil, full
			}
			next := make([]byte, larger)
			copy(next, b)
			memory.Add(-n)
			b, n = next, larger
			b[used] = extra[0]
		}
		used += count
		if err == io.EOF && int64(used) >= expected {
			return b[:used], nil
		}
		if err != nil {
			memory.Add(-n)
			return nil, retry.Transport(err, upstream)
		}
	}
}

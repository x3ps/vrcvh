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

func (s *Stream) request(ctx context.Context, v resource) (*http.Response, error) {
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
		return nil, upstream
	}
	if v.length > 0 {
		prefix := fmt.Sprintf("bytes %d-%d/", v.offset, v.offset+v.length-1)
		total, ok := strings.CutPrefix(resp.Header.Get("Content-Range"), prefix)
		size, err := strconv.ParseInt(total, 10, 64)
		if ok && err == nil && size >= v.offset+v.length && resp.StatusCode == 206 && (resp.ContentLength < 0 || resp.ContentLength == v.length) {
			return resp, nil
		}
	} else if resp.StatusCode == 200 {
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
	r, err := s.request(ctx, v)
	if err != nil {
		return nil, "", err
	}
	defer r.Body.Close()
	body, err := io.ReadAll(io.LimitReader(r.Body, maxManifest+1))
	if err != nil || v.length > 0 && int64(len(body)) != v.length {
		return nil, "", upstream
	}
	if len(body) > maxManifest {
		return nil, "", unsupported
	}
	return body, r.Request.URL.String(), nil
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
		var path string
		var data []byte
		var size int64
		var err error
		select {
		case s.slots <- struct{}{}:
			path, data, size, err = s.download(v)
			<-s.slots
		case <-s.ctx.Done():
			err = gone
		}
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
	limit := int64(maxSegment)
	if s.live {
		limit = min(limit, s.limit)
	}
	if v.length > limit {
		return "", nil, 0, full
	}
	ctx, cancel := context.WithTimeout(s.ctx, 2*time.Minute)
	defer cancel()
	resp, err := s.request(ctx, v.resource)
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
	if err != nil || !mediaPrefix(head) {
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
	if expected > 0 {
		size, err = io.Copy(file, io.LimitReader(reader, expected+1))
		if err != nil || size != expected {
			return "", nil, 0, upstream
		}
	} else {
		var buf [64 << 10]byte
		for {
			n, err := reader.Read(buf[:])
			if n > 0 {
				size += int64(n)
				if size > limit {
					return "", nil, 0, full
				}
				if err := reserve(int64(n)); err != nil {
					return "", nil, 0, err
				}
				if _, err := file.Write(buf[:n]); err != nil {
					return "", nil, 0, full
				}
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				return "", nil, 0, upstream
			}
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
	for {
		count, err := io.ReadFull(r, b[used:])
		used += count
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			if expected <= 0 {
				return b[:used], nil
			}
			break
		}
		if err != nil {
			break
		}
		var extra [1]byte
		_, err = io.ReadFull(r, extra[:])
		if err == io.EOF {
			return b, nil
		}
		if err != nil || expected > 0 {
			break
		}
		larger := min(limit, n*2)
		if larger <= n || !allocate(larger) {
			memory.Add(-n)
			return nil, full
		}
		next := make([]byte, larger)
		copy(next, b)
		memory.Add(-n)
		b = next
		n = larger
		b[used] = extra[0]
		used++
	}
	memory.Add(-n)
	return nil, upstream
}

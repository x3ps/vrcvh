package cache

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
)

func strong(tag string) string {
	if len(tag) < 2 || tag[0] != '"' || tag[len(tag)-1] != '"' {
		return ""
	}
	for i := 1; i < len(tag)-1; i++ {
		if tag[i] < 0x21 || tag[i] == '"' || tag[i] == 0x7f {
			return ""
		}
	}
	return tag
}

// One credential-preserving refresh per file, including simultaneous 403s.
func (f *File) source(refresh bool) (string, http.Header, bool, error) {
	f.refreshMu.Lock()
	defer f.refreshMu.Unlock()
	if refresh && !f.refreshed {
		f.refreshed = true
		url, h, tag, err := f.o.Refresh(f.ctx)
		f.mu.Lock()
		if err == nil && (f.etag != "" && f.etag != strong(tag) || f.negotiated && f.etag == "") {
			err = changed
		}
		if err == nil {
			f.o.URL, f.o.Headers = url, h
			f.etag = strong(tag)
		}
		f.mu.Unlock()
		f.refreshErr = err
	}
	return f.o.URL, f.o.Headers, f.refreshed, f.refreshErr
}

func (f *File) request(r Range, linear bool) (*http.Response, error) {
	for refresh := false; ; refresh = true {
		url, headers, renewed, err := f.source(refresh)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(f.ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, upstream
		}
		for k, v := range headers {
			req.Header[http.CanonicalHeaderKey(k)] = v
		}
		req.Header.Set("Accept-Encoding", "identity")
		req.Header.Del("Range")
		req.Header.Del("If-Range")
		if !linear {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", r.Start, r.End-1))
			f.mu.Lock()
			tag := f.etag
			f.mu.Unlock()
			if tag != "" {
				req.Header.Set("If-Range", tag)
			}
		}
		resp, err := f.o.Client.Do(req)
		if err != nil {
			if f.ctx.Err() != nil {
				return nil, f.ctx.Err()
			}
			return nil, upstream
		}
		switch resp.StatusCode {
		case 200, 206:
			return resp, nil
		case 401, 403, 410:
			resp.Body.Close()
			if !renewed && f.o.Refresh != nil {
				continue
			}
		default:
			resp.Body.Close()
		}
		return nil, upstream
	}
}

func (f *File) download(start int64, b *block, linear bool, size int64) {
	defer f.wg.Done()
	if err := f.transfer(start, b, linear, size); err != nil {
		f.mu.Lock()
		if f.err == nil {
			f.err = err
			f.cancel()
		}
		f.signal()
		f.mu.Unlock()
	}
}

func (f *File) transfer(start int64, b *block, linear bool, size int64) error {
	if f.o.Acquire != nil {
		release, err := f.o.Acquire(f.ctx, b.seek.Load())
		if err != nil {
			return err
		}
		defer release()
	}
	r := Range{start, size}
	if !linear {
		r.End = start + min(blockSize, size-start)
	}
	resp, err := f.request(r, linear)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if enc := resp.Header.Get("Content-Encoding"); enc != "" && !strings.EqualFold(enc, "identity") || resp.Uncompressed {
		return upstream
	}
	full := resp.StatusCode == 200
	if full {
		if resp.Header.Get("Content-Range") != "" || size > 0 && resp.ContentLength >= 0 && resp.ContentLength != size {
			return changed
		}
		if size == 0 {
			size = max(0, resp.ContentLength)
		}
		r = Range{0, size}
	} else if linear || resp.Header.Get("Content-Range") != fmt.Sprintf("bytes %d-%d/%d", r.Start, r.End-1, size) || resp.ContentLength >= 0 && resp.ContentLength != r.End-r.Start {
		return changed
	}
	tag := strong(resp.Header.Get("ETag"))
	f.mu.Lock()
	if f.etag != tag && (f.etag != "" || f.negotiated) || full && f.negotiated {
		f.mu.Unlock()
		return changed
	}
	reset := full && f.done != 0
	f.mu.Unlock()
	if reset {
		if err := f.reset(); err != nil {
			return err
		}
	}
	f.mu.Lock()
	if full {
		clear(f.blocks)
		b.available = 0
		f.blocks[0] = b
		f.linear = true
		f.size = size
		f.done = 0
	}
	f.etag = tag
	f.negotiated = true
	f.probing = false
	f.signal()
	f.mu.Unlock()

	out := f.disk
	base := int64(0)
	if !full && f.chunks {
		out, err = openData(f.chunk(start))
		if err != nil {
			return storageFull
		}
		defer out.Close()
		if err := out.Truncate(0); err != nil {
			return storageFull
		}
		base = start
	}
	end, err := f.receive(out, base, resp.Body, r, b)
	if err != nil {
		return err
	}
	r.End = end
	if err := out.Sync(); err != nil {
		return storageFull
	}
	if err := f.ctx.Err(); err != nil {
		return err
	}
	if f.o.Commit != nil {
		if err := f.o.Commit(r); err != nil {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	b.durable = true
	b.available = end
	f.done += end - r.Start
	if full {
		f.size = end
	}
	f.signal()
	return nil
}

func (f *File) receive(out *os.File, base int64, in io.Reader, r Range, b *block) (int64, error) {
	buf := make([]byte, 64<<10)
	pos := r.Start
	for {
		if err := f.ctx.Err(); err != nil {
			return 0, err
		}
		n, err := in.Read(buf)
		if n > 0 {
			if r.End > 0 && int64(n) > r.End-pos {
				return 0, changed
			}
			if f.o.Wait != nil {
				if err := f.o.Wait(f.ctx, n, b.seek.Load()); err != nil {
					return 0, err
				}
			}
			if err := f.reserve(int64(n)); err != nil {
				return 0, err
			}
			if _, err := out.WriteAt(buf[:n], pos-base); err != nil {
				return 0, storageFull
			}
			pos += int64(n)
			// The final byte stays private until EOF, fsync and the durable index agree.
			f.mu.Lock()
			b.available = pos
			if pos == r.End {
				b.available--
			}
			f.signal()
			f.mu.Unlock()
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, upstream
		}
	}
	if pos == r.Start || r.End > 0 && pos != r.End {
		return 0, upstream
	}
	return pos, nil
}

package cache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"vrcvh/internal/api"
	"vrcvh/internal/retry"
)

// StrongETag returns the original strong entity tag or an empty string.
func StrongETag(tag string) string {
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

// Only a successful refresh pins the replacement. Waiters share the result
// of their own attempt, even if a later reader has already started another.
func (f *File) source(ctx context.Context, a *retry.Attempt) (*http.Request, bool, error) {
	refresh := a.Refresh
	a.Refresh = false
	f.mu.Lock()
	if f.err != nil {
		err := f.err
		f.mu.Unlock()
		return nil, false, err
	}
	call := f.refreshing
	if refresh && !f.refreshed && call == nil {
		call = &refreshFlight{done: make(chan struct{})}
		f.refreshing = call
		f.wg.Add(1)
		go f.refresh(call)
	}
	if call != nil {
		f.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-call.done:
			if call.err != nil {
				return nil, false, call.err
			}
		}
		f.mu.Lock()
	}
	url, headers, renewed, err := f.o.URL, f.o.Headers, f.refreshed, f.err
	f.mu.Unlock()
	if err != nil {
		return nil, false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, false, upstream
	}
	for k, v := range headers {
		req.Header[http.CanonicalHeaderKey(k)] = v
	}
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Del("Range")
	req.Header.Del("If-Range")
	return req, renewed, nil
}

func (f *File) renew() (string, http.Header, string, error) {
	// Refresh outlives individual readers. It must own its permit, and
	// callers must resolve the source before acquiring a GET permit.
	if f.o.Acquire != nil {
		release, err := f.o.Acquire(f.ctx, false)
		if err != nil {
			return "", nil, "", err
		}
		defer release()
	}
	return f.o.Refresh(f.ctx)
}

func (f *File) refresh(call *refreshFlight) {
	defer f.wg.Done()
	url, h, tag, err := f.renew()
	tag = StrongETag(tag)
	f.mu.Lock()
	defer f.mu.Unlock()
	var e *api.Error
	switch {
	case errors.As(err, &e) && e.Code == "representation_changed",
		err == nil && (f.etag != "" && f.etag != tag || f.negotiated && f.etag == "" && !f.linear):
		err = changed
		f.fail(err)
	case f.ctx.Err() != nil:
		err = f.ctx.Err()
	case err == nil:
		f.o.URL, f.o.Headers = url, h
		f.etag, f.refreshed = tag, true
	case e != nil && (e.Status == 502 || e.Status == 503 || e.Status == 504),
		e == nil && retry.Transport(err, nil) == retry.Interrupted:
		// Stop this GET; a new reader can try again on the original route.
		err = upstream
	default:
		// Never replay a rejected access or policy decision.
		f.fail(err)
	}
	call.err = err
	f.refreshing = nil
	close(call.done)
}

func (f *File) request(req *http.Request, renewed bool, a *retry.Attempt, r Range, linear bool, size int64, b *block, speculative bool) (*http.Response, error) {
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
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
		if resp != nil { // redirect policy rejection
			return nil, upstream
		}
		return nil, retry.Transport(err, upstream)
	}
	switch resp.StatusCode {
	case 200, 206:
		if err := f.accept(resp, r, linear, size, b, renewed, speculative); err != nil {
			resp.Body.Close()
			return nil, err
		}
		return resp, nil
	case 401, 403, 410:
		a.Refresh = !renewed && f.o.Refresh != nil
	case 429, 503:
		a.After = retry.After(resp.Header.Get("Retry-After"))
	}
	resp.Body.Close()
	if a.Refresh || resp.StatusCode == 429 || resp.StatusCode == 502 || resp.StatusCode == 503 || resp.StatusCode == 504 {
		return nil, retry.Interrupted
	}
	return nil, upstream
}

// A nil block denotes an index read: pin the same representation as a
// download without publishing bytes or accepting a sequential response.
func (f *File) accept(resp *http.Response, r Range, linear bool, size int64, b *block, renewed, speculative bool) error {
	h := resp.Header
	if enc := h.Values("Content-Encoding"); resp.Uncompressed || len(enc) > 1 || len(enc) == 1 && !strings.EqualFold(enc[0], "identity") {
		return upstream
	}
	full := resp.StatusCode == 200
	if full {
		if len(h.Values("Content-Range")) != 0 || size > 0 && resp.ContentLength >= 0 && resp.ContentLength != size {
			return changed
		}
		if size == 0 {
			size = max(0, resp.ContentLength)
		}
	} else if linear || len(h.Values("Content-Range")) != 1 || h.Get("Content-Range") != fmt.Sprintf("bytes %d-%d/%d", r.Start, r.End-1, size) || resp.ContentLength >= 0 && resp.ContentLength != r.End-r.Start {
		return changed
	}
	var tag string
	if tags := h.Values("ETag"); len(tags) != 0 {
		// Weak tags are valid HTTP, but cannot authorize If-Range or a splice.
		if len(tags) != 1 || StrongETag(strings.TrimPrefix(tags[0], "W/")) == "" {
			return changed
		}
		if !strings.HasPrefix(tags[0], "W/") {
			tag = tags[0]
		}
	}
	f.mu.Lock()
	tagChanged := f.etag != tag && (f.etag != "" || f.negotiated)
	stale := !renewed && f.refreshed && f.etag == ""
	if full && b == nil {
		same := speculative && tag != "" && tag == f.etag
		f.mu.Unlock()
		if same {
			return upstream
		}
		return changed
	}
	if tagChanged || stale || full && (f.negotiated && !linear || f.random) {
		f.mu.Unlock()
		return changed
	}
	reset := full && f.done != 0
	if full && !linear {
		clear(f.blocks)
		b.available = 0
		f.blocks[0] = b
		f.linear = true
		f.done = 0
	}
	if full {
		f.size = size
	}
	f.etag = tag
	f.negotiated = true
	if b != nil {
		f.probing = false
		f.signal()
	}
	f.mu.Unlock()
	if reset {
		return f.reset()
	}
	return nil
}

func (f *File) download(start int64, b *block, linear bool, size int64) {
	defer f.wg.Done()
	p := b.run
	err := retry.GET(p.ctx, upstream, func(a *retry.Attempt) error {
		err := f.transfer(a, start, b, linear, size)
		if err == retry.Interrupted {
			f.mu.Lock()
			linear, size = f.linear, f.size
			validated := f.etag != ""
			f.mu.Unlock()
			if linear {
				start = 0
			}
			// A later reader can start over and compare a replay. Never
			// splice a live response across unvalidated or linear GETs.
			// A header denial supplied no bytes; renewal can still replay
			// and verify an earlier reader's linear prefix from offset zero.
			if !a.Refresh && b.written != 0 && (linear || !validated) {
				return upstream
			}
		}
		return err
	})
	f.mu.Lock()
	defer f.mu.Unlock()
	f.active--
	if p.speculative {
		f.speculative--
	}
	f.clearIdle(p)
	b.run = nil
	if err != nil {
		f.probing = false
		if err == changed || err == storageFull || p.ctx.Err() == nil && err != upstream && !p.speculative {
			f.fail(err)
		} else if p.ctx.Err() == nil {
			p.err = err
		}
		if b.written == 0 {
			if f.linear {
				start = 0
			}
			delete(f.blocks, start)
		}
	}
	p.cancel()
	f.signal()
}

func (f *File) transfer(a *retry.Attempt, start int64, b *block, linear bool, size int64) error {
	ctx := b.run.ctx
	req, renewed, err := f.source(ctx, a)
	if err != nil {
		return err
	}
	if f.o.Acquire != nil {
		admission, urgent := f.priority(b)
		release, err := f.o.Acquire(admission, urgent)
		if err != nil {
			return err
		}
		defer release()
	}
	r := Range{start, size}
	if !linear {
		r.End = start + min(blockSize, size-start)
		// A cancelled transfer may have already served a prefix. A strong
		// validator permits a new reader to request just the missing suffix.
		f.mu.Lock()
		if f.etag != "" {
			r.Start = b.available
		}
		f.mu.Unlock()
	}
	resp, err := f.request(req, renewed, a, r, linear, size, b, false)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	full := resp.StatusCode == 200
	if full {
		_, r.End = f.Progress()
		r.Start = 0
	}

	out := f.disk
	base := int64(0)
	if !full && f.chunks {
		out, err = openData(f.chunk(start))
		if err != nil {
			return storageFull
		}
		defer out.Close()
		if b.written == 0 {
			if err := out.Truncate(0); err != nil {
				return storageFull
			}
		}
		base = start
	}
	if full {
		start = 0
	}
	end, err := f.receive(out, base, resp.Body, r, start, b)
	if err != nil {
		return err
	}
	r = Range{start, end}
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

func (f *File) receive(out *os.File, base int64, in io.Reader, r Range, start int64, b *block) (int64, error) {
	ctx := b.run.ctx
	buf := make([]byte, 64<<10)
	var verify []byte
	if r.Start < b.available {
		verify = make([]byte, min(int64(len(buf)), b.available-r.Start))
	}
	pos := r.Start
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		n, err := in.Read(buf)
		if n > 0 {
			if r.End > 0 && int64(n) > r.End-pos {
				return 0, changed
			}
			if f.o.Wait != nil {
				charge, urgent := f.priority(b)
				if err := f.o.Wait(charge, n, urgent); err != nil {
					return 0, err
				}
			}
			// Linear origins and unvalidated blocks must replay and match
			// every exposed byte before appending. Never overwrite live bytes.
			data := buf[:n]
			if pos < b.available {
				k := min(int64(n), b.available-pos)
				if _, err := out.ReadAt(verify[:k], pos-base); err != nil {
					return 0, storageFull
				}
				if !bytes.Equal(verify[:k], data[:k]) {
					return 0, changed
				}
				data = data[k:]
				pos += k
			}
			if len(data) > 0 {
				written := pos + int64(len(data)) - start
				if written > b.written {
					if err := f.reserve(written - b.written); err != nil {
						return 0, err
					}
				}
				if _, err := out.WriteAt(data, pos-base); err != nil {
					return 0, storageFull
				}
				b.written = written
				pos += int64(len(data))
			}
			// The final byte stays private until EOF, fsync and the durable index agree.
			if pos > b.available {
				f.mu.Lock()
				b.available = pos
				if pos == r.End {
					b.available--
				}
				f.signal()
				f.mu.Unlock()
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, retry.Transport(err, upstream)
		}
	}
	if r.End > 0 && pos != r.End {
		return 0, retry.Interrupted
	}
	if pos < b.available {
		return 0, changed
	}
	if pos == r.Start {
		return 0, retry.Interrupted
	}
	return pos, nil
}

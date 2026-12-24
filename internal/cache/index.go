package cache

import (
	"context"
	"io"

	"vrcvh/internal/demand"
	"vrcvh/internal/retry"
)

func (f *File) index(parent context.Context, p []byte, off, size int64, speculative bool) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stop := context.AfterFunc(f.ctx, cancel)
	defer stop()
	r := Range{off, off + int64(len(p))}
	err := retry.GET(ctx, upstream, func(a *retry.Attempt) error {
		req, renewed, err := f.source(ctx, a)
		if err != nil {
			return err
		}
		if f.o.Acquire != nil {
			release, err := f.o.Acquire(ctx, demand.Urgent(ctx))
			if err != nil {
				return err
			}
			defer release()
		}
		resp, err := f.request(req, renewed, a, r, false, size, nil, speculative)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		remaining := p[r.Start-off:]
		// An unknown Content-Length (e.g. chunked) still requires exact EOF.
		var extra [1]byte
		for {
			buf := remaining[:min(len(remaining), 64<<10)]
			if len(buf) == 0 {
				buf = extra[:]
			}
			n, err := resp.Body.Read(buf)
			if n > 0 && f.o.Wait != nil {
				if err := f.o.Wait(ctx, n, demand.Urgent(ctx)); err != nil {
					return err
				}
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if n > len(remaining) {
				return changed
			}
			remaining = remaining[n:]
			if err == io.EOF && len(remaining) == 0 {
				return nil
			}
			if err != nil {
				// Until publication the window is private: without a strong
				// validator, replace it in full rather than joining versions.
				r.Start = off
				if len(remaining) != 0 && StrongETag(resp.Header.Get("ETag")) != "" {
					r.Start = r.End - int64(len(remaining))
				}
				return retry.Transport(err, upstream)
			}
		}
	})
	if err == changed {
		f.mu.Lock()
		f.fail(err)
		f.mu.Unlock()
	}
	return err
}

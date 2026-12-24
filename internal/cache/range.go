package cache

import (
	"context"
	"net/http"
)

// Range is a durable half-open byte interval.
type Range struct{ Start, End int64 }

const blockSize int64 = 4 << 20

type Options struct {
	Dir, URL, ETag string
	Prefix         []byte // verified 206 bytes starting at zero; require a strong validator for reuse
	Size           int64
	Seekable       bool
	Client         *http.Client
	Headers        http.Header
	Context        context.Context
	Ranges         []Range
	// Commit publishes a synced interval, or clears stale intervals for Range{}.
	Commit  func(Range) error
	Reserve func(n int64) error
	Acquire func(ctx context.Context, seek bool) (release func(), err error)
	Wait    func(ctx context.Context, n int, seek bool) error
	Refresh func(context.Context) (url string, headers http.Header, etag string, err error)
}

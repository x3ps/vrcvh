// Package demand carries the viewer's output-position classification across
// the MP4 mapper. Alternating source tracks must not create new seeks.
package demand

import (
	"context"
	"sync/atomic"
)

type key struct{}
type read struct {
	urgent      atomic.Bool
	speculative bool
}

func With(ctx context.Context, urgent, speculative bool) context.Context {
	r := &read{speculative: speculative}
	r.urgent.Store(urgent)
	return context.WithValue(ctx, key{}, r)
}

func Urgent(ctx context.Context) bool {
	r, _ := ctx.Value(key{}).(*read)
	return r != nil && r.urgent.Load()
}

func Satisfied(ctx context.Context) {
	if r, _ := ctx.Value(key{}).(*read); r != nil {
		r.urgent.Store(false)
	}
}

func Speculative(ctx context.Context) bool {
	r, _ := ctx.Value(key{}).(*read)
	if r == nil || !r.speculative {
		return false
	}
	select {
	case <-Promotion(ctx):
		return false
	default:
		return true
	}
}

type promotionKey struct{}

// WithPromotion scopes priority changes to one period of background work.
func WithPromotion(ctx context.Context, ready <-chan struct{}) context.Context {
	return context.WithValue(ctx, promotionKey{}, ready)
}

func Promotion(ctx context.Context) <-chan struct{} {
	ready, _ := ctx.Value(promotionKey{}).(<-chan struct{})
	return ready
}

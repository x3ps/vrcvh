package server

import (
	"context"
	"sync"

	"vrcvh/internal/api"
	"vrcvh/internal/observe"
	"vrcvh/internal/quality"
	"vrcvh/internal/resolver"
)

func (up *upstream) probePair(ctx context.Context, c *quality.Choice) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	probe := func(ctx context.Context, track *resolver.Format, stage string) error {
		end := observe.Start(ctx, stage)
		err := up.probeTrack(ctx, &up.Source, track)
		if err == nil && c.Virtual && (!track.Seekable || track.Size <= 0) {
			err = api.Err(422, "range_unavailable", "Random access unavailable")
		}
		end(err)
		return err
	}
	if c.Audio == nil {
		return probe(ctx, &c.Video, "video_probe")
	}

	// Keep the failing track as the cause, not its sibling's cancellation.
	// Join before the caller can close the route or reuse either format.
	pair, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	wg.Go(func() {
		if err := probe(pair, c.Audio, "audio_probe"); err != nil {
			cancel(audioTrackError{err})
		}
	})
	if err := probe(pair, &c.Video, "video_probe"); err != nil {
		cancel(err)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	return context.Cause(pair)
}

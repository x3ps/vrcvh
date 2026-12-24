package server

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"vrcvh/internal/api"
	"vrcvh/internal/observe"
	"vrcvh/internal/quality"
	"vrcvh/internal/resolver"
)

// Only the prepared representation can distinguish a full sample index from
// fixed fragment slots. Keep the best usable transfer pinned while checking a
// competing route; no HTTP response or background job is started here.
func (s *Server) unity(ctx, primary context.Context, in api.ResolveRequest, up *upstream, c quality.Choice, cached *transfer) (*transfer, playback, error) {
	selected := playback{input: up.Input}
	target := c.TargetHeight
	var best *transfer
	var bestChoice quality.Choice
	var bestRank int
	defer func() {
		if best != nil {
			s.release(best)
		}
	}()
	var last error
	var remaining []resolver.Format
	split, direct := 0, 0
	for n := 1; ; n++ {
		work := primary
		stage := "prepare"
		if c.Virtual {
			split++
		} else {
			direct++
			if n > 1 && best == nil {
				work = ctx
				stage = "fallback"
			}
		}
		work = observe.Attempt(work, n, s.candidateRoute(up, c), c.Video.Height)
		end := observe.Start(work, stage)
		t, err := s.newTransfer(work, up, c, false)
		if err != nil && work.Err() != nil {
			err = work.Err()
		}
		end(err)
		// Even a rejected probe can reveal stricter limits for the whole
		// source. Drop a now-ineligible winner before pruning alternatives.
		if best != nil && applyLimits(up.Decision, &bestChoice) != nil {
			s.release(best)
			best = nil
		}
		local := pinnedHeight(cached, up.Decision)
		if err == nil {
			route, h := t.representation()
			rank := quality.UnityRank(route, h)
			if local != 0 && (h <= local || rank > quality.UnityRank("cache", local)) {
				s.release(t)
				last = api.Err(422, "no_compatible_format", "No improvement over ready media")
			} else if best == nil || rank < bestRank {
				selected.input = up.Input
				if selected.reason == "" && h > 0 && h < target {
					switch {
					case route == "progressive_mp4" && h >= 720:
						selected.reason = "progressive_hd"
					case route == "virtual_mp4" && h >= 720 && best != nil && bestRank == 1:
						selected.reason = "indexed_hd"
					}
				}
				if best != nil {
					s.release(best)
				}
				best, bestRank, bestChoice = t, rank, c
				bestChoice.Video.Height = h
			} else {
				s.release(t)
			}
			if best != nil && bestRank == 0 || len(up.Source.Formats) == 1 {
				break
			}
		} else {
			last = err
			if ctx.Err() != nil {
				return nil, selected, ctx.Err()
			}
			var status *api.Error
			if !canFallback(err) {
				return nil, selected, err
			}
			if errors.As(err, &status) && (status.Status == http.StatusInsufficientStorage || !retryableTrack(status.Code)) {
				break
			}
			if best == nil && selected.reason == "" {
				selected.reason = fallbackReason(err)
			}
		}
		indexExpired := !up.indexDeadline.IsZero() && !time.Now().Before(up.indexDeadline)
		if best != nil && (primary.Err() != nil || indexExpired) || split >= 2 && direct >= 2 {
			break
		}
		if remaining == nil {
			remaining = slices.Clone(up.Source.Formats)
		}
		// Re-run the same profile against the survivors. A failed combined file
		// must not hide a same-height pair, and a bad soundtrack is never retried.
		badAudio := failedAudio(err) && c.Audio != nil
		onlyReady := split >= 2 || primary.Err() != nil || indexExpired
		remaining = slices.DeleteFunc(remaining, func(f resolver.Format) bool {
			if f.ID != "" && (f.ID == c.Video.ID || badAudio && f.ID == c.Audio.ID) ||
				f.URL != "" && (f.URL == c.Video.URL || badAudio && f.URL == c.Audio.URL) {
				return true
			}
			if f.VideoCodec == "none" {
				return false
			}
			if f.Height > 0 && (f.Height <= local || best != nil && bestRank <= 2 && f.Height < 720) {
				return true
			}
			if f.AudioCodec == "none" {
				return onlyReady
			}
			return direct >= 2
		})
		next, ready, e := s.choices(remaining, in, up.Decision, quality.Playback, false, false)
		if e != nil || !next.Virtual && processed(next) || next.Virtual && onlyReady {
			break
		}
		if next.Virtual && next.Video.Height > 0 && next.Video.Height < 720 && ready.Name != "" {
			next = ready
		}
		if ctx.Err() != nil {
			return nil, selected, ctx.Err()
		}
		attempt, e := s.nextAttempt(up)
		if e != nil {
			return nil, selected, e
		}
		// Keep the caller's policy current for the pinned local fallback.
		*up = *attempt
		c = next
	}
	if ctx.Err() != nil {
		return nil, selected, ctx.Err()
	}
	if best == nil {
		return nil, selected, last
	}
	t := best
	best = nil
	if _, h := t.representation(); selected.reason == "" && h > 0 && h < target {
		selected.reason = "below_target"
	}
	return t, selected, nil
}

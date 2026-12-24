// Package virtualmp4 maps single-track files to progressive MP4 or on-demand
// fragmented MP4 and HLS. Only Source knows how to obtain origin bytes.
package virtualmp4

import (
	"context"
	"errors"

	"github.com/Eyevinn/mp4ff/mp4"
	"vrcvh/internal/api"
)

// Source separates bounded metadata requests from cached payload reads.
type Source interface {
	ReadIndex(ctx context.Context, p []byte, off int64) (int, error)
	ReadAt(ctx context.Context, p []byte, off int64) (int, error)
}

type Input struct {
	Source Source
	Size   int64
}

var unsupported = api.Err(422, "unsupported_format", "Unsupported MP4 track index")

type audioError struct{ error }

func (e audioError) Unwrap() error { return e.error }

// IsAudioError identifies failures specific to a shared audio input.
func IsAudioError(err error) bool {
	var audio audioError
	return errors.As(err, &audio)
}

func trackError(stream int, err error) error {
	if stream == 1 && err != nil {
		return audioError{err}
	}
	return err
}

// Decode time is the cumulative duration from baseDTS in media ticks.
type sample struct {
	offset         int64
	size, duration uint32
	cto            int32
	sync           bool
}

type track struct {
	trak       *mp4.TrakBox
	movieScale uint32
	baseDTS    uint64
	samples    []sample
}

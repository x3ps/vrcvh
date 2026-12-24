// Package retry bounds recovery of idempotent media GETs.
package retry

import (
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"syscall"
	"time"
)

// Interrupted asks GET to retry. Local admission, policy, storage and
// integrity failures must be returned directly instead.
var Interrupted = errors.New("interrupted media GET")

// Transport maps timeouts and broken connections to Interrupted without
// exposing origin errors or treating arbitrary policy failures as retriable.
func Transport(err, fallback error) error {
	var e net.Error
	if errors.As(err, &e) && e.Timeout() || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrClosedPipe) {
		return Interrupted
	}
	return fallback
}

// Attempt carries retry instructions from the callback.
type Attempt struct {
	Refresh bool // request an immediate checked refresh; clear when consumed
	After   time.Duration
}

// GET counts a credential refresh against the same three attempts as body
// and header failures. The callback releases its admission before every wait.
func GET(ctx context.Context, exhausted error, get func(*Attempt) error) error {
	var a Attempt
	for n := 0; ; n++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := get(&a)
		if err != Interrupted {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if n == 2 {
			return exhausted
		}
		if a.Refresh {
			continue
		}
		base := 50 * time.Millisecond << n
		delay := max(a.After, base+rand.N(base/2))
		a.After = 0
		// Producers may outlive individual readers. Decline an excessive
		// Retry-After rather than sleeping indefinitely or retrying early.
		if deadline, ok := ctx.Deadline(); delay > 2*time.Second || ok && time.Until(deadline) <= delay {
			return exhausted
		}
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

// After parses either form of the Retry-After header.
func After(value string) time.Duration {
	if value == "" {
		return 0
	}
	if seconds, err := strconv.ParseUint(value, 10, 32); err == nil || errors.Is(err, strconv.ErrRange) {
		return time.Duration(seconds) * time.Second
	}
	if date, err := http.ParseTime(value); err == nil {
		return time.Until(date)
	}
	return 0
}

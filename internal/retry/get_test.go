package retry

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

func TestRetryAfterBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		exhausted := errors.New("upstream failure")
		ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
		defer cancel()
		calls := 0
		err := GET(ctx, exhausted, func(a *Attempt) error {
			calls++
			if calls == 1 {
				a.After = After("1")
			} else {
				a.After = After(start.Add(2 * time.Second).UTC().Format(http.TimeFormat))
			}
			return Interrupted
		})
		if err != exhausted || calls != 2 || time.Since(start) != time.Second {
			t.Fatal("retried too early or exceeded deadline", err, calls, time.Since(start))
		}
	})
}

func TestCancelPendingRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		calls := 0
		result := make(chan error, 1)
		go func() {
			result <- GET(ctx, errors.New("upstream failure"), func(*Attempt) error {
				calls++
				return Transport(context.DeadlineExceeded, errors.New("permanent failure"))
			})
		}()
		synctest.Wait()
		cancel()
		if err := <-result; err != context.Canceled || calls != 1 {
			t.Fatal("retry survived cancellation", err, calls)
		}
	})
}

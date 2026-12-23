package jobs

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"vrcvh/internal/api"
)

type attempt struct {
	job       Job
	ctx       context.Context
	cancel    context.CancelFunc
	lastWrite time.Time
}

func (q *Queue) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *Queue) stop(id string) {
	if a := q.active[id]; a != nil {
		a.cancel()
	}
}

func (q *Queue) stopAll() {
	for _, a := range q.active {
		a.cancel()
	}
}

func (q *Queue) Start() error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || q.failure != nil || q.Run == nil {
		return unavailable
	}
	if q.started {
		return nil
	}
	// A crashed worker has no lease across process restarts. Partial bytes
	// belong to the cache; only the runner can verify whether to reuse them.
	if _, err := q.db.Exec(`UPDATE jobs SET state='queued' WHERE state='running'`); err != nil {
		return err
	}
	q.started = true
	if q.settings.Get("cache.mode") != "temporary" {
		q.signal()
		q.wg.Go(q.schedule)
	}
	return nil
}

func (q *Queue) Close() error {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		q.stopAll()
		q.signal()
	}
	q.mu.Unlock()
	q.wg.Wait()
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.started {
		return q.failure
	}
	q.started = false
	_, err := q.db.Exec(`UPDATE jobs SET state='queued' WHERE state='running'`)
	return errors.Join(q.failure, err)
}

// A storage error can leave a claim in an indeterminate state. Stop claiming
// and resume from durable state at the next startup, rather than double-run it.
func (q *Queue) fail(err error) {
	q.failure = err
	q.stopAll()
	q.signal()
}

func (q *Queue) schedule() {
	for range q.wake {
		q.mu.Lock()
		if q.closed || q.failure != nil {
			q.mu.Unlock()
			return
		}
		if !q.paused {
			if err := q.dispatch(); err != nil {
				q.fail(err)
				q.mu.Unlock()
				return
			}
		}
		q.mu.Unlock()
	}
}

// Return interrupted work to its original FIFO position. Cancellation applies
// to the queue's reference only, never to an unrelated playback context.
func (q *Queue) interrupt(a *attempt) error {
	_, err := q.db.Exec(`UPDATE jobs SET state='queued' WHERE id=? AND state='running'`, a.job.ID)
	if err == nil {
		a.cancel()
	}
	return err
}

func (q *Queue) dispatch() error {
	limit := int(q.settings.Int("download.concurrent"))
	// An interrupted worker still owns its slot until Run has returned. This
	// fences rapid pause/resume and prevents two attempts for a single job.
	var background *attempt
	for _, a := range q.active {
		if a.ctx.Err() != nil {
			return nil
		}
		if a.job.Auto {
			background = a
		}
	}
	for len(q.active) < limit {
		var payload []byte
		j, err := scan(q.db.QueryRow(`SELECT `+fields+`,ciphertext FROM jobs WHERE state='queued' ORDER BY auto,seq LIMIT 1`), &payload)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err = q.db.Exec(`UPDATE jobs SET state='running' WHERE id=?`, j.ID); err != nil {
			return err
		}
		j.State = "running"
		ctx, cancel := context.WithCancel(context.Background())
		a := &attempt{job: j, ctx: ctx, cancel: cancel}
		q.active[j.ID] = a
		q.wg.Go(func() { q.execute(a, payload) })
	}
	// Multiple additions can share one wake. Check for manual work still
	// waiting after filling the available slots.
	if background != nil {
		var manual bool
		if err := q.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs WHERE state='queued' AND auto=0)`).Scan(&manual); err != nil {
			return err
		}
		if manual {
			return q.interrupt(background)
		}
	}
	return nil
}

func (q *Queue) progress(a *attempt, done, total int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if a.ctx.Err() != nil {
		return
	}
	a.job.Bytes, a.job.Total = done, total
	now := time.Now()
	if now.Sub(a.lastWrite) < time.Second {
		return
	}
	a.lastWrite = now
	if _, err := q.db.Exec(`UPDATE jobs SET bytes=?,total=? WHERE id=? AND state='running'`, done, total, a.job.ID); err != nil {
		q.fail(err)
	}
}

func (q *Queue) run(a *attempt, payload []byte) (string, error) {
	j := a.job
	if !q.credentials.Valid(j.Scope) || j.Auto && j.Scope != "public" {
		return "", required
	}
	plain, err := q.credentials.Open(payload, j.aad())
	if err != nil {
		return "", api.Err(403, "credentials_required", "Cannot open download request")
	}
	defer clear(plain)
	if err := a.ctx.Err(); err != nil {
		return "", err
	}
	return q.Run(a.ctx, j, string(plain), func(done, total int64) { q.progress(a, done, total) })
}

func (q *Queue) execute(a *attempt, payload []byte) {
	video, runErr := q.run(a, payload)
	q.mu.Lock()
	defer q.mu.Unlock()
	defer q.signal()
	defer a.cancel()
	j := a.job
	delete(q.active, j.ID)
	var err error
	if a.ctx.Err() != nil {
		// The cancelling operation already selected the next state; a late
		// successful return cannot resurrect a cancelled job.
		_, err = q.db.Exec(`UPDATE jobs SET bytes=?,total=? WHERE id=?`, j.Bytes, j.Total, j.ID)
	} else {
		state, code := "ready", ""
		if runErr != nil {
			state, video, code = "failed", "", "download_failed"
			var e *api.Error
			if errors.As(runErr, &e) {
				code = e.Code
			}
		}
		_, err = q.db.Exec(`UPDATE jobs SET state=?,bytes=?,total=?,video_id=NULLIF(?,''),error=?,ciphertext=NULL,digest=NULL WHERE id=? AND state='running'`, state, j.Bytes, j.Total, video, code, j.ID)
	}
	if err != nil {
		q.fail(err)
	}
}

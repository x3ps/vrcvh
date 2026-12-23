// Package jobs schedules persistent downloads. Playback owns its own references
// to a transfer; stopping a queue runner must release only the background one.
package jobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"

	"vrcvh/internal/api"
	"vrcvh/internal/credentials"
	"vrcvh/internal/settings"
)

type Job struct {
	ID       string `json:"id"`
	Scope    string `json:"scope"`
	Quality  string `json:"quality"`
	VideoID  string `json:"video_id,omitempty"`
	State    string `json:"state"`
	Auto     bool   `json:"auto"`
	Pin      bool   `json:"pin"`
	Bytes    int64  `json:"bytes"`
	Total    int64  `json:"total"`
	Priority string `json:"priority"`
	Error    string `json:"error,omitempty"`
}

func (j Job) aad() string {
	return fmt.Sprintf("job:v2:%q:%q:%q:%t:%t", j.ID, j.Scope, j.Quality, j.Pin, j.Auto)
}

func (j *Job) priority() {
	j.Priority = "manual"
	if j.Auto {
		j.Priority = "auto"
	}
}

type Queue struct {
	// Set before Start. Run re-evaluates source policy, scope and validators
	// on every attempt, including a resume following a server restart.
	Run         func(ctx context.Context, job Job, url string, progress func(done, total int64)) (videoID string, err error)
	db          *sql.DB
	credentials *credentials.Service
	settings    *settings.Values

	// Serialize claims with state changes and cancellation, never network IO.
	mu                      sync.Mutex
	active                  map[string]*attempt
	paused, started, closed bool
	wake                    chan struct{}
	wg                      sync.WaitGroup
	failure                 error
}

func New(db *sql.DB, creds *credentials.Service, values *settings.Values) (*Queue, error) {
	q := &Queue{db: db, credentials: creds, settings: values, active: make(map[string]*attempt), wake: make(chan struct{}, 1)}
	if err := db.QueryRow(`SELECT paused FROM job_queue WHERE id=1`).Scan(&q.paused); err != nil {
		return nil, err
	}
	return q, nil
}

var (
	notFound    = api.Err(404, "job_not_found", "Job not found")
	required    = api.Err(403, "credentials_required", "Download credentials unavailable")
	unavailable = api.Err(503, "queue_unavailable", "Download queue unavailable")
)

const fields = `id,scope,quality,coalesce(video_id,''),state,auto,pin,bytes,total,error`

func scan(row interface{ Scan(...any) error }, encrypted *[]byte) (Job, error) {
	var j Job
	args := []any{&j.ID, &j.Scope, &j.Quality, &j.VideoID, &j.State, &j.Auto, &j.Pin, &j.Bytes, &j.Total, &j.Error}
	if encrypted != nil {
		args = append(args, encrypted)
	}
	err := row.Scan(args...)
	j.priority()
	return j, err
}

func (q *Queue) List() ([]Job, error) {
	rows, err := q.db.Query(`SELECT ` + fields + ` FROM jobs ORDER BY seq DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Job{}
	for rows.Next() {
		j, err := scan(rows, nil)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (q *Queue) Get(id string) (Job, error) {
	j, err := scan(q.db.QueryRow(`SELECT `+fields+` FROM jobs WHERE id=?`, id), nil)
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, notFound
	}
	return j, err
}

func (q *Queue) Add(scope, url, quality string, pin, auto bool) (Job, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || q.failure != nil {
		return Job{}, unavailable
	}
	if q.settings.Get("cache.mode") == "temporary" {
		return Job{}, api.Err(409, "persistence_disabled", "Persistent downloads disabled")
	}
	if auto && scope != "public" {
		return Job{}, api.Err(403, "forbidden", "Automatic downloads require a public source")
	}
	if !q.credentials.Valid(scope) {
		return Job{}, required
	}

	digest := api.Digest(url)
	j, err := scan(q.db.QueryRow(`SELECT `+fields+` FROM jobs WHERE scope=? AND quality=? AND pin=? AND digest=?`, scope, quality, pin, digest), nil)
	promote := err == nil
	if promote {
		if auto || !j.Auto {
			return j, nil
		}
		j.Auto = false
	} else if errors.Is(err, sql.ErrNoRows) {
		j = Job{ID: api.ID(), Scope: scope, Quality: quality, Pin: pin, Auto: auto}
	} else {
		return Job{}, err
	}
	j.priority()
	j.State = "queued"
	if q.paused {
		j.State = "paused"
	}
	payload, err := q.credentials.Seal([]byte(url), j.aad())
	if err != nil {
		return Job{}, err
	}
	if promote {
		_, err = q.db.Exec(`UPDATE jobs SET auto=0,ciphertext=?,state=? WHERE id=?`, payload, j.State, j.ID)
		if err == nil {
			q.stop(j.ID)
		}
	} else {
		_, err = q.db.Exec(`INSERT INTO jobs(id,scope,quality,pin,auto,state,digest,ciphertext) VALUES(?,?,?,?,?,?,?,?)`, j.ID, scope, quality, pin, auto, j.State, digest, payload)
	}
	if err != nil {
		return Job{}, err
	}
	q.signal()
	return j, nil
}

func (q *Queue) Cancel(id string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	j, err := q.Get(id)
	if err != nil {
		return err
	}
	if j.State == "cancelled" {
		return nil
	}
	res, err := q.db.Exec(`UPDATE jobs SET state='cancelled',ciphertext=NULL,digest=NULL WHERE ciphertext IS NOT NULL AND id=?`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return api.Err(409, "job_finished", "Download already finished")
	}
	q.stop(id)
	return nil
}

func (q *Queue) Paused() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.paused
}

func (q *Queue) Pause(pause bool) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || q.failure != nil {
		return unavailable
	}
	if q.paused == pause {
		return nil
	}
	tx, err := q.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	state := "queued"
	if pause {
		state = "paused"
	}
	if _, err = tx.Exec(`UPDATE job_queue SET paused=? WHERE id=1`, pause); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE jobs SET state=? WHERE ciphertext IS NOT NULL`, state); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	q.paused = pause
	if pause {
		q.stopAll()
	} else {
		q.signal()
	}
	return nil
}

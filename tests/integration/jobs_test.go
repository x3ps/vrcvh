package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"vrcvh/internal/api"
	"vrcvh/internal/config"
	"vrcvh/internal/credentials"
	"vrcvh/internal/jobs"
	"vrcvh/internal/settings"
	"vrcvh/internal/store"
)

type queueFixture struct {
	q     *jobs.Queue
	db    *store.Store
	creds *credentials.Service
	cfg   config.Config
}

func queueCheck(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newQueueFixture(t *testing.T) *queueFixture {
	t.Helper()
	f := &queueFixture{cfg: testConfig(t, `[download]
concurrent=1`)}
	f.open(t)
	return f
}

func (f *queueFixture) open(t *testing.T) {
	t.Helper()
	var err error
	f.db, err = store.Open(f.cfg.Storage.Data)
	queueCheck(t, err)
	f.creds, err = credentials.New(f.db.DB, f.cfg)
	queueCheck(t, err)
	f.q, err = jobs.New(f.db.DB, f.creds, f.cfg.Settings)
	queueCheck(t, err)
	db, q := f.db, f.q
	t.Cleanup(func() {
		if f.db == db {
			queueCheck(t, q.Close())
			queueCheck(t, db.Close())
		}
	})
}

func (f *queueFixture) restart(t *testing.T) {
	t.Helper()
	queueCheck(t, f.q.Close())
	queueCheck(t, f.db.Close())
	f.open(t)
}

func (f *queueFixture) add(t *testing.T, scope, url string, auto bool) jobs.Job {
	t.Helper()
	j, err := f.q.Add(scope, url, "default", false, auto)
	queueCheck(t, err)
	return j
}

func (f *queueFixture) state(t *testing.T, id, state string) jobs.Job {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		j, err := f.q.Get(id)
		queueCheck(t, err)
		if j.State == state {
			return j
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %s: got state %s (error %s), want %s", id, j.State, j.Error, state)
		}
		time.Sleep(time.Millisecond)
	}
}

func nextJob(t *testing.T, starts <-chan jobs.Job, id string) {
	t.Helper()
	select {
	case j := <-starts:
		if j.ID != id {
			t.Fatalf("scheduled %s before %s", j.ID, id)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("download never started")
	}
}

func TestJobsPauseRestartAndPriority(t *testing.T) {
	f := newQueueFixture(t)
	const marker = "queue-secret-that-must-not-leak"
	const url = "https://example.org/v?token=" + marker
	auto := f.add(t, "public", "https://example.org/auto", true)
	manual := f.add(t, "private", url, false)
	if duplicate := f.add(t, "private", url, false); duplicate.ID != manual.ID {
		t.Fatal("playlist duplicate enqueued twice")
	}
	starts := make(chan jobs.Job, 8)
	f.q.Run = func(ctx context.Context, j jobs.Job, raw string, progress func(int64, int64)) (string, error) {
		if raw != url {
			return "", errors.New("incorrect decrypted request")
		}
		progress(100, 300)
		starts <- j
		<-ctx.Done()
		return "", ctx.Err()
	}
	queueCheck(t, f.q.Start())
	nextJob(t, starts, manual.ID)
	queueCheck(t, f.q.Pause(true))
	f.restart(t)
	if !f.q.Paused() {
		t.Fatal("pause did not survive restart")
	}
	if j := f.state(t, manual.ID, "paused"); j.Bytes != 100 || j.Total != 300 {
		t.Fatal("pause lost completed progress")
	}
	f.state(t, auto.ID, "paused")
	f.q.Run = func(ctx context.Context, j jobs.Job, raw string, progress func(int64, int64)) (string, error) {
		starts <- j
		if j.ID == manual.ID && raw == url {
			progress(300, 300)
			return "", nil
		}
		return "", fmt.Errorf("failed with %s", marker)
	}
	queueCheck(t, f.q.Start())
	queueCheck(t, f.q.Pause(false))
	nextJob(t, starts, manual.ID)
	nextJob(t, starts, auto.ID)
	if j := f.state(t, manual.ID, "ready"); j.Bytes != 300 {
		t.Fatal("completion lost progress")
	}
	if j := f.state(t, auto.ID, "failed"); j.Error != "download_failed" {
		t.Fatal("untrusted worker error exposed")
	}
	list, err := f.q.List()
	queueCheck(t, err)
	data, err := json.Marshal(list)
	queueCheck(t, err)
	if len(list) != 2 || bytes.Contains(data, []byte(marker)) {
		t.Fatal("incorrect job projection")
	}
	for _, suffix := range []string{"", "-wal"} {
		data, err := os.ReadFile(filepath.Join(f.cfg.Storage.Data, "media.db"+suffix))
		queueCheck(t, err)
		if bytes.Contains(data, []byte(marker)) {
			t.Fatal("plaintext in queue database")
		}
	}
}

func TestJobsPreemptionAndPromotion(t *testing.T) {
	f := newQueueFixture(t)
	starts := make(chan jobs.Job, 8)
	const url = "https://example.org/auto"
	f.q.Run = func(ctx context.Context, j jobs.Job, raw string, _ func(int64, int64)) (string, error) {
		starts <- j
		if raw == url && j.Scope == "public" && !j.Auto {
			return "", nil
		}
		<-ctx.Done()
		return "", nil // A racing successful worker must not override cancellation.
	}
	auto := f.add(t, "public", url, true)
	queueCheck(t, f.q.Start())
	nextJob(t, starts, auto.ID)
	manual := f.add(t, "private", url, false)
	if manual.ID == auto.ID {
		t.Fatal("deduplicated across scopes")
	}
	nextJob(t, starts, manual.ID)
	queueCheck(t, f.q.Cancel(manual.ID))
	nextJob(t, starts, auto.ID)
	promoted := f.add(t, "public", url, false)
	if promoted.ID != auto.ID || promoted.Auto {
		t.Fatal("manual request did not promote the existing job")
	}
	nextJob(t, starts, promoted.ID)
	f.state(t, promoted.ID, "ready")
	f.restart(t)
	f.state(t, manual.ID, "cancelled")
}

func TestJobsProfileChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cookies.txt")
	const cookie = "# Netscape HTTP Cookie File\n.youtube.com\tTRUE\t/\tTRUE\t0\tSID\ttest\n"
	queueCheck(t, os.WriteFile(path, []byte(cookie), 0600))
	f := &queueFixture{cfg: testConfig(t, fmt.Sprintf(`[profiles.video]
kind="file"
service="youtube"
source=%q`, path))}
	f.open(t)
	sel, err := f.creds.Select("youtube.com", "video")
	queueCheck(t, err)
	const url = "https://youtube.com/watch?v=test"
	for _, scope := range []string{"private", sel.Scope} {
		if _, err := f.q.Add(scope, url, "default", false, true); err == nil {
			t.Fatal("automatic download accepted for protected scope")
		}
	}
	j := f.add(t, sel.Scope, url, false)
	queueCheck(t, os.WriteFile(path, []byte(cookie+"# changed\n"), 0600))
	if _, err := f.q.Add(sel.Scope, url, "default", false, false); err == nil {
		t.Fatal("stale profile enqueued")
	}
	f.restart(t)
	f.q.Run = func(context.Context, jobs.Job, string, func(int64, int64)) (string, error) {
		t.Error("ran with stale profile")
		return "", nil
	}
	queueCheck(t, f.q.Start())
	if got := f.state(t, j.ID, "failed"); got.Error != "credentials_required" {
		t.Fatal("wrong error for stale profile", got.Error)
	}
}

func TestJobsTemporaryRestart(t *testing.T) {
	f := newQueueFixture(t)
	const url = "https://example.org/video"
	j := f.add(t, "public", url, false)
	persistent := f.cfg.Settings
	var err error
	f.cfg.Settings, err = settings.New(map[string]any{"cache": map[string]any{"mode": "temporary"}})
	queueCheck(t, err)
	f.restart(t)
	f.q.Run = func(context.Context, jobs.Job, string, func(int64, int64)) (string, error) {
		t.Error("persistent job started in temporary mode")
		return "", nil
	}
	queueCheck(t, f.q.Start())
	_, err = f.q.Add("public", url, "default", false, false)
	var e *api.Error
	if !errors.As(err, &e) || e.Status != 409 || e.Code != "persistence_disabled" {
		t.Fatal("temporary mode accepted download", err)
	}
	f.cfg.Settings = persistent
	f.restart(t)
	f.q.Run = func(context.Context, jobs.Job, string, func(int64, int64)) (string, error) {
		return "", nil
	}
	queueCheck(t, f.q.Start())
	f.state(t, j.ID, "ready")
}

func TestJobsResumeAndAuthenticateScope(t *testing.T) {
	f := newQueueFixture(t)
	starts := make(chan jobs.Job, 4)
	f.q.Run = func(ctx context.Context, j jobs.Job, _ string, _ func(int64, int64)) (string, error) {
		starts <- j
		<-ctx.Done()
		return "", ctx.Err()
	}
	first := f.add(t, "public", "https://example.org/v1", false)
	second := f.add(t, "public", "https://example.org/v2", false)
	third := f.add(t, "private", "https://example.org/v3", false)
	queueCheck(t, f.q.Start())
	nextJob(t, starts, first.ID)
	f.restart(t)
	// Simulate a process crash leaving a stale claim and a swapped payload.
	_, err := f.db.Exec(`UPDATE jobs SET state='running',ciphertext=(SELECT ciphertext FROM jobs WHERE id=?) WHERE id=?`, first.ID, second.ID)
	queueCheck(t, err)
	_, err = f.db.Exec(`UPDATE jobs SET scope='public' WHERE id=?`, third.ID)
	queueCheck(t, err)
	f.q.Run = func(ctx context.Context, j jobs.Job, _ string, _ func(int64, int64)) (string, error) {
		starts <- j
		return "", nil
	}
	queueCheck(t, f.q.Start())
	nextJob(t, starts, first.ID)
	f.state(t, first.ID, "ready")
	if j := f.state(t, second.ID, "failed"); j.Error != "credentials_required" {
		t.Fatal("swapped payload accepted")
	}
	if j := f.state(t, third.ID, "failed"); j.Error != "credentials_required" {
		t.Fatal("changed scope accepted")
	}
}

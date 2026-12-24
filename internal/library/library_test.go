package library

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"vrcvh/internal/api"
	"vrcvh/internal/cache"
	"vrcvh/internal/config"
	"vrcvh/internal/settings"
	"vrcvh/internal/store"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func fixture(t *testing.T) (*Library, config.Config) {
	t.Helper()
	var c config.Config
	c.Storage.Cache = t.TempDir()
	c.Storage.ImportRoot = t.TempDir()
	c.Storage.Data = t.TempDir()
	db, err := store.Open(c.Storage.Data)
	check(t, err)
	t.Cleanup(func() { db.Close() })
	c.Settings, err = settings.New(map[string]any{"cache": map[string]any{"min_free_space": "0"}})
	check(t, err)
	l, err := New(db.DB, c)
	check(t, err)
	return l, c
}
func video(id string) Video {
	return Video{ID: id, Scope: "public", Key: api.Digest(id), Alias: api.Digest("url" + id), Identity: api.Digest("identity" + id), Size: 4, Metadata: []byte("hidden")}
}
func stage(t *testing.T, l *Library, v Video) string {
	t.Helper()
	got, err := l.Begin(v)
	check(t, err)
	if got.ID != v.ID {
		t.Fatal("lost AAD binding")
	}
	path := filepath.Join(l.Dir(v.ID), "media.part")
	check(t, os.WriteFile(path, []byte("abcd"), 0600))
	return path
}
func TestCacheRestart(t *testing.T) {
	l, c := fixture(t)
	v := video("aaone")
	path := stage(t, l, v)
	check(t, l.Commit(v.ID, cache.Range{Start: 2, End: 4}))
	if l.Commit(v.ID, cache.Range{Start: 1, End: 3}) == nil {
		t.Fatal("overlapping interval")
	}
	other := video("aatwo")
	stage(t, l, other)
	if _, err := l.Get("aa"); err == nil {
		t.Fatal("ambiguous prefix")
	}
	l, err := New(l.db, c)
	check(t, err)
	got, err := l.Ranges(v.ID)
	check(t, err)
	if !slices.Equal(got, []cache.Range{{Start: 2, End: 4}}) {
		t.Fatal(got)
	}
	check(t, l.Commit(v.ID, cache.Range{End: 2}))
	check(t, l.Publish(v.ID, path, 4))
	l, err = New(l.db, c)
	check(t, err)
	for _, key := range []string{v.Alias, v.Identity} {
		found, err := l.Lookup(key, []string{"public"})
		check(t, err)
		if len(found) != 1 || found[0].State != "ready" || found[0].Bytes != 4 {
			t.Fatal(found)
		}
		private, err := l.Lookup(key, []string{"private"})
		check(t, err)
		if len(private) != 0 {
			t.Fatal("scope leak")
		}
	}
	data, err := os.ReadFile(l.Path(v))
	check(t, err)
	if string(data) != "abcd" {
		t.Fatal(string(data))
	}
	check(t, os.Remove(l.Path(v)))
	check(t, l.Commit(other.ID, cache.Range{End: 3}))
	check(t, os.Truncate(filepath.Join(l.Dir(other.ID), "media.part"), 1))
	l, err = New(l.db, c)
	check(t, err)
	if _, err = l.Get(v.ID); !errors.Is(err, missing) {
		t.Fatal("lost file still available")
	}
	got, err = l.Ranges(other.ID)
	check(t, err)
	if len(got) != 0 {
		t.Fatal("missing bytes marked durable")
	}
}
func TestCacheLRU(t *testing.T) {
	l, c := fixture(t)
	for i, id := range []string{"pinned", "active", "old", "recent"} {
		v := video(id)
		v.Pinned = i == 0
		path := stage(t, l, v)
		check(t, l.Publish(v.ID, path, 4))
		_, err := l.db.Exec(`UPDATE variants SET last_access=unixepoch()-? WHERE id=?`, 10-i, id)
		check(t, err)
	}
	var err error
	c.Settings, err = settings.New(map[string]any{"cache": map[string]any{"min_free_space": "0", "max_size": "16B"}})
	check(t, err)
	l, err = New(l.db, c)
	check(t, err)
	l.Active = func(id string) bool { _, err := l.Get(id); check(t, err); l.Release("test"); return id == "active" }
	ids, err := l.Prune(true)
	check(t, err)
	if !slices.Equal(ids, []string{"old"}) {
		t.Fatal(ids)
	}
	if _, err = l.Get("old"); err != nil {
		t.Fatal("dry run removed video")
	}
	ids, err = l.Prune(false)
	check(t, err)
	if !slices.Equal(ids, []string{"old"}) {
		t.Fatal(ids)
	}
	check(t, l.ReserveFor("new", 4))
	if !errors.Is(l.ReserveFor("second", 5), full) {
		t.Fatal("uncommitted space double allocated")
	}
	l.Release("new")
	for _, id := range []string{"active", "pinned"} {
		if !errors.Is(l.Remove(id, false), conflict) {
			t.Fatal("deleted protected file")
		}
	}
	c.Settings, err = settings.New(map[string]any{"cache": map[string]any{"mode": "temporary"}})
	check(t, err)
	l, err = New(l.db, c)
	check(t, err)
	if _, err = l.Begin(video("x")); !errors.Is(err, disabled) {
		t.Fatal(err)
	}
	if !errors.Is(l.Pin("active", true), disabled) {
		t.Fatal("temporary pin")
	}
}
func TestCacheSegmentReservations(t *testing.T) {
	l, c := fixture(t)
	var err error
	c.Settings, err = settings.New(map[string]any{"cache": map[string]any{"min_free_space": "0", "max_size": "16B"}})
	check(t, err)
	l, err = New(l.db, c)
	check(t, err)
	v := video("result")
	v.Pinned = true
	path := stage(t, l, v)
	check(t, l.ReserveFor(v.ID, 4))
	check(t, l.ReserveFor("segments", 8))
	check(t, l.Publish(v.ID, path, 4))
	l.ReleaseBytes("segments", 3)
	check(t, l.ReserveFor("audio", 7))
	if !errors.Is(l.Reserve(1), full) {
		t.Fatal("publication or retry released live segments")
	}
	l.ReleaseBytes("segments", 5)
	check(t, l.Reserve(5))
	if !errors.Is(l.Reserve(6), full) {
		t.Fatal("other owner lost its charge")
	}
	l.Release("audio")
	check(t, l.Reserve(12))
	if !errors.Is(l.Reserve(13), full) {
		t.Fatal("ready bytes lost")
	}
}
func TestCacheTTL(t *testing.T) {
	l, _ := fixture(t)
	for _, id := range []string{"primary", "secondary", "partial"} {
		v := video(id)
		v.Primary = id == "primary"
		path := stage(t, l, v)
		if id != "partial" {
			check(t, l.Publish(id, path, 4))
		}
	}
	_, err := l.db.Exec(`UPDATE variants SET last_access=unixepoch()-8*86400`)
	check(t, err)
	ids, err := l.Prune(false)
	check(t, err)
	if !slices.Equal(ids, []string{"partial", "secondary"}) {
		t.Fatal(ids)
	}
}
func TestCacheGeneration(t *testing.T) {
	l, c := fixture(t)
	_, err := l.db.Exec(`INSERT INTO server_cookie_profiles(name,id,fingerprint,generation) VALUES('test','p',x'00',1)`)
	check(t, err)
	v := video("profile")
	v.Scope = "server:p:1"
	v.Profile = "p"
	v.Generation = 1
	v.Pinned = true
	path := stage(t, l, v)
	check(t, os.WriteFile(l.Thumbnail(v.ID), []byte("preview"), 0600))
	for _, scope := range []string{"public", "private", "server:q:1", "server:p:01", "server:p:2"} {
		bad := v
		bad.Scope = scope
		if _, err := l.Begin(bad); !errors.Is(err, missing) {
			t.Fatalf("accepted mismatched scope %q: %v", scope, err)
		}
	}
	private := video("private")
	private.Scope = "private"
	check(t, l.Publish(private.ID, stage(t, l, private), 4))
	_, err = l.db.Exec(`UPDATE server_cookie_profiles SET generation=2`)
	check(t, err)
	if !errors.Is(l.Publish(v.ID, path, 4), missing) {
		t.Fatal("published stale generation")
	}
	l, err = New(l.db, c)
	check(t, err)
	if got, err := l.Get(private.ID); err != nil || got.State != "ready" || got.Scope != "private" {
		t.Fatal("lost unrelated private video", err)
	}
	if _, err = os.Stat(l.Dir(v.ID)); !os.IsNotExist(err) {
		t.Fatal("orphaned private media")
	}
	if _, err = l.Begin(v); !errors.Is(err, missing) {
		t.Fatal("restarted stale generation")
	}
}
func TestImportReference(t *testing.T) {
	l, c := fixture(t)
	name := "original.mp4"
	path := filepath.Join(c.Storage.ImportRoot, name)
	check(t, os.WriteFile(path, []byte("test"), 0600))
	v := video("linked")
	v.Imported = true
	v.External = true
	v.ExternalPath = name
	_, err := l.Begin(v)
	check(t, err)
	check(t, l.Publish(v.ID, "", 4))
	v, err = l.Get(v.ID)
	check(t, err)
	b, err := json.Marshal(v)
	check(t, err)
	if strings.Contains(string(b), name) || strings.Contains(string(b), "metadata") {
		t.Fatal("sensitive field in video")
	}
	dup := v
	dup.ID = "other"
	dup.Key = "new"
	if _, err = l.Begin(dup); !errors.Is(err, conflict) {
		t.Fatal("duplicate URL")
	}
	check(t, l.Remove(v.ID, false))
	if !regular(path, 4) {
		t.Fatal("reference removed source")
	}
	link := filepath.Join(c.Storage.ImportRoot, "symlink")
	if os.Symlink(path, link) == nil {
		v.ExternalPath = "symlink"
		if _, err = l.Begin(v); err == nil {
			t.Fatal("symlink accepted")
		}
	}
}

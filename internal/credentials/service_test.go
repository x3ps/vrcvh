package credentials

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"vrcvh/internal/config"
	"vrcvh/internal/store"
)

func credentialStore(t *testing.T) (*store.Store, config.Config) {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	var c config.Config
	c.Storage.KeyFile = filepath.Join(t.TempDir(), "secrets", "master.key")
	return db, c
}

func TestMasterKeyContinuity(t *testing.T) {
	db, c := credentialStore(t)
	s, err := New(db.DB, c)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := s.Seal([]byte("secret"), "first")
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := New(db.DB, c)
	if err != nil {
		t.Fatal(err)
	}
	if plain, err := reopened.Open(sealed, "first"); err != nil || string(plain) != "secret" {
		t.Fatal("could not reopen sealed data", err)
	}
	if _, err := reopened.Open(sealed, "second"); err == nil {
		t.Fatal("associated data was not authenticated")
	}
	path := c.Storage.KeyFile
	key, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	key[0] ^= 1
	if err := os.WriteFile(path, key, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(db.DB, c); !errors.Is(err, errKey) {
		t.Fatal("accepted different key", err)
	}
	if actual, err := os.ReadFile(path); err != nil || !bytes.Equal(actual, key) {
		t.Fatal("replaced mismatched key", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := New(db.DB, c); !errors.Is(err, errKey) {
		t.Fatal("accepted missing key", err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("recreated missing key", err)
	}
}

func TestMissingVerifier(t *testing.T) {
	for name, insert := range map[string]string{
		"profile": `INSERT INTO server_cookie_profiles(name,id,fingerprint,generation) VALUES('video','id',X'00',1)`,
		"video": `INSERT INTO videos(id,scope,profile,generation,identity,alias,source,title,extractor,video_id,channel_id,uploader,metadata,imported,external,external_path)
			VALUES('id','private','',0,'','','','','','','','',X'00',0,0,'')`,
		"job": `INSERT INTO jobs(id,scope,quality,pin,auto,state,digest,ciphertext) VALUES('id','public','default',0,0,'queued','digest',X'00')`,
	} {
		t.Run(name, func(t *testing.T) {
			db, c := credentialStore(t)
			if _, err := db.Exec(insert); err != nil {
				t.Fatal(err)
			}
			if _, err := New(db.DB, c); !errors.Is(err, errKey) {
				t.Fatal("accepted existing data without verifier", err)
			}
			if _, err := os.Lstat(c.Storage.KeyFile); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("created a replacement key", err)
			}
		})
	}
}

func TestProfileGenerations(t *testing.T) {
	db, c := credentialStore(t)
	path := filepath.Join(t.TempDir(), "cookies")
	c.Profiles = map[string]config.Profile{
		"file":    {Kind: "file", Service: "youtube", Source: path},
		"browser": {Kind: "browser", Service: "youtube", Source: "firefox"},
	}
	write := func(value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(header+"\n.youtube.com\tTRUE\t/\tTRUE\t0\tSID\t"+value+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	start := func() *Service {
		t.Helper()
		s, err := New(db.DB, c)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	write("first")
	s := start()
	first, err := s.Select("www.youtube.com", "file")
	if err != nil || first.Scope != "server:"+first.Profile+":1" || !s.Valid(first.Scope) {
		t.Fatal("invalid initial file selection", err)
	}
	browser, err := s.Select("youtu.be", "browser")
	if err != nil || browser.Browser != "firefox" || !s.Valid(browser.Scope) || browser.Scope == first.Scope {
		t.Fatal("invalid browser scope", err)
	}
	if other, err := s.Select("notyoutube.com", "file"); err != nil || other.Scope != "public" || other.Cookies != nil {
		t.Fatal("cookies applied to unrelated host", err)
	}
	if !s.Valid("public") || !s.Valid("private") {
		t.Fatal("rejected profile-free scope")
	}
	for _, scope := range []string{"", "private:owner", "personal:owner:" + first.Profile + ":1", "server:owner:" + first.Profile + ":1"} {
		if s.Valid(scope) {
			t.Errorf("accepted invalid scope %q", scope)
		}
	}
	for _, suffix := range []string{"", "+1", "01", "0", "-1", "1:2", "9223372036854775808"} {
		if s.Valid("server:" + first.Profile + ":" + suffix) {
			t.Errorf("accepted generation %q", suffix)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	s = start()
	if _, err := s.Select("youtube.com", "file"); err != errRequired || s.Valid(first.Scope) {
		t.Fatal("unavailable file did not fail closed", err)
	}
	write("first")
	if !s.Valid(first.Scope) {
		t.Fatal("lost generation during temporary read failure")
	}
	write("second")
	if s.Valid(first.Scope) {
		t.Fatal("file replacement did not invalidate ticket")
	}
	c.Profiles["browser"] = config.Profile{Kind: "browser", Service: "youtube", Source: "chrome"}
	s = start()
	// Restore the old bytes before selecting again: startup itself must have
	// advanced the generation rather than waiting for the first selection.
	write("first")
	if s.Valid(first.Scope) || s.Valid(browser.Scope) {
		t.Fatal("startup failed to invalidate stale scopes")
	}
	current, err := s.Select("youtube.com", "file")
	if err != nil || current.Generation != 3 || current.Profile != first.Profile || !s.Valid(current.Scope) {
		t.Fatal("generation was not advanced for both replacements", err)
	}
	delete(c.Profiles, "file")
	start()
	c.Profiles["file"] = config.Profile{Kind: "file", Service: "youtube", Source: path}
	s = start()
	readded, err := s.Select("youtube.com", "file")
	if err != nil || readded.Profile == first.Profile || s.Valid(current.Scope) {
		t.Fatal("removed profile regained old credentials", err)
	}
	if err := os.WriteFile(path, []byte(header+"\n.youtube.com\tTRUE\t/\tTRUE\t1\tSID\texpired\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Select("youtube.com", "file"); err != errRequired || s.Valid(readded.Scope) {
		t.Fatal("expired cookies did not fail closed", err)
	}
}

package protection

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"vrcvh/internal/api"
)

func sandbox(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "yt-dlp.exe")
	if err := os.WriteFile(path, []byte("original"), 0750); err != nil {
		t.Fatal(err)
	}
	return path
}

func expectUnavailable(t *testing.T, err error) {
	t.Helper()
	var e *api.Error
	if !errors.As(err, &e) || e.Code != "protection_unavailable" {
		t.Fatalf("expected protection_unavailable, got %v", err)
	}
}

func TestProtectionRejectsLinkedFiles(t *testing.T) {
	for _, tc := range []struct {
		name string
		link func(string, string) error
	}{{"symlink", os.Symlink}, {"hardlink", os.Link}} {
		t.Run(tc.name, func(t *testing.T) {
			path := sandbox(t)
			other := path + ".link"
			if err := tc.link(path, other); err != nil {
				t.Skipf("cannot create %s: %v", tc.name, err)
			}
			_, err := Set(other)
			expectUnavailable(t, err)
			if err := os.WriteFile(path, []byte("still writable"), 0600); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func exerciseProtection(t *testing.T, path string, state State) {
	t.Helper()
	cleanup := true
	t.Cleanup(func() {
		if cleanup {
			if err := Restore(path, state); err != nil {
				t.Error(err)
			}
		}
	})
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	var saved State
	if err := json.Unmarshal(data, &saved); err != nil || !Check(path, saved) {
		t.Fatalf("could not verify protection after journal round trip: %v", err)
	}
	if _, err := Set(path); err == nil {
		t.Fatal("took ownership of existing protection")
	}
	if err := Restore(path, State{}); err == nil || !Check(path, saved) {
		t.Fatal("unprotected with wrong journal state")
	}
	if err := os.WriteFile(path, []byte("changed"), 0600); err == nil {
		t.Fatal("protected file writable")
	}
	if err := os.Remove(path); err == nil {
		t.Fatal("protected file removable")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "original" {
		t.Fatalf("protected file not readable or modified: %v", err)
	}
	if err := Restore(path, saved); err != nil {
		t.Fatal(err)
	}
	cleanup = false
	if Check(path, saved) {
		t.Fatal("still protected after restore")
	}
}

func verifyWritable(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}

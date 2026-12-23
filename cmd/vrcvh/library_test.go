package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"vrcvh/internal/api"
)

func runLibraryCommand(t *testing.T, handler http.HandlerFunc, stdin string, args ...string) (string, error) {
	t.Helper()
	srv := httptest.NewServer(handler)
	defer srv.Close()
	t.Setenv("VRCVH_TOKEN", "cli-test-token")
	cmd := rootCommand()
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetArgs(append([]string{"--server", srv.URL, "--json"}, args...))
	err := cmd.ExecuteContext(t.Context())
	return output.String(), err
}

func TestImportMoveRequiresVerifiedCommit(t *testing.T) {
	const media = "binary\x00video payload"
	const source = "https://media.example/movie?secret=private-marker"
	for _, mode := range []string{"commit", "wrong-digest", "pending", "conflict", "replaced"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "upload.mp4")
			if err := os.WriteFile(path, []byte(media), 0600); err != nil {
				t.Fatal(err)
			}
			handler := func(w http.ResponseWriter, r *http.Request) {
				data, err := io.ReadAll(r.Body)
				if err != nil || string(data) != media || r.Header.Get("X-Content-SHA256") != api.Digest(media) {
					t.Error("move did not upload the complete, checksummed file")
				}
				if r.Header.Get("X-Source-URL") != source || strings.Contains(r.RequestURI, "private-marker") || r.URL.Query().Has("path") {
					t.Error("invalid import metadata boundary")
				}
				status, digest := 201, api.Digest(media)
				switch mode {
				case "wrong-digest":
					digest = api.Digest("other")
				case "pending":
					status = 202
				case "conflict":
					api.Fail(w, api.Err(409, "conflict", "duplicate"))
					return
				case "replaced":
					if err := os.Rename(path, path+".old"); err != nil {
						t.Error(err)
					}
					if err := os.WriteFile(path, []byte("replacement"), 0600); err != nil {
						t.Error(err)
					}
				}
				api.JSON(w, status, map[string]any{"video": map[string]string{"id": "committed", "state": "ready"}, "sha256": digest})
			}
			out, err := runLibraryCommand(t, handler, "", "import", path, "--mode", "move", "--url", source)
			if strings.Contains(out, "private-marker") {
				t.Fatal("source leaked")
			}
			data, readErr := os.ReadFile(path)
			if mode == "commit" {
				if err != nil || !errors.Is(readErr, os.ErrNotExist) || !strings.Contains(out, api.Digest(media)) {
					t.Fatalf("verified move failed: %v, %v", err, readErr)
				}
				return
			}
			want := media
			if mode == "replaced" {
				want = "replacement"
			}
			if err == nil || readErr != nil || string(data) != want {
				t.Fatalf("unsafe move: err=%v read=%v", err, readErr)
			}
		})
	}
}

func TestExportAtomicPublication(t *testing.T) {
	for _, mode := range []string{"complete", "truncated", "race"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "download.mp4")
			handler := func(w http.ResponseWriter, r *http.Request) {
				if mode == "truncated" {
					w.Header().Set("Content-Length", "999")
				}
				if mode == "race" {
					if err := os.WriteFile(path, []byte("existing"), 0600); err != nil {
						t.Error(err)
					}
				}
				io.WriteString(w, "content")
			}
			_, err := runLibraryCommand(t, handler, "", "export", "abc", "--output", path)
			if (mode == "complete") != (err == nil) {
				t.Fatalf("unexpected export result %v", err)
			}
			files, readErr := os.ReadDir(dir)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if mode == "truncated" {
				if len(files) != 0 {
					t.Fatal("incomplete export left files")
				}
				return
			}
			want := "content"
			if mode == "race" {
				want = "existing"
			}
			data, readErr := os.ReadFile(path)
			if readErr != nil || string(data) != want || len(files) != 1 {
				t.Fatalf("bad export publication %v %q", readErr, data)
			}
		})
	}
}

func TestJobsFileContinuesAfterDeniedURL(t *testing.T) {
	handler := func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			URL      string `json:"url"`
			Playlist bool   `json:"playlist"`
			DryRun   bool   `json:"dry_run"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
			return
		}
		if in.Playlist || !in.DryRun {
			t.Error("list parameter enabled expansion or changed dry-run")
		}
		if strings.Contains(in.URL, "blocked") {
			api.Fail(w, api.Err(403, "denied", "blocked by policy"))
			return
		}
		api.JSON(w, 200, map[string]string{"id": api.Digest(in.URL)})
	}
	const good = "https://example.org/watch?list=private-marker"
	out, err := runLibraryCommand(t, handler, "# comment\nhttps://blocked.example/\n\n"+good+"\n", "add", "--file", "-", "--dry-run")
	var batch []struct {
		ID    string     `json:"id"`
		Error *api.Error `json:"error"`
	}
	if err == nil || json.Unmarshal([]byte(out), &batch) != nil || len(batch) != 2 || batch[0].Error == nil || batch[0].Error.Code != "denied" || batch[1].ID != api.Digest(good) || strings.Contains(out, "private-marker") {
		t.Fatal("partial failure lost, leaked a URL, or failed to continue")
	}
}

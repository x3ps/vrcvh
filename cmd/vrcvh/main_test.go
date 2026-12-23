package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"vrcvh/internal/config"
	"vrcvh/internal/server"
)

func runCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	cmd := rootCommand()
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(ctx)
	return output.String(), err
}

func TestInitConfig(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("VRCVH_TOKEN", "")
	path := filepath.Join("private", "config.toml")
	out, err := runCLI(t, "init", "--config", path)
	if err != nil || strings.TrimSpace(out) != path {
		t.Fatalf("init: %q, %v", out, err)
	}
	if runtime.GOOS != "windows" {
		for name, mode := range map[string]os.FileMode{path: 0600, filepath.Dir(path): 0700} {
			if fi, err := os.Stat(name); err != nil || fi.Mode().Perm() != mode {
				t.Fatalf("expected private %s: %v, %v", name, fi, err)
			}
		}
	}
	data, err := os.ReadFile(path)
	if err != nil || !bytes.Contains(data, []byte("VRCVH_TOKEN")) || !bytes.Contains(data, []byte("#")) {
		t.Fatalf("missing configuration instructions: %v", err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.ValidateConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(filepath.Dir(path)); err != nil || len(entries) != 1 {
		t.Fatalf("init must not create data or secrets: %v, %v", entries, err)
	}
	const existing = "# operator configuration"
	if err := os.WriteFile(path, []byte(existing), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := runCLI(t, "init", "--config", path); err == nil {
		t.Fatal("replaced existing configuration")
	}
	if err := os.Symlink(path, "config.toml"); err != nil {
		if runtime.GOOS != "windows" {
			t.Fatal(err)
		}
	} else if _, err := runCLI(t, "init"); err == nil {
		t.Fatal("accepted symlink")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != existing {
		t.Fatal("changed existing configuration")
	}
}

func TestServerStartupRequirements(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("VRCVH_TOKEN", strings.Repeat("a", 32))
	for _, action := range []string{"serve", "doctor"} {
		if _, err := runCLI(t, action); err == nil || !strings.Contains(err.Error(), "run vrcvh init") {
			t.Fatalf("%s without config: %v", action, err)
		}
	}
	if _, err := runCLI(t, "init"); err != nil {
		t.Fatal(err)
	}
	// Keep the address occupied: a premature bind would fail for the wrong reason.
	reserved := httptest.NewUnstartedServer(nil)
	defer reserved.Listener.Close()
	cfg := fmt.Sprintf("[server]\nlisten = %q\n", reserved.Listener.Addr().String())
	if err := os.WriteFile("config.toml", []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"", "short-marker", strings.Repeat("s", 31), strings.Repeat("x", 513), strings.Repeat("a", 32) + " b", strings.Repeat("a", 32) + "\n", strings.Repeat("a", 32) + "=b"} {
		t.Setenv("VRCVH_TOKEN", token)
		for _, action := range []string{"serve", "doctor"} {
			out, err := runCLI(t, action)
			if err == nil || err.Error() != "missing or invalid VRCVH_TOKEN" || out != "" {
				t.Fatalf("%s did not reject invalid token privately before startup (length %d)", action, len(token))
			}
		}
	}
	if err := os.Unsetenv("VRCVH_TOKEN"); err != nil {
		t.Fatal(err)
	}
	if _, err := runCLI(t, "serve"); err == nil || err.Error() != "missing or invalid VRCVH_TOKEN" {
		t.Fatal("accepted absent token")
	}
	if entries, err := os.ReadDir("."); err != nil || len(entries) != 1 {
		t.Fatalf("startup created files before validating credentials: %v, %v", entries, err)
	}
	for _, token := range []string{strings.Repeat("A", 32), strings.Repeat("a", 500) + "09Z._~+/-==="} {
		if err := server.ValidateToken(token); err != nil {
			t.Fatalf("valid %d-byte token rejected: %v", len(token), err)
		}
	}
}

func TestClientDestination(t *testing.T) {
	t.Chdir(t.TempDir())
	localToken := strings.Repeat("a", 32)
	namedToken := strings.Repeat("b", 32)
	t.Setenv("VRCVH_TOKEN", localToken)
	t.Setenv("OFFICE_TOKEN", namedToken)
	backend := func(name, token string) string {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/status" || r.Header.Get("Authorization") != "Bearer "+token {
				t.Error("wrong API path or credentials")
			}
			fmt.Fprintf(w, `{"name":%q}`, name)
		}))
		t.Cleanup(s.Close)
		return s.URL
	}
	local := backend("local", localToken)
	named := backend("office", namedToken)
	writeConfig := func(listen string) {
		cfg := fmt.Sprintf(`[server]
listen = %q
public_url = "https://video.example.org"
trusted_proxies = ["127.0.0.1/32"]
[servers.office]
url = %q
token_env = "OFFICE_TOKEN"
`, listen, named)
		if err := os.WriteFile("config.toml", []byte(cfg), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeConfig(strings.TrimPrefix(local, "http://"))
	if out, err := runCLI(t, "status"); err != nil || !strings.Contains(out, `"local"`) {
		t.Fatalf("default destination was not the local listener: %v", err)
	}
	writeConfig("0.0.0.0:17654")
	if _, err := runCLI(t, "status"); err == nil || !strings.Contains(err.Error(), "--server") {
		t.Fatalf("non-loopback bind must require --server: %v", err)
	}
	if out, err := runCLI(t, "status", "--server", "office"); err != nil || !strings.Contains(out, `"office"`) {
		t.Fatalf("failed to use named backend: %v", err)
	}
	t.Setenv("OFFICE_TOKEN", "")
	if _, err := runCLI(t, "status", "--server", "office"); err == nil || !strings.Contains(err.Error(), "OFFICE_TOKEN") {
		t.Fatal("did not reject missing named client credential")
	}
	t.Setenv("VRCVH_TOKEN", "")
	if _, err := runCLI(t, "status", "--server", local); err == nil || !strings.Contains(err.Error(), "VRCVH_TOKEN") {
		t.Fatal("did not reject missing default client credential")
	}
}

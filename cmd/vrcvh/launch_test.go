package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"vrcvh/internal/api"
	"vrcvh/internal/config"
	"vrcvh/internal/credentials"
	"vrcvh/internal/server"
)

const launchSecret = "marker-0123456789abcdef0123456789abcdef=="

func writeLaunchToken(t *testing.T, path, value string) {
	t.Helper()
	f, err := credentials.CreatePrivate(path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString("VRCVH_TOKEN=" + value + "\n")
	if closeErr := f.Close(); err != nil || closeErr != nil {
		t.Fatal("cannot write test token")
	}
}

const (
	tokenWarning  = "warning: token unavailable or invalid; launching without VRCVH_TOKEN\n"
	configWarning = "warning: invalid or unreadable configuration; launching without VRCVH_TOKEN\n"
	localWarning  = "warning: local server unavailable or unverified; launching without VRCVH_TOKEN\n"
	reuseWarning  = "warning: reusing running VRCVH; its configuration applies and it will not be stopped\n"
)

func launchFixture(t *testing.T) {
	t.Helper()
	t.Chdir(t.TempDir())
	t.Setenv("VRCVH_TOKEN", "")
	if err := os.Unsetenv("VRCVH_TOKEN"); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		t.Setenv("vRcVh_ToKeN", "unexpected-marker")
	}
	t.Setenv("SteamAppId", "launch-test")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
}

var launchTail = []string{"path with spaces", "--", "--no-vr", "--help", "--config", "雪", "", "$HOME;argv-marker"}

func launchChildArgs(t *testing.T, marker, token, addr, syncAddr, action string) []string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return append([]string{exe, "-test.run=^TestLaunchChild$", "--", marker, cwd,
		fmt.Sprintf("%x", sha256.Sum256([]byte(token))), addr, syncAddr, action}, launchTail...)
}

func TestLaunchChild(t *testing.T) {
	if len(os.Args) < 3 || os.Args[1] != "-test.run=^TestLaunchChild$" || os.Args[2] != "--" {
		return
	}
	args := os.Args[3:]
	if len(args) < 6 || !slices.Equal(args[6:], launchTail) {
		t.Fatal("game argv changed")
	}
	f, err := os.OpenFile(args[0], os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal("cannot record launch")
	}
	_, err = f.WriteString("x")
	if f.Close() != nil || err != nil {
		t.Fatal("cannot save launch count")
	}
	if cwd, err := os.Getwd(); err != nil || cwd != args[1] || os.Getenv("SteamAppId") != "launch-test" {
		t.Fatal("changed game directory or Steam environment")
	}
	token := os.Getenv("VRCVH_TOKEN")
	if fmt.Sprintf("%x", sha256.Sum256([]byte(token))) != args[2] {
		t.Fatal("unexpected game credential")
	}
	count := 0
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if strings.EqualFold(name, "VRCVH_TOKEN") {
			count++
		}
	}
	if token == "" && count != 0 || token != "" && count != 1 {
		t.Fatal("unexpected token variable count")
	}
	if args[3] != "" {
		assertLaunchReady(t, args[3], token)
	}
	if args[4] != "" {
		conn, err := net.DialTimeout("tcp", args[4], time.Second)
		if err != nil {
			t.Fatal("synchronization failed")
		}
		defer conn.Close()
		if _, err := io.Copy(io.Discard, conn); err != nil {
			t.Fatal("synchronization interrupted")
		}
	}
	if args[5] == "exit37" {
		os.Exit(37)
	}
}

func assertLaunchReady(t *testing.T, addr, token string) {
	t.Helper()
	client, err := api.New("http://"+addr, token, time.Second)
	if err != nil {
		t.Fatal("invalid game endpoint")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	var status struct{ Ready bool }
	if err := client.Do(ctx, "GET", "/status", nil, &status); err != nil || !status.Ready {
		t.Fatal("authenticated status not ready")
	}
}

func checkLaunch(t *testing.T, token, addr, warning string, flags ...string) {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "game started")
	args := append([]string{"launch"}, flags...)
	args = append(args, "--")
	args = append(args, launchChildArgs(t, marker, token, addr, "", "")...)
	parent, set := os.LookupEnv("VRCVH_TOKEN")
	out, err := runCLI(t, args...)
	if err != nil || out != warning {
		t.Fatalf("unexpected launcher diagnostic or exit (exit: %v)", err)
	}
	if got, ok := os.LookupEnv("VRCVH_TOKEN"); ok != set || got != parent {
		t.Fatal("changed parent credential")
	}
	if got, err := os.ReadFile(marker); err != nil || string(got) != "x" {
		t.Fatal("game not started exactly once")
	}
}

func TestLaunchToken(t *testing.T) {
	launchFixture(t)
	writeLaunchToken(t, "token.env", launchSecret)
	checkLaunch(t, launchSecret, "", "", "--client-only", "--env-file", "token.env")
	checkLaunch(t, "", "", tokenWarning, "--client-only")
	if err := os.WriteFile("config.toml", []byte("broken ["), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VRCVH_TOKEN", "env-"+launchSecret)
	checkLaunch(t, launchSecret, "", "", "--client-only", "--env-file", "token.env")
	checkLaunch(t, "", "", tokenWarning, "--client-only", "--env-file", "missing-marker.env")
	for _, n := range []int{32, 512} {
		value := strings.Repeat("a", n)
		t.Setenv("VRCVH_TOKEN", value)
		checkLaunch(t, value, "", "", "--client-only")
	}
	for _, value := range []string{"", strings.Repeat("a", 31), strings.Repeat("a", 513), " " + launchSecret, `"` + launchSecret + `"`} {
		t.Setenv("VRCVH_TOKEN", value)
		checkLaunch(t, "", "", tokenWarning, "--client-only")
	}
}

func launchListener(t *testing.T) *net.TCPListener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return l.(*net.TCPListener)
}

func launchConfig(t *testing.T, addr string) string {
	t.Helper()
	if addr == "" {
		l := launchListener(t)
		addr = l.Addr().String()
		l.Close()
	}
	dir := filepath.Join(t.TempDir(), "private marker")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "server.toml")
	if err := os.WriteFile(path, []byte("[server]\nlisten='"+addr+"'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	writeLaunchToken(t, filepath.Join(dir, "token.env"), launchSecret)
	return path
}

func loadLaunchConfig(t *testing.T, path string) config.Config {
	t.Helper()
	c, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func assertLaunchReleased(t *testing.T, c config.Config) {
	t.Helper()
	l, err := net.Listen("tcp", c.Server.Listen)
	if err != nil {
		t.Fatal("listener not released", err)
	}
	defer l.Close()
	if _, err := os.Stat(filepath.Join(c.Storage.Data, "media.db")); err != nil {
		t.Fatal("server never initialized")
	}
	s, err := server.New(c, launchSecret)
	if err != nil {
		t.Fatal("storage not released", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestLaunchLocal(t *testing.T) {
	launchFixture(t)
	path := launchConfig(t, "")
	c := loadLaunchConfig(t, path)
	writeLaunchToken(t, "token.env", "wrong-"+launchSecret)
	checkLaunch(t, launchSecret, c.Server.Listen, "", "--config", path)
	assertLaunchReleased(t, c)
	t.Setenv("VRCVH_TOKEN", "env-"+launchSecret)
	checkLaunch(t, "env-"+launchSecret, c.Server.Listen, "", "--config", path)
	checkLaunch(t, "wrong-"+launchSecret, c.Server.Listen, "", "--config", path, "--env-file", "token.env")
	t.Setenv("VRCVH_TOKEN", "")
	checkLaunch(t, "", "", tokenWarning, "--config", path)
}

func TestLaunchExitAndStartFailure(t *testing.T) {
	launchFixture(t)
	path := launchConfig(t, "")
	c := loadLaunchConfig(t, path)
	args := []string{"launch", "--config", path, "--"}
	out, err := runCLI(t, append(args, launchChildArgs(t, "started", launchSecret, c.Server.Listen, "", "exit37")...)...)
	if err != gameExit(37) || out != "" {
		t.Fatal("lost game exit status", err)
	}
	assertLaunchReleased(t, c)
	path = launchConfig(t, "")
	c = loadLaunchConfig(t, path)
	out, err = runCLI(t, "launch", "--config", path, "--", filepath.Join(t.TempDir(), "missing-marker"), "argv-marker")
	if err == nil || err.Error() != "cannot start game command" || out != "" {
		t.Fatal("unexpected start diagnostic")
	}
	assertLaunchReleased(t, c)
}

func TestLaunchReuseAndFallback(t *testing.T) {
	launchFixture(t)
	path := launchConfig(t, "")
	c := loadLaunchConfig(t, path)
	stop, err := server.StartLocal(t.Context(), c, launchSecret)
	if err != nil || stop == nil {
		t.Fatal("cannot start fixture server", err)
	}
	defer stop()
	other := launchConfig(t, c.Server.Listen)
	checkLaunch(t, launchSecret, c.Server.Listen, reuseWarning, "--config", other)
	t.Setenv("VRCVH_TOKEN", "wrong-"+launchSecret)
	checkLaunch(t, "", "", localWarning, "--config", other)
	assertLaunchReady(t, c.Server.Listen, launchSecret)
	unused := loadLaunchConfig(t, other)
	for _, p := range []string{unused.Storage.Data, unused.Storage.KeyFile} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatal("created unrelated storage")
		}
	}
	t.Setenv("VRCVH_TOKEN", launchSecret)
	checkLaunch(t, "", "", configWarning, "--config", "missing-marker.toml")
	if err := os.WriteFile("invalid-marker.toml", []byte("bad="+launchSecret), 0600); err != nil {
		t.Fatal(err)
	}
	checkLaunch(t, "", "", configWarning, "--config", "invalid-marker.toml")
	for _, unavailable := range []bool{false, true} {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if unavailable {
				panic(http.ErrAbortHandler)
			}
			io.WriteString(w, "ready\n")
		}))
		defer ts.Close()
		checkLaunch(t, "", "", localWarning, "--config", launchConfig(t, ts.Listener.Addr().String()))
	}
	l := launchListener(t)
	conflict := l.Addr().String()
	l.Close()
	if err := os.WriteFile(path, []byte("[server]\nlisten='"+conflict+"'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	checkLaunch(t, "", "", localWarning, "--config", path)
	assertLaunchReady(t, c.Server.Listen, launchSecret)
}

func TestLaunchOverlapAndCancel(t *testing.T) {
	for _, action := range []string{"overlap", "cancel"} {
		t.Run(action, func(t *testing.T) {
			launchFixture(t)
			path := launchConfig(t, "")
			c := loadLaunchConfig(t, path)
			l := launchListener(t)
			defer l.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := rootCommand()
			var diagnostics bytes.Buffer
			cmd.SetErr(&diagnostics)
			cmd.SetArgs(append([]string{"launch", "--config", path, "--"},
				launchChildArgs(t, "started", launchSecret, c.Server.Listen, l.Addr().String(), "")...))
			done := make(chan error, 1)
			go func() { done <- cmd.ExecuteContext(ctx) }()
			defer func() {
				cancel()
				if done != nil {
					<-done
				}
			}()
			l.SetDeadline(time.Now().Add(5 * time.Second))
			conn, err := l.Accept()
			if err != nil {
				t.Fatal("game did not signal readiness", err)
			}
			defer conn.Close()
			var want error
			if action == "cancel" {
				cancel()
				want = context.Canceled
			} else {
				checkLaunch(t, launchSecret, c.Server.Listen, reuseWarning, "--config", path)
				assertLaunchReady(t, c.Server.Listen, launchSecret)
				conn.Close()
			}
			err = <-done
			done = nil
			if err != want || diagnostics.Len() != 0 {
				t.Fatal("unexpected owner exit", err)
			}
			assertLaunchReleased(t, c)
		})
	}
}

func TestLaunchCommandPath(t *testing.T) {
	launchFixture(t)
	t.Setenv("VRCVH_TOKEN", launchSecret)
	args := launchChildArgs(t, "started", launchSecret, "", "", "")
	path := filepath.Join(t.TempDir(), "game command.exe")
	if err := os.Symlink(args[0], path); err != nil {
		t.Skip(err)
	}
	args[0] = path
	if out, err := runCLI(t, append([]string{"launch", "--client-only", "--"}, args...)...); err != nil || out != "" {
		t.Fatal("cannot start game with spaces in executable path", err)
	}
	t.Setenv("PATH", ".")
	if err := os.Symlink(path, "game.exe"); err != nil {
		t.Fatal(err)
	}
	args[0] = "game.exe"
	if _, err := runCLI(t, append([]string{"launch", "--client-only", "--"}, args...)...); err == nil || err.Error() != "cannot start game command" {
		t.Fatal("allowed implicit current-directory executable")
	}
}

func TestLaunchSyntax(t *testing.T) {
	launchFixture(t)
	game := launchChildArgs(t, "started", "", "", "", "")
	for _, flags := range [][]string{
		{"--client-only"}, {"--client-only", "extra", "--"}, {"--"}, {"--client-only", "--config", "foo", "--"},
		{"--config=", "--"}, {"--client-only", "--env-file=", "--"}, {"--client-only", "--server=", "--"},
		{"--config", "foo", "--server", "marker", "--"}, {"--client-only", "--", ""},
	} {
		args := append([]string{"launch"}, flags...)
		out, err := runCLI(t, append(args, game...)...)
		if out != "" || err == nil || err.Error() != "expected "+launchUsage {
			t.Fatal("invalid syntax was not rejected cleanly", flags, err)
		}
	}
	if _, err := runCLI(t, "launch", "--client-only", "--"); err == nil || err.Error() != "expected "+launchUsage {
		t.Fatal("accepted missing command")
	}
	cmd := rootCommand()
	cmd.SetArgs(append([]string{"launch", "--client-only", "--"}, game...))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := cmd.ExecuteContext(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal("ignored prior cancellation")
	}
	if _, err := os.Stat("started"); !os.IsNotExist(err) {
		t.Fatal("started game with invalid syntax or cancelled context")
	}
}

func TestLaunchJSONWarning(t *testing.T) {
	launchFixture(t)
	t.Setenv("VRCVH_TOKEN", "bad-marker")
	cmd := rootCommand()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(append([]string{"--json", "launch", "--client-only", "--"}, launchChildArgs(t, "started", "", "", "", "")...))
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := cmd.ExecuteContext(ctx); err != nil || stdout.Len() != 0 ||
		stderr.String() != "{\"warning\":\"token unavailable or invalid; launching without VRCVH_TOKEN\"}\n" {
		t.Fatal("unexpected JSON warning or game failure")
	}
}

package credentials

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestReadTokenEnv(t *testing.T) {
	const prefix = "VRCVH_TOKEN="
	token := "marker" + strings.Repeat("x", 504) + "=="
	path := filepath.Join(t.TempDir(), "token.env")
	reject := func(path string) {
		t.Helper()
		if got, err := ReadTokenEnv(path); got != "" || err == nil || err.Error() != "token file missing, insecure or invalid" {
			t.Fatal("accepted invalid token file or returned unsafe diagnostic")
		}
	}
	reject(path)
	reject(filepath.Dir(path))
	f, err := CreatePrivate(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	write := func(input string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(input), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, end := range []string{"", "\n", "\r\n"} {
		write(prefix + token + end)
		if got, err := ReadTokenEnv(path); err != nil || got != token {
			t.Fatalf("private token with %q ending: %v", end, err)
		}
	}
	link := path + ".link"
	if err := os.Symlink(path, link); err == nil {
		reject(link)
	} else if runtime.GOOS != "windows" {
		t.Fatal(err)
	}
	for _, input := range []string{
		"", prefix, "OTHER=marker", "export " + prefix + "marker", "\ufeff" + prefix + "marker",
		prefix + "marker\nOTHER=x", prefix + "marker\n\n", prefix + "marker\x00", prefix + "marker\r",
		prefix + " marker", prefix + "marker ", prefix + "'marker'", prefix + `"marker"`, prefix + "marker#comment",
		prefix + prefix + "marker", prefix + token + "=", prefix + token + "=\r\n",
	} {
		write(input)
		reject(path)
	}
	if runtime.GOOS != "windows" {
		write(prefix + token)
		if err := os.Chmod(path, 0400); err != nil {
			t.Fatal(err)
		}
		if got, err := ReadTokenEnv(path); err != nil || got != token {
			t.Fatal("rejected owner read-only token")
		}
		if err := os.Chmod(path, 0640); err != nil {
			t.Fatal(err)
		}
		reject(path)
	}
}

func TestReadProxySecret(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxy")
	reject := func(path string) {
		t.Helper()
		if secret, err := ReadProxySecret(path); secret != "" || err == nil || strings.Contains(err.Error(), "marker") {
			t.Fatal("accepted invalid secret or exposed its contents")
		}
	}
	reject(path)
	reject(filepath.Dir(path))
	f, err := CreatePrivate(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	write := func(input string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(input), 0600); err != nil {
			t.Fatal(err)
		}
	}
	max := "u:" + strings.Repeat("p", 4094)
	for input, want := range map[string]string{
		"user:pass:word\r\n": "user:pass:word", "user: pass \n": "user: pass ", "user:": "user:", max + "\r\n": max,
	} {
		write(input)
		if got, err := ReadProxySecret(path); err != nil || got != want {
			t.Errorf("unexpected result for %d bytes: %v", len(input), err)
		}
	}
	for _, input := range []string{"", "marker", ":marker", "u:marker\r", "u:marker\n\n", "u:marker\nsecond", "u:marker\rpass", "u:marker\x00", max + "x", max + "\r\nx"} {
		write(input)
		reject(path)
	}
	if runtime.GOOS != "windows" {
		write("u:marker")
		if err := os.Chmod(path, 0640); err != nil {
			t.Fatal(err)
		}
		reject(path)
	}
}

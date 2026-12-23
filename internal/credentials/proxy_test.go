package credentials

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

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

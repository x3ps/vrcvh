package integration_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"vrcvh/internal/config"
	"vrcvh/internal/server"
)

func TestConfigTypedTables(t *testing.T) {
	c := testConfig(t, `
[cache]
max_size = "2GiB"
complete_percent = 93
[history]
enabled = false
retention = "7d"
[bandwidth]
upload = "1.5Mbps"
sources = { youtube = "4Mbps" }
proxies = { office = "unlimited" }
[proxies.office]
type = "https"
address = "proxy.example.org:443"
[quality]
default = "custom"
[quality.profiles.custom]
min_height = 360
target_height = 720
max_height = 1080
max_fps = 29.97
max_bitrate = "5Mbps"
video_codecs = ["h264"]
audio_codecs = ["aac"]
cached_higher = "accept"
cached_lower = "upgrade"
`)
	if err := server.ValidateConfig(c); err != nil {
		t.Fatal(err)
	}
	v := c.Settings
	if v.Int("cache.max_size") != 2<<30 || v.Int("cache.complete_percent") != 93 || v.Bool("history.enabled") || v.Duration("history.retention") != 7*24*time.Hour || v.Int("bandwidth.upload") != 187500 {
		t.Fatal("wrong TOML types or units")
	}
	if v.Get("bandwidth.sources") != `{"youtube":"4Mbps"}` || v.Get("bandwidth.proxies") != `{"office":"unlimited"}` {
		t.Fatal("incorrect rate tables")
	}
	var profiles map[string]json.RawMessage
	if json.Unmarshal([]byte(v.Get("quality.profiles")), &profiles) != nil || len(profiles) != 1 || profiles["custom"] == nil {
		t.Fatal("explicit quality profiles must replace defaults")
	}
}

func TestConfigRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	write := func(mode string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(`[cache]
mode = "`+mode+`"
min_free_space = "0B"`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(s *server.Server, mode string, code int) {
		t.Helper()
		w := callAPI(t, s, testToken, "GET", "/status", nil, 200)
		var status struct{ Mode string }
		if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil || status.Mode != mode {
			t.Fatalf("expected %s mode, got %q: %v", mode, status.Mode, err)
		}
		callAPI(t, s, testToken, "POST", "/jobs", map[string]any{"url": "https://video.example.org/item.mp4", "dry_run": true}, code)
	}
	write("temporary")
	run := func(mode string) {
		t.Helper()
		c, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		s, err := server.New(c, testToken)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if mode == "temporary" {
			check(s, mode, 409)
			write("persistent")
			check(s, mode, 409)
		} else {
			check(s, mode, 200)
		}
	}
	run("temporary")
	run("persistent")
}

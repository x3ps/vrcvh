package integration_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"vrcvh/internal/config"
)

func TestConfigSystemPrecedence(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "system.toml")
	if err := os.WriteFile(path, []byte(`
[server]
listen="127.0.0.1:8000"
[storage]
data="app/db"
[tools]
ffmpeg="tools/ffmpeg"
[profiles.private]
kind="file"
service="youtube"
source="private/youtube.txt"
[servers.remote]
url="https://media.example/"
token_env="VRCVH_FRIEND"
`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VRCVH_SERVER__LISTEN", "127.0.0.1:8001")
	t.Setenv("VRCVH_STORAGE__TEMP", "app/work")
	t.Setenv("VRCVH_SERVER__TRUSTED_PROXIES", `["::1", "192.0.2.0/24"]`)
	t.Setenv("VRCVH_CACHE__MODE", "temporary")
	c, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Server.PublicURL != "http://127.0.0.1:8000" || len(c.Server.TrustedProxies) != 0 || c.Settings.Get("cache.mode") != "persistent" {
		t.Fatal("environment overrode TOML or defaults")
	}
	for want, got := range map[string]string{"app/db": c.Storage.Data, "temp": c.Storage.Temp, "cache": c.Storage.Cache, "app/secrets/master.key": c.Storage.KeyFile, "private/youtube.txt": c.Profiles["private"].Source, "tools/ffmpeg": c.Tools.FFmpeg} {
		if got != filepath.Join(dir, want) {
			t.Errorf("%s not relative to TOML", want)
		}
	}
	b := c.Servers["remote"]
	if b.URL != "https://media.example" || b.TokenEnv != "VRCVH_FRIEND" {
		t.Fatal("incorrect remote client configuration")
	}
}

func TestConfigSystemInvalid(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if _, err := config.Load(path); err == nil || !strings.Contains(err.Error(), "run vrcvh init") {
		t.Fatal("missing explicit config needs an init hint")
	}
	for _, bad := range []string{
		`server.listen="0.0.0.0:80"`, `server.public_url="http://public.example"`, `server.public_url="https://name:secret42@example.org"`,
		`server.public_url="https://example.org:65536"`, `server.public_url="https://media.example/path"`, `server.trusted_proxies=["bad"]`,
		`storage.temp="cache/sessions"`, `storage.key_file="data/master.key"`, `storage.import_root="."`,
		`profiles.foo.unrecognized="secret42"`, `servers.bad.url="http://elsewhere.test"`, `webui.enabld=true`, `webui.enabled="secret42"`,
		`[webui]`, `server.token="secret42"`, `settings.history.enabled=false`,
		`cache.unknown="secret42"`, `cache.policy="secret42"`, `cache.max_size=-1`, `cache.max_size="-1MiB"`,
		`history.enabled="false"`, `history.enabled=1`, `history.retention=7`, `history.allow_user_disable=true`,
		`download.concurrent=0`, `download.concurrent=1025`, `download.concurrent="3"`, `download.concurrent=3.0`,
		"download.concurrent=1\ndownload.concurrent=2", `bandwidth.user="1Mbps"`, `bandwidth.upload=1234`,
		`bandwidth.sources="{}"`, `bandwidth.sources.foo=1234`, `bandwidth.proxies.foo="secret42"`,
		`quality.default="secret42"`, `quality.profiles="{}"`, `quality.profiles.custom={}`, `quality.profiles.default="{}"`,
		`proxies="{}"`, `proxies.office="{}"`, `proxies.office.secret_file=""`, `proxies.office.secret_file=42`,
		`proxies.office.secret_file="secret42\n/../file"`, `rules="[]"`, `rules=["secret42"]`,
	} {
		if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := config.Load(path); err == nil || strings.Contains(err.Error(), "secret42") {
			t.Errorf("unsafe result for %q", bad)
		}
	}
}

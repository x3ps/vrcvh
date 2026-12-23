package integration_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"vrcvh/internal/credentials"
	"vrcvh/internal/server"
)

func TestPolicyInspect(t *testing.T) {
	s, token := testServer(t, `
[[rules]]
name = "blocked"
match.domains = ["bad.example"]
action = "deny"
[[rules]]
name = "limited"
quality = "low"
[rules.match]
domains = ["cdn.example"]
[[rules]]
name = "loop"
match.host = "loop.example"
action = "rewrite"
rewrite_host = "loop.example"
`)
	inspect := func(url string, code int) string {
		return callAPI(t, s, token, "POST", "/inspect", map[string]string{"url": url}, code).Body.String()
	}
	inspect("https://x.bad.example/video", 403)
	inspect("https://notbad.example/video", 200)
	inspect("https://loop.example/video", 422)
	result := inspect("https://cdn.example/a.mp4?token=SECRET_FOR_TEST_ONLY", 200)
	if !strings.Contains(result, "limited") || !strings.Contains(result, "low") || strings.Contains(result, "SECRET_FOR_TEST_ONLY") {
		t.Fatal("wrong policy or secret in inspect")
	}
}

func TestPolicyRejectedBeforeStorage(t *testing.T) {
	for _, bad := range []string{
		`cookies.default="secret42"`, `proxy.default="secret42"`,
		`proxies.chain={type="failover", members=["secret42"]}`,
		`proxies.office={type="direct", secret_file="secret42"}`,
		`proxies.office={type="https", address="proxy.example:443", secret="secret42"}`,
		`quality.profiles.default={unknown="secret42"}`,
		`rules=[{name="test",match={host="example.org"},quality="secret42"}]`,
		`rules=[{name="test",match={host="example.org"},cookies="secret42"}]`,
		`rules=[{name="test",match={host="example.org"},proxy="secret42"}]`,
		`rules=[{name="test",match={unknown="secret42"}}]`,
	} {
		c := testConfig(t, bad)
		if err := server.ValidateConfig(c); err == nil || strings.Contains(err.Error(), "secret42") {
			t.Errorf("unsafe doctor result for %s", bad)
		}
		s, err := server.New(c, testToken)
		if err == nil {
			s.Close()
			t.Fatalf("started with invalid policy: %s", bad)
		}
		if strings.Contains(err.Error(), "secret42") {
			t.Fatal("startup error reflected configuration")
		}
		for _, path := range []string{filepath.Join(c.Storage.Data, "media.db"), c.Storage.KeyFile} {
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("invalid policy touched storage")
			}
		}
	}
}

func TestPolicyProxySecret(t *testing.T) {
	c := testConfig(t, `
proxy.default = "office"
[proxies.office]
type = "https"
address = "proxy.example.org:443"
secret_file = "office.secret"
`)
	if server.ValidateConfig(c) == nil {
		t.Fatal("accepted missing proxy secret")
	}
	path := filepath.Join(filepath.Dir(c.Storage.Data), "office.secret")
	f, err := credentials.CreatePrivate(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("user:pass:word\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := server.ValidateConfig(c); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("user:secret42\nsecond"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := server.ValidateConfig(c); err == nil || strings.Contains(err.Error(), "secret42") {
		t.Fatal("accepted or exposed invalid proxy credentials")
	}
}

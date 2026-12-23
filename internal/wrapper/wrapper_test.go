package wrapper

import (
	"strings"
	"testing"
)

func TestDisallowedArgs(t *testing.T) {
	const src = "https://youtube.com/watch?v=example"
	for _, argv := range [][]string{
		{}, {src}, {"-g"}, {"--version", "-g", src}, {"-g", src, src}, {"-g", "--exec", src}, {"-g", "--dump-json", src}, {"-g", "-f", src, src}, {"-g", "-f", "--get-url", src},
		{"-g", src, "--exp-allow"}, {"-g", src, "--exp-allow="}, {"-g", src, "--exp-allow", "other.example", "--exp-allow", "youtube.com"},
		{"-g", "https://notyoutube.com", "--exp-allow", "youtube.com"}, {"-g", "https://youtube.com.invalid", "--exp-allow", "youtube.com"},
		{"-g", "https://user@youtube.com"}, {"-g", "file:///tmp/other"}, {"-g", "https://"}, {"-g", src + "\n"}, {"-g", "https://youtube.com:70000"},
	} {
		if _, ok := parseArgs(argv); ok {
			t.Errorf("accepted %q", argv)
		}
	}
	in, ok := parseArgs([]string{"-g", src + "&q=[protocol^=http]"})
	if !ok || in.Player != "avpro" {
		t.Error("URL changed player selection")
	}
}

func TestRejectInvalidConfig(t *testing.T) {
	const valid = `[[backends]]
name="primary"
url="https://public.example"
token_env="PRIVATE_TOKEN"
`
	for _, cfg := range []string{
		"", valid + `token="secret-marker"`, valid + `connect_timeout="-3s"`, valid + `connect_timeout="n/a"`,
		strings.Replace(valid, "https:", "http:", 1), strings.Replace(valid, "PRIVATE_TOKEN", "invalid name", 1),
		valid + strings.Replace(valid, "primary", "secondary", 1),
	} {
		if _, err := ParseConfig([]byte(cfg)); err == nil || strings.Contains(err.Error(), "secret-marker") {
			t.Errorf("expected sanitized configuration error, got %v", err)
		}
	}
}

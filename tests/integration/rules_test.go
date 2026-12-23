package integration_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"vrcvh/internal/api"
	"vrcvh/internal/rules"
)

func policyRules(t *testing.T, raw string) []rules.Rule {
	t.Helper()
	list, err := rules.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func policyStatus(t *testing.T, err error, want int) {
	t.Helper()
	var e *api.Error
	if !errors.As(err, &e) || e.Status != want {
		t.Fatalf("want status %d, got %v", want, err)
	}
}

func TestPolicyCanonicalURL(t *testing.T) {
	got, err := rules.Normalize("HTTPS://BÜCHER.example.:443/a%2Fb?z=%2F&z=2#t=1m5s")
	if got != "https://xn--bcher-kva.example/a%2Fb?z=%2F&z=2#t=1m5s" || err != nil {
		t.Fatalf("%q: %v", got, err)
	}
	for _, bad := range []string{"ftp://public.example", "http://example.org:65536", "http://example..org", "http://%00", "http://[example.org]", "https://secret@example.org", "http://host\\@example.org", "C:/local", "http:///missing", "http://[fe80::1%25eth0]"} {
		_, err := rules.Normalize(bad)
		policyStatus(t, err, 400)
		if strings.Contains(err.Error(), "secret") {
			t.Fatal("unsafe URL error")
		}
	}
	for _, raw := range []string{"https://youtu.be/abcd1234_-x?t=10", "https://WWW.YOUTUBE.COM/watch?v=abcd1234_-x#t=55s", "https://youtube.com/shorts/abcd1234_-x"} {
		ext, id := rules.Known(raw)
		if ext != "youtube" || id != "abcd1234_-x" || rules.Secret(raw) {
			t.Errorf("alias %q: %q, %q", raw, ext, id)
		}
	}
	for _, raw := range []string{"https://youtube.com.evil.example/watch?v=abcd1234_-x", "https://youtube.com:8080/watch?v=abcd1234_-x", "https://youtube.com/watch?v=abcd1234_-x&v=12345678901", "https://example.org/?t=secret", "https://example.org/#secret", "https://example.org/PrivateCapabilityToken123456/video"} {
		if _, id := rules.Known(raw); id != "" || !rules.Secret(raw) {
			t.Errorf("unsafe alias %q", raw)
		}
	}
}

func TestPolicyDenial(t *testing.T) {
	list := policyRules(t, `[
		{"name":"block","match":{"domains":["bücher.example"],"client":"wrapper","player":"unity"},"action":"deny"},
		{"name":"later","priority":10,"action":"allow","proxy":"sensitive"}
	]`)
	for _, host := range []string{"bücher.example", "cdn.bücher.example", "cdn.xn--bcher-kva.example."} {
		d, err := rules.Evaluate(list, "allow", rules.Input{URL: "https://" + host + "/movie?key=secret", Client: "wrapper", Player: "unity"})
		policyStatus(t, err, 403)
		data, _ := json.Marshal(d)
		if strings.Contains(string(data), "secret") || strings.Contains(string(data), "sensitive") || d.Action != "deny" || !slices.Equal(d.Matches, []string{"block", "later"}) {
			t.Fatal(string(data))
		}
	}
	for _, in := range []rules.Input{{URL: "https://badbücher.example", Client: "wrapper", Player: "unity"}, {URL: "https://bücher.example", Client: "cli", Player: "unity"}, {URL: "https://bücher.example", Client: "wrapper", Player: "avpro"}} {
		d, err := rules.Evaluate(list, "deny", in)
		if err != nil || d.Action != "allow" {
			t.Fatalf("unexpected denial %v", err)
		}
	}
	_, err := rules.Evaluate(nil, "deny", rules.Input{URL: "https://example.org"})
	policyStatus(t, err, 403)
}

func TestPolicyRewrite(t *testing.T) {
	list := policyRules(t, `[
		{"name":"start","match":{"host":"a.example"},"action":"rewrite","rewrite_host":"b.example","proxy":"old","cookies":"original","quality":"low"},
		{"name":"end","match":{"glob":"https://b.example/*","regex":"/a%2Fb"},"proxy":"next","action":"cache_only"},
		{"name":"blocked","match":{"host":"b.example","live":true},"action":"deny"}
	]`)
	in := rules.Input{URL: "https://a.example/a%2Fb?sig=secret#t=4"}
	d, err := rules.Evaluate(list, "allow", in)
	if err != nil || d.URL != "https://b.example/a%2Fb?sig=secret#t=4" || d.Action != "cache_only" || d.Proxy != "next" || d.Cookies != "" || d.Quality != "" || !slices.Equal(d.Matches, []string{"start", "end"}) {
		t.Fatal(d, err)
	}
	data, _ := json.Marshal(d)
	if strings.Contains(string(data), "secret") {
		t.Fatal("inspect disclosed a credential")
	}
	in.Meta = &rules.Metadata{Live: true}
	_, err = rules.Evaluate(list, "allow", in)
	policyStatus(t, err, 403)
	loop := policyRules(t, `[{"name":"loop","action":"rewrite","rewrite_url":"https://a.example/new"}]`)
	_, err = rules.Evaluate(loop, "allow", in)
	policyStatus(t, err, 422)
	var chain []string
	for i := range 6 {
		chain = append(chain, fmt.Sprintf(`{"name":"r%d","match":{"host":"h%d.example"},"action":"rewrite","rewrite_host":"h%d.example"}`, i, i, i+1))
	}
	path := policyRules(t, "["+strings.Join(chain, ",")+"]")
	in = rules.Input{URL: "https://h0.example"}
	d, err = rules.Evaluate(path[:5], "allow", in)
	if err != nil || d.URL != "https://h5.example/" {
		t.Fatal(d, err)
	}
	_, err = rules.Evaluate(path, "allow", in)
	policyStatus(t, err, 422)
}

func TestPolicyMetadata(t *testing.T) {
	list := policyRules(t, `[
		{"name":"target","priority":20,"quality":"high","proxy":"direct"},
		{"name":"early","priority":5,"match":{"duration_gt":10,"duration_lt":20,"size_lt":100,"height_gt":480,"vod":true,"short":false,"channel_id":"abc","protocol":"https","uploader":"artist"},"quality":"low","mode":"temporary","policy":"never","max_height":720},
		{"name":"tie","priority":20,"match":{"video_id":"abc"},"policy":"manual","proxy":"late","cookies":"unavailable"},
		{"name":"ban","priority":1,"match":{"live":true},"action":"deny"},
		{"name":"grant","priority":100,"action":"allow"}
	]`)
	in := rules.Input{URL: "https://example.org/", Meta: &rules.Metadata{VideoID: "abc", ChannelID: "abc", Uploader: "artist", Protocol: "https", Duration: 15, Height: 720, Size: 40}}
	d, err := rules.Evaluate(list, "allow", in)
	if err != nil || d.Quality != "high" || d.Mode != "temporary" || d.Policy != "manual" || d.Proxy != "direct" || d.Cookies != "" || d.MaxHeight != 720 || !slices.Equal(d.Matches, []string{"early", "target", "tie", "grant"}) {
		t.Fatal(d, err)
	}
	in.Meta.Duration = 10
	d, err = rules.Evaluate(list, "allow", in)
	if err != nil || d.Mode != "" {
		t.Fatal(d, err)
	}
	in.Meta.Live = true
	_, err = rules.Evaluate(list, "allow", in)
	policyStatus(t, err, 403)
}

func TestPolicyInvalidRules(t *testing.T) {
	for _, bad := range []string{`null`, `[] {}`, `[{"name":"x","bogus":true}]`, `[{"name":"x","match":{"regex":"("}}]`, `[{"name":"x","match":{"domains":[]}}]`, `[{"name":"x","match":{"height_lt":100},"cookies":"secret"}]`, `[{"name":"x","match":{"live":false},"proxy":"direct"}]`, `[{"name":"x","action":"serve_local","local_id":"../escape"}]`, `[{"name":"x","action":"rewrite","rewrite_url":"https://example.org/?token=secret"}]`, `[{"name":"x","action":"rewrite","rewrite_host":"bad/path"}]`} {
		_, err := rules.Parse(bad)
		policyStatus(t, err, 400)
	}
}

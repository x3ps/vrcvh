package rules

import (
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/idna"
	"vrcvh/internal/api"
)

func hostname(s string) (string, bool) {
	if ip, err := netip.ParseAddr(s); err == nil && ip.Zone() == "" {
		return ip.Unmap().String(), true
	}
	h, err := idna.Lookup.ToASCII(s)
	h = strings.TrimSuffix(strings.ToLower(h), ".")
	if err != nil || len(h) > 253 {
		return "", false
	}
	for label := range strings.SplitSeq(h, ".") {
		if label == "" || len(label) > 63 {
			return "", false
		}
	}
	return h, true
}

// Normalize preserves the order and escaping of signed paths, query strings and fragments.
// Network address policy, including DNS, belongs to egress, not offline inspection.
func Normalize(raw string) (string, error) {
	bad := func() (string, error) {
		return "", api.Err(400, "invalid_url", "Expected an HTTP(S) URL without credentials")
	}
	if len(raw) > 16384 || !utf8.ValidString(raw) || strings.Contains(raw, `\`) || strings.IndexFunc(raw, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) >= 0 {
		return bad()
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.Host == "" || strings.HasSuffix(u.Host, ":") {
		return bad()
	}
	h, ok := hostname(u.Hostname())
	if !ok || (strings.HasPrefix(u.Host, "[") && !strings.Contains(u.Hostname(), ":")) {
		return bad()
	}
	if strings.Contains(h, ":") {
		h = "[" + h + "]"
	}
	if p := u.Port(); p != "" {
		n, err := strconv.ParseUint(p, 10, 16)
		if err != nil || n == 0 {
			return bad()
		}
		if !(u.Scheme == "https" && n == 443 || u.Scheme == "http" && n == 80) {
			h += ":" + strconv.FormatUint(n, 10)
		}
	}
	u.Host = h
	if u.Path == "" {
		u.Path = "/"
	}
	return u.String(), nil
}

var videoID = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)

func youtube(u *url.URL) string {
	var id string
	switch u.Host {
	case "youtu.be", "www.youtu.be":
		id = strings.TrimPrefix(u.Path, "/")
	case "youtube.com", "www.youtube.com", "m.youtube.com", "music.youtube.com", "www.youtube-nocookie.com":
		if u.Path == "/watch" {
			q, err := url.ParseQuery(u.RawQuery)
			if err != nil || len(q["v"]) != 1 {
				return ""
			}
			id = q.Get("v")
		} else {
			kind, value, _ := strings.Cut(strings.TrimPrefix(u.Path, "/"), "/")
			switch kind {
			case "embed", "shorts", "live", "v":
				id = value
			}
		}
	}
	if !videoID.MatchString(id) {
		return ""
	}
	return id
}

// Known recognizes unambiguous aliases without asking an extractor or following redirects.
func Known(raw string) (extractor, id string) {
	s, err := Normalize(raw)
	if err != nil {
		return "", ""
	}
	u, _ := url.Parse(s)
	if id = youtube(u); id != "" {
		return "youtube", id
	}
	return "", ""
}

var (
	timestamp = regexp.MustCompile(`^(?:[0-9]+h)?(?:[0-9]+m)?(?:[0-9]+s?)?$`)
	opaque    = regexp.MustCompile(`[A-Za-z0-9_-]{24,}`)
)

// Secret defaults unknown parameters and fragments to private. Paths containing
// opaque capabilities or inline key/value pairs must not be public aliases either.
func Secret(raw string) bool {
	s, err := Normalize(raw)
	if err != nil {
		return true
	}
	u, _ := url.Parse(s)
	if opaque.MatchString(u.Path) || strings.ContainsAny(u.Path, "=;?&#%") {
		return true
	}
	if u.Fragment != "" && (!strings.HasPrefix(u.Fragment, "t=") || !timestamp.MatchString(u.Fragment[2:])) {
		return true
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return true
	}
	for key, values := range q {
		if len(values) != 1 {
			return true
		}
		switch key {
		case "v":
			if youtube(u) != values[0] || values[0] == "" {
				return true
			}
		case "t", "start", "end":
			if !timestamp.MatchString(values[0]) {
				return true
			}
		default:
			return true
		}
	}
	return false
}

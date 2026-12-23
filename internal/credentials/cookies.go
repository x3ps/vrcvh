package credentials

import (
	"bytes"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"

	"vrcvh/internal/api"
)

const MaxSize = 1 << 20
const header = "# Netscape HTTP Cookie File"

var services = map[string]string{
	"youtube.com": "youtube", "youtu.be": "youtube", "youtube-nocookie.com": "youtube",
	"twitch.tv": "twitch", "vimeo.com": "vimeo", "tiktok.com": "tiktok", "x.com": "twitter", "twitter.com": "twitter",
	"instagram.com": "instagram", "bilibili.com": "bilibili", "vk.com": "vk", "rutube.ru": "rutube", "dailymotion.com": "dailymotion", "soundcloud.com": "soundcloud",
}

func hostname(raw string) string {
	host, err := idna.Lookup.ToASCII(raw)
	if err != nil || len(host) > 253 || net.ParseIP(host) != nil || strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") || strings.Contains(host, "..") {
		return ""
	}
	for label := range strings.SplitSeq(host, ".") {
		if len(label) > 63 {
			return ""
		}
	}
	return host
}

// ServiceForHost uses the registrable domain (including private suffixes),
// never substring matching. Aliases do not broaden cookie Domain attributes.
func ServiceForHost(host string) string {
	root, err := publicsuffix.EffectiveTLDPlusOne(hostname(strings.TrimSuffix(host, ".")))
	if err != nil {
		return ""
	}
	if service, ok := services[root]; ok {
		return service
	}
	return root
}

func canonical(service string) string {
	service = strings.ToLower(service)
	if strings.Contains(service, ".") {
		return ServiceForHost(service)
	}
	for _, name := range services {
		if name == service {
			return name
		}
	}
	return ""
}

var errCookies = api.Err(400, "invalid_cookies", "Expected a valid Netscape file with unexpired cookies for the selected service")

// Filter keeps only cookies for the selected service from a browser export.
func Filter(service string, data []byte) ([]byte, []string, error) {
	return parse(canonical(service), data, true, nil)
}

func parse(service string, data []byte, filter bool, jar http.CookieJar) ([]byte, []string, error) {
	if service == "" || len(data) > MaxSize {
		return nil, nil, errCookies
	}
	var out bytes.Buffer
	var domains []string
	if jar == nil {
		out.WriteString(header + "\n")
	}
	now := time.Now().Unix()
	first := true
	for line := range bytes.Lines(data) {
		line = bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
		if first {
			first = false
			if !bytes.Equal(line, []byte(header)) && !bytes.Equal(line, []byte("# HTTP Cookie File")) {
				return nil, nil, errCookies
			}
			continue
		}
		if len(line) == 0 {
			continue
		}
		raw, httpOnly := strings.CutPrefix(string(line), "#HttpOnly_")
		if !httpOnly && strings.HasPrefix(raw, "#") {
			continue
		}
		f := strings.SplitN(raw, "\t", 7)
		if len(f) != 7 {
			return nil, nil, errCookies
		}
		domain, subdomains := strings.CutPrefix(f[0], ".")
		domain = hostname(domain)
		if domain == "" || ServiceForHost(domain) == "" {
			return nil, nil, errCookies
		}
		if ServiceForHost(domain) != service {
			if filter {
				continue
			}
			return nil, nil, errCookies
		}
		if subdomains && f[1] != "TRUE" || !subdomains && f[1] != "FALSE" || f[3] != "TRUE" && f[3] != "FALSE" || !strings.HasPrefix(f[2], "/") {
			return nil, nil, errCookies
		}
		expires, err := strconv.ParseUint(f[4], 10, 63)
		if err != nil || expires > 253402300799 {
			return nil, nil, errCookies
		}
		c := &http.Cookie{Name: f[5], Value: f[6], Path: f[2], Secure: f[3] == "TRUE", HttpOnly: httpOnly}
		if subdomains {
			c.Domain = "." + domain
		}
		if expires > 0 {
			c.Expires = time.Unix(int64(expires), 0).UTC()
		}
		if c.Valid() != nil || strings.HasPrefix(c.Name, "__Secure-") && !c.Secure || strings.HasPrefix(c.Name, "__Host-") && (!c.Secure || subdomains || c.Path != "/") {
			return nil, nil, errCookies
		}
		if expires != 0 && int64(expires) <= now {
			continue
		}
		if !slices.Contains(domains, domain) {
			domains = append(domains, domain)
		}
		if jar != nil {
			jar.SetCookies(&url.URL{Scheme: "https", Host: domain, Path: c.Path}, []*http.Cookie{c})
			continue
		}
		if httpOnly {
			out.WriteString("#HttpOnly_")
		}
		if subdomains {
			out.WriteByte('.')
		}
		out.WriteString(domain)
		for _, field := range f[1:] {
			out.WriteByte('\t')
			out.WriteString(field)
		}
		out.WriteByte('\n')
	}
	if len(domains) == 0 || out.Len() > MaxSize {
		return nil, nil, errCookies
	}
	slices.Sort(domains)
	return out.Bytes(), domains, nil
}

// Jar builds a fresh jar for one job. net/http recomputes cookie eligibility
// on each request, including redirects to unrelated hosts or paths.
func (s Selection) Jar() (http.CookieJar, error) {
	jar, err := cookiejar.New(&cookiejar.Options{PublicSuffixList: publicsuffix.List})
	if err != nil {
		return nil, err
	}
	if len(s.Cookies) != 0 {
		if _, _, err = parse(canonical(s.Service), s.Cookies, false, jar); err != nil {
			return nil, errRequired
		}
	} else if s.Browser != "" {
		return nil, errRequired
	}
	return jar, nil
}

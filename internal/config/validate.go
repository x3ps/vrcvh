package config

import (
	"errors"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/net/idna"
)

var (
	namePattern = regexp.MustCompile(`^[a-zA-Z0-9_-][a-zA-Z0-9_.-]*$`)
	envPattern  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

func loopback(host string) bool {
	ip, err := netip.ParseAddr(host)
	return strings.EqualFold(host, "localhost") || err == nil && ip.IsLoopback()
}

// LocalURL is the direct API endpoint, not the public playback origin.
func (s Server) LocalURL() (string, error) {
	host, port, err := net.SplitHostPort(s.Listen)
	if err != nil || !loopback(host) || !portValid(port) {
		return "", errors.New("specify --server for a non-loopback listener")
	}
	return "http://" + s.Listen, nil
}

func hostValid(host string) bool {
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Zone() == ""
	}
	ascii, err := idna.Lookup.ToASCII(host)
	if err != nil || ascii == "" || len(ascii) > 253 {
		return false
	}
	for _, p := range strings.Split(ascii, ".") {
		if len(p) == 0 || len(p) > 63 {
			return false
		}
	}
	return true
}

func portValid(p string) bool {
	n, err := strconv.ParseUint(p, 10, 16)
	return err == nil && n != 0
}

func validOrigin(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.User == nil && !strings.ContainsAny(raw, "?#%") && (u.Path == "" || u.Path == "/") &&
		hostValid(u.Hostname()) && !strings.HasSuffix(u.Host, ":") && (u.Port() == "" || portValid(u.Port())) &&
		(u.Scheme == "https" || u.Scheme == "http" && loopback(u.Hostname()))
}

func (c *Config) validate(base string) error {
	s := &c.Server
	h, p, err := net.SplitHostPort(s.Listen)
	if err != nil || h != "" && !hostValid(h) || !portValid(p) {
		return errors.New("invalid server.listen")
	}
	if s.PublicURL == "" && loopback(h) {
		s.PublicURL = "http://" + s.Listen
	}
	if !validOrigin(s.PublicURL) {
		return errors.New("server.public_url must be an HTTPS origin (HTTP allowed only on loopback)")
	}
	s.PublicURL = strings.TrimSuffix(s.PublicURL, "/")
	for _, v := range s.TrustedProxies {
		if ip, err := netip.ParseAddr(v); err == nil && ip.Zone() == "" {
			continue
		}
		if _, err := netip.ParsePrefix(v); err != nil {
			return errors.New("invalid address or CIDR in server.trusted_proxies")
		}
	}
	if !loopback(h) {
		if !strings.HasPrefix(s.PublicURL, "https://") || len(s.TrustedProxies) == 0 {
			return errors.New("non-loopback listeners require HTTPS server.public_url and server.trusted_proxies")
		}
	}
	if !slices.Contains([]string{"debug", "info", "warn", "error"}, c.Logging.Level) || !slices.Contains([]string{"text", "json"}, c.Logging.Format) {
		return errors.New("invalid logging.level or logging.format")
	}
	for name, b := range c.Servers {
		if !namePattern.MatchString(name) || !validOrigin(b.URL) || !envPattern.MatchString(b.TokenEnv) {
			return errors.New("invalid server backend name, URL or token_env")
		}
		b.URL = strings.TrimSuffix(b.URL, "/")
		c.Servers[name] = b
	}
	for name, profile := range c.Profiles {
		if !namePattern.MatchString(name) || !profile.valid(base) {
			return errors.New("invalid local profile name, service, kind or source")
		}
		c.Profiles[name] = profile
	}
	return c.Storage.validate(base)
}

func (p *Profile) valid(base string) bool {
	if p.Kind == "none" {
		return p.Source == ""
	}
	if !namePattern.MatchString(p.Service) || strings.TrimSpace(p.Source) == "" || strings.ContainsAny(p.Source, "\x00\r\n") {
		return false
	}
	switch p.Kind {
	case "file":
		p.Source = absolute(base, p.Source)
	case "browser":
		browser, profile, hasProfile := strings.Cut(p.Source, ":")
		if !slices.Contains([]string{"brave", "chrome", "chromium", "edge", "firefox", "opera", "safari", "vivaldi", "whale"}, browser) {
			return false
		}
		if hasProfile {
			if profile == "" {
				return false
			}
			if strings.ContainsAny(profile, `/\`) {
				p.Source = browser + ":" + absolute(base, profile)
			}
		}
	default:
		return false
	}
	return true
}

func absolute(base, path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(base, path)
}

// Resolve the existing prefix, even if a first launch has not created the leaves yet.
func realPath(path string) (string, error) {
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) && filepath.Dir(path) != path {
		p, err := realPath(filepath.Dir(path))
		if err != nil {
			return "", err
		}
		return filepath.Join(p, filepath.Base(path)), nil
	}
	return filepath.EvalSymlinks(path)
}

func contains(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(rel)
}

func (s *Storage) validate(base string) error {
	if s.Data == "" || s.Cache == "" || s.Temp == "" {
		return errors.New("storage directories cannot be empty")
	}
	var dirs []string
	for _, ptr := range []*string{&s.Data, &s.Cache, &s.Temp, &s.ImportRoot} {
		if *ptr == "" {
			continue
		}
		*ptr = absolute(base, *ptr)
		path, err := realPath(*ptr)
		if err != nil {
			return errors.New("cannot resolve storage directory")
		}
		if info, err := os.Stat(path); err == nil && !info.IsDir() || err != nil && !errors.Is(err, os.ErrNotExist) {
			return errors.New("invalid storage directory")
		}
		for _, other := range dirs {
			if contains(path, other) || contains(other, path) {
				return errors.New("storage directories must not overlap")
			}
		}
		dirs = append(dirs, path)
	}
	if s.KeyFile == "" {
		s.KeyFile = filepath.Join(filepath.Dir(s.Data), "secrets", "master.key")
	} else {
		s.KeyFile = absolute(base, s.KeyFile)
	}
	path, err := realPath(s.KeyFile)
	if err != nil {
		return errors.New("cannot resolve storage.key_file")
	}
	for _, dir := range dirs {
		if contains(dir, path) || contains(path, dir) {
			return errors.New("storage.key_file must be separate from storage directories")
		}
	}
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} // First server startup can create a new key.
	if err != nil || !info.Mode().IsRegular() || info.Size() != 32 || runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return errors.New("storage.key_file must be a private 32-byte file")
	}
	f, err := os.Open(path)
	if err != nil {
		return errors.New("cannot open storage.key_file")
	}
	return f.Close()
}

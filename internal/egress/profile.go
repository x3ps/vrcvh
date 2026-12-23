// Package egress applies the same destination policy to media and extractor traffic.
package egress

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"regexp"
	"strings"
)

type Profile struct {
	Name             string   `json:"-"`
	Type             string   `json:"type"`
	Address          string   `json:"address,omitempty"`
	Interface        string   `json:"interface,omitempty"`
	SecretFile       string   `json:"secret_file,omitempty"`
	TrustedRemoteDNS bool     `json:"trusted_remote_dns,omitempty"`
	AllowFakeIP      bool     `json:"allow_fake_ip,omitempty"`
	Members          []string `json:"members,omitempty"`
}

var (
	errProfile     = errors.New("invalid proxy profile")
	errUnavailable = errors.New("outbound route unavailable")
	errDenied      = errors.New("destination not permitted")
	identifier     = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}$`)
)

func (p Profile) validate() error {
	if p.Name != "" && !identifier.MatchString(p.Name) || strings.ContainsAny(p.SecretFile, "\x00\r\n") {
		return errProfile
	}
	if p.Type != "failover" && len(p.Members) != 0 {
		return errProfile
	}
	if p.TrustedRemoteDNS && p.Type != "socks5h" && p.Type != "system" {
		return errProfile
	}
	if p.AllowFakeIP && p.Type != "direct" {
		return errProfile
	}
	switch p.Type {
	case "failover":
		if len(p.Members) == 0 || p.Interface != "" {
			return errProfile
		}
		fallthrough
	case "direct", "system":
		if p.Address != "" || p.SecretFile != "" {
			return errProfile
		}
	case "http", "https", "socks5", "socks5h":
		host, port, err := net.SplitHostPort(p.Address)
		if err != nil || !validPort(port) || p.Type == "socks5h" && !p.TrustedRemoteDNS {
			return errProfile
		}
		if _, err = hostname(host); err != nil {
			return errProfile
		}
	default:
		return errProfile
	}
	return nil
}

func Parse(raw string) (map[string]Profile, error) {
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	profiles := make(map[string]Profile)
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return nil, errProfile
	}
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if err != nil || !ok || name == "" || name == "direct" || name == "system" || profiles[name].Name != "" {
			return nil, errProfile
		}
		var entry struct {
			Profile
			Path *string `json:"secret_file"`
		}
		if d.Decode(&entry) != nil {
			return nil, errProfile
		}
		p := entry.Profile
		p.Name = name
		if entry.Path != nil {
			if *entry.Path == "" {
				return nil, errProfile
			}
			p.SecretFile = *entry.Path
		}
		if p.validate() != nil {
			return nil, errProfile
		}
		profiles[name] = p
	}
	if _, err := d.Token(); err != nil || d.Decode(new(any)) != io.EOF {
		return nil, errProfile
	}
	for name, p := range profiles {
		if p.Type == "failover" {
			if _, err := Routes(profiles, name); err != nil {
				return nil, err
			}
		}
	}
	return profiles, nil
}

// Routes returns candidates in failover order. Each job selects a whole Route;
// an individual request never switches proxies, even when dialing fails.
func Routes(profiles map[string]Profile, name string) ([]Profile, error) {
	var out []Profile
	visiting := make(map[string]bool)
	var expand func(string) error
	expand = func(key string) error {
		if done, seen := visiting[key]; seen {
			if !done {
				return errProfile
			}
			return nil
		}
		visiting[key] = false
		p, ok := profiles[key]
		if key == "direct" || key == "system" {
			p = Profile{Name: key, Type: key}
		} else if !ok {
			return errProfile
		}
		if p.Type == "failover" {
			for _, member := range p.Members {
				if err := expand(member); err != nil {
					return err
				}
			}
		} else {
			out = append(out, p)
		}
		visiting[key] = true
		return nil
	}
	if err := expand(name); err != nil {
		return nil, err
	}
	return out, nil
}

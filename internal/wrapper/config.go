// Package wrapper adapts the VRChat resolver command line to the VRCVH API.
package wrapper

import (
	"bytes"
	"cmp"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
	"vrcvh/internal/api"
)

type Config struct {
	Client struct {
		Quality             string `toml:"quality"`
		RespectPlayerHeight bool   `toml:"respect_player_height"`
	} `toml:"client"`
	Backends []Backend `toml:"backends"`
}

type Backend struct {
	Name           string `toml:"name"`
	URL            string `toml:"url"`
	TokenEnv       string `toml:"token_env"`
	Priority       int    `toml:"priority"`
	ConnectTimeout string `toml:"connect_timeout"`
	timeout        time.Duration
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ParseConfig is shared by the installer and the resolver. Never surface TOML
// diagnostics: malformed client files can contain pasted credentials.
func ParseConfig(data []byte) (Config, error) {
	var c Config
	c.Client.Quality = "default"
	if err := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(&c); err != nil || len(c.Backends) == 0 || strings.TrimSpace(c.Client.Quality) == "" {
		return Config{}, errors.New("invalid vrcvh.toml; expected one or more [[backends]]")
	}
	names, envs := map[string]bool{}, map[string]bool{}
	for i := range c.Backends {
		b := &c.Backends[i]
		if api.ValidateBase(b.URL) != nil || strings.TrimSpace(b.Name) == "" || !envName.MatchString(b.TokenEnv) {
			return Config{}, errors.New("invalid backend name, URL or token_env")
		}
		// Environment lookups are case-insensitive on Windows.
		env := strings.ToUpper(b.TokenEnv)
		if names[b.Name] || envs[env] {
			return Config{}, errors.New("each backend needs its own name and token_env")
		}
		names[b.Name], envs[env] = true, true
		if b.ConnectTimeout == "" {
			b.ConnectTimeout = "3s"
		}
		d, err := time.ParseDuration(b.ConnectTimeout)
		if err != nil || d <= 0 {
			return Config{}, errors.New("invalid backend connect_timeout")
		}
		b.timeout = d
	}
	slices.SortStableFunc(c.Backends, func(a, b Backend) int { return cmp.Compare(a.Priority, b.Priority) })
	return c, nil
}

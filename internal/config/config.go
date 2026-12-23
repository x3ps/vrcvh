// Package config loads process and application settings from one TOML file.
package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"vrcvh/internal/settings"
)

type Config struct {
	Server   Server             `toml:"server"`
	Storage  Storage            `toml:"storage"`
	Tools    Tools              `toml:"tools"`
	Logging  Logging            `toml:"logging"`
	Servers  map[string]Backend `toml:"servers"`
	Profiles map[string]Profile `toml:"profiles"`
	Settings *settings.Values   `toml:"-"`
}

type Server struct {
	Listen         string   `toml:"listen"`
	PublicURL      string   `toml:"public_url"`
	TrustedProxies []string `toml:"trusted_proxies"`
}

type Storage struct {
	Data       string `toml:"data"`
	Cache      string `toml:"cache"`
	Temp       string `toml:"temp"`
	KeyFile    string `toml:"key_file"`
	ImportRoot string `toml:"import_root"`
}

type Tools struct {
	YtDlp   string `toml:"yt_dlp"`
	FFmpeg  string `toml:"ffmpeg"`
	FFprobe string `toml:"ffprobe"`
	Deno    string `toml:"deno"`
}

type Logging struct {
	Level  string `toml:"level"`
	Format string `toml:"format"`
}

type Backend struct {
	URL      string `toml:"url"`
	TokenEnv string `toml:"token_env"`
}

type Profile struct {
	Service string `toml:"service"`
	Kind    string `toml:"kind"`
	Source  string `toml:"source" json:"-"`
}

type document struct {
	Config
	Access     map[string]any   `toml:"access"`
	Proxy      map[string]any   `toml:"proxy"`
	Cookies    map[string]any   `toml:"cookies"`
	Quality    map[string]any   `toml:"quality"`
	Cache      map[string]any   `toml:"cache"`
	Temporary  map[string]any   `toml:"temporary"`
	Bandwidth  map[string]any   `toml:"bandwidth"`
	Download   map[string]any   `toml:"download"`
	Transcode  map[string]any   `toml:"transcode"`
	Playback   map[string]any   `toml:"playback"`
	Live       map[string]any   `toml:"live"`
	Thumbnails map[string]any   `toml:"thumbnails"`
	History    map[string]any   `toml:"history"`
	Proxies    map[string]any   `toml:"proxies"`
	Rules      []map[string]any `toml:"rules"`
}

func (d *document) settings(base string) (*settings.Values, error) {
	for _, raw := range d.Proxies {
		profile, ok := raw.(map[string]any)
		if !ok {
			return nil, errors.New("expected a proxy table")
		}
		for key, value := range profile {
			// JSON field matching is case-insensitive. Do not let a different
			// spelling bypass path resolution.
			if !strings.EqualFold(key, "secret_file") {
				continue
			}
			path, ok := value.(string)
			if key != "secret_file" || !ok || path == "" || strings.ContainsAny(path, "\x00\r\n") {
				return nil, errors.New("invalid proxy secret_file")
			}
			profile[key] = absolute(base, path)
		}
	}
	root := make(map[string]any)
	add := func(name string, group map[string]any) {
		if group != nil {
			root[name] = group
		}
	}
	add("access", d.Access)
	add("proxy", d.Proxy)
	add("cookies", d.Cookies)
	add("quality", d.Quality)
	add("cache", d.Cache)
	add("temporary", d.Temporary)
	add("bandwidth", d.Bandwidth)
	add("download", d.Download)
	add("transcode", d.Transcode)
	add("playback", d.Playback)
	add("live", d.Live)
	add("thumbnails", d.Thumbnails)
	add("history", d.History)
	add("proxies", d.Proxies)
	if d.Rules != nil {
		root["rules"] = d.Rules
	}
	return settings.New(root)
}

// Load permits a missing implicit config.toml for clients only. Server commands
// supply an explicit path even when using the default filename.
func Load(path string) (Config, error) {
	explicit := path != ""
	if !explicit {
		path = "config.toml"
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return Config{}, errors.New("cannot locate configuration")
	}
	d := document{Config: Config{
		Server:  Server{Listen: "127.0.0.1:17654"},
		Storage: Storage{Data: "data", Cache: "cache", Temp: "temp"},
		Logging: Logging{Level: "info", Format: "text"},
	}}
	f, err := os.Open(path)
	if err == nil {
		defer f.Close()
		if err = toml.NewDecoder(f).DisallowUnknownFields().Decode(&d); err != nil {
			// Decoder errors may include a line from a secret-bearing file.
			return Config{}, errors.New("invalid system TOML: check field names, types and syntax")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return Config{}, errors.New("cannot read configuration file")
	} else if explicit {
		return Config{}, errors.New("configuration file not found; run vrcvh init")
	}
	base := filepath.Dir(path)
	c := d.Config
	c.Settings, err = d.settings(base)
	if err != nil {
		return Config{}, err
	}
	if err = c.validate(base); err != nil {
		return Config{}, err
	}
	if err = c.Tools.resolve(base); err != nil {
		return Config{}, err
	}
	return c, nil
}

// Package settings validates application settings at startup.
package settings

import (
	"errors"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type definition struct {
	initial  string
	kind     string
	min, max int64
	choices  []string
}

func choice(initial string, others ...string) definition {
	return definition{initial: initial, kind: "enum", choices: append([]string{initial}, others...)}
}
func number(initial string, low, high int64) definition {
	return definition{initial: initial, kind: "integer", min: low, max: high}
}
func field(initial, kind string) definition { return definition{initial: initial, kind: kind} }

var schema = map[string]definition{
	"access.default_action":          choice("allow", "deny"),
	"rules":                          field("[]", "array"),
	"proxies":                        field("{}", "object"),
	"proxy.default":                  field("direct", "name"),
	"cookies.default":                field("none", "name"),
	"quality.default":                field("default", "name"),
	"quality.profiles":               field(defaultProfiles, "object"),
	"cache.mode":                     choice("persistent", "temporary"),
	"cache.policy":                   choice("auto", "always", "partial", "never", "manual"),
	"cache.max_size":                 field("100GiB", "size"),
	"cache.min_free_space":           field("10GiB", "reserve"),
	"cache.auto_max_duration":        field("20m", "duration"),
	"cache.auto_max_size":            field("1GiB", "size"),
	"cache.complete_percent":         number("85", 1, 100),
	"cache.partial_grace":            field("30s", "duration"),
	"cache.lru_target_percent":       number("85", 1, 100),
	"cache.partial_ttl":              field("48h", "duration"),
	"cache.primary_ttl":              field("90d", "duration"),
	"cache.secondary_ttl":            field("7d", "duration"),
	"cache.segment_ttl":              definition{initial: "1h", kind: "duration", max: int64(time.Hour)},
	"cache.max_variants":             number("3", 1, 100),
	"temporary.max_size":             field("10GiB", "size"),
	"bandwidth.download":             field("unlimited", "rate"),
	"bandwidth.background":           field("unlimited", "rate"),
	"bandwidth.sources":              field("{}", "object"),
	"bandwidth.proxies":              field("{}", "object"),
	"bandwidth.upload":               field("unlimited", "rate"),
	"bandwidth.stream":               field("unlimited", "rate"),
	"bandwidth.burst":                field("3s", "duration"),
	"bandwidth.max_streams":          number("0", 0, 1000000),
	"download.concurrent":            number("4", 1, 1024),
	"download.connections_per_video": number("4", 1, 1024),
	"transcode.mode":                 choice("auto", "never", "always"),
	"transcode.threads":              number("4", 1, 1024),
	"transcode.concurrent":           number("2", 1, 1024),
	"transcode.queue_timeout":        field("10s", "duration"),
	"playback.unity_lazy_mp4":        field("true", "boolean"),
	"playback.segment_duration":      field("2s", "duration"),
	"playback.start_buffer":          field("3s", "duration"),
	"playback.ahead":                 field("20s", "duration"),
	"playback.vod_idle":              field("120s", "duration"),
	"playback.live_idle":             field("30s", "duration"),
	"live.buffer_duration":           field("5m", "duration"),
	"live.max_buffer_size":           field("512MiB", "size"),
	"live.storage":                   choice("auto", "memory", "disk"),
	"live.allow_timeshift":           field("true", "boolean"),
	"thumbnails.mode":                choice("auto", "original", "generate", "disabled"),
	"history.enabled":                field("true", "boolean"),
	"history.retention":              field("90d", "duration"),
	"history.record_ip":              field("false", "boolean"),
}

const defaultProfiles = `{
"default":{"min_height":360,"target_height":1080,"max_height":1440,"max_fps":60,"max_bitrate":"20Mbps","video_codecs":["h264","vp9","av1"],"audio_codecs":["aac","opus","vorbis"],"hdr":false,"cached_higher":"accept","cached_lower":"upgrade","prefer_no_transcode":true},
"low":{"min_height":240,"target_height":720,"max_height":720,"max_fps":30,"max_bitrate":"5Mbps","video_codecs":["h264","vp9","av1"],"audio_codecs":["aac","opus","vorbis"],"hdr":false,"cached_higher":"accept","cached_lower":"upgrade","prefer_no_transcode":true},
"high":{"min_height":480,"target_height":2160,"max_height":2160,"max_fps":60,"max_bitrate":"50Mbps","video_codecs":["h264","vp9","av1"],"audio_codecs":["aac","opus","vorbis"],"hdr":false,"cached_higher":"accept","cached_lower":"upgrade","prefer_no_transcode":true}}`

var identifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
var errValue = errors.New("invalid setting value")
var rateUnits = map[string]int64{"Kbps": 125, "Mbps": 125000, "Gbps": 125000000, "KiB/s": 1 << 10, "MiB/s": 1 << 20, "GiB/s": 1 << 30}
var sizeUnits = map[string]int64{"B": 1, "KiB": 1 << 10, "MiB": 1 << 20, "GiB": 1 << 30, "TiB": 1 << 40}

func scaled(s string, units map[string]int64) (int64, error) {
	i := 0
	for i < len(s) && (s[i] >= '0' && s[i] <= '9' || s[i] == '.') {
		i++
	}
	multiplier := units[s[i:]]
	if multiplier == 0 {
		return 0, errValue
	}
	if strings.Contains(s[:i], ".") {
		f, err := strconv.ParseFloat(s[:i], 64)
		scaled := f * float64(multiplier)
		if err != nil || scaled < 1 || scaled >= math.MaxInt64 {
			return 0, errValue
		}
		return int64(scaled), nil
	}
	n, err := strconv.ParseInt(s[:i], 10, 64)
	if err != nil || n > math.MaxInt64/multiplier || n <= 0 {
		return 0, errValue
	}
	return n * multiplier, nil
}

// ParseRate returns bytes per second; zero means unlimited.
func ParseRate(s string) (int64, error) {
	if s == "unlimited" {
		return 0, nil
	}
	return scaled(s, rateUnits)
}
func duration(s string) (time.Duration, error) {
	if strings.HasSuffix(s, "d") {
		n, e := strconv.ParseInt(strings.TrimSuffix(s, "d"), 10, 64)
		if e != nil || n <= 0 || n > math.MaxInt64/int64(24*time.Hour) {
			return 0, errValue
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	d, e := time.ParseDuration(s)
	if e != nil || d <= 0 {
		return 0, errValue
	}
	return d, nil
}

type parsed struct {
	text string
	n    int64
}

func parse(k, v string) (parsed, error) {
	d := schema[k]
	v = strings.TrimSpace(v)
	p := parsed{text: v}
	var err error
	switch d.kind {
	case "name":
		if identifier.MatchString(v) {
			return p, nil
		}
	case "enum":
		for _, x := range d.choices {
			if v == x {
				return p, nil
			}
		}
	case "boolean":
		if v == "true" || v == "false" {
			return p, nil
		}
	case "integer":
		p.n, err = strconv.ParseInt(v, 10, 64)
		if err == nil && p.n >= d.min && p.n <= d.max {
			p.text = strconv.FormatInt(p.n, 10)
			return p, nil
		}
	case "reserve", "size":
		if d.kind == "reserve" && (v == "0" || v == "0B") {
			return parsed{text: "0B"}, nil
		}
		p.n, err = scaled(v, sizeUnits)
		if err == nil {
			return p, nil
		}
	case "rate":
		p.n, err = ParseRate(v)
		if err == nil {
			return p, nil
		}
	case "duration":
		t, e := duration(v)
		if e == nil && (d.max == 0 || int64(t) <= d.max) {
			p.n = int64(t)
			return p, nil
		}
	case "array", "object":
		// Only built-in defaults reach here. TOML tables use structured.
		return p, nil
	}
	return parsed{}, errors.New("invalid " + d.kind + " for " + k)
}

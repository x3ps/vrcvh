// Package quality chooses playable tracks without accessing the network.
package quality

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"

	"vrcvh/internal/api"
	"vrcvh/internal/resolver"
	"vrcvh/internal/settings"
)

type profile struct {
	MinHeight         int      `json:"min_height"`
	TargetHeight      int      `json:"target_height"`
	MaxHeight         int      `json:"max_height"`
	MaxFPS            float64  `json:"max_fps"`
	MaxBitrate        string   `json:"max_bitrate"`
	VideoCodecs       []string `json:"video_codecs"`
	AudioCodecs       []string `json:"audio_codecs"`
	HDR               bool     `json:"hdr"`
	CachedHigher      string   `json:"cached_higher"`
	CachedLower       string   `json:"cached_lower"`
	PreferNoTranscode bool     `json:"prefer_no_transcode"`
	bits              int64
}

var (
	namePattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	invalid      = api.Err(400, "invalid_setting", "Invalid quality profile")
	incompatible = api.Err(422, "no_compatible_format", "No media format fits the player and quality limits")
)

func validCodecs(list []string, allowed ...string) bool {
	if len(list) == 0 || len(list) > len(allowed) {
		return false
	}
	for i, codec := range list {
		if !slices.Contains(allowed, codec) || slices.Contains(list[:i], codec) {
			return false
		}
	}
	return true
}

type profiles struct {
	raw    string
	byName map[string]profile
}

// Reuse the validated profiles for successive selections with the same configuration.
var last atomic.Pointer[profiles]

func parse(raw string) (map[string]profile, error) {
	if p := last.Load(); p != nil && p.raw == raw {
		return p.byName, nil
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	start, err := dec.Token()
	if err != nil || start != json.Delim('{') {
		return nil, invalid
	}
	all := make(map[string]profile)
	for dec.More() {
		key, err := dec.Token()
		name, ok := key.(string)
		if err != nil || !ok || !namePattern.MatchString(name) {
			return nil, invalid
		}
		if _, duplicate := all[name]; duplicate {
			return nil, invalid
		}
		var p profile
		if dec.Decode(&p) != nil || p.MinHeight <= 0 || p.MinHeight > p.TargetHeight || p.TargetHeight > p.MaxHeight || p.MaxHeight > 65535 || p.MaxFPS <= 0 || p.MaxFPS > 1000 ||
			!validCodecs(p.VideoCodecs, "h264", "vp8", "vp9", "av1", "hevc") || !validCodecs(p.AudioCodecs, "aac", "opus", "vorbis", "mp3", "ac3", "eac3") ||
			(p.CachedHigher != "accept" && p.CachedHigher != "transcode" && p.CachedHigher != "download") || (p.CachedLower != "accept" && p.CachedLower != "upgrade" && p.CachedLower != "download") {
			return nil, invalid
		}
		rate, err := settings.ParseRate(p.MaxBitrate)
		if err != nil || rate > math.MaxInt64/8 {
			return nil, invalid
		}
		p.bits = rate * 8
		if rate == 0 {
			p.bits = math.MaxInt64
		}
		all[name] = p
	}
	if end, err := dec.Token(); err != nil || end != json.Delim('}') || len(all) == 0 || dec.Decode(new(any)) != io.EOF {
		return nil, invalid
	}
	last.Store(&profiles{raw, all})
	return all, nil
}

func Validate(raw string) error {
	_, err := parse(raw)
	return err
}

// Choice contains privileged resolver data. Only Describe is for display.
type Choice struct {
	Video                                          resolver.Format  `json:"-"`
	Audio                                          *resolver.Format `json:"-"`
	TranscodeVideo, TranscodeAudio, Remux, Upgrade bool
	Name                                           string
	TargetHeight, MaxHeight                        int
	MaxBitrate                                     int64 // bits/s, zero for unlimited
	cached                                         bool
}

// Describe never interpolates extractor-controlled strings (including track IDs).
func Describe(c Choice) string {
	action := "passthrough"
	switch {
	case c.TranscodeVideo && c.TranscodeAudio:
		action = "encode video and audio"
	case c.TranscodeVideo:
		action = "encode video only"
	case c.TranscodeAudio:
		action = "encode audio only"
	case c.Remux:
		action = "remux"
	}
	if c.Audio != nil {
		action += " with separate audio"
	}
	if c.Upgrade {
		action += "; upgrade requested"
	}
	source := "source"
	if c.cached {
		source = "cache"
	}
	if c.Video.Height > 0 {
		source += fmt.Sprintf(" %dp", c.Video.Height)
	}
	return fmt.Sprintf("%s: %s for %dp target, %dp ceiling; %s", c.Name, source, c.TargetHeight, c.MaxHeight, action)
}

func Select(reg *settings.Values, formats []resolver.Format, player, requested, forced string, cached bool) (Choice, error) {
	return choose(reg, formats, player, requested, forced, cached, false, false)
}

// Offline relaxes only download preferences, never playback or access limits.
func Offline(reg *settings.Values, formats []resolver.Format, player, requested, forced string) (Choice, error) {
	return choose(reg, formats, player, requested, forced, true, true, false)
}

// WithoutEncoder selects a compatible fallback before waiting for a worker.
func WithoutEncoder(reg *settings.Values, formats []resolver.Format, player, requested, forced string, cached bool) (Choice, error) {
	return choose(reg, formats, player, requested, forced, cached, false, true)
}

func choose(reg *settings.Values, formats []resolver.Format, player, requested, forced string, cached, offline, busy bool) (Choice, error) {
	all, err := parse(reg.Get("quality.profiles"))
	if err != nil {
		return Choice{}, err
	}
	name := cmp.Or(forced, requested, reg.Get("quality.default"))
	p, ok := all[name]
	if !ok || requested != "" && all[requested].TargetHeight == 0 {
		return Choice{}, api.Err(400, "invalid_quality", "Unknown quality profile")
	}
	if player != "avpro" && player != "unity" && player != "web" {
		return Choice{}, api.Err(400, "invalid_player", "Unknown player")
	}
	// Outgoing rates are stored in bytes/s. Leave one fifth free for peaks,
	// buffering and protocol overhead. Do not apply download limits to hits.
	for _, key := range []string{"bandwidth.upload", "bandwidth.stream"} {
		if n := reg.Int(key); n > 0 && n <= math.MaxInt64/32 {
			p.bits = min(p.bits, n*32/5)
		}
	}
	mode := reg.Get("transcode.mode")
	if busy {
		if mode == "always" {
			return Choice{}, incompatible
		}
		mode = "never"
	}
	if offline {
		p.CachedHigher, p.CachedLower = "accept", "accept"
	}
	var aac, other audioTracks
	var hasAudio bool
	for i := range formats {
		f := &formats[i]
		if f.AudioCodec == "none" {
			continue
		}
		if f.VideoCodec == "none" && f.Bitrate >= 0 {
			if codec(f.AudioCodec) == "aac" {
				aac = append(aac, f)
			} else {
				other = append(other, f)
			}
		}
		hasAudio = true
	}
	aac.sort()
	other.sort()
	var best Choice
	var bestRank rank
	for i := range formats {
		f := &formats[i]
		if f.VideoCodec == "none" || f.Height != 0 && (f.Height < p.MinHeight || f.Height > p.MaxHeight) || f.FPS > p.MaxFPS || f.FPS < 0 || f.HDR && !p.HDR || f.Bitrate < 0 || f.Bitrate > p.bits {
			continue
		}
		higher := cached && f.Height > p.TargetHeight
		lower := cached && f.Height > 0 && f.Height < p.TargetHeight
		if higher && p.CachedHigher == "download" || lower && p.CachedLower == "download" {
			continue
		}
		var a *resolver.Format
		if f.AudioCodec == "none" && hasAudio {
			remaining := p.bits - f.Bitrate
			if mode == "always" && remaining < 192000 {
				continue
			}
			a = aac.best(remaining)
			if a == nil && remaining >= 192000 {
				a = other.best(remaining)
			}
			if a == nil {
				continue
			}
		}
		c := Choice{Video: *f, Audio: a, Name: name, TargetHeight: p.TargetHeight, MaxHeight: p.MaxHeight, MaxBitrate: p.bits, Upgrade: lower && p.CachedLower == "upgrade", cached: cached}
		if c.MaxBitrate == math.MaxInt64 {
			c.MaxBitrate = 0
		}
		if !p.prepare(&c, player, mode, higher && p.CachedHigher == "transcode") {
			continue
		}
		r := p.rank(c)
		if best.Name == "" || slices.Compare(r[:], bestRank[:]) < 0 {
			best, bestRank = c, r
		}
	}
	if best.Name == "" {
		return Choice{}, incompatible
	}
	return best, nil
}

func codec(raw string) string {
	base, _, _ := strings.Cut(strings.ToLower(raw), ".")
	switch base {
	case "avc1", "avc3":
		return "h264"
	case "hvc1", "hev1", "h265":
		return "hevc"
	case "vp09":
		return "vp9"
	case "vp08":
		return "vp8"
	case "av01":
		return "av1"
	case "mp4a":
		return "aac"
	}
	return base
}

// Avoid a video × audio search on large extractor results. Search copyable
// audio first and only consider an encode when there is room for 192 kb/s.
type audioTracks []*resolver.Format

func (a audioTracks) sort() {
	slices.SortFunc(a, func(x, y *resolver.Format) int { return cmp.Compare(y.Bitrate, x.Bitrate) })
}

func (a audioTracks) best(remaining int64) *resolver.Format {
	i, _ := slices.BinarySearchFunc(a, remaining, func(f *resolver.Format, rate int64) int { return cmp.Compare(rate, f.Bitrate) })
	if i == len(a) {
		return nil
	}
	return a[i]
}

func (p profile) prepare(c *Choice, player, mode string, resize bool) bool {
	f := &c.Video
	v, a := codec(f.VideoCodec), codec(f.AudioCodec)
	if c.Audio != nil {
		a = codec(c.Audio.AudioCodec)
	}
	ext := strings.TrimPrefix(strings.ToLower(f.Ext), ".")
	manifest := f.Protocol == "m3u8" || f.Protocol == "dash" || ext == "m3u8" || ext == "mpd" || len(f.Fragments) != 0
	if !manifest && v == "" {
		switch ext {
		case "m4a", "aac", "wav", "mp3", "ogg", "opus", "flac":
			return false
		}
	}
	videoAllowed := v == "" || slices.Contains(p.VideoCodecs, v)
	audioAllowed := a == "" || a == "none" || slices.Contains(p.AudioCodecs, a)
	if mode != "always" && !resize && c.Audio == nil && !manifest && ext == "webm" && player != "avpro" && videoAllowed && audioAllowed &&
		(v == "" || v == "vp8" || v == "vp9" || v == "av1" && player == "web") && (a == "" || a == "none" || a == "vorbis" || a == "opus" && player == "web") {
		return true
	}
	// MP4 output is also the portable fallback for muxing and encoding.
	portable := manifest || ext == "mp4" || ext == "m4v"
	c.TranscodeVideo = mode == "always" || resize || !videoAllowed || !(v == "h264" || v == "" && portable)
	c.TranscodeAudio = a != "none" && (mode == "always" || !audioAllowed || !(a == "aac" || a == "" && portable))
	if mode == "never" && (c.TranscodeVideo || c.TranscodeAudio) || c.TranscodeVideo && !slices.Contains(p.VideoCodecs, "h264") || c.TranscodeAudio && !slices.Contains(p.AudioCodecs, "aac") {
		return false
	}
	c.Remux = !c.TranscodeVideo && !c.TranscodeAudio && (c.Audio != nil || !portable || manifest && player == "unity")
	return true
}

type rank [5]int64

func (p profile) rank(c Choice) rank {
	distance := int64(c.Video.Height - p.TargetHeight)
	if distance < 0 {
		distance = -distance
	}
	if c.Video.Height == 0 {
		distance = math.MaxInt64
	}
	var cost int64
	if c.TranscodeVideo {
		cost += 2
	}
	if c.TranscodeAudio {
		cost++
	}
	var remux int64
	if c.Remux {
		remux = 1
	}
	bitrate := c.Video.Bitrate
	if c.Audio != nil {
		bitrate += c.Audio.Bitrate
	}
	r := rank{distance, cost, remux, int64(c.Video.Height), -bitrate}
	if p.PreferNoTranscode {
		r[0], r[1] = r[1], r[0]
	}
	return r
}

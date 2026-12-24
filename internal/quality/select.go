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
	byName map[string]*profile
}

// Reuse the validated profiles for successive selections with the same configuration.
var last atomic.Pointer[profiles]

func parse(raw string) (map[string]*profile, error) {
	if p := last.Load(); p != nil && p.raw == raw {
		return p.byName, nil
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	start, err := dec.Token()
	if err != nil || start != json.Delim('{') {
		return nil, invalid
	}
	all := make(map[string]*profile)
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
		all[name] = &p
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
	Virtual                                        bool // candidate; both files still require range and index checks
	Name                                           string
	MinHeight, TargetHeight, MaxHeight             int
	MaxFPS                                         float64
	HDR                                            bool
	MaxBitrate                                     int64 // bits/s, zero for unlimited
	cached                                         bool
	profile                                        *profile
}

// AllowsCodec checks a manifest codec or comma-separated CODECS attribute.
// Unspecified codecs are left to probing; unknown declared ones are not.
func (c *Choice) AllowsCodec(raw string) bool {
	if raw == "" {
		return true
	}
	for item := range strings.SplitSeq(raw, ",") {
		v := codec(strings.TrimSpace(item))
		switch v {
		case "h264", "hevc", "vp8", "vp9", "av1":
			if !c.TranscodeVideo && (v != "h264" || !slices.Contains(c.profile.VideoCodecs, v)) {
				return false
			}
		case "aac", "opus", "vorbis", "mp3", "ac3", "eac3":
			if !c.TranscodeAudio && (v != "aac" || !slices.Contains(c.profile.AudioCodecs, v)) {
				return false
			}
		default:
			return false
		}
	}
	return true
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
	case c.Virtual:
		action = "virtual MP4 candidate"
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

// Use distinguishes interactive startup from a job that can wait for assembly.
type Use uint8

const (
	Playback Use = iota
	Download
	Cached
)

// Limits narrows a profile for one request. Zero ceilings add no restriction.
type Limits struct {
	MaxHeight           int
	MaxBitrate          int64 // bits/s, including audio
	Busy, Offline, Live bool
}

func Select(reg *settings.Values, formats []resolver.Format, player, requested, forced string, use Use) (Choice, error) {
	c, _, err := Choose(reg, formats, player, requested, forced, use, Limits{})
	return c, err
}

// Offline relaxes only download preferences, never playback or access limits.
func Offline(reg *settings.Values, formats []resolver.Format, player, requested, forced string) (Choice, error) {
	c, _, err := Choose(reg, formats, player, requested, forced, Cached, Limits{Offline: true})
	return c, err
}

// WithoutEncoder selects a compatible fallback before waiting for a worker.
func WithoutEncoder(reg *settings.Values, formats []resolver.Format, player, requested, forced string, use Use) (Choice, error) {
	c, _, err := Choose(reg, formats, player, requested, forced, use, Limits{Busy: true})
	return c, err
}

// Choose also returns the best distinct route requiring neither assembly,
// indexing nor encoding. An empty fallback.Name means there is no such route.
func Choose(reg *settings.Values, formats []resolver.Format, player, requested, forced string, use Use, limits Limits) (primary, fallback Choice, err error) {
	cached := use == Cached
	all, err := parse(reg.Get("quality.profiles"))
	if err != nil {
		return Choice{}, Choice{}, err
	}
	name := cmp.Or(forced, requested, reg.Get("quality.default"))
	selected := all[name]
	if selected == nil || requested != "" && all[requested] == nil {
		return Choice{}, Choice{}, api.Err(400, "invalid_quality", "Unknown quality profile")
	}
	if player != "avpro" && player != "unity" && player != "web" {
		return Choice{}, Choice{}, api.Err(400, "invalid_player", "Unknown player")
	}
	p := *selected
	if limits.MaxHeight > 0 {
		p.MaxHeight = min(p.MaxHeight, limits.MaxHeight)
		p.TargetHeight = min(p.TargetHeight, p.MaxHeight)
		if p.MaxHeight < p.MinHeight {
			return Choice{}, Choice{}, incompatible
		}
	}
	if limits.MaxBitrate > 0 {
		p.bits = min(p.bits, limits.MaxBitrate)
	}
	// Outgoing rates are stored in bytes/s. Leave one fifth free for peaks,
	// buffering and protocol overhead. Do not apply download limits to hits.
	for _, key := range []string{"bandwidth.upload", "bandwidth.stream"} {
		if n := reg.Int(key); n > 0 && n <= math.MaxInt64/32 {
			p.bits = min(p.bits, n*32/5)
		}
	}
	mode := reg.Get("transcode.mode")
	if limits.Busy {
		if mode == "always" {
			return Choice{}, Choice{}, incompatible
		}
		mode = "never"
	}
	if limits.Offline {
		p.CachedHigher, p.CachedLower = "accept", "accept"
	}
	game := use == Playback && player != "web"
	virtual := game && !limits.Live && mode != "always"
	var files, aac, other audioTracks
	// Non-game consumers can still use an intentionally silent source,
	// but must not silently drop an available soundtrack that exceeds limits.
	requireAudio := game
	for i := range formats {
		f := &formats[i]
		if f.AudioCodec == "none" {
			continue
		}
		requireAudio = true
		if f.VideoCodec != "none" || f.Bitrate < 0 || f.Bitrate > p.bits {
			continue
		}
		switch {
		case codec(f.AudioCodec) != "aac":
			other = append(other, f)
		case virtual && mp4File(f, true):
			files = append(files, f)
		default:
			aac = append(aac, f)
		}
	}
	files.sort()
	aac.sort()
	other.sort()
	var primaryRank, fallbackRank rank
	for i := range formats {
		f := &formats[i]
		if !p.allowsVideo(f) {
			continue
		}
		higher := cached && f.Height > p.TargetHeight
		lower := cached && f.Height > 0 && f.Height < p.TargetHeight
		if higher && p.CachedHigher == "download" || lower && p.CachedLower == "download" {
			continue
		}
		c := Choice{
			Video: *f, Name: name, profile: selected, MinHeight: p.MinHeight, TargetHeight: p.TargetHeight, MaxHeight: p.MaxHeight,
			MaxFPS: p.MaxFPS, HDR: p.HDR, MaxBitrate: p.bits, Upgrade: lower && p.CachedLower == "upgrade", cached: cached,
		}
		if f.AudioCodec == "none" && requireAudio {
			remaining := p.bits - f.Bitrate
			if mode == "always" && remaining < 192000 {
				continue
			}
			c.Audio = files.best(remaining)
			c.Virtual = c.Audio != nil && codec(f.VideoCodec) == "h264" && mp4File(f, false)
			if !c.Virtual {
				if a := aac.best(remaining); a != nil && (c.Audio == nil || a.Bitrate > c.Audio.Bitrate) {
					c.Audio = a
				}
			}
			if c.Audio == nil && remaining >= 192000 {
				c.Audio = other.best(remaining)
			}
			if c.Audio == nil {
				continue
			}
		}
		if c.MaxBitrate == math.MaxInt64 {
			c.MaxBitrate = 0
		}
		if !p.prepare(&c, player, mode, higher && p.CachedHigher == "transcode") {
			continue
		}
		if game && !c.Virtual && !c.ready() && (limits.Busy || limits.Live) {
			continue
		}
		r := p.rank(&c, game, player == "unity" || mode == "never")
		if game && player == "unity" && !limits.Live {
			// Prefer a higher frame rate only within an otherwise equal route.
			r[6], r[5] = r[5], -int64(f.FPS*1000)
		}
		if cached && player != "web" && lower && p.CachedHigher == "accept" {
			// Don't start an upgrade when a compatible target-or-better
			// file is already resident, even if the lower one is closer.
			r[0] = 1
		}
		if primary.Name == "" || slices.Compare(r[:], primaryRank[:]) < 0 {
			// A displaced direct route outranks every previous fallback.
			if primary.Name != "" && primary.ready() {
				fallback, fallbackRank = primary, primaryRank
			}
			primary, primaryRank = c, r
		} else if c.ready() && (fallback.Name == "" || slices.Compare(r[:], fallbackRank[:]) < 0) {
			fallback, fallbackRank = c, r
		}
	}
	if primary.Name == "" {
		return Choice{}, Choice{}, incompatible
	}
	return primary, fallback, nil
}

func (p *profile) allowsVideo(f *resolver.Format) bool {
	return f.VideoCodec != "none" && (f.Height == 0 || f.Height >= p.MinHeight && f.Height <= p.MaxHeight) &&
		f.FPS >= 0 && f.FPS <= p.MaxFPS && (!f.HDR || p.HDR) && f.Bitrate >= 0 && f.Bitrate <= p.bits
}

func sameTrack(a, b *resolver.Format) bool {
	return a == b || a.URL != "" && a.URL == b.URL || a.ID != "" && a.ID == b.ID
}

// LowerVirtual ranks only distinct, lower split MP4s above a ready alternative.
// Both tracks must be copyable under the primary's effective playback limits.
func (c *Choice) LowerVirtual(formats []resolver.Format, above int, audioFailed bool) Choice {
	if (!c.Virtual && !c.ready()) || c.Video.Height <= max(above, c.MinHeight) ||
		!slices.Contains(c.profile.VideoCodecs, "h264") || !slices.Contains(c.profile.AudioCodecs, "aac") {
		return Choice{}
	}
	p := *c.profile
	p.MaxHeight, p.TargetHeight = c.MaxHeight, c.TargetHeight
	if c.MaxBitrate > 0 {
		p.bits = c.MaxBitrate
	}
	var files audioTracks
	for i := range formats {
		f := &formats[i]
		if f.VideoCodec == "none" && f.Bitrate >= 0 && f.Bitrate <= p.bits && codec(f.AudioCodec) == "aac" &&
			mp4File(f, true) && (!audioFailed || c.Audio == nil || !sameTrack(f, c.Audio)) {
			files = append(files, f)
		}
	}
	files.sort()
	var best Choice
	var bestRank rank
	for i := range formats {
		f := &formats[i]
		if f.Height <= above || f.Height >= c.Video.Height || f.AudioCodec != "none" || sameTrack(f, &c.Video) ||
			!p.allowsVideo(f) || codec(f.VideoCodec) != "h264" || !mp4File(f, false) {
			continue
		}
		a := files.best(p.bits - f.Bitrate)
		if a == nil {
			continue
		}
		next := *c
		next.Video, next.Audio = *f, a
		next.Virtual, next.Remux = true, true
		r := p.rank(&next, true, false)
		if best.Name == "" || slices.Compare(r[:], bestRank[:]) < 0 {
			best, bestRank = next, r
		}
	}
	return best
}

func (c *Choice) ready() bool {
	return !c.Remux && !c.TranscodeVideo && !c.TranscodeAudio
}

func mp4File(f *resolver.Format, audio bool) bool {
	if (f.Protocol != "http" && f.Protocol != "https") || len(f.Fragments) != 0 {
		return false
	}
	ext := strings.TrimPrefix(strings.ToLower(f.Ext), ".")
	return ext == "mp4" || audio && ext == "m4a" || !audio && ext == "m4v"
}

func isManifest(f *resolver.Format, ext string) bool {
	return f.Protocol == "m3u8" || f.Protocol == "dash" || ext == "m3u8" || ext == "mpd" || len(f.Fragments) != 0
}

func codec(raw string) string {
	base, suffix, _ := strings.Cut(strings.ToLower(raw), ".")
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
	case "ac-3":
		return "ac3"
	case "ec-3":
		return "eac3"
	case "mp4a":
		object, _, _ := strings.Cut(suffix, ".")
		switch object {
		case "", "40", "66", "67", "68":
			return "aac"
		case "69", "6b":
			return "mp3"
		}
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

func (p *profile) prepare(c *Choice, player, mode string, resize bool) bool {
	f := &c.Video
	v, a := codec(f.VideoCodec), codec(f.AudioCodec)
	if c.Audio != nil {
		a = codec(c.Audio.AudioCodec)
	}
	ext := strings.TrimPrefix(strings.ToLower(f.Ext), ".")
	manifest := isManifest(f, ext)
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

// UnityRank compares actual outputs, not extractor promises. The input
// selector has already applied profile limits and ranked within each tier.
func UnityRank(route string, height int) int {
	switch route {
	case "progressive_mp4", "virtual_mp4", "cache":
		if height >= 720 {
			return 0
		}
		return 2
	case "lazy_mp4":
		if height >= 720 {
			return 1
		}
		return 3
	default:
		return 4
	}
}

type rank [7]int64

func (p *profile) rank(c *Choice, game, assemble bool) rank {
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
	r := rank{0, distance, cost, remux, int64(c.Video.Height), -bitrate}
	if game {
		// Compare quality first among routes that can start progressively.
		// A full-file assembly is a last resort, even when it only copies.
		switch {
		case c.Virtual:
			r[3] = 2
		case !c.ready():
			r[3] = 3
			if assemble {
				r[0] = 1
			}
		case isManifest(&c.Video, strings.TrimPrefix(strings.ToLower(c.Video.Ext), ".")):
			r[3] = 1
		}
	}
	if p.PreferNoTranscode {
		r[1], r[2] = r[2], r[1]
	}
	return r
}

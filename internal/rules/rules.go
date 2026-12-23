// Package rules applies the same offline policy to inspection, cache hits and resolution.
package rules

import (
	"cmp"
	"encoding/json"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"vrcvh/internal/api"
)

type Input struct {
	URL            string `json:"-"`
	Client, Player string
	Meta           *Metadata
}

type Metadata struct {
	Extractor, VideoID, ChannelID, Uploader, Protocol string
	Duration                                          float64
	Size                                              int64
	Height                                            int
	Live, Short                                       bool
}

type Decision struct {
	URL          string   `json:"-"`
	Action       string   `json:"action"`
	LocalID      string   `json:"local_id,omitempty"`
	Proxy        string   `json:"proxy,omitempty"`
	Cookies      string   `json:"cookies,omitempty"`
	Quality      string   `json:"quality,omitempty"`
	Mode         string   `json:"mode,omitempty"`
	Policy       string   `json:"policy,omitempty"`
	MaxHeight    int      `json:"max_height,omitempty"`
	MaxBitrate   int64    `json:"max_bitrate,omitempty"`
	AutoDuration int64    `json:"auto_duration,omitempty"`
	AutoSize     int64    `json:"auto_size,omitempty"`
	Matches      []string `json:"matches"`
}

type Rule struct {
	Name         string `json:"name"`
	Priority     int    `json:"priority,omitempty"`
	Match        Match  `json:"match"`
	Action       string `json:"action,omitempty"`
	RewriteURL   string `json:"rewrite_url,omitempty"`
	RewriteHost  string `json:"rewrite_host,omitempty"`
	LocalID      string `json:"local_id,omitempty"`
	Proxy        string `json:"proxy,omitempty"`
	Cookies      string `json:"cookies,omitempty"`
	Quality      string `json:"quality,omitempty"`
	Mode         string `json:"mode,omitempty"`
	Policy       string `json:"policy,omitempty"`
	MaxHeight    int    `json:"max_height,omitempty"`
	MaxBitrate   int64  `json:"max_bitrate,omitempty"`
	AutoDuration int64  `json:"auto_duration,omitempty"`
	AutoSize     int64  `json:"auto_size,omitempty"`
}

type Match struct {
	ExactURL    string   `json:"exact_url,omitempty"`
	Host        string   `json:"host,omitempty"`
	Domains     []string `json:"domains,omitempty"`
	Glob        string   `json:"glob,omitempty"`
	Regex       string   `json:"regex,omitempty"`
	Client      string   `json:"client,omitempty"`
	Player      string   `json:"player,omitempty"`
	Extractor   string   `json:"extractor,omitempty"`
	VideoID     string   `json:"video_id,omitempty"`
	ChannelID   string   `json:"channel_id,omitempty"`
	Uploader    string   `json:"uploader,omitempty"`
	Protocol    string   `json:"protocol,omitempty"`
	DurationGT  *float64 `json:"duration_gt,omitempty"`
	DurationLT  *float64 `json:"duration_lt,omitempty"`
	SizeGT      *int64   `json:"size_gt,omitempty"`
	SizeLT      *int64   `json:"size_lt,omitempty"`
	HeightGT    *int     `json:"height_gt,omitempty"`
	HeightLT    *int     `json:"height_lt,omitempty"`
	Live        *bool    `json:"live,omitempty"`
	VOD         *bool    `json:"vod,omitempty"`
	Short       *bool    `json:"short,omitempty"`
	glob, regex *regexp.Regexp
}

func (m *Match) requiresMeta() bool {
	return m.ChannelID != "" || m.Uploader != "" || m.Protocol != "" || m.DurationGT != nil || m.DurationLT != nil || m.SizeGT != nil || m.SizeLT != nil || m.HeightGT != nil || m.HeightLT != nil || m.Live != nil || m.VOD != nil || m.Short != nil
}

var identifier = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}$`)

func oneOf(v string, options ...string) bool { return v == "" || slices.Contains(options, v) }

func validRange[T int | int64 | float64](lo, hi *T) bool {
	return (lo == nil || *lo >= 0) && (hi == nil || *hi > 0) && (lo == nil || hi == nil || *lo < *hi)
}

func (r *Rule) prepare() bool {
	m := &r.Match
	for _, v := range []string{r.Proxy, r.Cookies, r.LocalID, r.Quality} {
		if v != "" && !identifier.MatchString(v) {
			return false
		}
	}
	if !identifier.MatchString(r.Name) || !oneOf(r.Action, "allow", "deny", "serve_local", "cache_only", "rewrite") || !oneOf(r.Mode, "temporary", "persistent") || !oneOf(r.Policy, "auto", "always", "partial", "never", "manual") || !oneOf(m.Player, "unity", "avpro", "web") || r.MaxHeight < 0 || r.MaxBitrate < 0 || r.AutoDuration < 0 || r.AutoSize < 0 {
		return false
	}
	if (r.LocalID != "") != (r.Action == "serve_local") || (r.RewriteHost != "" && r.RewriteURL != "") || (r.Action == "rewrite") != (r.RewriteHost != "" || r.RewriteURL != "") {
		return false
	}
	if m.requiresMeta() && (r.Proxy != "" || r.Cookies != "" || r.Action == "rewrite" || r.Action == "serve_local") {
		return false
	}
	if !validRange(m.DurationGT, m.DurationLT) || !validRange(m.SizeGT, m.SizeLT) || !validRange(m.HeightGT, m.HeightLT) || (m.Live != nil && m.VOD != nil && *m.Live == *m.VOD) {
		return false
	}
	for _, s := range []*string{&m.ExactURL, &r.RewriteURL} {
		if *s == "" {
			continue
		}
		if Secret(*s) {
			return false
		}
		*s, _ = Normalize(*s)
	}
	for _, s := range []*string{&m.Host, &r.RewriteHost} {
		if *s == "" {
			continue
		}
		h, ok := hostname(*s)
		if !ok {
			return false
		}
		*s = h
	}
	if m.Domains != nil && len(m.Domains) == 0 {
		return false
	}
	for i, s := range m.Domains {
		h, ok := hostname(s)
		if !ok {
			return false
		}
		m.Domains[i] = h
	}
	if len(m.Glob) > 4096 || len(m.Regex) > 4096 {
		return false
	}
	if m.Glob != "" {
		s := strings.NewReplacer(`\*`, ".*", `\?`, ".").Replace(regexp.QuoteMeta(m.Glob))
		re, err := regexp.Compile("^" + s + "$")
		if err != nil {
			return false
		}
		m.glob = re
	}
	if m.Regex != "" {
		re, err := regexp.Compile(m.Regex)
		if err != nil {
			return false
		}
		m.regex = re
	}
	return true
}

// Parse validates and compiles rules once. Stable sorting preserves tie order.
func Parse(raw string) ([]Rule, error) {
	bad := api.Err(400, "invalid_rules", "Invalid source rules")
	var rules []Rule
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&rules) != nil || rules == nil || d.Decode(new(any)) != io.EOF {
		return nil, bad
	}
	seen := make(map[string]bool, len(rules))
	for i := range rules {
		r := &rules[i]
		if !r.prepare() || seen[r.Name] {
			return nil, bad
		}
		seen[r.Name] = true
	}
	slices.SortStableFunc(rules, func(a, b Rule) int {
		return cmp.Compare(a.Priority, b.Priority)
	})
	return rules, nil
}

func within[T int | int64 | float64](v T, lo, hi *T) bool {
	return lo == nil && hi == nil || v > 0 && (lo == nil || v > *lo) && (hi == nil || v < *hi)
}

func (m *Match) matches(raw, host, extractor, id string, in Input, meta *Metadata) bool {
	if m.Client != "" && m.Client != in.Client || m.Player != "" && m.Player != in.Player || m.Host != "" && m.Host != host || m.ExactURL != "" && m.ExactURL != raw {
		return false
	}
	if len(m.Domains) > 0 && !slices.ContainsFunc(m.Domains, func(s string) bool { return host == s || strings.HasSuffix(host, "."+s) }) {
		return false
	}
	if m.glob != nil && !m.glob.MatchString(raw) || m.regex != nil && !m.regex.MatchString(raw) {
		return false
	}
	if meta != nil {
		if meta.Extractor != "" {
			extractor = meta.Extractor
		}
		if meta.VideoID != "" {
			id = meta.VideoID
		}
	}
	if m.Extractor != "" && !strings.EqualFold(m.Extractor, extractor) || m.VideoID != "" && m.VideoID != id {
		return false
	}
	if meta == nil {
		return !m.requiresMeta()
	}
	return (m.ChannelID == "" || m.ChannelID == meta.ChannelID) && (m.Uploader == "" || m.Uploader == meta.Uploader) && (m.Protocol == "" || m.Protocol == meta.Protocol) &&
		(m.Live == nil || *m.Live == meta.Live) && (m.VOD == nil || *m.VOD != meta.Live) && (m.Short == nil || *m.Short == meta.Short) &&
		within(meta.Duration, m.DurationGT, m.DurationLT) && within(meta.Size, m.SizeGT, m.SizeLT) && within(meta.Height, m.HeightGT, m.HeightLT)
}

func (d *Decision) apply(r *Rule, static bool) {
	if d.Action != "deny" && r.Action != "" && (static || r.Action != "rewrite" && r.Action != "serve_local") {
		d.Action = r.Action
		d.LocalID = r.LocalID
	}
	if static {
		if r.Proxy != "" {
			d.Proxy = r.Proxy
		}
		if r.Cookies != "" {
			d.Cookies = r.Cookies
		}
	}
	if r.Quality != "" {
		d.Quality = r.Quality
	}
	if r.Mode != "" {
		d.Mode = r.Mode
	}
	if r.Policy != "" {
		d.Policy = r.Policy
	}
	if r.MaxHeight != 0 {
		d.MaxHeight = r.MaxHeight
	}
	if r.MaxBitrate != 0 {
		d.MaxBitrate = r.MaxBitrate
	}
	if r.AutoSize != 0 {
		d.AutoSize = r.AutoSize
	}
	if r.AutoDuration != 0 {
		d.AutoDuration = r.AutoDuration
	}
}

// Evaluate consumes a parsed list. Rewrites restart with a clean policy; only the
// audit trail survives. An extractor discovered on the network cannot reroute it.
func Evaluate(list []Rule, defaultAction string, in Input) (Decision, error) {
	raw, err := Normalize(in.URL)
	if err != nil {
		return Decision{}, err
	}
	if defaultAction != "allow" && defaultAction != "deny" {
		return Decision{}, api.Err(400, "invalid_action", "Invalid default action")
	}
	var visited [6]string
	matches := []string{}
	for hop := range visited {
		if slices.Contains(visited[:hop], raw) {
			break
		}
		visited[hop] = raw
		u, _ := url.Parse(raw)
		id := youtube(u)
		extractor := ""
		if id != "" {
			extractor = "youtube"
		}
		d := Decision{URL: raw, Matches: matches}
		var rewrite *Rule
		for i := range list {
			r := &list[i]
			if r.Match.matches(raw, u.Hostname(), extractor, id, in, nil) {
				d.Matches = append(d.Matches, r.Name)
				d.apply(r, true)
				if r.Action == "rewrite" {
					rewrite = r
				}
			}
		}
		if d.Action == "" {
			d.Action = defaultAction
		}
		if d.Action == "rewrite" {
			matches = d.Matches
			raw = rewrite.RewriteURL
			if raw == "" {
				h := rewrite.RewriteHost
				if strings.Contains(h, ":") {
					h = "[" + h + "]"
				}
				if port := u.Port(); port != "" {
					h += ":" + port
				}
				u.Host = h
				raw = u.String()
			}
			continue
		}
		if in.Meta != nil && d.Action != "deny" {
			// Replay in priority order, not metadata-last. Preserve known-ID
			// matches even when the extractor reports a different canonical ID.
			d.Matches = matches
			for i := range list {
				r := &list[i]
				static := r.Match.matches(raw, u.Hostname(), extractor, id, in, nil)
				if static || r.Match.matches(raw, u.Hostname(), extractor, id, in, in.Meta) {
					d.Matches = append(d.Matches, r.Name)
					d.apply(r, static)
				}
			}
		}
		if d.Action == "deny" {
			return Decision{URL: raw, Action: "deny", Matches: d.Matches}, api.Err(403, "denied", "Source denied by policy")
		}
		return d, nil
	}
	return Decision{Matches: matches}, api.Err(422, "rewrite_loop", "Source rewrite loop or too many rewrites")
}

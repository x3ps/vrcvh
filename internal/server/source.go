package server

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"vrcvh/internal/api"
	"vrcvh/internal/config"
	"vrcvh/internal/credentials"
	"vrcvh/internal/egress"
	"vrcvh/internal/observe"
	"vrcvh/internal/quality"
	"vrcvh/internal/resolver"
	"vrcvh/internal/rules"
)

type sourcePlan struct {
	Input     rules.Input
	Decision  rules.Decision
	Selection credentials.Selection
	Host      string
}
type upstream struct {
	sourcePlan
	Source        resolver.Source
	Client        *http.Client
	Route         *egress.Route
	Exit          string
	verifyStart   bool
	indexDeadline time.Time
}

// Each transfer consumes its route, even on failure. A backup may reuse the
// extraction and filtered jar, but gets a fresh client on the same exit.
func (s *Server) nextAttempt(up *upstream) (*upstream, error) {
	p, err := s.plan(up.Input)
	if err != nil {
		return nil, err
	}
	if p.Decision.Action != "allow" || p.Decision.URL != up.Decision.URL || p.Decision.Proxy != up.Decision.Proxy ||
		p.Selection.Scope != up.Selection.Scope || p.Selection.Generation != up.Selection.Generation || !s.Credentials.Valid(up.Selection.Scope) {
		return nil, missing()
	}
	for _, profile := range s.policy.routes[p.Decision.Proxy] {
		if profile.Name != up.Exit {
			continue
		}
		route, err := s.newRoute(profile, s.policy.secrets[profile.Name])
		if err != nil {
			return nil, err
		}
		backup := *up
		backup.Route = route
		backup.Client = route.Client(up.Client.Jar)
		return &backup, nil
	}
	return nil, missing()
}

func (up *upstream) exitKey() string { return up.Decision.Proxy + "\x00" + up.Exit }

func (s *Server) invalidate(up *upstream) {
	if up != nil && up.Source.Extractor != "direct" {
		s.resolver.Invalidate(up.Decision.URL, up.exitKey(), up.Selection)
	}
}

type policy struct {
	rules     []rules.Rule
	routes    map[string][]egress.Profile
	secrets   map[string]string
	qualities []string
}

func (p policy) hasQuality(name string) bool {
	_, ok := slices.BinarySearch(p.qualities, name)
	return ok
}

// ValidateConfig runs the same policy checks as startup without opening storage.
func ValidateConfig(c config.Config) error {
	_, err := preparePolicy(c)
	return err
}

func preparePolicy(c config.Config) (policy, error) {
	var p policy
	values := c.Settings
	list, err := rules.Parse(values.Get("rules"))
	if err != nil {
		return p, err
	}
	profiles, err := egress.Parse(values.Get("proxies"))
	if err != nil {
		return p, err
	}
	raw := values.Get("quality.profiles")
	if err := quality.Validate(raw); err != nil {
		return p, err
	}
	var names map[string]struct{}
	if err := json.Unmarshal([]byte(raw), &names); err != nil {
		return p, err
	}
	p.rules = list
	p.qualities = slices.Sorted(maps.Keys(names))
	p.routes = make(map[string][]egress.Profile)
	invalid := api.Err(400, "invalid_reference", "unknown rule, profile or proxy reference")
	check := func(proxy, cookies, q string) error {
		if proxy != "" && p.routes[proxy] == nil {
			routes, err := egress.Routes(profiles, proxy)
			if err != nil {
				return invalid
			}
			p.routes[proxy] = routes
		}
		if cookies != "" && cookies != "none" {
			if _, ok := c.Profiles[cookies]; !ok {
				return invalid
			}
		}
		if q != "" && !p.hasQuality(q) {
			return invalid
		}
		return nil
	}
	if err = check(values.Get("proxy.default"), values.Get("cookies.default"), values.Get("quality.default")); err != nil {
		return policy{}, err
	}
	for _, rule := range list {
		if err = check(rule.Proxy, rule.Cookies, rule.Quality); err != nil {
			return policy{}, err
		}
	}
	p.secrets, err = proxySecrets(profiles)
	return p, err
}

func (s *Server) decide(input rules.Input) (rules.Decision, error) {
	values := s.C.Settings
	d, err := rules.Evaluate(s.policy.rules, values.Get("access.default_action"), input)
	if err != nil {
		return d, err
	}
	if d.Proxy == "" {
		d.Proxy = values.Get("proxy.default")
	}
	if d.Cookies == "" {
		d.Cookies = values.Get("cookies.default")
	}
	if mode := values.Get("cache.mode"); d.Mode == "" || mode == "temporary" {
		d.Mode = mode
	}
	if d.Policy == "" {
		d.Policy = values.Get("cache.policy")
	}
	return d, nil
}
func (s *Server) plan(input rules.Input) (sourcePlan, error) {
	p := sourcePlan{Input: input}
	d, err := s.decide(input)
	p.Decision = d
	if err != nil {
		return p, err
	}
	dest, err := url.Parse(d.URL)
	if err != nil {
		return p, api.Err(400, "invalid_url", "invalid destination")
	}
	p.Host = dest.Hostname()
	sel, err := s.Credentials.Select(p.Host, d.Cookies)
	if err != nil {
		return p, err
	}
	if sel.Scope == "public" && (rules.Secret(d.URL) || rules.Secret(input.URL)) {
		sel.Scope = "private"
	}
	p.Selection = sel
	return p, nil
}

// Use a probed copy for the selected format. Extractor results may be shared
// by other viewers, whose choices and limits are independent.
func sourceMetadata(src resolver.Source, raw string, probed *resolver.Format) *rules.Metadata {
	m := &rules.Metadata{Extractor: src.Extractor, VideoID: src.VideoID, ChannelID: src.ChannelID, Uploader: src.Uploader, Duration: src.Duration, Live: src.Live, Short: strings.Contains(raw, "/shorts/")}
	for i := range src.Formats {
		f := &src.Formats[i]
		if probed != nil && f.ID == probed.ID && f.URL == probed.URL {
			f = probed
		}
		h := f.Height
		if f.Progressive && f.ProgressiveHeight > 0 {
			h = f.ProgressiveHeight
		}
		if h >= m.Height {
			m.Height, m.Size, m.Protocol = h, f.Size, f.Protocol
		}
	}
	return m
}

func (s *Server) extract(ctx context.Context, p sourcePlan, playlist string) (*upstream, []string, error) {
	if p.Decision.Action == "serve_local" || p.Decision.Action == "cache_only" {
		return nil, nil, api.Err(404, "cache_miss", "no matching cached variant")
	}
	sel := p.Selection
	if sel.Browser != "" {
		var err error
		sel, err = s.resolver.Browser(ctx, sel)
		if err != nil {
			return nil, nil, err
		}
		p.Selection = sel
	}
	var last error
	for _, profile := range s.policy.routes[p.Decision.Proxy] {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		route, err := s.newRoute(profile, s.policy.secrets[profile.Name])
		if err != nil {
			last = err
			continue
		}
		jar, err := sel.Jar()
		if err != nil {
			route.Close()
			return nil, nil, err
		}
		remote := &upstream{sourcePlan: p, Client: route.Client(jar), Route: route, Exit: profile.Name}
		if playlist != "" {
			var items []string
			items, err = s.resolver.Playlist(ctx, p.Decision.URL, playlist, route, sel)
			route.Close()
			if err == nil {
				return nil, items, nil
			}
		} else {
			end := observe.Start(ctx, "source")
			var exit string
			if p.Input.Client == "wrapper" {
				exit = remote.exitKey()
			}
			index := *remote.Client
			index.Transport = segmentTransport{s: s, base: index.Transport, flow: remote.flow(), scope: sel.Scope}
			remote.Source, err = s.resolver.Discover(ctx, p.Decision.URL, remote.Client, &index, route, sel, exit)
			end(err)
			if ctx.Err() != nil {
				route.Close()
				return nil, nil, ctx.Err()
			}
			if err == nil {
				input := p.Input
				input.Meta = sourceMetadata(remote.Source, p.Decision.URL, nil)
				remote.Input = input
				remote.Decision, err = s.decide(input)
				if err == nil && remote.Decision.URL == p.Decision.URL && remote.Decision.Action == "allow" &&
					remote.Decision.Proxy == p.Decision.Proxy && remote.Decision.Cookies == p.Decision.Cookies && s.Credentials.Valid(sel.Scope) {
					return remote, nil, nil
				}
				route.Close()
				if err == nil {
					err = api.Err(403, "denied", "source unavailable under current policy")
				}
				return nil, nil, err
			}
			route.Close()
		}
		var status *api.Error
		if errors.As(err, &status) && status.Status < 500 {
			return nil, nil, err
		}
		if sel.Profile != "" {
			return nil, nil, api.Err(403, "credentials_required", "selected profile unavailable")
		}
		last = err
	}
	if last == nil {
		last = api.Err(502, "upstream", "no available route")
	}
	return nil, nil, last
}
func (s *Server) inspect(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		URL     string `json:"url"`
		Player  string `json:"player"`
		Resolve bool   `json:"resolve"`
	}
	if err := api.Decode(r, &in); err != nil {
		return err
	}
	if in.Player == "" {
		in.Player = "avpro"
	}
	input := rules.Input{URL: in.URL, Client: "cli", Player: in.Player}
	d, err := s.decide(input)
	if err != nil {
		return err
	}
	result := map[string]any{"action": d.Action, "matches": d.Matches, "mode": d.Mode, "policy": d.Policy, "quality": d.Quality, "reason": "static policy"}
	result["proxy"] = d.Proxy
	result["cookies"] = d.Cookies
	if in.Resolve {
		p, err := s.plan(input)
		if err != nil {
			return err
		}
		up, _, err := s.extract(r.Context(), p, "")
		if err != nil {
			return err
		}
		defer up.Route.Close()
		result["matches"] = up.Decision.Matches
		result["action"] = up.Decision.Action
		result["quality"] = up.Decision.Quality
		result["mode"] = up.Decision.Mode
		result["policy"] = up.Decision.Policy
		result["formats"] = len(up.Source.Formats)
		result["live"] = up.Source.Live
		choice, _, err := s.choices(up.Source.Formats, api.ResolveRequest{Player: in.Player}, up.Decision, quality.Playback, false, up.Source.Live)
		if err != nil {
			return err
		}
		if err := verifiedHeight(&choice); err != nil {
			return err
		}
		result["quality"] = choice.Name
		result["reason"] = quality.Describe(choice)
		result["stage"] = "preliminary"
		if choice.Video.Height > 0 {
			result["height"] = choice.Video.Height
		}
		result["route"] = s.candidateRoute(up, choice)
	}
	api.JSON(w, 200, result)
	return nil
}

func (s *Server) candidateRoute(up *upstream, choice quality.Choice) string {
	switch {
	case choice.Virtual:
		return "virtual_mp4"
	case !processed(choice):
		return "direct"
	case segmented(choice.Video) && choice.Audio == nil && !choice.TranscodeVideo && !choice.TranscodeAudio && up.Input.Player != "unity":
		return "native_hls"
	case up.Input.Player != "unity" && up.Source.Duration > 0 && s.C.Settings.Get("transcode.mode") != "never":
		return "ffmpeg_hls"
	default:
		return "assembled_mp4"
	}
}

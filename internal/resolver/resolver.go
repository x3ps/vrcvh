// Package resolver discovers media. Its results are internal capabilities, not API DTOs.
package resolver

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"vrcvh/internal/api"
	"vrcvh/internal/config"
	"vrcvh/internal/credentials"
	"vrcvh/internal/egress"
	"vrcvh/internal/observe"
	"vrcvh/internal/rules"
)

type Resolver struct {
	flights extractionPool
	tools   config.Tools
	temp    string
}

func New(tools config.Tools, temp string) *Resolver { return &Resolver{tools: tools, temp: temp} }

type Source struct {
	Title, Extractor, VideoID, ChannelID, Uploader string
	Thumbnail                                      string `json:"-"`
	Duration                                       float64
	Live                                           bool
	Formats                                        []Format
	ExpiresAt                                      time.Time
}

type Format struct {
	ID, VideoCodec, AudioCodec, Ext, Protocol, Language string
	URL, ETag                                           string `json:"-"`
	Width, Height                                       int
	FPS                                                 float64
	Bitrate, Size                                       int64
	HDR, Seekable                                       bool
	Progressive                                         bool
	ProgressiveHeight                                   int
	Prefix                                              []byte      `json:"-"` // immutable validated 206 body
	Headers                                             http.Header `json:"-"`
	Fragments                                           []Fragment  `json:"-"`
	Manifest                                            []byte      `json:"-"`
}

type Fragment struct {
	URL      string `json:"-"`
	Duration float64
}

var (
	unsupported = api.Err(422, "unsupported_format", "Source has no supported media format")
	required    = api.Err(403, "credentials_required", "Selected credentials are unavailable or were refused")
	upstream    = api.Err(502, "upstream", "Could not obtain media information")
	invalidURL  = api.Err(400, "invalid_url", "Expected an HTTP or HTTPS URL")
)

// A cancelled body read or subprocess can report a transport or exit error
// instead of the request's cancellation or deadline.
func stageError(ctx context.Context, err error) error {
	if cause := ctx.Err(); cause != nil {
		return cause
	}
	return err
}

func webURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return nil
	}
	return u
}

func (s *Source) expiry() {
	// Refresh signed formats before the earliest advertised expiry. Many CDNs
	// omit a timestamp; never retain an extractor result indefinitely.
	s.ExpiresAt = time.Now().Add(time.Hour)
	for _, f := range s.Formats {
		s.checkExpiry(f.URL)
		for _, frag := range f.Fragments {
			s.checkExpiry(frag.URL)
		}
	}
}

func (s *Source) checkExpiry(raw string) {
	if !strings.Contains(raw, "?") {
		return
	}
	u := webURL(raw)
	if u == nil {
		return
	}
	for key, vals := range u.Query() {
		switch strings.ToLower(key) {
		case "expire", "expires", "exp":
			for _, value := range vals {
				n, err := strconv.ParseInt(value, 10, 64)
				if t := time.Unix(n, 0); err == nil && n > 0 && t.Before(s.ExpiresAt) {
					s.ExpiresAt = t
				}
			}
		}
	}
}

func (r *Resolver) Resolve(ctx context.Context, raw string, client *http.Client, route *egress.Route, sel credentials.Selection) (Source, error) {
	return r.Discover(ctx, raw, client, client, route, sel, "")
}

// Discover keeps the initial page check separate from the metered MP4 index
// request. Only playback supplies an exit key to reuse extractor metadata.
func (r *Resolver) Discover(ctx context.Context, raw string, client, index *http.Client, route *egress.Route, sel credentials.Selection, exit string) (Source, error) {
	if webURL(raw) == nil {
		return Source{}, invalidURL
	}
	if sel.Browser != "" || sel.Profile != "" && len(sel.Cookies) == 0 {
		return Source{}, required
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	// Only exact normalised video aliases can bypass file sniffing. The
	// extractor still uses the selected route's checked proxy for every hop.
	if kind, id := rules.Known(raw); kind != "youtube" || id == "" || route == nil {
		end := observe.Start(ctx, "page")
		src, direct, err := probe(ctx, raw, client, index, len(sel.Cookies) > 0)
		err = stageError(ctx, err)
		end(err)
		if err != nil {
			return Source{}, err
		}
		if direct {
			src.expiry()
			return src, nil
		}
	}
	if route == nil {
		return Source{}, upstream
	}
	end := observe.Start(ctx, "extractor")
	var src Source
	var err error
	if exit != "" {
		src, err = r.shared(ctx, raw, exit, route, sel)
	} else {
		src, err = r.extractSource(ctx, raw, route, sel)
	}
	err = stageError(ctx, err)
	end(err)
	if err != nil {
		return Source{}, err
	}
	return src, nil
}

// Playlist expands only the requested interval. Keep order, duplicate entries
// and missing URLs (empty string) so callers can report per-item decisions.
func (r *Resolver) Playlist(ctx context.Context, raw, items string, route *egress.Route, sel credentials.Selection) ([]string, error) {
	if webURL(raw) == nil {
		return nil, invalidURL
	}
	if items == "" {
		items = "1-50"
	}
	first, last, ok := strings.Cut(items, "-")
	if !ok {
		last = first
	}
	a, errA := strconv.ParseUint(first, 10, 31)
	b, errB := strconv.ParseUint(last, 10, 31)
	if errA != nil || errB != nil || a == 0 || b < a || b-a >= 1000 {
		return nil, api.Err(400, "invalid_items", "Choose a positive interval of at most 1000 items")
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	info, err := r.extract(ctx, raw, items, route, sel)
	if err != nil {
		return nil, err
	}
	if len(info.Entries) == 0 || len(info.Entries) > int(b-a+1) {
		return nil, unsupported
	}
	urls := make([]string, len(info.Entries))
	for i, e := range info.Entries {
		// Embedded videos can all share the playlist's webpage_url.
		// Do not queue that page recursively in place of each item.
		if e.WebpageURL != raw && webURL(e.WebpageURL) != nil {
			urls[i] = e.WebpageURL
		} else if e.URL != raw && webURL(e.URL) != nil {
			urls[i] = e.URL
		} else {
			for j := len(e.Formats) - 1; j >= 0; j-- {
				if u := e.Formats[j].URL; u != raw && webURL(u) != nil {
					urls[i] = u
					break
				}
			}
		}
	}
	return urls, nil
}

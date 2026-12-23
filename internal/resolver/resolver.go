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
)

type Resolver struct {
	tools config.Tools
	temp  string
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
		u := webURL(f.URL)
		if u == nil {
			continue
		}
		for key, vals := range u.Query() {
			switch strings.ToLower(key) {
			case "expire", "expires", "exp":
				n, err := strconv.ParseInt(vals[0], 10, 64)
				if t := time.Unix(n, 0); err == nil && n > 0 && t.Before(s.ExpiresAt) {
					s.ExpiresAt = t
				}
			}
		}
	}
}

func (r *Resolver) Resolve(ctx context.Context, raw string, client *http.Client, route *egress.Route, sel credentials.Selection) (Source, error) {
	if webURL(raw) == nil {
		return Source{}, invalidURL
	}
	if sel.Browser != "" || sel.Profile != "" && len(sel.Cookies) == 0 {
		return Source{}, required
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	src, direct, err := probe(ctx, raw, client, len(sel.Cookies) > 0)
	if err != nil {
		return Source{}, err
	}
	if !direct {
		info, err := r.extract(ctx, raw, "", route, sel)
		if err != nil {
			return Source{}, err
		}
		src, err = info.source()
		if err != nil {
			return Source{}, err
		}
	}
	src.expiry()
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

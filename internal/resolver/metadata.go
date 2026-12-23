package resolver

import (
	"net/http"
	"net/url"
	"strconv"

	"golang.org/x/net/http/httpguts"
)

// Decode a small subset of the extractor's internal info dictionary. In
// particular, never propagate raw cookie/header strings to API responses.
type result struct {
	track
	ID, Title, Extractor, Thumbnail, Uploader string
	ChannelID                                 string `json:"channel_id"`
	Duration                                  float64
	IsLive                                    bool `json:"is_live"`
	Formats                                   []track
	Entries                                   []struct {
		URL        string
		WebpageURL string `json:"webpage_url"`
		Formats    []struct{ URL string }
	}
}

type track struct {
	URL, Ext, Protocol, Vcodec, Acodec, Language string
	FormatID                                     string `json:"format_id"`
	ManifestURL                                  string `json:"manifest_url"`
	FragmentBase                                 string `json:"fragment_base_url"`
	Range                                        string `json:"dynamic_range"`
	DRM                                          any    `json:"has_drm"`
	Width, Height                                int
	Filesize                                     int64
	FPS, TBR, ABR, VBR                           float64
	Headers                                      map[string]string `json:"http_headers"`
	Fragments                                    []struct {
		URL, Path string
		Duration  float64
	}
}

func headers(groups ...map[string]string) http.Header {
	var h http.Header
	for _, group := range groups {
		for key, val := range group {
			if !httpguts.ValidHeaderFieldValue(val) {
				continue
			}
			switch http.CanonicalHeaderKey(key) {
			case "User-Agent", "Accept", "Accept-Language":
			case "Origin", "Referer":
				if webURL(val) == nil {
					continue
				}
			default:
				continue
			}
			if h == nil {
				h = make(http.Header)
			}
			h.Set(key, val)
		}
	}
	return h
}

func (info *result) source() (Source, error) {
	s := Source{Title: info.Title, Extractor: info.Extractor, VideoID: info.ID, ChannelID: info.ChannelID, Uploader: info.Uploader, Duration: info.Duration, Live: info.IsLive}
	if webURL(info.Thumbnail) != nil {
		s.Thumbnail = info.Thumbnail
	}
	tracks := info.Formats
	if len(tracks) == 0 {
		tracks = []track{info.track}
	}
	for i := range tracks {
		t := &tracks[i]
		if t.DRM != nil && t.DRM != false || t.Vcodec == "none" && t.Acodec == "none" {
			continue
		}
		f := Format{ID: t.FormatID, URL: t.URL, VideoCodec: t.Vcodec, AudioCodec: t.Acodec, Ext: t.Ext, Protocol: t.Protocol, Language: t.Language, Width: t.Width, Height: t.Height, Size: t.Filesize, FPS: t.FPS, HDR: t.Range != "" && t.Range != "SDR"}
		if f.ID == "" {
			f.ID = strconv.Itoa(i)
		}
		switch t.Protocol {
		case "m3u8", "m3u8_native":
			f.Protocol = "m3u8"
		case "dash", "http_dash_segments":
			f.Protocol = "dash"
			if len(t.Fragments) == 0 && t.ManifestURL != "" {
				f.URL = t.ManifestURL
			}
		case "http", "https", "":
		default:
			continue
		}
		u := webURL(f.URL)
		if u == nil {
			continue
		}
		if f.Protocol == "" {
			f.Protocol = u.Scheme
		}
		if len(t.Fragments) > 0 && f.Protocol != "m3u8" {
			if t.FragmentBase != "" {
				u = webURL(t.FragmentBase)
				if u == nil {
					continue
				}
			}
			f.Fragments = make([]Fragment, 0, len(t.Fragments))
			for _, frag := range t.Fragments {
				raw := frag.URL
				if raw == "" {
					raw = frag.Path
				}
				if raw == "" {
					break
				}
				rel, err := url.Parse(raw)
				if err != nil {
					break
				}
				loc := u.ResolveReference(rel)
				if loc.User != nil || loc.Hostname() == "" || loc.Scheme != "https" && loc.Scheme != "http" {
					break
				}
				f.Fragments = append(f.Fragments, Fragment{URL: loc.String(), Duration: frag.Duration})
			}
			if len(f.Fragments) != len(t.Fragments) {
				continue
			}
		}
		rate := t.TBR
		if rate <= 0 {
			rate = t.ABR + t.VBR
		}
		if rate > 0 && rate < 1e12 {
			f.Bitrate = int64(rate * 1000)
		}
		f.Headers = headers(info.Headers, t.Headers)
		s.Formats = append(s.Formats, f)
	}
	if len(s.Formats) == 0 {
		return Source{}, unsupported
	}
	return s, nil
}

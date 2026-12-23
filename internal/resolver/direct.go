package resolver

import (
	"bytes"
	"context"
	"encoding/xml"
	"io"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bluenviron/gohlslib/v2/pkg/playlist"
)

const manifestLimit = 4 << 20

func fetch(ctx context.Context, client *http.Client, raw string, headers http.Header, probe, auth bool) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, invalidURL
	}
	for k, values := range headers {
		req.Header[k] = values
	}
	if probe {
		req.Header.Set("Range", "bytes=0-4095")
	}
	req.Header.Set("Accept-Encoding", "identity")
	res, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, upstream
	}
	switch res.StatusCode {
	case 200, 206:
		return res, nil
	case 400, 405, 416:
		if probe {
			res.Body.Close()
			return fetch(ctx, client, raw, headers, false, auth)
		}
	case 401, 403:
		if auth {
			res.Body.Close()
			return nil, required
		}
	}
	res.Body.Close()
	return nil, upstream
}

func partialSize(res *http.Response) int64 {
	r, ok := strings.CutPrefix(res.Header.Get("Content-Range"), "bytes 0-")
	if !ok {
		return 0
	}
	end, size, ok := strings.Cut(r, "/")
	if !ok {
		return 0
	}
	n, err := strconv.ParseInt(size, 10, 64)
	e, eerr := strconv.ParseInt(end, 10, 64)
	if err != nil || eerr != nil || e < 0 || e >= n || res.ContentLength >= 0 && res.ContentLength != e+1 {
		return 0
	}
	return n
}

func (f *Format) rangeInfo(res *http.Response) error {
	f.Size = max(0, res.ContentLength)
	f.ETag = res.Header.Get("ETag")
	f.Seekable = res.StatusCode == http.StatusPartialContent
	if f.Seekable {
		f.Size = partialSize(res)
		if f.Size == 0 {
			return upstream
		}
	}
	return nil
}

// ProbeTrack checks a selected extractor file through its playback route.
// Neither a reported filesize nor Accept-Ranges proves random access.
func ProbeTrack(ctx context.Context, client *http.Client, f *Format, auth bool) error {
	res, err := fetch(ctx, client, f.URL, f.Headers, true, auth)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	typ, _, _ := strings.Cut(strings.ToLower(res.Header.Get("Content-Type")), ";")
	if typ == "text/html" || typ == "application/xhtml+xml" {
		if auth {
			return required
		}
		return upstream
	}
	return f.rangeInfo(res)
}

func probe(ctx context.Context, raw string, client *http.Client, auth bool) (Source, bool, error) {
	ext := strings.ToLower(path.Ext(webURL(raw).Path))
	res, err := fetch(ctx, client, raw, nil, ext != ".m3u8" && ext != ".mpd", auth)
	if err != nil {
		return Source{}, false, err
	}
	defer res.Body.Close()
	u := res.Request.URL
	typ, _, _ := strings.Cut(strings.ToLower(res.Header.Get("Content-Type")), ";")
	if typ == "text/html" || typ == "application/xhtml+xml" {
		return Source{}, false, nil
	}
	src := Source{Title: path.Base(u.Path), Extractor: "direct"}
	f := Format{ID: "direct", URL: u.String(), Protocol: u.Scheme, Ext: strings.TrimPrefix(strings.ToLower(path.Ext(u.Path)), ".")}
	if err := f.rangeInfo(res); err != nil {
		return Source{}, false, err
	}
	switch typ {
	case "video/mp4", "application/mp4":
		f.Ext = "mp4"
	case "video/webm":
		f.Ext = "webm"
	case "video/x-matroska":
		f.Ext = "mkv"
	case "application/vnd.apple.mpegurl", "application/x-mpegurl", "audio/mpegurl", "audio/x-mpegurl":
		f.Ext = "m3u8"
	case "application/dash+xml":
		f.Ext = "mpd"
	}
	var prefix []byte
	switch f.Ext {
	case "m3u8", "mpd", "mp4", "webm", "mkv", "mov", "flv", "avi", "ts", "m4v", "m4a", "mp3", "ogg", "ogv", "aac", "wav":
	default:
		if !strings.HasPrefix(typ, "video/") && !strings.HasPrefix(typ, "audio/") {
			prefix, err = io.ReadAll(io.LimitReader(res.Body, 512))
			if err != nil {
				return Source{}, false, upstream
			}
			switch {
			case bytes.HasPrefix(bytes.TrimSpace(prefix), []byte("#EXTM3U")):
				f.Ext = "m3u8"
			case bytes.Contains(prefix, []byte("<MPD")):
				f.Ext = "mpd"
			case len(prefix) >= 8 && string(prefix[4:8]) == "ftyp":
				f.Ext = "mp4"
			case bytes.HasPrefix(prefix, []byte("\x1a\x45\xdf\xa3")):
				f.Ext = "webm"
			default:
				return Source{}, false, nil
			}
		}
	}
	if f.Ext == "m3u8" || f.Ext == "mpd" {
		if res.StatusCode == 206 && res.ContentLength != f.Size {
			res.Body.Close()
			res, err = fetch(ctx, client, raw, nil, false, auth)
			if err != nil {
				return Source{}, false, err
			}
			defer res.Body.Close()
			if res.StatusCode != 200 {
				return Source{}, false, upstream
			}
			f.URL = res.Request.URL.String()
			prefix = nil
		}
		body, err := io.ReadAll(io.LimitReader(io.MultiReader(bytes.NewReader(prefix), res.Body), manifestLimit+1))
		if err != nil {
			return Source{}, false, upstream
		}
		if len(body) > manifestLimit {
			return Source{}, false, unsupported
		}
		f.Size = 0
		f.Seekable = false
		f.ETag = ""
		f.Manifest = body
		if err := manifest(&src, &f); err != nil {
			return Source{}, false, err
		}
	}
	src.Formats = []Format{f}
	return src, true, nil
}

var isoDuration = regexp.MustCompile(`^PT(?:(\d+)H)?(?:(\d+)M)?(?:(\d+(?:\.\d+)?)S)?$`)

func manifest(src *Source, f *Format) error {
	if f.Ext == "m3u8" {
		f.Protocol = "m3u8"
		p, err := playlist.Unmarshal(f.Manifest)
		if err != nil {
			return unsupported
		}
		if media, ok := p.(*playlist.Media); ok {
			src.Live = !media.Endlist
			for _, seg := range media.Segments {
				if seg.Key != nil && seg.Key.Method != playlist.MediaKeyMethodNone {
					return unsupported
				}
				if !src.Live {
					src.Duration += seg.Duration.Seconds()
				}
			}
		}
		return nil
	}
	f.Protocol = "dash"
	d := xml.NewDecoder(bytes.NewReader(f.Manifest))
	found := false
	for {
		tok, err := d.Token()
		if err == io.EOF && found {
			return nil
		}
		if err != nil {
			return unsupported
		}
		el, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if el.Name.Local == "ContentProtection" {
			return unsupported
		}
		if found {
			continue
		}
		if el.Name.Local != "MPD" {
			return unsupported
		}
		found = true
		for _, a := range el.Attr {
			switch a.Name.Local {
			case "type":
				src.Live = a.Value == "dynamic"
			case "mediaPresentationDuration":
				if isoDuration.MatchString(a.Value) {
					dur, _ := time.ParseDuration(strings.ToLower(a.Value[2:]))
					src.Duration = dur.Seconds()
				}
			}
		}
	}
}

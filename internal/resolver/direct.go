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

	"vrcvh/internal/api"
	"vrcvh/internal/observe"
	"vrcvh/internal/retry"
	"vrcvh/internal/virtualmp4"
)

const manifestLimit = 4 << 20

type refreshKey struct{}

// WithRefresh preserves permanent source refusals for the cache without
// exposing origin access details on an ordinary public resolve.
func WithRefresh(ctx context.Context) context.Context {
	return context.WithValue(ctx, refreshKey{}, true)
}

var refused = api.Err(403, "denied", "Source refused access")

func fetch(ctx context.Context, client *http.Client, raw string, headers http.Header, probe, auth bool, attempt *retry.Attempt) (*http.Response, error) {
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
		return nil, retry.Transport(err, upstream)
	}
	switch res.StatusCode {
	case 429, 502, 503, 504:
		res.Body.Close()
		if res.StatusCode == 429 || res.StatusCode == 503 {
			attempt.After = retry.After(res.Header.Get("Retry-After"))
		}
		return nil, retry.Interrupted
	case 200, 206:
		return res, nil
	case 400, 405, 416:
		if probe {
			res.Body.Close()
			return fetch(ctx, client, raw, headers, false, auth, attempt)
		}
	case 401, 403, 410:
		if auth && res.StatusCode != http.StatusGone {
			res.Body.Close()
			return nil, required
		}
		if ctx.Value(refreshKey{}) != nil {
			res.Body.Close()
			return nil, refused
		}
	}
	res.Body.Close()
	return nil, upstream
}

func partialSize(res *http.Response, limit int64) (size, length int64) {
	if res.Uncompressed || len(res.Header.Values("Content-Range")) != 1 {
		return 0, 0
	}
	if enc := res.Header.Values("Content-Encoding"); len(enc) > 1 || len(enc) == 1 && !strings.EqualFold(enc[0], "identity") {
		return 0, 0
	}
	r, ok := strings.CutPrefix(res.Header.Get("Content-Range"), "bytes 0-")
	if !ok {
		return 0, 0
	}
	end, total, ok := strings.Cut(r, "/")
	if !ok {
		return 0, 0
	}
	n, err := strconv.ParseUint(total, 10, 63)
	e, eerr := strconv.ParseUint(end, 10, 63)
	if err != nil || eerr != nil || e >= n || e >= uint64(limit) || res.ContentLength >= 0 && res.ContentLength != int64(e+1) {
		return 0, 0
	}
	return int64(n), int64(e + 1)
}

func (f *Format) rangeInfo(res *http.Response) (int64, error) {
	if len(res.Header.Values("ETag")) > 1 {
		return 0, upstream
	}
	f.Size = max(0, res.ContentLength)
	f.ETag = res.Header.Get("ETag")
	f.Seekable = res.StatusCode == http.StatusPartialContent
	if !f.Seekable {
		return 0, nil
	}
	var length int64
	f.Size, length = partialSize(res, 4096)
	if f.Size == 0 {
		return 0, upstream
	}
	return length, nil
}

// Check EOF as well as length, including for chunked responses.
func readPartial(body io.Reader, length int64) ([]byte, error) {
	p := make([]byte, length+1)
	if _, err := io.ReadFull(body, p[:length]); err != nil {
		if err == io.EOF {
			return nil, retry.Interrupted
		}
		return nil, retry.Transport(err, upstream)
	}
	if _, err := io.ReadFull(body, p[length:]); err != io.EOF {
		if err != nil {
			return nil, retry.Transport(err, upstream)
		}
		return nil, upstream
	}
	return p[:length:length], nil
}

func (f *Format) inspect(ctx context.Context, client *http.Client, res *http.Response) error {
	if f.VideoCodec == "none" || f.AudioCodec == "none" {
		return nil
	}
	var permanent error
	f.ProgressiveHeight = virtualmp4.ProgressiveHeight(f.Prefix, f.Size, func(end int) []byte {
		// Read the entire front index in one response, including the small
		// overlap. Even without a strong ETag, never splice two versions.
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		h := f.Headers.Clone()
		if h == nil {
			h = make(http.Header)
		}
		h.Set("Range", "bytes=0-"+strconv.Itoa(end-1))
		next, err := fetch(ctx, client, f.URL, h, false, false, new(retry.Attempt))
		if err != nil {
			if err == refused {
				permanent = err
			}
			return nil
		}
		defer next.Body.Close()
		if next.StatusCode != http.StatusPartialContent || len(next.Header.Values("ETag")) > 1 || next.Header.Get("ETag") != f.ETag || next.Request.URL.String() != res.Request.URL.String() {
			return nil
		}
		size, length := partialSize(next, int64(end))
		if size != f.Size || length != int64(end) {
			return nil
		}
		data, _ := readPartial(next.Body, length)
		return data
	})
	f.Progressive = f.ProgressiveHeight > 0
	return permanent
}

// ProbeTrack checks a selected extractor file through its playback route.
// Neither a reported filesize nor Accept-Ranges proves random access.
func ProbeTrack(ctx context.Context, client *http.Client, f *Format, auth bool) error {
	return retry.GET(ctx, upstream, func(a *retry.Attempt) error { return probeTrack(ctx, client, f, auth, a) })
}

func probeTrack(ctx context.Context, client *http.Client, f *Format, auth bool, attempt *retry.Attempt) (err error) {
	f.Prefix, f.Progressive, f.ProgressiveHeight = nil, false, 0
	end := observe.Start(ctx, "probe_headers")
	defer func() {
		err = stageError(ctx, err)
		end(err)
	}()
	res, err := fetch(ctx, client, f.URL, f.Headers, true, auth, attempt)
	if err != nil {
		return err
	}
	// Return the connection permit before the optional front-index request.
	defer func() {
		res.Body.Close()
		if err == nil && f.Prefix != nil {
			err = f.inspect(ctx, client, res)
		}
	}()
	typ, _, _ := strings.Cut(strings.ToLower(res.Header.Get("Content-Type")), ";")
	if typ == "text/html" || typ == "application/xhtml+xml" {
		if auth {
			return required
		}
		return upstream
	}
	length, err := f.rangeInfo(res)
	if err != nil || !f.Seekable {
		return err
	}
	end(nil)
	end = observe.Start(ctx, "probe_body")
	f.Prefix, err = readPartial(res.Body, length)
	return err
}

func probe(ctx context.Context, raw string, client, index *http.Client, auth bool) (Source, bool, error) {
	var src Source
	var direct bool
	err := retry.GET(ctx, upstream, func(a *retry.Attempt) error {
		var err error
		src, direct, err = probeOnce(ctx, raw, client, index, auth, a)
		return err
	})
	return src, direct, err
}

func probeOnce(ctx context.Context, raw string, client, index *http.Client, auth bool, attempt *retry.Attempt) (Source, bool, error) {
	ext := strings.ToLower(path.Ext(webURL(raw).Path))
	res, err := fetch(ctx, client, raw, nil, ext != ".m3u8" && ext != ".mpd", auth, attempt)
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
	length, err := f.rangeInfo(res)
	if err != nil {
		return Source{}, false, err
	}
	var prefix []byte
	if f.Seekable {
		prefix, err = readPartial(res.Body, length)
		if err != nil {
			return Source{}, false, err
		}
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
	switch f.Ext {
	case "m3u8", "mpd", "mp4", "webm", "mkv", "mov", "flv", "avi", "ts", "m4v", "m4a", "mp3", "ogg", "ogv", "aac", "wav":
	default:
		if !strings.HasPrefix(typ, "video/") && !strings.HasPrefix(typ, "audio/") {
			if prefix == nil {
				prefix, err = io.ReadAll(io.LimitReader(res.Body, 512))
				if err != nil {
					return Source{}, false, upstream
				}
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
			res, err = fetch(ctx, client, raw, nil, false, auth, attempt)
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
	} else if f.Seekable {
		f.Prefix = prefix
		if err := f.inspect(ctx, index, res); err != nil {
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

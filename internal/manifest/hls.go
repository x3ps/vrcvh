package manifest

import (
	"bytes"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/bluenviron/gohlslib/v2/pkg/playlist"
	"github.com/bluenviron/gohlslib/v2/pkg/playlist/primitives"
)

// A target is a preference, not permission to exceed either policy ceiling.
func (s *Stream) choose(variants []track, target int, reserved int64) int {
	if target <= 0 {
		target = 1080
	}
	best := -1
	var score int
	for i, t := range variants {
		if t.excluded || t.height < 0 || t.height > 65536 || t.width < 0 || t.width > 65536 || t.bandwidth < 0 ||
			s.o.MaxBitrate > 0 && int64(t.bandwidth) > s.o.MaxBitrate-reserved ||
			s.o.MaxHeight > 0 && t.height > s.o.MaxHeight || !t.audio && t.height > 0 && t.height < s.o.MinHeight {
			continue
		}
		distance := target - t.height
		if distance < 0 {
			distance = -distance
		}
		if t.height == 0 {
			distance = math.MaxInt
		}
		if best < 0 || distance < score || distance == score && t.bandwidth > variants[best].bandwidth {
			best = i
			score = distance
		}
	}
	return best
}

func parseHLS(body []byte) (playlist.Playlist, error) {
	if len(body) > maxManifest || bytes.Count(body, []byte("\n")) > 4*maxSegments || bytes.Contains(body, []byte("#EXT-X-SESSION-KEY:")) {
		return nil, unsupported
	}
	p, err := playlist.Unmarshal(body)
	if err != nil {
		return nil, unsupported
	}
	return p, nil
}

func (s *Stream) hls(body []byte, base string) ([]track, error) {
	p, err := parseHLS(body)
	if err != nil {
		return nil, err
	}
	if media, ok := p.(*playlist.Media); ok {
		t, err := mediaTrack(media, body, base)
		return []track{t}, err
	}
	master := p.(*playlist.Multivariant)
	variants := make([]track, len(master.Variants))
	for i, v := range master.Variants {
		t := &variants[i]
		t.bandwidth = v.Bandwidth
		if v.FrameRate != nil && (*v.FrameRate < 0 || math.IsNaN(*v.FrameRate) || s.o.MaxFPS > 0 && *v.FrameRate > s.o.MaxFPS) {
			t.excluded = true
		}
		for _, codec := range v.Codecs {
			if s.o.AllowsCodec != nil && !s.o.AllowsCodec(codec) {
				t.excluded = true
			}
		}
		if v.Resolution != "" {
			w, h, ok := strings.Cut(v.Resolution, "x")
			if !ok {
				return nil, unsupported
			}
			t.width, err = strconv.Atoi(w)
			if err != nil {
				return nil, unsupported
			}
			t.height, err = strconv.Atoi(h)
			if err != nil {
				return nil, unsupported
			}
		}
	}
	// gohlslib does not expose VIDEO-RANGE on variants.
	if !s.o.HDR && bytes.Contains(body, []byte("VIDEO-RANGE=")) {
		i := 0
		for line := range bytes.Lines(body) {
			attr, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("#EXT-X-STREAM-INF:"))
			if !ok {
				continue
			}
			var fields primitives.Attributes
			if i >= len(variants) || fields.Unmarshal(string(attr)) != nil {
				return nil, unsupported
			}
			if value := fields["VIDEO-RANGE"]; value != "" && value != "SDR" {
				variants[i].excluded = true
			}
			i++
		}
		if i != len(variants) {
			return nil, unsupported
		}
	}
	best := s.choose(variants, s.o.Height, 0)
	if best < 0 {
		return nil, incompatible
	}
	get := func(uri string) (track, error) {
		raw, err := resolve(base, uri)
		if err != nil {
			return track{}, err
		}
		doc, loc, err := s.document(resource{uri: raw})
		if err != nil {
			return track{}, err
		}
		sub, err := parseHLS(doc)
		if err != nil {
			return track{}, err
		}
		media, ok := sub.(*playlist.Media)
		if !ok {
			return track{}, unsupported
		}
		return mediaTrack(media, doc, loc)
	}
	video := func(i int) (track, error) {
		t, err := get(master.Variants[i].URI)
		t.width = variants[i].width
		t.height = variants[i].height
		t.bandwidth = variants[i].bandwidth
		return t, err
	}
	main, err := video(best)
	if err != nil {
		return nil, err
	}
	group := master.Variants[best].Audio
	var tracks []track
	if s.o.Adaptive && !main.live && main.height > 480 {
		low := s.choose(variants, 480, 0)
		if low >= 0 && variants[low].height < main.height && master.Variants[low].Audio == group {
			if start, err := video(low); err == nil && aligned(main, start) {
				tracks = append(tracks, start)
			}
		}
	}
	tracks = append(tracks, main)
	if group != "" {
		var renditions []string
		for _, r := range master.Renditions {
			if r.GroupID != group || r.Type != playlist.MultivariantRenditionTypeAudio || r.URI == nil {
				continue
			}
			if len(renditions) >= maxTracks-len(tracks) {
				return nil, unsupported
			}
			renditions = append(renditions, *r.URI)
			if r.Default {
				last := len(renditions) - 1
				renditions[last], renditions[0] = renditions[0], renditions[last]
			}
		}
		for _, uri := range renditions {
			a, err := get(uri)
			if err != nil {
				return nil, err
			}
			a.audio = true
			tracks = append(tracks, a)
		}
	}
	return tracks, nil
}

func hlsResource(base, uri string, start, length *uint64, previous resource) (resource, error) {
	if uri == "" {
		return resource{}, unsupported
	}
	raw, err := resolve(base, uri)
	if err != nil {
		return resource{}, err
	}
	r := resource{uri: raw}
	if length != nil {
		if *length == 0 || *length > maxSegment {
			return resource{}, unsupported
		}
		r.length = int64(*length)
		if start != nil {
			r.offset = int64(*start)
		} else if previous.uri == raw && previous.length > 0 {
			r.offset = previous.offset + previous.length
		} else {
			return resource{}, unsupported
		}
		if r.offset < 0 || r.offset > math.MaxInt64-r.length {
			return resource{}, unsupported
		}
	}
	return r, nil
}

// gohlslib represents EXT-X-MAP at playlist level. Retain its position too:
// discontinuities can introduce a different initialization section mid-track.
func maps(body []byte, base string) (map[int]resource, error) {
	var out map[int]resource
	if !bytes.Contains(body, []byte("#EXT-X-MAP:")) {
		return nil, nil
	}
	out = make(map[int]resource)
	index := 0
	var previous resource
	for raw := range bytes.Lines(body) {
		line := bytes.TrimSpace(raw)
		if len(line) == 0 {
			continue
		}
		if line[0] != '#' {
			index++
			continue
		}
		attr, ok := bytes.CutPrefix(line, []byte("#EXT-X-MAP:"))
		if !ok {
			continue
		}
		var fields primitives.Attributes
		if fields.Unmarshal(string(attr)) != nil {
			return nil, unsupported
		}
		var start, length *uint64
		if raw, ok := fields["BYTERANGE"]; ok {
			var br primitives.ByteRange
			if br.Unmarshal(raw) != nil {
				return nil, unsupported
			}
			start, length = br.Start, &br.Length
		}
		r, err := hlsResource(base, fields["URI"], start, length, previous)
		if err != nil {
			return nil, err
		}
		previous = r
		out[index] = r
	}
	return out, nil
}

func mediaTrack(m *playlist.Media, body []byte, base string) (track, error) {
	if len(m.Segments) > maxSegments || m.Skip != nil || m.TargetDuration <= 0 || m.TargetDuration > 3600 {
		return track{}, unsupported
	}
	t := track{live: !m.Endlist, sequence: int64(m.MediaSequence), target: time.Duration(m.TargetDuration) * time.Second, segments: make([]segment, 0, len(m.Segments))}
	if m.DiscontinuitySequence != nil {
		t.discontinuities = int64(*m.DiscontinuitySequence)
	}
	byIndex, err := maps(body, base)
	if err != nil {
		return track{}, err
	}
	var init, prev resource
	budget := 32 << 20
	for i, v := range m.Segments {
		if v.Key != nil && v.Key.Method != playlist.MediaKeyMethodNone {
			return track{}, unsupported
		}
		r, err := hlsResource(base, v.URI, v.ByteRangeStart, v.ByteRangeLength, prev)
		if err != nil {
			return track{}, err
		}
		prev = r
		if value, ok := byIndex[i]; ok {
			init = value
			budget -= len(value.uri)
		}
		budget -= len(r.uri)
		if budget < 0 {
			return track{}, unsupported
		}
		t.segments = append(t.segments, segment{resource: r, init: init, duration: v.Duration, discontinuity: v.Discontinuity, gap: v.Gap})
	}
	return t, nil
}

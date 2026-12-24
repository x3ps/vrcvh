package manifest

import (
	"bytes"
	"encoding/xml"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type mpd struct {
	XMLName  xml.Name `xml:"MPD"`
	Type     string   `xml:"type,attr"`
	Duration string   `xml:"mediaPresentationDuration,attr"`
	Start    string   `xml:"availabilityStartTime,attr"`
	Depth    string   `xml:"timeShiftBufferDepth,attr"`
	Base     string   `xml:"BaseURL"`
	Periods  []period `xml:"Period"`
}
type period struct {
	Start    string `xml:"start,attr"`
	Duration string `xml:"duration,attr"`
	addressing
	Sets []adaptation `xml:"AdaptationSet"`
}
type adaptation struct {
	representation
	Reps []representation `xml:"Representation"`
}
type representation struct {
	addressing
	ID         string `xml:"id,attr"`
	Content    string `xml:"contentType,attr"`
	Mime       string `xml:"mimeType,attr"`
	Codecs     string `xml:"codecs,attr"`
	Width      int    `xml:"width,attr"`
	Height     int    `xml:"height,attr"`
	Rate       int    `xml:"bandwidth,attr"`
	FPS        string `xml:"frameRate,attr"`
	Properties []struct {
		Scheme string `xml:"schemeIdUri,attr"`
		Value  string `xml:"value,attr"`
	} `xml:"EssentialProperty"`
}
type addressing struct {
	Base     string   `xml:"BaseURL"`
	Template *address `xml:"SegmentTemplate"`
	List     *address `xml:"SegmentList"`
	Index    *address `xml:"SegmentBase"`
}
type address struct {
	Scale               int64     `xml:"timescale,attr"`
	Duration            int64     `xml:"duration,attr"`
	Offset              int64     `xml:"presentationTimeOffset,attr"`
	Start               *int64    `xml:"startNumber,attr"`
	End                 *int64    `xml:"endNumber,attr"`
	Media               string    `xml:"media,attr"`
	Init                string    `xml:"initialization,attr"`
	IndexRange          string    `xml:"indexRange,attr"`
	Initialization      *dashURL  `xml:"Initialization"`
	RepresentationIndex *dashURL  `xml:"RepresentationIndex"`
	URLs                []dashURL `xml:"SegmentURL"`
	Timeline            []repeat  `xml:"SegmentTimeline>S"`
}
type dashURL struct {
	Source     string `xml:"sourceURL,attr"`
	Range      string `xml:"range,attr"`
	Media      string `xml:"media,attr"`
	MediaRange string `xml:"mediaRange,attr"`
}
type repeat struct {
	Time     *int64 `xml:"t,attr"`
	Duration int64  `xml:"d,attr"`
	Count    int64  `xml:"r,attr"`
}

type rendition struct {
	track
	id, base string
	address
}

func (r *rendition) inherit(a addressing) error {
	if a.Base != "" {
		var err error
		r.base, err = resolve(r.base, strings.TrimSpace(a.Base))
		if err != nil {
			return err
		}
	}
	for _, v := range []*address{a.Template, a.List, a.Index} {
		if v == nil {
			continue
		}
		if v.Scale != 0 {
			r.Scale = v.Scale
		}
		if v.Duration != 0 {
			r.Duration = v.Duration
		}
		if v.Offset != 0 {
			r.Offset = v.Offset
		}
		if v.Start != nil {
			r.Start = v.Start
		}
		if v.End != nil {
			r.End = v.End
		}
		if v.Media != "" {
			r.Media = v.Media
		}
		if v.Init != "" {
			r.Init = v.Init
		}
		if v.IndexRange != "" {
			r.IndexRange = v.IndexRange
		}
		if v.Initialization != nil {
			r.Initialization = v.Initialization
		}
		if v.RepresentationIndex != nil {
			r.RepresentationIndex = v.RepresentationIndex
		}
		if len(v.URLs) > 0 {
			r.URLs = v.URLs
		}
		if len(v.Timeline) > 0 {
			r.Timeline = v.Timeline
		}
	}
	return nil
}

var durationPattern = regexp.MustCompile(`^P(?:(\d+)D)?(?:T(?:(\d+)H)?(?:(\d+)M)?(?:(\d+(?:\.\d+)?)S)?)?$`)

func seconds(raw string) float64 {
	if raw == "" {
		return 0
	}
	parts := durationPattern.FindStringSubmatch(raw)
	if parts == nil {
		return -1
	}
	var n float64
	for i, c := range []float64{86400, 3600, 60, 1} {
		if parts[i+1] != "" {
			v, err := strconv.ParseFloat(parts[i+1], 64)
			if err != nil {
				return -1
			}
			n += v * c
		}
	}
	if n > 365*86400 {
		return -1
	}
	return n
}

func parseMPD(body []byte) (mpd, error) {
	// Inspect the entire tree, including extensions not decoded into the model.
	// Reject encrypted inputs rather than forwarding keys or license URLs.
	d := xml.NewDecoder(bytes.NewReader(body))
	depth, count := 0, 0
	for {
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return mpd{}, unsupported
		}
		switch t := tok.(type) {
		case xml.Directive:
			return mpd{}, unsupported
		case xml.StartElement:
			depth++
			count++
			if depth > 32 || count > 2*maxSegments || t.Name.Local == "ContentProtection" || t.Name.Local == "pssh" {
				return mpd{}, unsupported
			}
		case xml.EndElement:
			depth--
		}
	}
	var m mpd
	if xml.Unmarshal(body, &m) != nil || len(m.Periods) == 0 || len(m.Periods) > 64 {
		return mpd{}, unsupported
	}
	return m, nil
}

type timing struct {
	live                  bool
	duration, edge, depth float64
}

func (s *Stream) dash(body []byte, base string) ([]track, error) {
	m, err := parseMPD(body)
	if err != nil {
		return nil, err
	}
	if m.Base != "" {
		base, err = resolve(base, strings.TrimSpace(m.Base))
		if err != nil {
			return nil, err
		}
	}
	duration := seconds(m.Duration)
	depth := seconds(m.Depth)
	if duration < 0 || depth < 0 {
		return nil, unsupported
	}
	live := m.Type == "dynamic"
	edge := 0.0
	if live {
		if m.Start != "" {
			t, err := time.Parse(time.RFC3339Nano, m.Start)
			if err != nil {
				return nil, unsupported
			}
			edge = time.Since(t).Seconds()
		}
		if depth == 0 || depth > s.duration.Seconds() {
			depth = s.duration.Seconds()
		}
	}
	var tracks []track
	var start float64
	budget := 32 << 20
	count := maxSegments
	for i, p := range m.Periods {
		if p.Start != "" {
			start = seconds(p.Start)
		}
		length := seconds(p.Duration)
		if length == 0 {
			if i+1 < len(m.Periods) {
				length = seconds(m.Periods[i+1].Start) - start
			} else if duration > 0 {
				length = duration - start
			}
		}
		if start < 0 || length < 0 {
			return nil, unsupported
		}
		if live && edge > 0 && (start >= edge || length > 0 && start+length <= edge-depth) {
			continue
		}
		tm := timing{live: live, duration: length, edge: edge - start, depth: depth}
		part, err := s.period(p, base, tm, &budget, &count)
		if err != nil {
			return nil, err
		}
		if tracks == nil {
			tracks = part
		} else {
			if len(tracks) != len(part) {
				return nil, unsupported
			}
			for j, t := range part {
				if t.audio != tracks[j].audio || len(t.segments) == 0 {
					return nil, unsupported
				}
				t.segments[0].discontinuity = true
				tracks[j].segments = append(tracks[j].segments, t.segments...)
			}
		}
		start += length
	}
	return tracks, nil
}

func (r representation) hdr() bool {
	for _, prop := range r.Properties {
		if strings.Contains(prop.Scheme, "TransferCharacteristics") && (prop.Value == "16" || prop.Value == "18") {
			return true
		}
	}
	return false
}

func frameRate(raw string) float64 {
	if raw == "" {
		return 0
	}
	n, d, fraction := strings.Cut(raw, "/")
	num, err := strconv.ParseUint(n, 10, 32)
	if err != nil {
		return -1
	}
	if !fraction {
		return float64(num)
	}
	den, err := strconv.ParseUint(d, 10, 32)
	if err != nil || den == 0 {
		return -1
	}
	return float64(num) / float64(den)
}

func (s *Stream) period(p period, base string, tm timing, budget, count *int) ([]track, error) {
	var video, audio []rendition
	for _, set := range p.Sets {
		for _, rep := range set.Reps {
			if len(video)+len(audio) >= 1024 {
				return nil, unsupported
			}
			r := rendition{id: rep.ID, base: base}
			r.live = tm.live
			r.Scale = 1
			for _, v := range []addressing{p.addressing, set.addressing, rep.addressing} {
				if err := r.inherit(v); err != nil {
					return nil, err
				}
			}
			r.width = rep.Width
			if r.width == 0 {
				r.width = set.Width
			}
			r.height = rep.Height
			if r.height == 0 {
				r.height = set.Height
			}
			r.bandwidth = rep.Rate
			mime := rep.Mime
			if mime == "" {
				mime = set.Mime
			}
			kind := rep.Content
			if kind == "" {
				kind = set.Content
			}
			if kind == "" {
				kind, _, _ = strings.Cut(mime, "/")
			}
			if strings.Contains(mime, "webm") {
				continue
			}
			codecs := rep.Codecs
			if codecs == "" {
				codecs = set.Codecs
			}
			if kind == "" {
				if strings.HasPrefix(codecs, "mp4a") {
					kind = "audio"
				} else {
					kind = "video"
				}
			}
			for c := range strings.SplitSeq(codecs, ",") {
				if s.o.AllowsCodec != nil && !s.o.AllowsCodec(strings.TrimSpace(c)) {
					r.excluded = true
				}
			}
			switch kind {
			case "audio":
				r.audio = true
				audio = append(audio, r)
			case "video":
				fps := rep.FPS
				if fps == "" {
					fps = set.FPS
				}
				if rate := frameRate(fps); rate < 0 || s.o.MaxFPS > 0 && rate > s.o.MaxFPS || !s.o.HDR && (rep.hdr() || set.hdr()) {
					r.excluded = true
				}
				video = append(video, r)
			}
		}
	}
	var selected []track
	var reserved int64
	if len(audio) > 0 && s.o.Format.AudioCodec != "none" {
		reserved = math.MaxInt64
		for _, a := range audio {
			if !a.excluded && a.bandwidth >= 0 {
				reserved = min(reserved, int64(a.bandwidth))
			}
		}
	}
	load := func(rs []rendition, target int) (track, error) {
		variants := make([]track, len(rs))
		for i, r := range rs {
			variants[i] = r.track
		}
		index := s.choose(variants, target, reserved)
		if index < 0 {
			return track{}, incompatible
		}
		r := rs[index]
		if err := s.expand(&r, tm, budget, count); err != nil {
			return track{}, err
		}
		return r.track, nil
	}
	if len(video) > 0 && s.o.Format.VideoCodec != "none" {
		t, err := load(video, s.o.Height)
		if err != nil {
			return nil, err
		}
		if s.o.Adaptive && !tm.live && t.height > 480 && len(video) > 1 {
			low, err := load(video, 480)
			if err == nil && low.height < t.height && aligned(t, low) {
				selected = append(selected, low)
			}
		}
		selected = append(selected, t)
	}
	reserved = 0
	for _, v := range selected {
		reserved = max(reserved, int64(v.bandwidth))
	}
	if len(audio) > 0 && s.o.Format.AudioCodec != "none" {
		a, err := load(audio, 0)
		if err != nil {
			return nil, err
		}
		selected = append(selected, a)
	}
	if len(selected) == 0 {
		return nil, incompatible
	}
	return selected, nil
}

func dashResource(base, raw, span string) (resource, error) {
	uri, err := resolve(base, raw)
	if err != nil {
		return resource{}, err
	}
	r := resource{uri: uri}
	if span == "" {
		return r, nil
	}
	a, b, ok := strings.Cut(span, "-")
	left, e1 := strconv.ParseInt(a, 10, 64)
	right, e2 := strconv.ParseInt(b, 10, 64)
	if !ok || e1 != nil || e2 != nil || left < 0 || right < left || right == math.MaxInt64 || right-left >= maxSegment {
		return resource{}, unsupported
	}
	r.offset = left
	r.length = right - left + 1
	return r, nil
}

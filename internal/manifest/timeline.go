package manifest

import (
	"encoding/binary"
	"math"
	"strconv"
	"strings"
	"time"
)

func (r *rendition) substitute(pattern string, number, tick int64) (string, error) {
	var b strings.Builder
	for len(pattern) > 0 {
		prefix, rest, ok := strings.Cut(pattern, "$")
		b.WriteString(prefix)
		if !ok {
			break
		}
		field, next, ok := strings.Cut(rest, "$")
		if !ok {
			return "", unsupported
		}
		pattern = next
		key, format, hasFormat := strings.Cut(field, "%")
		var value int64
		switch key {
		case "":
			if hasFormat {
				return "", unsupported
			}
			b.WriteByte('$')
			continue
		case "RepresentationID":
			if hasFormat || len(r.id) > 1024 {
				return "", unsupported
			}
			b.WriteString(r.id)
			if b.Len() > 16384 {
				return "", unsupported
			}
			continue
		case "Number":
			value = number
		case "Time":
			value = tick
		case "Bandwidth":
			value = int64(r.bandwidth)
		default:
			return "", unsupported
		}
		radix, width := 10, 0
		upper := false
		if hasFormat {
			if len(format) == 0 {
				return "", unsupported
			}
			switch format[len(format)-1] {
			case 'x', 'X':
				radix = 16
				upper = strings.HasSuffix(format, "X")
			case 'o':
				radix = 8
			case 'u', 'd':
			default:
				return "", unsupported
			}
			if len(format) > 1 {
				var err error
				width, err = strconv.Atoi(format[:len(format)-1])
				if err != nil || width < 0 || width > 32 {
					return "", unsupported
				}
			}
		}
		text := strconv.FormatInt(value, radix)
		if upper {
			text = strings.ToUpper(text)
		}
		if width > len(text) {
			b.WriteString(strings.Repeat("0", width-len(text)))
		}
		b.WriteString(text)
		if b.Len() > 16384 {
			return "", unsupported
		}
	}
	if b.Len() > 16384 {
		return "", unsupported
	}
	return b.String(), nil
}

func (s *Stream) expand(r *rendition, tm timing, budget, count *int) error {
	if r.Scale <= 0 || r.Scale > math.MaxUint32 || r.Offset < 0 || r.Offset > math.MaxInt64/2 || r.Duration < 0 || len(r.Media) > 16384 {
		return unsupported
	}
	start := int64(1)
	if r.Start != nil {
		start = *r.Start
	}
	if start < 0 || start > math.MaxInt64/2 {
		return unsupported
	}
	r.sequence = start
	var init resource
	var err error
	if r.Initialization != nil {
		init, err = dashResource(r.base, r.Initialization.Source, r.Initialization.Range)
	} else if r.Init != "" {
		raw, e := r.substitute(r.Init, start, 0)
		if e != nil {
			return e
		}
		init, err = dashResource(r.base, raw, "")
	}
	if err != nil {
		return err
	}
	*budget -= len(init.uri)
	add := func(v resource, seconds float64) error {
		*budget -= len(v.uri)
		*count--
		if *budget < 0 || *count < 0 || seconds <= 0 || seconds > maxDuration.Seconds() {
			return unsupported
		}
		r.segments = append(r.segments, segment{resource: v, init: init, duration: time.Duration(math.Round(seconds * 1e9))})
		return nil
	}
	if r.IndexRange != "" || r.RepresentationIndex != nil {
		idx := dashURL{Range: r.IndexRange}
		if r.RepresentationIndex != nil {
			idx = *r.RepresentationIndex
		}
		index, err := dashResource(r.base, idx.Source, idx.Range)
		if err != nil {
			return err
		}
		data, _, err := s.document(index)
		if err != nil {
			return err
		}
		return sidx(data, index.offset, r.base, add)
	}
	if len(r.URLs) == 0 && r.Media == "" {
		return unsupported
	}
	var pos int64
	emit := func(tick, d int64, last bool) error {
		if d <= 0 || tick < 0 || tick > math.MaxInt64-d || pos >= maxSegments {
			return unsupported
		}
		var v resource
		var err error
		if len(r.URLs) > 0 {
			if pos >= int64(len(r.URLs)) {
				return unsupported
			}
			u := r.URLs[pos]
			v, err = dashResource(r.base, u.Media, u.MediaRange)
		} else {
			raw, e := r.substitute(r.Media, start+pos, tick)
			if e != nil {
				return e
			}
			v, err = dashResource(r.base, raw, "")
		}
		if err != nil {
			return err
		}
		seconds := float64(d) / float64(r.Scale)
		if last && tm.duration > 0 && !tm.live {
			remain := tm.duration - float64(tick-r.Offset)/float64(r.Scale)
			if remain > 0 {
				seconds = min(seconds, remain)
			}
		}
		pos++
		return add(v, seconds)
	}
	if len(r.Timeline) > 0 {
		tick := int64(0)
		for i, v := range r.Timeline {
			if v.Time != nil {
				tick = *v.Time
			}
			if tick < 0 || v.Duration <= 0 || v.Count < -1 || v.Count >= maxSegments {
				return unsupported
			}
			n := v.Count + 1
			if v.Count == -1 {
				end := float64(r.Offset) + tm.duration*float64(r.Scale)
				if i+1 < len(r.Timeline) && r.Timeline[i+1].Time != nil {
					end = float64(*r.Timeline[i+1].Time)
				} else if tm.live && tm.edge > 0 {
					end = float64(r.Offset) + tm.edge*float64(r.Scale)
				}
				n = int64(math.Ceil((end - float64(tick)) / float64(v.Duration)))
				if n <= 0 || n > maxSegments {
					return unsupported
				}
			}
			for j := range n {
				if err := emit(tick, v.Duration, i == len(r.Timeline)-1 && j == n-1); err != nil {
					return err
				}
				tick += v.Duration
			}
		}
		if len(r.URLs) > 0 && pos != int64(len(r.URLs)) {
			return unsupported
		}
		return nil
	}
	if r.Duration == 0 && len(r.URLs) == 1 && tm.duration > 0 {
		u := r.URLs[0]
		v, err := dashResource(r.base, u.Media, u.MediaRange)
		if err != nil {
			return err
		}
		return add(v, tm.duration)
	}
	if r.Duration <= 0 {
		return unsupported
	}
	seconds := float64(r.Duration) / float64(r.Scale)
	n := int64(math.Ceil(tm.duration / seconds))
	switch {
	case len(r.URLs) > 0:
		n = int64(len(r.URLs))
	case r.End != nil:
		n = *r.End - start + 1
	case tm.live:
		if tm.edge <= 0 {
			return unsupported
		}
		n = int64(math.Floor(tm.edge / seconds))
		pos = max(0, n-int64(math.Ceil(tm.depth/seconds)))
		r.sequence += pos
	}
	if n <= pos || n-pos > maxSegments || n > (math.MaxInt64-r.Offset)/r.Duration || n > math.MaxInt64-start {
		return unsupported
	}
	for pos < n {
		if err := emit(r.Offset+pos*r.Duration, r.Duration, pos == n-1); err != nil {
			return err
		}
	}
	return nil
}

// sidx offsets are relative to the byte after the box, not the beginning
// of the requested index range. Hierarchical references are not media bytes.
func sidx(data []byte, offset int64, base string, add func(resource, float64) error) error {
	u32 := binary.BigEndian.Uint32
	u64 := binary.BigEndian.Uint64
	for len(data) >= 8 {
		size := int64(u32(data))
		header := 8
		if size == 1 {
			if len(data) < 16 {
				return unsupported
			}
			size = int64(u64(data[8:]))
			header = 16
		}
		if size < int64(header) || size > int64(len(data)) || offset > math.MaxInt64-size {
			return unsupported
		}
		offset += size
		if string(data[4:8]) != "sidx" {
			data = data[size:]
			continue
		}
		box := data[header:size]
		if len(box) < 24 {
			return unsupported
		}
		scale := u32(box[8:])
		if scale == 0 {
			return unsupported
		}
		var first uint64
		switch box[0] {
		case 0:
			first = uint64(u32(box[16:]))
			box = box[20:]
		case 1:
			if len(box) < 32 {
				return unsupported
			}
			first = u64(box[20:])
			box = box[28:]
		default:
			return unsupported
		}
		if first > uint64(math.MaxInt64-offset) {
			return unsupported
		}
		offset += int64(first)
		entries := int(binary.BigEndian.Uint16(box[2:]))
		box = box[4:]
		if entries == 0 || entries*12 > len(box) {
			return unsupported
		}
		for range entries {
			n := int64(u32(box))
			d := float64(u32(box[4:])) / float64(scale)
			if n <= 0 || n > maxSegment || offset > math.MaxInt64-n {
				return unsupported
			}
			if err := add(resource{uri: base, offset: offset, length: n}, d); err != nil {
				return err
			}
			offset += n
			box = box[12:]
		}
		return nil
	}
	return unsupported
}

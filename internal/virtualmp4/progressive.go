package virtualmp4

import (
	"bytes"
	"encoding/binary"
)

// ProgressiveHeight identifies a front-indexed AVC/MP4A pair, not a guarantee
// of decoder support. Only a known moov may extend the initial probe, once.
// Do not use indexCursor.decode here: it rewrites metadata in its own buffer.
func ProgressiveHeight(prefix []byte, size int64, extend func(end int) []byte) int {
	const probeLimit = 4 << 20
	for off := 0; off+8 <= len(prefix); {
		p := prefix[off:]
		n := int64(binary.BigEndian.Uint32(p))
		header := 8
		if n == 1 && len(p) >= 16 {
			n, header = int64(binary.BigEndian.Uint64(p[8:])), 16
		}
		if n < int64(header) || n > int64(probeLimit-off) {
			return 0
		}
		end := off + int(n)
		switch string(p[4:8]) {
		case "ftyp", "skip", "wide", "free":
			off = end
		case "moov":
			if int64(end)+8 >= size {
				return 0
			}
			data := prefix
			if end > len(data) {
				data = extend(end)
				if len(data) != end || !bytes.HasPrefix(data, prefix) {
					return 0
				}
			}
			return progressiveMovie(data[off+header:end], uint64(end+8), uint64(size))
		default: // In particular, never search beyond mdat or moof.
			return 0
		}
	}
	return 0
}

// Restrict nested boxes to ordinary lengths and visit only known paths.
func frontBox(data []byte) (name string, body, rest []byte) {
	if len(data) < 8 {
		return "", nil, nil
	}
	n := binary.BigEndian.Uint32(data)
	if n < 8 || uint64(n) > uint64(len(data)) {
		return "", nil, nil
	}
	return string(data[4:8]), data[8:n], data[n:]
}

func frontChild(data []byte, want string) []byte {
	var found []byte
	for i := 0; len(data) > 0; i++ {
		name, body, rest := frontBox(data)
		if i >= maxFragments || body == nil {
			return nil
		}
		if name == want {
			if found != nil {
				return nil
			}
			found = body
		}
		data = rest
	}
	return found
}

func progressiveMovie(data []byte, start, size uint64) int {
	var height int
	var audio bool
	for i := 0; len(data) > 0; i++ {
		name, body, rest := frontBox(data)
		if i >= maxFragments || body == nil || name == "mvex" {
			return 0
		}
		data = rest
		if name != "trak" {
			continue
		}
		mdia := frontChild(body, "mdia")
		handler := frontChild(mdia, "hdlr")
		if len(handler) < 12 {
			return 0
		}
		stbl := frontChild(frontChild(mdia, "minf"), "stbl")
		entry := progressiveEntry(stbl, start, size)
		if entry == nil {
			return 0
		}
		switch string(handler[8:12]) {
		case "vide":
			if height != 0 || len(entry) < 86 || string(entry[4:8]) != "avc1" || !avcConfig(frontChild(entry[86:], "avcC")) {
				return 0
			}
			height = int(binary.BigEndian.Uint16(entry[34:]))
			if height == 0 || binary.BigEndian.Uint16(entry[32:]) == 0 {
				return 0
			}
		case "soun":
			if audio || len(entry) < 36 || string(entry[4:8]) != "mp4a" || len(frontChild(entry[36:], "esds")) < 8 {
				return 0
			}
			audio = true
		default:
			return 0
		}
	}
	if !audio {
		return 0
	}
	return height
}

// Require nonempty classic tables rather than a fragmented init segment's
// empty stbl. Check encoded lengths before trusting any untrusted count.
func progressiveEntry(stbl []byte, start, size uint64) []byte {
	u32 := binary.BigEndian.Uint32
	stsd := frontChild(stbl, "stsd")
	if len(stsd) < 24 || binary.BigEndian.Uint64(stsd) != 1 {
		return nil
	}
	entry := stsd[8:]
	if int(u32(entry)) != len(entry) || binary.BigEndian.Uint16(entry[14:]) != 1 {
		return nil
	}
	var r indexReader
	stsz, stts, stsc := frontChild(stbl, "stsz"), frontChild(stbl, "stts"), frontChild(stbl, "stsc")
	if !r.validTable("stsz", stsz) || !r.validTable("stts", stts) || !r.validTable("stsc", stsc) || len(stsc) < 20 || u32(stsc[8:]) != 1 {
		return nil
	}
	samples := u32(stsz[8:])
	if samples == 0 {
		return nil
	}
	var timed uint64
	for p := stts[8:]; len(p) > 0; p = p[8:] {
		count := u32(p)
		if count == 0 || u32(p[4:]) == 0 {
			return nil
		}
		timed += uint64(count)
	}
	if timed != uint64(samples) {
		return nil
	}
	co, wide := frontChild(stbl, "stco"), frontChild(stbl, "co64")
	if (co == nil) == (wide == nil) {
		return nil
	}
	name := "stco"
	if wide != nil {
		name, co = "co64", wide
	}
	if !r.validTable(name, co) || u32(co[4:]) == 0 || u32(co[4:]) > samples {
		return nil
	}
	if !progressiveChunks(stsz, stsc, co, wide != nil, start, size) {
		return nil
	}
	return entry
}

// The validated tables start at chunk 1 and use a single sample description.
// Walk each run and its offsets together, without expanding uniform sizes.
func progressiveChunks(stsz, stsc, co []byte, wide bool, start, size uint64) bool {
	u32 := binary.BigEndian.Uint32
	uniform, remaining := uint64(u32(stsz[4:])), uint64(u32(stsz[8:]))
	sizes := stsz[12:]
	chunks, offsets := u32(co[4:]), co[8:]
	for run := stsc[8:]; len(run) > 0; run = run[12:] {
		first, count := u32(run), u32(run[4:])
		next := chunks + 1
		if len(run) > 12 {
			next = u32(run[12:])
			if next <= first || next > chunks {
				return false
			}
		}
		n := uint64(next-first) * uint64(count)
		if count == 0 || n > remaining {
			return false
		}
		remaining -= n
		for chunk := first; chunk < next; chunk++ {
			var off uint64
			if wide {
				off, offsets = binary.BigEndian.Uint64(offsets), offsets[8:]
			} else {
				off, offsets = uint64(u32(offsets)), offsets[4:]
			}
			if off < start || off >= size {
				return false
			}
			length := uniform * uint64(count)
			if uniform == 0 {
				for range count {
					sample := u32(sizes)
					if sample == 0 {
						return false
					}
					length += uint64(sample)
					sizes = sizes[4:]
				}
			}
			if length > size-off {
				return false
			}
			start = off + length
		}
	}
	return remaining == 0
}

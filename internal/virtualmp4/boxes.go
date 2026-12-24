package virtualmp4

import (
	"encoding/binary"
	"slices"

	"github.com/Eyevinn/mp4ff/mp4"
)

// Acyclic allowlist, not a generic recursive box walk. Reject encrypted
// entries, auxiliary encryption data, external references and extra tracks
// before dispatching to any of mp4ff's type-specific decoders.
var children = map[string][]string{
	"moov": {"mvhd", "trak", "mvex", "udta", "iods"},
	"mvex": {"mehd", "trex"},
	"trak": {"tkhd", "edts", "mdia"},
	"edts": {"elst"},
	"mdia": {"mdhd", "hdlr", "minf", "elng"},
	"minf": {"vmhd", "smhd", "dinf", "stbl"},
	"dinf": {"dref"},
	"dref": {"url "},
	"stbl": {"stsd", "stts", "ctts", "stsc", "stsz", "stss", "stco", "co64", "sgpd", "sbgp", "sdtp"},
	"stsd": {"avc1", "mp4a"},
	"avc1": {"avcC", "btrt", "pasp", "colr", "clap", "fiel"},
	"mp4a": {"esds", "btrt"},
	"moof": {"mfhd", "traf"},
	"traf": {"tfhd", "tfdt", "trun"},
}

func (r *indexReader) validateChildren(parent string, data []byte) bool {
	allowed := children[parent]
	var seen uint32
	for len(data) > 0 {
		if len(data) < 8 || r.boxes.Add(1) > 16*maxFragments {
			return false
		}
		n := binary.BigEndian.Uint32(data)
		if n < 8 || uint64(n) > uint64(len(data)) {
			return false
		}
		name := string(data[4:8])
		payload := data[8:n]
		i := slices.Index(allowed, name)
		if i < 0 || seen&(1<<i) != 0 && name != "trun" {
			return false
		}
		seen |= 1 << i
		switch name {
		case "udta", "iods":
			// These movie-level tags are not part of the output. Treat the
			// contents as opaque, including any nested metadata containers.
			copy(data[4:8], "free")
		case "sgpd", "sbgp":
			// FFmpeg writes AAC roll recovery groups. Never pass arbitrary
			// group-specific counts or lengths through to a decoder.
			if len(payload) < 8 || string(payload[4:8]) != "roll" {
				return false
			}
			copy(data[4:8], "free")
		case "stsd", "dref":
			if len(payload) < 16 || binary.BigEndian.Uint64(payload) != 1 || uint64(binary.BigEndian.Uint32(payload[8:])) != uint64(len(payload)-8) {
				return false
			}
			payload = payload[8:]
		case "url ":
			if len(payload) != 4 || binary.BigEndian.Uint32(payload) != 1 {
				return false
			}
		case "avc1", "mp4a":
			header := 78
			if name == "mp4a" {
				header = 28
			}
			if len(payload) < header || binary.BigEndian.Uint16(payload[6:]) != 1 || binary.BigEndian.Uint16(payload[8:]) != 0 {
				return false
			}
			payload = payload[header:]
		case "avcC":
			if !avcConfig(payload) {
				return false
			}
		case "esds":
			if len(payload) > 256 || len(payload) < 8 || binary.BigEndian.Uint32(payload) != 0 {
				return false
			}
		case "stts", "ctts", "stsc", "stss", "stco", "co64", "stsz", "elst", "trun":
			if !r.validTable(name, payload) {
				return false
			}
		case "tkhd", "mvhd", "mdhd", "tfdt", "mehd":
			if len(payload) < 4 || payload[0] > 1 {
				return false
			}
		}
		if children[name] != nil && !r.validateChildren(name, payload) {
			return false
		}
		data = data[n:]
	}
	return seen != 0
}

func (r *indexReader) validTable(name string, p []byte) bool {
	if len(p) < 8 || p[0] > 1 || p[0] == 1 && name != "ctts" && name != "trun" && name != "elst" {
		return false
	}
	u32 := binary.BigEndian.Uint32
	count := u32(p[4:])
	p = p[8:]
	width := 4
	switch name {
	case "stsz":
		if len(p) < 4 {
			return false
		}
		if count != 0 { // uniform sample size
			width = 0
		}
		count, p = u32(p), p[4:]
	case "stts", "ctts", "co64":
		width = 8
	case "stsc":
		width = 12
		for entry := p; len(entry) >= 12; entry = entry[12:] {
			if u32(entry[8:]) != 1 {
				return false
			}
		}
	case "trun":
		// mp4ff checks the exact encoded size against the trun flags.
		return count > 0 && r.samples.Add(int64(count)) <= maxSamples
	case "elst":
		return count > 0 && count <= 2 && (len(p) == int(count)*12 || len(p) == int(count)*20)
	}
	return count <= maxSamples && int(count)*width == len(p)
}

func avcConfig(p []byte) bool {
	if len(p) < 7 || p[0] != 1 || p[4]&3 != 3 {
		return false
	}
	p = p[5:]
	for _, nal := range []byte{7, 8} {
		if len(p) == 0 {
			return false
		}
		count := p[0]
		if nal == 7 {
			count &= 31
		}
		if count == 0 {
			return false
		}
		p = p[1:]
		for range count {
			if len(p) < 3 {
				return false
			}
			size := int(binary.BigEndian.Uint16(p))
			if size == 0 || size > len(p)-2 || p[2]&31 != nal {
				return false
			}
			p = p[2+size:]
		}
	}
	return true
}

func validMovie(m *mp4.MoovBox, video bool) bool {
	t := m.Trak
	if m.Mvhd == nil || m.Mvhd.Timescale == 0 || t == nil || t.Tkhd == nil || t.Tkhd.TrackID == 0 || t.Mdia == nil {
		return false
	}
	md := t.Mdia
	if md.Mdhd == nil || md.Mdhd.Timescale == 0 || md.Hdlr == nil || md.Minf == nil || md.Minf.Dinf == nil || md.Minf.Stbl == nil {
		return false
	}
	s := md.Minf.Stbl
	if s.Stsd == nil || s.Stsz == nil || s.Stts == nil || s.Stsc == nil || (s.Stco == nil) == (s.Co64 == nil) {
		return false
	}
	if video {
		v := s.Stsd.AvcX
		return md.Hdlr.HandlerType == "vide" && md.Minf.Vmhd != nil && v != nil && v.Width > 0 && v.Height > 0 && v.AvcC != nil
	}
	a := s.Stsd.Mp4a
	if md.Hdlr.HandlerType != "soun" || md.Minf.Smhd == nil || a == nil || a.Esds == nil || a.Esds.FlagsAndPriority&0xe0 != 0 {
		return false
	}
	d := a.Esds.DecConfigDescriptor
	if d == nil || d.ObjectType != mp4.ObjectTypeAAC || d.StreamTypeValue() != mp4.StreamTypeAudio || d.DecSpecificInfo == nil {
		return false
	}
	asc := d.DecSpecificInfo.DecConfig
	return len(asc) >= 2 && asc[0]>>3 == 2 // AAC-LC
}

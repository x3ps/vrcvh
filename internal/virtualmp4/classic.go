package virtualmp4

import (
	"math"

	"github.com/Eyevinn/mp4ff/mp4"
)

func chunkCount(s *mp4.StblBox) int {
	if s.Stco != nil {
		return len(s.Stco.ChunkOffset)
	}
	return len(s.Co64.ChunkOffset)
}

func (t *track) classic(media []extent) bool {
	s := t.trak.Mdia.Minf.Stbl
	n := int(s.Stsz.SampleNumber)
	chunks := chunkCount(s)
	entries := s.Stsc.Entries
	if n == 0 || chunks == 0 || chunks > n || len(entries) == 0 || entries[0].FirstChunk != 1 || len(media) == 0 {
		return false
	}
	for i, e := range entries {
		if e.SamplesPerChunk == 0 || e.FirstChunk > uint32(chunks) || i > 0 && e.FirstChunk <= entries[i-1].FirstChunk {
			return false
		}
	}
	t.samples = make([]sample, n)
	at := 0
	for i, count := range s.Stts.SampleCount {
		duration := s.Stts.SampleTimeDelta[i]
		if count == 0 || duration == 0 || count > uint32(n-at) {
			return false
		}
		for range count {
			t.samples[at].duration = duration
			at++
		}
	}
	if at != n {
		return false
	}
	if c := s.Ctts; c != nil {
		at = 0
		for i, offset := range c.SampleOffset {
			end := c.EndSampleNr[i+1]
			if end <= uint32(at) || end > uint32(n) || c.Version == 0 && offset < 0 {
				return false
			}
			for at < int(end) {
				t.samples[at].cto = offset
				at++
			}
		}
		if at != n {
			return false
		}
	}
	if s.Stss != nil {
		var prev uint32
		for _, number := range s.Stss.SampleNumber {
			if number <= prev || number > uint32(n) {
				return false
			}
			t.samples[number-1].sync = true
			prev = number
		}
	}

	// Single-track input: chunks must be disjoint, in decode order, and
	// entirely within one of the (possibly multiple) mdat payloads.
	at = 0
	var end int64
	for i := range chunks {
		if len(entries) > 1 && entries[1].FirstChunk == uint32(i+1) {
			entries = entries[1:]
		}
		count := entries[0].SamplesPerChunk
		if count > uint32(n-at) {
			return false
		}
		var off int64
		if s.Stco != nil {
			off = int64(s.Stco.ChunkOffset[i])
		} else {
			if s.Co64.ChunkOffset[i] > math.MaxInt64 {
				return false
			}
			off = int64(s.Co64.ChunkOffset[i])
		}
		for len(media) > 0 && off >= media[0].end {
			media = media[1:]
		}
		if off < end || len(media) == 0 || off < media[0].start {
			return false
		}
		for range count {
			size := s.Stsz.SampleUniformSize
			if size == 0 {
				size = s.Stsz.SampleSize[at]
			}
			if size == 0 || int64(size) > media[0].end-off {
				return false
			}
			v := &t.samples[at]
			v.offset, v.size = off, size
			v.sync = v.sync || s.Stss == nil
			off += int64(size)
			at++
		}
		end = off
	}
	return at == n
}

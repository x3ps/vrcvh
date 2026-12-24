package virtualmp4

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Walk the short boxes in the synthetic files independently of both index
// readers and mp4ff. Return the box including its header and the next offset.
func rawBox(t *testing.T, data []byte, name string) ([]byte, int) {
	t.Helper()
	for pos := 0; len(data)-pos >= 8; {
		n := int(binary.BigEndian.Uint32(data[pos:]))
		if n < 8 || n > len(data)-pos {
			t.Fatalf("bad box size %d at %d looking for %s", n, pos, name)
		}
		if string(data[pos+4:pos+8]) == name {
			return data[pos : pos+n], pos + n
		}
		pos += n
	}
	t.Fatalf("missing %s", name)
	return nil, 0
}

func rawReferences(t *testing.T, data []byte) (idx, refs []byte, first int) {
	t.Helper()
	idx, end := rawBox(t, data, "sidx")
	be := binary.BigEndian
	header := 32
	off := uint64(be.Uint32(idx[24:]))
	if idx[8] == 1 {
		header = 40
		off = be.Uint64(idx[28:])
	}
	if idx[8] > 1 || off > uint64(len(data)-end) || len(idx) != header+12*int(be.Uint16(idx[header-2:])) {
		t.Fatal("invalid sidx header")
	}
	return idx, idx[header:], end + int(off)
}

func TestLazyVideoSAP(t *testing.T) {
	v, a, _, _ := indexedTracks(t)
	data := v.Source.(*loggedSource).data
	be := binary.BigEndian
	idx, refs, pos := rawReferences(t, data)
	// Use a non-default source ID, unrelated to the output video ID (1).
	moov, _ := rawBox(t, data, "moov")
	trak, _ := rawBox(t, moov[8:], "trak")
	tkhd, _ := rawBox(t, trak[8:], "tkhd")
	mvex, _ := rawBox(t, moov[8:], "mvex")
	trex, _ := rawBox(t, mvex[8:], "trex")
	be.PutUint32(tkhd[20+8*int(tkhd[8]):], 9)
	be.PutUint32(trex[12:], 9)
	be.PutUint32(idx[12:], 9)
	words := [...]uint32{0, 0x80000000, 0x90000000, 0x1000002a}
	for i := 0; i < len(refs); i += 12 {
		be.PutUint32(refs[i+8:], words[i/12%len(words)])
		moof, _ := rawBox(t, data[pos:], "moof")
		traf, _ := rawBox(t, moof[8:], "traf")
		tfhd, _ := rawBox(t, traf[8:], "tfhd")
		be.PutUint32(tfhd[12:], 9)
		pos += int(be.Uint32(refs[i:]))
	}
	_, audio, _ := rawReferences(t, a.Source.(*loggedSource).data)
	for i := 0; i < len(audio); i += 12 {
		be.PutUint32(audio[i+8:], 0xa0000000)
	}
	l, err := NewLazy(t.Context(), v, a, 0)
	if err != nil || l == nil {
		t.Fatal("lazy index", err)
	}
	out, err := io.ReadAll(io.NewSectionReader(l.Reader(t.Context()), 0, l.Size()))
	if err != nil {
		t.Fatal(err)
	}
	header, got, first := rawReferences(t, out)
	earliest := func(box []byte) uint64 {
		if box[8] == 0 {
			return uint64(be.Uint32(box[20:]))
		}
		return be.Uint64(box[20:])
	}
	if be.Uint32(header[12:]) != 1 || be.Uint32(header[16:]) != be.Uint32(idx[16:]) ||
		earliest(header) != earliest(idx) || len(got) != len(refs) {
		t.Fatal("lost video ID mapping, presentation clock or reference count")
	}
	pos = first
	for i := 0; i < len(got); i += 12 {
		n := int(be.Uint32(got[i:]))
		if n < 24 || n > len(out)-pos || !bytes.Equal(got[i+4:i+12], refs[i+4:i+12]) {
			t.Fatalf("reference %d: size %d, duration/SAP %x want %x", i/12, n, got[i+4:i+12], refs[i+4:i+12])
		}
		slot := out[pos : pos+n]
		for _, name := range []string{"moof", "mdat", "free"} {
			box, end := rawBox(t, slot, name)
			if end != len(box) {
				t.Fatalf("reference %d: unexpected bytes before %s", i/12, name)
			}
			slot = slot[end:]
		}
		if len(slot) != 0 {
			t.Fatalf("reference %d: residual bytes", i/12)
		}
		pos += n
	}
	if pos != len(out) {
		t.Fatal("references do not end at EOF")
	}
	request := func(method, span string, status int, want []byte) {
		t.Helper()
		r := httptest.NewRequest(method, "/movie.mp4", nil)
		r.Header.Set("Range", span)
		w := httptest.NewRecorder()
		http.ServeContent(w, r, "movie.mp4", time.Time{}, io.NewSectionReader(l.Reader(r.Context()), 0, l.Size()))
		if w.Code != status || status < 400 && !bytes.Equal(w.Body.Bytes(), want) {
			t.Fatalf("%s %s: status %d, %d bytes", method, span, w.Code, w.Body.Len())
		}
	}
	request("HEAD", "", 200, nil)
	for _, boundary := range []int{first, first + int(be.Uint32(got))} {
		request("GET", fmt.Sprintf("bytes=%d-%d", boundary-13, boundary+12), 206, out[boundary-13:boundary+13])
	}
	request("GET", fmt.Sprintf("bytes=%d-", len(out)), 416, nil)
}

func TestUnsafeLazyIndex(t *testing.T) {
	v, a, _, _ := indexedTracks(t)
	data := v.Source.(*loggedSource).data
	idx, refs, first := rawReferences(t, data)
	be := binary.BigEndian
	last := refs[len(refs)-12:]
	for _, tc := range []struct {
		name string
		word []byte
		bad  uint32
	}{
		{"foreign track", idx[12:], 9},
		{"wrong clock", idx[16:], be.Uint32(idx[16:]) + 1},
		{"shifted endpoint", refs[4:], be.Uint32(refs[4:]) + 1},
		{"reserved type", last[8:], 0xf0000000},
		{"outside interval", last[8:], 0x10000000 | be.Uint32(last[4:])},
		{"conflicting start", last[8:], 0x90000001},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := be.Uint32(tc.word)
			defer be.PutUint32(tc.word, old)
			be.PutUint32(tc.word, tc.bad)
			if l, err := NewLazy(t.Context(), v, a, 0); l != nil || !errors.Is(err, unsupported) {
				t.Fatalf("accepted unsafe video index: %v", err)
			}
		})
	}
	// A later moof is not fetched at startup. A claimed SAP cannot overrule
	// the non-sync flag when the reader finally seeks there.
	second := first + int(be.Uint32(refs))
	moof, _ := rawBox(t, data[second:], "moof")
	traf, _ := rawBox(t, moof[8:], "traf")
	trun, _ := rawBox(t, traf[8:], "trun")
	if trun[11]&5 != 5 {
		t.Fatal("fixture needs data offset and first-sample flags")
	}
	be.PutUint32(trun[20:], 0x01010000)
	be.PutUint32(refs[20:], 0x90000000)
	l, err := NewLazy(t.Context(), v, a, 0)
	if err != nil || l == nil {
		t.Fatal("unexpected scan of later fragment", err)
	}
	if _, err := l.part(t.Context(), 1); !errors.Is(err, unsupported) {
		t.Fatalf("accepted non-sync fragment: %v", err)
	}
}

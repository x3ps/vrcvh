package virtualmp4

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

type loggedSource struct {
	measuredSource
	mu    sync.Mutex
	reads []extent
}

func (s *loggedSource) ReadIndex(ctx context.Context, p []byte, off int64) (int, error) {
	s.mu.Lock()
	s.reads = append(s.reads, extent{off, off + int64(len(p))})
	s.mu.Unlock()
	return s.measuredSource.ReadIndex(ctx, p, off)
}

func indexedTracks(t *testing.T) (Input, Input, string, string) {
	t.Helper()
	return indexedTracksGOP(t, "12")
}

func indexedTracksGOP(t *testing.T, gop string) (Input, Input, string, string) {
	t.Helper()
	dir := t.TempDir()
	v, a := filepath.Join(dir, "video.mp4"), filepath.Join(dir, "audio.mp4")
	flags := "+empty_moov+default_base_moof+global_sidx"
	toolOutput(t, "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=256x144:duration=14.32:rate=24", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=14.32",
		"-map", "0:v", "-c:v", "libx264", "-threads", "1", "-g", gop, "-bf", "2", "-video_track_timescale", "90000", "-movflags", flags+"+frag_keyframe", v,
		"-map", "1:a", "-c:a", "aac", "-b:a", "160k", "-movflags", flags, "-frag_duration", "1150000", a)
	read := func(path string) Input {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return Input{&loggedSource{measuredSource: measuredSource{data: data}}, int64(len(data))}
	}
	return read(v), read(a), v, a
}

func TestInterleavedParts(t *testing.T) {
	v, a, vpath, apath := indexedTracks(t)
	l, err := NewLazy(t.Context(), v, a, 0)
	if err != nil || l == nil {
		t.Fatal("lazy init", err)
	}
	var joined bytes.Buffer
	joined.Write(l.init)
	for i := range l.parts {
		f, err := l.part(t.Context(), i)
		if err != nil {
			t.Fatalf("part %d: %v", i, err)
		}
		if _, err := io.Copy(&joined, io.NewSectionReader(f.Reader(t.Context()), 0, f.Size())); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(t.TempDir(), "joined.mp4")
	if err := os.WriteFile(path, joined.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	verifyPackets(t, vpath, path, "v")
	verifyPackets(t, apath, path, "a")
}

func TestLazySeek(t *testing.T) {
	v, a, vpath, apath := indexedTracks(t)
	l, err := NewLazy(t.Context(), v, a, 32)
	if err != nil || l == nil {
		t.Fatal(err)
	}
	r := l.Reader(t.Context())
	tail := make([]byte, 128)
	if n, err := r.ReadAt(tail, l.Size()-120); n != 120 || err != io.EOF {
		t.Fatal(n, err)
	}
	for j, in := range []Input{v, a} {
		s := in.Source.(*loggedSource)
		refs := l.tracks[j].refs
		middle := refs[len(refs)/2]
		for _, read := range s.reads {
			if read.start < middle.end && middle.start < read.end {
				t.Fatalf("cold seek touched middle: %v", read)
			}
		}
		if len(s.reads) > 10 || s.payloadBytes.Load() != 0 {
			t.Fatal("unbounded metadata or padding fetch", s.reads)
		}
	}
	body, err := io.ReadAll(io.NewSectionReader(r, 0, l.Size()))
	if err != nil || int64(len(body)) != l.Size() || !bytes.Equal(tail[:120], body[len(body)-120:]) {
		t.Fatal("unstable layout", err)
	}
	path := filepath.Join(t.TempDir(), "seek.mp4")
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
	verifyPackets(t, vpath, path, "v")
	verifyPackets(t, apath, path, "a")
	for _, at := range []string{"0", "7.2", "14", "1.2"} {
		out := toolOutput(t, "ffmpeg", "-v", "error", "-nostdin", "-xerror", "-ss", at, "-i", path, "-t", "0.15", "-map", "0:v", "-map", "0:a", "-threads", "1", "-f", "framecrc", "pipe:1")
		if !bytes.Contains(out, []byte("\n0,")) || !bytes.Contains(out, []byte("\n1,")) {
			t.Fatalf("seek %s: %s", at, out)
		}
	}
	for i := len(l.parts) - 1; i >= 0; i-- {
		part := l.parts[i]
		buf := make([]byte, part.end-part.start)
		if _, err := r.ReadAt(buf, part.start); err != nil || !bytes.Equal(buf, body[part.start:part.end]) {
			t.Fatal("changed after eviction", i, err)
		}
	}
}

func TestGlobalIndexAlternateClock(t *testing.T) {
	v, a, vpath, apath := indexedTracksGOP(t, "48")
	idx, refs, _ := rawReferences(t, v.Source.(*loggedSource).data)
	be := binary.BigEndian
	double := func(b []byte) {
		n := be.Uint32(b)
		if n>>31 != 0 {
			t.Fatal("clock overflow")
		}
		be.PutUint32(b, 2*n)
	}
	double(idx[16:])
	if idx[8] == 0 {
		double(idx[20:])
	} else {
		n := be.Uint64(idx[20:])
		if n>>63 != 0 {
			t.Fatal("timestamp overflow")
		}
		be.PutUint64(idx[20:], 2*n)
	}
	// Exercise a nonzero delta as well as FFmpeg's start-of-fragment SAP.
	be.PutUint32(refs[8:], 0x1000002a)
	for i := 0; i < len(refs); i += 12 {
		double(refs[i+4:])
		word := be.Uint32(refs[i+8:])
		delta := word & 0x0fffffff
		if delta>>27 != 0 {
			t.Fatal("SAP overflow")
		}
		be.PutUint32(refs[i+8:], word+delta)
	}
	if l, err := NewLazy(t.Context(), v, a, 32); err != nil || l != nil {
		t.Fatal("short pair rejected", err)
	}
	if l, err := NewLazy(t.Context(), v, a, 0); err != unsupported || l != nil {
		t.Fatal("lazy SAP clock accepted", err)
	}
	f, err := New(t.Context(), v, a)
	if err != nil {
		t.Fatal(err)
	}
	out, err := os.CreateTemp(t.TempDir(), "full-*.mp4")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.Copy(out, io.NewSectionReader(f.Reader(t.Context()), 0, f.Size())); err != nil {
		t.Fatal(err)
	}
	if err = out.Close(); err != nil {
		t.Fatal(err)
	}
	verifyPackets(t, vpath, out.Name(), "v")
	verifyPackets(t, apath, out.Name(), "a")
}
func TestGlobalIndex(t *testing.T) {
	v, a, _, _ := indexedTracks(t)
	for i, in := range []Input{v, a} {
		timeline, err := globalIndex(t.Context(), in, i == 0)
		if err != nil || timeline == nil {
			t.Fatal("global index", i, err)
		}
		tr, err := timeline.read(t.Context(), 0, true)
		if err != nil || tr == nil {
			t.Fatal("first part", i, err)
		}
		s := in.Source.(*loggedSource)
		for _, read := range s.reads {
			if read.start >= timeline.refs[1].start && read.start < timeline.refs[len(timeline.refs)-1].end {
				t.Fatalf("read later media at startup: %v", read)
			}
		}
		for _, tail := range []string{"free", "pssh", "moov"} {
			data := append(bytes.Clone(s.data), []byte("\x00\x00\x00\x08"+tail)...)
			_, err := globalIndex(t.Context(), Input{&measuredSource{data: data}, int64(len(data))}, i == 0)
			if (err == nil) != (tail == "free") {
				t.Errorf("tail %s: %v", tail, err)
			}
		}
		bad := bytes.Clone(s.data)
		binary.BigEndian.PutUint32(bad[bytes.Index(bad, []byte("trun"))+8:], 0)
		timeline.input.Source = &measuredSource{data: bad}
		if _, err := timeline.read(t.Context(), 0, true); err == nil {
			t.Fatal("accepted empty first trun")
		}
	}
}

package virtualmp4

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/Eyevinn/mp4ff/mp4"
)

// A sparse source whose bytes distinguish both the stream and the high
// offset word. No multi-gigabyte allocation or file is needed.
type sparsePayload byte

func (s sparsePayload) ReadIndex(context.Context, []byte, int64) (int, error) {
	return 0, errors.New("unexpected metadata read")
}

func (s sparsePayload) ReadAt(_ context.Context, p []byte, off int64) (int, error) {
	for i := range p {
		p[i] = byte(s) + byte(off>>32) + byte(off)
		off++
	}
	return len(p), nil
}

func muxTracks(t *testing.T, videoSize uint32, delay uint64) (*File, *mp4.MoovBox) {
	t.Helper()
	v := mp4.CreateEmptyTrak(1, 1000, "video", "und")
	v.Mdia.Minf.Stbl.Stsd.AddChild(mp4.CreateVisualSampleEntryBox("avc1", 1920, 1080, nil))
	a := mp4.CreateEmptyTrak(1, 48000, "audio", "und")
	if err := a.SetAACDescriptor(2, 48000); err != nil {
		t.Fatal(err)
	}
	tracks := [2]*track{
		{trak: v, movieScale: 1000, samples: []sample{
			{offset: 1 << 33, size: videoSize, duration: 250, sync: true},
			{offset: 1<<33 + int64(videoSize), size: videoSize, duration: 250},
		}},
		{trak: a, movieScale: 1000, baseDTS: delay, samples: []sample{
			{offset: 16, size: 4, duration: 12000, sync: true},
			{offset: 20, size: 4, duration: 12000, sync: true},
		}},
	}
	f, err := mux(t.Context(), tracks, [2]Source{sparsePayload(0), sparsePayload(128)})
	if err != nil {
		t.Fatal(err)
	}
	r := io.NewSectionReader(f.Reader(t.Context()), 0, f.Size())
	ftyp, err := mp4.DecodeBox(0, r)
	if err != nil {
		t.Fatal(err)
	}
	box, err := mp4.DecodeBox(ftyp.Size(), r)
	if err != nil {
		t.Fatal(err)
	}
	mdat, err := mp4.DecodeHeader(r)
	if err != nil {
		t.Fatal(err)
	}
	if mdat.Name != "mdat" || mdat.Size+box.Size()+ftyp.Size() != uint64(f.Size()) || mdat.Size-uint64(mdat.Hdrlen) != 2*uint64(videoSize)+8 {
		t.Fatalf("bad mdat: %+v, file size %d", mdat, f.Size())
	}
	return f, box.(*mp4.MoovBox)
}

func TestWideChunkOffsets(t *testing.T) {
	f, moov := muxTracks(t, 1<<31, 0)
	end := uint64(f.Size())
	v := moov.Traks[0].Mdia.Minf.Stbl.Co64.ChunkOffset
	a := moov.Traks[1].Mdia.Minf.Stbl.Co64.ChunkOffset
	if v[0] != end-(1<<32)-8 || a[0] != end-(1<<31)-8 || v[1] != a[0]+4 || a[1] != end-4 {
		t.Fatalf("chunk offsets: video %v, audio %v, end %d", v, a, end)
	}
	r := f.Reader(t.Context())
	p := make([]byte, 8)
	n, err := r.ReadAt(p, int64(a[1])-2)
	if err != io.EOF || n != 6 || !bytes.Equal(p[:n], []byte{0, 1, 148, 149, 150, 151}) {
		t.Fatalf("tail: %x, %v", p[:n], err)
	}
	n, err = r.ReadAt(p, int64(a[0])-2)
	if err != nil || n != len(p) || !bytes.Equal(p, []byte{0, 1, 144, 145, 146, 147, 2, 3}) {
		t.Fatalf("backward read across streams: %x, %v", p[:n], err)
	}
}

func TestAudioDecodeOrigin(t *testing.T) {
	f, moov := muxTracks(t, 8, 4800)
	a := moov.Traks[1]
	edits := a.Edts.Elst[0].Entries
	scale := uint64(moov.Mvhd.Timescale)
	if len(edits) != 2 || edits[0].MediaTime != -1 || edits[0].SegmentDuration != scale/10 ||
		edits[1].MediaTime != 0 || edits[1].SegmentDuration != scale/2 || moov.Mvhd.Duration != scale*6/10 {
		t.Fatalf("expected 100 ms of silence before 500 ms of audio: %+v, duration %d", edits, moov.Mvhd.Duration)
	}
	p := make([]byte, 4)
	n, err := f.Reader(t.Context()).ReadAt(p, int64(a.Mdia.Minf.Stbl.Stco.ChunkOffset[0]))
	if err != nil || n != len(p) || !bytes.Equal(p, []byte{144, 145, 146, 147}) {
		t.Fatalf("first audio chunk: %x, %v", p[:n], err)
	}
}

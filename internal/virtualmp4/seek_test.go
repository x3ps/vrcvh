package virtualmp4

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/Eyevinn/mp4ff/mp4"
)

type blockedIndex struct {
	Source
	off              int64
	calls            atomic.Int32
	started, release chan struct{}
}

func (s *blockedIndex) ReadIndex(ctx context.Context, p []byte, off int64) (int, error) {
	if off == s.off && s.calls.Add(1) == 1 {
		close(s.started)
		select {
		case <-s.release:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	return s.Source.ReadIndex(ctx, p, off)
}

func TestLazyViewers(t *testing.T) {
	v, a, _, _ := indexedTracks(t)
	timeline, err := globalIndex(t.Context(), v, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, cancelFirst := range []bool{false, true} {
		t.Run(map[bool]string{true: "cancel-producer", false: "cancel-waiter"}[cancelFirst], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { testLazyCancellation(t, timeline, v, a, cancelFirst) })
		})
	}
}

func testLazyCancellation(t *testing.T, timeline *timeline, v, a Input, cancelFirst bool) {
	const i = 8
	gate := &blockedIndex{Source: v.Source, off: timeline.refs[i].start, started: make(chan struct{}), release: make(chan struct{})}
	l, err := NewLazy(t.Context(), Input{gate, v.Size}, a, 0)
	if err != nil {
		t.Fatal(err)
	}
	read := func(ctx context.Context) error {
		var buf [8]byte
		_, err := l.Reader(ctx).ReadAt(buf[:], l.parts[i].start)
		if err == nil && string(buf[4:]) != "moof" {
			return errors.New("bad fragment header")
		}
		return err
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first, second := t.Context(), ctx
	if cancelFirst {
		first, second = second, first
	}
	result := make(chan error, 2)
	go func() { result <- read(first) }()
	<-gate.started
	go func() { result <- read(second) }()
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			if err := read(t.Context()); err != nil {
				t.Error(err)
			}
		})
	}
	synctest.Wait()
	cancel()
	synctest.Wait()
	close(gate.release)
	wg.Wait()
	x, y := <-result, <-result
	if x == nil {
		x, y = y, x
	}
	if !errors.Is(x, context.Canceled) || y != nil || l.Failed() {
		t.Fatal("viewer cancellation leaked", x, y)
	}
	if n := gate.calls.Load(); cancelFirst && n != 2 || !cancelFirst && n != 1 {
		t.Fatalf("parallel index requests: %d", n)
	}
}

func TestLazyIndependentSeeks(t *testing.T) {
	v, a, _, _ := indexedTracksGOP(t, "10")
	video, err := globalIndex(t.Context(), v, true)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		gate := &blockedIndex{Source: v.Source, off: video.refs[7].start, started: make(chan struct{}), release: make(chan struct{})}
		l, err := NewLazy(t.Context(), Input{gate, v.Size}, a, 0)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := l.part(t.Context(), 7)
			done <- err
		}()
		<-gate.started
		defer func() {
			if err := <-done; err != nil {
				t.Error(err)
			}
		}()
		defer close(gate.release)
		// All four positions used to contend for the same modulo slot.
		for _, i := range []int{15, 23, 31} {
			part, err := l.part(t.Context(), i)
			if err != nil {
				t.Fatal(err)
			}
			if string(part.header[4:8]) != "moof" {
				t.Fatalf("invalid segment %d", i)
			}
		}
	})
}

type interruptedIndex struct {
	Source
	off   int64
	calls atomic.Int32
}

func (s *interruptedIndex) ReadIndex(ctx context.Context, p []byte, off int64) (int, error) {
	if off == s.off && s.calls.Add(1) == 1 {
		return 0, io.ErrUnexpectedEOF
	}
	return s.Source.ReadIndex(ctx, p, off)
}

func TestLazyMetadataRecovery(t *testing.T) {
	v, a, _, _ := indexedTracksGOP(t, "10")
	audio, err := globalIndex(t.Context(), a, false)
	if err != nil {
		t.Fatal(err)
	}
	gate := &interruptedIndex{Source: a.Source, off: audio.refs[2].start}
	l, err := NewLazy(t.Context(), v, Input{gate, a.Size}, 0)
	if err != nil {
		t.Fatal(err)
	}
	i := 0
	for l.parts[i].audioEnd <= 2 {
		i++
	}
	// An audio error can cancel its sibling before video validation starts.
	// Establish the warm video entry before testing recovery of the pair.
	if _, err := l.tracks[0].metadata(t.Context(), i, false); err != nil {
		t.Fatal(err)
	}
	video := v.Source.(*loggedSource)
	before := len(video.reads)
	if _, err := l.part(t.Context(), i); !errors.Is(err, io.ErrUnexpectedEOF) || !IsAudioError(err) || l.Failed() {
		t.Fatal("audio interruption retired output", err)
	}
	if _, err := l.part(t.Context(), i); err != nil || len(video.reads) != before {
		t.Fatal("retry lost validated video metadata", err)
	}
	if _, err := l.part(t.Context(), i+1); err != nil || gate.calls.Load() != 2 {
		t.Fatal("adjacent segment reloaded overlapping AAC", err, gate.calls.Load())
	}
	var saved [4]*File
	positions := [...]int{7, 15, 23, 31}
	for j, pos := range positions {
		saved[j], err = l.part(t.Context(), pos)
		if err != nil {
			t.Fatal(err)
		}
	}
	for j, pos := range positions {
		if got, err := l.part(t.Context(), pos); err != nil || got != saved[j] {
			t.Fatal("rebuilt warm segment", pos, err)
		}
	}
}

func TestLazyByteEviction(t *testing.T) {
	var cache lazyCache[File]
	limit := 2*(&File{}).retainedBytes() + 100
	load := func(key, capacity int) *File {
		t.Helper()
		f, err := cache.get(t.Context(), key, limit, (*File).retainedBytes, func(context.Context) (*File, error) {
			return &File{header: make([]byte, 1, capacity)}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	a, b := load(7, 40), load(15, 60)
	if load(7, 40) != a {
		t.Fatal("evicted before byte budget")
	}
	c := load(23, 60)
	large := load(31, limit+1)
	if load(31, limit+1) == large || load(7, 40) != a || load(23, 60) != c || load(15, 60) == b {
		t.Fatal("expected only the cold entry evicted and oversized entry bypassed")
	}
}

func TestLazyMalformedReference(t *testing.T) {
	v, a, _, _ := indexedTracks(t)
	idx, err := globalIndex(t.Context(), v, true)
	if err != nil {
		t.Fatal(err)
	}
	last := idx.refs[len(idx.refs)-1]
	for _, tc := range []struct {
		name, box string
		offset    int
		value     uint32
	}{
		{"non-sync", "trun", 12, mp4.NonSyncSampleFlags},
		{"outside-mdat", "trun", 8, 0x7fffffff},
		{"discontinuity", "tfdt", 8, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := bytes.Clone(v.Source.(*loggedSource).data)
			tail := data[last.start:last.end]
			at := bytes.Index(tail, []byte(tc.box))
			if at < 0 {
				t.Fatal("missing fixture box")
			}
			binary.BigEndian.PutUint32(tail[at+4+tc.offset:], tc.value)
			l, err := NewLazy(t.Context(), Input{&measuredSource{data: data}, v.Size}, a, 0)
			if err != nil {
				t.Fatal("read damaged tail during startup", err)
			}
			var buf [8]byte
			if n, err := l.Reader(t.Context()).ReadAt(buf[:], l.Size()-8); n != 0 || !errors.Is(err, unsupported) || !l.Failed() {
				t.Fatal("served corrupt media", n, err)
			}
		})
	}
}

package cache

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
)

func openData(name string) (*os.File, error) {
	if st, err := os.Lstat(name); err == nil && !st.Mode().IsRegular() {
		return nil, errors.New("invalid media file")
	} else if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	return os.OpenFile(name, os.O_CREATE|os.O_RDWR, 0600)
}

func (f *File) chunk(start int64) string {
	return filepath.Join(f.o.Dir, "block-"+strconv.FormatInt(start, 10))
}

func (f *File) reset() error {
	if f.o.Commit != nil {
		return f.o.Commit(Range{})
	}
	return nil
}

// A partial without a strong validator cannot be safely joined to fresh data.
// A complete interval can still be published offline after a crash.
func (f *File) restore(ranges []Range) error {
	info, err := f.disk.Stat()
	if err != nil {
		return err
	}
	valid := f.size > 0 && info.Size() <= f.size
	if valid && len(ranges) == 1 && ranges[0] == (Range{0, f.size}) && info.Size() == f.size {
		f.done = f.size
		f.linear = true
		f.blocks[0] = &block{available: f.size, durable: true}
		return nil
	}
	for _, r := range ranges {
		if !valid || f.linear || r.Start < 0 || r.Start%blockSize != 0 || r.End <= r.Start || r.End > f.size || r.End-r.Start != min(blockSize, f.size-r.Start) || f.blocks[r.Start] != nil {
			valid = false
			break
		}
		if f.chunks {
			st, err := os.Lstat(f.chunk(r.Start))
			if err != nil || !st.Mode().IsRegular() || st.Size() != r.End-r.Start {
				valid = false
				break
			}
		} else if info.Size() < r.End {
			valid = false
			break
		}
		f.blocks[r.Start] = &block{available: r.End, durable: true}
		f.done += r.End - r.Start
	}
	if valid && len(ranges) > 0 && (f.ready() || f.etag != "") {
		return nil
	}
	if len(ranges) > 0 {
		if err := f.reset(); err != nil {
			return err
		}
		clear(f.blocks)
		f.done = 0
	}
	return f.disk.Truncate(0)
}

func (f *File) reserve(n int64) error {
	if f.o.Reserve != nil {
		return f.o.Reserve(n)
	}
	return nil
}

// On a non-sparse filesystem assemble only after all readers have left. Keep
// chunks intact until the destination is synced so interrupted assembly retries.
func (f *File) assemble() error {
	if err := f.disk.Truncate(0); err != nil {
		return err
	}
	for start := int64(0); start < f.size; {
		n := min(blockSize, f.size-start)
		if err := f.reserve(n); err != nil {
			return err
		}
		in, err := os.Open(f.chunk(start))
		if err != nil {
			return err
		}
		_, err = io.CopyN(f.disk, in, n)
		in.Close()
		if err != nil {
			return storageFull
		}
		start += n
	}
	if err := f.disk.Sync(); err != nil {
		return storageFull
	}
	for start := int64(0); start < f.size; start += min(blockSize, f.size-start) {
		if err := os.Remove(f.chunk(start)); err != nil {
			return err
		}
	}
	return nil
}

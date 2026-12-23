package cache

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
)

func decimal(s string) (int64, bool) {
	if s == "" {
		return 0, false
	}
	for i := range s {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseUint(s, 10, 63)
	return int64(n), err == nil
}

// A server can ignore unknown range units or requests for multiple intervals.
func selection(value string, size int64) (Range, int) {
	full := Range{0, size}
	unit, v, ok := strings.Cut(value, "=")
	if !ok || !strings.EqualFold(unit, "bytes") || strings.Contains(v, ",") {
		return full, 200
	}
	left, right, ok := strings.Cut(strings.TrimSpace(v), "-")
	if !ok {
		return Range{}, 416
	}
	if left == "" {
		n, ok := decimal(right)
		if !ok || n == 0 {
			return Range{}, 416
		}
		return Range{size - min(size, n), size}, 206
	}
	start, ok := decimal(left)
	if !ok || start >= size {
		return Range{}, 416
	}
	end := size
	if right != "" {
		n, ok := decimal(right)
		if !ok || n < start {
			return Range{}, 416
		}
		end = min(n, size-1) + 1
	}
	return Range{start, end}, 206
}

func (f *File) Serve(w http.ResponseWriter, r *http.Request, contentType string) error {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		w.WriteHeader(405)
		return nil
	}
	if err := f.start(); err != nil {
		return err
	}
	defer f.wg.Done()
	f.mu.Lock()
	size, tag, ready, linear := f.size, f.etag, f.ready(), f.linear
	f.mu.Unlock()
	seekable := !linear || ready
	h := w.Header()
	h.Set("Cache-Control", "private, no-store")
	h.Set("Referrer-Policy", "no-referrer")
	selected, status := Range{0, size}, 200
	if match := r.Header.Get("If-Range"); seekable && (match == "" || match == tag) {
		selected, status = selection(r.Header.Get("Range"), size)
		if status == 416 {
			h.Set("Content-Range", fmt.Sprintf("bytes */%d", size))
			h.Set("Content-Length", "0")
			w.WriteHeader(416)
			return nil
		}
	}
	// Verify the origin honors the requested mode before promising a 206.
	if r.Method == http.MethodGet {
		_, _, linear, err := f.available(r.Context(), selected.Start, true, false)
		if err != nil {
			return err
		}
		f.mu.Lock()
		tag, size = f.etag, f.size
		f.mu.Unlock()
		if linear && !ready {
			selected, status, seekable = Range{0, size}, 200, false
		}
	}
	h.Set("Content-Type", contentType)
	if tag != "" {
		h.Set("ETag", tag)
	}
	if seekable {
		h.Set("Accept-Ranges", "bytes")
	} else {
		h.Set("Accept-Ranges", "none")
	}
	if status == 206 {
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", selected.Start, selected.End-1, size))
	}
	if size > 0 {
		h.Set("Content-Length", strconv.FormatInt(selected.End-selected.Start, 10))
	}
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		return nil
	}
	return f.stream(w, r, selected)
}

func (f *File) stream(w http.ResponseWriter, r *http.Request, selected Range) error {
	var chunk *os.File
	var chunkStart int64
	defer func() {
		if chunk != nil {
			chunk.Close()
		}
	}()
	buf := make([]byte, 64<<10)
	first := true
	for pos := selected.Start; selected.End == 0 || pos < selected.End; {
		start, end, linear, err := f.available(r.Context(), pos, false, false)
		if err != nil {
			return err
		}
		if end == pos {
			return nil
		}
		if selected.End > 0 {
			end = min(end, selected.End)
		}
		disk, offset := f.disk, pos
		if f.chunks && !linear {
			if chunk == nil || chunkStart != start {
				if chunk != nil {
					chunk.Close()
				}
				chunk, err = os.Open(f.chunk(start))
				if err != nil {
					return err
				}
				chunkStart = start
			}
			disk, offset = chunk, pos-start
		}
		n, err := disk.ReadAt(buf[:min(int64(len(buf)), end-pos)], offset)
		if err != nil {
			return err
		}
		written, err := w.Write(buf[:n])
		if err != nil {
			return err
		}
		if written != n {
			return io.ErrShortWrite
		}
		if first || n < 4096 {
			// Follow Unwrap through the server's bandwidth-limiting writer.
			if err := http.NewResponseController(w).Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
				return err
			}
		}
		first = false
		pos += int64(n)
	}
	return nil
}

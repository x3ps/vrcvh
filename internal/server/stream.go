package server

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"vrcvh/internal/observe"
)

var streamSequence atomic.Uint64

// ServeContent discards copy errors. A successful status alone doesn't mean
// the reader received the promised range, or even a single byte.
func (w *limitedWriter) incomplete() bool {
	length := w.Header().Get("Content-Length")
	if length == "" {
		return false
	}
	n, err := strconv.ParseInt(length, 10, 64)
	return err != nil || n != w.written
}

func (w *limitedWriter) delivered(r *http.Request) bool {
	return r.Method == http.MethodGet && (w.status == http.StatusOK || w.status == http.StatusPartialContent) && w.written > 0
}

func (w *limitedWriter) played(r *http.Request, err error) bool {
	return w.delivered(r) && err == nil && !w.failed && w.ctx.Err() == nil && !w.incomplete()
}

func (w *limitedWriter) logStream(ctx context.Context, logger *slog.Logger, ss *session, r *http.Request, err error) {
	route, height := ss.task.representation()
	cache, wait := observe.StreamCache(ctx)
	status := w.status
	if status == 0 && err == nil {
		status = http.StatusOK // implicit status, e.g. a playlist HEAD
	}
	head := r.Method == http.MethodHead
	short := !head && (status == 200 || status == 206) && w.incomplete()
	result := "complete"
	switch {
	case r.Context().Err() == context.Canceled:
		result = "client_cancelled"
	case r.Context().Err() == context.DeadlineExceeded:
		result = "request_timeout"
	case ctx.Err() != nil:
		result = "session_cancelled"
	case w.failed:
		result = "write_failed"
	case err != nil || status >= 400:
		result = "failed"
	case short:
		result = "incomplete"
	case head:
		result = "head"
	case w.written == 0:
		result = "no_body"
	case route == "cache" || route == "assembled_mp4":
		cache = "hit"
	}
	player := ss.input.Player
	switch player {
	case "avpro", "unity", "web":
	default:
		player = "unknown"
	}
	logger.DebugContext(ctx, "stream", "stream_op", streamSequence.Add(1), "player", player,
		"route", route, "height", height, "status", status, "result", result,
		"segment", segmentNumber(r.PathValue("name")), "range", servedRange(w.Header()),
		"first_byte", w.first, "elapsed", time.Since(w.start), "bytes", w.written,
		"incomplete", short, "cache", cache, "network_wait", wait)
}

// Only numbers extracted from local resource names and response ranges may
// enter the log. Never echo a request path, Range header or multipart boundary.
func segmentNumber(name string) int64 {
	stem, ext, _ := strings.Cut(name, ".")
	switch ext {
	case "m4s", "ts", "aac":
		if i := strings.LastIndexByte(stem, '-'); i >= 0 {
			stem = strings.TrimPrefix(stem[i+1:], "s")
		}
		if n, err := strconv.ParseUint(stem, 10, 63); err == nil {
			return int64(n)
		}
	}
	return -1
}

func servedRange(h http.Header) string {
	value, ok := strings.CutPrefix(h.Get("Content-Range"), "bytes ")
	if !ok {
		if strings.HasPrefix(h.Get("Content-Type"), "multipart/byteranges") {
			return "multiple"
		}
		return "none"
	}
	span, _, _ := strings.Cut(value, "/")
	left, right, _ := strings.Cut(span, "-")
	start, e1 := strconv.ParseUint(left, 10, 63)
	end, e2 := strconv.ParseUint(right, 10, 63)
	if e1 != nil || e2 != nil || end < start {
		return "unsatisfied"
	}
	return strconv.FormatUint(start, 10) + "-" + strconv.FormatUint(end, 10)
}

// Package api defines the wire contract shared by VRCVH clients and handlers.
package api

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"
)

type ResolveRequest struct {
	URL       string `json:"url"`
	Player    string `json:"player"`
	Quality   string `json:"quality"`
	MaxHeight int    `json:"max_height,omitempty"`
}

type Resolution struct {
	SessionID   string    `json:"session_id"`
	PlaybackURL string    `json:"playback_url"`
	ExpiresAt   time.Time `json:"expires_at"`
}

type Page[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor"`
}

func PageParams(r *http.Request) (limit int, cursor string) {
	q := r.URL.Query()
	limit, err := strconv.Atoi(q.Get("limit"))
	if err != nil || limit <= 0 {
		limit = 50
	}
	return min(limit, 200), q.Get("cursor")
}

func ID() string {
	var id [16]byte
	rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

func Digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// Error contains only information safe to disclose to a client. Status is
// carried by HTTP, never taken from the JSON payload.
type Error struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func Err(status int, code, message string) error {
	return &Error{Status: status, Code: code, Message: message}
}

type envelope struct {
	Error *Error `json:"error"`
}

func Fail(w http.ResponseWriter, err error) {
	var e *Error
	if !errors.As(err, &e) || e.Status < 400 || e.Status > 599 {
		e = &Error{Status: 500, Code: "internal_error", Message: "Internal server error"}
	}
	JSON(w, e.Status, envelope{Error: e})
}

func JSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if status == http.StatusNoContent {
		w.WriteHeader(status)
		return
	}
	data, err := json.Marshal(v)
	if err != nil {
		Fail(w, err)
		return
	}
	w.WriteHeader(status)
	w.Write(data)
}

// Allow for JSON escaping of a 1 MiB cookie file. Streaming uploads bypass
// Decode and enforce their own resource-specific limits.
const maxRequest = 8 << 20

func Decode(r *http.Request, v any) error {
	if err := decode(r.Body, maxRequest, v, true); err != nil {
		return Err(400, "invalid_json", "Invalid or oversized JSON request")
	}
	return nil
}

func decode(body io.Reader, limit int64, v any, strict bool) error {
	d := json.NewDecoder(http.MaxBytesReader(nil, io.NopCloser(body), limit))
	if strict {
		d.DisallowUnknownFields()
	}
	// Decoding through an interface pointer lets us reject a top-level null
	// instead of silently turning it into an all-zero request.
	if err := d.Decode(&v); err != nil {
		return err
	}
	if strict && v == nil {
		return errors.New("null request")
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("expected end of JSON")
	}
	return nil
}

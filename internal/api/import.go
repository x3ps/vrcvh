package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
)

// ImportRequest.Path is relative to the server's import root, never the
// client's upload path. Size is the length of an uploaded file in bytes.
type ImportRequest struct {
	Mode, Title, URL, SHA256, Path string
	Size                           int64
}

type ImportResult struct {
	Video  json.RawMessage `json:"video"`
	SHA256 string          `json:"sha256"`
}

func (c *Client) Import(ctx context.Context, in ImportRequest, body io.Reader) (ImportResult, error) {
	var result ImportResult
	q := url.Values{"mode": {in.Mode}, "title": {in.Title}}
	if in.Mode == "link" || in.Mode == "reference" {
		q.Set("path", in.Path)
	}
	// Keep source URLs (which may contain credentials) out of request targets.
	resp, err := c.open(ctx, http.MethodPost, "/videos/import?"+q.Encode(), body, "application/octet-stream", &in)
	if err != nil {
		return result, err
	}
	defer resp.Body.Close()
	var video struct{ ID, State string }
	if (resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK) ||
		decode(resp.Body, 1<<20, &result, false) != nil ||
		json.Unmarshal(result.Video, &video) != nil || video.ID == "" || video.State != "ready" {
		return ImportResult{}, errResponse
	}
	if in.SHA256 != "" && result.SHA256 != in.SHA256 {
		return ImportResult{}, errors.New("server did not confirm the uploaded file digest")
	}
	return result, nil
}

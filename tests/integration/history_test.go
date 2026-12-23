package integration_test

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"vrcvh/internal/api"
	"vrcvh/internal/library"
)

func TestHistoryPrivacy(t *testing.T) {
	const base = "cache.min_free_space = '1MiB'\n"
	dir := t.TempDir()
	s := openMediaServer(t, dir, base)
	defer func() { s.Close() }()
	restart := func(doc string) {
		t.Helper()
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		s = openMediaServer(t, dir, base+doc)
	}
	public, data := importFixture(t, s, testToken)
	r := httptest.NewRequest("POST", "http://"+s.C.Server.Listen+"/api/v1/videos/import?title=PRIVATE_TITLE_MARKER", bytes.NewReader(data))
	r.RemoteAddr = "127.0.0.1:3210"
	r.Header.Set("Authorization", "Bearer "+testToken)
	r.Header.Set("Content-Type", "application/octet-stream")
	r.Header.Set("X-Source-URL", "https://private.example.org/movie.mp4?token=SECRET_QUERY_MARKER")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	var imported struct {
		Video library.Video `json:"video"`
	}
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &imported) != nil || imported.Video.ID == "" {
		t.Fatalf("private import: %d %s", w.Code, w.Body)
	}
	private := imported.Video.ID
	play := func(id string) {
		t.Helper()
		w := callAPI(t, s, testToken, "POST", "/videos/"+id+"/play", struct{}{}, 200)
		var res api.Resolution
		dec := json.NewDecoder(w.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&res); err != nil || res.SessionID == "" || res.PlaybackURL == "" || res.ExpiresAt.IsZero() {
			t.Fatalf("unexpected playback response: %v", err)
		}
		callAPI(t, s, testToken, "DELETE", "/sessions/"+res.SessionID, nil, 204)
	}
	type event struct {
		ID      string `json:"id"`
		VideoID string `json:"video_id"`
		Source  string `json:"source"`
		IP      string `json:"ip"`
	}
	list := func(filter string) api.Page[event] {
		t.Helper()
		w := callAPI(t, s, testToken, "GET", "/history"+filter, nil, 200)
		for _, secret := range []string{"PRIVATE_TITLE_MARKER", "SECRET_QUERY_MARKER", "://", testToken, `"position"`} {
			if strings.Contains(w.Body.String(), secret) {
				t.Fatal("private data in history")
			}
		}
		var page api.Page[event]
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		return page
	}
	checkStats := func(want int) {
		t.Helper()
		w := callAPI(t, s, testToken, "GET", "/stats", nil, 200)
		var stats struct {
			Activity struct {
				Resolves int `json:"resolves"`
			} `json:"activity"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &stats); err != nil || stats.Activity.Resolves != want {
			t.Fatalf("resolves %d, want %d: %v", stats.Activity.Resolves, want, err)
		}
	}
	play(public)
	play(private)
	page := list("?limit=1")
	if len(page.Items) != 1 || page.Items[0].VideoID != private || page.NextCursor == "" || page.Items[0].Source != "private.example.org" {
		t.Fatalf("latest: %+v", page)
	}
	next := list("?limit=1&cursor=" + page.NextCursor)
	if len(next.Items) != 1 || next.Items[0].VideoID != public || next.Items[0].IP != "" || next.NextCursor != "" {
		t.Fatalf("older: %+v", next)
	}
	checkStats(2)
	restart("history.enabled = false")
	play(public)
	if len(list("").Items) != 2 {
		t.Fatal("history disabled but play was recorded")
	}
	checkStats(3)
	restart("history.record_ip = true")
	play(public)
	if p := list("?source=media.example.org"); len(p.Items) != 2 || p.Items[0].IP != "127.0.0.1" || p.Items[1].IP != "" {
		t.Fatal("source filter or IP opt-in failed")
	}
	callAPI(t, s, testToken, "POST", "/videos/"+private+"/unpin", nil, 200)
	callAPI(t, s, testToken, "DELETE", "/videos/"+private, nil, 200)
	if p := list("?source=private.example.org"); len(p.Items) != 1 || p.Items[0].VideoID != "" {
		t.Fatal("deletion must retain a source-only event")
	}
	if _, err := s.DB.Exec(`UPDATE history SET watched_at=unixepoch()-31*86400 WHERE id=?`, page.Items[0].ID); err != nil {
		t.Fatal(err)
	}
	callAPI(t, s, testToken, "DELETE", "/history?before=", nil, 400)
	callAPI(t, s, testToken, "DELETE", "/history?before=30d", nil, 200)
	if len(list("").Items) != 2 || len(list("?source=private.example.org").Items) != 0 {
		t.Fatal("age-based deletion removed wrong set")
	}
	if _, err := s.DB.Exec(`UPDATE history SET watched_at=unixepoch()-91*86400`); err != nil {
		t.Fatal(err)
	}
	if len(list("").Items) != 0 {
		t.Fatal("expired events returned")
	}
	play(public)
	callAPI(t, s, testToken, "DELETE", "/history", nil, 200)
	if len(list("").Items) != 0 {
		t.Fatal("history not cleared")
	}
	checkStats(5)
}

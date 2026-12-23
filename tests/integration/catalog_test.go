package integration_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"vrcvh/internal/api"
	"vrcvh/internal/config"
	"vrcvh/internal/library"
	"vrcvh/internal/server"
)

// Reopen the same storage after replacing its startup document.
func openMediaServer(t *testing.T, dir, document string) *server.Server {
	t.Helper()
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, []byte(document), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	s, err := server.New(cfg, testToken)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestImportCatalog(t *testing.T) {
	const document = "storage.import_root = 'imports'\ncache.min_free_space = '1MiB'\n"
	const token = testToken
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "imports"), 0700); err != nil {
		t.Fatal(err)
	}
	s := openMediaServer(t, dir, document)
	defer func() { s.Close() }()
	restart := func(extra string) {
		t.Helper()
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		s = openMediaServer(t, dir, document+extra)
	}
	path := filepath.Join(s.C.Storage.ImportRoot, "fixture.mp4")
	data := writeMP4(t, s.C.Tools.FFmpeg, path, "320x180")
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	source := "https://media.example.org/fixture.mp4"
	upload := func(query, src, hash string, body []byte, status int) library.Video {
		t.Helper()
		r := httptest.NewRequest("POST", "http://"+s.C.Server.Listen+"/api/v1/videos/import?"+query, bytes.NewReader(body))
		r.RemoteAddr = "127.0.0.1:1234"
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/octet-stream")
		if src != "" {
			r.Header.Set("X-Source-URL", src)
		}
		if hash != "" {
			r.Header.Set("X-Content-SHA256", hash)
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s: expected %d got %d: %s", query, status, w.Code, w.Body.String())
		}
		if bytes.Contains(w.Body.Bytes(), []byte(s.C.Storage.ImportRoot)) || src != "" && bytes.Contains(w.Body.Bytes(), []byte(src)) {
			t.Fatal("response exposed a path or URL")
		}
		var result struct {
			Video  library.Video `json:"video"`
			Digest string        `json:"sha256"`
		}
		if status == 201 {
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			v := result.Video
			if result.Digest != digest || !v.Imported || !v.Pinned || v.Height != 180 || v.State != "ready" || v.Size != int64(len(data)) {
				t.Fatalf("unexpected import: %+v", result)
			}
			exported := callAPI(t, s, token, "GET", "/videos/"+v.ID+"/export", nil, 200)
			if sha256.Sum256(exported.Body.Bytes()) != sum {
				t.Fatal("export differs from original")
			}
		}
		return result.Video
	}
	upload("mode=move", source, strings.Repeat("0", 64), data, 400)
	upload("mode=copy", source, "", []byte("#EXTM3U\n#EXTINF:4,\nhttp://127.0.0.1/x.ts\n"), 422)
	v := upload("mode=move&title=Catalog", source, digest, data, 201)
	upload("mode=copy", source, "", data, 409)
	prefix := "/videos/" + v.ID[:12]
	listed := callAPI(t, s, token, "GET", "/videos?imported=true&pinned=true&source=media.example.org&q=catalog", nil, 200)
	var page api.Page[library.Video]
	if err := json.Unmarshal(listed.Body.Bytes(), &page); err != nil || len(page.Items) != 1 || page.Items[0].ID != v.ID {
		t.Fatal("missing imported video", listed.Body.String())
	}
	callAPI(t, s, token, "DELETE", prefix, nil, 409)
	thumb := callAPI(t, s, token, "GET", prefix+"/thumbnail", nil, 200)
	if thumb.Header().Get("Content-Type") != "image/webp" || thumb.Body.Len() < 12 || string(thumb.Body.Bytes()[8:12]) != "WEBP" {
		t.Fatal("invalid thumbnail")
	}
	restart("thumbnails.mode = 'disabled'")
	callAPI(t, s, token, "GET", prefix+"/thumbnail", nil, 404)
	callAPI(t, s, token, "POST", prefix+"/unpin", nil, 200)
	callAPI(t, s, token, "POST", "/videos/remove", map[string]any{"url": source, "quality": 720}, 404)
	callAPI(t, s, token, "POST", "/videos/remove", map[string]any{"url": source, "quality": 180}, 200)
	callAPI(t, s, token, "GET", prefix, nil, 404)
	for _, bad := range []string{"../fixture.mp4", path, "x/../fixture.mp4"} {
		upload("mode=reference&path="+url.QueryEscape(bad), "", "", nil, 400)
	}
	if os.Symlink(path, filepath.Join(s.C.Storage.ImportRoot, "alias.mp4")) == nil {
		upload("mode=reference&path=alias.mp4", "", "", nil, 400)
		upload("mode=link&path=alias.mp4", "", "", nil, 400)
	}
	names := callAPI(t, s, token, "GET", "/videos/import?path=.", nil, 200)
	var paths api.Page[string]
	if err := json.Unmarshal(names.Body.Bytes(), &paths); err != nil || len(paths.Items) != 1 || paths.Items[0] != "fixture.mp4" {
		t.Fatal("unsafe recursive listing", names.Body.String())
	}
	for _, mode := range []string{"reference", "link"} {
		v = upload("mode="+mode+"&path=fixture.mp4", "", "", nil, 201)
		if v.External != (mode == "reference") {
			t.Fatal("incorrect external flag")
		}
		item := "/videos/" + v.ID
		if err := os.Rename(path, path+".moved"); err != nil {
			t.Fatal(err)
		}
		if mode == "reference" {
			if !strings.Contains(callAPI(t, s, token, "GET", item, nil, 200).Body.String(), `"state":"unavailable"`) {
				t.Fatal("missing reference reported as ready")
			}
		} else if sha256.Sum256(callAPI(t, s, token, "GET", item+"/export", nil, 200).Body.Bytes()) != sum {
			t.Fatal("link lost content after source rename")
		}
		if err := os.Rename(path+".moved", path); err != nil {
			t.Fatal(err)
		}
		callAPI(t, s, token, "POST", item+"/unpin", nil, 200)
		callAPI(t, s, token, "DELETE", item, nil, 200)
		if b, err := os.ReadFile(path); err != nil || sha256.Sum256(b) != sum {
			t.Fatal("deleting import damaged original", err)
		}
	}
	restart("cache.mode = 'temporary'")
	upload("mode=copy", "", "", data, 409)
}

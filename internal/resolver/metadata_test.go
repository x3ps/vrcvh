package resolver

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestTrackFiltering(t *testing.T) {
	var data result
	err := json.Unmarshal([]byte(`{"id":"video","http_headers":{"Cookie":"private","User-Agent":"example","Authorization":"private"},"thumbnail":"https://cdn.example/private","formats":[
 {"protocol":"sabr","url":"https://cdn.example/sabr"},
 {"has_drm":true,"url":"https://cdn.example/protected"},
 {"protocol":"http_dash_segments","url":"https://cdn.example/private/","format_id":"a","language":"de","vcodec":"none","acodec":"opus","abr":128,"fragments":[{"path":"init.m4s"},{"url":"second.m4s","duration":2.5}],"http_headers":{"Origin":"https://example.com","Host":"private","Referer":"file:///private"}}
 ]}`), &data)
	if err != nil {
		t.Fatal(err)
	}
	src, err := data.source()
	if err != nil {
		t.Fatal(err)
	}
	if len(src.Formats) != 1 {
		t.Fatalf("unexpected formats: %d", len(src.Formats))
	}
	f := src.Formats[0]
	if f.Bitrate != 128000 || f.Language != "de" || f.Protocol != "dash" || len(f.Fragments) != 2 || f.Fragments[1].URL != "https://cdn.example/private/second.m4s" || f.Fragments[1].Duration != 2.5 {
		t.Fatal("wrong DASH track")
	}
	if len(f.Headers) != 2 || f.Headers.Get("User-Agent") != "example" || f.Headers.Get("Origin") != "https://example.com" {
		t.Fatal("unsafe headers")
	}
	encoded, err := json.Marshal(src)
	if err != nil || strings.Contains(string(encoded), "private") {
		t.Fatal("leaked capability")
	}
	data.Formats = data.Formats[:2]
	if _, err = data.source(); err != unsupported {
		t.Fatal("expected unsupported format")
	}
}

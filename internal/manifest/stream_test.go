package manifest

import (
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"vrcvh/internal/resolver"
	"vrcvh/internal/settings"
)

func TestMediaExtractorFragments(t *testing.T) {
	var hits, reserved atomic.Int64
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/part.m4s" {
			t.Errorf("unexpected fragment: %s", r.URL.Path)
		}
		fmt.Fprint(w, "0000moof01234567")
	}))
	defer origin.Close()
	f := resolver.Format{URL: origin.URL + "/video/", Protocol: "dash", Fragments: []resolver.Fragment{{URL: "init.mp4"}, {URL: "../part.m4s", Duration: 1.75}}}
	s, err := New(t.Context(), Options{Dir: t.TempDir(), Client: origin.Client(), Format: f, Reserve: func(n int64) error { reserved.Add(n); return nil }, Release: func(n int64) { reserved.Add(-n) }})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if body := readLocal(t, s, s.Index()); !strings.Contains(body, "#EXTINF:1.750000") || !strings.Contains(body, "#EXT-X-MAP:") || strings.Contains(body, "part.m4s") {
		t.Fatal(body)
	}
	done := make(chan bool, 4)
	for range 4 {
		go func() {
			r := httptest.NewRequest("GET", "/", nil)
			r.Header.Set("Range", "bytes=8-11")
			w := httptest.NewRecorder()
			err := s.Serve(w, r, "t0-s0.m4s")
			done <- err == nil && w.Code == 206 && w.Body.String() == "0123"
		}()
	}
	for range 4 {
		if !<-done {
			t.Error("wrong fragment bytes")
		}
	}
	if hits.Load() != 1 || reserved.Load() != 16 {
		t.Fatal("duplicate segment download", hits.Load(), reserved.Load())
	}
	if err := s.Close(); err != nil || reserved.Load() != 0 {
		t.Fatal("leaked segment reservation", err)
	}
}

func TestLiveRefreshWhileBackfillBlocked(t *testing.T) {
	const header = "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:"
	updated := make(chan struct{}, 1)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.m3u8":
			fmt.Fprint(w, header+"1\n#EXTINF:1,\n1.ts\n")
			select {
			case updated <- struct{}{}:
			default:
			}
		case "/0.ts":
			<-r.Context().Done()
		case "/1.ts":
			fmt.Fprint(w, "G-latest")
		}
	}))
	defer origin.Close()
	s, err := New(t.Context(), Options{Dir: t.TempDir(), Client: origin.Client(), Format: resolver.Format{URL: origin.URL + "/index.m3u8", Protocol: "m3u8", Manifest: []byte(header + "0\n#EXTINF:1,\n0.ts\n")}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// The second reload implies the first response has been processed.
	for range 2 {
		select {
		case <-updated:
		case <-time.After(3 * time.Second):
			t.Fatal("live edge stuck behind a slow historical segment")
		}
	}
	if body := readLocal(t, s, "t0-s1.ts"); body != "G-latest" {
		t.Fatal(body)
	}
}

func TestLiveSlidingWindow(t *testing.T) {
	values, err := settings.New(map[string]any{
		"live": map[string]any{"storage": "memory", "buffer_duration": "3s", "max_buffer_size": "32B"},
	})
	if err != nil {
		t.Fatal(err)
	}
	const header = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:"
	first := header + "8\n#EXTINF:1,\n8.ts\n#EXTINF:1,\n9.ts\n"
	last := header + "9\n#EXTINF:1,\n9.ts\n#EXTINF:1,\n10.ts\n"
	var n atomic.Int32
	fetched := make(chan struct{}, 1)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live.m3u8":
			fmt.Fprint(w, last)
			return
		case "/9.ts":
			n.Add(1)
		case "/10.ts":
			select {
			case fetched <- struct{}{}:
			default:
			}
		}
		fmt.Fprintf(w, "G%015s", r.URL.Path)
	}))
	defer origin.Close()
	s, err := New(t.Context(), Options{Settings: values, Client: origin.Client(), Format: resolver.Format{URL: origin.URL + "/live.m3u8", Protocol: "m3u8", Manifest: []byte(first)}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !s.Live() {
		t.Fatal("not live")
	}
	if body := readLocal(t, s, s.Index()); strings.Contains(body, "ENDLIST") {
		t.Fatal(body)
	}
	select {
	case <-fetched:
	case <-time.After(4 * time.Second):
		t.Fatal("no live refresh")
	}
	readLocal(t, s, "t0-s10.ts")
	body := readLocal(t, s, s.Index())
	if !strings.Contains(body, "SEQUENCE:9\n") || !strings.Contains(body, "t0-s10.ts") || strings.Contains(body, "t0-s8.ts") {
		t.Fatal(body)
	}
	if err := s.Serve(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil), "t0-s8.ts"); err != gone {
		t.Fatal(err)
	}
	if v := readLocal(t, s, "t0-s9.ts"); !strings.HasSuffix(v, "9.ts") || n.Load() != 1 || s.Usage() != 32 {
		t.Fatal("shared time-shift segment unavailable", v, n.Load(), s.Usage())
	}
	if err := s.Close(); err != nil || s.Usage() != 0 {
		t.Fatal("live data retained", err)
	}
}

func TestMasterRenditions(t *testing.T) {
	const master = `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="a",NAME="private",DEFAULT=YES,AUTOSELECT=YES,URI="secret-a.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=400000,RESOLUTION=640x360,AUDIO="a"
secret-low.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=1500000,RESOLUTION=1280x720,AUDIO="a"
secret-main.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=12000000,RESOLUTION=1920x1080,AUDIO="a"
secret-over.m3u8
`
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "over") {
			t.Error("selected over-limit variant")
		}
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,secret\nsecret.ts\n#EXT-X-ENDLIST\n")
	}))
	defer origin.Close()
	s, err := New(t.Context(), Options{Dir: t.TempDir(), Client: origin.Client(), Adaptive: true, Height: 1080, MaxBitrate: 2000000, Format: resolver.Format{Protocol: "m3u8", URL: origin.URL, Manifest: []byte(master)}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	body := readLocal(t, s, s.Index())
	if strings.Contains(body, "secret") || strings.Contains(body, "private") || !strings.Contains(body, `URI="t2.m3u8"`) || !strings.Contains(body, "1280x720") || !strings.Contains(body, "640x360") {
		t.Fatal(body)
	}
	for i := range 3 {
		body := readLocal(t, s, fmt.Sprintf("t%d.m3u8", i))
		if strings.Contains(body, "secret") || !strings.Contains(body, "ENDLIST") {
			t.Fatal(body)
		}
	}
}

func TestMasterPlaybackLimits(t *testing.T) {
	const master = `#EXTM3U
#EXT-X-STREAM-INF:BANDWIDTH=600000,RESOLUTION=640x360
low.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=1200000,RESOLUTION=1280x720,FRAME-RATE=60
fast.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=1200000,RESOLUTION=1280x720,VIDEO-RANGE=PQ
hdr.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=1200000,RESOLUTION=1280x720,CODECS="av01.0.08M.08"
av1.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=1200000,RESOLUTION=1920x1080
high.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=900000,RESOLUTION=960x540,FRAME-RATE=30,VIDEO-RANGE=SDR
allowed.m3u8
`
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/allowed.m3u8" {
			t.Error("selected forbidden variant", r.URL.Path)
		}
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\ns.ts\n#EXT-X-ENDLIST\n")
	}))
	defer origin.Close()
	stream, err := New(t.Context(), Options{Dir: t.TempDir(), Client: origin.Client(), Adaptive: true, Height: 720, MinHeight: 480, MaxHeight: 720, MaxFPS: 30,
		AllowsCodec: func(raw string) bool { return !strings.HasPrefix(raw, "av01") },
		Format:      resolver.Format{Protocol: "m3u8", URL: origin.URL, Manifest: []byte(master)}})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if len(stream.windows) != 1 {
		t.Fatal("adaptive startup went below profile minimum")
	}
}

func TestDASHCombinedBudget(t *testing.T) {
	doc := `<MPD mediaPresentationDuration="PT1S"><Period>
<AdaptationSet contentType="video"><SegmentTemplate duration="1" media="$RepresentationID$.m4s"/>
<Representation id="high" height="1080" bandwidth="950000"/>
<Representation id="fast" height="1080" bandwidth="800000" frameRate="60000/1001"/>
<Representation id="low" height="720" bandwidth="800000" frameRate="30000/1001"/></AdaptationSet>
<AdaptationSet contentType="audio"><SegmentTemplate duration="1" media="$RepresentationID$.m4s"/>
<Representation id="large" bandwidth="256000"/><Representation id="small" bandwidth="128000"/></AdaptationSet>
</Period></MPD>`
	s, err := New(t.Context(), Options{Dir: t.TempDir(), Client: http.DefaultClient, MaxBitrate: 1000000, MaxFPS: 30, Format: resolver.Format{URL: "https://example.org/main.mpd", Protocol: "dash", Manifest: []byte(doc)}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !strings.HasSuffix(s.windows[0].items[0].data.uri, "/low.m4s") || !strings.HasSuffix(s.windows[1].items[0].data.uri, "/small.m4s") {
		t.Fatal("DASH pair exceeded combined budget or frame rate")
	}
}

func TestRejectUnsafeManifests(t *testing.T) {
	for _, tc := range []struct{ protocol, body string }{
		{"dash", `<MPD><Period><AdaptationSet><ContentProtection/><Representation/></AdaptationSet></Period></MPD>`},
		{"dash", `<MPD><Period><AdaptationSet><Representation><SegmentTemplate media="$Number$.m4s"><SegmentTimeline><S d="1" r="9223372036854775807"/></SegmentTimeline></SegmentTemplate></Representation></AdaptationSet></Period></MPD>`},
		{"dash", `<MPD mediaPresentationDuration="PT2S"><Period><AdaptationSet><Representation><SegmentTemplate duration="1" media="$Time%099999999d$.m4s"/></Representation></AdaptationSet></Period></MPD>`},
		{"m3u8", "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\nfile:///etc/passwd\n#EXT-X-ENDLIST\n"},
		{"m3u8", "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-KEY:METHOD=AES-128,URI=\"key\"\n#EXTINF:2,\na.ts\n#EXT-X-ENDLIST\n"},
		{"m3u8", "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\n#EXT-X-BYTERANGE:2000\na.ts\n#EXT-X-ENDLIST\n"},
	} {
		s, err := New(t.Context(), Options{Dir: t.TempDir(), Client: http.DefaultClient, Format: resolver.Format{Protocol: tc.protocol, URL: "https://example.org/index", Manifest: []byte(tc.body)}})
		if err != unsupported {
			if s != nil {
				s.Close()
			}
			t.Fatalf("accepted unsafe manifest: %s (%v)", tc.body, err)
		}
	}
}

func TestDASHBaseAndTimeline(t *testing.T) {
	doc := `<MPD mediaPresentationDuration="PT3S"><BaseURL>public/</BaseURL><Period><AdaptationSet contentType="video"><BaseURL>v/</BaseURL><SegmentTemplate initialization="$RepresentationID$.mp4" timescale="10" media="$Time%04d$-$Number$-$$.m4s" startNumber="4"><SegmentTimeline><S t="0" d="10" r="-1"/></SegmentTimeline></SegmentTemplate><Representation id="hd"/></AdaptationSet></Period></MPD>`
	s, err := New(t.Context(), Options{Dir: t.TempDir(), Client: http.DefaultClient, Format: resolver.Format{URL: "https://example.org/main.mpd", Protocol: "dash", Manifest: []byte(doc)}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	last := s.windows[0].items[2]
	if last.data.uri != "https://example.org/public/v/0020-6-$.m4s" || last.init.uri != "https://example.org/public/v/hd.mp4" {
		t.Fatal(last.data.uri, last.init.uri)
	}
}

const segmentBaseMPD = `<MPD><Period><AdaptationSet><Representation><BaseURL>file.mp4</BaseURL><SegmentBase indexRange="12-55"><Initialization range="0-11"/></SegmentBase></Representation></AdaptationSet></Period></MPD>`

func segmentBaseIndex() []byte {
	buf := make([]byte, 44)
	copy(buf[4:], "sidx")
	for i, n := range map[int]uint32{0: 44, 16: 100, 24: 6, 28: 1, 32: 16, 36: 200} {
		binary.BigEndian.PutUint32(buf[i:], n)
	}
	return buf
}

func TestDASHSegmentBase(t *testing.T) {
	buf := segmentBaseIndex()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Range") {
		case "bytes=12-55":
			w.Header().Set("Content-Range", "bytes 12-55/78")
			w.WriteHeader(206)
			w.Write(buf)
		case "bytes=62-77":
			w.Header().Set("Content-Range", "bytes 62-77/78")
			w.WriteHeader(206)
			w.Write([]byte("0000moof01234567"))
		default:
			t.Error("unexpected range", r.Header.Get("Range"))
			w.WriteHeader(416)
		}
	}))
	defer origin.Close()
	s, err := New(t.Context(), Options{Dir: t.TempDir(), Client: origin.Client(), Format: resolver.Format{URL: origin.URL + "/main.mpd", Protocol: "dash", Manifest: []byte(segmentBaseMPD)}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if v := readLocal(t, s, "t0-s1.m4s"); v != "0000moof01234567" {
		t.Fatal(v)
	}
}

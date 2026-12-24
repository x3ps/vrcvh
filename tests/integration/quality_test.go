package integration_test

import (
	"encoding/json"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"vrcvh/internal/api"
	"vrcvh/internal/quality"
	"vrcvh/internal/resolver"
	"vrcvh/internal/settings"
)

func noQuality(t *testing.T, err error) {
	t.Helper()
	var e *api.Error
	if !errors.As(err, &e) || e.Status != 422 || e.Code != "no_compatible_format" {
		t.Fatalf("expected no_compatible_format, got %v", err)
	}
}

func TestQualityPolicy(t *testing.T) {
	r := testConfig(t).Settings
	formats := []resolver.Format{
		{Height: 1440, FPS: 60, Ext: "mp4", VideoCodec: "avc1.640032", AudioCodec: "mp4a.40.2", Bitrate: 8_000_000},
		{Height: 720, FPS: 30, Ext: "mp4", VideoCodec: "h264", AudioCodec: "aac", Bitrate: 3_200_000},
		{Height: 1080, FPS: 30, Ext: "mp4", VideoCodec: "h264", AudioCodec: "aac", Bitrate: 3_200_001},
		{Height: 720, FPS: 60, Ext: "mp4", VideoCodec: "h264", AudioCodec: "aac", Bitrate: 4_000_000},
	}
	c, err := quality.Select(r, formats[:1], "avpro", "", "", quality.Cached)
	if err != nil || c.Video.Height != 1440 || c.TranscodeVideo || c.Remux || c.Upgrade {
		t.Fatalf("unexpected 1440p cache selection: %+v %v", c, err)
	}
	c, err = quality.Select(r, formats, "unity", "high", "low", quality.Playback)
	if err != nil || c.Video.Height != 720 || c.Video.FPS != 30 || c.Name != "low" {
		t.Fatalf("source rule not enforced: %+v %v", c, err)
	}
	_, err = quality.Select(r, formats[:1], "unity", "low", "", quality.Cached)
	noQuality(t, err)
	r = testConfig(t, "[bandwidth]\nstream = '6Mbps'\nupload = '4Mbps'").Settings
	c, err = quality.Select(r, formats, "web", "", "", quality.Cached)
	if err != nil || c.Video.Height != 720 || c.Video.FPS != 30 || !c.Upgrade || c.TranscodeVideo {
		t.Fatalf("wrong 80%% boundary: %+v %v", c, err)
	}
	_, err = quality.Select(r, formats[2:], "web", "", "", quality.Playback)
	noQuality(t, err)
}

func TestQualityProfiles(t *testing.T) {
	r := testConfig(t).Settings
	raw := r.Get("quality.profiles")
	for _, pair := range [][2]string{{`"target_height":1080`, `"target_height":1441`}, {`"max_fps":60`, `"max_fps":-1`}, {`"20Mbps"`, `"20MB"`}, {`"h264"`, `"unknown"`}, {`"aac"`, `"opus"`}, {`"accept"`, `"upgrade"`}, {`"hdr"`, `"other"`}, {`"low"`, `"bad profile"`}} {
		if quality.Validate(strings.Replace(raw, pair[0], pair[1], 1)) == nil {
			t.Errorf("accepted %s", pair[1])
		}
	}
	f := []resolver.Format{{Height: 1440, VideoCodec: "h264", AudioCodec: "aac", Ext: "mp4"}}
	var profiles map[string]any
	if err := json.Unmarshal([]byte(raw), &profiles); err != nil {
		t.Fatal(err)
	}
	withAction := func(action string) *settings.Values {
		t.Helper()
		profiles["default"].(map[string]any)["cached_higher"] = action
		values, err := settings.New(map[string]any{"quality": map[string]any{"profiles": profiles}})
		if err != nil {
			t.Fatal(err)
		}
		return values
	}
	r = withAction("transcode")
	c, err := quality.Select(r, f, "web", "", "", quality.Cached)
	if err != nil || !c.TranscodeVideo || c.TranscodeAudio || c.TargetHeight != 1080 {
		t.Fatalf("wrong cache resize: %+v %v", c, err)
	}
	r = withAction("download")
	_, err = quality.Select(r, f, "web", "", "", quality.Cached)
	noQuality(t, err)
	_, err = quality.Offline(r, f, "web", "", "missing")
	if err == nil {
		t.Fatal("unknown profiles accepted")
	}
	c, err = quality.Offline(r, f, "web", "", "")
	if err != nil || c.Video.Height != 1440 || c.TranscodeVideo {
		t.Fatalf("offline compatible hit lost: %+v %v", c, err)
	}
	_, err = quality.Offline(r, f, "web", "low", "")
	noQuality(t, err)
}

func TestQualityTracks(t *testing.T) {
	r := testConfig(t).Settings
	tracks := []resolver.Format{
		{ID: "private-id", URL: "https://private-url", VideoCodec: "avc1.640028", AudioCodec: "none", Height: 1080, Ext: "mp4", Bitrate: 3_000_000},
		{VideoCodec: "none", AudioCodec: "opus", Bitrate: 256000},
		{VideoCodec: "none", AudioCodec: "mp4a.40.2", Bitrate: 192000},
		{VideoCodec: "none", AudioCodec: "aac", Bitrate: 128000},
	}
	c, err := quality.Select(r, tracks, "web", "", "", quality.Playback)
	if err != nil || c.Audio != &tracks[2] || !c.Remux || c.TranscodeAudio || c.TranscodeVideo {
		t.Fatalf("wrong video/audio pair: %+v %v", c, err)
	}
	if reason := quality.Describe(c); !strings.Contains(reason, "separate audio") || strings.Contains(reason, "private") {
		t.Fatalf("unsafe or uninformative reason: %s", reason)
	}
	r = testConfig(t, "[bandwidth]\nstream = '4Mbps'").Settings
	tracks[0].Bitrate = 3_070_000
	c, err = quality.Select(r, tracks, "web", "", "", quality.Playback)
	if err != nil || c.Audio != &tracks[3] {
		t.Fatalf("separate audio not budgeted: %+v %v", c, err)
	}
	tracks[0].Bitrate = 3_072_001
	_, err = quality.Select(r, tracks, "web", "", "", quality.Playback)
	noQuality(t, err)
}

func TestQualityUnityStartup(t *testing.T) {
	r := testConfig(t).Settings
	formats := []resolver.Format{
		{ID: "video", Height: 1080, Ext: "mp4", VideoCodec: "avc1.640028", AudioCodec: "none", Protocol: "https"},
		{ID: "audio", Ext: "m4a", VideoCodec: "none", AudioCodec: "mp4a.40.2", Protocol: "https"},
		{ID: "playlist", Height: 1080, Ext: "mp4", VideoCodec: "h264", AudioCodec: "aac", Protocol: "m3u8"},
		{ID: "combined", Height: 360, Ext: "mp4", VideoCodec: "avc1.42001E", AudioCodec: "mp4a.40.2", Protocol: "https"},
	}
	for _, tc := range []struct {
		player, profile string
		use             quality.Use
		want            string
	}{
		{"unity", "default", quality.Playback, "video"},
		{"unity", "default", quality.Download, "video"},
		{"unity", "high", quality.Playback, "video"},
		{"avpro", "default", quality.Playback, "playlist"},
		{"web", "default", quality.Playback, "playlist"},
	} {
		c, err := quality.Select(r, formats, tc.player, tc.profile, "", tc.use)
		if err != nil || c.Video.ID != tc.want {
			t.Errorf("%s %s use %d: want %s, got %s (%v)", tc.player, tc.profile, tc.use, tc.want, c.Video.ID, err)
		}
	}
	formats[3].Height = 1080
	for _, player := range []string{"avpro", "unity"} {
		c, fallback, err := quality.Choose(r, formats, player, "", "", quality.Playback, quality.Limits{})
		if err != nil || c.Video.ID != "combined" || c.Audio != nil || c.Remux || c.Virtual {
			t.Fatalf("%s: equal-quality combined file lost: %+v %v", player, c, err)
		}
		if player == "avpro" && fallback.Video.ID != "playlist" || player == "unity" && fallback.Name != "" {
			t.Fatalf("%s: wrong immediate fallback: %+v", player, fallback)
		}
	}
}

func TestQualityVirtualAudioAndFallback(t *testing.T) {
	r := testConfig(t).Settings
	formats := []resolver.Format{
		{Height: 360, Ext: "mp4", VideoCodec: "h264", AudioCodec: "aac", Protocol: "https"},
		{Height: 1080, Ext: "mp4", VideoCodec: "avc1.640028", AudioCodec: "none", Protocol: "https", Bitrate: 3_000_000},
		{Ext: "m4a", VideoCodec: "none", AudioCodec: "mp4a.40.2", Protocol: "http", Bitrate: 128_000},
		{Ext: "m4a", VideoCodec: "none", AudioCodec: "aac", Protocol: "m3u8", Bitrate: 192_000},
		{Ext: "m4a", VideoCodec: "none", AudioCodec: "aac", Protocol: "https", Bitrate: 256_000},
	}
	for _, player := range []string{"unity", "avpro"} {
		c, fallback, err := quality.Choose(r, formats, player, "", "", quality.Playback, quality.Limits{MaxBitrate: 3_192_000})
		if err != nil || !c.Virtual || c.Audio != &formats[2] || c.TranscodeAudio || c.TranscodeVideo || fallback.Video.Height != 360 || fallback.Virtual {
			t.Fatalf("%s: expected file AAC and 360p fallback, got %+v %+v %v", player, c, fallback, err)
		}
		c, fallback, err = quality.Choose(r, formats, player, "high", "", quality.Playback, quality.Limits{Busy: true})
		if err != nil || !c.Virtual || c.Audio != &formats[4] || fallback.Name != "" {
			t.Fatalf("%s: busy worker blocked copy or bypassed high minimum: %+v %+v %v", player, c, fallback, err)
		}
		for _, limits := range []quality.Limits{{MaxHeight: 720}, {MaxBitrate: 3_127_999}} {
			c, fallback, err = quality.Choose(r, formats, player, "", "", quality.Playback, limits)
			if err != nil || c.Video.Height != 360 || fallback.Name != "" {
				t.Fatalf("%s: limits %+v not enforced: %+v %+v %v", player, limits, c, fallback, err)
			}
		}
		_, err = quality.Select(r, formats[1:2], player, "", "", quality.Playback)
		noQuality(t, err)
	}
	for _, f := range []resolver.Format{
		{Protocol: "dash", Ext: "mp4"},
		{Protocol: "https", Ext: "mp4", Fragments: []resolver.Fragment{{URL: "https://example.org/part"}}},
		{Protocol: "https", Ext: "webm"},
	} {
		f.VideoCodec, f.AudioCodec, f.Height = "h264", "none", 1080
		formats[1] = f
		c, err := quality.Select(r, formats, "unity", "", "", quality.Playback)
		if err != nil || c.Video.Height != 360 {
			t.Fatalf("Unity waited for assembly: %+v %v", c, err)
		}
		c, err = quality.Select(r, formats, "unity", "high", "", quality.Playback)
		if err != nil || c.Virtual || !c.Remux || c.Audio == nil {
			t.Fatalf("lost last-resort assembly: %+v %v", c, err)
		}
	}
}

func TestQualityEffectiveLimits(t *testing.T) {
	r := testConfig(t).Settings
	formats := []resolver.Format{
		{Height: 720, Ext: "mp4", VideoCodec: "h264", AudioCodec: "aac"},
		{Height: 540, Ext: "mp4", VideoCodec: "h264", AudioCodec: "aac"},
	}
	for _, limits := range []quality.Limits{{MaxHeight: 540}, {MaxHeight: 540, Offline: true}, {MaxHeight: 540, Busy: true}} {
		c, _, err := quality.Choose(r, formats, "unity", "high", "low", quality.Cached, limits)
		if err != nil || c.Video.Height != 540 || c.Upgrade || c.TargetHeight != 540 || c.MaxHeight != 540 || c.MinHeight != 240 || c.MaxFPS != 30 || c.HDR {
			t.Fatalf("effective cached policy not enforced: %+v %v", c, err)
		}
	}
	_, _, err := quality.Choose(r, []resolver.Format{{Protocol: "m3u8"}}, "avpro", "high", "", quality.Playback, quality.Limits{MaxHeight: 360})
	noQuality(t, err)
	c, err := quality.Select(r, formats, "unity", "low", "", quality.Cached)
	if err != nil || c.Video.Height != 720 {
		t.Fatalf("request changed shared profile: %+v %v", c, err)
	}
}

func TestQualityEncoderRoutes(t *testing.T) {
	formats := []resolver.Format{
		{Height: 1080, Protocol: "m3u8", VideoCodec: "vp9", AudioCodec: "aac"},
		{Height: 360, Protocol: "m3u8", VideoCodec: "h264", AudioCodec: "aac"},
	}
	r := testConfig(t).Settings
	c, _, err := quality.Choose(r, formats, "avpro", "high", "", quality.Playback, quality.Limits{})
	if err != nil || !c.TranscodeVideo || c.TranscodeAudio || !c.AllowsCodec("vp09.00, mp4a.40.2") || c.AllowsCodec("vp9, opus") {
		t.Fatalf("incorrect video-only conversion: %+v %v", c, err)
	}
	for _, limits := range []quality.Limits{{Busy: true}, {Live: true}} {
		_, _, err = quality.Choose(r, formats, "avpro", "high", "", quality.Playback, limits)
		noQuality(t, err)
	}
	r = testConfig(t, "[transcode]\nmode = 'never'").Settings
	c, _, err = quality.Choose(r, formats, "avpro", "", "", quality.Playback, quality.Limits{})
	if err != nil || c.Video.Height != 360 || !c.AllowsCodec("") || !c.AllowsCodec("avc1.640028,mp4a.40.2") || c.AllowsCodec("vp9") || c.AllowsCodec("unknown") {
		t.Fatalf("nonportable passthrough: %+v %v", c, err)
	}
	r = testConfig(t, "[transcode]\nmode = 'always'").Settings
	_, err = quality.WithoutEncoder(r, formats, "avpro", "", "", quality.Playback)
	noQuality(t, err)
}

func TestQualityPlayerAndManifest(t *testing.T) {
	r := testConfig(t).Settings
	for _, f := range []resolver.Format{{Ext: "mp4"}, {Ext: "webm"}, {Ext: "mpd"}, {Protocol: "m3u8"}, {Protocol: "dash", Ext: "mp4"}, {Ext: "webm", VideoCodec: "vp09.00", AudioCodec: "opus"}} {
		c, err := quality.Select(r, []resolver.Format{f}, "web", "", "", quality.Playback)
		if err != nil || c.TranscodeVideo || c.TranscodeAudio || c.Remux {
			t.Fatalf("unexpected web processing: %+v %v", c, err)
		}
	}
	c, err := quality.Select(r, []resolver.Format{{Ext: "mpd"}}, "unity", "", "", quality.Playback)
	if err != nil || !c.Remux {
		t.Fatalf("Unity received manifest: %+v %v", c, err)
	}
	for _, f := range []resolver.Format{{Ext: "mkv"}, {VideoCodec: "vp9", AudioCodec: "opus", Ext: "webm"}, {Ext: "mp4", HDR: true}, {Ext: "m4a"}} {
		_, err := quality.WithoutEncoder(r, []resolver.Format{f}, "avpro", "", "", quality.Playback)
		noQuality(t, err)
	}
}

func TestQualityFFmpegAudioOnlyConversion(t *testing.T) {
	r := testConfig(t).Settings
	path := filepath.Join(t.TempDir(), "sample.mkv")
	out, err := exec.CommandContext(t.Context(), "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=848x480:rate=5", "-f", "lavfi", "-i", "sine", "-t", "0.4", "-c:v", "libx264", "-threads", "1", "-c:a", "ac3", path).CombinedOutput()
	if err != nil {
		t.Fatalf("ffmpeg: %v %s", err, out)
	}
	out, err = exec.CommandContext(t.Context(), "ffprobe", "-v", "error", "-show_entries", "stream=codec_name,height", "-of", "json", path).Output()
	if err != nil {
		t.Fatal(err)
	}
	var probe struct {
		Streams []struct {
			Codec  string `json:"codec_name"`
			Height int
		}
	}
	if err := json.Unmarshal(out, &probe); err != nil || len(probe.Streams) != 2 {
		t.Fatalf("unexpected tracks: %s", out)
	}
	f := []resolver.Format{{Ext: "mkv", VideoCodec: probe.Streams[0].Codec, AudioCodec: probe.Streams[1].Codec, Height: probe.Streams[0].Height}}
	c, err := quality.Select(r, f, "unity", "", "", quality.Playback)
	if err != nil || !c.TranscodeAudio || c.TranscodeVideo {
		t.Fatalf("expected audio conversion alone: %+v %v", c, err)
	}
	r = testConfig(t, "[transcode]\nmode = 'never'").Settings
	_, err = quality.Select(r, f, "unity", "", "", quality.Playback)
	noQuality(t, err)
}

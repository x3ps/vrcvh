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
	c, err := quality.Select(r, formats[:1], "avpro", "", "", true)
	if err != nil || c.Video.Height != 1440 || c.TranscodeVideo || c.Remux || c.Upgrade {
		t.Fatalf("unexpected 1440p cache selection: %+v %v", c, err)
	}
	c, err = quality.Select(r, formats, "unity", "high", "low", false)
	if err != nil || c.Video.Height != 720 || c.Video.FPS != 30 || c.Name != "low" {
		t.Fatalf("source rule not enforced: %+v %v", c, err)
	}
	_, err = quality.Select(r, formats[:1], "unity", "low", "", true)
	noQuality(t, err)
	r = testConfig(t, "[bandwidth]\nstream = '6Mbps'\nupload = '4Mbps'").Settings
	c, err = quality.Select(r, formats, "web", "", "", true)
	if err != nil || c.Video.Height != 720 || c.Video.FPS != 30 || !c.Upgrade || c.TranscodeVideo {
		t.Fatalf("wrong 80%% boundary: %+v %v", c, err)
	}
	_, err = quality.Select(r, formats[2:], "web", "", "", false)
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
	c, err := quality.Select(r, f, "web", "", "", true)
	if err != nil || !c.TranscodeVideo || c.TranscodeAudio || c.TargetHeight != 1080 {
		t.Fatalf("wrong cache resize: %+v %v", c, err)
	}
	r = withAction("download")
	_, err = quality.Select(r, f, "web", "", "", true)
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
	c, err := quality.Select(r, tracks, "web", "", "", false)
	if err != nil || c.Audio != &tracks[2] || !c.Remux || c.TranscodeAudio || c.TranscodeVideo {
		t.Fatalf("wrong video/audio pair: %+v %v", c, err)
	}
	if reason := quality.Describe(c); !strings.Contains(reason, "separate audio") || strings.Contains(reason, "private") {
		t.Fatalf("unsafe or uninformative reason: %s", reason)
	}
	r = testConfig(t, "[bandwidth]\nstream = '4Mbps'").Settings
	tracks[0].Bitrate = 3_070_000
	c, err = quality.Select(r, tracks, "web", "", "", false)
	if err != nil || c.Audio != &tracks[3] {
		t.Fatalf("separate audio not budgeted: %+v %v", c, err)
	}
	tracks[0].Bitrate = 3_072_001
	_, err = quality.Select(r, tracks, "web", "", "", false)
	noQuality(t, err)
}

func TestQualityPlayerAndManifest(t *testing.T) {
	r := testConfig(t).Settings
	for _, f := range []resolver.Format{{Ext: "mp4"}, {Ext: "webm"}, {Ext: "mpd"}, {Protocol: "m3u8"}, {Protocol: "dash", Ext: "mp4"}, {Ext: "webm", VideoCodec: "vp09.00", AudioCodec: "opus"}} {
		c, err := quality.Select(r, []resolver.Format{f}, "web", "", "", false)
		if err != nil || c.TranscodeVideo || c.TranscodeAudio || c.Remux {
			t.Fatalf("unexpected web processing: %+v %v", c, err)
		}
	}
	c, err := quality.Select(r, []resolver.Format{{Ext: "mpd"}}, "unity", "", "", false)
	if err != nil || !c.Remux {
		t.Fatalf("Unity received manifest: %+v %v", c, err)
	}
	for _, f := range []resolver.Format{{Ext: "mkv"}, {VideoCodec: "vp9", AudioCodec: "opus", Ext: "webm"}, {Ext: "mp4", HDR: true}, {Ext: "m4a"}} {
		_, err := quality.WithoutEncoder(r, []resolver.Format{f}, "avpro", "", "", false)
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
	c, err := quality.Select(r, f, "unity", "", "", false)
	if err != nil || !c.TranscodeAudio || c.TranscodeVideo {
		t.Fatalf("expected audio conversion alone: %+v %v", c, err)
	}
	r = testConfig(t, "[transcode]\nmode = 'never'").Settings
	_, err = quality.Select(r, f, "unity", "", "", false)
	noQuality(t, err)
}

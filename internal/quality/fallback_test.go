package quality

import (
	"testing"

	"vrcvh/internal/resolver"
	"vrcvh/internal/settings"
)

func TestLowerVirtualLimits(t *testing.T) {
	reg, err := settings.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	video := func(id string, height int, rate int64) resolver.Format {
		return resolver.Format{ID: id, Height: height, Bitrate: rate, Protocol: "https", Ext: "mp4", VideoCodec: "avc1", AudioCodec: "none"}
	}
	formats := []resolver.Format{
		video("top", 1080, 3_000_000), video("top", 900, 2_000_000), video("expensive", 900, 3_100_000),
		video("middle", 720, 2_000_000), video("too-low", 360, 500_000),
		{ID: "audio", URL: "https://example.org/a", Bitrate: 192_000, Protocol: "https", Ext: "m4a", VideoCodec: "none", AudioCodec: "aac"},
		{ID: "alias", URL: "https://example.org/a", Bitrate: 160_000, Protocol: "https", Ext: "m4a", VideoCodec: "none", AudioCodec: "aac"},
		{ID: "other", URL: "https://example.org/b", Bitrate: 128_000, Protocol: "https", Ext: "m4a", VideoCodec: "none", AudioCodec: "aac"},
	}
	c, _, err := Choose(reg, formats, "avpro", "high", "", Playback, Limits{MaxBitrate: 3_192_000, MaxHeight: 1080})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		failed bool
		want   string
	}{{false, "audio"}, {true, "other"}} {
		step := c.LowerVirtual(formats, 0, tc.failed)
		if !step.Virtual || step.Video.ID != "middle" || step.Audio.ID != tc.want {
			t.Fatalf("bad audio=%v: got video %s audio %+v", tc.failed, step.Video.ID, step.Audio)
		}
	}
	if step := c.LowerVirtual(formats, 720, false); step.Name != "" {
		t.Fatalf("attempted no better than ready 720p: %s", step.Video.ID)
	}
	formats[3].HDR = true
	if step := c.LowerVirtual(formats, 0, false); step.Name != "" {
		t.Fatalf("bypassed profile HDR or height limits: %s", step.Video.ID)
	}
}

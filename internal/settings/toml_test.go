package settings

import "testing"

func TestUnityLazyMP4RequiresBoolean(t *testing.T) {
	for _, invalid := range []any{"false", "true", int64(1)} {
		if _, err := New(map[string]any{"playback": map[string]any{"unity_lazy_mp4": invalid}}); err == nil {
			t.Errorf("accepted non-boolean unity_lazy_mp4 = %#v", invalid)
		}
	}
}

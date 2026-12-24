package media

import (
	"bufio"
	"context"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"vrcvh/internal/api"
)

func decimal(f float64) string { return strconv.FormatFloat(f, 'f', 6, 64) }

func (o Options) checkHeight(height int) error {
	if height < o.MinHeight || o.MaxHeight > 0 && height > o.MaxHeight {
		return api.Err(422, "no_compatible_format", "Video dimensions outside playback limits")
	}
	return nil
}

func (e *Engine) allowed(o Options) error {
	if (o.TranscodeVideo || o.TranscodeAudio) && e.reg.Get("transcode.mode") == "never" {
		return api.Err(422, "no_compatible_format", "Transcoding is disabled")
	}
	return nil
}

func (e *Engine) codecs(args []string, o Options) []string {
	args = append(args, "-map", "0:V:0")
	switch {
	case o.Audio != nil:
		args = append(args, "-map", "1:a:0")
	case o.RequireAudio:
		args = append(args, "-map", "0:a:0")
	default:
		args = append(args, "-map", "0:a:0?")
	}
	args = append(args, "-map_metadata", "-1", "-map_chapters", "-1")
	if o.TranscodeVideo {
		height := "ih"
		if o.Height > 0 {
			height = "min(ih," + strconv.Itoa(o.Height) + ")"
		}
		args = append(args, "-vf", "scale=-2:'trunc("+height+"/2)*2'", "-c:v", "libx264", "-preset", "veryfast", "-crf", "23", "-pix_fmt", "yuv420p", "-threads:v", e.reg.Get("transcode.threads"))
		if o.Bitrate > 192000 {
			args = append(args, "-maxrate", strconv.FormatInt(o.Bitrate-192000, 10), "-bufsize", strconv.FormatInt(o.Bitrate, 10))
		}
	} else {
		args = append(args, "-c:v", "copy")
	}
	if o.TranscodeAudio {
		args = append(args, "-c:a", "aac", "-b:a", "192k")
	} else {
		args = append(args, "-c:a", "copy")
	}
	return args
}

// Read only structured progress or completed segment records. Never retain or
// forward diagnostics, which can include URLs or untrusted metadata.
func (e *Engine) run(ctx context.Context, a *adapter, dir string, args []string, line func(string) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := command(ctx, e.tools.FFmpeg, args...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Env, "http_proxy="+a.base)
	stdout, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return api.Err(503, "ffmpeg_unavailable", "Media processor unavailable")
	}
	scan := bufio.NewScanner(stdout)
	for scan.Scan() {
		if err = line(scan.Text()); err != nil {
			break
		}
	}
	if err == nil {
		err = scan.Err()
	}
	if err != nil {
		cancel()
	}
	stdout.Close()
	waitErr := cmd.Wait()
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if waitErr != nil {
		return unsupported()
	}
	return nil
}

func (e *Engine) Convert(ctx context.Context, o Options, out string) (Info, error) {
	if err := e.allowed(o); err != nil {
		return Info{}, err
	}
	if err := e.acquire(ctx); err != nil {
		return Info{}, err
	}
	defer e.release()
	ctx, cancel := context.WithTimeout(ctx, 6*time.Hour)
	defer cancel()
	a, err := connect(ctx, o)
	if err != nil {
		return Info{}, err
	}
	defer a.close()
	tmp, err := tempOutput(out)
	if err != nil {
		return Info{}, err
	}
	defer os.Remove(tmp)
	args := a.appendInputs(e.args(), 0, e.reg.Get("transcode.threads"))
	args = e.codecs(args, o)
	args = append(args, "-progress", "pipe:1", "-movflags", "+faststart", "-f", "mp4", "file:"+tmp)
	var charged int64
	defer func() {
		if charged > 0 && o.Release != nil {
			o.Release(charged)
		}
	}()
	reserve := func(n int64) error {
		if o.Reserve != nil && n > charged {
			if err := o.Reserve(n - charged); err != nil {
				return err
			}
			charged = n
		}
		return nil
	}
	err = e.run(ctx, a, "", args, func(s string) error {
		if raw, ok := strings.CutPrefix(s, "total_size="); ok {
			n, _ := strconv.ParseInt(raw, 10, 64)
			return reserve(n)
		}
		return nil
	})
	if err != nil {
		return Info{}, err
	}
	stat, err := os.Stat(tmp)
	if err != nil {
		return Info{}, err
	}
	if err = reserve(stat.Size()); err != nil {
		return Info{}, err
	}
	info, err := e.probe(ctx, tmp, true)
	if err != nil {
		return Info{}, err
	}
	if (o.TranscodeVideo && info.VideoCodec != "h264") || ((o.Audio != nil || o.RequireAudio) && info.AudioCodec == "") || (o.TranscodeAudio && info.AudioCodec != "" && info.AudioCodec != "aac") || (o.Duration > 0 && math.Abs(info.Duration-o.Duration) > math.Max(1, o.Duration*0.01)) {
		return Info{}, unsupported()
	}
	if err = ctx.Err(); err != nil {
		return Info{}, err
	}
	if err = o.checkHeight(info.Height); err != nil {
		return Info{}, err
	}
	if err = os.Rename(tmp, out); err != nil {
		return Info{}, err
	}
	charged = 0
	return info, nil
}

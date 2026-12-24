package wrapper

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"vrcvh/internal/api"
)

// Run writes only the final validated URL or version to stdout. Never echo
// arguments, transport details or server-provided diagnostics to game logs.
func Run(ctx context.Context, args []string, configPath string, stdout, stderr io.Writer) int {
	line, err := resolve(ctx, args, configPath)
	if err != nil {
		fmt.Fprintln(stderr, "ERROR: VRCVH:", err)
		return 1
	}
	if _, err := fmt.Fprintln(stdout, line); err != nil {
		fmt.Fprintln(stderr, "ERROR: VRCVH: cannot write result")
		return 1
	}
	return 0
}

func resolve(ctx context.Context, args []string, configPath string) (string, error) {
	if len(args) == 1 && args[0] == "--version" {
		return "VRCVH wrapper 0.1.0", nil
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		return "", errors.New("cannot read vrcvh.toml beside the wrapper")
	}
	cfg, err := ParseConfig(data)
	if err != nil {
		return "", err
	}
	in, ok := parseArgs(args, cfg.Client.RespectPlayerHeight)
	if !ok {
		return "", errors.New("unsupported invocation or disallowed URL")
	}
	in.Quality = cfg.Client.Quality
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	for _, b := range cfg.Backends {
		token := os.Getenv(b.TokenEnv)
		client, err := api.New(b.URL, token, b.timeout)
		if token == "" || err != nil {
			return "", errors.New("missing or invalid backend token")
		}
		result, err := client.Resolve(ctx, in)
		if err == nil {
			if strings.Contains(result.PlaybackURL, token) {
				return "", errors.New("unsafe playback URL")
			}
			return result.PlaybackURL, nil
		}
		if ctx.Err() != nil {
			return "", errors.New("resolution cancelled or timed out")
		}
		if !api.CanFailover(err) {
			var e *api.Error
			if errors.As(err, &e) {
				return "", fmt.Errorf("resolution failed (HTTP %d)", e.Status)
			}
			return "", errors.New("resolution failed; check backend and TLS")
		}
	}
	return "", errors.New("no backend available")
}

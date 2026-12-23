package installer

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

const executable = "yt-dlp.exe"

// Both the old numbered string entries and the current nested path entries
// are accepted. Numbered app sizes are not absolute library paths.
var libraryPath = regexp.MustCompile(`(?mi)^\s*"(?:path|[0-9]+)"\s*"((?:\\.|[^"\\])*)"`)

func steamTools(home string) []string {
	roots := []string{".steam/steam", ".steam/root", ".steam/debian-installation", ".local/share/Steam", ".var/app/com.valvesoftware.Steam/.local/share/Steam", ".var/app/com.valvesoftware.Steam/.steam/steam", ".var/app/com.valvesoftware.Steam/data/Steam"}
	var libraries []string
	for _, root := range roots {
		dir := filepath.Join(home, root)
		libraries = append(libraries, dir)
		for _, rel := range []string{"steamapps/libraryfolders.vdf", "config/libraryfolders.vdf"} {
			raw, err := os.ReadFile(filepath.Join(dir, rel))
			if err != nil {
				continue
			}
			for _, match := range libraryPath.FindAllSubmatch(raw, -1) {
				path := strings.NewReplacer(`\\`, `\`, `\"`, `"`).Replace(string(match[1]))
				if filepath.IsAbs(path) {
					libraries = append(libraries, path)
				}
			}
		}
	}
	for i, path := range libraries {
		libraries[i] = filepath.Join(path, "steamapps/compatdata/438100/pfx/drive_c/users/steamuser/AppData/LocalLow/VRChat/VRChat/Tools")
	}
	return libraries
}

func destination(dir, target string) (string, error) {
	if dir != "" && target != "" {
		return "", errors.New("choose --path or --target, not both")
	}
	if dir == "" && target == "" {
		candidates, err := platformTools()
		if err != nil {
			return "", err
		}
		found := map[string]bool{}
		for _, p := range candidates {
			resolved, err := filepath.EvalSymlinks(p)
			if err != nil {
				continue
			}
			if fi, err := os.Stat(resolved); err == nil && fi.IsDir() {
				found[resolved] = true
				dir = resolved
			}
		}
		if len(found) != 1 {
			return "", fmt.Errorf("found %d VRChat Tools directories; specify --path or --target", len(found))
		}
	}
	if dir != "" {
		target = filepath.Join(dir, executable)
	}
	path, err := filepath.Abs(target)
	if err != nil {
		return "", err
	}
	base := filepath.Base(path)
	if !strings.HasSuffix(strings.ToLower(base), ".exe") || strings.Contains(base, ":") || strings.EqualFold(base, "yt-dlp.original.exe") {
		return "", errors.New("expected a wrapper .exe target, not the backup")
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	info, err := os.Stat(parent)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("not a directory: %s", parent)
	}
	return filepath.Join(parent, base), nil
}

func samePath(a, b string) bool {
	return a == b || runtime.GOOS == "windows" && strings.EqualFold(a, b)
}

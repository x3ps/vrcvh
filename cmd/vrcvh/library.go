package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"vrcvh/internal/api"
)

func libraryCommands(root *cobra.Command) {
	for _, name := range []string{"status", "stats"} {
		root.AddCommand(&cobra.Command{Use: name, Short: "Show server " + name, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			return request(cmd, "GET", "/"+name, nil)
		}})
	}
	root.AddCommand(collection("sessions", "List active sessions", "/sessions"))
	root.AddCommand(collection("ls", "List visible videos", "/videos", "source", "variants", "pinned", "partial", "imported"))
	for _, action := range []struct{ name, short, method, suffix string }{
		{"info", "Show video details", "GET", ""},
		{"pin", "Protect a video from eviction", "POST", "/pin"},
		{"unpin", "Remove eviction protection", "POST", "/unpin"},
	} {
		root.AddCommand(&cobra.Command{Use: action.name + " ID", Short: action.short, Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			return request(cmd, action.method, "/videos/"+url.PathEscape(args[0])+action.suffix, nil)
		}})
	}
	var height int
	rm := &cobra.Command{Use: "rm ID|URL", Short: "Remove an unpinned video", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if cmd.Flags().Changed("quality") && height <= 0 {
			return errors.New("quality must be a positive height")
		}
		if strings.Contains(args[0], "://") {
			return request(cmd, "POST", "/videos/remove", map[string]any{"url": args[0], "quality": height})
		}
		path := "/videos/" + url.PathEscape(args[0])
		if height > 0 {
			path += "?quality=" + strconv.Itoa(height)
		}
		return request(cmd, "DELETE", path, nil)
	}}
	rm.Flags().IntVar(&height, "quality", 0, "remove only the variant at this height")
	var dry bool
	prune := &cobra.Command{Use: "prune", Short: "Reclaim expired and excess cache storage", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return request(cmd, "POST", "/videos/prune", map[string]bool{"dry_run": dry})
	}}
	prune.Flags().BoolVar(&dry, "dry-run", false, "only report candidates")
	root.AddCommand(rm, prune, importCommand(), exportCommand(), addCommand())

	queue := collection("queue", "List and control downloads", "/jobs")
	for _, action := range []string{"pause", "resume"} {
		queue.AddCommand(&cobra.Command{Use: action, Short: action + " background transfers", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			return request(cmd, "POST", "/jobs/"+action, nil)
		}})
	}
	queue.AddCommand(&cobra.Command{Use: "cancel ID", Short: "Cancel a download", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		return request(cmd, "POST", "/jobs/"+url.PathEscape(args[0])+"/cancel", nil)
	}})
	root.AddCommand(queue)

	history := collection("history", "Show playback history", "/history", "source")
	var before string
	clear := &cobra.Command{Use: "clear", Short: "Clear playback history", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		path := "/history"
		if cmd.Flags().Changed("before") && strings.TrimSpace(before) == "" {
			return errors.New("--before requires an age")
		}
		if before != "" {
			path += "?before=" + url.QueryEscape(before)
		}
		return request(cmd, "DELETE", path, nil)
	}}
	clear.Flags().StringVar(&before, "before", "", "only remove entries older than this age (e.g. 30d)")
	history.AddCommand(clear)
	root.AddCommand(history)
}

func collection(name, short, path string, filters ...string) *cobra.Command {
	cmd := &cobra.Command{Use: name, Short: short, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		q := url.Values{}
		for _, key := range filters {
			if cmd.Flags().Changed(key) {
				q.Set(key, cmd.Flags().Lookup(key).Value.String())
			}
		}
		q.Set("limit", cmd.Flags().Lookup("limit").Value.String())
		if cursor, _ := cmd.Flags().GetString("cursor"); cursor != "" {
			q.Set("cursor", cursor)
		}
		return request(cmd, "GET", path+"?"+q.Encode(), nil)
	}}
	cmd.Flags().Int("limit", 50, "maximum number of results (1–200)")
	cmd.Flags().String("cursor", "", "continue from next_cursor")
	for _, key := range filters {
		switch key {
		case "source":
			cmd.Flags().String(key, "", "filter by "+key)
		case "variants":
			cmd.Flags().Bool(key, false, "include all quality variants")
		default:
			cmd.Flags().Bool(key, false, "only show "+key+" videos")
		}
	}
	return cmd
}

func addCommand() *cobra.Command {
	var file, quality, items string
	var pin, playlist, dry bool
	cmd := &cobra.Command{Use: "add URL | --file FILE", Short: "Queue full downloads", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if (file == "") != (len(args) == 1) {
			return errors.New("provide either one URL or --file")
		}
		if items != "" && !playlist {
			return errors.New("--items requires --playlist")
		}
		c, err := client(cmd)
		if err != nil {
			return err
		}
		add := func(raw string) (json.RawMessage, error) {
			var out json.RawMessage
			err := c.Do(cmd.Context(), "POST", "/jobs", map[string]any{"url": raw, "quality": quality, "pin": pin, "playlist": playlist, "items": items, "dry_run": dry}, &out)
			return out, err
		}
		if file == "" {
			out, err := add(args[0])
			if err != nil {
				return err
			}
			return printResult(cmd, out)
		}
		reader := cmd.InOrStdin()
		if file != "-" {
			f, err := os.Open(file)
			if err != nil {
				return err
			}
			defer f.Close()
			reader = f
		}
		scanner := bufio.NewScanner(reader)
		var results batchResults
		for scanner.Scan() {
			raw := strings.TrimSpace(scanner.Text())
			if raw == "" || strings.HasPrefix(raw, "#") {
				continue
			}
			out, err := add(raw)
			results.append(out, err)
			if cmd.Context().Err() != nil {
				return cmd.Context().Err()
			}
		}
		return results.finish(cmd, scanner.Err())
	}}
	f := cmd.Flags()
	f.StringVar(&file, "file", "", "read one URL per line (- for stdin)")
	f.StringVar(&quality, "quality", "", "quality profile")
	f.BoolVar(&pin, "pin", false, "protect completed videos")
	f.BoolVar(&playlist, "playlist", false, "expand playlists")
	f.StringVar(&items, "items", "", "playlist item interval, e.g. 1-50")
	f.BoolVar(&dry, "dry-run", false, "preview without adding downloads")
	return cmd
}

// Preserve input order and return a nonzero exit code for partial failures.
// Local errors may contain filenames; never echo raw input or source URLs.
type batchResults struct {
	items  []any
	failed int
}

func (b *batchResults) append(result any, err error) {
	if err != nil {
		b.failed++
		var problem *api.Error
		if !errors.As(err, &problem) {
			problem = &api.Error{Code: "command_failed", Message: err.Error()}
		}
		result = map[string]any{"error": problem}
	}
	b.items = append(b.items, result)
}
func (b *batchResults) finish(cmd *cobra.Command, err error) error {
	if len(b.items) == 0 {
		if err != nil {
			return err
		}
		return errors.New("no input items found")
	}
	if e := printResult(cmd, b.items); e != nil {
		return e
	}
	if err != nil {
		return err
	}
	if b.failed != 0 {
		return fmt.Errorf("%d of %d items failed", b.failed, len(b.items))
	}
	return nil
}

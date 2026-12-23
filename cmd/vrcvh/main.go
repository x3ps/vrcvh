package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"vrcvh/internal/api"
	"vrcvh/internal/config"
	"vrcvh/internal/server"
	"vrcvh/internal/service"
)

const version = "0.1.0"

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	cmd := rootCommand()
	if err := cmd.ExecuteContext(ctx); err != nil {
		var exit gameExit
		if errors.As(err, &exit) {
			os.Exit(int(exit))
		}
		if jsonMode, _ := cmd.PersistentFlags().GetBool("json"); jsonMode {
			var e *api.Error
			if !errors.As(err, &e) {
				e = &api.Error{Code: "command_failed", Message: err.Error()}
			}
			json.NewEncoder(os.Stderr).Encode(map[string]any{"error": e})
		} else {
			fmt.Fprintln(os.Stderr, err)
		}
		os.Exit(1)
	}
}
func rootCommand() *cobra.Command {
	root := &cobra.Command{Use: "vrcvh", Short: "VRChat Video Helper", SilenceUsage: true, SilenceErrors: true, Version: version}
	root.PersistentFlags().String("config", "", "TOML configuration file (default config.toml)")
	root.PersistentFlags().String("server", "", "server name or origin (default: local loopback listener)")
	root.PersistentFlags().Bool("json", false, "machine-readable output")
	root.AddCommand(&cobra.Command{Use: "init", Short: "Create a private configuration file without overwriting an existing file", Args: cobra.NoArgs, RunE: initConfig})
	root.AddCommand(&cobra.Command{Use: "version", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error { return printResult(cmd, version) }}, &cobra.Command{Use: "serve", Args: cobra.NoArgs, RunE: serve})
	doctorCommands(root)
	inspectCommands(root)
	resolveCommands(root)
	libraryCommands(root)
	installerCommands(root)
	serviceCommands(root)
	launchCommands(root)
	return root
}
func serverConfigPath(cmd *cobra.Command) string {
	path, _ := cmd.Flags().GetString("config")
	return cmp.Or(path, "config.toml")
}
func serve(cmd *cobra.Command, _ []string) error {
	run := func(ctx context.Context) error { return runServer(ctx, cmd) }
	if handled, err := service.Dispatch(run); handled || err != nil {
		return err
	}
	return run(cmd.Context())
}
func runServer(ctx context.Context, cmd *cobra.Command) error {
	c, err := config.Load(serverConfigPath(cmd))
	if err != nil {
		return err
	}
	s, err := server.New(c, os.Getenv("VRCVH_TOKEN"))
	if err != nil {
		return err
	}
	defer s.Close()
	return s.Serve(ctx)
}
func client(cmd *cobra.Command) (*api.Client, error) {
	path, _ := cmd.Flags().GetString("config")
	c, err := config.Load(path)
	if err != nil {
		return nil, err
	}
	name, _ := cmd.Flags().GetString("server")
	base, env := name, "VRCVH_TOKEN"
	if name == "" {
		base, err = c.Server.LocalURL()
		if err != nil {
			return nil, err
		}
	} else if b, ok := c.Servers[name]; ok {
		base, env = b.URL, b.TokenEnv
	} else if !strings.Contains(name, "://") {
		return nil, errors.New("unknown server name")
	}
	token := os.Getenv(env)
	if token == "" {
		return nil, fmt.Errorf("missing API token: set %s", env)
	}
	return api.New(base, token, 3*time.Second)
}
func printResult(cmd *cobra.Command, v any) error {
	raw, _ := cmd.Flags().GetBool("json")
	if s, ok := v.(string); ok && !raw {
		_, err := fmt.Fprintln(cmd.OutOrStdout(), s)
		return err
	}
	enc := json.NewEncoder(cmd.OutOrStdout())
	if !raw {
		enc.SetIndent("", "  ")
	}
	return enc.Encode(v)
}
func request(cmd *cobra.Command, method, path string, in any) error {
	c, err := client(cmd)
	if err != nil {
		return err
	}
	var out json.RawMessage
	if err = c.Do(cmd.Context(), method, path, in, &out); err != nil {
		return err
	}
	if len(out) == 0 {
		return nil
	}
	return printResult(cmd, out)
}

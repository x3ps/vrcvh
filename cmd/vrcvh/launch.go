package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"vrcvh/internal/config"
	"vrcvh/internal/credentials"
	"vrcvh/internal/server"
)

const launchUsage = "launch (--config FILE | --client-only) [--env-file FILE] -- COMMAND [ARG...]"

func launchCommands(root *cobra.Command) {
	syntax := errors.New("expected " + launchUsage)
	cmd := &cobra.Command{
		Use:   launchUsage,
		Short: "Run the Steam game command with a local server or an existing backend",
		Long: `Run Steam's original game command with VRCVH_TOKEN in its environment.
Use --config for a loopback server, or --client-only for a trusted backend
without checking it. Only a server started here stops when the command exits.

Token source: --env-file, else VRCVH_TOKEN, else token.env next to --config.
A setup failure warns on stderr and starts the game without the token.
In Steam Launch Options use absolute paths and leave %command% unquoted.`,
		Example: `  "/home/player/.local/bin/vrcvh" launch --config "/home/player/.config/vrcvh/config.toml" -- %command%
  "C:\Apps\VRCVH\vrcvh.exe" launch --config "C:\Users\Player\VRCVH\config.toml" -- %command%
  "/home/player/vrcvh-steam/vrcvh" launch --client-only --env-file "/home/player/vrcvh-steam/token.env" -- %command%`,
		Args: func(cmd *cobra.Command, args []string) error {
			flags := cmd.Flags()
			configPath, _ := flags.GetString("config")
			envFile, _ := flags.GetString("env-file")
			clientOnly, _ := flags.GetBool("client-only")
			if cmd.ArgsLenAtDash() != 0 || len(args) == 0 || args[0] == "" ||
				flags.Changed("server") || flags.Changed("config") == clientOnly ||
				flags.Changed("config") && configPath == "" || flags.Changed("env-file") && envFile == "" {
				return syntax
			}
			return nil
		},
		RunE: launch,
	}
	cmd.SetFlagErrorFunc(func(*cobra.Command, error) error { return syntax })
	cmd.Flags().String("env-file", "", "private file containing only VRCVH_TOKEN=VALUE")
	cmd.Flags().Bool("client-only", false, "pass the token without loading or checking a server")
	root.AddCommand(cmd)
}

func launchToken(configPath, envFile string) (string, error) {
	var token string
	if envFile == "" {
		var set bool
		token, set = os.LookupEnv("VRCVH_TOKEN")
		if !set && configPath != "" {
			envFile = filepath.Join(filepath.Dir(configPath), "token.env")
		}
	}
	if envFile != "" {
		var err error
		token, err = credentials.ReadTokenEnv(envFile)
		if err != nil {
			return "", err
		}
	}
	if err := server.ValidateToken(token); err != nil {
		return "", err
	}
	return token, nil
}

func launchWarning(cmd *cobra.Command, message string) {
	if jsonMode, _ := cmd.Flags().GetBool("json"); jsonMode {
		json.NewEncoder(cmd.ErrOrStderr()).Encode(map[string]string{"warning": message})
	} else {
		fmt.Fprintln(cmd.ErrOrStderr(), "warning: "+message)
	}
}

func prepareLaunch(ctx context.Context, configPath, envFile string) (token string, stop func() error, warning string) {
	token, err := launchToken(configPath, envFile)
	if err != nil {
		return "", nil, "token unavailable or invalid; launching without VRCVH_TOKEN"
	}
	if configPath == "" {
		return token, nil, ""
	}
	c, err := config.Load(configPath)
	if err != nil {
		return "", nil, "invalid or unreadable configuration; launching without VRCVH_TOKEN"
	}
	stop, err = server.StartLocal(ctx, c, token)
	if err != nil {
		return "", nil, "local server unavailable or unverified; launching without VRCVH_TOKEN"
	}
	if stop == nil {
		return token, nil, "reusing running VRCVH; its configuration applies and it will not be stopped"
	}
	return token, stop, ""
}

type gameExit int

func (gameExit) Error() string { return "game command exited" }

func launch(cmd *cobra.Command, args []string) error {
	ctx := cmd.Context()
	if err := ctx.Err(); err != nil {
		return err
	}
	configPath, _ := cmd.Flags().GetString("config")
	envFile, _ := cmd.Flags().GetString("env-file")
	token, stop, warning := prepareLaunch(ctx, configPath, envFile)
	if stop != nil {
		defer func() {
			if err := stop(); err != nil {
				launchWarning(cmd, "local VRCVH exited with an error")
			}
		}()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if warning != "" {
		launchWarning(cmd, warning)
	}

	game := exec.CommandContext(ctx, args[0], args[1:]...)
	game.Stdin, game.Stdout, game.Stderr = os.Stdin, os.Stdout, os.Stderr
	game.Env = config.ChildEnv()
	if token != "" {
		game.Env = append(game.Env, "VRCVH_TOKEN="+token)
	}
	if runtime.GOOS == "linux" {
		game.Cancel = func() error { return game.Process.Signal(syscall.SIGTERM) }
		game.WaitDelay = 5 * time.Second
	}
	if err := game.Start(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("cannot start game command")
	}
	err := game.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil {
		return nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		code := exit.ExitCode()
		if code < 0 {
			code = 1
		}
		return gameExit(code)
	}
	return errors.New("cannot wait for game command")
}

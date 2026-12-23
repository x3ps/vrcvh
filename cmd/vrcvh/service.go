package main

import (
	"errors"
	"runtime"

	"github.com/spf13/cobra"
	"vrcvh/internal/service"
)

func serviceCommands(root *cobra.Command) {
	group := &cobra.Command{Use: "service", Short: "Manage the local VRCVH service"}
	var user bool
	if runtime.GOOS == "linux" {
		group.PersistentFlags().BoolVar(&user, "user", false, "use the current user's systemd manager instead of the system manager")
	}
	for _, action := range []struct{ name, description string }{
		{"install", "Register this executable with --config ABSOLUTE.toml for automatic startup (does not set VRCVH_TOKEN or start it)"},
		{"start", "Start the service"},
		{"stop", "Stop the service gracefully"},
		{"restart", "Stop and start the service"},
		{"status", "Show the current service state"},
		{"uninstall", "Stop and unregister the service, retaining configuration and data"},
	} {
		group.AddCommand(&cobra.Command{Use: action.name, Short: action.description, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("server") {
				return errors.New("service management is local; omit --server")
			}
			path, _ := cmd.Flags().GetString("config")
			result, err := service.Manage(cmd.Context(), action.name, user, path)
			if err != nil {
				return err
			}
			return printResult(cmd, result)
		}})
	}
	root.AddCommand(group)
}

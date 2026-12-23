package main

import (
	"github.com/spf13/cobra"
	"vrcvh/internal/installer"
)

func installerCommands(root *cobra.Command) {
	group := &cobra.Command{Use: "wrapper", Short: "Manage the VRChat URL resolver (close VRChat before making changes)"}
	root.AddCommand(group)
	for _, action := range []string{"install", "status", "update", "repair", "protect", "unprotect", "uninstall"} {
		var o installer.Options
		cmd := &cobra.Command{Use: action + " vrchat", ValidArgs: []string{"vrchat"}, Args: cobra.MatchAll(cobra.ExactArgs(1), cobra.OnlyValidArgs), RunE: func(cmd *cobra.Command, _ []string) error {
			result, err := installer.Run(action, o)
			if err != nil {
				return err
			}
			return printResult(cmd, result)
		}}
		f := cmd.Flags()
		if action != "status" {
			f.BoolVar(&o.DryRun, "dry-run", false, "validate and show planned state without changes")
		}
		if action == "install" {
			f.StringVar(&o.Path, "path", "", "existing VRChat Tools directory")
			f.StringVar(&o.Target, "target", "", "full path to the resolver executable")
			f.BoolVar(&o.Protect, "protect", false, "apply reversible OS protection to the installed wrapper")
			cmd.MarkFlagsMutuallyExclusive("path", "target")
		}
		if action == "install" || action == "repair" {
			f.StringVar(&o.Config, "config", "", "client vrcvh.toml, not the server configuration")
			f.StringVar(&o.Backend, "backend", "", "server origin (token from VRCVH_TOKEN)")
			cmd.MarkFlagsMutuallyExclusive("backend", "config")
			if action == "install" {
				cmd.MarkFlagsOneRequired("backend", "config")
			}
		}
		if action == "install" || action == "update" || action == "repair" {
			f.StringVar(&o.Source, "source", "", "trusted Windows x64 wrapper instead of the embedded executable")
		}
		if action == "uninstall" {
			f.BoolVar(&o.Force, "force", false, "remove verified protection before restoring the original")
		}
		group.AddCommand(cmd)
	}
}

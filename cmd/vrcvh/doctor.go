package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"vrcvh/internal/config"
	"vrcvh/internal/server"
)

func doctorCommands(root *cobra.Command) {
	root.AddCommand(&cobra.Command{Use: "doctor", Short: "Check the local service account, tools, storage and listeners", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		cfg, err := config.Load(serverConfigPath(cmd))
		if err != nil {
			return err
		}
		if err := server.ValidateToken(os.Getenv("VRCVH_TOKEN")); err != nil {
			return err
		}
		if err := server.ValidateConfig(cfg); err != nil {
			return err
		}
		checks := config.Diagnose(cmd.Context(), cfg)
		asJSON, _ := cmd.Flags().GetBool("json")
		if asJSON {
			if err := printResult(cmd, checks); err != nil {
				return err
			}
		} else {
			for _, check := range checks {
				status := "OK"
				if !check.OK {
					status = "FAIL"
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%-5s %-24s %s\n", status, check.Name, check.Detail)
			}
		}
		for _, check := range checks {
			if !check.OK {
				return errors.New("one or more local checks failed")
			}
		}
		return nil
	}})
}

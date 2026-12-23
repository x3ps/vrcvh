package main

import (
	"github.com/spf13/cobra"
	"vrcvh/internal/api"
)

func resolveCommands(root *cobra.Command) {
	var player, quality string
	cmd := &cobra.Command{Use: "resolve URL", Short: "Issue a private playback ticket", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := client(cmd)
		if err != nil {
			return err
		}
		res, err := c.Resolve(cmd.Context(), api.ResolveRequest{URL: args[0], Player: player, Quality: quality})
		if err != nil {
			return err
		}
		if raw, _ := cmd.Flags().GetBool("json"); raw {
			return printResult(cmd, res)
		}
		return printResult(cmd, res.PlaybackURL)
	}}
	cmd.Flags().StringVar(&player, "player", "avpro", "avpro, unity or web")
	cmd.Flags().StringVar(&quality, "quality", "", "quality profile")
	root.AddCommand(cmd)
}

package main

import "github.com/spf13/cobra"

func inspectCommands(root *cobra.Command) {
	var resolve bool
	var player string
	cmd := &cobra.Command{Use: "inspect URL", Short: "Explain source policy without fetching the URL unless requested", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		return request(cmd, "POST", "/inspect", map[string]any{"url": args[0], "resolve": resolve, "player": player})
	}}
	cmd.Flags().BoolVar(&resolve, "resolve", false, "also extract media metadata")
	cmd.Flags().StringVar(&player, "player", "avpro", "avpro, unity or web")
	root.AddCommand(cmd)
}

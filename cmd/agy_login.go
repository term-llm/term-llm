package cmd

import (
	"github.com/term-llm/term-llm/internal/app/agylogin"
	"github.com/term-llm/term-llm/internal/cli"
)

func init() {
	cmd := &cli.Command{
		Use: "agy-login [provider]", Short: "Sign in to a personal Antigravity profile using agy's own login flow", Args: cli.MaximumNArgs(1),
		Annotations: map[string]string{"isolated-startup": "true"},
		RunE: func(cmd *cli.Command, args []string) error {
			purge, _ := cmd.Flags().GetBool("purge-legacy-copies")
			var profile string
			if len(args) == 1 {
				profile = args[0]
			}
			return agylogin.Run(cmd.Context(), profile, cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr(), purge)
		},
	}
	cmd.Flags().Bool("purge-legacy-copies", false, "Remove legacy cached token copies and keychain links before logging in (never touches the original login)")
	rootCmd.AddCommand(cmd)
}

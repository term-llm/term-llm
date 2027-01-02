package cmd

import (
	authapp "github.com/term-llm/term-llm/internal/app/auth"
	"github.com/term-llm/term-llm/internal/cli"
)

var authCmd = &cli.Command{
	Use:   "auth",
	Short: "Sign in to OAuth providers (ChatGPT, Grok, GitHub Copilot)",
	Long: `Manage OAuth credentials for providers that require interactive sign-in.

API-key providers (Anthropic, OpenAI direct, Gemini, etc.) are configured
via environment variables or 'term-llm config set'; they do not appear here.

Examples:
  term-llm auth login                # interactively pick a provider
  term-llm auth login chatgpt
  term-llm auth login grok
  term-llm auth status
  term-llm auth logout copilot`,
}

var authLoginCmd = &cli.Command{
	Use:   "login [provider]",
	Short: "Sign in to an OAuth provider",
	Args: func(cmd *cli.Command, args []string) error {
		if enabled, _ := cmd.Flags().GetBool("json"); enabled {
			return nil // JSON mode reports invalid provider arguments as an event.
		}
		return cli.MaximumNArgs(1)(cmd, args)
	},
	RunE: func(cmd *cli.Command, args []string) error {
		if enabled, _ := cmd.Flags().GetBool("json"); enabled {
			return authapp.RunLoginJSON(cmd, args)
		}
		return authapp.RunLogin(cmd, args)
	},
	Annotations:       map[string]string{"isolated-startup": "true"},
	ValidArgsFunction: authapp.ProviderCompletion,
}

var authStatusCmd = &cli.Command{
	Use:   "status",
	Short: "Show authentication status for OAuth providers",
	Args:  cli.NoArgs,
	RunE:  authapp.RunStatus,
}

var authLogoutCmd = &cli.Command{
	Use:               "logout [provider]",
	Short:             "Clear stored credentials for an OAuth provider",
	Args:              cli.MaximumNArgs(1),
	RunE:              authapp.RunLogout,
	ValidArgsFunction: authapp.ProviderCompletion,
}

func init() {
	rootCmd.AddCommand(authCmd)
	authLoginCmd.Flags().Bool("json", false, "Emit JSON sign-in events for ChatGPT or Grok without opening a browser")
	authCmd.AddCommand(authLoginCmd)
	authCmd.AddCommand(authStatusCmd)
	authCmd.AddCommand(authLogoutCmd)
}

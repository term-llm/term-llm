package cmd

import (
	"bufio"
	"os"

	extensionsapp "github.com/term-llm/term-llm/internal/app/extensions"
	"github.com/term-llm/term-llm/internal/cli"
	"github.com/term-llm/term-llm/internal/terminalpolicy"
)

var extensionsOptions extensionsapp.Options

var extensionsScan, extensionsNoScan bool

var extensionsCmd = &cli.Command{
	Use:   "extensions",
	Short: "Install and manage web extensions",
	Long: `Install, update, roll back, remove and list web UI extensions.

Extensions install from GitHub at an exact commit and never update on their
own. Installed extensions start disabled; enable them in Settings → Extensions.
Any repository with an extension.yaml at its root, or in a subdirectory, works.

Sources:
  md-viewer                     short ID from the term-llm-contrib catalog
  owner/repo                    default branch, repository root
  owner/repo@v1.2.0             a branch, tag or commit
  owner/repo/path/to/extension  a subdirectory
  https://github.com/owner/repo/tree/<ref>/<path>

Examples:
  term-llm extensions                                   # list extensions
  term-llm extensions install md-viewer                 # install by catalog ID
  term-llm extensions install term-llm/term-llm/examples/extensions/dracula
  term-llm extensions install owner/repo --name glow    # choose the ID
  term-llm extensions update dracula                    # review and update
  term-llm extensions update --all
  term-llm extensions rollback dracula                  # undo the last update
  term-llm extensions approve-db my-extension           # approve local server-side SQL
  term-llm extensions remove dracula

Safety checks:
  Before an install or update, a static check flags patterns such as network
  requests, eval, remote imports, token access and encoded blobs. It never
  runs the code. For extensions with JavaScript or server-side SQL from
  outside the term-llm organization, term-llm then offers an AI review by the
  extension-reviewer agent (default yes). Official means a term-llm
  repository at a commit on its default branch. Updates review changed files
  and the complete server-side SQL. --yes alone does not approve high-severity
  findings or an incomplete review; add --accept-risk.
  An update that replaces files edited since install also needs
  --overwrite-local with --yes. Installing or updating server-side SQL needs
  explicit approval (--allow-db with --yes).

Set GITHUB_TOKEN for private repositories and higher GitHub rate limits.`,
	Args: cli.NoArgs,
	RunE: func(cmd *cli.Command, args []string) error {
		return extensionsOpts(cmd).List()
	},
}

var extensionsListCmd = &cli.Command{
	Use:   "list",
	Short: "List extensions and where they came from",
	Args:  cli.NoArgs,
	RunE: func(cmd *cli.Command, args []string) error {
		return extensionsOpts(cmd).List()
	},
}

var extensionsInstallCmd = &cli.Command{
	Use:   "install <source>",
	Short: "Install an extension from GitHub",
	Long: `Install by catalog ID (md-viewer) or GitHub source (owner/repo[/path][@ref]).
Updates follow the resolved GitHub source, even if the catalog changes.`,
	Args: cli.ExactArgs(1),
	RunE: func(cmd *cli.Command, args []string) error {
		return extensionsOpts(cmd).Install(cmd.Context(), args[0])
	},
}

var extensionsUpdateCmd = &cli.Command{
	Use:   "update [id...]",
	Short: "Review and apply updates to installed extensions",
	RunE: func(cmd *cli.Command, args []string) error {
		return extensionsOpts(cmd).Update(cmd.Context(), args)
	},
}

var extensionsRollbackCmd = &cli.Command{
	Use:   "rollback <id>",
	Short: "Restore the version an extension's last update replaced",
	Args:  cli.ExactArgs(1),
	RunE: func(cmd *cli.Command, args []string) error {
		return extensionsOpts(cmd).Rollback(args[0])
	},
}

var extensionsApproveDBCmd = &cli.Command{
	Use:   "approve-db <id>",
	Short: "Review and approve an extension's current server-side SQL",
	Args:  cli.ExactArgs(1),
	RunE: func(cmd *cli.Command, args []string) error {
		return extensionsOpts(cmd).ApproveDatabase(args[0])
	},
}

var extensionsRemoveCmd = &cli.Command{
	Use:   "remove <id>",
	Short: "Remove an installed extension",
	Args:  cli.ExactArgs(1),
	RunE: func(cmd *cli.Command, args []string) error {
		return extensionsOpts(cmd).Remove(args[0])
	},
}

func extensionsOpts(cmd *cli.Command) extensionsapp.Options {
	opts := extensionsOptions
	opts.In = bufio.NewReader(cmd.InOrStdin())
	opts.Out = cmd.OutOrStdout()
	opts.Interactive = terminalpolicy.Interactive(os.Stdin, os.Stdout)
	switch {
	case extensionsScan:
		opts.Scan = extensionsapp.ScanAlways
	case extensionsNoScan:
		opts.Scan = extensionsapp.ScanNever
	}
	return opts
}

func init() {
	extensionsCmd.PersistentFlags().StringVar(&extensionsOptions.Dir, "dir", "", "Extensions directory (default: serve.extensions_dir or <config dir>/extensions)")
	extensionsInstallCmd.Flags().StringVar(&extensionsOptions.Name, "name", "", "Extension ID to install as (default: derived from the source)")
	extensionsInstallCmd.Flags().BoolVarP(&extensionsOptions.Yes, "yes", "y", false, "Install without asking for confirmation")
	extensionsUpdateCmd.Flags().StringVar(&extensionsOptions.Ref, "ref", "", "Switch the tracked branch, tag or commit")
	extensionsUpdateCmd.Flags().BoolVar(&extensionsOptions.All, "all", false, "Update every installed extension")
	extensionsUpdateCmd.Flags().BoolVarP(&extensionsOptions.Yes, "yes", "y", false, "Apply updates without asking for confirmation")
	extensionsUpdateCmd.Flags().BoolVar(&extensionsOptions.AllowJS, "allow-js", false, "Approve updates that add JavaScript to a CSS-only extension")
	extensionsUpdateCmd.Flags().BoolVar(&extensionsOptions.OverwriteLocal, "overwrite-local", false, "Approve updates that replace files edited since install")
	for _, c := range []*cli.Command{extensionsInstallCmd, extensionsUpdateCmd} {
		c.Flags().BoolVar(&extensionsScan, "scan", false, "Always run the AI review, even for official or CSS-only extensions")
		c.Flags().BoolVar(&extensionsNoScan, "no-scan", false, "Skip the AI review (the static check still runs)")
		c.Flags().StringVar(&extensionsOptions.Provider, "provider", "", "Provider and model for the AI review (provider:model); implies --scan")
		c.Flags().BoolVar(&extensionsOptions.AllowDB, "allow-db", false, "Approve installing or updating server-side SQL")
		c.Flags().BoolVar(&extensionsOptions.AcceptRisk, "accept-risk", false, "With --yes, proceed even when the checks flag high-severity issues")
		c.MarkFlagsMutuallyExclusive("scan", "no-scan")
	}
	extensionsRemoveCmd.Flags().BoolVarP(&extensionsOptions.Yes, "yes", "y", false, "Remove without asking for confirmation")

	extensionsCmd.AddCommand(extensionsListCmd, extensionsInstallCmd, extensionsUpdateCmd, extensionsRollbackCmd, extensionsApproveDBCmd, extensionsRemoveCmd)
	rootCmd.AddCommand(extensionsCmd)
}

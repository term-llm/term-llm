package cmd

import (
	"errors"

	"github.com/term-llm/term-llm/internal/app/setup"
	"github.com/term-llm/term-llm/internal/cli"
)

func init() {
	command := &cli.Command{Use: "setup", Short: "Inspect and configure local providers"}
	command.AddCommand(setupJSONCommand("inspect", "Inspect configuration and local provider credentials", func(cmd *cli.Command) error {
		return setup.InspectJSON(cmd.Context(), cmd.OutOrStdout())
	}), setupJSONCommand("apply", "Apply local provider selections from JSON on stdin", func(cmd *cli.Command) error {
		return setup.ApplyJSON(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout())
	}))
	rootCmd.AddCommand(command)
}

func setupJSONCommand(name, help string, run func(*cli.Command) error) *cli.Command {
	var jsonMode bool
	cmd := &cli.Command{
		Use: name, Short: help, Args: cli.NoArgs,
		Annotations: map[string]string{"isolated-startup": "true"},
		RunE: func(cmd *cli.Command, _ []string) error {
			if !jsonMode {
				return errors.New("--json is required")
			}
			return run(cmd)
		},
	}
	cmd.Flags().BoolVar(&jsonMode, "json", false, "Use the versioned JSON interface")
	return cmd
}

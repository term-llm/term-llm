package cmd

import (
	"github.com/term-llm/term-llm/cmd/internal/swarmcli"
	"github.com/term-llm/term-llm/internal/app/swarm"
	"github.com/term-llm/term-llm/internal/cli"
	"github.com/term-llm/term-llm/internal/signal"
)

func init() { rootCmd.AddCommand(newSwarmCommand(runSwarm)) }

func newSwarmCommand(run func(*cli.Command, swarm.Options) error) *cli.Command {
	return swarmcli.New(run, AddProviderFlag, AtAgentCompletion)
}

func runSwarm(cmd *cli.Command, opts swarm.Options) error {
	ctx, stop := signal.NotifyContextWithParent(cmd.Context())
	defer stop()
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	return swarm.Run(ctx, opts, cfg, cmd.OutOrStdout(), cmd.ErrOrStderr())
}

// Package swarmcli binds swarm arguments and flags to application options.
package swarmcli

import (
	"fmt"
	"strings"

	"github.com/term-llm/term-llm/internal/app/swarm"
	"github.com/term-llm/term-llm/internal/cli"
)

// New builds the CLI with the root command's provider and agent completion helpers.
func New(run func(*cli.Command, swarm.Options) error, addProvider func(*cli.Command, *string), complete cli.CompletionFunc) *cli.Command {
	var flags swarm.Options
	var tools string
	cmd := &cli.Command{
		Use:   "swarm [@agent] <prompt>",
		Short: "Run multiple agents with shared coordination tools",
		Long: `Run parallel workers with a shared prompt (default agent: @developer),
or supply a JavaScript manifest as the sole positional argument. Use -p
provider:model to override the agent model unless a manifest entry sets its own.
Use -- before a prompt that would otherwise look like an agent or manifest.`,
		Example: `  term-llm swarm @developer -p chatgpt:gpt-6.2-sol-medium --count 30 --read-dir . "Review the failing tests and share findings."
  term-llm swarm swarm.js`,
		Annotations:       map[string]string{"isolated-startup": "true"},
		ValidArgsFunction: complete,
		RunE: func(cmd *cli.Command, args []string) error {
			opts := flags
			if err := parseSwarmArgs(cmd, args, tools, &opts); err != nil {
				return err
			}
			return run(cmd, opts)
		},
	}
	addProvider(cmd, &flags.Model)
	cmd.Flags().Lookup("provider").Usage = "Default provider:model, including optional effort suffix"
	cmd.Flags().IntVar(&flags.Count, "count", 0, "Number of workers for a shared prompt (default 1)")
	cmd.Flags().IntVar(&flags.Concurrency, "concurrency", 0, "Maximum concurrent workers (0 = all)")
	cmd.Flags().IntVar(&flags.MaxTurns, "max-turns", 0, "Maximum turns per worker (0 = agent default)")
	cmd.Flags().StringArrayVar(&flags.ReadDirs, "read-dir", nil, "Allow file reads in a directory for all workers (repeatable)")
	cmd.Flags().StringArrayVar(&flags.WriteDirs, "write-dir", nil, "Allow file edits in a directory for all workers (repeatable)")
	cmd.Flags().BoolVar(&flags.JSON, "json", false, "Write one JSON result per line")
	cmd.Flags().StringVar(&tools, "swarm-tools", "", "Use only these comma-separated swarm tools, or 'none' (default: the shared board plus manifest tools)")
	return cmd
}

func parseSwarmArgs(cmd *cli.Command, args []string, tools string, opts *swarm.Options) error {
	countSet := cmd.Flags().Changed("count")
	if countSet && opts.Count == 0 {
		return fmt.Errorf("--count must be positive")
	}

	// A prompt after -- can start with @ or look like a manifest filename.
	dash := cmd.ArgsLenAtDash()
	if len(args) > 0 && dash != 0 && strings.HasPrefix(args[0], "@") {
		opts.Agent = args[0][1:]
		if opts.Agent == "" {
			return fmt.Errorf("@ must be followed by an agent name")
		}
		args = args[1:]
		if dash > 0 {
			dash--
		}
	}
	if len(args) > 0 && dash != 0 && strings.HasSuffix(args[0], ".js") {
		if len(args) != 1 || opts.Agent != "" || countSet {
			return fmt.Errorf("a swarm manifest cannot be combined with extra arguments, @agent, or --count")
		}
		opts.File = args[0]
	} else {
		opts.Prompt = strings.Join(args, " ")
		if strings.TrimSpace(opts.Prompt) == "" {
			return fmt.Errorf("provide a prompt or a .js manifest")
		}
	}

	if cmd.Flags().Changed("swarm-tools") {
		if strings.TrimSpace(tools) == "none" {
			opts.Tools = []string{}
		} else {
			opts.Tools = strings.Split(tools, ",")
			for i := range opts.Tools {
				opts.Tools[i] = strings.TrimSpace(opts.Tools[i])
				if opts.Tools[i] == "" {
					return fmt.Errorf("--swarm-tools requires tool names or 'none'")
				}
			}
		}
	}
	return nil
}

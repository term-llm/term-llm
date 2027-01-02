package cmd

import (
	"io"
	"reflect"
	"testing"

	"github.com/term-llm/term-llm/internal/app/swarm"
	"github.com/term-llm/term-llm/internal/cli"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

// Run the real command without loading config or running an agent.
func executeSwarmOptions(args ...string) (*swarm.Options, error) {
	root := &cli.Command{Use: "term-llm", SilenceErrors: true, SilenceUsage: true}
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	var opts *swarm.Options
	root.AddCommand(newSwarmCommand(func(_ *cli.Command, parsed swarm.Options) error {
		opts = &parsed
		return nil
	}))
	root.SetArgs(normalizeShellCompletionArgs(append([]string{"swarm"}, args...)))
	err := root.Execute()
	return opts, err
}

func TestSwarmCommandOptions(t *testing.T) {
	if _, ok := canonicalRootCommandName("swarm"); !ok {
		t.Fatal("swarm is not registered on the root command")
	}
	const model = "chatgpt:gpt-6.2-sol-medium"
	for _, tc := range []struct {
		name string
		args []string
		want swarm.Options
	}{
		{
			name: "selector and run flags",
			args: []string{"@developer", "-p", model, "--read-dir", ".", "--write-dir", "src", "--count", "30", "--concurrency=12", "--max-turns=7", "--json", "Repair the checkout"},
			want: swarm.Options{Agent: "developer", Model: model, Prompt: "Repair the checkout", ReadDirs: []string{"."}, WriteDirs: []string{"src"}, Count: 30, Concurrency: 12, MaxTurns: 7, JSON: true},
		},
		{
			name: "prompt only",
			args: []string{"Repair the checkout"},
			want: swarm.Options{Prompt: "Repair the checkout"},
		},
		{
			name: "manifest and fallback model",
			args: []string{"swarm.js", "-p", model},
			want: swarm.Options{File: "swarm.js", Model: model},
		},
		{
			name: "escaped manifest-like prompt",
			args: []string{"@developer", "--", "swarm.js"},
			want: swarm.Options{Agent: "developer", Prompt: "swarm.js"},
		},
		{
			name: "manifest with board disabled",
			args: []string{"swarm.js", "--swarm-tools", "none"},
			want: swarm.Options{File: "swarm.js", Tools: []string{}},
		},
		{
			name: "explicit tool list",
			args: []string{"--swarm-tools=board_post,board_read", "Repair the checkout"},
			want: swarm.Options{Prompt: "Repair the checkout", Tools: []string{"board_post", "board_read"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := executeSwarmOptions(tc.args...)
			must.NoErr(t, err)
			if got == nil || !reflect.DeepEqual(*got, tc.want) {
				t.Fatalf("options = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestSwarmCommandRejectsInvalidArguments(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"missing input", nil},
		{"selector without prompt", []string{"@developer"}},
		{"empty selector", []string{"@", "Repair the checkout"}},
		{"explicit zero count", []string{"--count=0", "Repair the checkout"}},
		{"invalid count flag", []string{"--count=many", "Repair the checkout"}},
		{"empty tool name", []string{"--swarm-tools=board_read,", "Repair the checkout"}},
		{"manifest and trailing prompt", []string{"swarm.js", "Ignore the roster"}},
		{"manifest and selector", []string{"@developer", "swarm.js"}},
		{"manifest and count", []string{"swarm.js", "--count=1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, err := executeSwarmOptions(tc.args...)
			if err == nil || opts != nil {
				t.Fatalf("swarm should reject %v before dispatch: options=%#v, err=%v", tc.args, opts, err)
			}
		})
	}
}

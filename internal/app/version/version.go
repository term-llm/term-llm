package version

import (
	"fmt"

	"github.com/term-llm/term-llm/internal/cli"
)

// Options contains linker-injected build metadata.
type Options struct {
	Version string
	Commit  string
	Date    string
}

func (o Options) String() string {
	return fmt.Sprintf("%s (commit: %s, built: %s)", o.Version, o.Commit, o.Date)
}

func (o Options) Run(cmd *cli.Command, _ []string) {
	fmt.Fprintf(cmd.OutOrStdout(), "term-llm version %s\n", o.String())
}

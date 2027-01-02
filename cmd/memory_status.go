package cmd

import (
	appmemory "github.com/term-llm/term-llm/internal/app/memory"
	"github.com/term-llm/term-llm/internal/cli"
)

var memoryStatusJSON bool

var memoryStatusCmd = &cli.Command{
	Use:   "status",
	Short: "Show memory mining status",
	RunE:  runMemoryStatus,
}

func init() {
	memoryStatusCmd.Flags().BoolVar(&memoryStatusJSON, "json", false, "Output as JSON")
}

func runMemoryStatus(cmd *cli.Command, args []string) error {
	return appmemory.Status(appmemory.StatusOptions{Env: memoryEnv(), JSON: memoryStatusJSON})
}

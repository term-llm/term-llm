package cmd

import (
	versionapp "github.com/term-llm/term-llm/internal/app/version"
	"github.com/term-llm/term-llm/internal/buildinfo"
	"github.com/term-llm/term-llm/internal/cli"
)

// These will be set by the linker during build
var Version = "dev"
var Commit = "unknown"
var Date = "unknown"

func versionString() string {
	return (versionapp.Options{Version: Version, Commit: Commit, Date: Date}).String()
}

var versionCmd = &cli.Command{
	Use:   "version",
	Short: "Print version information",
	Run: func(cmd *cli.Command, args []string) {
		(versionapp.Options{Version: Version, Commit: Commit, Date: Date}).Run(cmd, args)
	},
}

func init() {
	buildinfo.Version = Version
	rootCmd.AddCommand(versionCmd)
}

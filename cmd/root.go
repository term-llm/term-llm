package cmd

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"runtime"
	"runtime/pprof"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/app/reload"
	"github.com/term-llm/term-llm/internal/cli"
	"github.com/term-llm/term-llm/internal/exitcode"
	pprofserver "github.com/term-llm/term-llm/internal/pprof"
	"github.com/term-llm/term-llm/internal/process"
	"github.com/term-llm/term-llm/internal/restart"
	"github.com/term-llm/term-llm/internal/terminaltext"
	"github.com/term-llm/term-llm/internal/ui"
	"github.com/term-llm/term-llm/internal/update"
)

func init() {
	update.SetupUpdateChecks(rootCmd, Version)
	rootCmd.Version = versionString()
	rootCmd.AddGroup(
		&cli.Group{ID: "core", Title: "Core Commands:"},
		&cli.Group{ID: "media", Title: "Media Commands:"},
		&cli.Group{ID: "agents", Title: "Agents, Skills & Memory:"},
		&cli.Group{ID: "ops", Title: "Serve, Containers & Automation:"},
		&cli.Group{ID: "config", Title: "Providers, Auth & Config:"},
		&cli.Group{ID: "diag", Title: "Diagnostics & Maintenance:"},
	)
	defaultHelpFunc := rootCmd.HelpFunc()
	rootCmd.SetHelpFunc(func(cmd *cli.Command, args []string) {
		if cmd == rootCmd {
			assignRootCommandGroups()
		}
		defaultHelpFunc(cmd, args)
		if cmd == rootCmd {
			fmt.Fprintf(cmd.OutOrStdout(), "\nExamples:\n%s\n", rootExamples)
		}
	})
	rootCmd.PersistentFlags().BoolVar(&debugRaw, "debug-raw", false, "Emit raw debug logs with timestamps")
	rootCmd.PersistentFlags().BoolVar(&showStats, "stats", false, "Show session statistics (time, tokens, tool calls)")
	rootCmd.PersistentFlags().BoolVar(&noSession, "no-session", false, "Disable session persistence (no reads/writes to sessions database)")
	rootCmd.PersistentFlags().StringVar(&sessionDBPath, "session-db", "", "Override sessions database path (defaults to ~/.local/share/term-llm/sessions.db)")
	rootCmd.PersistentFlags().StringVar(&cpuProfile, "cpuprofile", "", "Write CPU profile to file")
	rootCmd.PersistentFlags().StringVar(&memProfile, "memprofile", "", "Write memory profile to file")
	rootCmd.PersistentFlags().StringVar(&pprofFlag, "pprof", "", "Start pprof debug server (optionally specify port)")
	rootCmd.PersistentFlags().Lookup("pprof").NoOptDefVal = "0"

	rootCmd.AddCommand(memoryCmd)
}

var rootCommandGroups = map[string]string{
	"chat": "core", "ask": "core", "exec": "core", "edit": "core", "loop": "core", "swarm": "core", "classify": "core", "embed": "core",
	"image": "media", "audio": "media", "music": "media", "video": "media", "transcribe": "media",
	"agents": "agents", "skills": "agents", "mcp": "agents", "memory": "agents", "sessions": "agents",
	"serve": "ops", "service": "ops", "contain": "ops", "jobs": "ops", "extensions": "ops", "notify": "ops", "proxy": "ops",
	"config": "config", "providers": "config", "models": "config", "auth": "config", "agy-login": "config", "setup": "config", "usage": "config",
	"doctor": "diag", "process": "diag", "debug-log": "diag", "lifecycle": "diag", "live": "diag", "benchmark": "diag", "pprof": "diag", "upgrade": "diag", "version": "diag",
}

func assignRootCommandGroups() {
	for _, sub := range rootCmd.Commands() {
		if sub.GroupID == "" {
			sub.GroupID = rootCommandGroups[sub.Name()]
		}
	}
}

const rootExamples = `  term-llm chat @developer                    # agentic coding
  term-llm serve web --agent developer        # launch the web UI
  term-llm ask @commit-message                # generate commit message
  term-llm exec "show disk usage"             # generate a shell command
  term-llm edit "add tests" -f main.go        # edit a file
  term-llm image "a smiling cat"              # generate image and add to clipboard
  term-llm contain new jarvis                 # create a self-hosted personal AI agent (a Claw)

  term-llm config                             # view configuration
  term-llm config completion fish             # Fish shell completions`

var rootCmd = &cli.Command{
	Use:   "term-llm",
	Short: "Your AI toolkit, from terminal to web",
	Long: `Chat with models, delegate work to agents, generate commands, edit code,
create media, and automate recurring work—from your terminal or browser.`,
	SilenceErrors: true,
	SilenceUsage:  true,
	PersistentPreRunE: func(cmd *cli.Command, args []string) error {
		process.State(cmd.CommandPath(), "deferred", "invocation is not yet reloadable; never replayed")
		if cmd.SkipsProfiling() {
			return nil
		}
		return startProfiling()
	},
	PersistentPostRunE: func(cmd *cli.Command, args []string) error {
		if cmd.SkipsProfiling() {
			return nil
		}
		return stopProfiling()
	},
}

// ReferenceCommand returns the registered CLI command tree for reference generation.
// Callers must not execute or modify the returned command.
func ReferenceCommand() *cli.Command { return rootCmd }

var debugRaw bool
var showStats bool
var noSession bool
var sessionDBPath string
var cpuProfile string
var memProfile string
var cpuProfileFile *os.File
var pprofFlag string
var pprofServer *pprofserver.Server

func startProfiling() error {
	if cpuProfile != "" {
		f, err := os.Create(cpuProfile)
		if err != nil {
			return err
		}
		cpuProfileFile = f
		if err := pprof.StartCPUProfile(f); err != nil {
			f.Close()
			return err
		}
	}

	// Check flag first, then env var for pprof server
	port, err := pprofserver.ResolvePort(pprofFlag, os.Getenv("TERM_LLM_PPROF"))
	if err != nil {
		return err
	}
	if port >= 0 {
		pprofServer = pprofserver.NewServer()
		actualPort, err := pprofServer.Start(port)
		if err != nil {
			return err
		}
		pprofserver.PrintUsage(os.Stderr, actualPort)
	}

	return nil
}

func stopProfiling() error {
	if cpuProfileFile != nil {
		pprof.StopCPUProfile()
		cpuProfileFile.Close()
	}
	if memProfile != "" {
		f, err := os.Create(memProfile)
		if err != nil {
			return err
		}
		defer f.Close()
		runtime.GC()
		if err := pprof.WriteHeapProfile(f); err != nil {
			return err
		}
	}
	if pprofServer != nil {
		// Use a timeout context to avoid hanging on shutdown
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := pprofServer.Stop(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "warning: pprof server shutdown error: %v\n", err)
		}
	}
	return nil
}

func Execute() {
	restart.Default.Observe = func(s restart.Status) {
		process.Report(s.Phase, s.Attempt, s.Error)
		if s.Error != "" {
			log.Printf("[reload] %s: %s", s.Phase, s.Error)
		}
	}
	stopReload := restart.Default.Listen()
	publisher := process.Start(versionString(), reload.Executable())
	err := executeWithArgs(os.Args[1:])
	stopReload()
	publisher.Stop()
	if err != nil {
		writeRootError(rootCmd.ErrOrStderr(), err)
		if exitErr, ok := err.(exitcode.ExitError); ok {
			os.Exit(exitErr.Code)
		}
		os.Exit(1)
	}
}

func writeRootError(w io.Writer, err error) {
	if exitErr, ok := err.(exitcode.ExitError); ok && exitErr.Message == "" {
		return
	}
	fmt.Fprintf(w, "Error: %s\n", terminaltext.Sanitize(err.Error()))
}

func executeWithArgs(args []string) error {
	if handlePreCommandCompletion(args) {
		return nil
	}
	normalized := normalizeShellCompletionArgs(args)
	rootCmd.SetArgs(normalized)
	return rootCmd.Execute()
}

func detectShell() string {
	shell := os.Getenv("SHELL")
	if shell == "" {
		return "bash"
	}
	// Extract shell name from path (e.g., /bin/zsh -> zsh)
	parts := strings.Split(shell, "/")
	return parts[len(parts)-1]
}

func executeCommand(command, shell string) error {
	ui.ShowCommand(command)

	cmd := exec.Command(shell, "-c", command)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	err := cmd.Run()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			os.Exit(exitErr.ExitCode())
		}
		return err
	}

	return nil
}

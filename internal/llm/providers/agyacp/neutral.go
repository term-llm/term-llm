package agyacp

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/filelock"
)

// agy walks cwd ancestors unless cwd is a git root. An empty directory alone is
// NOT an isolation boundary (agy 1.5.25 loads ancestor agents/rules/AGENTS.md).
func prepareNeutral(dir string) error {
	// Keep the lock outside neutral, whose only entry must remain .git.
	release, err := filelock.Lock(filepath.Clean(dir) + ".lock")
	if err != nil {
		return fmt.Errorf("lock neutral directory: %w", err)
	}
	defer release()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("validate neutral %s: %w", dir, err)
	}
	if len(entries) == 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := neutralGit(ctx, dir, "init", "-q", "--template=").Run(); err != nil {
			return fmt.Errorf("initialize neutral git root %s: %w", dir, err)
		}
	}
	return validateNeutral(dir)
}

func validateNeutral(dir string) error {
	fail := func(err error) error { return fmt.Errorf("unsafe agy neutral directory %s: %w", dir, err) }
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fail(err)
	}
	if len(entries) != 1 || entries[0].Name() != ".git" || !entries[0].IsDir() {
		return fail(fmt.Errorf("must contain only its own .git directory"))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	output, err := neutralGit(ctx, dir, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return fail(err)
	}
	actual, err := filepath.EvalSymlinks(strings.TrimSpace(string(output)))
	if err != nil {
		return fail(err)
	}
	expected, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fail(err)
	}
	if actual != expected {
		return fail(fmt.Errorf("git toplevel is %s, not neutral itself", actual))
	}
	return nil
}
func neutralGit(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if !strings.HasPrefix(strings.ToUpper(key), "GIT_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	return cmd
}

package gitcommit

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/procutil"
)

// RecoveryChecks tests exactly the candidate in the temporary checkout. Test
// execution is opt-in per trusted repository: neither model output nor a file
// in the incoming branch can select the executable or its arguments.
func RecoveryChecks(argv []string) func(context.Context, string, string, string) (string, string) {
	return func(ctx context.Context, dir, _, candidateOID string) (string, string) {
		// Marker checks belong to resolution. A whole-branch diff --check
		// would also fail on unrelated, intentional Markdown whitespace.
		if len(argv) == 0 {
			return "not_run", "No test command is configured for this checkout."
		}
		if !matchesCandidate(ctx, dir, candidateOID) {
			return "failed", "The test checkout doesn’t match the proposed commit."
		}
		if message := runRecoveryTest(ctx, dir, argv); message != "" {
			return "failed", message
		}
		if !matchesCandidate(ctx, dir, candidateOID) {
			return "failed", "The test command changed tracked files. The proposed commit hasn’t been verified."
		}
		return "passed", ""
	}
}

func matchesCandidate(ctx context.Context, dir, oid string) bool {
	head, err := runGitAt(ctx, dir, recoveryIsolatedEnv(), "rev-parse", "--verify", "HEAD")
	if err != nil || strings.TrimSpace(string(head)) != oid {
		return false
	}
	status, err := runGitAt(ctx, dir, recoveryIsolatedEnv(), "status", "--porcelain=v1", "--untracked-files=no")
	return err == nil && len(status) == 0
}

func runRecoveryTest(parent context.Context, dir string, argv []string) string {
	ctx, cancel := context.WithTimeout(parent, 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.WaitDelay = 2 * time.Second
	// Keep host credentials and Git routing overrides out of the environment.
	// A worktree is not a sandbox: only configure tests for trusted code.
	cmd.Env = []string{"CI=1", "GIT_TERMINAL_PROMPT=0"}
	for _, key := range []string{"PATH", "HOME", "TMPDIR", "TMP", "TEMP", "LANG", "USERPROFILE", "SYSTEMROOT", "APPDATA", "LOCALAPPDATA"} {
		if value, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	owned, err := procutil.PrepareCommand(cmd)
	if err != nil {
		return "Couldn’t prepare the configured test command."
	}
	defer owned.Close()
	if err := owned.Run(); err != nil {
		if ctx.Err() != nil {
			return "The test command timed out or was cancelled."
		}
		if cmd.ProcessState == nil {
			return "Couldn’t start the test command in the temporary checkout. Check commit.recovery_tests."
		}
		return fmt.Sprintf("The configured test command failed (exit %d). Revise the fix or check the tests locally.", cmd.ProcessState.ExitCode())
	}
	return ""
}

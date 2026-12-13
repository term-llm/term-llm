package gitcommit

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/procutil"
)

func (r *Repository) anyRecoveryGitPath(ctx context.Context, names ...string) (bool, error) {
	args := []string{"rev-parse"}
	for _, name := range names {
		args = append(args, "--git-path", name)
	}
	out, err := r.git(ctx, nil, args...)
	if err != nil {
		return false, err
	}
	paths := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(paths) != len(names) {
		return false, fmt.Errorf("Git did not report the expected operation paths")
	}
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			path = filepath.Join(r.root, path)
		}
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			return err == nil, err
		}
	}
	return false, nil
}

func (r *Repository) verifyRecoveryClean(ctx context.Context, src Recovery) error {
	branch, err := r.git(ctx, nil, "symbolic-ref", "--quiet", "HEAD")
	if err != nil || strings.TrimSpace(string(branch)) != "refs/heads/"+src.Branch {
		return typed(ErrStale, "The original branch is no longer checked out", err)
	}
	active, err := r.anyRecoveryGitPath(ctx, "MERGE_HEAD", "MERGE_AUTOSTASH", "CHERRY_PICK_HEAD", "REVERT_HEAD", "REBASE_HEAD", "rebase-merge", "rebase-apply", "sequencer", "BISECT_START")
	if err != nil || active {
		return typed(ErrUnsupportedOperation, "Finish or abort the in-progress Git operation before recovering the push", err)
	}
	status, err := r.git(ctx, recoveryReadEnv(), "--no-optional-locks", "-c", "core.fsmonitor=false", "status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignore-submodules=none")
	if err != nil || len(status) > 0 {
		return typed(ErrStale, "Recovery requires a clean index and working tree; save your changes first", err)
	}
	// Assume-unchanged and skip-worktree can hide local changes from status.
	// Refuse rather than risk treating their contents as disposable.
	index, err := r.git(ctx, nil, "ls-files", "-v", "-z")
	if err != nil {
		return typed(ErrStale, "The index could not be verified clean for recovery", err)
	}
	for _, entry := range strings.Split(string(index), "\x00") {
		if entry != "" && entry[0] != 'H' {
			return typed(ErrUnsupportedOperation, "Recovery requires a full checkout without assume-unchanged or skip-worktree files", nil)
		}
	}
	return nil
}

// Lock and compare-and-swap HEAD using Git's ref transaction. Preparing the
// update locks both the symbolic HEAD and its target branch, and doesn't move
// either. In contrast, reset --keep only checks the live HEAD at its own start.
// Once the real ref is locked, switchRecoveryTree uses Git's native checkout
// protections against dirty paths and ignored collisions, with an isolated
// HEAD so the branch can only move through the prepared compare-and-swap.
func (r *Repository) adoptRecovery(ctx context.Context, src Recovery) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Once checkout writes begin, finish the local transaction even if the
	// request goes away, so the branch and index are not split by cancellation.
	local, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(local, "git", "-C", r.root, "update-ref", "--stdin", "-m", "term-llm: adopt reviewed push recovery")
	cmd.Env = gitEnvironment(nil)
	cmd.WaitDelay = 2 * time.Second
	cmd.Stderr = &limitBuffer{max: maxCommitOutput}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("prepare recovery ref input: %w", err)
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("prepare recovery ref output: %w", err)
	}
	defer stdout.Close()
	owned, err := procutil.PrepareCommandProcessGroup(cmd)
	if err != nil {
		return err
	}
	defer owned.Close()
	if err := owned.Start(); err != nil {
		return typed(ErrStale, "Could not lock the reviewed HEAD for recovery", err)
	}
	defer func() {
		_ = stdin.Close() // EOF aborts a transaction not already committed.
		_ = owned.Wait()
	}()
	reader := bufio.NewReader(stdout)
	if _, err = fmt.Fprintf(stdin, "start\nupdate HEAD %s %s\nprepare\n", src.CandidateOID, src.HeadOID); err != nil || !recoveryRefAck(reader, "start") || !recoveryRefAck(reader, "prepare") {
		return typed(ErrStale, "The reviewed HEAD changed or could not be locked before recovery", err)
	}
	// A checkout to another branch at the same OID before the lock would pass
	// the OID compare-and-swap. Check the symbolic branch under the lock too.
	if _, err := r.verifyRecoveryCheckout(local, src); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.switchRecoveryTree(local, src); err != nil {
		return err
	}
	if _, err = fmt.Fprintln(stdin, "commit"); err != nil || !recoveryRefAck(reader, "commit") {
		return typed(ErrUncertain, "Could not confirm the recovered branch update after writing the working tree; inspect the checkout before retrying", err)
	}
	return nil
}

// The private Git directory holds only a detached HEAD and per-worktree
// metadata. The real index (and its lock), worktree, objects, refs and shared
// config stay in their usual locations. This lets Git's --no-overwrite-ignore
// safety check run inside the branch transaction, not as a racy separate scan.
func (r *Repository) switchRecoveryTree(ctx context.Context, src Recovery) error {
	env, err := r.recoverySwitchEnv(ctx)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "term-llm-recovery-head-*")
	if err != nil {
		return fmt.Errorf("create isolated checkout metadata: %w", err)
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, "HEAD"), []byte(src.HeadOID+"\n"), 0o600); err != nil {
		return fmt.Errorf("write isolated checkout HEAD: %w", err)
	}
	env["GIT_DIR"] = dir
	_, err = r.runPublishCommandWithEnv(ctx, env, "git", "-c", "core.hooksPath="+filepath.Join(dir, "no-hooks"), "-c", "core.fsmonitor=false", "-c", "core.sparseCheckout=false", "-c", "core.splitIndex=false", "switch", "--detach", "--no-recurse-submodules", "--no-overwrite-ignore", src.CandidateOID)
	if err != nil && !IsKind(err, ErrUncertain) {
		return typed(ErrStale, "Git would not safely update the checkout; check for changes or files blocking the recovered tree", err)
	}
	return err
}

func (r *Repository) recoverySwitchEnv(ctx context.Context) (map[string]string, error) {
	failed := "Recovery cannot safely reuse this checkout's Git metadata; recover manually"
	split, err := r.git(ctx, nil, "rev-parse", "--shared-index-path")
	if err != nil || len(split) != 0 {
		return nil, typed(ErrUnsupportedOperation, failed, err)
	}
	if exists, err := r.anyRecoveryGitPath(ctx, "config.worktree"); err != nil || exists {
		return nil, typed(ErrUnsupportedOperation, failed, err)
	}
	format, err := r.git(ctx, nil, "config", "--get", "extensions.refStorage")
	if err == nil && strings.TrimSpace(string(format)) != "files" {
		return nil, typed(ErrUnsupportedOperation, failed, nil)
	}
	out, err := r.git(ctx, nil, "rev-parse", "--path-format=absolute", "--git-common-dir", "--git-path", "index")
	paths := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if err != nil || len(paths) != 2 || !filepath.IsAbs(paths[0]) || !filepath.IsAbs(paths[1]) {
		return nil, typed(ErrUnsupportedOperation, failed, err)
	}
	env := recoveryReadEnv()
	env["GIT_COMMON_DIR"], env["GIT_INDEX_FILE"], env["GIT_WORK_TREE"] = paths[0], paths[1], r.root
	return env, nil
}

func recoveryRefAck(r *bufio.Reader, step string) bool {
	// ReadSlice is bounded by the reader buffer even if a hook emits an
	// arbitrarily long line; only Git's exact acknowledgement is accepted.
	line, err := r.ReadSlice('\n')
	return err == nil && strings.TrimRight(string(line), "\r\n") == step+": ok"
}

func (r *Repository) recoveryActualHead(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, _ := r.git(ctx, nil, "rev-parse", "--verify", "HEAD")
	return strings.TrimSpace(string(out))
}

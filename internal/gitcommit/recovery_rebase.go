package gitcommit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const maxRecoveryCommits = 64

type recoveryBlocked string

func (b recoveryBlocked) Error() string { return string(b) }

// PrepareRecovery replays the pinned local commits without moving any user ref
// or changing the user's index or working tree. The source must first have been
// checked by ValidateRecovery. Only candidate objects outlive the temp directory.
func (r *Repository) PrepareRecovery(ctx context.Context, src Recovery, opts RecoveryOptions) (Recovery, error) {
	result := src
	result.State, result.Summary, result.Question, result.CandidateOID = "", "", "", ""
	result.QuestionCommit = ""
	result.Tests, result.TestMessage, result.Hunks, result.Losses = "", "", nil, nil
	if err := r.prepareRecovery(ctx, src, &result, opts); err != nil {
		result.CandidateOID = ""
		var blocked recoveryBlocked
		if errors.As(err, &blocked) {
			result.State, result.Summary = "blocked", blocked.Error()
			return result, nil
		}
		return result, err
	}
	return result, nil
}

func (r *Repository) prepareRecovery(ctx context.Context, src Recovery, result *Recovery, opts RecoveryOptions) (err error) {
	if !validRecoveryObjectID(src.HeadOID) || !validRecoveryObjectID(src.RemoteOID) {
		return recoveryBlocked("Recovery needs pinned local and remote commits.")
	}
	result.SigningPolicy, err = r.recoverySigningPolicy(ctx)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "term-llm-recovery-*")
	if err != nil {
		return fmt.Errorf("create recovery temp directory: %w", err)
	}
	defer func() {
		// Registration of the detached worktree is also private, so removal
		// doesn't depend on Git or on whether ctx has been canceled.
		if cleanup := os.RemoveAll(dir); cleanup != nil {
			err = fmt.Errorf("remove recovery temp directory: %w", cleanup)
		}
	}()
	wt, err := r.openRecoveryWorktree(ctx, dir, src.RemoteOID)
	if err != nil {
		return err
	}
	commits, err := wt.commits(ctx, src.HeadOID, src.RemoteOID)
	if err != nil {
		return err
	}
	// The isolated preview never runs a signer. Don't strip signatures if
	// the checkout has no policy authorizing us to sign their replacements.
	if result.SigningPolicy == "" {
		if err := wt.checkRecoverySignatures(ctx, commits); err != nil {
			return err
		}
	}
	resolution, err := newRecoveryResolution(src, result, opts)
	if err != nil {
		return err
	}
	for i, commit := range commits {
		if err := wt.replay(ctx, commit, resolution); err != nil {
			return err
		}
		if result.State != "" {
			resolution.summarizeManualEdits()
			return resolution.keepPending(commits[i+1:])
		}
	}
	return r.completeRecovery(ctx, wt, resolution)
}

func (wt *recoveryWorktree) replay(ctx context.Context, commit string, resolution *recoveryResolution) error {
	_, pickErr := wt.git(ctx, "cherry-pick", "--no-commit", "--no-gpg-sign", commit)
	if pickErr != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := wt.resolveCommit(ctx, commit, resolution, pickErr); err != nil || resolution.result.State != "" {
			return err
		}
	}
	// Preserve the original author/message, but never auto-publish a commit
	// that became empty because its patch was already applied upstream.
	if pickErr == nil {
		empty, err := wt.becameEmpty(ctx, commit)
		if err != nil {
			return err
		}
		if empty {
			resolution.duplicates++
		}
	}
	if _, err := wt.git(ctx, "commit", "--allow-empty", "--no-gpg-sign", "--cleanup=verbatim", "-C", commit); err != nil {
		return classifyGitError("record replayed commit", err)
	}
	return nil
}

func (wt *recoveryWorktree) becameEmpty(ctx context.Context, commit string) (bool, error) {
	if _, err := wt.git(ctx, "diff", "--cached", "--quiet", "HEAD", "--"); err != nil {
		if recoveryExitStatus(err, 1) {
			return false, nil
		}
		return false, fmt.Errorf("check replay for already-applied changes: %w", err)
	}
	_, err := wt.git(ctx, "diff", "--quiet", commit+"^", commit, "--")
	if recoveryExitStatus(err, 1) {
		return true, nil
	}
	return false, err // Originally empty commits are intentional.
}

func (r *Repository) completeRecovery(ctx context.Context, wt *recoveryWorktree, res *recoveryResolution) error {
	if !res.allEditsApplied() {
		return recoveryBlocked("An edited conflict no longer matches this replay. Retry without the stale edit.")
	}
	out, err := wt.git(ctx, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return fmt.Errorf("read recovery candidate: %w", err)
	}
	candidate := strings.TrimSpace(string(out))
	if _, err := r.git(ctx, recoveryReadEnv(), "cat-file", "-e", candidate+"^{commit}"); err != nil {
		return fmt.Errorf("verify recovery candidate in the shared object database: %w", err)
	}
	if res.duplicates > 0 {
		res.result.Summary = fmt.Sprintf("Some changes are already upstream. Pushing would keep the original commit messages but add empty commits (%d).", res.duplicates) + "\n\n" + res.result.Summary
		res.result.Summary = strings.TrimSpace(res.result.Summary)
	}
	if len(res.result.Hunks) == 0 && res.duplicates == 0 {
		res.result.State = "clean"
	} else {
		res.result.State = "review"
		res.result.Tests = "not_run"
		res.summarizeManualEdits()
		if res.result.Summary == "" {
			res.result.Summary = "The conflicting changes were resolved in an isolated checkout."
		}
		if res.opts.Check != nil {
			status, message := res.opts.Check(ctx, wt.path, res.result.RemoteOID, candidate)
			if status == "passed" || status == "failed" || status == "not_run" {
				res.result.Tests = status
			}
			res.result.TestMessage = message
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	res.result.CandidateOID = candidate
	return nil
}

type recoveryWorktree struct {
	path string
	dir  string
	env  map[string]string
}

func recoveryReadEnv() map[string]string {
	return map[string]string{"GIT_NO_REPLACE_OBJECTS": "1", "GIT_NO_LAZY_FETCH": "1"}
}

// recoveryIsolatedEnv ignores configuration outside the private Git repository.
func recoveryIsolatedEnv() map[string]string {
	env := recoveryReadEnv()
	env["GIT_CONFIG_NOSYSTEM"] = "1"
	env["GIT_CONFIG_GLOBAL"] = os.DevNull
	env["GIT_CONFIG_COUNT"] = "0"
	env["GIT_CONFIG_PARAMETERS"] = ""
	env["GIT_ATTR_NOSYSTEM"] = "1"
	return env
}

func (r *Repository) openRecoveryWorktree(ctx context.Context, dir, remote string) (*recoveryWorktree, error) {
	objects, format, name, email, err := r.recoveryWorktreeSettings(ctx)
	if err != nil {
		return nil, err
	}
	// Worktree commands share only objects with the source repository. A
	// private Git config prevents even locally configured external hooks,
	// merge drivers, clean/smudge filters, and fsmonitor from running.
	wt := &recoveryWorktree{path: filepath.Join(dir, "checkout"), dir: dir, env: recoveryIsolatedEnv()}
	wt.env["GIT_COMMITTER_NAME"], wt.env["GIT_COMMITTER_EMAIL"] = name, email
	gitDir := filepath.Join(dir, "repo")
	if _, err := runGitAt(ctx, dir, wt.env, "init", "--bare", "--template=", "--object-format="+format, gitDir); err != nil {
		return nil, fmt.Errorf("initialize isolated recovery repository: %w", err)
	}
	// The alternate makes Git commands from the optional check callback able
	// to read the pinned history and the candidate without special env vars.
	if err := os.WriteFile(filepath.Join(gitDir, "objects", "info", "alternates"), []byte(objects+"\n"), 0600); err != nil {
		return nil, fmt.Errorf("link recovery object database: %w", err)
	}
	wt.env["GIT_OBJECT_DIRECTORY"] = objects
	if _, err := wt.gitAt(ctx, gitDir, "worktree", "add", "--detach", "--no-checkout", "--", wt.path, remote); err != nil {
		return nil, fmt.Errorf("create detached recovery checkout: %w", err)
	}
	if _, err := wt.git(ctx, "reset", "--hard", remote, "--"); err != nil {
		return nil, fmt.Errorf("materialize detached recovery checkout: %w", err)
	}
	return wt, nil
}

func (r *Repository) recoveryWorktreeSettings(ctx context.Context) (objects, format, name, email string, err error) {
	env := recoveryReadEnv()
	raw, err := r.git(ctx, env, "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return "", "", "", "", fmt.Errorf("locate shared object database: %w", err)
	}
	objects = strings.TrimSuffix(string(raw), "\n")
	if !filepath.IsAbs(objects) || strings.ContainsAny(objects, "\r\n") {
		return "", "", "", "", recoveryBlocked("The repository has an unsupported object database path.")
	}
	raw, err = r.git(ctx, env, "rev-parse", "--show-object-format")
	if err != nil {
		return "", "", "", "", fmt.Errorf("read repository object format: %w", err)
	}
	rawIdent, err := r.git(ctx, env, "var", "GIT_COMMITTER_IDENT")
	if err != nil {
		return "", "", "", "", classifyGitError("read Git committer identity", err)
	}
	name, rest, ok := strings.Cut(string(rawIdent), " <")
	email, _, closed := strings.Cut(rest, "> ")
	if !ok || !closed {
		return "", "", "", "", fmt.Errorf("Git returned an invalid committer identity")
	}
	return objects, strings.TrimSpace(string(raw)), name, email, nil
}

func (wt *recoveryWorktree) git(ctx context.Context, args ...string) ([]byte, error) {
	return wt.gitAt(ctx, wt.path, args...)
}

func (wt *recoveryWorktree) gitAt(ctx context.Context, cwd string, args ...string) ([]byte, error) {
	flags := []string{
		"-c", "core.hooksPath=" + filepath.Join(wt.dir, "no-hooks"),
		"-c", "core.attributesFile=" + os.DevNull,
		"-c", "core.protectHFS=true", "-c", "core.protectNTFS=true",
		"-c", "core.fsmonitor=false", "-c", "rerere.enabled=false",
		"-c", "rebase.updateRefs=false", "-c", "submodule.recurse=false",
		"-c", "gc.auto=0", "-c", "maintenance.auto=false", "-c", "protocol.allow=never",
	}
	return runGitAt(ctx, cwd, wt.env, append(flags, args...)...)
}

func (wt *recoveryWorktree) commits(ctx context.Context, head, remote string) ([]string, error) {
	base, err := wt.git(ctx, "merge-base", "--all", head, remote)
	if err != nil || len(strings.Fields(string(base))) != 1 {
		if err != nil && !recoveryExitStatus(err, 1) {
			return nil, fmt.Errorf("find recovery merge base: %w", err)
		}
		return nil, recoveryBlocked("Recovery requires one common ancestor with the remote branch.")
	}
	rangeArg := remote + ".." + head
	out, err := wt.git(ctx, "rev-list", "--reverse", "--topo-order", "--parents", fmt.Sprintf("--max-count=%d", maxRecoveryCommits+1), rangeArg, "--")
	if err != nil {
		return nil, fmt.Errorf("list local commits to replay: %w", err)
	}
	lines := strings.FieldsFunc(strings.TrimSpace(string(out)), func(r rune) bool { return r == '\n' })
	if len(lines) > maxRecoveryCommits {
		return nil, recoveryBlocked("Too many local commits to replay in recovery.")
	}
	commits := make([]string, 0, len(lines))
	parent := strings.TrimSpace(string(base))
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) != 2 || fields[1] != parent {
			return nil, recoveryBlocked("Recovery supports only a linear series of local commits since the branch diverged.")
		}
		parent = fields[0]
		commits = append(commits, parent)
	}
	if len(commits) == 0 || parent != head {
		return nil, recoveryBlocked("No linear series of local commits can be replayed onto the remote branch.")
	}
	return commits, nil
}

func (wt *recoveryWorktree) checkRecoverySignatures(ctx context.Context, commits []string) error {
	for _, oid := range commits {
		raw, err := wt.git(ctx, "cat-file", "commit", oid)
		if err != nil {
			return fmt.Errorf("inspect replay commit headers: %w", err)
		}
		headers, _, _ := strings.Cut(string(raw), "\n\n")
		for line := range strings.SplitSeq(headers, "\n") {
			if strings.HasPrefix(line, "gpgsig ") || strings.HasPrefix(line, "gpgsig-sha256 ") {
				return recoveryBlocked("Local history contains signed commits. Rebase manually to preserve your signing policy.")
			}
		}
	}
	return nil
}

func validRecoveryObjectID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

type recoveryExitCoder interface{ ExitCode() int }

func recoveryExitStatus(err error, code int) bool {
	var exit recoveryExitCoder
	return errors.As(err, &exit) && exit.ExitCode() == code
}

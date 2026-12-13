package gitcommit

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

func (r *Repository) recoveryCommitExists(ctx context.Context, oid string) bool {
	if !validRecoveryObjectID(oid) {
		return false
	}
	out, err := r.git(ctx, recoveryReadEnv(), "rev-parse", "--verify", "--end-of-options", oid+"^{commit}")
	return err == nil && strings.TrimSpace(string(out)) == oid
}

func (r *Repository) recoveryCounts(ctx context.Context, local, remote string) (int, int, error) {
	if !r.recoveryCommitExists(ctx, local) || !r.recoveryCommitExists(ctx, remote) {
		return 0, 0, fmt.Errorf("the local and remote commit objects could not be verified")
	}
	out, err := r.git(ctx, recoveryReadEnv(), "rev-list", "--left-right", "--count", local+"..."+remote)
	if err != nil {
		return 0, 0, err
	}
	var ahead, behind int
	fields := strings.Fields(string(out))
	if len(fields) == 2 {
		ahead, err = strconv.Atoi(fields[0])
		if err == nil {
			behind, err = strconv.Atoi(fields[1])
		}
		if err == nil && ahead >= 0 && behind >= 0 {
			return ahead, behind, nil
		}
	}
	return 0, 0, fmt.Errorf("could not read the divergence counts")
}

func (r *Repository) verifyRecoveryHistory(ctx context.Context, src Recovery, previousTip string) error {
	shallow, err := r.git(ctx, nil, "rev-parse", "--is-shallow-repository")
	if err != nil || strings.TrimSpace(string(shallow)) != "false" {
		return typed(ErrUnsupportedOperation, "Recovery requires a complete, non-shallow Git history", err)
	}
	if exists, err := r.anyRecoveryGitPath(ctx, "info/grafts"); err != nil || exists {
		return typed(ErrUnsupportedOperation, "Recovery cannot verify repositories with grafted history", err)
	}
	ahead, behind, err := r.recoveryCounts(ctx, src.HeadOID, src.RemoteOID)
	if err != nil || ahead == 0 || behind == 0 || ahead != src.Ahead || behind != src.Behind {
		return typed(ErrStale, "The local and remote divergence could not be verified", err)
	}
	if previousTip != "" && !r.recoveryAncestor(ctx, previousTip, src.RemoteOID) {
		return typed(ErrUnsupportedOperation, "The push branch appears to have been rewritten; reconcile its history manually before pushing", nil)
	}
	base, err := r.git(ctx, recoveryReadEnv(), "merge-base", "--all", src.HeadOID, src.RemoteOID)
	if err != nil || len(strings.Fields(string(base))) != 1 {
		return typed(ErrUnsupportedOperation, "The branches do not have a single common ancestor; reconcile their history manually", err)
	}
	if !r.recoveryLinear(ctx, src.RemoteOID, src.HeadOID) {
		return typed(ErrUnsupportedOperation, "Local history contains merge commits or could not be verified; recover manually to preserve its topology", nil)
	}
	return r.verifyRecoveryReflog(ctx, src, previousTip)
}

func (r *Repository) verifyRecoveryReflog(ctx context.Context, src Recovery, previousTip string) error {
	out, err := r.git(ctx, recoveryReadEnv(), "reflog", "show", "-n", "32", "--format=%H", "refs/heads/"+src.Branch)
	if err != nil {
		return typed(ErrUnsupportedOperation, "The local branch's recent history could not be verified", err)
	}
	// A normal divergence never contained the missing remote tip. If the
	// branch had it and then lost it, auto-replay could duplicate an amended
	// published commit or undo an intentional local rewind. This is evidence
	// when the reflog retains it, not proof that no older rewrite occurred.
	tips := []string{src.RemoteOID}
	if previousTip != "" && previousTip != src.RemoteOID && !r.recoveryAncestor(ctx, previousTip, src.HeadOID) {
		tips = append(tips, previousTip)
	}
	for _, tip := range tips {
		hadTip, err := r.recoveryReflogContained(ctx, strings.Fields(string(out)), tip)
		if err != nil || hadTip {
			return typed(ErrUnsupportedOperation, "The local branch may have rewritten published commits; reconcile its history manually before pushing", err)
		}
	}
	return nil
}

func (r *Repository) recoveryReflogContained(ctx context.Context, entries []string, tip string) (bool, error) {
	args := []string{"rev-list", "--max-count=1", "--ancestry-path", "^" + tip}
	for _, oid := range entries {
		if oid == tip {
			return true, nil
		}
		if !validRecoveryObjectID(oid) {
			return false, fmt.Errorf("the local branch reflog contains an invalid commit ID")
		}
		args = append(args, oid)
	}
	if len(entries) == 0 {
		return false, nil
	}
	// With a single excluded tip, --ancestry-path selects its descendants
	// across every historical branch tip in one graph walk.
	out, err := r.git(ctx, recoveryReadEnv(), args...)
	return len(out) > 0, err
}

func (r *Repository) recoveryAncestor(ctx context.Context, base, tip string) bool {
	if !r.recoveryCommitExists(ctx, base) || !r.recoveryCommitExists(ctx, tip) {
		return false
	}
	_, err := r.git(ctx, recoveryReadEnv(), "merge-base", "--is-ancestor", base, tip)
	return err == nil
}

func (r *Repository) recoveryLinear(ctx context.Context, base, tip string) bool {
	out, err := r.git(ctx, recoveryReadEnv(), "rev-list", "--max-count=1", "--min-parents=2", base+".."+tip)
	return err == nil && len(out) == 0
}

func (r *Repository) verifyRecoveryCandidate(ctx context.Context, src Recovery) error {
	if src.CandidateOID == src.RemoteOID || !r.recoveryAncestor(ctx, src.RemoteOID, src.CandidateOID) || !r.recoveryLinear(ctx, src.RemoteOID, src.CandidateOID) {
		return typed(ErrStale, "The approved candidate is not an available linear extension of the exact reviewed remote tip", nil)
	}
	out, err := r.git(ctx, recoveryReadEnv(), "diff-tree", "--raw", "-r", "--no-renames", "--ignore-submodules=none", "-z", src.HeadOID, src.CandidateOID, "--")
	if err != nil {
		return typed(ErrStale, "The approved candidate's tree could not be verified", err)
	}
	// Do not re-point nested submodule checkouts as a side effect of adopting
	// the main branch. A differing gitlink needs explicit manual handling.
	records := strings.Split(string(out), "\x00")
	for i := 0; i+1 < len(records); i += 2 {
		parts := strings.Fields(records[i])
		if len(parts) != 5 || parts[0] == ":160000" || parts[1] == "160000" {
			return typed(ErrUnsupportedOperation, "The approved candidate changes a submodule or has an unsupported tree change; recover manually", nil)
		}
	}
	return nil
}

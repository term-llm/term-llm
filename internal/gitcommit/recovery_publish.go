package gitcommit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
)

const errPushRejected ErrorKind = "push_rejected"

func (r *Repository) pushReviewed(ctx context.Context, plan PublishPlan, branch, lease, previousTip string, recoverPush bool) (PublishResult, error) {
	result := PublishResult{Branch: branch}
	if recoverPush {
		result.HeadOID = plan.HeadOID
	}
	args := []string{"-c", "remote." + plan.Remote + ".mirror=false", "push", "--porcelain", "--no-force", "--no-follow-tags", "--recurse-submodules=no"}
	var env map[string]string
	if previousTip != "" {
		if _, _, err := r.recoveryRemote(ctx, plan); err != nil {
			return result, typed(ErrStale, "The push destination could not be verified; the recovered commit is local", err)
		}
		env = recoveryReadEnv()
	}
	if lease != "" {
		args = append(args, lease)
	}
	refspec := plan.HeadOID + ":refs/heads/" + branch
	out, err := r.runPublishCommandWithEnv(ctx, env, "git", append(args, "--", plan.URL, refspec)...)
	if err == nil {
		result.Pushed = true
		// A PR operation already validated its chosen base; allow retry if
		// the subsequent GitHub request fails after pushing the branch.
		result.HasPRChanges = !recoverPush || r.hasPRChanges(ctx, plan)
		return result, nil
	}
	if recoverPush && nonFastForwardStatus(out, refspec) {
		result.Recovery = r.rejectedPushRecovery(ctx, plan, previousTip)
		message := "The remote branch rejected this push as non-fast-forward. Refresh the destination before retrying."
		if result.Recovery != nil {
			message = "The local and remote branches have diverged; review the available push recovery options."
			if result.Recovery.State == "blocked" {
				message = result.Recovery.Summary
			}
		}
		return result, typed(errPushRejected, message, nil)
	}
	// The remote may have updated the ref before a connection was lost.
	return result, typed(ErrUncertain, "Push could not be confirmed; check the remote before retrying. "+err.Error(), err)
}

// Only a client-side porcelain rejection for the one requested ref is evidence
// of non-fast-forward. In particular, remote hooks control stderr and remote
// rejection reasons and may mention those words for unrelated failures.
func nonFastForwardStatus(out []byte, refspec string) bool {
	prefix := "!\t" + refspec + "\t[rejected] "
	for _, line := range strings.Split(string(out), "\n") {
		switch strings.TrimSuffix(line, "\r") {
		case prefix + "(non-fast-forward)", prefix + "(fetch first)":
			return true
		}
	}
	return false
}

func recoveryPlanHash(plan PublishPlan) string {
	data, _ := json.Marshal(plan) // PublishPlan contains only strings.
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}

func (r *Repository) rejectedPushRecovery(ctx context.Context, plan PublishPlan, previousTip string) *Recovery {
	if previousTip == "" {
		previousTip = r.knownPushTip(ctx, plan)
	}
	tip, err := r.fetchRecoveryTip(ctx, plan)
	if err != nil {
		return nil
	}
	ahead, behind, err := r.recoveryCounts(ctx, plan.HeadOID, tip)
	if err != nil || ahead == 0 || behind == 0 {
		return nil
	}
	src := &Recovery{
		State: "behind", Branch: plan.Branch, Remote: plan.Remote, Target: plan.Target,
		HeadOID: plan.HeadOID, RemoteOID: tip, PlanHash: recoveryPlanHash(plan), Ahead: ahead, Behind: behind,
	}
	if err := r.verifyRecoveryHistory(ctx, *src, previousTip); err != nil {
		src.State, src.Summary = "blocked", err.Error()
	}
	return src
}

// ValidateRecovery checks the server-owned snapshot without changing the live
// index, worktree, local branch, or remote branch.
func (r *Repository) ValidateRecovery(ctx context.Context, src Recovery) error {
	release, err := r.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	_, err = r.validateRecoveryUnlocked(ctx, src)
	return err
}

func (r *Repository) validateRecoveryUnlocked(ctx context.Context, src Recovery) (PublishPlan, error) {
	switch src.State {
	case "behind", "review", "clean", "question", "manual":
	default:
		return PublishPlan{}, typed(ErrUnsupportedOperation, "This recovery snapshot is not actionable", nil)
	}
	plan, err := r.verifyRecoveryCheckout(ctx, src)
	if err != nil {
		return plan, err
	}
	if err := r.verifyRecoveryHistory(ctx, src, r.knownPushTip(ctx, plan)); err != nil {
		return plan, err
	}
	if src.CandidateOID != "" {
		if err := r.verifyRecoveryCandidate(ctx, src); err != nil {
			return plan, err
		}
	}
	remoteOID, err := r.readRecoveryTip(ctx, plan)
	if err != nil || remoteOID != src.RemoteOID {
		return plan, typed(ErrStale, "The push destination changed or its tip could not be verified; start recovery again", err)
	}
	// Do not use local checks from before the network request to authorize a
	// worktree operation. External Git processes do not use our coordinator.
	return r.verifyRecoveryCheckout(ctx, src)
}

func (r *Repository) verifyRecoveryCheckout(ctx context.Context, src Recovery) (PublishPlan, error) {
	live, err := Open(ctx, r.root)
	if err != nil || live.checkoutID != r.checkoutID {
		return PublishPlan{}, typed(ErrStale, "The original checkout is no longer available", err)
	}
	plan, err := r.publishPlan(ctx, false)
	if err != nil || plan.Branch != src.Branch || plan.HeadOID != src.HeadOID || plan.Remote != src.Remote || plan.Target != src.Target || recoveryPlanHash(plan) != src.PlanHash {
		return plan, typed(ErrStale, "The checkout, branch, commit, or push destination changed; start recovery again", err)
	}
	if src.CandidateOID != "" {
		if err := r.verifyRecoverySigningPolicy(ctx, src); err != nil {
			return plan, err
		}
	}
	if err := r.verifyRecoveryClean(ctx, src); err != nil {
		return plan, err
	}
	return plan, nil
}

// PublishRecovery finalizes any required signatures on the approved trees,
// installs the result locally, then attempts one non-forced push of that OID.
func (r *Repository) PublishRecovery(ctx context.Context, src Recovery) (PublishResult, error) {
	result := PublishResult{Branch: src.Target}
	if !src.CanApprove() && (src.State != "clean" || src.CandidateOID == "") {
		return result, typed(ErrUnsupportedOperation, "A completed recovery candidate is required before publishing", nil)
	}
	release, err := r.acquire(ctx)
	if err != nil {
		return result, err
	}
	defer release()
	plan, err := r.validateRecoveryUnlocked(ctx, src)
	if err != nil {
		return result, err
	}
	if src.SigningPolicy != "" {
		signed, err := r.signRecovery(ctx, src)
		if err != nil {
			// A locked or unavailable signer shouldn't discard reviewed edits.
			// Retrying requires another approval and the same freshness checks.
			if src.State == "review" && IsKind(err, ErrSigning) {
				result.Recovery = &src
			}
			return result, err
		}
		src.CandidateOID = signed
		// Signing may wait on an agent. Check both tips again before adoption.
		if _, err := r.validateRecoveryUnlocked(ctx, src); err != nil {
			return result, err
		}
	}
	if err := r.adoptRecovery(ctx, src); err != nil {
		if IsKind(err, ErrUncertain) {
			result.HeadOID = r.recoveryActualHead(context.WithoutCancel(ctx))
		}
		return result, err
	}
	plan.HeadOID = src.CandidateOID
	result.HeadOID = plan.HeadOID
	src.HeadOID, src.PlanHash = plan.HeadOID, recoveryPlanHash(plan)
	if _, err := r.verifyRecoveryCheckout(ctx, src); err != nil {
		if head := r.recoveryActualHead(context.WithoutCancel(ctx)); validRecoveryObjectID(head) {
			result.HeadOID = head
		}
		return result, err
	}
	return r.pushReviewed(ctx, plan, src.Target, "", src.RemoteOID, true)
}

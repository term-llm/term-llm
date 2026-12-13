package gitcommit

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"time"
)

// Use a per-command remote distinct from the fetch remote. Reject a second URL
// rewrite, rather than obtaining the recovery tip from a different repository
// from the one reviewed for push. This also avoids remote-specific fetch config.
func (r *Repository) recoveryRemote(ctx context.Context, plan PublishPlan) (name string, options []string, err error) {
	if err := r.verifyRecoveryPushURL(ctx, plan.URL); err != nil {
		return "", nil, err
	}
	name = "term-llm-recovery-" + strings.ToLower(rand.Text())
	options = []string{"-c", "remote." + name + ".url=" + plan.URL}
	args := append(append([]string(nil), options...), "ls-remote", "--get-url", "--", name)
	out, err := r.git(ctx, nil, args...)
	if err != nil || strings.TrimSpace(string(out)) != plan.URL {
		return "", nil, fmt.Errorf("the effective push destination cannot be resolved unambiguously for recovery")
	}
	return name, options, nil
}

// Validate how Git interprets the verbatim destination passed by pushReviewed.
// Normally it is a literal URL, but it could coincide with a named remote or
// match a second pushInsteadOf rewrite after PublishPlan resolved it once.
func (r *Repository) verifyRecoveryPushURL(ctx context.Context, url string) error {
	ambiguous := fmt.Errorf("the effective push destination cannot be resolved unambiguously for recovery")
	out, err := r.git(ctx, nil, "remote", "get-url", "--push", "--all", "--", url)
	if err == nil {
		if strings.TrimSpace(string(out)) == url {
			return nil
		}
		return ambiguous
	}
	// Do not assume command-scoped remotes are visible to remote get-url.
	for _, key := range []string{"url", "pushurl"} {
		if _, err := r.git(ctx, nil, "config", "--get-all", "remote."+url+"."+key); err == nil {
			return ambiguous
		}
	}
	out, err = r.git(ctx, nil, "config", "--null", "--get-regexp", `^url\..*\.pushinsteadof$`)
	if err != nil && !recoveryExitStatus(err, 1) {
		return ambiguous
	}
	// Reject a matching rewrite to a different destination rather than guessing
	// which configuration Git would use. The fetch-side insteadOf check is
	// delegated to Git's ls-remote --get-url above.
	for _, record := range strings.Split(string(out), "\x00") {
		key, prefix, ok := strings.Cut(record, "\n")
		if ok && strings.HasPrefix(url, prefix) {
			base := strings.TrimSuffix(strings.TrimPrefix(key, "url."), ".pushinsteadof")
			if base+strings.TrimPrefix(url, prefix) != url {
				return ambiguous
			}
		}
	}
	return nil
}

func (r *Repository) fetchRecoveryTip(ctx context.Context, plan PublishPlan) (string, error) {
	name, args, err := r.recoveryRemote(ctx, plan)
	if err != nil {
		return "", err
	}
	ref := "refs/term-llm/" + name
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, _ = r.git(cleanup, nil, "update-ref", "-d", ref)
	}()
	args = append(args, "fetch", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules", "--no-auto-maintenance", "--no-prune", "--no-prune-tags", "--refmap=", "--", name, "refs/heads/"+plan.Target+":"+ref)
	if _, err := r.runPublishCommand(ctx, "git", args...); err != nil {
		return "", err
	}
	out, err := r.git(ctx, nil, "rev-parse", "--verify", ref)
	return strings.TrimSpace(string(out)), err
}

func (r *Repository) readRecoveryTip(ctx context.Context, plan PublishPlan) (string, error) {
	name, args, err := r.recoveryRemote(ctx, plan)
	if err != nil {
		return "", err
	}
	ref := "refs/heads/" + plan.Target
	args = append(args, "ls-remote", "--exit-code", "--refs", "--", name, ref)
	out, err := r.runPublishCommand(ctx, "git", args...)
	if err != nil {
		return "", err
	}
	oid, gotRef, ok := strings.Cut(strings.TrimSuffix(string(out), "\n"), "\t")
	if !ok || gotRef != ref || !validRecoveryObjectID(oid) {
		return "", fmt.Errorf("the push destination did not advertise exactly the expected branch")
	}
	return oid, nil
}

// A remote-tracking ref is evidence of a force-push only when its fetch
// destination and ref mapping actually match the push destination.
func (r *Repository) knownPushTip(ctx context.Context, plan PublishPlan) string {
	out, err := r.git(ctx, nil, "remote", "get-url", "--all", plan.Remote)
	if err != nil || strings.TrimSpace(string(out)) != plan.URL {
		return ""
	}
	ref := "refs/heads/" + plan.Target
	branch := "refs/heads/" + plan.Branch
	out, _ = r.git(ctx, nil, "for-each-ref", "--count=1", "--format=%(refname)%09%(upstream:remotename)%09%(upstream:remoteref)%09%(upstream)", branch)
	fields := strings.Split(strings.TrimSuffix(string(out), "\n"), "\t")
	if len(fields) == 4 && fields[0] == branch && fields[1] == plan.Remote && fields[2] == ref {
		return r.recoveryTrackingOID(ctx, fields[3])
	}
	// No configured upstream is required for the usual remote-tracking map.
	out, _ = r.git(ctx, nil, "config", "--get-all", "remote."+plan.Remote+".fetch")
	if strings.TrimPrefix(strings.TrimSpace(string(out)), "+") == "refs/heads/*:refs/remotes/"+plan.Remote+"/*" {
		return r.recoveryTrackingOID(ctx, "refs/remotes/"+plan.Remote+"/"+plan.Target)
	}
	return ""
}

func (r *Repository) recoveryTrackingOID(ctx context.Context, ref string) string {
	if ref == "" {
		return ""
	}
	out, _ := r.git(ctx, nil, "rev-parse", "--verify", "--end-of-options", ref)
	return strings.TrimSpace(string(out))
}

package gitcommit

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
)

// Only the digest is persisted in the proposal. Git resolves the actual key,
// signing program and format in the original checkout, never in the preview.
func (r *Repository) recoverySigningPolicy(ctx context.Context) (string, error) {
	out, err := r.git(ctx, recoveryReadEnv(), "config", "--bool", "--get", "commit.gpgSign")
	if recoveryExitStatus(err, 1) || err == nil && strings.TrimSpace(string(out)) == "false" {
		return "", nil
	}
	if err != nil || strings.TrimSpace(string(out)) != "true" {
		return "", typed(ErrSigning, "Could not read Git's commit signing setting.", err)
	}
	settings, err := r.git(ctx, recoveryReadEnv(), "config", "--null", "--get-regexp", `^(commit\.gpgsign|user\.(name|email|signingkey)|gpg\..*)$`)
	if err != nil {
		return "", typed(ErrSigning, "Could not read Git's signing configuration.", err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(settings)), nil
}

func (r *Repository) verifyRecoverySigningPolicy(ctx context.Context, src Recovery) error {
	policy, err := r.recoverySigningPolicy(ctx)
	if err != nil {
		return err
	}
	if policy != src.SigningPolicy {
		return typed(ErrStale, "Git signing settings changed. Start again with Push.", nil)
	}
	return nil
}

// Sign only at the publication boundary, after approval for a conflict. Each
// signature changes the commit ID, so the next commit must name the signed
// parent. No checkout, index, branch or ref changes are needed for this step.
func (r *Repository) signRecovery(ctx context.Context, src Recovery) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, commitTimeout)
	defer cancel()
	out, err := r.git(ctx, recoveryReadEnv(), "rev-list", "--reverse", src.RemoteOID+".."+src.CandidateOID, "--")
	commits := strings.Fields(string(out))
	if err != nil || len(commits) == 0 || len(commits) > maxRecoveryCommits || len(commits) != src.Ahead {
		return "", typed(ErrStale, "Could not confirm the reviewed commits for signing.", err)
	}
	previous, parent := src.RemoteOID, src.RemoteOID
	for _, oid := range commits {
		if err := r.verifyRecoverySigningPolicy(ctx, src); err != nil {
			return "", err
		}
		parent, err = r.signRecoveryCommit(ctx, oid, previous, parent)
		if err != nil {
			return "", typed(ErrSigning, "Git couldn’t sign the rebased commits. Check your Git signer and try again. Nothing was pushed.", err)
		}
		previous = oid
	}
	return parent, nil
}

func (r *Repository) signRecoveryCommit(ctx context.Context, oid, previous, parent string) (string, error) {
	env := recoveryReadEnv()
	raw, err := r.git(ctx, env, "cat-file", "commit", oid)
	if err != nil {
		return "", err
	}
	headers, message, ok := strings.Cut(string(raw), "\n\n")
	lines := strings.Split(headers, "\n")
	if !ok || len(lines) != 4 || lines[1] != "parent "+previous {
		return "", fmt.Errorf("unexpected recovery commit headers")
	}
	tree, ok := strings.CutPrefix(lines[0], "tree ")
	if !ok || !validRecoveryObjectID(tree) || !recoveryIdentity(env, "author", lines[2]) || !recoveryIdentity(env, "committer", lines[3]) {
		return "", fmt.Errorf("invalid recovery commit metadata")
	}
	// commit-tree reads the exact message from stdin; -S explicitly asks Git
	// to use its configured signer. A failure must never retry unsigned.
	out, err := r.runPublishCommandInput(ctx, env, strings.NewReader(message), "git", "-c", "i18n.commitEncoding=UTF-8", "commit-tree", tree, "-p", parent, "-S")
	signed := strings.TrimSpace(string(out))
	if err != nil {
		return "", fmt.Errorf("sign recovery commit: %w", err)
	}
	if !validRecoveryObjectID(signed) {
		return "", fmt.Errorf("invalid signed commit ID")
	}
	actual, err := r.git(ctx, env, "cat-file", "commit", signed)
	if err != nil {
		return "", err
	}
	lines[1] = "parent " + parent
	if !matchesSignedRecovery(string(actual), strings.Join(lines, "\n"), message) {
		return "", fmt.Errorf("signed commit did not match the reviewed content")
	}
	return signed, nil
}

func recoveryIdentity(env map[string]string, role, line string) bool {
	ident, ok := strings.CutPrefix(line, role+" ")
	name, rest, emailStart := strings.Cut(ident, " <")
	email, date, emailEnd := strings.Cut(rest, "> ")
	if !ok || !emailStart || !emailEnd || date == "" {
		return false
	}
	prefix := "GIT_" + strings.ToUpper(role)
	env[prefix+"_NAME"], env[prefix+"_EMAIL"], env[prefix+"_DATE"] = name, email, "@"+date
	return true
}

// The only addition to the expected headers must be Git's signature. Compare
// every tree, author, timestamp, new parent and message, not just the final tree.
func matchesSignedRecovery(raw, expected, message string) bool {
	headers, body, ok := strings.Cut(raw, "\n\n")
	sig, found := strings.CutPrefix(headers, expected+"\n")
	if !ok || !found || body != message {
		return false
	}
	first, rest, _ := strings.Cut(sig, "\n")
	key, armor, _ := strings.Cut(first, " ")
	if (key != "gpgsig" && key != "gpgsig-sha256") || !strings.HasPrefix(armor, "-----BEGIN ") || !strings.HasSuffix(rest, "\n "+strings.Replace(armor, "BEGIN", "END", 1)) {
		return false
	}
	for line := range strings.SplitSeq(rest, "\n") {
		if !strings.HasPrefix(line, " ") {
			return false
		}
	}
	return true
}

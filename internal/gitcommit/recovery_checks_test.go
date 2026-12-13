package gitcommit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRecoveryChecks(t *testing.T) {
	t.Parallel()
	r := repoTest(t)
	base := gitTest(t, r.root, "rev-parse", "HEAD")
	writeTest(t, r.root, "base.txt", "candidate\n")
	gitTest(t, r.root, "commit", "-am", "change")
	candidate := gitTest(t, r.root, "rev-parse", "HEAD")
	for _, tc := range []struct {
		name   string
		argv   []string
		status string
	}{
		{"disabled", nil, "not_run"},
		{"pass", []string{"git", "diff", "--quiet", candidate}, "passed"},
		{"fail", []string{"git", "diff", "--quiet", base}, "failed"},
		{"unavailable", []string{filepath.Join(t.TempDir(), "not-installed")}, "failed"},
		{"changed by command", []string{"git", "restore", "--source=" + base, "--", "base.txt"}, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, msg := RecoveryChecks(tc.argv)(t.Context(), r.root, base, candidate)
			if status != tc.status || (status != "passed" && msg == "") {
				t.Fatalf("checks: %s %s", status, msg)
			}
		})
	}
	if out, err := os.ReadFile(filepath.Join(r.root, "base.txt")); err != nil || strings.TrimSpace(string(out)) != "base" {
		t.Fatalf("expected last command to change tracked file: %s %v", out, err)
	}
}

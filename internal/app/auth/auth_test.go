package auth

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/cli"
	"github.com/term-llm/term-llm/internal/credentials"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestFormatExpiry(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		unix    int64
		expired bool
		want    string
	}{
		{"no expiry", 0, false, "signed in (no expiry)"},
		{"expired", time.Now().Add(-1 * time.Hour).Unix(), true, "expired (will refresh on next use)"},
		{"future", time.Date(2030, 1, 2, 15, 4, 0, 0, time.UTC).Unix(), false, "signed in; expires 2030-01-02 15:04 UTC"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := formatExpiry(c.unix, c.expired); got != c.want {
				t.Fatalf("formatExpiry = %q, want %q", got, c.want)
			}
		})
	}
}

func TestFormatAuthStatusLine(t *testing.T) {
	t.Parallel()
	line := formatAuthStatusLine("ChatGPT (Codex)", "signed in", "account abc")
	if !strings.Contains(line, "ChatGPT (Codex)") || !strings.Contains(line, "signed in") || !strings.Contains(line, "(account abc)") {
		t.Fatalf("missing parts in %q", line)
	}
	noDetail := formatAuthStatusLine("X", "y", "")
	if strings.Contains(noDetail, "()") {
		t.Fatalf("empty detail should not render parens: %q", noDetail)
	}
}

func TestResolveAuthProviderByArg(t *testing.T) {
	t.Parallel()
	p, err := resolveAuthProvider([]string{"chatgpt"}, "")
	must.NoErr(t, err, "chatgpt")
	if p.id != "chatgpt" {
		t.Fatalf("got %q, want chatgpt", p.id)
	}

	p, err = resolveAuthProvider([]string{"grok"}, "")
	if err != nil || p.id != "grok" {
		t.Fatalf("grok provider = %+v, err %v", p, err)
	}

	// Case-insensitive arg.
	p, err = resolveAuthProvider([]string{"COPILOT"}, "")
	must.NoErr(t, err, "COPILOT")
	if p.id != "copilot" {
		t.Fatalf("got %q, want copilot", p.id)
	}

	// Unknown.
	if _, err := resolveAuthProvider([]string{"bogus"}, ""); err == nil {
		t.Fatal("expected error for unknown provider")
	} else if !strings.Contains(err.Error(), "valid:") {
		t.Fatalf("error should list valid providers, got: %v", err)
	}
}

func TestAuthProviderCompletion(t *testing.T) {
	t.Parallel()
	out, _ := ProviderCompletion(nil, nil, "")
	want := map[string]bool{"chatgpt": true, "grok": true, "copilot": true}
	if len(out) != len(want) {
		t.Fatalf("completion = %v", out)
	}
	for _, id := range out {
		if !want[id] {
			t.Fatalf("unexpected completion id %q", id)
		}
	}
	// Once an arg is set, no more completions.
	out2, _ := ProviderCompletion(nil, []string{"chatgpt"}, "")
	if len(out2) != 0 {
		t.Fatalf("expected no completions after arg, got %v", out2)
	}
}

func TestRunAuthLogoutNoCredentials(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	cmd := &cli.Command{}
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stdout)

	must.NoErr(t, RunLogout(cmd, []string{"chatgpt"}), "logout with no creds should not error")
	if !strings.Contains(stdout.String(), "No ChatGPT (Codex) credentials stored.") {
		t.Fatalf("unexpected output: %q", stdout.String())
	}
}

func TestRunAuthLogoutClearsCredentials(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)

	creds := &credentials.ChatGPTCredentials{
		AccessToken:  "tok",
		RefreshToken: "ref",
		ExpiresAt:    time.Now().Add(1 * time.Hour).Unix(),
		AccountID:    "acct-1",
	}
	must.NoErr(t, credentials.SaveChatGPTCredentials(creds), "save")
	credPath := filepath.Join(dir, "term-llm", "chatgpt_oauth.json")
	must.NoErr(t, must.ErrOf(os.Stat(credPath)), "creds file should exist before logout")

	cmd := &cli.Command{}
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stdout)

	must.NoErr(t, RunLogout(cmd, []string{"chatgpt"}), "logout")
	if !strings.Contains(stdout.String(), "Cleared ChatGPT (Codex) credentials.") {
		t.Fatalf("unexpected output: %q", stdout.String())
	}
	if _, err := os.Stat(credPath); !os.IsNotExist(err) {
		t.Fatalf("creds file should be removed after logout, stat err = %v", err)
	}
}

func isolateGrokCmdTestEnv(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
}

func TestRunAuthLogoutGrokUnreadableStillClearsLocally(t *testing.T) {
	isolateGrokCmdTestEnv(t)
	root := os.Getenv("XDG_CONFIG_HOME")
	dir := filepath.Join(root, "term-llm")
	must.NoErr(t, os.MkdirAll(dir, 0o700))
	path := filepath.Join(dir, "grok_oauth.json")
	must.NoErr(t, os.WriteFile(path, []byte("not-json"), 0o600))
	cmd := &cli.Command{}
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	must.NoErr(t, RunLogout(cmd, []string{"grok"}))
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("Grok credentials still exist: %v", err)
	}
	if !strings.Contains(stdout.String(), "Cleared Grok Subscription credentials") || !strings.Contains(stderr.String(), "could not revoke") {
		t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func TestRunAuthStatus(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)

	// Pre-seed ChatGPT creds with a known future expiry; leave Copilot blank.
	expires := time.Date(2030, 1, 2, 15, 4, 0, 0, time.UTC).Unix()
	must.NoErr(t, credentials.SaveChatGPTCredentials(&credentials.ChatGPTCredentials{
		AccessToken: "tok",
		ExpiresAt:   expires,
		AccountID:   "acct-xyz",
	}), "save")

	cmd := &cli.Command{}
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stdout)

	must.NoErr(t, RunStatus(cmd, nil), "status")
	out := stdout.String()
	for _, want := range []string{
		"ChatGPT (Codex)",
		"signed in; expires 2030-01-02 15:04 UTC",
		"(account acct-xyz)",
		"Grok Subscription",
		"GitHub Copilot",
		"not signed in",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("status output missing %q\nfull output:\n%s", want, out)
		}
	}
}

func TestRunAuthStatusInvalidStoredFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)

	// Write a malformed creds file so GetChatGPTCredentials returns an error
	// even though Exists() reports true. status should surface it without
	// aborting the whole command.
	credDir := filepath.Join(dir, "term-llm")
	must.NoErr(t, os.MkdirAll(credDir, 0700), "mkdir")
	must.NoErr(t, os.WriteFile(filepath.Join(credDir, "chatgpt_oauth.json"), []byte("not json"), 0600), "write")

	cmd := &cli.Command{}
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stdout)

	must.NoErr(t, RunStatus(cmd, nil), "status")
	out := stdout.String()
	if !strings.Contains(out, "ERROR") {
		t.Fatalf("expected per-provider ERROR line for corrupt creds, got:\n%s", out)
	}
	if !strings.Contains(out, "GitHub Copilot") {
		t.Fatalf("status should still report Copilot even when ChatGPT line errors, got:\n%s", out)
	}
}

func TestCopilotAuthStatusShowsBillingTokenEnv(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GITHUB_TOKEN", "ghp_test")
	t.Setenv("GH_TOKEN", "")

	line, err := copilotAuthStatus()
	must.NoErr(t, err, "copilotAuthStatus")
	for _, want := range []string{"GitHub Copilot", "chat not signed in", "usage via GITHUB_TOKEN"} {
		if !strings.Contains(line, want) {
			t.Fatalf("status line missing %q: %s", want, line)
		}
	}
}

// guard against silent contract drift: each registered provider must
// expose a non-nil hook for every responsibility.
func TestAuthProvidersRegistryComplete(t *testing.T) {
	for _, p := range authProviders() {
		if p.id == "" || p.name == "" {
			t.Fatalf("provider missing id/name: %+v", p)
		}
		if p.exists == nil || p.clear == nil || p.login == nil || p.describe == nil {
			t.Fatalf("provider %q has nil hook", p.id)
		}
	}
}

// sanity check that the JSON shape on disk hasn't drifted from what we
// document in the status output; a future schema change should make this
// test fail loudly.
func TestStoredCredentialsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	orig := &credentials.ChatGPTCredentials{
		AccessToken:  "a",
		RefreshToken: "r",
		ExpiresAt:    1234567890,
		AccountID:    "acct",
	}
	must.NoErr(t, credentials.SaveChatGPTCredentials(orig), "save")
	raw, err := os.ReadFile(filepath.Join(dir, "term-llm", "chatgpt_oauth.json"))
	must.NoErr(t, err, "read")
	var generic map[string]any
	must.NoErr(t, json.Unmarshal(raw, &generic), "unmarshal")
	for _, k := range []string{"access_token", "refresh_token", "expires_at", "account_id"} {
		if _, ok := generic[k]; !ok {
			t.Fatalf("stored creds missing field %q", k)
		}
	}
}

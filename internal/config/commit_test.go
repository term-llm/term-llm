package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestCommitMessageAgentDefaultAndValidation(t *testing.T) {
	if got := (&Config{}).Commit.EffectiveMessageAgent(); got != "commit-message" {
		t.Fatalf("default message agent = %q", got)
	}
	cfg := &Config{Commit: CommitConfig{MessageAgent: "my-writer"}}
	if err := cfg.ValidateCommit(); err != nil || cfg.Commit.EffectiveMessageAgent() != "my-writer" {
		t.Fatalf("custom message agent rejected: %v", err)
	}
	for _, name := range []string{"../escape", "nested/agent", "bad\nname"} {
		if err := (&Config{Commit: CommitConfig{MessageAgent: name}}).ValidateCommit(); err == nil {
			t.Fatalf("unsafe message agent %q accepted", name)
		}
	}
	if got := GetDefaults()["commit.message_agent"]; got != "commit-message" {
		t.Fatalf("schema default = %#v", got)
	}
}

func TestCommitRecoveryTests(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	dir, err := GetConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	data := fmt.Sprintf(`commit:
  recovery_tests:
    - root: %q
      command: [make, test, "arg with space"]
`, root)
	if err = os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Commit.RecoveryTestCommand(root); !reflect.DeepEqual(got, []string{"make", "test", "arg with space"}) {
		t.Fatalf("command: %q", got)
	}
	if got := cfg.Commit.RecoveryTestCommand(filepath.Join(root, "other")); got != nil {
		t.Fatal("inherited trust in nested checkout")
	}
	for _, test := range []RecoveryTest{{Root: ".", Command: []string{"make"}}, {Root: root}, {Root: root, Command: []string{"make", "bad\x00arg"}}} {
		cfg.Commit.RecoveryTests = []RecoveryTest{test}
		if cfg.ValidateCommit() == nil {
			t.Fatalf("accepted invalid test %+v", test)
		}
	}
}

package config

import (
	"fmt"
	"path/filepath"
	"strings"
)

// CommitConfig configures the native commit workflow.
type CommitConfig struct {
	RecoveryTests []RecoveryTest `mapstructure:"recovery_tests" yaml:"recovery_tests,omitempty"`
	MessageAgent  string         `mapstructure:"message_agent" yaml:"message_agent,omitempty"`
}

// EffectiveMessageAgent returns the configured commit agent or the stable default.
func (c CommitConfig) EffectiveMessageAgent() string {
	if name := strings.TrimSpace(c.MessageAgent); name != "" {
		return name
	}
	return "commit-message"
}

// RecoveryTest explicitly trusts one checkout to run a fixed test command
// against proposed resolutions. Never infer this command from repository files.
type RecoveryTest struct {
	Root    string   `mapstructure:"root" yaml:"root"`
	Command []string `mapstructure:"command" yaml:"command"`
}

// RecoveryTestCommand returns argv only for an exact canonical checkout match.
func (c CommitConfig) RecoveryTestCommand(root string) []string {
	for _, test := range c.RecoveryTests {
		if filepath.Clean(test.Root) == root {
			return test.Command
		}
	}
	return nil
}

// ValidateCommit checks the agent lookup name and optional checkout test commands.
func (c *Config) ValidateCommit() error {
	if c == nil {
		return nil
	}
	name := c.Commit.EffectiveMessageAgent()
	if name == "." || name == ".." || strings.ContainsAny(name, "/\\:*?\"<>|\x00\r\n\t") {
		return fmt.Errorf("invalid commit.message_agent %q", name)
	}
	seen := make(map[string]bool)
	for i, test := range c.Commit.RecoveryTests {
		root := filepath.Clean(test.Root)
		if !filepath.IsAbs(root) || seen[root] || strings.ContainsRune(root, 0) {
			return fmt.Errorf("commit.recovery_tests[%d].root must be a unique absolute checkout path", i)
		}
		seen[root] = true
		if len(test.Command) == 0 || len(test.Command) > 64 || strings.TrimSpace(test.Command[0]) == "" {
			return fmt.Errorf("commit.recovery_tests[%d].command requires an executable and at most 64 argv entries", i)
		}
		for _, arg := range test.Command {
			if strings.ContainsRune(arg, 0) || len(arg) > 4096 {
				return fmt.Errorf("invalid argument in commit.recovery_tests[%d].command", i)
			}
		}
	}
	return nil
}

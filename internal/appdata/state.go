package appdata

import (
	"fmt"
	"os"
	"path/filepath"
)

// GetStateDir returns the durable XDG state directory, never the cache directory.
func GetStateDir() (string, error) {
	if root := os.Getenv("XDG_STATE_HOME"); root != "" {
		return filepath.Join(root, "term-llm"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve state home: %w", err)
	}
	return filepath.Join(home, ".local", "state", "term-llm"), nil
}

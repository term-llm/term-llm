package agylogin

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// PurgeLegacyCopies removes only known legacy token copies and keychain
// symlinks, when explicitly requested. It never opens a token/keychain or
// follows a symlink out of the legacy cache. Native agy logins are untouched.
func PurgeLegacyCopies() error {
	cache := strings.TrimSpace(os.Getenv("XDG_CACHE_HOME"))
	if cache == "" {
		var err error
		cache, err = os.UserCacheDir()
		if err != nil {
			return err
		}
	}
	base := filepath.Join(cache, "term-llm", "agy-bin")
	root, err := os.OpenRoot(base)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		paths := []string{filepath.Join(entry.Name(), ".gemini", "antigravity-cli", "antigravity-oauth-token"), filepath.Join(entry.Name(), "Library", "Keychains", "login.keychain-db"), filepath.Join(entry.Name(), "Library", "Keychains", "login.keychain")}
		for i, path := range paths {
			info, err := root.Lstat(path)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return fmt.Errorf("inspect legacy copy: %w", err)
			}
			if i == 0 && !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
				continue
			}
			if i > 0 && info.Mode()&os.ModeSymlink == 0 {
				continue
			}
			if err := root.Remove(path); err != nil {
				return fmt.Errorf("remove legacy copy: %w", err)
			}
		}
	}
	return nil
}

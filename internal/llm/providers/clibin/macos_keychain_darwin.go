//go:build darwin

package clibin

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

var errMacOSLoginKeychainNotFound = errors.New("macOS login keychain not found")

// macOSLoginKeychainPath returns the login keychain database that macOS
// resolves relative to home.
func macOSLoginKeychainPath(home string) (string, error) {
	if home == "" {
		return "", errMacOSLoginKeychainNotFound
	}
	dir := filepath.Join(home, "Library", "Keychains")
	for _, name := range []string{"login.keychain-db", "login.keychain"} {
		path := filepath.Join(dir, name)
		info, err := os.Stat(path)
		if err == nil {
			if info.IsDir() {
				return "", fmt.Errorf("locate macOS login keychain: %s is a directory", path)
			}
			return path, nil
		}
		if !os.IsNotExist(err) {
			return "", fmt.Errorf("locate macOS login keychain: %w", err)
		}
	}
	return "", fmt.Errorf("%w: neither login.keychain-db nor login.keychain exists in %s", errMacOSLoginKeychainNotFound, dir)
}

package agylogin

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPurgeLegacyCopiesDoesNotReadOrFollowLogin(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	profile := filepath.Join(cache, "term-llm", "agy-bin", "profile")
	token := filepath.Join(profile, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	keys := filepath.Join(profile, "Library", "Keychains")
	if err := os.MkdirAll(filepath.Dir(token), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(keys, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(token, []byte("synthetic unread token"), 0000); err != nil {
		t.Fatal(err)
	}
	original := filepath.Join(t.TempDir(), "original")
	if err := os.WriteFile(original, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(original, filepath.Join(keys, "login.keychain-db")); err != nil {
		t.Skip(err)
	}
	regular := filepath.Join(keys, "login.keychain")
	if err := os.WriteFile(regular, []byte("not a link"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := PurgeLegacyCopies(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(token); !os.IsNotExist(err) {
		t.Fatalf("token copy remains: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(keys, "login.keychain-db")); !os.IsNotExist(err) {
		t.Fatal("link remains")
	}
	if data, err := os.ReadFile(original); err != nil || string(data) != "keep" {
		t.Fatal("original changed")
	}
	if _, err := os.Stat(regular); err != nil {
		t.Fatal("regular keychain file changed")
	}
}

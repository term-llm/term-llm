package appdata

import (
	"path/filepath"
	"testing"
)

func TestGetStateDirUsesDurableXDGStateNotCache(t *testing.T) {
	home, state, cache := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("XDG_STATE_HOME", state)
	got, err := GetStateDir()
	if err != nil || got != filepath.Join(state, "term-llm") {
		t.Fatalf("%q %v", got, err)
	}
	t.Setenv("XDG_STATE_HOME", "")
	got, err = GetStateDir()
	if err != nil || got != filepath.Join(home, ".local", "state", "term-llm") {
		t.Fatalf("%q %v", got, err)
	}
}

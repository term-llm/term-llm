package clibin

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestNormalizeCursorListedModelID(t *testing.T) {
	tests := map[string]string{
		"auto":                     "auto-smart",
		"cursor-grok-4.5-high":     "grok-4.5-high",
		"cursor-grok-4.5-low-fast": "grok-4.5-low-fast",
		"composer-2.5":             "composer-2.5",
		"gpt-5.6-sol-high":         "gpt-5.6-sol-high",
	}
	for input, want := range tests {
		if got := normalizeCursorListedModelID(input); got != want {
			t.Fatalf("normalizeCursorListedModelID(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestCursorBinListModelsNormalizesAndCaches(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	binDir := t.TempDir()
	script := `#!/bin/sh
if [ "$1" = "models" ]; then
  printf '%s\n' 'Available models' '' 'auto - Auto (default)' 'cursor-grok-4.5-high - Cursor Grok 4.5' 'composer-2.5-fast - Composer 2.5 Fast'
  exit 0
fi
echo "unexpected args: $*" >&2
exit 1
`
	must.NoErr(t, os.WriteFile(filepath.Join(binDir, "cursor-agent"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	cursorModelsCommandOutput = func(context.Context, *CursorBinProvider, string) ([]byte, error) {
		return []byte("Available models\n\nauto - Auto (default)\ncursor-grok-4.5-high - Cursor Grok 4.5\ncomposer-2.5-fast - Composer 2.5 Fast\n"), nil
	}
	t.Cleanup(func() { cursorModelsCommandOutput = defaultCursorModelsCommandOutput })

	models, err := NewCursorBinProvider("", nil).ListModels(context.Background())
	must.NoErr(t, err, "ListModels")
	want := []string{"auto-smart", "grok-4.5-high", "composer-2.5-fast"}
	got := make([]string, len(models))
	for i, m := range models {
		got[i] = m.ID
	}
	if !equalSlice(got, want) {
		t.Fatalf("ListModels IDs = %v, want %v", got, want)
	}
	if cached := modelIDs(GetCachedCursorBinModelInfos()); !equalSlice(cached, want) {
		t.Fatalf("cached IDs = %v, want %v", cached, want)
	}
}

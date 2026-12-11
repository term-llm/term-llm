package serve

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDisabledExtensionsIgnoreABrokenDirectory(t *testing.T) {
	e := extensionFixture(t)
	dir := filepath.Dir(e.manager.Status().ConfigPath)
	if err := os.WriteFile(filepath.Join(dir, ".transaction.json"), []byte("{"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := e.reload(); err == nil || !strings.Contains(err.Error(), "not a valid change record") {
		t.Fatalf("rescan of a broken directory: err = %v", err)
	}
	e.disabled = true
	if err := e.reload(); err != nil {
		t.Fatalf("--disable-extensions still read the directory: %v", err)
	}
}

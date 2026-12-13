package extensions

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/term-llm/term-llm/internal/appdata"
)

const approvalMarker = "approved\n"

// CheckDatabaseApprovalDirectory rejects an extensions directory that would
// expose the trusted approval store or database contents to the extension
// builder. The host should check this before granting builder write access.
func CheckDatabaseApprovalDirectory(dir string) error {
	canonical, err := canonicalApprovalPath(dir)
	if err != nil {
		return err
	}
	_, err = databaseApprovalDir(canonical)
	return err
}

// canonicalApprovalPath resolves existing ancestors even before the store or
// extensions directory is created. A dangling symlink is not a missing ancestor.
func canonicalApprovalPath(name string) (string, error) {
	if name == "" {
		return "", os.ErrNotExist
	}
	abs, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}
	current := abs
	for {
		resolved, err := filepath.EvalSymlinks(current)
		if err == nil {
			rel, err := filepath.Rel(current, abs)
			if err != nil {
				return "", err
			}
			return filepath.Join(resolved, rel), nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		if _, statErr := os.Lstat(current); !os.IsNotExist(statErr) {
			return "", err
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", err
		}
		current = parent
	}
}

func databaseApprovalDir(canonicalExtensions string) (string, error) {
	data, err := appdata.GetDataDir()
	if err != nil {
		return "", err
	}
	var store string
	for _, name := range []string{"extension-approvals", "extension-data"} {
		dir, err := filepath.Abs(filepath.Join(data, name))
		if err != nil {
			return "", err
		}
		canonical, err := canonicalApprovalPath(dir)
		if err != nil {
			return "", err
		}
		for _, candidate := range []string{dir, canonical} {
			if approvalPathWithin(candidate, canonicalExtensions) || approvalPathWithin(canonicalExtensions, candidate) {
				return "", fmt.Errorf("extensions directory overlaps %s; choose a dedicated extensions directory outside it", dir)
			}
		}
		if name == "extension-approvals" {
			store = canonical
		}
	}
	return store, nil
}

func approvalPathWithin(name, dir string) bool {
	// macOS commonly uses case-insensitive volumes; reject case-only aliases
	// even where EvalSymlinks preserves the spelling supplied by the caller.
	if runtime.GOOS == "darwin" {
		name, dir = strings.ToLower(name), strings.ToLower(dir)
	}
	rel, err := filepath.Rel(dir, name)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Keep one marker per exact program, so a reviewed version stays approved
// across restarts and rollback. Never use the builder-writable install lock.
func approvalKey(canonical, id, digest string) string {
	sum := sha256.Sum256([]byte("extension-db-v1\x00" + canonical + "\x00" + id + "\x00" + digest))
	return fmt.Sprintf("%x", sum)
}

func recordDatabaseApproval(extensionsDir, id, digest string) error {
	canonical, err := canonicalApprovalPath(extensionsDir)
	if err != nil {
		return err
	}
	dir, err := databaseApprovalDir(canonical)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return writeFileAtomic(root, approvalKey(canonical, id, digest), []byte(approvalMarker))
}

func databaseApproved(canonical, id string, program map[string][]byte) (bool, error) {
	dir, err := databaseApprovalDir(canonical)
	if err != nil {
		return false, err
	}
	root, err := os.OpenRoot(dir)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer root.Close()
	marker, err := readBounded(root, approvalKey(canonical, id, ContentHash(program)), len(approvalMarker))
	if os.IsNotExist(err) {
		return false, nil
	}
	return string(marker) == approvalMarker, err
}

// loadApprovedExtension expects root to have been opened at its canonical path.
func loadApprovedExtension(root *os.Root, id string) (Entry, map[string][]byte, map[string][]byte, bool) {
	e, files, program, ok := loadExtensionEntry(root, id)
	if e.Error != "" || program == nil {
		return e, files, program, ok
	}
	approved, err := databaseApproved(root.Name(), id, program)
	if !approved || err != nil {
		// Always pass --dir: serve can use a different root from the CLI default.
		quotedDir := "'" + strings.ReplaceAll(root.Name(), "'", "'\"'\"'") + "'"
		e.Error = fmt.Sprintf("server-side SQL is not approved; review it and run `term-llm extensions approve-db %s --dir %s`", id, quotedDir)
		if err != nil {
			e.Error += fmt.Sprintf(" (cannot check database approval: %v)", err)
		}
	}
	return e, files, program, ok
}

// ApproveDatabase presents a captured, validated SQL program for explicit CLI
// consent. Only those bytes are approved, even if files change during the prompt.
func ApproveDatabase(dir, id string, confirm func(digest string, files map[string][]byte) (bool, error)) (bool, error) {
	if !ValidID(id) {
		return false, fmt.Errorf("invalid extension ID %q", id)
	}
	canonical, err := canonicalApprovalPath(dir)
	if err != nil {
		return false, err
	}
	if _, err := databaseApprovalDir(canonical); err != nil {
		return false, err
	}
	var program map[string][]byte
	if err := WithDirLock(canonical, func() error {
		root, err := os.OpenRoot(canonical)
		if err != nil {
			return err
		}
		defer root.Close()
		e, _, files, ok := loadExtensionEntry(root, id)
		if !ok {
			return fmt.Errorf("extension %s not found", id)
		}
		if e.Error != "" {
			return fmt.Errorf("extension %s: %s", id, e.Error)
		}
		if files == nil {
			return fmt.Errorf("extension %s does not declare database: true", id)
		}
		program = files
		return nil
	}); err != nil {
		return false, err
	}
	digest := ContentHash(program)
	if ok, err := confirm(digest, program); !ok || err != nil {
		return false, err
	}
	if err := recordDatabaseApproval(canonical, id, digest); err != nil {
		return false, err
	}
	return true, nil
}

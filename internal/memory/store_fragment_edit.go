package memory

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/term-llm/term-llm/internal/sqliteutil"
)

// ErrFragmentConflict reports a duplicate create or stale update/delete.
var ErrFragmentConflict = errors.New("memory fragment changed or already exists")

// Revision identifies the exact stored text of this incarnation of a path.
func (f *InspectedFragment) Revision() string {
	if f.Content == nil {
		return ""
	}
	h := sha256.New()
	fmt.Fprintf(h, "%q\n%s\n", f.id, f.UpdatedAt.UTC().Format(time.RFC3339Nano))
	h.Write([]byte(*f.Content))
	return fmt.Sprintf("%x", h.Sum(nil))
}

// CreateManualFragment inserts exactly one fragment without overwriting an
// existing path. First use can initialize a fresh store, but cannot migrate one.
func CreateManualFragment(ctx context.Context, cfg Config, agent, path, content string) (string, error) {
	f := &Fragment{ID: "mem-" + rand.Text(), Agent: agent, Path: path, Content: content, Source: "manual"}
	if err := prepareFragment(f); err != nil {
		return "", err
	}
	return writeInspectedFragment(ctx, cfg, true, func(tx *sql.Tx) (string, error) {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM memory_fragments WHERE agent = ? AND path = ?)`, agent, path).Scan(&exists); err != nil {
			return "", fmt.Errorf("check fragment path: %w", err)
		}
		if exists {
			return "", ErrFragmentConflict
		}
		if err := insertFragment(ctx, tx, f); err != nil {
			return "", err
		}
		// Older writers may have left source rows unattached to a fragment.
		if err := deleteFragmentSources(ctx, tx, agent, path); err != nil {
			return "", fmt.Errorf("clear old fragment sources: %w", err)
		}
		return storedFragmentRevision(ctx, tx, agent, path)
	})
}

// EditFragment replaces content (or removes a single fragment when content is
// nil) only if the caller's policy and revision still match the stored original.
// The writer lock is held before inspecting the original, so competing writers
// see the committed revision instead of racing SQLite read-to-write upgrades.
func EditFragment(ctx context.Context, cfg Config, agent, path, ifMatch string, content *string, admit func(*InspectedFragment) error) (string, error) {
	return writeInspectedFragment(ctx, cfg, false, func(tx *sql.Tx) (string, error) {
		original, err := inspectFragment(ctx, tx, agent, path)
		if err != nil {
			return "", err
		}
		if original == nil {
			return "", ErrFragmentConflict
		}
		if err := admit(original); err != nil {
			return "", err
		}
		if revision := original.Revision(); revision == "" || ifMatch != revision {
			return "", ErrFragmentConflict
		}
		f := &Fragment{ID: original.id, Agent: agent, Path: path, Content: *original.Content, UpdatedAt: original.UpdatedAt}
		if content == nil {
			return "", removeFragment(ctx, tx, f, original.rowID)
		}
		if *content == f.Content {
			return ifMatch, nil
		}
		if err := replaceFragmentContent(ctx, tx, f, original.rowID, *content); err != nil {
			return "", err
		}
		return storedFragmentRevision(ctx, tx, agent, path)
	})
}

func storedFragmentRevision(ctx context.Context, tx *sql.Tx, agent, path string) (string, error) {
	stored, err := inspectFragment(ctx, tx, agent, path)
	if err != nil {
		return "", err
	}
	if stored == nil || stored.Content == nil {
		return "", errors.New("saved fragment has no inspectable revision")
	}
	return stored.Revision(), nil
}

func writeInspectedFragment(ctx context.Context, cfg Config, create bool, write func(*sql.Tx) (string, error)) (string, error) {
	path, err := persistentFragmentPath(cfg)
	if err != nil {
		return "", err
	}
	mode := "rw"
	if create {
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			return "", fmt.Errorf("create memory data directory: %w", err)
		}
		mode = "rwc"
	}
	db, err := sql.Open("sqlite", sqliteutil.FileURI(path)+"?mode="+mode+"&_txlock=immediate&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		return "", fmt.Errorf("open memory writer: %w", err)
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("%w: begin fragment edit: %w", ErrStoreUnavailable, err)
	}
	defer tx.Rollback()
	if err := admitFragmentWriter(ctx, tx, create); err != nil {
		return "", err
	}
	revision, err := write(tx)
	if err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit fragment edit: %w", err)
	}
	return revision, nil
}

func admitFragmentWriter(ctx context.Context, tx *sql.Tx, create bool) error {
	err := checkInspectSchema(ctx, tx)
	if err == nil || !create {
		return err
	}
	count, inspectErr := sqliteutil.UserTableCount(tx)
	if inspectErr != nil || count != 0 {
		return err
	}
	return bootstrapMemorySchema(tx)
}

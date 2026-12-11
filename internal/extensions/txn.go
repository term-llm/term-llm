package extensions

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/term-llm/term-llm/internal/filelock"
)

const (
	// dirLockFile serializes changes to an extensions directory across
	// processes: install, update, rollback, remove and serve's enabled-list
	// saves.
	dirLockFile = ".install.lock"
	// journalFile records a multi-step change while it runs, so the next
	// command can finish or undo it after a crash.
	journalFile = ".transaction.json"
	// maxJournalBytes bounds the journal; it holds a few renames.
	maxJournalBytes = 64 << 10
)

// LockDir takes the extensions directory's cross-process lock and returns the
// function that releases it, creating the directory if needed. Hold it around
// any change to the directory's files, extensions.yaml or the install lock
// file.
func LockDir(dir string) (func() error, error) {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	unlock, err := filelock.Lock(filepath.Join(dir, dirLockFile))
	if err != nil {
		return nil, fmt.Errorf("lock %s: %w", dir, err)
	}
	return unlock, nil
}

// WithDirLock runs fn holding the directory lock, after finishing or undoing
// any change an interrupted command left behind, so fn never sees a
// half-moved extension. It is for readers: the directory is never created, a
// missing one is read without the lock, and so is one the lock can't be
// taken in (read-only mounts, platforms without file locks), where nothing
// could be installed or recovered anyway.
func WithDirLock(dir string, fn func() error) error {
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		if err := fn(); err != nil {
			return err
		}
		// An install may have created it meanwhile; read it again locked.
		if _, err := os.Stat(dir); err != nil {
			return nil
		}
	}
	unlock, err := filelock.Lock(filepath.Join(dir, dirLockFile))
	if errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS) || errors.Is(err, errors.ErrUnsupported) {
		return fn()
	}
	if err != nil {
		return fmt.Errorf("lock %s: %w", dir, err)
	}
	defer unlock()
	return recoverThen(dir, func(*os.Root) error { return fn() })
}

// WithCreatedDirLock is WithDirLock for a caller about to write into dir: it
// creates the directory and always takes the lock.
func WithCreatedDirLock(dir string, fn func() error) error {
	return withLockedRoot(dir, func(*os.Root) error { return fn() })
}

func withLockedRoot(dir string, fn func(root *os.Root) error) error {
	unlock, err := LockDir(dir)
	if err != nil {
		return err
	}
	defer unlock()
	return recoverThen(dir, fn)
}

// recoverThen resolves an interrupted change, then runs fn. Hold the lock.
func recoverThen(dir string, fn func(root *os.Root) error) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := recoverChanges(root); err != nil {
		return fmt.Errorf("recover an interrupted change in %s: %w", dir, err)
	}
	return fn(root)
}

// locked runs fn holding the directory lock, after recovery.
func (in *Installer) locked(fn func(root *os.Root) error) error {
	return withLockedRoot(in.Dir, fn)
}

// recoverInterrupted finishes or undoes a change a crashed command left
// behind, so a plan never reads a half-moved extension.
func (in *Installer) recoverInterrupted() error {
	return WithDirLock(in.Dir, func() error { return nil })
}

// journal is the on-disk record of one change. Every path in it belongs to ID.
type journal struct {
	ID string `json:"id"`
	// Staging is a directory being written; undoing the change deletes it.
	Staging string `json:"staging,omitempty"`
	// Steps are renames in order. Each is recorded before it is attempted;
	// undoing drops each from the record once it is reversed.
	Steps [][2]string `json:"steps,omitempty"`
	// Commit is recordHash of the lock entry that completes the change, set
	// just before the lock file is written. If the lock file holds that entry,
	// the change completed.
	Commit string `json:"commit,omitempty"`
}

var randomPart = regexp.MustCompile(`^[0-9a-f]{16}$`)

// owns reports whether p is a path this journal's change may move or delete.
func (j journal) owns(p string, prefixes ...string) bool {
	for _, prefix := range prefixes {
		if rest, ok := strings.CutPrefix(p, prefix+j.ID+"-"); ok && randomPart.MatchString(rest) {
			return true
		}
	}
	return false
}

// valid rejects a journal that names anything outside its own extension, so a
// damaged or planted journal cannot move or delete other files.
func (j journal) valid() bool {
	if !ValidID(j.ID) || (j.Staging != "" && !j.owns(j.Staging, ".staging-")) {
		return false
	}
	for _, step := range j.Steps {
		for _, p := range step {
			if p != j.ID && p != previousDir+"/"+j.ID && !j.owns(p, ".staging-", ".discard-", ".rollback-") {
				return false
			}
		}
	}
	return true
}

// crashPoint is nil outside tests. Tests set it to stop a change at each
// point where a crash would leave a distinct state on disk.
var crashPoint func()

func reachedCrashPoint() {
	if crashPoint != nil {
		crashPoint()
	}
}

// txn applies renames that are undone together unless the lock entry that
// records them is written. Renamed-aside ".discard-" directories are deleted
// once it is.
type txn struct {
	root *os.Root
	j    journal
	done bool
}

func beginTxn(root *os.Root, id string) (*txn, error) {
	t := &txn{root: root, j: journal{ID: id}}
	if err := t.save(); err != nil {
		return nil, fmt.Errorf("record change: %w", err)
	}
	return t, nil
}

func (t *txn) save() error {
	data, err := json.Marshal(t.j)
	if err != nil {
		return err
	}
	return writeFileAtomic(t.root, journalFile, data)
}

// stage writes files into a new directory that is deleted if the change is
// undone.
func (t *txn) stage(dir string, files map[string][]byte) error {
	t.j.Staging = dir
	if err := t.save(); err != nil {
		return fmt.Errorf("record change: %w", err)
	}
	return writeTree(t.root, dir, files)
}

func (t *txn) rename(from, to string) error {
	t.j.Steps = append(t.j.Steps, [2]string{from, to})
	if err := t.save(); err != nil {
		t.j.Steps = t.j.Steps[:len(t.j.Steps)-1]
		return fmt.Errorf("record change: %w", err)
	}
	reachedCrashPoint()
	if err := t.root.Rename(from, to); err != nil {
		return err
	}
	syncDir(t.root, path.Dir(from))
	syncDir(t.root, path.Dir(to))
	reachedCrashPoint()
	return nil
}

// commit writes lock, which completes the change, then cleans up.
func (t *txn) commit(lock map[string]*Installed) error {
	t.j.Commit = recordHash(lock[t.j.ID])
	if err := t.save(); err != nil {
		return fmt.Errorf("record change: %w", err)
	}
	reachedCrashPoint()
	if err := lockWriter(t.root, lock); err != nil {
		return err
	}
	reachedCrashPoint()
	// The change is complete; a leftover journal is finished by the next
	// command.
	_ = t.finish()
	return nil
}

// finish deletes what a completed change moved aside, then its journal.
// Repeating it is harmless: whether the change completed is read from the
// lock file, not from the directories.
func (t *txn) finish() error {
	t.done = true
	for _, step := range t.j.Steps {
		if strings.HasPrefix(step[1], ".discard-") {
			_ = t.root.RemoveAll(step[1])
			reachedCrashPoint()
		}
	}
	if t.j.Staging != "" {
		_ = t.root.RemoveAll(t.j.Staging)
	}
	return t.removeJournal()
}

// abortUnlessDone undoes an unfinished change; deferred by every caller.
func (t *txn) abortUnlessDone() {
	if !t.done {
		_ = t.undo()
	}
}

// undo reverses the renames that happened, newest first. A step whose target
// is missing, or whose source is back, never ran or was already reversed.
// Each reversed step is dropped from the journal before the next, so an undo
// interrupted and repeated never replays one, and the journal is removed
// before staging is deleted.
func (t *txn) undo() error {
	for i := len(t.j.Steps) - 1; i >= 0; i-- {
		from, to := t.j.Steps[i][0], t.j.Steps[i][1]
		toExists, err := t.exists(to)
		if err != nil {
			return err
		}
		fromExists, err := t.exists(from)
		if err != nil {
			return err
		}
		if toExists && fromExists {
			// Something recreated the original path since; neither copy can
			// be assumed disposable.
			return fmt.Errorf("both %s and %s exist; keep the one you want under %s, delete the other, then run the command again", from, to, from)
		}
		if toExists {
			if err := t.root.Rename(to, from); err != nil {
				return fmt.Errorf("move %s back to %s: %w", to, from, err)
			}
			syncDir(t.root, path.Dir(from))
			syncDir(t.root, path.Dir(to))
			reachedCrashPoint()
		}
		t.j.Steps = t.j.Steps[:i]
		if err := t.save(); err != nil {
			return fmt.Errorf("record undo: %w", err)
		}
	}
	if err := t.removeJournal(); err != nil {
		return err
	}
	reachedCrashPoint()
	t.done = true
	if t.j.Staging != "" {
		_ = t.root.RemoveAll(t.j.Staging)
	}
	return nil
}

func (t *txn) removeJournal() error {
	if err := t.root.Remove(journalFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	syncDir(t.root, ".")
	return nil
}

func (t *txn) exists(name string) (bool, error) {
	_, err := t.root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// recoverChanges finishes a journaled change whose lock entry was written and
// undoes any other, then sweeps leftovers.
func recoverChanges(root *os.Root) error {
	data, err := readBounded(root, journalFile, maxJournalBytes)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return fmt.Errorf("read %s: %w", journalFile, err)
	default:
		t := &txn{root: root}
		if err := json.Unmarshal(data, &t.j); err != nil || !t.j.valid() {
			return fmt.Errorf("%s is not a valid change record; check the directory and delete it", journalFile)
		}
		lock, err := readLock(root)
		if err != nil {
			return err
		}
		if t.j.Commit != "" && recordHash(lock[t.j.ID]) == t.j.Commit {
			err = t.finish()
		} else {
			err = t.undo()
		}
		if err != nil {
			return err
		}
	}
	sweepLeftovers(root)
	return nil
}

// leftover matches the names this package gives staging directories and
// temporary files. With no journal, neither holds an installed copy: staging
// holds a version that was never committed. Discarded directories are not
// swept: an installer from before journals moved the rollback copy to one
// before committing.
var leftover = regexp.MustCompile(`^\.(?:staging-[a-z0-9][a-z0-9-]{0,63}-[0-9a-f]{16}|(?:` + regexp.QuoteMeta(LockFile) + `|` + regexp.QuoteMeta(journalFile) + `)-[0-9a-f]{16}\.tmp|extensions-[0-9a-f]{24}\.tmp)$`)

// sweepLeftovers deletes what an interrupted command left behind once its
// journal is resolved. Only lock holders create these names, so call it
// holding the directory lock.
func sweepLeftovers(root *os.Root) {
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return
	}
	for _, e := range entries {
		if leftover.MatchString(e.Name()) && e.Type()&fs.ModeSymlink == 0 {
			_ = root.RemoveAll(e.Name())
		}
	}
}

// syncDir flushes a directory's entries after a rename, best effort: some
// platforms cannot sync directories.
func syncDir(root *os.Root, dir string) {
	f, err := root.Open(dir)
	if err != nil {
		return
	}
	_ = f.Sync()
	_ = f.Close()
}

// recordHash fingerprints a lock entry as the lock file records it; a removed
// entry is the JSON null.
func recordHash(e *Installed) string {
	b, err := json.Marshal(e)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

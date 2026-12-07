package extensions

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// previousDir holds the version each update replaced, one per extension. The
// scanner ignores it because its name is not a valid extension ID.
const previousDir = ".previous"

// Installer installs, updates, rolls back and removes extensions published on
// GitHub. It never enables an extension; enablement stays in extensions.yaml.
type Installer struct {
	Dir     string
	Fetcher Fetcher
	Now     func() time.Time
	// ConfigEnabled is serve.extensions from the main config. Serve uses it
	// when extensions.yaml does not exist, so it counts as the enabled list then.
	ConfigEnabled []string
}

// Plan is a fully downloaded and validated install or update, ready for the
// user to review before Apply writes anything.
type Plan struct {
	ID       string
	Source   Source
	Commit   string
	Manifest Manifest
	HasJS    bool
	// Current is the installed version an update replaces; nil for installs.
	Current *Installed
	// Changes lists files relative to the extension directory; set for updates.
	Changes  *Changes
	UpToDate bool
	files    map[string][]byte
	// previous holds the installed files an update replaces.
	previous map[string][]byte
}

// Changes summarizes how an update differs from the installed files.
type Changes struct {
	Added   []string
	Removed []string
	Changed []string
	// Dropped lists files in the installed copy that are not extension files
	// (for example local build output). Updates do not carry them over.
	Dropped []string
}

// Files lists the plan's files in order.
func (p *Plan) Files() []string { return sortedKeys(p.files) }

// Contents returns the plan's files by relative path. Callers must not modify
// the returned slices.
func (p *Plan) Contents() map[string][]byte { return p.files }

// PreviousContents returns the installed text of the files an update changes,
// or nil for an install. Callers must not modify the returned slices.
func (p *Plan) PreviousContents() map[string][]byte { return p.previous }

// Size is the total byte size of the plan's files.
func (p *Plan) Size() int {
	n := 0
	for _, b := range p.files {
		n += len(b)
	}
	return n
}

// AddsJS reports whether an update turns a CSS-only extension into one that
// runs JavaScript.
func (p *Plan) AddsJS() bool { return p.Current != nil && !p.Current.HasJS && p.HasJS }

func (in *Installer) now() time.Time {
	if in.Now != nil {
		return in.Now()
	}
	return time.Now()
}

// PlanInstall downloads raw (see ParseSource) at its resolved commit. id
// overrides the default ID derived from the source.
func (in *Installer) PlanInstall(ctx context.Context, raw, id string) (*Plan, error) {
	src, err := ParseSource(raw)
	if err != nil {
		return nil, err
	}
	if id == "" {
		id = src.DefaultID()
	}
	if !ValidID(id) {
		return nil, fmt.Errorf("invalid extension ID %q; choose another ID (lowercase letters, numbers and hyphens)", id)
	}
	lock, err := ReadLock(in.Dir)
	if err != nil {
		return nil, err
	}
	if current := lock[id]; current != nil {
		if current.Source.SameRepository(src) {
			return nil, fmt.Errorf("%s is already installed from %s; update it instead", id, current.Source)
		}
		return nil, fmt.Errorf("%s is already installed from %s; remove it first or choose another ID", id, current.Source)
	}
	if exists, err := in.exists(id); err != nil {
		return nil, err
	} else if exists {
		return nil, fmt.Errorf("a local extension named %s already exists; choose another ID", id)
	}
	if err := in.checkNotEnabled(id); err != nil {
		return nil, err
	}
	return in.plan(ctx, id, src, nil)
}

// PlanUpdate resolves the ref an installed extension tracks, or ref when
// non-empty, and compares the result with the installed files.
func (in *Installer) PlanUpdate(ctx context.Context, id, ref string) (*Plan, error) {
	lock, err := ReadLock(in.Dir)
	if err != nil {
		return nil, err
	}
	current := lock[id]
	if current == nil {
		return nil, fmt.Errorf("%s was not installed from a source, so it cannot be updated", id)
	}
	src := current.Source
	if ref != "" {
		src.Ref = ref
		if err := src.validate(); err != nil {
			return nil, err
		}
	}
	return in.plan(ctx, id, src, current)
}

func (in *Installer) plan(ctx context.Context, id string, src Source, current *Installed) (*Plan, error) {
	if in.Fetcher == nil {
		return nil, errors.New("no extension fetcher configured")
	}
	commit, err := in.Fetcher.ResolveCommit(ctx, src)
	if err != nil {
		return nil, err
	}
	p := &Plan{ID: id, Source: src, Commit: commit, Current: current}
	if current != nil && current.Commit == commit && current.Source.Ref == src.Ref {
		p.UpToDate = true
		return p, nil
	}
	p.files, err = in.Fetcher.Download(ctx, src, commit)
	if err != nil {
		return nil, err
	}
	e, err := inspectFiles(p.files)
	if err != nil {
		return nil, fmt.Errorf("%s is not a valid extension: %w", src, err)
	}
	p.Manifest = e.Manifest
	p.HasJS = e.JS != ""
	if current != nil {
		installed, dropped, err := in.readInstalled(id)
		if err != nil {
			return nil, err
		}
		p.Changes = diffFiles(installed, p.files)
		p.Changes.Dropped = dropped
		// Keep the old text of changed files so an update can be reviewed as a diff.
		p.previous, err = in.readInstalledFiles(id, p.Changes.Changed)
		if err != nil {
			return nil, err
		}
	}
	return p, nil
}

// inspectFiles applies the scanner's manifest and entry-point rules to an
// in-memory file set keyed by relative path.
func inspectFiles(files map[string][]byte) (Entry, error) {
	var e Entry
	if err := yaml.Unmarshal(files["extension.yaml"], &e.Manifest); err != nil {
		return e, fmt.Errorf("parse extension.yaml: %w", err)
	}
	if err := validateExtensionManifest(&e); err != nil {
		return e, err
	}
	return e, checkEntryPoints(&e, files, "")
}

func diffFiles(old map[string][sha256.Size]byte, next map[string][]byte) *Changes {
	c := &Changes{}
	for _, name := range sortedKeys(next) {
		prev, ok := old[name]
		switch {
		case !ok:
			c.Added = append(c.Added, name)
		case prev != sha256.Sum256(next[name]):
			c.Changed = append(c.Changed, name)
		}
	}
	names := make([]string, 0, len(old))
	for name := range old {
		if _, ok := next[name]; !ok {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	c.Removed = names
	return c
}

func sortedKeys(m map[string][]byte) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func (in *Installer) exists(id string) (bool, error) {
	_, err := os.Lstat(filepath.Join(in.Dir, id))
	if os.IsNotExist(err) {
		return false, nil
	}
	return err == nil, err
}

func (in *Installer) openRoot() (*os.Root, error) {
	if err := os.MkdirAll(in.Dir, 0755); err != nil {
		return nil, err
	}
	return os.OpenRoot(in.Dir)
}

// maxInstalledEntries bounds the walk of an installed copy, which may have
// gained local files (node_modules, build output) since it was installed.
const maxInstalledEntries = 4 * MaxFiles

// readInstalled hashes the installed extension files an update compares
// against, including local edits made since install, and lists the other files
// the update will not carry over. Hidden directories are listed once.
func (in *Installer) readInstalled(id string) (map[string][sha256.Size]byte, []string, error) {
	root, err := os.OpenRoot(in.Dir)
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()
	hashes := map[string][sha256.Size]byte{}
	var dropped []string
	entries := 0
	err = fs.WalkDir(root.FS(), id, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == id {
			return nil
		}
		if entries++; entries > maxInstalledEntries {
			return fmt.Errorf("installed copy of %s has more than %d entries; remove local files or reinstall it", id, maxInstalledEntries)
		}
		rel := strings.TrimPrefix(p, id+"/")
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") {
				dropped = append(dropped, rel+"/")
				return fs.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 || !safePath(rel) || !keepInstalled(rel) || hasHiddenSegment(rel) {
			dropped = append(dropped, rel)
			return nil
		}
		b, err := readBounded(root, p, MaxBytes)
		if err != nil {
			return err
		}
		hashes[rel] = sha256.Sum256(b)
		return nil
	})
	if os.IsNotExist(err) {
		return hashes, nil, nil
	}
	return hashes, dropped, err
}

// readInstalledFiles reads the named files of an installed extension, bounded
// by the same total size as an extension.
func (in *Installer) readInstalledFiles(id string, names []string) (map[string][]byte, error) {
	root, err := os.OpenRoot(in.Dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	files := map[string][]byte{}
	total := 0
	for _, name := range names {
		b, err := readBounded(root, id+"/"+name, MaxBytes)
		if err != nil {
			return nil, err
		}
		if total += len(b); total > MaxBytes {
			return nil, fmt.Errorf("installed copy of %s exceeds %d bytes", id, MaxBytes)
		}
		files[name] = b
	}
	return files, nil
}

// Apply writes a plan into place. The new files are written and validated in a
// staging directory first; an update moves the replaced version to
// .previous/<id> so Rollback can restore it. Any failure restores the
// directory and lock to how they were.
func (in *Installer) Apply(p *Plan) error {
	if p.UpToDate {
		return nil
	}
	root, err := in.openRoot()
	if err != nil {
		return err
	}
	defer root.Close()
	lock, err := readLock(root)
	if err != nil {
		return err
	}
	if !sameInstall(lock[p.ID], p.Current) {
		return fmt.Errorf("%s changed since this was planned; run the command again", p.ID)
	}
	if p.Current == nil {
		if err := in.checkNotEnabled(p.ID); err != nil {
			return err
		}
	}
	if _, err := root.Lstat(p.ID); p.Current == nil && err == nil {
		return fmt.Errorf("%s already exists", p.ID)
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	staging := ".staging-" + p.ID + "-" + randomSuffix()
	defer root.RemoveAll(staging)
	if err := writeTree(root, staging, p.files); err != nil {
		return fmt.Errorf("write %s: %w", p.ID, err)
	}
	if e, _, _ := loadExtensionEntry(root, staging); e.Error != "" {
		return fmt.Errorf("%s is not a valid extension: %s", p.ID, e.Error)
	}
	m := &move{root: root}
	defer m.undoUnlessDone()
	previous := previousDir + "/" + p.ID
	replaced := false
	if p.Current != nil {
		// Keep the old rollback copy until the new version is recorded.
		if _, err := root.Lstat(previous); err == nil {
			if err := m.rename(previous, ".discard-"+p.ID+"-"+randomSuffix()); err != nil {
				return err
			}
		}
		if err := root.MkdirAll(previousDir, 0755); err != nil {
			return err
		}
		if _, err := root.Lstat(p.ID); err == nil {
			if err := m.rename(p.ID, previous); err != nil {
				return fmt.Errorf("move %s aside: %w", p.ID, err)
			}
			replaced = true
		}
	}
	if err := m.rename(staging, p.ID); err != nil {
		return fmt.Errorf("install %s: %w", p.ID, err)
	}
	entry := &Installed{Source: p.Source, Commit: p.Commit, ContentHash: ContentHash(p.files), HasJS: p.HasJS, InstalledAt: in.now().UTC()}
	if replaced {
		prev := *p.Current
		prev.Previous = nil
		entry.Previous = &prev
	}
	lock[p.ID] = entry
	if err := lockWriter(root, lock); err != nil {
		return fmt.Errorf("record %s: %w", p.ID, err)
	}
	m.commit()
	return nil
}

// move records renames so a failed multi-step change can be reversed. After
// commit, any ".discard-" directory it moved aside is deleted.
type move struct {
	root  *os.Root
	steps [][2]string
	done  bool
}

func (m *move) rename(from, to string) error {
	if err := m.root.Rename(from, to); err != nil {
		return err
	}
	m.steps = append(m.steps, [2]string{from, to})
	return nil
}

func (m *move) commit() {
	m.done = true
	for _, step := range m.steps {
		if strings.HasPrefix(step[1], ".discard-") {
			_ = m.root.RemoveAll(step[1])
		}
	}
}

func (m *move) undoUnlessDone() {
	if m.done {
		return
	}
	for i := len(m.steps) - 1; i >= 0; i-- {
		_ = m.root.Rename(m.steps[i][1], m.steps[i][0])
	}
}

func sameInstall(a, b *Installed) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Commit == b.Commit && a.ContentHash == b.ContentHash && a.Source == b.Source
}

func writeTree(root *os.Root, dir string, files map[string][]byte) error {
	if err := root.Mkdir(dir, 0755); err != nil {
		return err
	}
	for _, name := range sortedKeys(files) {
		target := dir + "/" + name
		if err := root.MkdirAll(path.Dir(target), 0755); err != nil {
			return err
		}
		f, err := root.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
		if err != nil {
			return err
		}
		_, err = f.Write(files[name])
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// Rollback swaps an installed extension with the version its last update
// replaced. Rolling back twice returns to the newer version.
func (in *Installer) Rollback(id string) (*Installed, error) {
	root, err := in.openRoot()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	lock, err := readLock(root)
	if err != nil {
		return nil, err
	}
	current := lock[id]
	if current == nil {
		return nil, fmt.Errorf("%s was not installed from a source", id)
	}
	previous := previousDir + "/" + id
	if _, err := root.Lstat(previous); current.Previous == nil || err != nil {
		return nil, fmt.Errorf("%s has no previous version to roll back to", id)
	}
	m := &move{root: root}
	defer m.undoUnlessDone()
	swap := ".rollback-" + id + "-" + randomSuffix()
	if err := m.rename(id, swap); err != nil {
		return nil, fmt.Errorf("move %s aside: %w", id, err)
	}
	if err := m.rename(previous, id); err != nil {
		return nil, fmt.Errorf("restore %s: %w", id, err)
	}
	if err := m.rename(swap, previous); err != nil {
		return nil, fmt.Errorf("keep replaced %s: %w", id, err)
	}
	restored := *current.Previous
	newer := *current
	newer.Previous = nil
	restored.Previous = &newer
	lock[id] = &restored
	if err := lockWriter(root, lock); err != nil {
		return nil, fmt.Errorf("record %s: %w", id, err)
	}
	m.commit()
	return &restored, nil
}

// Removed reports how removing an extension affected the enabled list.
type Removed struct {
	// WasEnabled is true when it was dropped from extensions.yaml.
	WasEnabled bool
	// InConfig is true when serve.extensions in the main config still lists it
	// and extensions.yaml does not exist; term-llm never edits the main config.
	InConfig bool
}

// Remove deletes an installed extension, its rollback copy and its lock entry,
// and drops it from extensions.yaml. Hand-made extensions are never removed.
func (in *Installer) Remove(id string) (Removed, error) {
	var result Removed
	root, err := os.OpenRoot(in.Dir)
	if err != nil {
		return result, err
	}
	defer root.Close()
	lock, err := readLock(root)
	if err != nil {
		return result, err
	}
	if lock[id] == nil {
		return result, fmt.Errorf("%s was not installed from a source; delete its directory yourself if you no longer want it", id)
	}
	enabled, fromFile, err := in.enabledIDs()
	if err != nil {
		return result, err
	}
	result.InConfig = !fromFile && enabled[id]
	if fromFile && enabled[id] {
		if err := in.disable(id); err != nil {
			return result, err
		}
		result.WasEnabled = true
	}
	if err := root.RemoveAll(id); err != nil {
		return result, err
	}
	if err := root.RemoveAll(previousDir + "/" + id); err != nil {
		return result, err
	}
	_ = root.Remove(previousDir) // only succeeds once no rollback copies remain
	delete(lock, id)
	return result, writeLock(root, lock)
}

func (in *Installer) disable(id string) error {
	data, _, err := ReadSettings(in.Dir)
	if err != nil {
		return err
	}
	settings, err := ParseSettings(data)
	if err != nil {
		return err
	}
	kept := make([]string, 0, len(settings.Enabled))
	for _, enabled := range settings.Enabled {
		if enabled != id {
			kept = append(kept, enabled)
		}
	}
	next, err := SettingsBytes(data, kept)
	if err != nil {
		return err
	}
	return WriteSettings(in.Dir, next)
}

// Listed is one extension directory with its install record, if any.
type Listed struct {
	Entry
	Installed *Installed
	Enabled   bool
}

// List reports every extension in the directory. enabledKnown is false when
// neither extensions.yaml nor serve.extensions lists anything, which is also
// the case when serve's --extensions flag is the only source.
func (in *Installer) List() (items []Listed, enabledKnown bool, err error) {
	lock, err := ReadLock(in.Dir)
	if err != nil {
		return nil, false, err
	}
	enabled, fromFile, err := in.enabledIDs()
	if err != nil {
		return nil, false, err
	}
	exists := fromFile || len(in.ConfigEnabled) > 0
	root, err := os.OpenRoot(in.Dir)
	if os.IsNotExist(err) {
		return nil, exists, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil, false, err
	}
	for _, d := range entries {
		if !d.IsDir() || !ValidID(d.Name()) {
			continue
		}
		e, _, ok := loadExtensionEntry(root, d.Name())
		if !ok {
			continue
		}
		items = append(items, Listed{Entry: e, Installed: lock[e.ID], Enabled: enabled[e.ID]})
	}
	return items, exists, nil
}

// enabledIDs returns the enabled list serve would use without boot flags:
// extensions.yaml when it exists, otherwise serve.extensions from config.
func (in *Installer) enabledIDs() (enabled map[string]bool, fromFile bool, err error) {
	ids := in.ConfigEnabled
	data, exists, err := ReadSettings(in.Dir)
	if err != nil {
		return nil, false, err
	}
	if exists {
		settings, err := ParseSettings(data)
		if err != nil {
			return nil, true, err
		}
		ids = settings.Enabled
	}
	enabled = map[string]bool{}
	for _, id := range ids {
		enabled[id] = true
	}
	return enabled, exists, nil
}

// checkNotEnabled refuses to install an ID the enabled list already names:
// the next rescan would turn it on without the user choosing to. IDs listed in
// serve.extensions count even when extensions.yaml exists, since deleting that
// file would bring the config list back.
func (in *Installer) checkNotEnabled(id string) error {
	enabled, fromFile, err := in.enabledIDs()
	if err != nil {
		return err
	}
	where := ""
	switch {
	case enabled[id] && fromFile:
		where = SettingsFile
	case slices.Contains(in.ConfigEnabled, id):
		where = "serve.extensions in your config"
	default:
		return nil
	}
	return fmt.Errorf("%s is already in the enabled list (%s); remove it there or choose another ID", id, where)
}

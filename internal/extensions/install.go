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
	// Official is true when the source is in the term-llm organization and the
	// commit is on that repository's default branch.
	Official bool
	// OfficialUnverified explains why a source in the term-llm organization
	// does not count as official; empty otherwise.
	OfficialUnverified string
	files              map[string][]byte
	databaseDigest     string
	// previous holds the installed files an update replaces.
	previous map[string][]byte
	// installedState fingerprints the installed extension files an update
	// was planned against; Apply refuses if they changed since.
	installedState string
}

// Changes summarizes how an update differs from the installed files.
type Changes struct {
	Added   []string
	Removed []string
	Changed []string
	// Dropped lists files in the installed copy that are not extension files
	// (for example local build output). Updates do not carry them over.
	Dropped []string
	// Edited lists extension files changed or added in the installed copy since
	// it was installed whose edits the update would replace.
	Edited []string
	// EditedUnknown is true when the install record predates per-file hashes
	// and the installed files no longer match it, so Edited cannot be listed.
	EditedUnknown bool
}

// OverwritesLocalEdits reports whether an update replaces files edited since
// install.
func (p *Plan) OverwritesLocalEdits() bool {
	return p.Changes != nil && (len(p.Changes.Edited) > 0 || p.Changes.EditedUnknown)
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
		return nil, fmt.Errorf("invalid extension ID %q; choose one with --name (lowercase letters, numbers and hyphens)", id)
	}
	if err := in.recoverInterrupted(); err != nil {
		return nil, err
	}
	lock, err := ReadLock(in.Dir)
	if err != nil {
		return nil, err
	}
	if current := lock[id]; current != nil {
		if current.Source.SameRepository(src) {
			return nil, fmt.Errorf("%s is already installed from %s; use `term-llm extensions update %s`", id, current.Source, id)
		}
		return nil, fmt.Errorf("%s is already installed from %s; remove it first or choose another --name", id, current.Source)
	}
	if exists, err := in.exists(id); err != nil {
		return nil, err
	} else if exists {
		return nil, fmt.Errorf("a local extension named %s already exists; choose another --name", id)
	}
	if err := in.checkNotEnabled(id); err != nil {
		return nil, err
	}
	return in.plan(ctx, id, src, nil)
}

// PlanUpdate resolves the ref an installed extension tracks, or ref when
// non-empty, and compares the result with the installed files.
func (in *Installer) PlanUpdate(ctx context.Context, id, ref string) (*Plan, error) {
	if err := in.recoverInterrupted(); err != nil {
		return nil, err
	}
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
	e, program, err := inspectFiles(p.files)
	if err != nil {
		return nil, fmt.Errorf("%s is not a valid extension: %w", src, err)
	}
	p.Manifest = e.Manifest
	p.HasJS = e.JS != ""
	if program != nil {
		p.databaseDigest = ContentHash(program)
	}
	in.checkOfficial(ctx, p)
	if current != nil {
		// Read the installed copy under the lock so a concurrent change
		// can't be half-seen.
		if err := in.locked(func(root *os.Root) error { return readCurrent(root, p) }); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// inspectFiles applies the scanner's manifest and entry-point rules to an
// in-memory file set keyed by relative path.
func inspectFiles(files map[string][]byte) (Entry, map[string][]byte, error) {
	var e Entry
	if err := yaml.Unmarshal(files["extension.yaml"], &e.Manifest); err != nil {
		return e, nil, fmt.Errorf("parse extension.yaml: %w", err)
	}
	if err := validateExtensionManifest(&e); err != nil {
		return e, nil, err
	}
	if err := checkEntryPoints(&e, files); err != nil {
		return e, nil, err
	}
	program, err := databaseProgram(files, e.Database)
	return e, program, err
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
func readInstalled(root *os.Root, id string) (map[string][sha256.Size]byte, []string, error) {
	hashes := map[string][sha256.Size]byte{}
	var dropped []string
	entries := 0
	err := fs.WalkDir(root.FS(), id, func(p string, d fs.DirEntry, walkErr error) error {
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
func readInstalledFiles(root *os.Root, id string, names []string) (map[string][]byte, error) {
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
// .previous/<id> so Rollback can restore it. Any failure, including a crash,
// restores the directory and lock to how they were.
func (in *Installer) Apply(p *Plan) error {
	if p.databaseDigest != "" {
		return fmt.Errorf("%s contains server-side SQL and requires explicit database approval", p.ID)
	}
	return in.ApplyWithDatabaseApproval(p)
}

// ApplyWithDatabaseApproval applies a plan after CLI consent to its exact SQL.
func (in *Installer) ApplyWithDatabaseApproval(p *Plan) error {
	if p.UpToDate {
		return nil
	}
	return in.locked(func(root *os.Root) error { return in.apply(root, p) })
}

func (in *Installer) apply(root *os.Root, p *Plan) error {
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
	t, err := beginTxn(root, p.ID)
	if err != nil {
		return err
	}
	defer t.abortUnlessDone()
	staging := ".staging-" + p.ID + "-" + randomSuffix()
	if err := t.stage(staging, p.files); err != nil {
		return fmt.Errorf("write %s: %w", p.ID, err)
	}
	if err := validateStagedExtension(root, staging, p); err != nil {
		return err
	}
	previous := previousDir + "/" + p.ID
	replaced := false
	if p.Current != nil {
		// Checked last before moving anything: an editor or the extension
		// builder may have saved a file since the plan was shown.
		if installed, _, err := readInstalled(root, p.ID); err != nil {
			return err
		} else if installedState(installed) != p.installedState {
			return fmt.Errorf("files in %s changed since this was planned; run the command again", p.ID)
		}
		// Keep the old rollback copy until the new version is recorded.
		if _, err := root.Lstat(previous); err == nil {
			if err := t.rename(previous, ".discard-"+p.ID+"-"+randomSuffix()); err != nil {
				return err
			}
		}
		if err := root.MkdirAll(previousDir, 0755); err != nil {
			return err
		}
		if _, err := root.Lstat(p.ID); err == nil {
			if err := t.rename(p.ID, previous); err != nil {
				return fmt.Errorf("move %s aside: %w", p.ID, err)
			}
			replaced = true
		}
	}
	if p.databaseDigest != "" {
		if err := recordDatabaseApproval(in.Dir, p.ID, p.databaseDigest); err != nil {
			return fmt.Errorf("record database approval for %s: %w", p.ID, err)
		}
	}
	if err := t.rename(staging, p.ID); err != nil {
		return fmt.Errorf("install %s: %w", p.ID, err)
	}
	entry := &Installed{Source: p.Source, Commit: p.Commit, ContentHash: ContentHash(p.files), Files: fileHashes(p.files), HasJS: p.HasJS, InstalledAt: in.now().UTC()}
	if replaced {
		prev := *p.Current
		prev.Previous = nil
		entry.Previous = &prev
	}
	lock[p.ID] = entry
	if err := t.commit(lock); err != nil {
		return fmt.Errorf("record %s: %w", p.ID, err)
	}
	return nil
}

func validateStagedExtension(root *os.Root, staging string, p *Plan) error {
	e, _, program, ok := loadExtensionEntry(root, staging)
	if !ok {
		return fmt.Errorf("staged extension %s is missing extension.yaml", p.ID)
	}
	if e.Error != "" {
		return fmt.Errorf("%s is not a valid extension: %s", p.ID, e.Error)
	}
	digest := ""
	if program != nil {
		digest = ContentHash(program)
	}
	if digest != p.databaseDigest {
		return fmt.Errorf("database files for %s changed since the plan was reviewed; run the command again", p.ID)
	}
	return nil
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
	dirs := map[string]bool{}
	defer func() {
		// Deepest first, so each directory's entries are durable before its
		// parent's.
		names := make([]string, 0, len(dirs))
		for d := range dirs {
			names = append(names, d)
		}
		sort.Slice(names, func(i, j int) bool { return strings.Count(names[i], "/") > strings.Count(names[j], "/") })
		for _, d := range names {
			syncDir(root, d)
		}
	}()
	for _, name := range sortedKeys(files) {
		target := dir + "/" + name
		for d := path.Dir(target); d != "." && !dirs[d]; d = path.Dir(d) {
			dirs[d] = true
		}
		if err := root.MkdirAll(path.Dir(target), 0755); err != nil {
			return err
		}
		f, err := root.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
		if err != nil {
			return err
		}
		if _, err = f.Write(files[name]); err == nil {
			err = f.Sync()
		}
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
	var restored *Installed
	err := in.locked(func(root *os.Root) error {
		var err error
		restored, err = rollback(root, id)
		return err
	})
	return restored, err
}

func rollback(root *os.Root, id string) (*Installed, error) {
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
	t, err := beginTxn(root, id)
	if err != nil {
		return nil, err
	}
	defer t.abortUnlessDone()
	swap := ".rollback-" + id + "-" + randomSuffix()
	if err := t.rename(id, swap); err != nil {
		return nil, fmt.Errorf("move %s aside: %w", id, err)
	}
	if err := t.rename(previous, id); err != nil {
		return nil, fmt.Errorf("restore %s: %w", id, err)
	}
	if err := t.rename(swap, previous); err != nil {
		return nil, fmt.Errorf("keep replaced %s: %w", id, err)
	}
	restored := *current.Previous
	newer := *current
	newer.Previous = nil
	restored.Previous = &newer
	lock[id] = &restored
	if err := t.commit(lock); err != nil {
		return nil, fmt.Errorf("record %s: %w", id, err)
	}
	return &restored, nil
}

// Records returns the install records, after resolving any change an
// interrupted command left behind.
func (in *Installer) Records() (map[string]*Installed, error) {
	if err := in.recoverInterrupted(); err != nil {
		return nil, err
	}
	return ReadLock(in.Dir)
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
	err := in.locked(func(root *os.Root) error {
		var err error
		result, err = in.remove(root, id)
		return err
	})
	return result, err
}

func (in *Installer) remove(root *os.Root, id string) (Removed, error) {
	var result Removed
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
	t, err := beginTxn(root, id)
	if err != nil {
		return result, err
	}
	defer t.abortUnlessDone()
	// Move both copies aside; they are deleted once the lock entry is gone.
	for _, dir := range []string{id, previousDir + "/" + id} {
		if _, err := root.Lstat(dir); err == nil {
			if err := t.rename(dir, ".discard-"+id+"-"+randomSuffix()); err != nil {
				return result, fmt.Errorf("remove %s: %w", dir, err)
			}
		} else if !os.IsNotExist(err) {
			return result, err
		}
	}
	delete(lock, id)
	if err := t.commit(lock); err != nil {
		return result, fmt.Errorf("record %s: %w", id, err)
	}
	_ = root.Remove(previousDir) // only succeeds once no rollback copies remain
	return result, nil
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
	lock, err := in.Records()
	if err != nil {
		return nil, false, err
	}
	enabled, fromFile, err := in.enabledIDs()
	if err != nil {
		return nil, false, err
	}
	exists := fromFile || len(in.ConfigEnabled) > 0
	canonical, err := canonicalApprovalPath(in.Dir)
	if os.IsNotExist(err) {
		return nil, exists, nil
	}
	if err != nil {
		return nil, false, err
	}
	root, err := os.OpenRoot(canonical)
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
		e, _, _, ok := loadApprovedExtension(root, d.Name())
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
// the next rescan would turn it on without the user choosing to.
func (in *Installer) checkNotEnabled(id string) error {
	enabled, fromFile, err := in.enabledIDs()
	if err != nil {
		return err
	}
	if !enabled[id] {
		return nil
	}
	where := SettingsFile
	if !fromFile {
		where = "serve.extensions in your config"
	}
	return fmt.Errorf("%s is already in the enabled list (%s); remove it there or choose another --name", id, where)
}

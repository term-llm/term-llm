// Package extensions discovers trusted local CSS/JavaScript web extensions.
// Reload captures assets in memory so a document never mixes partially edited files.
package extensions

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

const MaxBytes = 32 << 20
const MaxFiles = 512

var validID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

type Manifest struct {
	Title         string `yaml:"title" json:"title"`
	Description   string `yaml:"description" json:"description"`
	FormatVersion int    `yaml:"format_version" json:"format_version"`
	CSS           string `yaml:"css" json:"css,omitempty"`
	JS            string `yaml:"js" json:"js,omitempty"`
	Database      bool   `yaml:"database" json:"database,omitempty"`
	// Icons is an SVG sprite whose <symbol id> elements replace web UI icons by name.
	Icons string `yaml:"icons" json:"icons,omitempty"`
}
type Entry struct {
	Manifest
	ID          string   `json:"id"`
	IconSymbols []string `json:"icon_symbols,omitempty"`
	Error       string   `json:"error,omitempty"`
}
type Snapshot struct {
	Directory      string   `json:"directory"`
	Enabled        []string `json:"enabled"`
	Entries        []Entry  `json:"entries"`
	Errors         []string `json:"errors"`
	Generation     string   `json:"generation"`
	Source         string   `json:"source"`
	Disabled       bool     `json:"disabled"`
	ConfigRevision string   `json:"config_revision"`
	ConfigPath     string   `json:"config_path"`
	assets         map[string][]byte
	databases      map[string]map[string][]byte
}
type Manager struct {
	mu      sync.RWMutex
	current *Snapshot
}

func NewManager() *Manager   { return &Manager{} }
func ValidID(id string) bool { return validID.MatchString(id) }
func ValidateEnabled(ids []string) error {
	if len(ids) > 64 {
		return fmt.Errorf("at most 64 extensions may be enabled")
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if !ValidID(id) || seen[id] {
			return fmt.Errorf("invalid or duplicate extension ID %q", id)
		}
		seen[id] = true
	}
	return nil
}
func safePath(p string) bool {
	return p != "" && fs.ValidPath(p) && !strings.Contains(p, "\\") && !strings.HasPrefix(p, ".")
}
func supported(p string) bool {
	switch strings.ToLower(path.Ext(p)) {
	case ".css", ".js", ".mjs", ".json", ".png", ".jpg", ".jpeg", ".gif", ".webp", ".svg", ".woff", ".woff2", ".ttf", ".otf":
		return true
	}
	return false
}
func scan(dir string, ids []string) (*Snapshot, error) {
	if err := ValidateEnabled(ids); err != nil {
		return nil, err
	}
	s := &Snapshot{Directory: dir, Enabled: append([]string{}, ids...), Entries: []Entry{}, Errors: []string{}, assets: map[string][]byte{}}
	canonical, err := canonicalApprovalPath(dir)
	var entries []fs.DirEntry
	var root *os.Root
	if err == nil {
		root, err = os.OpenRoot(canonical)
		if err == nil {
			defer root.Close()
			entries, err = fs.ReadDir(root.FS(), ".")
		}
	}
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	total := 0
	for _, d := range entries {
		if !d.IsDir() || !ValidID(d.Name()) {
			continue
		}
		id := d.Name()
		e, files, program, ok := loadApprovedExtension(root, id)
		if !ok {
			continue
		}
		if e.Error == "" {
			// Only enabled assets consume snapshot memory or become web-accessible.
			total, err = s.addEnabledFiles(id, files, program, ids, total)
			if err != nil {
				return nil, err
			}
		}
		s.Entries = append(s.Entries, e)
	}
	s.collectErrors(ids)
	s.Generation = snapshotGeneration(s, ids)
	return s, nil
}

// loadExtensionEntry reads, validates and walks a single extension directory.
// A failure is reported through the entry's Error field; ok is false when the
// directory has no extension.yaml and is therefore not an extension at all.
func loadExtensionEntry(root *os.Root, id string) (Entry, map[string][]byte, map[string][]byte, bool) {
	e := Entry{ID: id}
	data, err := readBounded(root, path.Join(id, "extension.yaml"), 64<<10)
	if os.IsNotExist(err) {
		return Entry{}, nil, nil, false
	}
	if err == nil {
		err = yaml.Unmarshal(data, &e.Manifest)
	}
	if err == nil {
		err = validateExtensionManifest(&e)
	}
	var files map[string][]byte
	if err == nil {
		files, err = walkExtensionFiles(root, id)
	}
	if err == nil {
		err = checkEntryPoints(&e, files)
	}
	var program map[string][]byte
	if err == nil {
		program, err = databaseProgram(files, e.Database)
	}
	if err != nil {
		e.Error = err.Error()
	}
	return e, files, program, true
}

// checkEntryPoints confirms each manifest entry point exists among the files
// keyed by relative path and reads the icon sprite's symbols.
func checkEntryPoints(e *Entry, files map[string][]byte) error {
	for _, entry := range []string{e.CSS, e.JS, e.Icons} {
		if entry != "" && files[entry] == nil {
			return fmt.Errorf("entry point %s is missing", entry)
		}
	}
	if e.Icons != "" {
		var err error
		e.IconSymbols, err = iconSymbols(files[e.Icons])
		return err
	}
	return nil
}

// validateExtensionManifest reports the first manifest validation failure. A
// read or unmarshal failure is reported by the caller instead, so only a fully
// parsed manifest is validated here.
func validateExtensionManifest(e *Entry) error {
	if e.Database && e.JS == "" {
		return fmt.Errorf("database: true requires a js entry")
	}
	if e.Title == "" || e.FormatVersion != 1 || (e.CSS == "" && e.JS == "" && e.Icons == "") {
		return fmt.Errorf("title, format_version: 1 and a css, js or icons entry are required")
	}
	if e.Icons != "" && (!safePath(e.Icons) || path.Ext(e.Icons) != ".svg") {
		return fmt.Errorf("icons must be a relative SVG path")
	}
	if inDatabaseDir(e.CSS) || inDatabaseDir(e.JS) || inDatabaseDir(e.Icons) {
		return fmt.Errorf("entry points cannot be in the private database directory")
	}
	if (e.CSS != "" && (!safePath(e.CSS) || path.Ext(e.CSS) != ".css")) || (e.JS != "" && (!safePath(e.JS) || (path.Ext(e.JS) != ".js" && path.Ext(e.JS) != ".mjs"))) {
		return fmt.Errorf("entry points must be relative CSS/JS paths")
	}
	return nil
}

// walkExtensionFiles captures public assets and private SQL, bounded
// by the per-file, per-extension and file-count limits.
func walkExtensionFiles(root *os.Root, id string) (map[string][]byte, error) {
	files := map[string][]byte{}
	count := 0
	size, sqlSize := 0, 0
	err := fs.WalkDir(root.FS(), id, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlinks are not supported: %s", d.Name())
		}
		if p == id {
			return nil
		}
		rel := strings.TrimPrefix(p, id+"/")
		private := inDatabaseDir(rel)
		if private {
			if err := checkDatabasePath(rel, d.IsDir()); err != nil {
				return err
			}
		}
		if d.IsDir() || !safePath(rel) || (!private && !supported(rel)) {
			return nil
		}
		count++
		if count > MaxFiles {
			return fmt.Errorf("too many assets (limit %d)", MaxFiles)
		}
		limit := MaxBytes
		if private {
			limit = maxDatabaseBytes - sqlSize
		}
		b, err := readBounded(root, p, limit)
		if err != nil {
			return err
		}
		if private {
			sqlSize += len(b)
		}
		size += len(b)
		if size > MaxBytes {
			return fmt.Errorf("extension exceeds %d bytes", MaxBytes)
		}
		files[rel] = b
		return nil
	})
	return files, err
}

// addEnabledFiles keeps disabled files out of memory and SQL off the web surface.
func (s *Snapshot) addEnabledFiles(id string, files, program map[string][]byte, ids []string, total int) (int, error) {
	for _, enabled := range ids {
		if enabled != id {
			continue
		}
		for name, b := range files {
			total += len(b)
			if total > MaxBytes {
				return total, fmt.Errorf("enabled extensions exceed %d bytes", MaxBytes)
			}
			if _, private := program[name]; !private {
				s.assets[id+"/"+name] = b
			}
		}
		if program != nil {
			if s.databases == nil {
				s.databases = make(map[string]map[string][]byte)
			}
			s.databases[id] = program
		}
		break
	}
	return total, nil
}

// collectErrors records the enabled extensions that failed to load or that do
// not exist in the scanned directory.
func (s *Snapshot) collectErrors(ids []string) {
	for _, id := range ids {
		found := false
		for _, e := range s.Entries {
			if e.ID == id {
				found = true
				if e.Error != "" {
					s.Errors = append(s.Errors, id+": "+e.Error)
				}
			}
		}
		if !found {
			s.Errors = append(s.Errors, id+": extension not found")
		}
	}
}

// snapshotGeneration hashes enabled ids, their entry points and their asset
// contents so any edit produces a new client-visible generation.
func snapshotGeneration(s *Snapshot, ids []string) string {
	h := sha256.New()
	for _, id := range ids {
		fmt.Fprintf(h, "%s\x00", id)
		if program := s.databases[id]; program != nil {
			fmt.Fprintf(h, "database\x00%s\x00", ContentHash(program))
		}
		for _, entry := range s.Entries {
			if entry.ID == id {
				fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\x00", entry.CSS, entry.JS, entry.Icons, entry.Error)
			}
		}
	}
	keys := make([]string, 0, len(s.assets))
	for k := range s.assets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(h, "%s\x00%d\x00", k, len(s.assets[k]))
		h.Write(s.assets[k])
	}
	return hex.EncodeToString(h.Sum(nil))[:20]
}
func readBounded(root *os.Root, p string, limit int) ([]byte, error) {
	info, err := root.Lstat(p)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file: %s", p)
	}
	if info.Size() > int64(limit) {
		return nil, fmt.Errorf("file exceeds size limit: %s", p)
	}
	f, err := root.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if len(b) > limit {
		return nil, fmt.Errorf("file grew past size limit: %s", p)
	}
	return b, err
}
func (m *Manager) Reload(dir string, ids []string, source string, disabled bool, revision, configPath string) error {
	var s *Snapshot
	var err error
	if disabled {
		// The process kill switch must work even when the directory is broken.
		s = &Snapshot{Directory: dir, Enabled: []string{}, Entries: []Entry{}, Errors: []string{}, Generation: "disabled", assets: map[string][]byte{}}
	} else {
		s, err = scan(dir, ids)
	}
	if err != nil {
		return err
	}
	s.Source = source
	s.Disabled = disabled
	s.ConfigRevision = revision
	s.ConfigPath = configPath
	m.mu.Lock()
	m.current = s
	m.mu.Unlock()
	return nil
}

// Status returns a detached copy; callers must not mutate the active snapshot.
func (m *Manager) Status() Snapshot {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.current == nil {
		return Snapshot{Enabled: []string{}, Entries: []Entry{}, Errors: []string{}}
	}
	s := *m.current
	s.Enabled = append([]string{}, s.Enabled...)
	s.Entries = append([]Entry{}, s.Entries...)
	s.Errors = append([]string{}, s.Errors...)
	s.assets = nil
	s.databases = nil
	return s
}
func (m *Manager) Asset(generation, name string) ([]byte, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.current == nil || m.current.Generation != generation {
		return nil, false
	}
	b, ok := m.current.assets[name]
	return b, ok
}

// Database returns the approved server-side SQL for an enabled extension in
// exactly this generation. The caller receives detached bytes, not the snapshot.
func (m *Manager) Database(generation, id string) (map[string][]byte, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.current == nil || m.current.Generation != generation {
		return nil, false
	}
	program, ok := m.current.databases[id]
	if !ok {
		return nil, false
	}
	files := make(map[string][]byte, len(program))
	for name, data := range program {
		files[name] = bytes.Clone(data)
	}
	return files, true
}

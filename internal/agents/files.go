package agents

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
)

var (
	ErrInvalidAgentFile   = errors.New("invalid agent file request")
	ErrAgentFileConflict  = errors.New("agent file conflict")
	ErrAgentFilesReadOnly = errors.New("agent files are read-only")
	// Registry instances can address the same on-disk files. A shared lock
	// also covers lookup aliases on case-insensitive filesystems. Readers do
	// not observe intermediate states of API saves; CLI processes are separate.
	agentFilesMu sync.RWMutex
)

// AgentFileEntry describes one immediate child of a native agent directory.
type AgentFileEntry struct {
	Path       string `json:"path"`
	Kind       string `json:"kind"`
	Size       int64  `json:"size"`
	Executable bool   `json:"executable"`
}

// AgentFile contains raw bytes and a revision for optimistic concurrency.
type AgentFile struct {
	Data       []byte `json:"data"`
	Revision   string `json:"revision"`
	Executable bool   `json:"executable"`
}

// ListAgentFiles returns one level of raw source entries in name order. Links
// and other special entries are not part of the editable file tree.
func (r *Registry) ListAgentFiles(name, dir string) ([]AgentFileEntry, error) {
	if dir == "" {
		dir = "."
	} else if err := validateAgentFilePath(dir); err != nil {
		return nil, err
	}
	agentFilesMu.RLock()
	defer agentFilesMu.RUnlock()
	scope, err := r.openAgentFiles(name, false)
	if err != nil {
		return nil, err
	}
	defer scope.close()
	info, err := scope.info(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%w: %q is not a directory", ErrInvalidAgentFile, dir)
	}
	entries, err := fs.ReadDir(scope.fsys, dir)
	if err != nil {
		return nil, agentFileIO("list", dir, err)
	}
	files := make([]AgentFileEntry, 0, len(entries))
	for _, entry := range entries {
		child := path.Join(dir, entry.Name())
		if validateAgentFilePath(child) != nil {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, agentFileIO("inspect", child, err)
		}
		switch {
		case info.IsDir():
			files = append(files, AgentFileEntry{Path: child, Kind: "directory"})
		case info.Mode().IsRegular():
			files = append(files, AgentFileEntry{Path: child, Kind: "file", Size: info.Size(), Executable: agentFileExecutable(info.Mode())})
		}
	}
	return files, nil
}

// ReadAgentFile reads original source, without preferences, prompt expansion,
// or extraction of builtin resources to a writable cache.
func (r *Registry) ReadAgentFile(name, file string) (AgentFile, error) {
	if err := validateAgentFilePath(file); err != nil {
		return AgentFile{}, err
	}
	agentFilesMu.RLock()
	defer agentFilesMu.RUnlock()
	scope, err := r.openAgentFiles(name, false)
	if err != nil {
		return AgentFile{}, err
	}
	defer scope.close()
	return scope.read(file)
}

type agentFileScope struct {
	name   string   // canonical on-disk lookup key for writes
	root   *os.Root // nil for embedded builtins
	fsys   fs.FS
	source AgentSource
}

func (s agentFileScope) close() {
	if s.root != nil {
		s.root.Close()
	}
}

func (r *Registry) openAgentFiles(name string, forWrite bool) (agentFileScope, error) {
	if !IsSafeLookupName(name) || !filepath.IsLocal(name) {
		return agentFileScope{}, fmt.Errorf("%w: invalid agent lookup name %q", ErrInvalidAgentFile, name)
	}
	// These registry inputs are immutable. Do not use Get: its cached,
	// parsed, preference-merged result can't represent files in a broken
	// definition being repaired or tell us their current raw contents.
	for _, sp := range r.searchPaths {
		scope, err := openDiskAgentFiles(sp, name, forWrite)
		if !errors.Is(err, fs.ErrNotExist) {
			return scope, err
		}
	}
	if r.useBuiltin {
		dir := "builtin/" + name
		if _, err := fs.Stat(builtinFS, dir+"/agent.yaml"); err == nil {
			embedded, err := fs.Sub(builtinFS, dir)
			return agentFileScope{fsys: embedded, source: SourceBuiltin}, err
		}
	}
	return agentFileScope{}, fmt.Errorf("%w: %q", ErrNotFound, name)
}

func openDiskAgentFiles(sp searchPath, name string, forWrite bool) (agentFileScope, error) {
	base, err := os.OpenRoot(sp.path)
	if err != nil {
		return agentFileScope{}, agentFileIO("open agent collection", "", err)
	}
	defer base.Close()
	info, err := base.Lstat(name)
	if err != nil {
		return agentFileScope{}, agentFileIO("inspect agent directory", name, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return agentFileScope{}, fmt.Errorf("%w: agent directory %q is a symbolic link", ErrInvalidAgentFile, name)
	}
	if !info.IsDir() {
		return agentFileScope{}, fs.ErrNotExist
	}
	root, err := base.OpenRoot(name)
	if err != nil {
		return agentFileScope{}, agentFileIO("open agent directory", name, err)
	}
	scope := agentFileScope{root: root, fsys: root.FS(), source: sp.source}
	if _, err := scope.regularInfo("agent.yaml"); err != nil {
		scope.close()
		return agentFileScope{}, err
	}
	if forWrite && sp.source == SourceUser {
		scope.name, err = agentFileWriteName(base, root, name)
		if err != nil {
			scope.close()
			return agentFileScope{}, err
		}
	}
	return scope, nil
}

// Use the directory entry spelling the native catalog enumerates. Filesystem
// aliases include Unicode normalization on macOS and are not equivalent to a
// string case fold. No listing is needed for reads or normal agent resolution.
func agentFileWriteName(base, agentDir *os.Root, requested string) (string, error) {
	entries, err := fs.ReadDir(base.FS(), ".")
	if err != nil {
		return "", agentFileIO("list agent collection", "", err)
	}
	for _, entry := range entries {
		if entry.IsDir() && entry.Name() == requested {
			return requested, nil
		}
	}
	opened, err := agentDir.Stat(".")
	if err != nil {
		return "", agentFileIO("inspect agent directory", requested, err)
	}
	for _, entry := range entries {
		// Existing legacy names need only be safe, not match the new-name grammar.
		if !entry.IsDir() || !IsSafeLookupName(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if err == nil && os.SameFile(info, opened) {
			return entry.Name(), nil
		}
	}
	return "", fmt.Errorf("%w: cannot identify the directory entry for agent %q", ErrAgentFileConflict, requested)
}

func (s agentFileScope) info(file string) (fs.FileInfo, error) {
	if s.root == nil {
		info, err := fs.Stat(s.fsys, file)
		return info, agentFileIO("inspect", file, err)
	}
	return inspectAgentFilePath(s.root, file)
}

// Lstat the components so even links targeting a location within the root
// aren't used as editor paths. Root confines the subsequent I/O independently.
func inspectAgentFilePath(root *os.Root, file string) (fs.FileInfo, error) {
	var info fs.FileInfo
	var err error
	parts := strings.Split(file, "/")
	for i := range parts {
		prefix := strings.Join(parts[:i+1], "/")
		info, err = root.Lstat(prefix)
		if err != nil {
			return nil, agentFileIO("inspect", prefix, err)
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return nil, fmt.Errorf("%w: %q is a symbolic link", ErrInvalidAgentFile, prefix)
		}
		if i < len(parts)-1 && !info.IsDir() {
			return nil, fmt.Errorf("%w: %q is not a directory", ErrInvalidAgentFile, prefix)
		}
	}
	return info, nil
}

func (s agentFileScope) regularInfo(file string) (fs.FileInfo, error) {
	info, err := s.info(file)
	if err == nil && !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %q is not a regular file", ErrInvalidAgentFile, file)
	}
	return info, err
}

func (s agentFileScope) open(file string) (fs.File, fs.FileInfo, error) {
	if _, err := s.regularInfo(file); err != nil {
		return nil, nil, err
	}
	f, err := s.fsys.Open(file)
	if err != nil {
		return nil, nil, agentFileIO("open", file, err)
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = ErrInvalidAgentFile
	}
	if err != nil {
		f.Close()
		return nil, nil, agentFileIO("inspect", file, err)
	}
	return f, info, nil
}

func (s agentFileScope) read(file string) (AgentFile, error) {
	f, info, err := s.open(file)
	if err != nil {
		return AgentFile{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return AgentFile{}, agentFileIO("read", file, err)
	}
	return AgentFile{Data: data, Revision: agentFileRevision(sha256.Sum256(data), info.Mode()), Executable: agentFileExecutable(info.Mode())}, nil
}

func agentFileRevision(sum [sha256.Size]byte, mode fs.FileMode) string {
	return fmt.Sprintf("%x-%03o", sum, mode.Perm())
}

func agentFileExecutable(mode fs.FileMode) bool { return mode.Perm()&0o111 != 0 }

func validateAgentFilePath(file string) error {
	_, err := filepath.Localize(file)
	if err != nil || file == "." || strings.ContainsAny(file, "\\\x00") {
		return fmt.Errorf("%w: expected a relative agent file path, got %q", ErrInvalidAgentFile, file)
	}
	return nil
}

// Keep underlying error kinds while avoiding rooted paths from OS errors in
// user-facing messages. file is a root-relative, validated path or lookup key.
func agentFileIO(op, file string, err error) error {
	if err == nil {
		return nil
	}
	switch e := err.(type) {
	case *fs.PathError:
		err = e.Err
	case *os.LinkError:
		err = e.Err
	}
	if file == "" {
		return fmt.Errorf("%s: %w", op, err)
	}
	return fmt.Errorf("%s %q: %w", op, file, err)
}

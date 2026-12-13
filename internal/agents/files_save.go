package agents

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
)

// AgentFileEdit supplies complete new file contents. A nil edit deletes a
// file; a nil Executable preserves the existing execute bits, if any.
type AgentFileEdit struct {
	Data       []byte
	Executable *bool
}

// AgentFilesSaved identifies the actual agent lookup key and changed revisions.
type AgentFilesSaved struct {
	Name      string             `json:"name"`
	Revisions map[string]*string `json:"revisions"`
}

// CreateAgentFiles creates a native user agent without touching any existing
// user directory. As in the CLI, the user copy can shadow a builtin or an
// agent on a configured search path.
func (r *Registry) CreateAgentFiles(name string, files map[string]*AgentFileEdit) (AgentFilesSaved, error) {
	if !IsLookupName(name) || validateAgentFilePath(name) != nil {
		return AgentFilesSaved{}, fmt.Errorf("%w: invalid new agent lookup name %q", ErrInvalidAgentFile, name)
	}
	if err := validateAgentEdits(files, true); err != nil {
		return AgentFilesSaved{}, err
	}
	if err := validateAgentDefinition(name, files["agent.yaml"].Data); err != nil {
		return AgentFilesSaved{}, err
	}

	agentFilesMu.Lock()
	defer agentFilesMu.Unlock()
	for _, sp := range r.searchPaths {
		if sp.source == SourceUser {
			return createAgentFiles(sp.path, name, files)
		}
	}
	return AgentFilesSaved{}, errors.New("user agent collection is unavailable")
}

func createAgentFiles(userDir, name string, files map[string]*AgentFileEdit) (result AgentFilesSaved, err error) {
	if err := os.MkdirAll(userDir, 0o700); err != nil {
		return result, agentFileIO("create user agent collection", "", err)
	}
	base, err := os.OpenRoot(userDir)
	if err != nil {
		return result, agentFileIO("open user agent collection", "", err)
	}
	defer base.Close()
	// Exclusive, portable name reservation. agent.yaml is published last, so
	// the native registry won't discover an incomplete new agent.
	if err := base.Mkdir(name, 0o700); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return result, fmt.Errorf("%w: user agent path %q already exists", ErrAgentFileConflict, name)
		}
		return result, agentFileIO("create agent directory", name, err)
	}
	defer func() {
		if err != nil {
			// Don't recursively remove paths another process may have added.
			err = errors.Join(err, agentFileIO("remove incomplete agent directory", name, base.Remove(name)))
		}
	}()
	root, err := base.OpenRoot(name)
	if err != nil {
		return result, agentFileIO("open agent directory", name, err)
	}
	defer root.Close()
	canonicalName, err := agentFileWriteName(base, root, name)
	if err != nil {
		return result, err
	}
	return saveAgentEdits(root, canonicalName, planNewAgentEdits(files))
}

// UpdateAgentFiles applies sparse changes after checking every supplied
// condition and validating the resulting native definition.
func (r *Registry) UpdateAgentFiles(name string, files map[string]*AgentFileEdit, ifMatch map[string]*string) (AgentFilesSaved, error) {
	if err := validateAgentEdits(files, false); err != nil {
		return AgentFilesSaved{}, err
	}
	for file := range ifMatch {
		if err := validateAgentFilePath(file); err != nil {
			return AgentFilesSaved{}, err
		}
	}

	agentFilesMu.Lock()
	defer agentFilesMu.Unlock()
	scope, err := r.openAgentFiles(name, true)
	if err != nil {
		return AgentFilesSaved{}, err
	}
	defer scope.close()
	if scope.source != SourceUser {
		return AgentFilesSaved{}, fmt.Errorf("%w: %q is not a user agent", ErrAgentFilesReadOnly, name)
	}
	if err := scope.checkAgentFileRevisions(ifMatch); err != nil {
		return AgentFilesSaved{}, err
	}
	if err := scope.validateFinalAgentDefinition(scope.name, files["agent.yaml"]); err != nil {
		return AgentFilesSaved{}, err
	}
	yamlInfo, err := scope.regularInfo("agent.yaml")
	if err != nil {
		return AgentFilesSaved{}, err
	}
	pending := planNewAgentEdits(files)
	for i := range pending {
		file := pending[i].file
		info, err := scope.regularInfo(file)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return AgentFilesSaved{}, err
		}
		if file != "agent.yaml" && path.Dir(file) == "." && info != nil && os.SameFile(info, yamlInfo) {
			return AgentFilesSaved{}, fmt.Errorf("%w: %q refers to agent.yaml; use agent.yaml to edit the definition", ErrInvalidAgentFile, file)
		}
		pending[i].previous = info
	}
	return saveAgentEdits(scope.root, scope.name, pending)
}

func validateAgentEdits(files map[string]*AgentFileEdit, create bool) error {
	if len(files) == 0 {
		return fmt.Errorf("%w: save requires at least one file", ErrInvalidAgentFile)
	}
	if yamlEdit, changed := files["agent.yaml"]; (create || changed) && yamlEdit == nil {
		return fmt.Errorf("%w: root agent.yaml is required and cannot be deleted", ErrInvalidAgentFile)
	}
	for file, edit := range files {
		if err := validateAgentFilePath(file); err != nil {
			return err
		}
		if create {
			if edit == nil {
				return fmt.Errorf("%w: cannot delete %q when creating an agent", ErrInvalidAgentFile, file)
			}
			// Don't publish an alternate spelling of the definition first on
			// filesystems that fold case or remove trailing dots/spaces.
			first, _, _ := strings.Cut(file, "/")
			if file != "agent.yaml" && strings.EqualFold(strings.TrimRight(first, ". "), "agent.yaml") {
				return fmt.Errorf("%w: use agent.yaml for the definition, not %q", ErrInvalidAgentFile, file)
			}
		}
		for parent := path.Dir(file); parent != "."; parent = path.Dir(parent) {
			if _, exists := files[parent]; exists {
				return fmt.Errorf("%w: %q cannot be both a file and a parent directory", ErrInvalidAgentFile, parent)
			}
		}
	}
	return nil
}

func (s agentFileScope) validateFinalAgentDefinition(name string, edit *AgentFileEdit) error {
	if edit != nil {
		return validateAgentDefinition(name, edit.Data)
	}
	f, _, err := s.open("agent.yaml")
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return agentFileIO("read", "agent.yaml", err)
	}
	return validateAgentDefinition(name, data)
}

func validateAgentDefinition(name string, data []byte) error {
	agent, err := decodeAgentYAML(name, data)
	if err != nil {
		return fmt.Errorf("%w: parse agent.yaml: %w", ErrInvalidAgentFile, err)
	}
	if err := agent.Validate(); err != nil {
		return fmt.Errorf("%w: validate agent.yaml: %w", ErrInvalidAgentFile, err)
	}
	return nil
}

func (s agentFileScope) checkAgentFileRevisions(ifMatch map[string]*string) error {
	for _, file := range slices.Sorted(maps.Keys(ifMatch)) {
		expected := ifMatch[file]
		info, err := s.info(file)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if info == nil && expected == nil {
			continue
		}
		if info != nil && info.Mode().IsRegular() && expected != nil {
			revision, err := s.agentFileRevision(file)
			if err != nil {
				return err
			}
			if revision == *expected {
				continue
			}
		}
		return fmt.Errorf("%w: %q does not match the expected revision", ErrAgentFileConflict, file)
	}
	return nil
}

func (s agentFileScope) agentFileRevision(file string) (string, error) {
	f, info, err := s.open(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", agentFileIO("read revision for", file, err)
	}
	return agentFileRevision([sha256.Size]byte(h.Sum(nil)), info.Mode()), nil
}

type pendingAgentFile struct {
	file           string
	edit           *AgentFileEdit
	previous       fs.FileInfo
	staged, backup string
	revision       *string
}

func planNewAgentEdits(files map[string]*AgentFileEdit) []pendingAgentFile {
	pending := make([]pendingAgentFile, 0, len(files))
	for _, file := range slices.Sorted(maps.Keys(files)) {
		if file != "agent.yaml" {
			pending = append(pending, pendingAgentFile{file: file, edit: files[file]})
		}
	}
	if edit, ok := files["agent.yaml"]; ok {
		pending = append(pending, pendingAgentFile{file: "agent.yaml", edit: edit})
	}
	return pending
}

// Stage only the touched files. Replacements are published with rename, not
// truncation, and originals are kept as hard links for rollback on I/O failure.
// This is deliberately not a crash-atomic multi-file filesystem transaction.
func saveAgentEdits(root *os.Root, name string, pending []pendingAgentFile) (result AgentFilesSaved, err error) {
	stage := ".term-llm-save-" + rand.Text()
	if err := root.Mkdir(stage, 0o700); err != nil {
		return result, agentFileIO("stage agent changes", "", err)
	}
	removeStage := true
	defer func() {
		if removeStage {
			// Cleanup cannot turn a completed write into a failed save.
			_ = root.RemoveAll(stage)
		}
	}()
	for i := range pending {
		if err := pending[i].prepare(root, stage, i); err != nil {
			return result, err
		}
	}

	var createdDirs []string
	for i, file := range pending {
		if err := file.publish(root, &createdDirs); err != nil {
			rollbackErr := rollbackAgentEdits(root, pending[:i], createdDirs)
			if rollbackErr != nil {
				removeStage = false // retain any unrecovered originals for local recovery
				return result, errors.Join(err, fmt.Errorf("could not fully roll back agent changes; originals may remain in %q: %w", stage, rollbackErr))
			}
			return result, err
		}
	}
	// The caller holds agentFilesMu for the entire save. Invalidate cached
	// lookups in *all* registries, including already running parent chats.
	agentFilesGeneration++
	result = AgentFilesSaved{Name: name, Revisions: make(map[string]*string, len(pending))}
	for _, file := range pending {
		result.Revisions[file.file] = file.revision
	}
	return result, nil
}

func (p *pendingAgentFile) prepare(root *os.Root, stage string, i int) error {
	if p.previous != nil {
		p.backup = fmt.Sprintf("%s/%d.old", stage, i)
		if err := root.Link(p.file, p.backup); err != nil {
			return agentFileIO("back up", p.file, err)
		}
	}
	if p.edit == nil {
		return nil
	}
	p.staged = fmt.Sprintf("%s/%d.new", stage, i)
	mode, err := writeStagedAgentFile(root, p.staged, p.edit.Data, p.mode())
	if err != nil {
		return agentFileIO("stage", p.file, err)
	}
	rev := agentFileRevision(sha256.Sum256(p.edit.Data), mode)
	p.revision = &rev
	return nil
}

func (p pendingAgentFile) mode() fs.FileMode {
	mode := fs.FileMode(0o644)
	if p.previous != nil {
		mode = p.previous.Mode().Perm()
	}
	if p.edit.Executable != nil {
		if !*p.edit.Executable {
			mode &^= 0o111
		} else if !agentFileExecutable(mode) {
			mode |= 0o111
		}
	}
	return mode
}

func writeStagedAgentFile(root *os.Root, file string, data []byte, mode fs.FileMode) (actual fs.FileMode, err error) {
	f, err := root.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	if _, err := f.Write(data); err != nil {
		return 0, err
	}
	if err := f.Chmod(mode); err != nil {
		return 0, err
	}
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return info.Mode(), f.Sync()
}

func (p pendingAgentFile) publish(root *os.Root, createdDirs *[]string) error {
	// Catch intervening replacements and paths that alias an earlier edit on
	// a case-insensitive filesystem before touching the destination.
	info, err := inspectAgentFilePath(root, p.file)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if (info == nil) != (p.previous == nil) || (info != nil && !os.SameFile(info, p.previous)) {
		return fmt.Errorf("%w: %q changed during the save", ErrAgentFileConflict, p.file)
	}
	if p.edit == nil {
		if p.previous == nil {
			return nil
		}
		return agentFileIO("delete", p.file, root.Remove(p.file))
	}
	if err := makeAgentFileParents(root, path.Dir(p.file), createdDirs); err != nil {
		return err
	}
	return agentFileIO("publish", p.file, root.Rename(p.staged, p.file))
}

func makeAgentFileParents(root *os.Root, dir string, createdDirs *[]string) error {
	if dir == "." {
		return nil
	}
	info, err := inspectAgentFilePath(root, dir)
	if err == nil {
		if !info.IsDir() {
			return fmt.Errorf("%w: %q is not a directory", ErrInvalidAgentFile, dir)
		}
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := makeAgentFileParents(root, path.Dir(dir), createdDirs); err != nil {
		return err
	}
	if err := root.Mkdir(dir, 0o755); err != nil {
		return agentFileIO("create parent directory", dir, err)
	}
	*createdDirs = append(*createdDirs, dir)
	return nil
}

func rollbackAgentEdits(root *os.Root, applied []pendingAgentFile, createdDirs []string) error {
	var err error
	for _, p := range slices.Backward(applied) {
		if p.previous != nil {
			err = errors.Join(err, agentFileIO("restore", p.file, root.Rename(p.backup, p.file)))
		} else if p.edit != nil {
			err = errors.Join(err, agentFileIO("remove new file", p.file, root.Remove(p.file)))
		}
	}
	for _, dir := range slices.Backward(createdDirs) {
		err = errors.Join(err, agentFileIO("remove new directory", dir, root.Remove(dir)))
	}
	return err
}

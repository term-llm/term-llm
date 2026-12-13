package agents

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func fileTestRegistry(t *testing.T, cfg RegistryConfig) (*Registry, string) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	r, err := NewRegistry(cfg)
	if err != nil {
		t.Fatal(err)
	}
	root, err := GetUserAgentsDir()
	if err != nil {
		t.Fatal(err)
	}
	return r, root
}

func textAgentFile(text string) *AgentFileEdit { return &AgentFileEdit{Data: []byte(text)} }

func createFileTestAgent(t *testing.T, r *Registry, files map[string]*AgentFileEdit) AgentFilesSaved {
	t.Helper()
	result, err := r.CreateAgentFiles("Fixture Ada", files)
	if err != nil {
		t.Fatal(err)
	}
	if result.Name != "Fixture Ada" {
		t.Fatalf("lookup name = %q", result.Name)
	}
	return result
}

func requireAgentFile(t *testing.T, r *Registry, name, file string, data []byte) AgentFile {
	t.Helper()
	result, err := r.ReadAgentFile(name, file)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(result.Data, data) || result.Revision == "" {
		t.Fatalf("%q: got %+v, want %q and a revision", file, result, data)
	}
	return result
}

func TestAgentFilesSparseNativeSave(t *testing.T) {
	r, root := fileTestRegistry(t, RegistryConfig{})
	yaml := "# spacing and comments are source\nname: Different Label\nfuture_native_field: 123\n"
	system := "{{file:prompts/voice.md}}\n"
	payload := []byte{0, 255, 0xc3, 0x28}
	created := createFileTestAgent(t, r, map[string]*AgentFileEdit{
		"agent.yaml":        textAgentFile(yaml),
		"system.md":         textAgentFile(system),
		"prompts/voice.md":  textAgentFile("Before."),
		"assets/run.custom": {Data: payload, Executable: new(true)},
	})
	agentRoot := filepath.Join(root, created.Name)
	resolved, err := LoadFromDir(agentRoot, SourceUser)
	if err != nil || resolved.Name != "Different Label" || resolved.SystemPrompt != system {
		t.Fatalf("native load = %+v, %v", resolved, err)
	}
	voice := requireAgentFile(t, r, created.Name, "prompts/voice.md", []byte("Before."))
	if voice.Revision != *created.Revisions["prompts/voice.md"] {
		t.Fatal("different revisions from save and read")
	}
	asset := filepath.Join(agentRoot, "assets/run.custom")
	if runtime.GOOS != "windows" {
		if file := requireAgentFile(t, r, created.Name, "assets/run.custom", payload); !file.Executable {
			t.Fatal("created file is not executable")
		}
		if err := os.Chmod(asset, 0o710); err != nil {
			t.Fatal(err)
		}
	}
	stamp := time.Unix(1700000000, 0)
	if err := os.Chtimes(asset, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(asset)
	if err != nil {
		t.Fatal(err)
	}

	entries, err := r.ListAgentFiles(created.Name, "")
	if err != nil || len(entries) != 4 {
		t.Fatalf("root list = %+v, %v", entries, err)
	}
	want := []AgentFileEntry{
		{Path: "agent.yaml", Kind: "file", Size: int64(len(yaml))},
		{Path: "assets", Kind: "directory"},
		{Path: "prompts", Kind: "directory"},
		{Path: "system.md", Kind: "file", Size: int64(len(system))},
	}
	if !slices.Equal(entries, want) {
		t.Fatalf("root entries = %+v, want %+v", entries, want)
	}

	// Changing an unrelated file, including chmod above, doesn't make a
	// specific voice revision stale. Rename and update its reference together.
	newSystem := "{{file:prompts/review/voice.md}}\n"
	updated, err := r.UpdateAgentFiles(created.Name, map[string]*AgentFileEdit{
		"prompts/voice.md":        nil,
		"prompts/review/voice.md": textAgentFile("After."),
		"system.md":               textAgentFile(newSystem),
	}, map[string]*string{"prompts/voice.md": &voice.Revision, "prompts/review/voice.md": nil})
	if err != nil || len(updated.Revisions) != 3 || updated.Revisions["prompts/voice.md"] != nil {
		t.Fatalf("update = %+v, %v", updated, err)
	}
	if _, err := r.ReadAgentFile(created.Name, "prompts/voice.md"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("deleted file: %v", err)
	}
	requireAgentFile(t, r, created.Name, "agent.yaml", []byte(yaml))
	requireAgentFile(t, r, created.Name, "system.md", []byte(newSystem))
	requireAgentFile(t, r, created.Name, "prompts/review/voice.md", []byte("After."))
	requireAgentFile(t, r, created.Name, "assets/run.custom", payload)
	after, err := os.Stat(asset)
	if err != nil || !os.SameFile(before, after) || before.Mode() != after.Mode() || !before.ModTime().Equal(after.ModTime()) {
		t.Fatalf("omitted asset metadata changed: %v -> %v, %v", before, after, err)
	}
	entries, err = r.ListAgentFiles(created.Name, "prompts/review")
	if err != nil || !slices.Equal(entries, []AgentFileEntry{{Path: "prompts/review/voice.md", Kind: "file", Size: 6}}) {
		t.Fatalf("nested entries = %+v, %v", entries, err)
	}
}

func TestAgentFilesUpdatePreservesModeUnlessChanged(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable permissions")
	}
	r, root := fileTestRegistry(t, RegistryConfig{})
	created := createFileTestAgent(t, r, map[string]*AgentFileEdit{"agent.yaml": textAgentFile("{}"), "tool": textAgentFile("one")})
	tool := filepath.Join(root, created.Name, "tool")
	if err := os.Chmod(tool, 0o751); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		executable *bool
		want       fs.FileMode
	}{
		{"omit", nil, 0o751},
		{"still executable", new(true), 0o751},
		{"clear", new(false), 0o640},
		{"set", new(true), 0o751},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := r.UpdateAgentFiles(created.Name, map[string]*AgentFileEdit{"tool": {Data: []byte(tc.name), Executable: tc.executable}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			file := requireAgentFile(t, r, created.Name, "tool", []byte(tc.name))
			info, err := os.Stat(tool)
			if err != nil || info.Mode().Perm() != tc.want || *result.Revisions["tool"] != file.Revision {
				t.Fatalf("mode or revision wrong: %v, %+v, %v", info, result, err)
			}
		})
	}
}

func TestAgentFilesInvalidOrConflictingSaveDoesNotChangeFiles(t *testing.T) {
	r, root := fileTestRegistry(t, RegistryConfig{})
	yaml := "description: original\n"
	result := createFileTestAgent(t, r, map[string]*AgentFileEdit{"agent.yaml": textAgentFile(yaml), "one": textAgentFile("original")})
	for _, tc := range []struct {
		name    string
		yaml    *AgentFileEdit
		ifMatch map[string]*string
		want    error
	}{
		{"syntax", textAgentFile("tools: ["), nil, ErrInvalidAgentFile},
		{"native validation", textAgentFile("workspace: invalid"), nil, ErrInvalidAgentFile},
		{"delete definition", nil, nil, ErrInvalidAgentFile},
		{"stale revision on unedited path", textAgentFile("{}"), map[string]*string{"one": new("stale")}, ErrAgentFileConflict},
		{"existing path required absent", textAgentFile("{}"), map[string]*string{"one": nil}, ErrAgentFileConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := r.UpdateAgentFiles(result.Name, map[string]*AgentFileEdit{
				"agent.yaml": tc.yaml, "new/nested": textAgentFile("should not exist"), "one": textAgentFile("updated"),
			}, tc.ifMatch)
			if !errors.Is(err, tc.want) {
				t.Fatalf("update error = %v, want %v", err, tc.want)
			}
			requireAgentFile(t, r, result.Name, "one", []byte("original"))
			requireAgentFile(t, r, result.Name, "agent.yaml", []byte(yaml))
			if _, err := os.Stat(filepath.Join(root, result.Name, "new")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("invalid save left a new directory: %v", err)
			}
		})
	}
	if _, err := r.CreateAgentFiles(result.Name, map[string]*AgentFileEdit{"agent.yaml": textAgentFile("{}")}); !errors.Is(err, ErrAgentFileConflict) {
		t.Fatalf("duplicate create error = %v", err)
	}
	if _, err := r.CreateAgentFiles("Broken", map[string]*AgentFileEdit{"agent.yaml": textAgentFile("tools: [")}); !errors.Is(err, ErrInvalidAgentFile) {
		t.Fatalf("broken create error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "Broken")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("invalid create reserved the user name: %v", err)
	}
}

func TestAgentFilesSearchPathsAndBuiltinAreReadOnly(t *testing.T) {
	external := t.TempDir()
	dir := filepath.Join(external, "External")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	yaml := []byte("description: external original")
	if err := os.WriteFile(filepath.Join(dir, "agent.yaml"), yaml, 0o600); err != nil {
		t.Fatal(err)
	}
	r, _ := fileTestRegistry(t, RegistryConfig{SearchPaths: []string{external}, UseBuiltin: true})
	requireAgentFile(t, r, "External", "agent.yaml", yaml)
	edits := map[string]*AgentFileEdit{"agent.yaml": textAgentFile("description: user override")}
	for _, name := range []string{"External", "codebase"} {
		files, err := r.ListAgentFiles(name, "")
		if err != nil || len(files) == 0 || files[0].Path != "agent.yaml" {
			t.Fatalf("source files for %q = %+v, %v", name, files, err)
		}
		if _, err := r.UpdateAgentFiles(name, edits, nil); !errors.Is(err, ErrAgentFilesReadOnly) {
			t.Fatalf("update %q error = %v", name, err)
		}
		if _, err := r.CreateAgentFiles(name, edits); err != nil {
			t.Fatalf("user override %q: %v", name, err)
		}
		requireAgentFile(t, r, name, "agent.yaml", edits["agent.yaml"].Data)
	}
	data, err := os.ReadFile(filepath.Join(dir, "agent.yaml"))
	if err != nil || !bytes.Equal(data, yaml) {
		t.Fatalf("search source changed: %q, %v", data, err)
	}
}

func TestAgentFilesDoesNotFollowLinkedEntries(t *testing.T) {
	r, root := fileTestRegistry(t, RegistryConfig{})
	result := createFileTestAgent(t, r, map[string]*AgentFileEdit{
		"agent.yaml": textAgentFile("{}"), "data/real": textAgentFile("fixture"),
	})
	if err := os.Symlink("data", filepath.Join(root, result.Name, "shortcut")); err != nil {
		t.Skipf("symbolic links unavailable: %v", err)
	}
	files, err := r.ListAgentFiles(result.Name, "")
	if err != nil || len(files) != 2 {
		t.Fatalf("list should omit link, got %+v, %v", files, err)
	}
	if _, err := r.ReadAgentFile(result.Name, "shortcut/real"); !errors.Is(err, ErrInvalidAgentFile) {
		t.Fatalf("read through a link = %v", err)
	}
	if _, err := r.UpdateAgentFiles(result.Name, map[string]*AgentFileEdit{"shortcut/real": textAgentFile("changed")}, nil); !errors.Is(err, ErrInvalidAgentFile) {
		t.Fatalf("update through a link = %v", err)
	}
	requireAgentFile(t, r, result.Name, "data/real", []byte("fixture"))
}

func TestAgentFilesRollsBackWhenPublishingFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX directory permissions")
	}
	r, root := fileTestRegistry(t, RegistryConfig{})
	result := createFileTestAgent(t, r, map[string]*AgentFileEdit{
		"agent.yaml": textAgentFile("{}"), "aa-existing": textAgentFile("one"),
		"cc-remove": textAgentFile("two"), "zz-readonly/file": textAgentFile("three"),
	})
	locked := filepath.Join(root, result.Name, "zz-readonly")
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	probe := filepath.Join(locked, "probe")
	if err := os.WriteFile(probe, nil, 0o600); !errors.Is(err, fs.ErrPermission) {
		t.Skipf("directory permissions not enforced for test process: %v", err)
	}

	_, err := r.UpdateAgentFiles(result.Name, map[string]*AgentFileEdit{
		"aa-existing": textAgentFile("changed"), "bb-new/deep/file": textAgentFile("new"),
		"cc-remove": nil, "zz-readonly/file": textAgentFile("forbidden"),
	}, nil)
	if !errors.Is(err, fs.ErrPermission) || !strings.Contains(err.Error(), `publish "zz-readonly/file"`) || strings.Contains(err.Error(), root) {
		t.Fatalf("publish failure not correctly reported: %v", err)
	}
	requireAgentFile(t, r, result.Name, "aa-existing", []byte("one"))
	requireAgentFile(t, r, result.Name, "cc-remove", []byte("two"))
	requireAgentFile(t, r, result.Name, "zz-readonly/file", []byte("three"))
	files, err := r.ListAgentFiles(result.Name, "")
	if err != nil || len(files) != 4 {
		t.Fatalf("rollback left new directories or staging files: %+v, %v", files, err)
	}
}

func TestAgentFilesOnlyOneConditionalWriterSucceeds(t *testing.T) {
	r, _ := fileTestRegistry(t, RegistryConfig{})
	result := createFileTestAgent(t, r, map[string]*AgentFileEdit{"agent.yaml": textAgentFile("{}"), "file": textAgentFile("initial")})
	errs := make(chan error, 2)
	for _, data := range []string{"first editor", "second editor"} {
		go func() {
			_, err := r.UpdateAgentFiles(result.Name, map[string]*AgentFileEdit{"file": textAgentFile(data)},
				map[string]*string{"file": result.Revisions["file"]})
			errs <- err
		}()
	}
	first, second := <-errs, <-errs
	if !((first == nil && errors.Is(second, ErrAgentFileConflict)) || (second == nil && errors.Is(first, ErrAgentFileConflict))) {
		t.Fatalf("wanted one commit and one conflict; got %v and %v", first, second)
	}
}

func TestAgentFilesUsesCanonicalDefinitionPath(t *testing.T) {
	r, root := fileTestRegistry(t, RegistryConfig{})
	original := "description: original\n"
	result := createFileTestAgent(t, r, map[string]*AgentFileEdit{"agent.yaml": textAgentFile(original)})
	dir := filepath.Join(root, result.Name)
	alias := filepath.Join(dir, "AGENT.YAML")
	if _, err := os.Stat(alias); errors.Is(err, fs.ErrNotExist) {
		// Reproduce same-file aliases even on case-sensitive filesystems.
		if err := os.Link(filepath.Join(dir, "agent.yaml"), alias); err != nil {
			t.Skipf("hard links unavailable: %v", err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	for _, edit := range []*AgentFileEdit{nil, textAgentFile("workspace: invalid")} {
		if _, err := r.UpdateAgentFiles(result.Name, map[string]*AgentFileEdit{"AGENT.YAML": edit}, nil); !errors.Is(err, ErrInvalidAgentFile) {
			t.Fatalf("alias update = %v", err)
		}
		requireAgentFile(t, r, result.Name, "agent.yaml", []byte(original))
	}
	if _, err := r.CreateAgentFiles("Another", map[string]*AgentFileEdit{
		"agent.yaml": textAgentFile(original), "AgEnt.YamL": textAgentFile("workspace: invalid"),
	}); !errors.Is(err, ErrInvalidAgentFile) {
		t.Fatalf("create with ambiguous definition = %v", err)
	}
}

func TestAgentFilesInvalidatesRegistryCache(t *testing.T) {
	r, _ := fileTestRegistry(t, RegistryConfig{UseBuiltin: true})
	if original, err := r.Get("codebase"); err != nil || original.Source != SourceBuiltin {
		t.Fatalf("initial agent = %v, %v", original, err)
	}
	if _, err := r.CreateAgentFiles("codebase", map[string]*AgentFileEdit{"agent.yaml": textAgentFile("description: user")}); err != nil {
		t.Fatal(err)
	}
	if created, err := r.Get("codebase"); err != nil || created.Source != SourceUser || created.Description != "user" {
		t.Fatalf("user override = %v, %v", created, err)
	}
	if _, err := r.UpdateAgentFiles("codebase", map[string]*AgentFileEdit{"agent.yaml": textAgentFile("description: edited")}, nil); err != nil {
		t.Fatal(err)
	}
	if updated, err := r.Get("codebase"); err != nil || updated.Description != "edited" {
		t.Fatalf("edited agent = %v, %v", updated, err)
	}
}

func TestAgentFileWriteNameUsesDirectoryEntry(t *testing.T) {
	for _, tc := range []struct{ entry, requested string }{
		{"Ada--legacy", "ADA--LEGACY"},
		{"Cafe\u0301", "Caf\u00e9"},
	} {
		t.Run(tc.requested, func(t *testing.T) {
			collection := t.TempDir()
			if err := os.Mkdir(filepath.Join(collection, tc.entry), 0o700); err != nil {
				t.Fatal(err)
			}
			base, err := os.OpenRoot(collection)
			if err != nil {
				t.Fatal(err)
			}
			defer base.Close()
			// Open by the fixture spelling so identity matching can be exercised
			// even when this filesystem cannot resolve the alias itself.
			opened, err := base.OpenRoot(tc.entry)
			if err != nil {
				t.Fatal(err)
			}
			defer opened.Close()
			entries, err := os.ReadDir(collection)
			if err != nil || len(entries) != 1 {
				t.Fatalf("collection entries = %v, %v", entries, err)
			}
			if name, err := agentFileWriteName(base, opened, tc.requested); err != nil || name != entries[0].Name() {
				t.Fatalf("save key = %q, %v; want %q", name, err, entries[0].Name())
			}
		})
	}
}

func TestAgentFilesSaveUsesRegistryDirectoryKey(t *testing.T) {
	r, root := fileTestRegistry(t, RegistryConfig{})
	for _, name := range []string{"ada", "Caf\u00e9"} {
		created, err := r.CreateAgentFiles(name, map[string]*AgentFileEdit{"agent.yaml": textAgentFile("{}")})
		if err != nil {
			t.Fatal(err)
		}
		names, err := r.ListNames()
		if err != nil || !slices.Contains(names, created.Name) {
			t.Fatalf("create key %q not in catalog %v: %v", created.Name, names, err)
		}
	}
	_, statErr := os.Stat(filepath.Join(root, "Ada"))
	saved, err := r.UpdateAgentFiles("Ada", map[string]*AgentFileEdit{"system.md": textAgentFile("updated")}, nil)
	if errors.Is(statErr, fs.ErrNotExist) {
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected no case alias on this filesystem, got %+v, %v", saved, err)
		}
		return
	}
	if statErr != nil {
		t.Fatal(statErr)
	}
	if err != nil || saved.Name != "ada" {
		t.Fatalf("update through case alias = %+v, %v", saved, err)
	}
	requireAgentFile(t, r, saved.Name, "system.md", []byte("updated"))
}

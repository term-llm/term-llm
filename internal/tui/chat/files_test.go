package chat

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAttachFileExpandsTilde(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	path := filepath.Join(home, "tmp", "test.txt")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir fixture: %v", err)
	}
	if err := os.WriteFile(path, []byte("hello"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	att, err := AttachFile("~/tmp/test.txt")
	if err != nil {
		t.Fatalf("AttachFile() error = %v", err)
	}
	if att.Path != path {
		t.Fatalf("attachment path = %q, want %q", att.Path, path)
	}
	if att.Content != "hello" {
		t.Fatalf("attachment content = %q, want hello", att.Content)
	}
}

func TestExpandGlobExpandsTilde(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	dir := filepath.Join(home, "tmp")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir fixture: %v", err)
	}
	for _, name := range []string{"a.txt", "b.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
	}

	paths, err := ExpandGlob("~/tmp/*.txt")
	if err != nil {
		t.Fatalf("ExpandGlob() error = %v", err)
	}
	want := []string{filepath.Join(dir, "a.txt"), filepath.Join(dir, "b.txt")}
	if strings.Join(paths, "\n") != strings.Join(want, "\n") {
		t.Fatalf("ExpandGlob() = %#v, want %#v", paths, want)
	}
}

func TestApprovedDirsExpandTilde(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	dirs := &ApprovedDirs{Directories: []string{filepath.Join(home, "tmp")}}
	if !dirs.IsPathApproved("~/tmp/test.txt") {
		t.Fatal("~/tmp/test.txt should be approved when the expanded directory is approved")
	}
}

func TestApprovedDirsAddDirectoryCanonicalizesSymlink(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	realDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(realDir, "test.txt"), []byte("hi"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	otherDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(otherDir, "other.txt"), []byte("hi"), 0o600); err != nil {
		t.Fatalf("write other fixture: %v", err)
	}

	linkDir := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	dirs := &ApprovedDirs{}
	if err := dirs.AddDirectory(linkDir); err != nil {
		t.Fatalf("AddDirectory() error = %v", err)
	}
	if len(dirs.Directories) != 1 {
		t.Fatalf("approved dirs = %#v, want one entry", dirs.Directories)
	}
	wantDir, err := filepath.EvalSymlinks(realDir)
	if err != nil {
		wantDir = realDir
	}
	wantDir = filepath.Clean(wantDir)
	if dirs.Directories[0] != wantDir {
		t.Fatalf("stored approved dir = %q, want canonical target %q", dirs.Directories[0], wantDir)
	}
	if !dirs.IsPathApproved(filepath.Join(realDir, "test.txt")) {
		t.Fatal("file under canonical target should be approved")
	}
	if !dirs.IsPathApproved(filepath.Join(linkDir, "test.txt")) {
		t.Fatal("file accessed through approved symlink should be approved")
	}

	if err := os.Remove(linkDir); err != nil {
		t.Fatalf("remove symlink: %v", err)
	}
	if err := os.Symlink(otherDir, linkDir); err != nil {
		t.Fatalf("retarget symlink: %v", err)
	}
	if dirs.IsPathApproved(filepath.Join(otherDir, "other.txt")) {
		t.Fatal("retargeted symlink destination should not become approved")
	}
	if dirs.IsPathApproved(filepath.Join(linkDir, "other.txt")) {
		t.Fatal("retargeted symlink path should not remain approved")
	}
}

func TestApprovedDirsAddDirectoryMigratesLegacySymlink(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	realDir := t.TempDir()
	filePath := filepath.Join(realDir, "test.txt")
	if err := os.WriteFile(filePath, []byte("hi"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	linkDir := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	dirs := &ApprovedDirs{Directories: []string{linkDir}}
	if dirs.IsPathApproved(filePath) {
		t.Fatal("legacy symlink entry should not approve canonical file before migration")
	}
	if err := dirs.AddDirectory(linkDir); err != nil {
		t.Fatalf("AddDirectory() error = %v", err)
	}
	wantDir, err := filepath.EvalSymlinks(realDir)
	if err != nil {
		wantDir = realDir
	}
	wantDir = filepath.Clean(wantDir)
	if len(dirs.Directories) != 1 || dirs.Directories[0] != wantDir {
		t.Fatalf("approved dirs = %#v, want migrated entry %q", dirs.Directories, wantDir)
	}
	if !dirs.IsPathApproved(filePath) {
		t.Fatal("canonical file should be approved after migration")
	}
}

func TestApprovedDirsRejectsSymlinkToRoot(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	linkDir := filepath.Join(t.TempDir(), "root-link")
	if err := os.Symlink(string(filepath.Separator), linkDir); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	dirs := &ApprovedDirs{}
	if err := dirs.AddDirectory(linkDir); err == nil {
		t.Fatal("AddDirectory(symlink to root) error = nil, want error")
	}
}

func TestCmdFileClearsComposerAfterAttach(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	dir := t.TempDir()
	path := filepath.Join(dir, "test.txt")
	if err := os.WriteFile(path, []byte("hello"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	m := newTestChatModel(false)
	m.approvedDirs = &ApprovedDirs{}
	if err := m.approvedDirs.AddDirectory(dir); err != nil {
		t.Fatalf("AddDirectory() error = %v", err)
	}
	m.setTextareaValue("/file " + path)

	result, read := m.cmdFile([]string{path})
	rm := result.(*Model)
	if len(rm.files) != 0 || read == nil || rm.fileLoad == nil {
		t.Fatal("attachment work did not leave the update loop")
	}
	rm.Update(read())
	if got := rm.textarea.Value(); got != "" {
		t.Fatalf("composer = %q, want cleared", got)
	}
	if len(rm.files) != 1 || rm.files[0].Name != "test.txt" {
		t.Fatalf("attached files = %#v, want test.txt", rm.files)
	}
	rm.cmdFile([]string{path})
	if rm.fileLoad != nil {
		t.Fatal("duplicate attachment was staged again")
	}
	rm.clearFiles()
	_, read = rm.cmdFile([]string{filepath.Join(dir, "*.txt")})
	done := read()
	rm.cmdFile([]string{"clear"})
	rm.Update(done)
	if len(rm.files) != 0 || rm.fileLoad != nil {
		t.Fatal("cancelled glob reattached files")
	}
}

func TestAttachFileAllowsTwentyMegabyteTextFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "large.txt")
	content := strings.Repeat("a", 3*1024*1024)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	att, err := AttachFile(path)
	if err != nil {
		t.Fatalf("AttachFile() error = %v", err)
	}
	if att.Size != int64(len(content)) || att.Content != content {
		t.Fatalf("attachment size/content mismatch")
	}
}

func TestAttachFileRejectsOverTwentyMegabytes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "too-large.txt")
	if err := os.WriteFile(path, []byte(strings.Repeat("a", maxAttachmentSize+1)), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	_, err := AttachFile(path)
	if err == nil {
		t.Fatal("AttachFile() error = nil, want size error")
	}
	if !strings.Contains(err.Error(), "20.0MB") {
		t.Fatalf("AttachFile() error = %v, want 20MB limit", err)
	}
}

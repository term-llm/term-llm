//go:build linux

package cmd

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/term-llm/term-llm/internal/audio"
	"github.com/term-llm/term-llm/internal/cli"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestAudioOutputWriteFailurePreservesExistingFile(t *testing.T) {
	const child = "TERM_LLM_TEST_AUDIO_OUTPUT_LIMIT"
	if os.Getenv(child) != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestAudioOutputWriteFailurePreservesExistingFile$")
		cmd.Env = append(os.Environ(), child+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("audio output subprocess: %v\n%s", err, out)
		}
		return
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "clip.mp3")
	const original = "previous audio"
	must.NoErr(t, os.WriteFile(path, []byte(original), 0o600), "seed existing audio")

	// Force a real partial write without changing limits or signals for other tests.
	signal.Ignore(syscall.SIGXFSZ)
	var limit syscall.Rlimit
	must.NoErr(t, syscall.Getrlimit(syscall.RLIMIT_FSIZE, &limit))
	limit.Cur = 1024
	must.NoErr(t, syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limit))

	audioOutput = path
	cmd := &cli.Command{}
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	err := writeAudioResult(cmd, dir, "venice", "text", "model", "voice", "mp3", &audio.Result{Data: make([]byte, 2048)})
	if !errors.Is(err, syscall.EFBIG) {
		t.Fatalf("save error = %v, want file size limit error", err)
	}
	data, err := os.ReadFile(path)
	must.NoErr(t, err, "read existing audio")
	if string(data) != original {
		t.Fatalf("failed save changed existing audio (%d bytes, want %d)", len(data), len(original))
	}
	entries, err := os.ReadDir(dir)
	must.NoErr(t, err, "list output directory")
	if len(entries) != 1 {
		t.Fatalf("failed save left files behind: %v", entries)
	}
}

func TestSaveAudioOutputReplacesSymlinkTarget(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "original.mp3")
	path := filepath.Join(dir, "clip.mp3")
	must.NoErr(t, os.WriteFile(target, []byte("original"), 0o600), "seed audio target")
	must.NoErr(t, os.Chmod(target, 0o600), "set target mode")
	must.NoErr(t, os.Symlink("original.mp3", path), "link audio target")

	got, err := saveAudioOutput(dir, "text", path, "mp3", []byte("replacement"))
	must.NoErr(t, err, "replace audio")
	if got != path {
		t.Fatalf("output path = %q, want %q", got, path)
	}
	link, err := os.Readlink(path)
	must.NoErr(t, err, "read output symlink")
	if link != "original.mp3" {
		t.Fatalf("symlink target = %q, want original.mp3", link)
	}
	data, err := os.ReadFile(target)
	must.NoErr(t, err, "read audio target")
	if string(data) != "replacement" {
		t.Fatalf("target content = %q, want replacement", data)
	}
	info, err := os.Stat(target)
	must.NoErr(t, err, "stat audio target")
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("target permissions = %o, want 600", info.Mode().Perm())
	}
}

func TestSaveAudioOutputWithoutDirectoryRead(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "clip.pcm")
	must.NoErr(t, os.WriteFile(path, []byte("old"), 0600))
	must.NoErr(t, os.Chmod(dir, 0300))
	t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
	_, err := saveAudioOutput(dir, "text", path, "pcm", []byte("new"))
	must.NoErr(t, err)
	data, err := os.ReadFile(path)
	must.NoErr(t, err)
	if string(data) != "new" {
		t.Fatalf("saved %q", data)
	}
}

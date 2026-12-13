package serve

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	mcpoauth "github.com/term-llm/term-llm/internal/mcp/oauth"
	"github.com/term-llm/term-llm/internal/testutil/mcptest"
	"github.com/term-llm/term-llm/internal/testutil/procenv"
)

var (
	testProcessDataHome     string
	bindingTestRepoTemplate string
	bindingRepoTemplateOnce sync.Once
	bindingRepoTemplateErr  error

	commitTestRepoTemplate string
	commitRepoTemplateOnce sync.Once
	commitRepoTemplateErr  error

	emptyGitTestRepoTemplate string
	emptyGitRepoTemplateOnce sync.Once
	emptyGitRepoTemplateErr  error
)

func TestMain(m *testing.M) {
	mcptest.RunIfChild()
	cleanup, err := procenv.Setup()
	if err != nil {
		os.Exit(1)
	}
	defer cleanup()
	testProcessDataHome = os.Getenv("XDG_DATA_HOME")
	if err := useDirectTestGit(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		cleanup()
		os.Exit(1)
	}
	// Bind the process-global OAuth coordinator to procenv's isolated config
	// home before individual tests temporarily override XDG_CONFIG_HOME.
	mcpoauth.DefaultCoordinator()
	code := m.Run()
	cleanup()
	os.Exit(code)
}

// A detached maintenance process can remove .git/objects/maintenance.lock
// while os.CopyFS is copying the template. Older Git runs auto-gc directly.
func templateGitCommand(args ...string) *exec.Cmd {
	cmd := exec.Command("git", append([]string{"-c", "maintenance.auto=false", "-c", "gc.auto=0"}, args...)...)
	cmd.Env = bindingTestGitEnv()
	return cmd
}

func ensureBindingTestRepoTemplate(t testing.TB) string {
	t.Helper()
	bindingRepoTemplateOnce.Do(func() {
		dir := filepath.Join(testProcessDataHome, "binding-repo-template")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			bindingRepoTemplateErr = fmt.Errorf("create git template: %w", err)
			return
		}
		for _, args := range [][]string{{"init", "-q"}, {"add", "file.txt"}, {"commit", "-q", "-m", "init"}} {
			if args[0] == "add" {
				if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("base\n"), 0o644); err != nil {
					bindingRepoTemplateErr = fmt.Errorf("write git template file: %w", err)
					return
				}
			}
			cmd := templateGitCommand(args...)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				bindingRepoTemplateErr = fmt.Errorf("initialize git template with git %v: %w\n%s", args, err, out)
				return
			}
		}
		bindingTestRepoTemplate = dir
	})
	if bindingRepoTemplateErr != nil {
		t.Fatal(bindingRepoTemplateErr)
	}
	return bindingTestRepoTemplate
}

func ensureCommitTestRepoTemplate(t testing.TB) string {
	t.Helper()
	commitRepoTemplateOnce.Do(func() {
		dir := filepath.Join(testProcessDataHome, "commit-repo-template")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			commitRepoTemplateErr = fmt.Errorf("create commit git template: %w", err)
			return
		}
		if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0o644); err != nil {
			commitRepoTemplateErr = fmt.Errorf("write commit git template file: %w", err)
			return
		}
		for _, args := range [][]string{
			{"init", "-q"},
			{"config", "user.name", "Test"},
			{"config", "user.email", "test@example.com"},
			{"add", "-A"},
			{"commit", "-qm", "base"},
		} {
			cmd := templateGitCommand(args...)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				commitRepoTemplateErr = fmt.Errorf("initialize commit git template with git %v: %w\n%s", args, err, out)
				return
			}
		}
		commitTestRepoTemplate = dir
	})
	if commitRepoTemplateErr != nil {
		t.Fatal(commitRepoTemplateErr)
	}
	return commitTestRepoTemplate
}

func newCommitRepoForTest(t testing.TB) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.CopyFS(repo, os.DirFS(ensureCommitTestRepoTemplate(t))); err != nil {
		t.Fatalf("copy commit git template: %v", err)
	}
	return repo
}

func newEmptyGitRepoForTest(t testing.TB) string {
	t.Helper()
	emptyGitRepoTemplateOnce.Do(func() {
		dir := filepath.Join(testProcessDataHome, "empty-git-repo-template")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			emptyGitRepoTemplateErr = fmt.Errorf("create empty git template: %w", err)
			return
		}
		cmd := templateGitCommand("init", "-q", dir)
		if out, err := cmd.CombinedOutput(); err != nil {
			emptyGitRepoTemplateErr = fmt.Errorf("git init unavailable: %w: %s", err, out)
			return
		}
		emptyGitTestRepoTemplate = dir
	})
	if errors.Is(emptyGitRepoTemplateErr, exec.ErrNotFound) {
		t.Skipf("git unavailable: %v", emptyGitRepoTemplateErr)
	}
	if emptyGitRepoTemplateErr != nil {
		t.Fatal(emptyGitRepoTemplateErr)
	}
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.CopyFS(repo, os.DirFS(emptyGitTestRepoTemplate)); err != nil {
		t.Fatalf("copy empty git template: %v", err)
	}
	return repo
}

// useDirectTestGit bypasses only Apple's developer-tool selector, not Git. The
// selected executable is the same real Git that /usr/bin/git delegates to, but
// avoids paying xcrun lookup overhead for every subprocess. All fixture and
// production Git calls still execute real Git against independent repositories.
// Install the process-local PATH once, before tests (including parallel tests).
func useDirectTestGit() error {
	if runtime.GOOS != "darwin" {
		return nil
	}
	git, err := exec.LookPath("git")
	if err != nil || git != "/usr/bin/git" {
		return nil
	}
	out, err := exec.Command("xcrun", "--find", "git").Output()
	if err != nil {
		return nil // Keep normal Git availability/failure behavior without Xcode.
	}
	selected := strings.TrimSpace(string(out))
	if !filepath.IsAbs(selected) || selected == git {
		return nil
	}
	bin := filepath.Join(testProcessDataHome, "test-bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		return fmt.Errorf("create direct Git bin: %w", err)
	}
	if err := os.Symlink(selected, filepath.Join(bin, "git")); err != nil {
		return fmt.Errorf("link selected Git: %w", err)
	}
	if err := os.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH")); err != nil {
		return fmt.Errorf("set direct Git PATH: %w", err)
	}
	return nil
}

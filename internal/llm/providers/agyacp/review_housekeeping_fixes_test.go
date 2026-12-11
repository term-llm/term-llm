package agyacp

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/filelock"
	"github.com/term-llm/term-llm/internal/runtimeoutput"
)

func oldOwnerlessProfile(t *testing.T, p *Provider, name string) string {
	t.Helper()
	dir := filepath.Join(p.root, "sessions", name)
	if err := privateDir(dir); err != nil {
		t.Fatal(err)
	}
	state := providerState{Format: "acp", SessionID: name, SessionDir: dir}
	data, _ := json.Marshal(state)
	if err := writePrivate(filepath.Join(dir, "term-llm-state.json"), data); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * ownerlessRetention)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestOwnerlessGCSkipsEphemeralAndThrottlesAcrossProviders(t *testing.T) {
	p := fixtureProvider(t)
	if err := prepareRoot(p.root); err != nil {
		t.Fatal(err)
	}
	dir := oldOwnerlessProfile(t, p, "old-profile")
	p.ephemeral = true
	p.gcOwnerless(context.Background())
	if _, err := os.Stat(dir); err != nil {
		t.Fatal("ephemeral request collected other profiles")
	}
	p.ephemeral = false
	calls := 0
	p.auxiliary = func(ctx context.Context, _ string, args ...string) *exec.Cmd {
		calls++
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > 5*time.Second {
			t.Fatal("ownerless GC has no short deadline")
		}
		return exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestACPHelper$", "--", "--agy-fixture"}, args...)...)
	}
	p.gcOwnerless(context.Background())
	if calls != 1 {
		t.Fatalf("cleanup calls = %d", calls)
	}
	dir = oldOwnerlessProfile(t, p, "later-profile")
	// A different instance sharing this root must not rescan on every turn.
	other := &Provider{root: p.root, timers: p.timers, auxiliary: p.auxiliary}
	other.gcOwnerless(context.Background())
	if calls != 1 {
		t.Fatal("GC was not throttled across provider instances")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal("throttled scan still collected profiles")
	}
	other.timers = &manualClock{now: time.Now().Add(2 * time.Hour)}
	other.gcOwnerless(context.Background())
	if calls != 2 {
		t.Fatal("GC did not resume after throttle interval")
	}
}

func TestOwnerlessGCSilentlySkipsBusyLocks(t *testing.T) {
	for _, lock := range []string{"owner", "native"} {
		t.Run(lock, func(t *testing.T) {
			p := fixtureProvider(t)
			if err := prepareRoot(p.root); err != nil {
				t.Fatal(err)
			}
			dir := oldOwnerlessProfile(t, p, "busy-profile")
			lockPath := filepath.Join(dir, "owner.lock")
			if lock == "native" {
				if err := privateDir(filepath.Join(p.root, "locks")); err != nil {
					t.Fatal(err)
				}
				lockPath = filepath.Join(p.root, "locks", "busy-profile.lock")
			}
			release, err := filelock.TryLock(lockPath)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			old := time.Now().Add(-2 * ownerlessRetention)
			if err := os.Chtimes(dir, old, old); err != nil {
				t.Fatal(err)
			}
			logDir := t.TempDir()
			closeLog, err := runtimeoutput.Start(logDir)
			if err != nil {
				t.Fatal(err)
			}
			defer closeLog()
			p.auxiliary = func(context.Context, string, ...string) *exec.Cmd {
				t.Fatal("GC cleaned an active profile")
				return nil
			}
			p.gcOwnerless(context.Background())
			if _, err := os.Stat(dir); err != nil {
				t.Fatal("GC removed active profile")
			}
			data, err := os.ReadFile(filepath.Join(logDir, "tui.log"))
			if err != nil {
				t.Fatal(err)
			}
			if len(data) != 0 {
				t.Fatalf("GC warned on ordinary lock contention: %s", data)
			}
		})
	}
}

func TestPrepareNeutralConcurrentFirstRun(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "neutral")
	if err := privateDir(dir); err != nil {
		t.Fatal(err)
	}
	const count = 16
	start := make(chan struct{})
	results := make(chan error, count)
	var wg sync.WaitGroup
	for range count {
		wg.Add(1)
		go func() { defer wg.Done(); <-start; results <- prepareNeutral(dir) }()
	}
	close(start)
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != ".git" {
		t.Fatalf("neutral boundary contaminated: %v, %v", entries, err)
	}
	if _, err := os.Stat(dir + ".lock"); err != nil {
		t.Fatal("neutral lock was not outside the repository")
	}
}

func TestModelEffortDisplaySuffixIsCaseInsensitive(t *testing.T) {
	for _, first := range []string{"gemini-4-neon-xhigh\tGemini 4 Neon (XHigh)\n", "gemini-4-neon-high\tGemini 4 Neon (high)\n"} {
		models := parseModels(first + "gemini-4-neon-xhigh\tGemini 4 Neon (XHigh)\ngemini-4-neon-high\tGemini 4 Neon (high)\n")
		if len(models) != 1 || models[0].DisplayName != "Gemini 4 Neon" || !slices.Contains(models[0].ReasoningEfforts, "xhigh") || !slices.Contains(models[0].ReasoningEfforts, "high") {
			t.Fatalf("effort suffix not normalized: %+v", models)
		}
	}
}

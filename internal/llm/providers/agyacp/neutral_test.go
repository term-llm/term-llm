package agyacp

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestNeutralIsOwnGitRootAndRejectsContamination(t *testing.T) {
	root := t.TempDir()
	neutral := filepath.Join(root, "neutral")
	if err := privateDir(neutral); err != nil {
		t.Fatal(err)
	}
	if err := prepareNeutral(neutral); err != nil {
		t.Fatal(err)
	}
	if err := validateNeutral(neutral); err != nil {
		t.Fatal(err)
	}
	// Ambient git overrides must not make an unsafe directory look isolated.
	t.Setenv("GIT_WORK_TREE", root)
	t.Setenv("GIT_DIR", filepath.Join(neutral, ".git"))
	if err := os.WriteFile(filepath.Join(neutral, "AGENTS.md"), []byte("shadow"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := validateNeutral(neutral); err == nil || !strings.Contains(err.Error(), neutral) {
		t.Fatalf("%v", err)
	}
	if err := os.Remove(filepath.Join(neutral, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(neutral, ".git")); err != nil {
		t.Fatal(err)
	}
	if err := validateNeutral(neutral); err == nil || !strings.Contains(err.Error(), neutral) {
		t.Fatalf("missing boundary: %v", err)
	}
}
func TestNeutralRejectsGitFileOrAncestorRepository(t *testing.T) {
	parent := t.TempDir()
	if err := prepareNeutral(parent); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(parent, "neutral")
	if err := privateDir(child); err != nil {
		t.Fatal(err)
	}
	if err := validateNeutral(child); err == nil {
		t.Fatal("accepted ancestor git root")
	}
	if err := os.WriteFile(filepath.Join(child, ".git"), []byte("gitdir: ../.git\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := validateNeutral(child); err == nil {
		t.Fatal("accepted gitdir indirection")
	}
}

func TestNeutralContaminationIsRejectedBeforeAgentSpawn(t *testing.T) {
	p := fixtureProvider(t)
	if err := prepareRoot(p.root); err != nil {
		t.Fatal(err)
	}
	neutral := filepath.Join(p.root, "neutral")
	if err := os.WriteFile(filepath.Join(neutral, "AGENTS.md"), []byte("untrusted"), 0600); err != nil {
		t.Fatal(err)
	}
	p.command = func(string, ...string) *exec.Cmd { t.Fatal("spawn reached despite contaminated neutral"); return nil }
	if _, err := drain(t, p, request("hello"), ""); err == nil || !strings.Contains(err.Error(), neutral) {
		t.Fatalf("%v", err)
	}
}

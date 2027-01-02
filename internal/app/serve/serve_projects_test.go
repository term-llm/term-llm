package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/serve/servepath"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
	"github.com/term-llm/term-llm/internal/tools"
	"github.com/term-llm/term-llm/internal/worktree"
)

func resolveProjectPath(path string) (resolvedProjectPath, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return resolveProjectPathContext(ctx, path)
}

func newServeProjectTestServer(t *testing.T) (*serveServer, *session.SQLiteStore) {
	t.Helper()
	store := sessiontest.New(t)
	return &serveServer{store: store, projectsEnabled: true}, store
}

func initGitProject(t *testing.T) string {
	t.Helper()
	return newEmptyGitRepoForTest(t)
}

func TestResolveServeProjectsRequestedTriStateAndWebScope(t *testing.T) {
	for _, tc := range []struct {
		name                                                   string
		projectsSet, projectsValue, cmdNoProjects, config, web bool
		wantEnabled, wantStrict                                bool
	}{
		{"default enabled for web", false, false, false, true, true, true, false},
		{"config disables", false, false, false, false, true, false, false},
		{"strict flag overrides disabled config", true, true, false, false, true, true, true},
		{"explicit projects false overrides enabled config", true, false, false, true, true, false, false},
		{"no-projects overrides enabled config", false, false, true, true, true, false, false},
		{"non-web never initializes", true, true, false, true, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enabled, strict := resolveServeProjectsRequested(tc.projectsSet, tc.projectsValue, tc.cmdNoProjects, tc.config, tc.web)
			if enabled != tc.wantEnabled || strict != tc.wantStrict {
				t.Fatalf("resolve = (%v,%v), want (%v,%v)", enabled, strict, tc.wantEnabled, tc.wantStrict)
			}
		})
	}
}

func TestResolveProjectPathValidationAndGitNormalization(t *testing.T) {
	t.Parallel()
	nonGit := t.TempDir()
	resolved, err := resolveProjectPath(nonGit)
	if err != nil || resolved.Git || !sameServePath(resolved.CanonicalDir, nonGit) {
		t.Fatalf("non-Git resolution = %#v, %v", resolved, err)
	}
	gitRoot := initGitProject(t)
	subdir := filepath.Join(gitRoot, "packages", "web")
	must.NoErr(t, os.MkdirAll(subdir, 0o755))
	resolved, err = resolveProjectPath(subdir)
	if err != nil || !resolved.Git || !sameServePath(resolved.CanonicalDir, gitRoot) {
		t.Fatalf("Git resolution = %#v, %v", resolved, err)
	}
	link := filepath.Join(t.TempDir(), "linked")
	if err := os.Symlink(subdir, link); err == nil {
		linked, err := resolveProjectPath(link)
		if err != nil || !sameServePath(linked.CanonicalDir, gitRoot) {
			t.Fatalf("symlink resolution = %#v, %v", linked, err)
		}
	}
	file := filepath.Join(t.TempDir(), "file")
	must.NoErr(t, os.WriteFile(file, []byte("x"), 0o644))
	invalid := []string{"relative", "~/repo", "$HOME/repo", string(filepath.Separator), file, filepath.Join(t.TempDir(), "missing"), nonGit + "\x00bad"}
	for _, path := range invalid {
		if _, err := resolveProjectPath(path); err == nil {
			t.Errorf("resolveProjectPath(%q) unexpectedly succeeded", path)
		}
	}
}

func TestProjectDirectoryBrowserListsFoldersAndMetadata(t *testing.T) {
	root := t.TempDir()
	plain := filepath.Join(root, "plain")
	gitDir := filepath.Join(root, "repository")
	hidden := filepath.Join(root, ".hidden")
	for _, dir := range []string{plain, filepath.Join(gitDir, ".git"), hidden} {
		must.NoErr(t, os.MkdirAll(dir, 0o755))
	}
	must.NoErr(t, os.WriteFile(filepath.Join(root, "not-a-folder.txt"), []byte("x"), 0o644))

	listing, err := listProjectDirectories(root, false, map[string]string{canonicalProjectStoragePath(plain, runtime.GOOS): "prj_plain"})
	must.NoErr(t, err)
	if !sameServePath(listing.Path, root) || listing.Parent == "" || len(listing.Breadcrumbs) == 0 {
		t.Fatalf("listing navigation metadata = %#v", listing)
	}
	if len(listing.Entries) != 2 {
		t.Fatalf("entries = %#v, want two visible directories", listing.Entries)
	}
	if listing.Entries[0].Name != "repository" || !listing.Entries[0].Git {
		t.Fatalf("Git directory was not sorted and badged first: %#v", listing.Entries)
	}
	if listing.Entries[1].Name != "plain" || listing.Entries[1].ExistingProjectID != "prj_plain" {
		t.Fatalf("existing project metadata missing: %#v", listing.Entries[1])
	}

	withHidden, err := listProjectDirectories(root, true, nil)
	must.NoErr(t, err)
	if len(withHidden.Entries) != 3 || withHidden.Entries[0].Name != "repository" {
		t.Fatalf("show-hidden entries = %#v", withHidden.Entries)
	}
}

func TestProjectDirectoryHandlerValidation(t *testing.T) {
	srv, _ := newServeProjectTestServer(t)
	root := t.TempDir()
	srv.startupDir = root
	target := "/v1/project-directories?path=" + url.QueryEscape(root)
	rr := webtest.Serve(srv.handleProjectDirectories, httptest.NewRequest(http.MethodGet, target, nil))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"breadcrumbs"`) {
		t.Fatalf("directory listing status=%d body=%s", rr.Code, rr.Body.String())
	}

	rr = webtest.Serve(srv.handleProjectDirectories, httptest.NewRequest(http.MethodPost, target, nil))
	if rr.Code != http.StatusMethodNotAllowed || rr.Header().Get("Allow") != http.MethodGet {
		t.Fatalf("invalid method status=%d allow=%q", rr.Code, rr.Header().Get("Allow"))
	}

	rr = webtest.Serve(srv.handleProjectDirectories, httptest.NewRequest(http.MethodGet, "/v1/project-directories?path=relative", nil))
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "path must be absolute") {
		t.Fatalf("relative path status=%d body=%s", rr.Code, rr.Body.String())
	}

	outside := t.TempDir()
	rr = webtest.Serve(srv.handleProjectDirectories, httptest.NewRequest(http.MethodGet, "/v1/project-directories?path="+url.QueryEscape(outside), nil))
	webtest.Status(t, rr, http.StatusForbidden, "outside path")
}

func TestCanonicalProjectStoragePathUsesWindowsCaseIdentity(t *testing.T) {
	upper := canonicalProjectStoragePath(`C:\\Users\\Operator\\Repo`, "windows")
	lower := canonicalProjectStoragePath(`c:\\users\\operator\\repo`, "windows")
	if upper != lower {
		t.Fatalf("Windows canonical forms differ: %q != %q", upper, lower)
	}
	if got := canonicalProjectStoragePath("/Srv/Repo", "linux"); got != filepath.Clean("/Srv/Repo") {
		t.Fatalf("Unix canonical form changed case: %q", got)
	}
	if !servepath.Within("/ROOT/Managed/Child", "/root/managed", "windows") {
		t.Fatal("Windows containment did not use case-insensitive identity")
	}
	if servepath.Within("/root/managed-other", "/root/managed", "windows") {
		t.Fatal("Windows containment ignored a path-component boundary")
	}
}

func TestProjectCreateClaimsMatchingHistoricalSessions(t *testing.T) {
	t.Parallel()
	srv, store := newServeProjectTestServer(t)
	projectDir := t.TempDir()
	otherDir := t.TempDir()
	ctx := context.Background()
	matching := &session.Session{ID: "historical-project-match", Provider: "mock", Model: "mock", CWD: projectDir, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	other := &session.Session{ID: "historical-project-other", Provider: "mock", Model: "mock", CWD: otherDir, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	for _, sess := range []*session.Session{matching, other} {
		must.NoErr(t, store.Create(ctx, sess))
	}

	rr := webtest.Serve(srv.handleProjects, webtest.JSON(http.MethodPost, "/v1/projects", `{"path":`+mustJSONQuote(projectDir)+`}`))
	webtest.Status(t, rr, http.StatusCreated, "create")
	var response projectCreateResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil || response.Project == nil {
		t.Fatalf("response = %#v, %v", response, err)
	}
	gotMatching, _ := store.Get(ctx, matching.ID)
	gotOther, _ := store.Get(ctx, other.ID)
	if gotMatching.ProjectID != response.Project.ID || gotOther.ProjectID != "" {
		t.Fatalf("historical assignment = matching %#v, other %#v", gotMatching, gotOther)
	}
}

func TestProjectPatchRestoreClaimsSessionsCreatedWhileArchived(t *testing.T) {
	t.Parallel()
	srv, store := newServeProjectTestServer(t)
	ctx := context.Background()
	root := t.TempDir()
	p := &session.Project{Name: "Restorable", CanonicalDir: root}
	must.NoErr(t, store.CreateProject(ctx, p))
	archived := true
	must.NoErr(t, must.ErrOf(store.UpdateProject(ctx, p.ID, session.ProjectUpdate{Archived: &archived})))
	now := time.Now()
	legacy := &session.Session{ID: "archived-project-history", Provider: "mock", Model: "mock", CWD: root, CreatedAt: now, UpdatedAt: now}
	must.NoErr(t, store.Create(ctx, legacy))

	rr := webtest.Serve(srv.handleProjectByID, webtest.JSON(http.MethodPatch, "/v1/projects/"+p.ID, `{"archived":false}`))
	webtest.Status(t, rr, http.StatusOK, "restore")
	persisted, err := store.Get(ctx, legacy.ID)
	if err != nil || persisted.ProjectID != p.ID {
		t.Fatalf("restored history = %#v, %v", persisted, err)
	}
}

func TestProjectHandlersDryRunCreateDuplicateArchiveRestore(t *testing.T) {
	t.Parallel()
	srv, _ := newServeProjectTestServer(t)
	projectDir := t.TempDir()
	request := func(method, target, body string) *httptest.ResponseRecorder {
		req := webtest.JSON(method, target, body)
		rr := httptest.NewRecorder()
		if target == "/v1/projects" || strings.HasPrefix(target, "/v1/projects?") {
			srv.handleProjects(rr, req)
		} else {
			srv.handleProjectByID(rr, req)
		}
		return rr
	}
	body := `{"path":` + mustJSONQuote(projectDir) + `}`
	longNameBody := `{"path":` + mustJSONQuote(projectDir) + `,"name":` + mustJSONQuote(strings.Repeat("x", 121)) + `}`
	for _, target := range []string{"/v1/projects?dry_run=1", "/v1/projects"} {
		invalid := request(http.MethodPost, target, longNameBody)
		if invalid.Code != http.StatusBadRequest || !strings.Contains(invalid.Body.String(), "1 to 120") {
			t.Fatalf("invalid name %s status=%d body=%s", target, invalid.Code, invalid.Body.String())
		}
	}
	dry := request(http.MethodPost, "/v1/projects?dry_run=1", body)
	webtest.Status(t, dry, http.StatusOK, "dry run")
	var preview projectCreateResponse
	if err := json.Unmarshal(dry.Body.Bytes(), &preview); err != nil || !sameServePath(preview.CanonicalDir, projectDir) {
		t.Fatalf("preview = %#v, %v", preview, err)
	}
	created := request(http.MethodPost, "/v1/projects", body)
	webtest.Status(t, created, http.StatusCreated, "create")
	var response projectCreateResponse
	if err := json.Unmarshal(created.Body.Bytes(), &response); err != nil || response.Project == nil {
		t.Fatalf("create response = %#v, %v", response, err)
	}
	id := response.Project.ID
	listed := request(http.MethodGet, "/v1/projects", "")
	if listed.Code != http.StatusOK || !strings.Contains(listed.Body.String(), `"conversation_count":0`) {
		t.Fatalf("empty project list status=%d body=%s", listed.Code, listed.Body.String())
	}
	duplicate := request(http.MethodPost, "/v1/projects", body)
	if duplicate.Code != http.StatusConflict || !strings.Contains(duplicate.Body.String(), id) {
		t.Fatalf("duplicate status=%d body=%s", duplicate.Code, duplicate.Body.String())
	}
	archived := request(http.MethodPatch, "/v1/projects/"+id, `{"archived":true}`)
	webtest.Status(t, archived, http.StatusOK, "archive")
	restored := request(http.MethodPost, "/v1/projects", body)
	if restored.Code != http.StatusCreated || !strings.Contains(restored.Body.String(), `"restored":true`) || !strings.Contains(restored.Body.String(), id) {
		t.Fatalf("restore status=%d body=%s", restored.Code, restored.Body.String())
	}
}

func mustJSONQuote(value string) string {
	data, _ := json.Marshal(value)
	return string(data)
}

func TestKeepCachedProjectStatusPrefersFreshDetailAndNewerResults(t *testing.T) {
	updated := time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC)
	started := updated.Add(time.Minute)
	now := started.Add(time.Second)
	project := session.Project{UpdatedAt: updated}
	for _, tc := range []struct {
		name     string
		entry    projectStatusCacheEntry
		detailed bool
		want     bool
	}{
		{name: "fresh detail over cheap", entry: projectStatusCacheEntry{updatedAt: updated, checkedAt: started, detailed: true}, want: true},
		{name: "stale detail yields to cheap", entry: projectStatusCacheEntry{updatedAt: updated, checkedAt: now.Add(-projectStatusCacheTTL - time.Second), detailed: true}, want: false},
		{name: "newer equivalent result", entry: projectStatusCacheEntry{updatedAt: updated, checkedAt: started.Add(time.Millisecond), detailed: true}, detailed: true, want: true},
		{name: "older equivalent result", entry: projectStatusCacheEntry{updatedAt: updated, checkedAt: started.Add(-time.Millisecond), detailed: true}, detailed: true, want: false},
		{name: "detail upgrades cheap", entry: projectStatusCacheEntry{updatedAt: updated, checkedAt: started.Add(time.Millisecond)}, detailed: true, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := keepCachedProjectStatus(tc.entry, project, started, now, tc.detailed); got != tc.want {
				t.Fatalf("keepCachedProjectStatus() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestResolveWorkspacePolicyAndImmutableBinding(t *testing.T) {
	t.Parallel()
	srv, store := newServeProjectTestServer(t)
	ctx := context.Background()
	root := t.TempDir()
	project := &session.Project{Name: "Project", CanonicalDir: root}
	must.NoErr(t, store.CreateProject(ctx, project))
	binding, err := srv.resolveWorkspace(ctx, serveWorkspaceRequest{SessionID: "fresh", ProjectID: project.ID, FirstPartyUI: true, FreshConversation: true})
	if err != nil || binding.ProjectID != project.ID || !sameServePath(binding.RuntimeDir, root) {
		t.Fatalf("fresh binding = %#v, %v", binding, err)
	}
	if _, err := srv.resolveWorkspace(ctx, serveWorkspaceRequest{SessionID: "fresh", FirstPartyUI: true, FreshConversation: true}); err == nil {
		t.Fatal("missing first-party project unexpectedly succeeded")
	}
	noProjectRoot := t.TempDir()
	srv.startupDir = noProjectRoot
	binding, err = srv.resolveWorkspace(ctx, serveWorkspaceRequest{SessionID: "fresh", FirstPartyUI: true, FreshConversation: true, AllowNoProject: true})
	if err != nil || binding.ProjectID != "" || !sameServePath(binding.RuntimeDir, noProjectRoot) {
		t.Fatalf("explicit no-project binding = %#v, %v", binding, err)
	}
	now := time.Now()
	noProjectShell := &session.Session{ID: "no-project-shell", Provider: "mock", Model: "mock", Origin: session.OriginWeb, CreatedAt: now, UpdatedAt: now, Status: session.StatusActive}
	must.NoErr(t, store.Create(ctx, noProjectShell))
	must.NoErr(t, srv.bindResolvedWorkspace(ctx, noProjectShell.ID, nil, binding), "bind explicit no-project workspace")
	persistedNoProject, err := store.Get(ctx, noProjectShell.ID)
	if err != nil || persistedNoProject.ProjectID != "" || !sameServePath(persistedNoProject.CWD, noProjectRoot) {
		t.Fatalf("persisted no-project workspace = %#v, %v", persistedNoProject, err)
	}
	// Follow-ups omit no_project. They must retain the first turn's input binding,
	// even if the server's default directory subsequently changes.
	srv.startupDir = t.TempDir()
	continued, err := srv.resolveWorkspace(ctx, serveWorkspaceRequest{SessionID: noProjectShell.ID, FirstPartyUI: true})
	if err != nil || continued != binding {
		t.Fatalf("continued no-project workspace = %#v, %v; want %#v", continued, err, binding)
	}
	external, err := srv.resolveWorkspace(ctx, serveWorkspaceRequest{SessionID: noProjectShell.ID})
	if err != nil || external != (serveWorkspaceBinding{}) {
		t.Fatalf("external omission must remain unbound: %#v, %v", external, err)
	}
	_, err = srv.resolveWorkspace(ctx, serveWorkspaceRequest{SessionID: noProjectShell.ID, FirstPartyUI: true, WorktreeDir: t.TempDir()})
	var conflict *serveWorkspaceError
	if !errors.As(err, &conflict) || conflict.Code != "workspace_conflict" {
		t.Fatalf("continued no-project worktree conflict = %v", err)
	}
	now = time.Now()
	sess := &session.Session{ID: "bound", Provider: "mock", Model: "mock", Mode: session.ModeChat, Origin: session.OriginWeb, CreatedAt: now, UpdatedAt: now, Status: session.StatusActive}
	must.NoErr(t, store.Create(ctx, sess))
	binder, ok := session.AsSessionWorkspaceBinder(store)
	if !ok {
		t.Fatal("workspace binder unavailable")
	}
	must.NoErr(t, must.ErrOf(binder.BindSessionWorkspace(ctx, sess.ID, session.SessionWorkspaceBinding{ProjectID: project.ID, CWD: root})))
	other := &session.Project{Name: "Other", CanonicalDir: t.TempDir()}
	must.NoErr(t, store.CreateProject(ctx, other))
	_, err = srv.resolveWorkspace(ctx, serveWorkspaceRequest{SessionID: sess.ID, ProjectID: other.ID})
	var typed *serveWorkspaceError
	if !errors.As(err, &typed) || typed.Code != "workspace_conflict" || typed.Status != http.StatusConflict {
		t.Fatalf("conflict error = %#v", err)
	}

	archive := true
	must.NoErr(t, must.ErrOf(store.UpdateProject(ctx, project.ID, session.ProjectUpdate{Archived: &archive})))
	_, err = srv.resolveWorkspace(ctx, serveWorkspaceRequest{SessionID: sess.ID, ProjectID: project.ID, FirstPartyUI: true, FreshConversation: true})
	if !errors.As(err, &typed) || typed.Code != "project_archived" {
		t.Fatalf("fresh archived project error = %#v", err)
	}
	must.NoErr(t, must.ErrOf(srv.resolveWorkspace(ctx, serveWorkspaceRequest{SessionID: sess.ID, ProjectID: project.ID})), "archived existing session did not resume")

	binding, err = srv.resolveWorkspace(ctx, serveWorkspaceRequest{WorktreeDir: t.TempDir(), FirstPartyUI: false})
	if err != nil || binding.ProjectID != "" {
		t.Fatalf("third-party explicit workspace compatibility = %#v, %v", binding, err)
	}
	_, err = srv.resolveWorkspace(ctx, serveWorkspaceRequest{WorktreeDir: t.TempDir(), FirstPartyUI: true})
	if !errors.As(err, &typed) || typed.Code != "project_required" {
		t.Fatalf("first-party arbitrary worktree error = %#v", err)
	}
}

func TestProjectWorkspaceRejectsCrossProjectAndFallsBackOnlyAfterManagedWorktreeDisappears(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	srv, store := newServeProjectTestServer(t)
	ctx := context.Background()
	repoA, repoB := newGitRepoForBindingTest(t), newGitRepoForBindingTest(t)
	projectA, projectB := &session.Project{Name: "A", CanonicalDir: repoA}, &session.Project{Name: "B", CanonicalDir: repoB}
	for _, project := range []*session.Project{projectA, projectB} {
		must.NoErr(t, store.CreateProject(ctx, project))
	}
	managedA, err := worktree.Create(ctx, repoA, worktree.CreateOptions{Name: "project-a"})
	must.NoErr(t, err)
	var typed *serveWorkspaceError
	if _, err := srv.resolveWorkspace(ctx, serveWorkspaceRequest{ProjectID: projectB.ID, WorktreeDir: managedA.Dir, FirstPartyUI: true, FreshConversation: true}); !errors.As(err, &typed) || typed.Code != "workspace_conflict" {
		t.Fatalf("cross-project worktree error = %#v", err)
	}

	externalDir := filepath.Join(t.TempDir(), "external-worktree")
	cmd := exec.Command("git", "-C", repoA, "worktree", "add", "--detach", externalDir, "HEAD")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create external worktree: %v: %s", err, out)
	}
	if _, err := srv.resolveWorkspace(ctx, serveWorkspaceRequest{ProjectID: projectA.ID, WorktreeDir: externalDir, FirstPartyUI: true, FreshConversation: true}); !errors.As(err, &typed) || typed.Code != "workspace_conflict" {
		t.Fatalf("external worktree error = %#v", err)
	}

	now := time.Now()
	inconsistent := &session.Session{ID: "inconsistent-project-worktree", Provider: "mock", Model: "mock", ProjectID: projectA.ID, CWD: repoA, WorktreeDir: managedA.Dir, Origin: session.OriginWeb, CreatedAt: now, UpdatedAt: now, Status: session.StatusComplete}
	must.NoErr(t, store.Create(ctx, inconsistent))
	if _, err := srv.resolveWorkspace(ctx, serveWorkspaceRequest{SessionID: inconsistent.ID, ProjectID: projectA.ID}); !errors.As(err, &typed) || typed.Code != "project_unavailable" {
		t.Fatalf("inconsistent persisted snapshot error = %#v", err)
	}
	persisted := &session.Session{ID: "missing-project-worktree", Provider: "mock", Model: "mock", ProjectID: projectA.ID, CWD: managedA.Dir, WorktreeDir: managedA.Dir, Origin: session.OriginWeb, CreatedAt: now, UpdatedAt: now, Status: session.StatusComplete}
	must.NoErr(t, store.Create(ctx, persisted))
	must.NoErr(t, worktree.Remove(ctx, managedA.Dir, worktree.RemoveOptions{Force: true}))
	binding, err := srv.resolveWorkspace(ctx, serveWorkspaceRequest{SessionID: persisted.ID, ProjectID: projectA.ID})
	if err != nil || !sameServePath(binding.RuntimeDir, repoA) || binding.WorktreeDir != managedA.Dir {
		t.Fatalf("missing managed worktree fallback = %#v, %v", binding, err)
	}
	after, err := store.Get(ctx, persisted.ID)
	if err != nil || after.CWD != managedA.Dir || after.WorktreeDir != managedA.Dir {
		t.Fatalf("fallback rewrote immutable snapshot = %#v, %v", after, err)
	}
	toolCfg := tools.DefaultToolConfig()
	manager, err := tools.NewToolManager(&toolCfg, &config.Config{})
	must.NoErr(t, err)
	must.NoErr(t, RestoreWorktreeBinding(ctx, store, after, manager), "restore missing project worktree")
	if !sameServePath(manager.BaseDir(), repoA) {
		t.Fatalf("restored missing worktree base = %q, want %q", manager.BaseDir(), repoA)
	}
}

func TestWorkspaceResolverRetriesOnlyEmptyFirstBindShell(t *testing.T) {
	srv, store := newServeProjectTestServer(t)
	ctx := context.Background()
	root := t.TempDir()
	project := &session.Project{Name: "Retry shell", CanonicalDir: root}
	must.NoErr(t, store.CreateProject(ctx, project))
	now := time.Now()
	shell := &session.Session{
		ID: "retry-first-bind", Provider: "mock", Model: "mock", Origin: session.OriginWeb,
		CreatedAt: now, UpdatedAt: now, Status: session.StatusActive,
	}
	must.NoErr(t, store.Create(ctx, shell))
	var typed *serveWorkspaceError
	for name, req := range map[string]serveWorkspaceRequest{
		"third-party": {SessionID: shell.ID, ProjectID: project.ID, FreshConversation: true},
		"resume":      {SessionID: shell.ID, ProjectID: project.ID, FirstPartyUI: true},
	} {
		if _, err := srv.resolveWorkspace(ctx, req); !errors.As(err, &typed) || typed.Code != "workspace_conflict" {
			t.Fatalf("%s shell resolution error = %#v", name, err)
		}
	}
	binding, err := srv.resolveWorkspace(ctx, serveWorkspaceRequest{
		SessionID: shell.ID, ProjectID: project.ID, FirstPartyUI: true, FreshConversation: true,
	})
	if err != nil || binding.ProjectID != project.ID || !sameServePath(binding.RuntimeDir, root) {
		t.Fatalf("fresh shell retry binding = %#v, %v", binding, err)
	}
	must.NoErr(t, srv.bindResolvedWorkspace(ctx, shell.ID, nil, binding), "complete retried binding")
	persisted, err := store.Get(ctx, shell.ID)
	if err != nil || persisted.ProjectID != project.ID || !sameServePath(persisted.CWD, root) {
		t.Fatalf("retried shell persisted = %#v, %v", persisted, err)
	}
}

func TestBindingProjectSetsRuntimeBaseWithoutGrantingAuthority(t *testing.T) {
	srv, store := newServeProjectTestServer(t)
	ctx := context.Background()
	root := t.TempDir()
	project := &session.Project{Name: "Project", CanonicalDir: root}
	must.NoErr(t, store.CreateProject(ctx, project))
	now := time.Now()
	persisted := &session.Session{ID: "runtime-bind", Provider: "mock", Model: "mock", CreatedAt: now, UpdatedAt: now, Status: session.StatusActive}
	must.NoErr(t, store.Create(ctx, persisted))
	toolCfg := tools.DefaultToolConfig()
	toolCfg.Enabled = []string{tools.ReadFileToolName}
	manager, err := tools.NewToolManager(&toolCfg, &config.Config{})
	must.NoErr(t, err)
	rt := &serveRuntime{toolMgr: manager}
	binding := serveWorkspaceBinding{ProjectID: project.ID, RootDir: root, RuntimeDir: root}
	must.NoErr(t, srv.bindResolvedWorkspace(ctx, persisted.ID, rt, binding))
	if !sameServePath(manager.BaseDir(), root) {
		t.Fatalf("tool base = %q, want %q", manager.BaseDir(), root)
	}
	if manager.ApprovalMgr.IsWorkspacePathAllowed(filepath.Join(root, "file.txt"), false) || manager.ApprovalMgr.IsWorkspacePathAllowed(filepath.Join(root, "file.txt"), true) {
		t.Fatal("project selection granted file authority before workspace approval")
	}
	grants, err := store.ListWorkspaceGrants(ctx, persisted.ID)
	must.NoErr(t, err)
	for _, grant := range grants {
		if grant.Provenance != "primary-proposed" {
			t.Fatalf("project selection created an authoritative grant: %#v", grants)
		}
	}
	prompted := 0
	manager.ApprovalMgr.PromptUIFunc = func(path string, isWrite, isShell bool, workDir string) (tools.ApprovalResult, error) {
		prompted++
		return tools.ApprovalResult{Choice: tools.ApprovalChoiceCancelled, Cancelled: true}, nil
	}
	outcome, err := manager.ApprovalMgr.CheckShellApproval("printf project-binding", root)
	if err != nil || outcome != tools.Cancel || prompted != 1 {
		t.Fatalf("project selection bypassed shell approval: outcome=%v prompted=%d err=%v", outcome, prompted, err)
	}
}

func TestBindingApplicationFailureKeepsDurableWorkspaceForRetry(t *testing.T) {
	srv, store := newServeProjectTestServer(t)
	ctx := context.Background()
	missingRoot := filepath.Join(t.TempDir(), "appears-later")
	project := &session.Project{Name: "Retry", CanonicalDir: missingRoot}
	must.NoErr(t, store.CreateProject(ctx, project))
	now := time.Now()
	persisted := &session.Session{ID: "binding-application-retry", Provider: "mock", Model: "mock", CreatedAt: now, UpdatedAt: now, Status: session.StatusActive}
	must.NoErr(t, store.Create(ctx, persisted))
	toolCfg := tools.DefaultToolConfig()
	manager, err := tools.NewToolManager(&toolCfg, &config.Config{})
	must.NoErr(t, err)
	binding := serveWorkspaceBinding{ProjectID: project.ID, RootDir: missingRoot, RuntimeDir: missingRoot}
	if err := srv.bindResolvedWorkspace(ctx, persisted.ID, &serveRuntime{toolMgr: manager}, binding); err == nil {
		t.Fatal("binding application unexpectedly accepted a missing runtime directory")
	}
	bound, err := store.Get(ctx, persisted.ID)
	if err != nil || bound.ProjectID != project.ID || bound.CWD != missingRoot {
		t.Fatalf("durable binding was rolled back after runtime failure: %#v, %v", bound, err)
	}
	must.NoErr(t, os.Mkdir(missingRoot, 0o755))
	must.NoErr(t, srv.bindResolvedWorkspace(ctx, persisted.ID, &serveRuntime{toolMgr: manager}, binding), "matching retry did not apply committed binding")
	if !sameServePath(manager.BaseDir(), missingRoot) {
		t.Fatalf("retry base dir = %q", manager.BaseDir())
	}
}

func TestReadOnlyCurrentSchemaRestoresProjectSessionThroughProjectReader(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "readonly-projects.db")
	writable, err := session.NewStore(session.Config{Enabled: true, Path: path})
	must.NoErr(t, err)
	root := t.TempDir()
	projects, ok := session.AsProjectStore(writable)
	if !ok {
		t.Fatal("writable project store unavailable")
	}
	project := &session.Project{Name: "Read only", CanonicalDir: root}
	must.NoErr(t, projects.CreateProject(ctx, project))
	now := time.Now()
	persisted := &session.Session{ID: "readonly-project-session", Provider: "mock", Model: "mock", Origin: session.OriginWeb, CreatedAt: now, UpdatedAt: now, Status: session.StatusComplete}
	must.NoErr(t, writable.Create(ctx, persisted))
	binder, _ := session.AsSessionWorkspaceBinder(writable)
	must.NoErr(t, must.ErrOf(binder.BindSessionWorkspace(ctx, persisted.ID, session.SessionWorkspaceBinding{ProjectID: project.ID, CWD: root})))
	must.NoErr(t, writable.Close())
	readOnly, err := session.NewStore(session.Config{Enabled: true, Path: path, ReadOnly: true})
	must.NoErr(t, err)
	defer readOnly.Close()
	if _, ok := session.AsProjectStore(readOnly); ok {
		t.Fatal("read-only database advertised project mutation")
	}
	if _, ok := session.AsProjectReader(readOnly); !ok {
		t.Fatal("read-only current schema did not advertise project reads")
	}
	toolCfg := tools.DefaultToolConfig()
	manager, err := tools.NewToolManager(&toolCfg, &config.Config{})
	must.NoErr(t, err)
	srv := &serveServer{store: readOnly, projectsEnabled: false}
	must.NoErr(t, srv.ensureRuntimeBaseDirForSession(ctx, persisted.ID, &serveRuntime{toolMgr: manager}))
	if !sameServePath(manager.BaseDir(), root) {
		t.Fatalf("read-only restored base = %q, want %q", manager.BaseDir(), root)
	}
}

func TestProjectDiscoveryRevalidatesCanonicalIdentity(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("symlink replacement requires platform privileges")
	}
	srv, store := newServeProjectTestServer(t)
	ctx := context.Background()
	parent := t.TempDir()
	root := filepath.Join(parent, "project")
	must.NoErr(t, os.Mkdir(root, 0o755))
	project := &session.Project{Name: "Discovery", CanonicalDir: root}
	must.NoErr(t, store.CreateProject(ctx, project))
	now := time.Now()
	persisted := &session.Session{ID: "project-discovery", Provider: "mock", Model: "mock", ProjectID: project.ID, CWD: root, CreatedAt: now, UpdatedAt: now, Status: session.StatusComplete}
	must.NoErr(t, store.Create(ctx, persisted))
	resolved, err := srv.sessionForProjectDiscovery(ctx, persisted)
	if err != nil || !sameServePath(resolved.CWD, root) {
		t.Fatalf("resolved discovery session = %#v, %v", resolved, err)
	}
	moved := filepath.Join(parent, "moved")
	must.NoErr(t, os.Rename(root, moved))
	other := t.TempDir()
	if err := os.Symlink(other, root); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := srv.sessionForProjectDiscovery(ctx, persisted); err == nil {
		t.Fatal("project-local discovery accepted replaced canonical root")
	}
}

func TestProjectMentionAndSkillDiscoveryStayWithinResolvedBinding(t *testing.T) {
	srv, store := newServeProjectTestServer(t)
	ctx := context.Background()
	projectA, projectB := &session.Project{Name: "A", CanonicalDir: t.TempDir()}, &session.Project{Name: "B", CanonicalDir: t.TempDir()}
	for _, project := range []*session.Project{projectA, projectB} {
		must.NoErr(t, store.CreateProject(ctx, project))
	}
	now := time.Now()
	persisted := &session.Session{ID: "project-discovery-scope", Provider: "mock", Model: "mock", ProjectID: projectA.ID, CWD: projectA.CanonicalDir, CreatedAt: now, UpdatedAt: now, Status: session.StatusComplete}
	must.NoErr(t, store.Create(ctx, persisted))
	skillSession, err := srv.sessionForProjectDiscovery(ctx, persisted)
	if err != nil || !sameServePath(skillSession.CWD, projectA.CanonicalDir) {
		t.Fatalf("skill discovery binding = %#v, %v", skillSession, err)
	}
	mentionRoot, err := srv.resolveMentionSearchRootForProject(ctx, "", projectB.ID, "", false, true)
	if err != nil || !sameServePath(mentionRoot, projectB.CanonicalDir) {
		t.Fatalf("draft mention root = %q, %v", mentionRoot, err)
	}
	noProjectRoot := t.TempDir()
	srv.startupDir = noProjectRoot
	noProjectSession := &session.Session{ID: "no-project-discovery", Provider: "mock", Model: "mock", CWD: noProjectRoot, Origin: session.OriginWeb, CreatedAt: now, UpdatedAt: now, Status: session.StatusComplete}
	must.NoErr(t, store.Create(ctx, noProjectSession))
	mentionRoot, err = srv.resolveMentionSearchRootForProject(ctx, noProjectSession.ID, "", "", true, true)
	if err != nil || !sameServePath(mentionRoot, noProjectRoot) {
		t.Fatalf("no-project mention root = %q, %v", mentionRoot, err)
	}
	if _, err := srv.resolveMentionSearchRootForProject(ctx, persisted.ID, projectB.ID, "", false, true); err == nil {
		t.Fatal("persisted project A session accepted project B mention context")
	}
	if _, err := srv.resolveMentionSearchRootForProject(ctx, "", projectA.ID, t.TempDir(), false, true); err == nil {
		t.Fatal("project mention search accepted arbitrary worktree path")
	}
}

func TestSessionProjectAssignmentValidatesAndPreservesWorkspace(t *testing.T) {
	srv, store := newServeProjectTestServer(t)
	ctx := context.Background()
	root := t.TempDir()
	project := &session.Project{Name: "Root", CanonicalDir: root}
	must.NoErr(t, store.CreateProject(ctx, project))
	createLegacy := func(id, cwd string) {
		now := time.Now()
		must.NoErr(t, store.Create(ctx, &session.Session{ID: id, Provider: "mock", Model: "mock", CWD: cwd, CreatedAt: now, UpdatedAt: now, Status: session.StatusComplete}))
	}
	createLegacy("matching", root)
	manager := newServeSessionManager(time.Hour, 10, nil)
	runtime := &serveRuntime{sessionMeta: &session.Session{ID: "matching", CWD: root}}
	putTestSession(manager, "matching", runtime)
	srv.sessionMgr = manager
	active := &runtimeInterruptState{cancel: func() {}, done: make(chan struct{})}
	runtime.setActiveInterrupt(active)
	t.Cleanup(func() {
		runtime.clearActiveInterrupt(active)
		manager.Close()
	})
	requestProject := func(id, projectID string) *httptest.ResponseRecorder {
		req := webtest.JSON(http.MethodPost, "/v1/sessions/"+id+"/project", `{"project_id":"`+projectID+`"}`)
		rr := webtest.Serve(srv.handleSessionByID, req)
		return rr
	}
	request := func(id string) *httptest.ResponseRecorder {
		return requestProject(id, project.ID)
	}
	if rr := request("matching"); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "active response") {
		t.Fatalf("active assignment status=%d body=%s", rr.Code, rr.Body.String())
	}
	if stillUnassigned, err := store.Get(ctx, "matching"); err != nil || stillUnassigned.ProjectID != "" {
		t.Fatalf("active assignment changed persisted session: %#v, %v", stillUnassigned, err)
	}
	runtime.clearActiveInterrupt(active)
	webtest.Status(t, request("matching"), http.StatusOK, "assignment")
	assigned, _ := store.Get(ctx, "matching")
	if assigned.ProjectID != project.ID || assigned.CWD != root || assigned.WorktreeDir != "" {
		t.Fatalf("assigned workspace changed: %#v", assigned)
	}
	if runtime.sessionMeta == nil || runtime.sessionMeta.ProjectID != project.ID {
		t.Fatalf("cached runtime metadata not refreshed: %#v", runtime.sessionMeta)
	}
	webtest.Status(t, request("matching"), http.StatusConflict, "second assignment")
	createLegacy("mismatch", t.TempDir())
	webtest.Status(t, request("mismatch"), http.StatusConflict, "mismatch")
	now := time.Now()
	must.NoErr(t, store.Create(ctx, &session.Session{ID: "non-git-worktree", Provider: "mock", Model: "mock", CWD: root, WorktreeDir: t.TempDir(), CreatedAt: now, UpdatedAt: now, Status: session.StatusComplete}))
	webtest.Status(t, request("non-git-worktree"), http.StatusConflict, "non-Git assignment with worktree")
	goneRoot := t.TempDir()
	gone := &session.Project{Name: "Archived unavailable", CanonicalDir: goneRoot}
	must.NoErr(t, store.CreateProject(ctx, gone))
	archived := true
	must.NoErr(t, must.ErrOf(store.UpdateProject(ctx, gone.ID, session.ProjectUpdate{Archived: &archived})))
	createLegacy("archived-unavailable", goneRoot)
	must.NoErr(t, os.Remove(goneRoot))
	if rr := requestProject("archived-unavailable", gone.ID); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "project_unavailable") {
		t.Fatalf("archived unavailable assignment status=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestSessionProjectCandidateUpgradeCreatesAndAssigns(t *testing.T) {
	srv, store := newServeProjectTestServer(t)
	ctx := context.Background()
	root := t.TempDir()
	now := time.Now()
	legacy := &session.Session{ID: "upgrade-candidate", Provider: "mock", Model: "mock", CWD: root, CreatedAt: now, UpdatedAt: now, Status: session.StatusComplete}
	matching := &session.Session{ID: "upgrade-candidate-history", Provider: "mock", Model: "mock", CWD: root, CreatedAt: now.Add(-time.Minute), UpdatedAt: now.Add(-time.Minute), Status: session.StatusComplete}
	other := &session.Session{ID: "upgrade-candidate-other", Provider: "mock", Model: "mock", CWD: t.TempDir(), CreatedAt: now, UpdatedAt: now, Status: session.StatusComplete}
	for _, sess := range []*session.Session{legacy, matching, other} {
		must.NoErr(t, store.Create(ctx, sess))
	}

	infoRR := webtest.Serve(srv.handleSessionByID, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+legacy.ID+"/project", nil))
	webtest.Status(t, infoRR, http.StatusOK, "candidate")
	var info sessionProjectAssignmentInfo
	must.NoErr(t, json.Unmarshal(infoRR.Body.Bytes(), &info))
	if info.Candidate == nil || !sameServePath(info.Candidate.CanonicalDir, root) || info.Candidate.DefaultName != filepath.Base(root) || info.Candidate.MatchingConversationCount != 2 {
		t.Fatalf("candidate info = %#v", info)
	}

	upgradeReq := webtest.JSON(http.MethodPost, "/v1/sessions/"+legacy.ID+"/project", `{"create_from_workspace":true,"name":"Upgraded workspace"}`)
	upgradeRR := webtest.Serve(srv.handleSessionByID, upgradeReq)
	webtest.Status(t, upgradeRR, http.StatusOK, "upgrade")
	var response sessionProjectAssignmentResponse
	must.NoErr(t, json.Unmarshal(upgradeRR.Body.Bytes(), &response))
	if response.Session == nil || response.ID != legacy.ID || response.ProjectID == "" || response.AssignedConversationCount != 2 {
		t.Fatalf("assignment response = %#v, body=%s", response, upgradeRR.Body.String())
	}
	assigned, err := store.Get(ctx, legacy.ID)
	if err != nil || assigned == nil || assigned.ProjectID == "" || assigned.ProjectName != "Upgraded workspace" || !sameServePath(assigned.CWD, root) {
		t.Fatalf("upgraded session = %#v, %v", assigned, err)
	}
	project, err := store.GetProject(ctx, assigned.ProjectID)
	if err != nil || project == nil || project.Name != "Upgraded workspace" || !sameServePath(project.CanonicalDir, root) {
		t.Fatalf("created project = %#v, %v", project, err)
	}
	assignedMatching, _ := store.Get(ctx, matching.ID)
	unassignedOther, _ := store.Get(ctx, other.ID)
	if assignedMatching.ProjectID != project.ID || unassignedOther.ProjectID != "" {
		t.Fatalf("history assignment = matching %#v, other %#v", assignedMatching, unassignedOther)
	}
}

func TestSessionMetadataPatchRejectsWorkspaceIdentityFields(t *testing.T) {
	srv, store := newServeProjectTestServer(t)
	now := time.Now()
	sess := &session.Session{ID: "protected", Provider: "mock", Model: "mock", CWD: t.TempDir(), CreatedAt: now, UpdatedAt: now, Status: session.StatusComplete}
	must.NoErr(t, store.Create(context.Background(), sess))
	for _, body := range []string{`{"project_id":"prj_other"}`, `{"cwd":"/tmp/other"}`, `{"worktree_dir":"/tmp/other"}`} {
		rr := webtest.Serve(srv.handleSessionByID, webtest.JSON(http.MethodPatch, "/v1/sessions/"+sess.ID, body))
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("body=%s status=%d response=%s", body, rr.Code, rr.Body.String())
		}
	}
	persisted, err := store.Get(context.Background(), sess.ID)
	if err != nil || persisted.CWD != sess.CWD || persisted.ProjectID != "" || persisted.WorktreeDir != "" {
		t.Fatalf("protected metadata changed: %#v, %v", persisted, err)
	}
}

func TestProjectByIDWithoutProjectStoreReturnsTypedUnavailable(t *testing.T) {
	srv := &serveServer{projectsEnabled: true}
	rr := webtest.Serve(srv.handleProjectByID, httptest.NewRequest(http.MethodGet, "/v1/projects/prj_missing", nil))
	if rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), "projects_unavailable") {
		t.Fatalf("missing project store status=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestProjectsDisabledRoutesAndResponseProjectRejection(t *testing.T) {
	srv, _ := newServeProjectTestServer(t)
	srv.projectsEnabled = false
	rr := webtest.Serve(srv.handleProjects, httptest.NewRequest(http.MethodGet, "/v1/projects", nil))
	if rr.Code != http.StatusNotFound || !strings.Contains(rr.Body.String(), "projects_disabled") {
		t.Fatalf("disabled projects status=%d body=%s", rr.Code, rr.Body.String())
	}
	_, err := srv.resolveWorkspace(context.Background(), serveWorkspaceRequest{ProjectID: "prj_spoofed"})
	var typed *serveWorkspaceError
	if !errors.As(err, &typed) || typed.Status != http.StatusBadRequest || typed.Code != "projects_disabled" {
		t.Fatalf("disabled project request = %#v", err)
	}
}

func TestDisabledModeRestoresExistingProjectSessionSnapshot(t *testing.T) {
	srv, store := newServeProjectTestServer(t)
	ctx := context.Background()
	root := t.TempDir()
	project := &session.Project{Name: "Existing", CanonicalDir: root}
	must.NoErr(t, store.CreateProject(ctx, project))
	now := time.Now()
	persisted := &session.Session{ID: "disabled-project-resume", Provider: "mock", Model: "mock", Origin: session.OriginWeb, CreatedAt: now, UpdatedAt: now, Status: session.StatusComplete}
	must.NoErr(t, store.Create(ctx, persisted))
	binder, _ := session.AsSessionWorkspaceBinder(store)
	must.NoErr(t, must.ErrOf(binder.BindSessionWorkspace(ctx, persisted.ID, session.SessionWorkspaceBinding{ProjectID: project.ID, CWD: root})))
	srv.projectsEnabled = false
	toolCfg := tools.DefaultToolConfig()
	manager, err := tools.NewToolManager(&toolCfg, &config.Config{})
	must.NoErr(t, err)
	rt := &serveRuntime{toolMgr: manager}
	must.NoErr(t, srv.ensureRuntimeBaseDirForSession(ctx, persisted.ID, rt), "restore disabled-mode project session")
	if !sameServePath(manager.BaseDir(), root) {
		t.Fatalf("restored base dir = %q, want %q", manager.BaseDir(), root)
	}
	must.NoErr(t, os.Remove(root))
	noToolsRuntime := &serveRuntime{}
	var workspaceErr *serveWorkspaceError
	if err := srv.ensureRuntimeBaseDirForSession(ctx, persisted.ID, noToolsRuntime); !errors.As(err, &workspaceErr) || workspaceErr.Code != "project_unavailable" {
		t.Fatalf("missing project root without tool manager did not fail closed: %v", err)
	}
}

func TestEvictedNoProjectRuntimeRestoresPersistedWorkspaceCapability(t *testing.T) {
	ctx := context.Background()
	store := sessiontest.New(t)

	root := t.TempDir()
	now := time.Now()
	persisted := &session.Session{ID: "evicted-no-project-runtime", Provider: "mock", Model: "mock", Origin: session.OriginWeb, CreatedAt: now, UpdatedAt: now, Status: session.StatusActive}
	must.NoErr(t, store.Create(ctx, persisted))
	toolCfg := tools.DefaultToolConfig()
	first, err := tools.NewToolManager(&toolCfg, &config.Config{})
	must.NoErr(t, err)
	srv := &serveServer{cfg: serveServerConfig{ui: true}, store: store, startupDir: root}
	must.NoErr(t, srv.bindResolvedWorkspace(ctx, persisted.ID, &serveRuntime{toolMgr: first}, serveWorkspaceBinding{RootDir: root, RuntimeDir: root}))

	// A fresh manager simulates the in-memory runtime being evicted after the
	// default idle TTL. Non-Git workspaces have no currentGitRoot fallback.
	resumed, err := tools.NewToolManager(&toolCfg, &config.Config{})
	must.NoErr(t, err)
	must.NoErr(t, srv.ensureRuntimeBaseDirForSession(ctx, persisted.ID, &serveRuntime{toolMgr: resumed}))
	if !sameServePath(resumed.BaseDir(), root) {
		t.Fatalf("restored base dir = %q, want %q", resumed.BaseDir(), root)
	}
}

func TestEvictedProjectRuntimeRecreatesExactWorkspaceBeforeResponse(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	srv, store := newServeProjectTestServer(t)
	ctx := context.Background()
	repo := newGitRepoForBindingTest(t)
	project := &session.Project{Name: "Eviction", CanonicalDir: repo}
	must.NoErr(t, store.CreateProject(ctx, project))
	managed, err := worktree.Create(ctx, repo, worktree.CreateOptions{Name: "eviction-restore"})
	must.NoErr(t, err)
	now := time.Now()
	persisted := &session.Session{ID: "evicted-project-runtime", Provider: "mock", Model: "mock-model", Origin: session.OriginWeb, CreatedAt: now, UpdatedAt: now, Status: session.StatusComplete}
	must.NoErr(t, store.Create(ctx, persisted))
	binder, _ := session.AsSessionWorkspaceBinder(store)
	must.NoErr(t, must.ErrOf(binder.BindSessionWorkspace(ctx, persisted.ID, session.SessionWorkspaceBinding{ProjectID: project.ID, CWD: managed.Dir, WorktreeDir: managed.Dir})))
	user := session.NewMessage(persisted.ID, core.UserText("before eviction"), 0)
	must.NoErr(t, store.AddMessage(ctx, persisted.ID, user))
	assistant := session.NewMessage(persisted.ID, core.AssistantText("durable anchor"), 1)
	must.NoErr(t, store.AddMessage(ctx, persisted.ID, assistant))
	var manager *tools.ToolManager
	var provider *mockprovider.MockProvider
	factoryCalls := 0
	srv.sessionMgr = newServeSessionManager(time.Minute, 8, func(context.Context) (*serveRuntime, error) {
		factoryCalls++
		provider = mockprovider.NewMockProvider("mock").AddTextResponse("after eviction")
		toolCfg := tools.DefaultToolConfig()
		var managerErr error
		manager, managerErr = tools.NewToolManager(&toolCfg, &config.Config{})
		if managerErr != nil {
			return nil, managerErr
		}
		rt := &serveRuntime{provider: provider, engine: engine.NewEngine(provider, nil), toolMgr: manager, defaultModel: "mock-model"}
		rt.Touch()
		return rt, nil
	})
	t.Cleanup(srv.sessionMgr.Close)
	previousID := fmt.Sprintf("%s%d", durableResponseMessagePrefix, assistant.ID)
	body := fmt.Sprintf(`{"input":"resume","previous_response_id":%q,"client_message_id":"msg-after-eviction","project_id":%q}`, previousID, project.ID)
	req := webtest.JSON(http.MethodPost, "/v1/responses", body)
	req.Header.Set("X-Term-LLM-UI-Version", "test")
	rr := webtest.Serve(srv.handleResponses, req)
	webtest.Status(t, rr, http.StatusOK, "evicted resume")
	baseDir := ""
	if manager != nil {
		baseDir = manager.BaseDir()
	}
	if factoryCalls != 1 || provider == nil || len(provider.Requests) != 1 || manager == nil || !sameServePath(baseDir, managed.Dir) {
		t.Fatalf("recreated runtime calls=%d provider=%#v base=%q", factoryCalls, provider, baseDir)
	}
}

func TestFirstPartyResponseBindsProjectAndManagedWorktreeBeforeProvider(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	srv, store := newServeProjectTestServer(t)
	ctx := context.Background()
	repo := newGitRepoForBindingTest(t)
	project := &session.Project{Name: "Git project", CanonicalDir: repo}
	must.NoErr(t, store.CreateProject(ctx, project))
	managed, err := worktree.Create(ctx, repo, worktree.CreateOptions{Name: "response-binding"})
	must.NoErr(t, err)

	var provider *mockprovider.MockProvider
	var manager *tools.ToolManager
	srv.sessionMgr = newServeSessionManager(time.Minute, 8, func(context.Context) (*serveRuntime, error) {
		provider = mockprovider.NewMockProvider("mock")
		provider.AddTextResponse("bound")
		toolCfg := tools.DefaultToolConfig()
		var managerErr error
		manager, managerErr = tools.NewToolManager(&toolCfg, &config.Config{})
		if managerErr != nil {
			return nil, managerErr
		}
		rt := &serveRuntime{provider: provider, engine: engine.NewEngine(provider, nil), toolMgr: manager, defaultModel: "mock-model"}
		rt.Touch()
		return rt, nil
	})
	t.Cleanup(srv.sessionMgr.Close)

	body := fmt.Sprintf(`{"input":"hello","client_message_id":"msg-project-worktree","project_id":%q,"worktree_dir":%q}`, project.ID, managed.Dir)
	req := webtest.JSON(http.MethodPost, "/v1/responses", body)
	req.Header.Set("X-Term-LLM-UI-Version", "test")
	rr := webtest.Serve(srv.handleResponses, req)
	webtest.Status(t, rr, http.StatusOK)
	sessionID := rr.Header().Get("x-session-id")
	persisted, err := store.Get(ctx, sessionID)
	if err != nil || persisted == nil {
		t.Fatalf("load bound session: %#v, %v", persisted, err)
	}
	if persisted.ProjectID != project.ID || !sameServePath(persisted.CWD, managed.Dir) || !sameServePath(persisted.WorktreeDir, managed.Dir) {
		t.Fatalf("persisted binding = %#v", persisted)
	}
	if manager == nil || !sameServePath(manager.BaseDir(), managed.Dir) {
		t.Fatalf("runtime base = %q, want %q", manager.BaseDir(), managed.Dir)
	}
	if provider == nil || len(provider.Requests) != 1 {
		t.Fatalf("provider requests = %#v", provider)
	}

	externalRR := webtest.Serve(srv.handleResponses, webtest.JSON(http.MethodPost, "/v1/responses", `{"input":"external unbound"}`))
	webtest.Status(t, externalRR, http.StatusOK, "header-less")
	externalSession, err := store.Get(ctx, externalRR.Header().Get("x-session-id"))
	if err != nil || externalSession == nil || externalSession.ProjectID != "" || externalSession.CWD != "" || externalSession.WorktreeDir != "" {
		t.Fatalf("header-less omission became project-dependent: %#v, %v", externalSession, err)
	}
	explicitWorktreeReq := webtest.JSON(http.MethodPost, "/v1/responses", fmt.Sprintf(`{"input":"external worktree","worktree_dir":%q}`, managed.Dir))
	explicitWorktreeRR := webtest.Serve(srv.handleResponses, explicitWorktreeReq)
	explicitWorktreeSession, err := store.Get(ctx, explicitWorktreeRR.Header().Get("x-session-id"))
	if explicitWorktreeRR.Code != http.StatusOK || err != nil || explicitWorktreeSession == nil || explicitWorktreeSession.ProjectID != "" || !sameServePath(explicitWorktreeSession.CWD, managed.Dir) || !sameServePath(explicitWorktreeSession.WorktreeDir, managed.Dir) {
		t.Fatalf("explicit third-party worktree status=%d session=%#v err=%v body=%s", explicitWorktreeRR.Code, explicitWorktreeSession, err, explicitWorktreeRR.Body.String())
	}
	explicitExternalReq := webtest.JSON(http.MethodPost, "/v1/responses", fmt.Sprintf(`{"input":"external project","project_id":%q}`, project.ID))
	explicitExternalRR := webtest.Serve(srv.handleResponses, explicitExternalReq)
	explicitExternalSession, err := store.Get(ctx, explicitExternalRR.Header().Get("x-session-id"))
	if explicitExternalRR.Code != http.StatusOK || err != nil || explicitExternalSession == nil || explicitExternalSession.ProjectID != project.ID || !sameServePath(explicitExternalSession.CWD, repo) {
		t.Fatalf("explicit third-party project status=%d session=%#v err=%v body=%s", explicitExternalRR.Code, explicitExternalSession, err, explicitExternalRR.Body.String())
	}

	srv.bootstrapProjectID = project.ID
	legacyReq := webtest.JSON(http.MethodPost, "/v1/responses", `{"input":"legacy UI","client_message_id":"msg-legacy-default","use_default_workspace":true}`)
	legacyReq.Header.Set("X-Term-LLM-UI-Version", "old")
	legacyRR := webtest.Serve(srv.handleResponses, legacyReq)
	webtest.Status(t, legacyRR, http.StatusOK, "legacy default translation")
	legacySession, err := store.Get(ctx, legacyRR.Header().Get("x-session-id"))
	if err != nil || legacySession == nil || legacySession.ProjectID != project.ID || !sameServePath(legacySession.CWD, repo) {
		t.Fatalf("legacy default translation binding = %#v, %v", legacySession, err)
	}
	archivedState := true
	must.NoErr(t, must.ErrOf(store.UpdateProject(ctx, project.ID, session.ProjectUpdate{Archived: &archivedState})))
	archivedLegacyReq := webtest.JSON(http.MethodPost, "/v1/responses", `{"input":"stale archived bootstrap","client_message_id":"msg-legacy-archived","use_default_workspace":true}`)
	archivedLegacyReq.Header.Set("X-Term-LLM-UI-Version", "old")
	archivedLegacyRR := webtest.Serve(srv.handleResponses, archivedLegacyReq)
	if archivedLegacyRR.Code != http.StatusConflict || !strings.Contains(archivedLegacyRR.Body.String(), "refresh_required") {
		t.Fatalf("archived bootstrap translation status=%d body=%s", archivedLegacyRR.Code, archivedLegacyRR.Body.String())
	}
	archivedState = false
	must.NoErr(t, must.ErrOf(store.UpdateProject(ctx, project.ID, session.ProjectUpdate{Archived: &archivedState})))

	srv.projectsEnabled = false
	srv.cfg.ui = true
	srv.worktreeRootOnce = sync.Once{}
	srv.worktreeRootFn = worktreeRootForTest(repo)
	disabledGitReq := webtest.JSON(http.MethodPost, "/v1/responses", `{"input":"disabled Git","client_message_id":"msg-disabled-git","use_default_workspace":true}`)
	disabledGitReq.Header.Set("X-Term-LLM-UI-Version", "test")
	disabledGitRR := webtest.Serve(srv.handleResponses, disabledGitReq)
	disabledGitSession, err := store.Get(ctx, disabledGitRR.Header().Get("x-session-id"))
	if disabledGitRR.Code != http.StatusOK || err != nil || disabledGitSession == nil || disabledGitSession.ProjectID != "" || !sameServePath(disabledGitSession.CWD, repo) {
		t.Fatalf("disabled Git default status=%d session=%#v err=%v body=%s", disabledGitRR.Code, disabledGitSession, err, disabledGitRR.Body.String())
	}

	srv.worktreeRootOnce = sync.Once{}
	srv.worktreeRootFn = func() (string, error) { return "", errors.New("not a Git repository") }
	disabledNonGitReq := webtest.JSON(http.MethodPost, "/v1/responses", `{"input":"disabled non-Git","client_message_id":"msg-disabled-nongit","use_default_workspace":true}`)
	disabledNonGitReq.Header.Set("X-Term-LLM-UI-Version", "test")
	disabledNonGitRR := webtest.Serve(srv.handleResponses, disabledNonGitReq)
	disabledNonGitSession, err := store.Get(ctx, disabledNonGitRR.Header().Get("x-session-id"))
	if disabledNonGitRR.Code != http.StatusOK || err != nil || disabledNonGitSession == nil || disabledNonGitSession.ProjectID != "" || disabledNonGitSession.CWD != "" || disabledNonGitSession.WorktreeDir != "" {
		t.Fatalf("disabled non-Git default status=%d session=%#v err=%v body=%s", disabledNonGitRR.Code, disabledNonGitSession, err, disabledNonGitRR.Body.String())
	}
}

func TestConcurrentFreshResponsesFirstBindingWinsAndLoserConflicts(t *testing.T) {
	srv, store := newServeProjectTestServer(t)
	ctx := context.Background()
	projectA, projectB := &session.Project{Name: "A", CanonicalDir: t.TempDir()}, &session.Project{Name: "B", CanonicalDir: t.TempDir()}
	for _, project := range []*session.Project{projectA, projectB} {
		must.NoErr(t, store.CreateProject(ctx, project))
	}
	provider := mockprovider.NewMockProvider("mock")
	provider.AddTextResponse("winner")
	srv.sessionMgr = newServeSessionManager(time.Minute, 8, func(context.Context) (*serveRuntime, error) {
		rt := &serveRuntime{provider: provider, engine: engine.NewEngine(provider, nil), defaultModel: "mock-model"}
		rt.Touch()
		return rt, nil
	})
	t.Cleanup(srv.sessionMgr.Close)

	const sessionID = "concurrent-project-bind"
	makeRequest := func(projectID, messageID, model string) *http.Request {
		body := fmt.Sprintf(`{"input":"hello","client_message_id":%q,"project_id":%q,"model":%q}`, messageID, projectID, model)
		req := webtest.JSON(http.MethodPost, "/v1/responses", body)
		req.Header.Set("X-Term-LLM-UI-Version", "test")
		req.Header.Set("session_id", sessionID)
		return req
	}
	type result struct {
		project *session.Project
		model   string
		rr      *httptest.ResponseRecorder
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for i, project := range []*session.Project{projectA, projectB} {
		project, messageID, model := project, fmt.Sprintf("msg-racer-%d", i), fmt.Sprintf("model-racer-%d", i)
		go func() {
			<-start
			rr := webtest.Serve(srv.handleResponses, makeRequest(project.ID, messageID, model))
			results <- result{project: project, model: model, rr: rr}
		}()
	}
	close(start)
	first, second := <-results, <-results
	var winner, loser result
	for _, candidate := range []result{first, second} {
		switch candidate.rr.Code {
		case http.StatusOK:
			winner = candidate
		case http.StatusConflict:
			loser = candidate
		}
	}
	if winner.rr == nil || loser.rr == nil || !strings.Contains(loser.rr.Body.String(), `"code":"workspace_conflict"`) {
		t.Fatalf("concurrent statuses = %d (%s), %d (%s); want one 200 and one 409 workspace_conflict", first.rr.Code, first.rr.Body.String(), second.rr.Code, second.rr.Body.String())
	}
	if len(provider.RecordedRequests()) != 1 {
		t.Fatalf("provider requests = %d, want only winner", len(provider.RecordedRequests()))
	}
	persisted, err := store.Get(ctx, sessionID)
	if err != nil || persisted.ProjectID != winner.project.ID || persisted.Model != winner.model || !sameServePath(persisted.CWD, winner.project.CanonicalDir) {
		t.Fatalf("winning binding = %#v, winner=%s loser-body=%s err=%v", persisted, winner.project.ID, loser.rr.Body.String(), err)
	}
}

func TestResponseProjectValidationFailsBeforeRuntimeOrProvider(t *testing.T) {
	srv, store := newServeProjectTestServer(t)
	ctx := context.Background()
	factoryCalls := 0
	srv.sessionMgr = newServeSessionManager(time.Minute, 8, func(context.Context) (*serveRuntime, error) {
		factoryCalls++
		return nil, errors.New("runtime factory must not run")
	})
	t.Cleanup(srv.sessionMgr.Close)

	request := func(sessionID, projectID string) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"input":"hello","client_message_id":"msg-project-validation","project_id":%q}`, projectID)
		req := webtest.JSON(http.MethodPost, "/v1/responses", body)
		req.Header.Set("X-Term-LLM-UI-Version", "test")
		if sessionID != "" {
			req.Header.Set("session_id", sessionID)
		}
		rr := webtest.Serve(srv.handleResponses, req)
		return rr
	}

	if rr := request("", ""); rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "project_required") {
		t.Fatalf("first-party omission status=%d body=%s", rr.Code, rr.Body.String())
	}
	legacyReq := webtest.JSON(http.MethodPost, "/v1/responses", `{"input":"legacy","client_message_id":"msg-stale-assets","use_default_workspace":true}`)
	legacyReq.Header.Set("X-Term-LLM-UI-Version", "old")
	legacyRR := webtest.Serve(srv.handleResponses, legacyReq)
	if legacyRR.Code != http.StatusConflict || !strings.Contains(legacyRR.Body.String(), "refresh_required") {
		t.Fatalf("unusable legacy default status=%d body=%s", legacyRR.Code, legacyRR.Body.String())
	}
	if rr := request("", "prj_missing"); rr.Code != http.StatusNotFound || !strings.Contains(rr.Body.String(), "project_not_found") {
		t.Fatalf("missing project status=%d body=%s", rr.Code, rr.Body.String())
	}

	archived := &session.Project{Name: "Archived", CanonicalDir: t.TempDir()}
	must.NoErr(t, store.CreateProject(ctx, archived))
	archive := true
	must.NoErr(t, must.ErrOf(store.UpdateProject(ctx, archived.ID, session.ProjectUpdate{Archived: &archive})))
	if rr := request("", archived.ID); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "project_archived") {
		t.Fatalf("archived project status=%d body=%s", rr.Code, rr.Body.String())
	}
	must.NoErr(t, os.Remove(archived.CanonicalDir))
	if rr := request("", archived.ID); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "project_unavailable") {
		t.Fatalf("archived unavailable project status=%d body=%s", rr.Code, rr.Body.String())
	}

	unavailableDir := filepath.Join(t.TempDir(), "unavailable")
	must.NoErr(t, os.Mkdir(unavailableDir, 0o755))
	unavailable := &session.Project{Name: "Unavailable", CanonicalDir: unavailableDir}
	must.NoErr(t, store.CreateProject(ctx, unavailable))
	must.NoErr(t, os.Remove(unavailableDir))
	if rr := request("", unavailable.ID); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "project_unavailable") {
		t.Fatalf("unavailable project status=%d body=%s", rr.Code, rr.Body.String())
	}

	rootA, rootB := t.TempDir(), t.TempDir()
	projectA, projectB := &session.Project{Name: "A", CanonicalDir: rootA}, &session.Project{Name: "B", CanonicalDir: rootB}
	for _, project := range []*session.Project{projectA, projectB} {
		must.NoErr(t, store.CreateProject(ctx, project))
	}
	now := time.Now()
	historical := &session.Session{ID: "response-historical-assignment-bypass", Provider: "mock", Model: "mock", CWD: rootA, Origin: session.OriginWeb, CreatedAt: now, UpdatedAt: now, Status: session.StatusComplete}
	must.NoErr(t, store.Create(ctx, historical))
	if rr := request(historical.ID, projectA.ID); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "workspace_conflict") {
		t.Fatalf("historical assignment bypass status=%d body=%s", rr.Code, rr.Body.String())
	}
	unchanged, err := store.Get(ctx, historical.ID)
	if err != nil || unchanged.ProjectID != "" {
		t.Fatalf("Responses API assigned historical session: %#v, %v", unchanged, err)
	}
	bound := &session.Session{ID: "response-project-conflict", Provider: "mock", Model: "mock", ProjectID: projectA.ID, CWD: rootA, Origin: session.OriginWeb, CreatedAt: now, UpdatedAt: now, Status: session.StatusComplete}
	must.NoErr(t, store.Create(ctx, bound))
	if rr := request(bound.ID, projectB.ID); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "workspace_conflict") {
		t.Fatalf("conflicting project status=%d body=%s", rr.Code, rr.Body.String())
	}
	if factoryCalls != 0 {
		t.Fatalf("runtime/provider factory calls = %d, want zero", factoryCalls)
	}
}

func TestProjectSessionCursorIsBoundToItsGroup(t *testing.T) {
	srv, _ := newServeProjectTestServer(t)
	cursor := session.EncodeProjectSessionCursor(session.SessionSummary{ProjectID: "prj_a", Number: 10, CreatedAt: time.Now()})
	for _, target := range []string{
		"/v1/sessions?project_id=prj_b&cursor=" + cursor,
		"/v1/sessions?scope=all&project_id=prj_a",
		"/v1/sessions?scope=bogus",
	} {
		rr := webtest.Serve(srv.handleSessions, httptest.NewRequest(http.MethodGet, target, nil))
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("%s status=%d body=%s, want 400", target, rr.Code, rr.Body.String())
		}
	}
}

func TestRecentSessionListingPaginatesAcrossProjects(t *testing.T) {
	srv, store := newServeProjectTestServer(t)
	ctx := context.Background()
	project := &session.Project{Name: "Alpha", CanonicalDir: t.TempDir()}
	must.NoErr(t, store.CreateProject(ctx, project))
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	for i := 0; i < 5; i++ {
		now := base.Add(time.Duration(i) * time.Minute)
		sess := &session.Session{ID: fmt.Sprintf("recent-%d", i), Provider: "mock", Model: "mock", Origin: session.OriginWeb, CreatedAt: now, UpdatedAt: now, Status: session.StatusComplete}
		if i%2 == 0 {
			sess.ProjectID = project.ID
			sess.CWD = project.CanonicalDir
		}
		must.NoErr(t, store.Create(ctx, sess))
	}
	page := func(target string) ([]string, string) {
		t.Helper()
		rr := webtest.Serve(srv.handleSessions, httptest.NewRequest(http.MethodGet, target, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", target, rr.Code, rr.Body.String())
		}
		var payload struct {
			Sessions []struct {
				ID string `json:"id"`
			} `json:"sessions"`
			NextCursor string `json:"next_cursor"`
		}
		must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &payload))
		ids := make([]string, 0, len(payload.Sessions))
		for _, entry := range payload.Sessions {
			ids = append(ids, entry.ID)
		}
		return ids, payload.NextCursor
	}

	got, cursor := page("/v1/sessions?scope=all&limit=2")
	if len(got) != 2 || cursor == "" {
		t.Fatalf("first page = %v cursor=%q, want 2 sessions and a cursor", got, cursor)
	}
	wrongScope := webtest.Serve(srv.handleSessions, httptest.NewRequest(http.MethodGet, "/v1/sessions?limit=2&cursor="+cursor, nil))
	if wrongScope.Code != http.StatusBadRequest || !strings.Contains(wrongScope.Body.String(), "invalid_cursor") {
		t.Fatalf("cross-scope cursor status=%d body=%s", wrongScope.Code, wrongScope.Body.String())
	}
	for cursor != "" {
		ids, next := page("/v1/sessions?scope=all&limit=2&cursor=" + cursor)
		got = append(got, ids...)
		cursor = next
	}
	want := []string{"recent-4", "recent-3", "recent-2", "recent-1", "recent-0"}
	if len(got) != len(want) {
		t.Fatalf("paged sessions = %v, want %v", got, want)
	}
	for i, id := range want {
		if got[i] != id {
			t.Fatalf("paged order = %v, want %v", got, want)
		}
	}
}

func TestSidebarRecentCursorContinuesGlobalListing(t *testing.T) {
	srv, store := newServeProjectTestServer(t)
	ctx := context.Background()
	project := &session.Project{Name: "Alpha", CanonicalDir: t.TempDir()}
	must.NoErr(t, store.CreateProject(ctx, project))
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	for i := 0; i < 32; i++ {
		now := base.Add(time.Duration(i) * time.Second)
		sess := &session.Session{ID: fmt.Sprintf("sidebar-recent-%02d", i), Provider: "mock", Model: "mock", ProjectID: project.ID, CWD: project.CanonicalDir, Origin: session.OriginWeb, CreatedAt: now, UpdatedAt: now, Status: session.StatusComplete}
		must.NoErr(t, store.Create(ctx, sess))
	}

	rr := webtest.Serve(srv.handleSidebar, httptest.NewRequest(http.MethodGet, "/v1/sidebar?per_project=12", nil))
	webtest.Status(t, rr, http.StatusOK, "sidebar")
	var sidebar struct {
		RecentSessions []struct {
			ID string `json:"id"`
		} `json:"recent_sessions"`
		RecentNextCursor string `json:"recent_next_cursor"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &sidebar); err != nil || len(sidebar.RecentSessions) != 30 || sidebar.RecentNextCursor == "" {
		t.Fatalf("sidebar recent page=%d cursor=%q err=%v", len(sidebar.RecentSessions), sidebar.RecentNextCursor, err)
	}

	target := "/v1/sessions?scope=all&limit=30&cursor=" + url.QueryEscape(sidebar.RecentNextCursor)
	next := webtest.Serve(srv.handleSessions, httptest.NewRequest(http.MethodGet, target, nil))
	webtest.Status(t, next, http.StatusOK, "recent continuation")
	var continuation struct {
		Sessions []struct {
			ID string `json:"id"`
		} `json:"sessions"`
		NextCursor string `json:"next_cursor"`
	}
	must.NoErr(t, json.Unmarshal(next.Body.Bytes(), &continuation))
	if len(continuation.Sessions) != 2 || continuation.NextCursor != "" {
		t.Fatalf("continuation=%#v cursor=%q", continuation.Sessions, continuation.NextCursor)
	}
	seen := make(map[string]bool, 32)
	for _, entry := range sidebar.RecentSessions {
		seen[entry.ID] = true
	}
	for _, entry := range continuation.Sessions {
		if seen[entry.ID] {
			t.Fatalf("recent continuation duplicated %s", entry.ID)
		}
		seen[entry.ID] = true
	}
	if len(seen) != 32 {
		t.Fatalf("recent listing covered %d sessions, want 32", len(seen))
	}
}

func TestFlatSessionListingPaginatesWhenProjectsDisabled(t *testing.T) {
	srv, store := newServeProjectTestServer(t)
	srv.projectsEnabled = false
	ctx := context.Background()
	legacy := &session.Project{Name: "Legacy", CanonicalDir: t.TempDir()}
	must.NoErr(t, store.CreateProject(ctx, legacy))
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	for i := 0; i < 5; i++ {
		now := base.Add(time.Duration(i) * time.Minute)
		sess := &session.Session{ID: fmt.Sprintf("flat-%d", i), Provider: "mock", Model: "mock", Origin: session.OriginWeb, CreatedAt: now, UpdatedAt: now, Status: session.StatusComplete}
		if i < 2 {
			// Sessions assigned while projects were enabled still belong to
			// the flat listing once projects are disabled.
			sess.ProjectID = legacy.ID
			sess.CWD = legacy.CanonicalDir
		}
		must.NoErr(t, store.Create(ctx, sess))
	}
	page := func(target string) ([]string, string) {
		t.Helper()
		rr := webtest.Serve(srv.handleSessions, httptest.NewRequest(http.MethodGet, target, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", target, rr.Code, rr.Body.String())
		}
		var payload struct {
			Sessions []struct {
				ID string `json:"id"`
			} `json:"sessions"`
			NextCursor string `json:"next_cursor"`
		}
		must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &payload))
		ids := make([]string, 0, len(payload.Sessions))
		for _, entry := range payload.Sessions {
			ids = append(ids, entry.ID)
		}
		return ids, payload.NextCursor
	}

	got, cursor := page("/v1/sessions?limit=2")
	if len(got) != 2 || cursor == "" {
		t.Fatalf("first page = %v cursor=%q, want 2 sessions and a cursor", got, cursor)
	}
	for steps := 0; cursor != ""; steps++ {
		if steps > 5 {
			t.Fatalf("cursor never terminated; collected %v", got)
		}
		ids, next := page("/v1/sessions?limit=2&cursor=" + cursor)
		got = append(got, ids...)
		cursor = next
	}
	if len(got) != 5 {
		t.Fatalf("paged sessions = %v, want all 5", got)
	}
	want := []string{"flat-4", "flat-3", "flat-2", "flat-1", "flat-0"}
	for i, id := range want {
		if got[i] != id {
			t.Fatalf("paged order = %v, want %v", got, want)
		}
	}

	// Legacy callers without an explicit limit keep the bounded snapshot.
	all, legacyCursor := page("/v1/sessions")
	if len(all) != 5 || legacyCursor != "" {
		t.Fatalf("legacy listing = %d sessions cursor=%q, want 5 and no cursor", len(all), legacyCursor)
	}
}

func TestSidebarAndStatusHTTPExposeBoundedProjectMetadata(t *testing.T) {
	srv, store := newServeProjectTestServer(t)
	srv.cfgRef = &config.Config{Providers: map[string]config.ProviderConfig{}}
	ctx := context.Background()
	project := &session.Project{Name: "HTTP project", CanonicalDir: t.TempDir()}
	must.NoErr(t, store.CreateProject(ctx, project))
	for i := 0; i < 3; i++ {
		now := time.Now().Add(time.Duration(i) * time.Second)
		sess := &session.Session{ID: fmt.Sprintf("http-project-%d", i), Provider: "ChatGPT (gpt-5.6-sol, effort=low)", Model: "gpt-5.6-sol", Agent: "developer", ProjectID: project.ID, CWD: project.CanonicalDir, CreatedAt: now, UpdatedAt: now, Status: session.StatusComplete}
		must.NoErr(t, store.Create(ctx, sess))
	}
	sidebarRR := webtest.Serve(srv.handleSidebar, httptest.NewRequest(http.MethodGet, "/v1/sidebar?per_project=1&include_archived_projects=1", nil))
	webtest.Status(t, sidebarRR, http.StatusOK, "sidebar")
	var sidebarPayload struct {
		Groups         []session.SidebarGroup `json:"groups"`
		RecentSessions []struct {
			ID          string `json:"id"`
			ProjectName string `json:"project_name"`
			Provider    string `json:"provider"`
			Agent       string `json:"agent"`
		} `json:"recent_sessions"`
		RecentNextCursor string `json:"recent_next_cursor"`
	}
	if err := json.Unmarshal(sidebarRR.Body.Bytes(), &sidebarPayload); err != nil || len(sidebarPayload.Groups) != 1 {
		t.Fatalf("sidebar payload = %#v, %v", sidebarPayload, err)
	}
	group := sidebarPayload.Groups[0]
	if group.Project == nil || group.Project.ID != project.ID || group.SessionCount != 3 || len(group.Sessions) != 1 || group.NextCursor == "" {
		t.Fatalf("bounded sidebar group = %#v", group)
	}
	if got := group.Sessions[0].ProviderKey; got != "chatgpt" {
		t.Fatalf("sidebar provider_key = %q, want canonical chatgpt", got)
	}
	if len(sidebarPayload.RecentSessions) != 3 || sidebarPayload.RecentNextCursor != "" {
		t.Fatalf("recent sidebar payload = %#v cursor=%q", sidebarPayload.RecentSessions, sidebarPayload.RecentNextCursor)
	}
	if recent := sidebarPayload.RecentSessions[0]; recent.ProjectName != project.Name || recent.Provider != "chatgpt" || recent.Agent != "developer" {
		t.Fatalf("recent sidebar metadata = %#v", recent)
	}

	statusRR := webtest.Serve(srv.handleSessionsStatus, httptest.NewRequest(http.MethodGet, "/v1/sessions/status", nil))
	webtest.Status(t, statusRR, http.StatusOK, "status endpoint")
	var statusPayload struct {
		Sessions []struct {
			ID          string `json:"id"`
			ProjectID   string `json:"project_id"`
			ProjectName string `json:"project_name"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(statusRR.Body.Bytes(), &statusPayload); err != nil || len(statusPayload.Sessions) != 3 {
		t.Fatalf("status payload = %#v, %v", statusPayload, err)
	}
	for _, entry := range statusPayload.Sessions {
		if entry.ProjectID != project.ID || entry.ProjectName != project.Name {
			t.Fatalf("status project metadata = %#v", entry)
		}
	}
}

func TestProjectWorktreeSwitchMovesExistingConversation(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	srv, store := newServeProjectTestServer(t)
	repo := newGitRepoForBindingTest(t)
	project := &session.Project{Name: "Switch project", CanonicalDir: repo}
	must.NoErr(t, store.CreateProject(context.Background(), project))
	wt, err := worktree.Create(context.Background(), repo, worktree.CreateOptions{Name: "switch-target"})
	must.NoErr(t, err)
	now := time.Now()
	sess := &session.Session{ID: "switch-session", Provider: "mock", Model: "mock", Origin: session.OriginWeb, CreatedAt: now, UpdatedAt: now, Status: session.StatusActive}
	must.NoErr(t, store.Create(context.Background(), sess))
	must.NoErr(t, must.ErrOf(store.BindSessionWorkspace(context.Background(), sess.ID, session.SessionWorkspaceBinding{ProjectID: project.ID, CWD: repo})))
	toolCfg := tools.DefaultToolConfig()
	manager, err := tools.NewToolManager(&toolCfg, &config.Config{})
	must.NoErr(t, err)
	must.NoErr(t, manager.SetBaseDir(repo))
	rt := &serveRuntime{toolMgr: manager, sessionMeta: sess}
	srv.sessionMgr = &serveSessionManager{sessions: map[string]*serveRuntime{sess.ID: rt}}

	switchRequest := func(dir string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(worktreeSwitchRequest{Dir: dir})
		req := httptest.NewRequest(http.MethodPost, "/v1/projects/"+project.ID+"/worktrees/switch", bytes.NewReader(body))
		req.Header.Set(requestSessionIDHeader, sess.ID)
		rr := webtest.Serve(srv.handleProjectByID, req)
		return rr
	}
	webtest.Status(t, switchRequest(t.TempDir()), http.StatusBadRequest, "unmanaged switch")
	webtest.Status(t, switchRequest(wt.Dir), http.StatusOK, "switch to worktree")
	persisted, err := store.Get(context.Background(), sess.ID)
	if err != nil || !sameServePath(persisted.CWD, wt.Dir) || !sameServePath(persisted.WorktreeDir, wt.Dir) {
		t.Fatalf("worktree binding = %#v, %v", persisted, err)
	}
	if !sameServePath(manager.BaseDir(), wt.Dir) || rt.sessionMeta == nil || !sameServePath(rt.sessionMeta.WorktreeDir, wt.Dir) {
		t.Fatalf("live worktree binding = base %q session %#v", manager.BaseDir(), rt.sessionMeta)
	}
	webtest.Status(t, switchRequest(""), http.StatusOK, "switch to root")
	persisted, err = store.Get(context.Background(), sess.ID)
	if err != nil || !sameServePath(persisted.CWD, repo) || persisted.WorktreeDir != "" {
		t.Fatalf("root binding = %#v, %v", persisted, err)
	}
	if !sameServePath(manager.BaseDir(), repo) || rt.sessionMeta == nil || rt.sessionMeta.WorktreeDir != "" {
		t.Fatalf("live root binding = base %q session %#v", manager.BaseDir(), rt.sessionMeta)
	}
	rt.mu.Lock()
	busyResponse := switchRequest(wt.Dir)
	rt.mu.Unlock()
	webtest.Status(t, busyResponse, http.StatusConflict, "busy switch")
	persisted, err = store.Get(context.Background(), sess.ID)
	if err != nil || !sameServePath(persisted.CWD, repo) || persisted.WorktreeDir != "" {
		t.Fatalf("binding changed after busy switch = %#v, %v", persisted, err)
	}
}

func TestProjectScopedWorktreesUseIndependentRepositoriesAndLegacyAlias(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	srv, store := newServeProjectTestServer(t)
	repoA := newGitRepoForBindingTest(t)
	repoB := newGitRepoForBindingTest(t)
	projectA := &session.Project{Name: "A", CanonicalDir: repoA}
	projectB := &session.Project{Name: "B", CanonicalDir: repoB}
	for _, project := range []*session.Project{projectA, projectB} {
		must.NoErr(t, store.CreateProject(context.Background(), project))
	}
	for _, test := range []struct {
		project *session.Project
		root    string
	}{{projectA, repoA}, {projectB, repoB}} {
		rr := webtest.Serve(srv.handleProjectByID, httptest.NewRequest(http.MethodGet, "/v1/projects/"+test.project.ID+"/worktrees", nil))
		if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), filepath.Clean(test.root)) {
			t.Fatalf("project %s worktrees status=%d body=%s", test.project.Name, rr.Code, rr.Body.String())
		}
		if rr.Header().Get("Deprecation") != "" {
			t.Fatalf("new project route marked deprecated: %v", rr.Header())
		}
	}
	createdDirs := make(map[string]string)
	for _, project := range []*session.Project{projectA, projectB} {
		req := webtest.JSON(http.MethodPost, "/v1/projects/"+project.ID+"/worktrees", `{"name":"independent"}`)
		rr := webtest.Serve(srv.handleProjectByID, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("create project %s worktree status=%d body=%s", project.Name, rr.Code, rr.Body.String())
		}
		var payload struct {
			Worktree struct {
				Dir string `json:"dir"`
			} `json:"worktree"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil || payload.Worktree.Dir == "" {
			t.Fatalf("decode project %s worktree: %#v, %v", project.Name, payload, err)
		}
		createdDirs[project.ID] = payload.Worktree.Dir
	}
	listA := webtest.Serve(srv.handleProjectByID, httptest.NewRequest(http.MethodGet, "/v1/projects/"+projectA.ID+"/worktrees", nil))
	if !strings.Contains(listA.Body.String(), createdDirs[projectA.ID]) || strings.Contains(listA.Body.String(), createdDirs[projectB.ID]) {
		t.Fatalf("project A list crossed repository boundary: %s", listA.Body.String())
	}
	crossDiff := webtest.Serve(srv.handleProjectByID, httptest.NewRequest(http.MethodGet, "/v1/projects/"+projectA.ID+"/worktrees/diff?dir="+url.QueryEscape(createdDirs[projectB.ID]), nil))
	webtest.Status(t, crossDiff, http.StatusBadRequest, "cross-project diff")
	for _, mutation := range []struct {
		method, path, body string
	}{
		{http.MethodPost, "/v1/projects/" + projectA.ID + "/worktrees/merge", `{"dir":` + mustJSONQuote(createdDirs[projectB.ID]) + `}`},
		{http.MethodPost, "/v1/projects/" + projectA.ID + "/worktrees/assisted-merge", `{"dir":` + mustJSONQuote(createdDirs[projectB.ID]) + `}`},
		{http.MethodPost, "/v1/projects/" + projectA.ID + "/worktrees/promote", `{"dir":` + mustJSONQuote(createdDirs[projectB.ID]) + `,"branch":"cross-project"}`},
		{http.MethodDelete, "/v1/projects/" + projectA.ID + "/worktrees?dir=" + url.QueryEscape(createdDirs[projectB.ID]), ""},
	} {
		req := httptest.NewRequest(mutation.method, mutation.path, strings.NewReader(mutation.body))
		if mutation.body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rr := webtest.Serve(srv.handleProjectByID, req)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("cross-project %s status=%d body=%s", mutation.path, rr.Code, rr.Body.String())
		}
	}
	archiveB := true
	must.NoErr(t, must.ErrOf(store.UpdateProject(context.Background(), projectB.ID, session.ProjectUpdate{Archived: &archiveB})))
	mergeReq := webtest.JSON(http.MethodPost, "/v1/projects/"+projectB.ID+"/worktrees/merge", `{"dir":`+mustJSONQuote(createdDirs[projectB.ID])+`}`)
	merge := webtest.Serve(srv.handleProjectByID, mergeReq)
	webtest.Status(t, merge, http.StatusOK, "archived project B merge")
	srv.worktreeRootFn = worktreeRootForTest(repoA)
	legacy := webtest.Serve(srv.handleWorktrees, httptest.NewRequest(http.MethodGet, "/v1/worktrees", nil))
	if legacy.Code != http.StatusOK || legacy.Header().Get("Deprecation") != "true" || !strings.Contains(legacy.Body.String(), filepath.Clean(repoA)) {
		t.Fatalf("legacy worktrees status=%d headers=%v body=%s", legacy.Code, legacy.Header(), legacy.Body.String())
	}
}

func TestBootstrapMatchingRulesAreConservative(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	gitRoot := newGitRepoForBindingTest(t)
	gitSub := filepath.Join(gitRoot, "nested")
	must.NoErr(t, os.MkdirAll(gitSub, 0o755))
	otherGit := newGitRepoForBindingTest(t)
	managed, err := worktree.Create(context.Background(), gitRoot, worktree.CreateOptions{Name: "bootstrap-match"})
	must.NoErr(t, err)
	gitProject := resolvedProjectPath{CanonicalDir: gitRoot, Git: true}
	for _, tc := range []struct {
		name string
		sess session.Session
		want bool
	}{
		{"git root", session.Session{CWD: gitRoot}, true},
		{"git subdirectory", session.Session{CWD: gitSub}, true},
		{"managed worktree", session.Session{CWD: managed.Dir, WorktreeDir: managed.Dir}, true},
		{"inconsistent worktree and cwd", session.Session{CWD: otherGit, WorktreeDir: managed.Dir}, false},
		{"missing managed-looking worktree", session.Session{CWD: filepath.Join(filepath.Dir(managed.Dir), "missing"), WorktreeDir: filepath.Join(filepath.Dir(managed.Dir), "missing")}, false},
		{"different repository", session.Session{CWD: otherGit}, false},
		{"empty", session.Session{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sessionMatchesProjectBinding(tc.sess, gitProject); got != tc.want {
				t.Fatalf("match = %v, want %v", got, tc.want)
			}
		})
	}
	nonGit := t.TempDir()
	nonGitProject := resolvedProjectPath{CanonicalDir: nonGit}
	if !sessionMatchesProjectBinding(session.Session{CWD: nonGit}, nonGitProject) {
		t.Fatal("exact non-Git root did not match")
	}
	nonGitSub := filepath.Join(nonGit, "nested")
	must.NoErr(t, os.MkdirAll(nonGitSub, 0o755))
	if sessionMatchesProjectBinding(session.Session{CWD: nonGitSub}, nonGitProject) {
		t.Fatal("non-Git subdirectory matched an exact-root project")
	}
	if sessionMatchesProjectBinding(session.Session{CWD: nonGit, WorktreeDir: t.TempDir()}, nonGitProject) {
		t.Fatal("non-Git project accepted a worktree snapshot")
	}
}

func TestInitializeServeProjectsBootstrapsAndBackfillsOnlyOnce(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	ctx := context.Background()
	srv, store := newServeProjectTestServer(t)
	_ = srv
	gitRoot := newGitRepoForBindingTest(t)
	gitSub := filepath.Join(gitRoot, "nested")
	must.NoErr(t, os.MkdirAll(gitSub, 0o755))
	managed, err := worktree.Create(ctx, gitRoot, worktree.CreateOptions{Name: "bootstrap-e2e"})
	must.NoErr(t, err)
	other := t.TempDir()
	createHistorical := func(id, cwd, worktreeDir string) {
		now := time.Now()
		must.NoErr(t, store.Create(ctx, &session.Session{ID: id, Provider: "mock", Model: "mock", CWD: cwd, WorktreeDir: worktreeDir, CreatedAt: now, UpdatedAt: now, Status: session.StatusComplete}))
	}
	createHistorical("bootstrap-root", gitRoot, "")
	createHistorical("bootstrap-subdir", gitSub, "")
	createHistorical("bootstrap-managed", managed.Dir, managed.Dir)
	createHistorical("bootstrap-ambiguous", other, "")

	var warnings bytes.Buffer
	enabled, bootstrapID, err := initializeServeProjects(ctx, store, gitSub, true, false, &warnings)
	if err != nil || !enabled || bootstrapID == "" {
		t.Fatalf("initialize projects = enabled %v id %q err %v", enabled, bootstrapID, err)
	}
	for _, id := range []string{"bootstrap-root", "bootstrap-subdir", "bootstrap-managed"} {
		persisted, err := store.Get(ctx, id)
		if err != nil || persisted.ProjectID != bootstrapID {
			t.Fatalf("%s backfill = %#v, %v", id, persisted, err)
		}
	}
	ambiguous, err := store.Get(ctx, "bootstrap-ambiguous")
	if err != nil || ambiguous.ProjectID != "" {
		t.Fatalf("ambiguous backfill = %#v, %v", ambiguous, err)
	}

	createHistorical("bootstrap-late", gitRoot, "")
	enabled, repeatedID, err := initializeServeProjects(ctx, store, gitRoot, true, false, &warnings)
	if err != nil || !enabled || repeatedID != bootstrapID {
		t.Fatalf("repeated initialize = enabled %v id %q err %v", enabled, repeatedID, err)
	}
	late, err := store.Get(ctx, "bootstrap-late")
	if err != nil || late.ProjectID != "" {
		t.Fatalf("repeated startup reran one-time backfill: %#v, %v", late, err)
	}

	_, nonGitStore := newServeProjectTestServer(t)
	nonGitRoot := t.TempDir()
	nonGitSub := filepath.Join(nonGitRoot, "nested")
	must.NoErr(t, os.Mkdir(nonGitSub, 0o755))
	now := time.Now()
	for _, historical := range []*session.Session{
		{ID: "non-git-exact", Provider: "mock", Model: "mock", CWD: nonGitRoot, CreatedAt: now, UpdatedAt: now, Status: session.StatusComplete},
		{ID: "non-git-subdir", Provider: "mock", Model: "mock", CWD: nonGitSub, CreatedAt: now, UpdatedAt: now, Status: session.StatusComplete},
	} {
		must.NoErr(t, nonGitStore.Create(ctx, historical))
	}
	_, nonGitID, err := initializeServeProjects(ctx, nonGitStore, nonGitRoot, true, false, &warnings)
	must.NoErr(t, err)
	exact, _ := nonGitStore.Get(ctx, "non-git-exact")
	subdir, _ := nonGitStore.Get(ctx, "non-git-subdir")
	if exact.ProjectID != nonGitID || subdir.ProjectID != "" {
		t.Fatalf("non-Git backfill exact=%#v subdir=%#v", exact, subdir)
	}
}

func TestInitializeProjectsRootAndReadOnlyFallbackPolicy(t *testing.T) {
	root := filepath.VolumeName(t.TempDir()) + string(filepath.Separator)
	var warnings bytes.Buffer
	enabled, _, err := initializeServeProjects(context.Background(), nil, root, true, false, &warnings)
	if err != nil || enabled || !strings.Contains(warnings.String(), "auto-disabled") {
		t.Fatalf("default fallback enabled=%v err=%v warning=%q", enabled, err, warnings.String())
	}
	if _, _, err := initializeServeProjects(context.Background(), nil, root, true, true, &warnings); err == nil {
		t.Fatal("strict projects unexpectedly accepted unavailable store")
	}
	_, store := newServeProjectTestServer(t)
	warnings.Reset()
	if enabled, _, err := initializeServeProjects(context.Background(), store, root, true, false, &warnings); err != nil || enabled || !strings.Contains(warnings.String(), "filesystem root") {
		t.Fatalf("root fallback enabled=%v err=%v warning=%q", enabled, err, warnings.String())
	}
	if _, _, err := initializeServeProjects(context.Background(), store, root, true, true, &warnings); err == nil || !strings.Contains(err.Error(), "filesystem root") {
		t.Fatalf("strict root startup error = %v", err)
	}
}

// Pre-admission UI failures must be HTTP rejections: without admission headers,
// a synthetic 200 failure stream looks like an unknown send to the browser.
func TestUIResponseInputBindingConflictRejectsSend(t *testing.T) {
	srv, store := newServeProjectTestServer(t)
	ctx := context.Background()
	sess := &session.Session{ID: "binding-conflict", Provider: "mock", ProviderKey: "mock", Model: "mock", CWD: t.TempDir()}
	must.NoErr(t, store.Create(ctx, sess))
	ticket, err := ProcessSessionInputs().Acquire(ctx, store, sess.ID, InputBinding("", t.TempDir()))
	must.NoErr(t, err)
	ticket.Finish(SessionInputSelection{Prompt: "original"})
	t.Cleanup(func() {
		ProcessSessionInputs().Invalidate(store, sess.ID)
		if srv.responseRuns != nil {
			srv.responseRuns.Close()
		}
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	req.Header.Set("X-Term-LLM-UI-Version", "test")
	rec := httptest.NewRecorder()
	srv.handleResolvedResponses(rec, req, ctx, resolvedResponsesRequest{
		firstParty: true, sessionID: sess.ID,
		req:           responsesCreateRequest{Stream: true, ClientMessageID: "unsent"},
		inputMessages: []core.Message{core.UserText("follow-up")},
	})
	webtest.Status(t, rec, http.StatusConflict)
	if !strings.Contains(rec.Body.String(), "session input binding changed") || !strings.Contains(rec.Body.String(), "conflict_error") {
		t.Fatalf("missing actionable binding error: %s", rec.Body.String())
	}
	rows, err := store.GetMessages(ctx, sess.ID, 0, 0)
	if err != nil || len(rows) != 0 {
		t.Fatalf("rejected send was committed: %v, %v", rows, err)
	}
}

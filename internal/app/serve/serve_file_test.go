package serve

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/session"
)

func newSessionFileTestStore(t *testing.T) (session.Store, string, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: dbPath})
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	workspace := t.TempDir()
	now := time.Now()
	sess := &session.Session{
		ID:        "sess-file-1",
		CWD:       workspace,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := store.Create(context.Background(), sess); err != nil {
		t.Fatalf("Create session: %v", err)
	}
	return store, workspace, sess.ID
}

func requestSessionFile(srv *serveServer, method, sessionID, targetPath string) *httptest.ResponseRecorder {
	u := "/v1/sessions/" + sessionID + "/file"
	if targetPath != "" {
		u += "?path=" + url.QueryEscape(targetPath)
	}
	req := httptest.NewRequest(method, u, nil)
	rr := httptest.NewRecorder()
	srv.handleSessionByID(rr, req)
	return rr
}

func TestSessionFileReadTextMarkdownDirectoryAndBinary(t *testing.T) {
	store, workspace, sessionID := newSessionFileTestStore(t)
	srv := &serveServer{store: store}

	subDir := filepath.Join(workspace, "docs")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	goFile := filepath.Join(workspace, "main.go")
	if err := os.WriteFile(goFile, []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mdFile := filepath.Join(subDir, "notes.md")
	if err := os.WriteFile(mdFile, []byte("# Notes\n\nHello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	binFile := filepath.Join(workspace, "image.png")
	if err := os.WriteFile(binFile, []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x01}, 0o644); err != nil {
		t.Fatal(err)
	}

	// Text file by absolute path
	rr := requestSessionFile(srv, http.MethodGet, sessionID, goFile)
	if rr.Code != http.StatusOK {
		t.Fatalf("go file status=%d body=%s", rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get("Cache-Control"); got != "private, no-store" {
		t.Fatalf("Cache-Control = %q, want private, no-store", got)
	}
	if got := rr.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}
	var resp sessionFileResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Kind != "text" || resp.Language != "go" || resp.Markdown || resp.DisplayPath != "main.go" || resp.LineCount != 3 || !strings.Contains(resp.Content, "func main()") {
		t.Fatalf("unexpected go response: %+v", resp)
	}

	// Markdown file by relative path
	rr = requestSessionFile(srv, http.MethodGet, sessionID, "docs/notes.md")
	if rr.Code != http.StatusOK {
		t.Fatalf("md file status=%d body=%s", rr.Code, rr.Body.String())
	}
	resp = sessionFileResponse{}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Kind != "text" || !resp.Markdown || resp.DisplayPath != "docs/notes.md" || resp.ParentPath == "" {
		t.Fatalf("unexpected md response: %+v", resp)
	}

	// Binary file
	rr = requestSessionFile(srv, http.MethodGet, sessionID, binFile)
	if rr.Code != http.StatusOK {
		t.Fatalf("binary file status=%d body=%s", rr.Code, rr.Body.String())
	}
	resp = sessionFileResponse{}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Kind != "binary" || resp.Content != "" || resp.Size != 10 {
		t.Fatalf("unexpected binary response: %+v", resp)
	}

	// Directory listing (dirs first, then files)
	rr = requestSessionFile(srv, http.MethodGet, sessionID, workspace)
	if rr.Code != http.StatusOK {
		t.Fatalf("dir status=%d body=%s", rr.Code, rr.Body.String())
	}
	resp = sessionFileResponse{}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Kind != "directory" || resp.DisplayPath != "." || resp.ParentPath != "" {
		t.Fatalf("unexpected dir response: %+v", resp)
	}
	if len(resp.Entries) != 3 || !resp.Entries[0].IsDir || resp.Entries[0].Name != "docs" || resp.Entries[1].Name != "image.png" || resp.Entries[2].Name != "main.go" {
		t.Fatalf("unexpected dir entries: %+v", resp.Entries)
	}
}

func TestSessionFileEnforcesWorkspaceBoundaryAndSymlinks(t *testing.T) {
	store, workspace, sessionID := newSessionFileTestStore(t)
	srv := &serveServer{store: store}

	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	symlink := filepath.Join(workspace, "escape.txt")
	if err := os.Symlink(outsideFile, symlink); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		path   string
		status int
		code   string
	}{
		{"outside existing", outsideFile, http.StatusForbidden, "outside_workspace"},
		{"outside missing (no oracle)", filepath.Join(outsideDir, "missing.txt"), http.StatusForbidden, "outside_workspace"},
		{"dotdot traversal", filepath.Join(workspace, "..", filepath.Base(outsideDir), "secret.txt"), http.StatusForbidden, "outside_workspace"},
		{"symlink escape", symlink, http.StatusForbidden, "outside_workspace"},
		{"missing inside workspace", filepath.Join(workspace, "does-not-exist.go"), http.StatusNotFound, "file_not_found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr := requestSessionFile(srv, http.MethodGet, sessionID, tc.path)
			if rr.Code != tc.status {
				t.Fatalf("status = %d, want %d; body=%s", rr.Code, tc.status, rr.Body.String())
			}
			if !strings.Contains(rr.Body.String(), tc.code) {
				t.Fatalf("body = %s, want code %q", rr.Body.String(), tc.code)
			}
		})
	}

	// Directory listing must skip escaping symlinks.
	rr := requestSessionFile(srv, http.MethodGet, sessionID, workspace)
	if rr.Code != http.StatusOK {
		t.Fatalf("dir status=%d body=%s", rr.Code, rr.Body.String())
	}
	var resp sessionFileResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	for _, entry := range resp.Entries {
		if entry.Name == "escape.txt" {
			t.Fatalf("escaping symlink leaked into directory listing: %+v", entry)
		}
	}
}

func TestSessionFileHonorsWorkspaceGrants(t *testing.T) {
	store, _, sessionID := newSessionFileTestStore(t)
	srv := &serveServer{store: store}

	extraRepo := t.TempDir()
	extraFile := filepath.Join(extraRepo, "README.md")
	if err := os.WriteFile(extraFile, []byte("# Reference\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Rejected before grant
	if rr := requestSessionFile(srv, http.MethodGet, sessionID, extraFile); rr.Code != http.StatusForbidden {
		t.Fatalf("before grant status = %d, want 403", rr.Code)
	}

	grantStore, ok := session.AsWorkspaceGrantStore(store)
	if !ok {
		t.Fatal("expected SQLiteStore to support WorkspaceGrantStore")
	}
	if err := grantStore.SaveWorkspaceGrant(context.Background(), sessionID, session.WorkspaceGrant{
		ID:         "grant-ref",
		Path:       extraRepo,
		Access:     session.WorkspaceAccessRead,
		Provenance: "user_approved",
		Rationale:  "reference repo",
	}); err != nil {
		t.Fatalf("SaveWorkspaceGrant: %v", err)
	}

	rr := requestSessionFile(srv, http.MethodGet, sessionID, extraFile)
	if rr.Code != http.StatusOK {
		t.Fatalf("after grant status = %d, body=%s", rr.Code, rr.Body.String())
	}
	var resp sessionFileResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.DisplayPath != "README.md" || resp.Content != "# Reference\n" {
		t.Fatalf("unexpected granted response: %+v", resp)
	}
}

func TestSessionFileTruncationAndValidation(t *testing.T) {
	store, workspace, sessionID := newSessionFileTestStore(t)
	srv := &serveServer{store: store}

	// Build a file that crosses the 512 KiB boundary in the middle of a 4-byte UTF-8 rune.
	large := strings.Repeat("a", sessionFileMaxBytes-1) + "🎉tail"
	largeFile := filepath.Join(workspace, "large.txt")
	if err := os.WriteFile(largeFile, []byte(large), 0o644); err != nil {
		t.Fatal(err)
	}

	rr := requestSessionFile(srv, http.MethodGet, sessionID, largeFile)
	if rr.Code != http.StatusOK {
		t.Fatalf("large file status=%d body=%s", rr.Code, rr.Body.String())
	}
	var resp sessionFileResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Kind != "text" || !resp.Truncated || len(resp.Content) != sessionFileMaxBytes-1 {
		t.Fatalf("unexpected truncated response: kind=%q truncated=%v len=%d", resp.Kind, resp.Truncated, len(resp.Content))
	}

	if rr := requestSessionFile(srv, http.MethodPost, sessionID, largeFile); rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status=%d, want 405", rr.Code)
	}
	if rr := requestSessionFile(srv, http.MethodGet, sessionID, ""); rr.Code != http.StatusBadRequest {
		t.Fatalf("empty path status=%d, want 400", rr.Code)
	}
	if rr := requestSessionFile(srv, http.MethodGet, "missing-session", largeFile); rr.Code != http.StatusNotFound {
		t.Fatalf("missing session status=%d, want 404", rr.Code)
	}
}

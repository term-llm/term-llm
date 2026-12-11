package serve

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/term-llm/term-llm/internal/app/serve/filechanges"
	"github.com/term-llm/term-llm/internal/app/serve/wire"
	"github.com/term-llm/term-llm/internal/filetrack"
	"github.com/term-llm/term-llm/internal/session"
)

const (
	sessionFileMaxBytes   = 512 * 1024
	sessionFileMaxEntries = 200
)

type sessionFileEntry struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	IsDir bool   `json:"is_dir"`
	Size  int64  `json:"size,omitempty"`
}

type sessionFileResponse struct {
	Kind        string             `json:"kind"`
	Name        string             `json:"name"`
	Path        string             `json:"path"`
	DisplayPath string             `json:"display_path"`
	ParentPath  string             `json:"parent_path,omitempty"`
	Language    string             `json:"language,omitempty"`
	Markdown    bool               `json:"markdown,omitempty"`
	Size        int64              `json:"size,omitempty"`
	LineCount   int                `json:"line_count,omitempty"`
	Truncated   bool               `json:"truncated,omitempty"`
	MimeType    string             `json:"mime_type,omitempty"`
	Content     string             `json:"content,omitempty"`
	Entries     []sessionFileEntry `json:"entries,omitempty"`
}

// handleSessionFile serves GET /v1/sessions/{id}/file?path=... for read-only
// inspection of files and directories inside the session's authorized workspaces.
func (s *serveServer) handleSessionFile(w http.ResponseWriter, r *http.Request, sessionID string) {
	reqPath := strings.TrimSpace(r.URL.Query().Get("path"))
	if reqPath == "" || strings.ContainsRune(reqPath, 0) {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "path query parameter is required")
		return
	}

	roots, exists := s.sessionReadableRoots(r.Context(), sessionID)
	if !exists {
		writeOpenAIError(w, http.StatusNotFound, "invalid_request_error", "session not found")
		return
	}
	if len(roots) == 0 {
		writeSessionFileError(w, http.StatusForbidden, "outside_workspace", "session has no readable workspace")
		return
	}

	target := reqPath
	if !filepath.IsAbs(target) {
		target = filepath.Join(roots[0], target)
	}
	target = filepath.Clean(target)

	resolved, err := canonicalizeServeExistingPath(target)
	if err != nil {
		if os.IsNotExist(err) {
			if _, ok := matchSessionRootForMissingPath(target, roots); ok {
				writeSessionFileError(w, http.StatusNotFound, "file_not_found", "file not found in workspace")
				return
			}
			writeSessionFileError(w, http.StatusForbidden, "outside_workspace", "file is outside this session's workspace")
			return
		}
		writeSessionFileError(w, http.StatusForbidden, "outside_workspace", "file is not accessible in this session's workspace")
		return
	}

	matchedRoot, ok := matchSessionRoot(resolved, roots)
	if !ok {
		writeSessionFileError(w, http.StatusForbidden, "outside_workspace", "file is outside this session's workspace")
		return
	}

	info, err := os.Stat(resolved)
	if err != nil {
		if os.IsNotExist(err) {
			writeSessionFileError(w, http.StatusNotFound, "file_not_found", "file not found in workspace")
			return
		}
		writeOpenAIError(w, http.StatusInternalServerError, "server_error", "failed to inspect file")
		return
	}

	resp, status, code, msg := buildSessionFileResponse(resolved, matchedRoot, info)
	if status != http.StatusOK {
		writeSessionFileError(w, status, code, msg)
		return
	}
	writeSessionFileJSON(w, resp)
}

func (s *serveServer) sessionReadableRoots(ctx context.Context, sessionID string) ([]string, bool) {
	candidates, persisted, exists := s.sessionWorkspaceCandidates(ctx, sessionID)
	if !exists {
		return nil, false
	}
	if len(compactNonEmpty(candidates)) == 0 && (persisted == nil || strings.TrimSpace(persisted.ProjectID) == "") {
		if startup := strings.TrimSpace(s.startupDir); startup != "" {
			candidates = append(candidates, startup)
		}
	}
	return canonicalizeUniqueDirs(candidates), true
}

func (s *serveServer) sessionWorkspaceCandidates(ctx context.Context, sessionID string) ([]string, *session.Session, bool) {
	if s.store == nil {
		return nil, nil, true
	}
	sess, err := s.store.Get(ctx, sessionID)
	if err != nil || sess == nil {
		return nil, nil, false
	}
	var candidates []string
	if strings.TrimSpace(sess.ProjectID) != "" {
		if binding, bindErr := s.resolvePersistedProjectWorkspace(ctx, *sess); bindErr == nil {
			candidates = append(candidates, binding.RuntimeDir, binding.WorktreeDir, binding.RepoRoot, binding.RootDir)
		}
	} else {
		candidates = append(candidates, sess.WorktreeDir, sess.CWD)
	}
	if grantStore, ok := session.AsWorkspaceGrantStore(s.store); ok {
		if grants, grantErr := grantStore.ListWorkspaceGrants(ctx, sessionID); grantErr == nil {
			for _, grant := range grants {
				if grant.Access == session.WorkspaceAccessRead || grant.Access == session.WorkspaceAccessWrite {
					candidates = append(candidates, grant.Path)
				}
			}
		}
	}
	return candidates, sess, true
}

func canonicalizeUniqueDirs(candidates []string) []string {
	roots := make([]string, 0, len(candidates))
	seen := make(map[string]struct{}, len(candidates))
	for _, raw := range candidates {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		canonical, err := canonicalizeServeExistingPath(raw)
		if err != nil {
			continue
		}
		if _, dup := seen[canonical]; dup {
			continue
		}
		seen[canonical] = struct{}{}
		roots = append(roots, canonical)
	}
	return roots
}

func compactNonEmpty(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func matchSessionRoot(resolved string, roots []string) (string, bool) {
	best := ""
	for _, root := range roots {
		if pathWithinDir(resolved, root) && len(root) > len(best) {
			best = root
		}
	}
	return best, best != ""
}

// matchSessionRootForMissingPath resolves the deepest existing ancestor of target
// to prevent symlink escape while determining whether a missing path sits inside
// an allowed workspace root (avoiding an existence oracle outside the workspace).
func matchSessionRootForMissingPath(target string, roots []string) (string, bool) {
	cur := filepath.Clean(target)
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		resolvedParent, err := canonicalizeServeExistingPath(parent)
		if err == nil {
			rel, relErr := filepath.Rel(parent, target)
			if relErr != nil {
				return "", false
			}
			candidate := filepath.Clean(filepath.Join(resolvedParent, rel))
			return matchSessionRoot(candidate, roots)
		}
		if !os.IsNotExist(err) {
			return "", false
		}
		cur = parent
	}
}

func buildSessionFileResponse(resolved, root string, info os.FileInfo) (sessionFileResponse, int, string, string) {
	displayPath := "."
	if rel, err := filepath.Rel(root, resolved); err == nil && rel != "" {
		displayPath = filepath.ToSlash(rel)
	}
	parentPath := ""
	if resolved != root {
		parent := filepath.Dir(resolved)
		if pathWithinDir(parent, root) {
			parentPath = parent
		}
	}
	base := sessionFileResponse{
		Name:        filepath.Base(resolved),
		Path:        resolved,
		DisplayPath: displayPath,
		ParentPath:  parentPath,
	}

	if info.IsDir() {
		return buildSessionDirResponse(base, resolved, root)
	}
	if !info.Mode().IsRegular() {
		return sessionFileResponse{}, http.StatusBadRequest, "unsupported_file_type", "special files cannot be previewed"
	}
	return buildSessionTextResponse(base, resolved, info)
}

func buildSessionDirResponse(base sessionFileResponse, resolved, root string) (sessionFileResponse, int, string, string) {
	dirEntries, err := os.ReadDir(resolved)
	if err != nil {
		return sessionFileResponse{}, http.StatusInternalServerError, "server_error", "failed to read directory"
	}
	entries := make([]sessionFileEntry, 0, len(dirEntries))
	for _, entry := range dirEntries {
		entryPath := filepath.Join(resolved, entry.Name())
		// Skip entries whose symlink target escapes the matched workspace root.
		if entry.Type()&os.ModeSymlink != 0 {
			target, symErr := canonicalizeServeExistingPath(entryPath)
			if symErr != nil || !pathWithinDir(target, root) {
				continue
			}
		}
		info, infoErr := entry.Info()
		isDir := entry.IsDir()
		var size int64
		if infoErr == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				if stat, statErr := os.Stat(entryPath); statErr == nil {
					isDir = stat.IsDir()
					size = stat.Size()
				}
			} else if !isDir {
				size = info.Size()
			}
		}
		entries = append(entries, sessionFileEntry{
			Name:  entry.Name(),
			Path:  entryPath,
			IsDir: isDir,
			Size:  size,
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
	truncated := false
	if len(entries) > sessionFileMaxEntries {
		entries = entries[:sessionFileMaxEntries]
		truncated = true
	}
	base.Kind = "directory"
	base.Truncated = truncated
	base.Entries = entries
	return base, http.StatusOK, "", ""
}

func buildSessionTextResponse(base sessionFileResponse, resolved string, info os.FileInfo) (sessionFileResponse, int, string, string) {
	f, err := os.Open(resolved)
	if err != nil {
		return sessionFileResponse{}, http.StatusInternalServerError, "server_error", "failed to open file"
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, sessionFileMaxBytes+1))
	if err != nil {
		return sessionFileResponse{}, http.StatusInternalServerError, "server_error", "failed to read file"
	}
	truncated := false
	if len(data) > sessionFileMaxBytes {
		truncated = true
		data = trimIncompleteUTF8Tail(data[:sessionFileMaxBytes])
	}
	base.Size = info.Size()
	base.Truncated = truncated
	if !filetrack.IsRenderableText(data) {
		base.Kind = "binary"
		base.MimeType = http.DetectContentType(data)
		return base, http.StatusOK, "", ""
	}
	ext := strings.ToLower(filepath.Ext(resolved))
	base.Kind = "text"
	base.Language = filechanges.LanguageForPath(resolved)
	base.Markdown = ext == ".md" || ext == ".markdown"
	base.Content = string(data)
	base.LineCount = filetrack.LineCount(data)
	return base, http.StatusOK, "", ""
}

func trimIncompleteUTF8Tail(data []byte) []byte {
	// At most 3 trailing bytes can belong to a truncated multi-byte UTF-8 sequence.
	for cut := 0; cut < 4 && len(data) > 0; cut++ {
		if utf8.Valid(data) {
			return data
		}
		data = data[:len(data)-1]
	}
	return data
}

func writeSessionFileJSON(w http.ResponseWriter, payload sessionFileResponse) {
	body, err := json.Marshal(payload)
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "server_error", "failed to encode file response")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	wire.AddVary(w.Header(), "Authorization")
	wire.AddVary(w.Header(), "Cookie")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func writeSessionFileError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	wire.AddVary(w.Header(), "Authorization")
	wire.AddVary(w.Header(), "Cookie")
	writeProjectError(w, status, code, message)
}

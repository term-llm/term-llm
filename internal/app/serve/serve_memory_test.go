package serve

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	appmemory "github.com/term-llm/term-llm/internal/app/memory"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/linkeddevices"
	memorydb "github.com/term-llm/term-llm/internal/memory"
)

const memoryTestRoute = "/chat/admin/memory"
const memoryTestToken = "fixture-owner-token"

func memoryWebFixture(t *testing.T) (*serveServer, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "native", "memory.db")
	t.Setenv("TERM_LLM_MEMORY_DB", path)
	return &serveServer{
		cfg: serveServerConfig{ui: true, basePath: "/chat", requireAuth: true, token: memoryTestToken},
		cfgRef: &config.Config{Memory: config.MemoryConfig{
			ExcludePaths: []string{"fragments/02-private/**"},
			Secrets:      config.MemorySecretsConfig{Patterns: []string{`fixture-private-[0-9]+`}},
		}},
	}, path
}

func memoryWebRequest(t *testing.T, handler http.Handler, body string, status int) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, memoryTestRoute, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+memoryTestToken)
	return assertMemoryResponse(t, handler, r, status)
}

func assertMemoryResponse(t *testing.T, handler http.Handler, r *http.Request, status int) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("memory %s returned %d, want %d: %s", r.Method, w.Code, status, w.Body)
	}
	if status != 401 && (status != 404 || strings.Contains(w.Body.String(), `"not_found"`)) {
		if w.Header().Get("Cache-Control") != "private, no-store" || w.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("memory headers = %v", w.Header())
		}
	}
	return w
}

func decodeMemoryResponse[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var body T
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode memory response %s: %v", w.Body, err)
	}
	return body
}

func TestWebMemoryInternalErrorsArePrivate(t *testing.T) {
	w := httptest.NewRecorder()
	writeWebMemoryError(w, fmt.Errorf("database failure at /private/example.db"))
	if w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), "private") || !strings.Contains(w.Body.String(), `"internal_error"`) {
		t.Fatalf("unexpected internal error response: %d %s", w.Code, w.Body)
	}
}

func TestWebMemoryOwnerPermissionAndValidation(t *testing.T) {
	srv, path := memoryWebFixture(t)
	owner := srv.httpHandler()
	for _, tc := range []struct {
		name, method, auth, contentType, body string
		status                                int
		linked                                bool
	}{
		{"unauthenticated", "POST", "", "application/json", `{"op":"list","agent":"ada"}`, 401, false},
		{"linked browse", "POST", memoryTestToken, "application/json", `{"op":"list","agent":"ada"}`, 403, true},
		{"linked write", "POST", memoryTestToken, "application/json", `{"op":"create","agent":"ada","path":"notes.md","content":"text"}`, 403, true},
		{"no GET", "GET", memoryTestToken, "", "", 405, false},
		{"no form post", "POST", memoryTestToken, "text/plain", `{"op":"list","agent":"ada"}`, 415, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, memoryTestRoute, strings.NewReader(tc.body))
			if tc.linked {
				r = linkeddevices.WithDevicePrincipal(r, policyTestPrincipal("fixture-device"))
			}
			if tc.auth != "" {
				r.Header.Set("Authorization", "Bearer "+tc.auth)
			}
			r.Header.Set("Content-Type", tc.contentType)
			assertMemoryResponse(t, owner, r, tc.status)
		})
	}
	srv.cfg.ui = false
	memoryWebRequest(t, srv.httpHandler(), `{"op":"list","agent":"ada"}`, 404)
	srv.cfg.ui = true
	for _, body := range []string{
		`null`, `{"op":"list","agent":"ada"} {}`, `{"op":"list","op":"create","agent":"ada"}`,
		`{"op":"list"}`, `{"op":"search","agent":"  ","query":"term"}`,
		`{"op":"list","agent":"../ada"}`, `{"op":"list","agent":"ada","limit":101}`,
		`{"op":"list","agent":"ada","prefix":"fragments/../"}`,
		`{"op":"list","agent":"ada","cursor":"other.md","prefix":"fragments/"}`,
		`{"op":"read","agent":"ada","path":"fragments//a.md"}`,
		`{"op":"read","agent":"ada","path":"C:\\a.md"}`,
		`{"op":"read","agent":"ada","path":"fragments/a\u0000.md"}`,
		`{"op":"create","agent":"ada","path":"notes.md","content":" \n "}`,
		`{"op":"create","agent":"ada","path":"notes.md","content":"fixture-private-123"}`,
		`{"op":"update","agent":"ada","path":"notes.md","content":"no revision"}`,
		`{"op":"delete","agent":"ada","path":"notes.md"}`,
		`{"op":"delete","agent":"ada","path":"notes.md","ifMatch":"r","force":true}`,
		`{"op":"delete","agent":"ada","paths":["notes.md"],"ifMatch":"r"}`,
		`{"op":"delete","agent":"ada","path":"notes.md","ifMatch":"r","content":"text"}`,
	} {
		w := memoryWebRequest(t, owner, body, 400)
		if strings.Contains(w.Body.String(), "fixture-private-123") {
			t.Fatal("request error leaked a rejected value")
		}
	}
	memoryWebRequest(t, owner, `{"op":"create","agent":"ada","path":"notes.md","content":"`+strings.Repeat("é", 4097)+`"}`, 400)
	memoryWebRequest(t, owner, `{"op":"create","agent":"ada","path":"notes.md","content":"`+strings.Repeat("x", maxWebMemoryRequest)+`"}`, 413)
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("rejected request created storage: %v", err)
	}
}

func TestWebMemoryNativePathAndWireWrites(t *testing.T) {
	srv, path := memoryWebFixture(t)
	srv.memoryPaths.DefaultDBPath = filepath.Join(t.TempDir(), "default", "memory.db")
	srv.memoryPaths.DBPath = srv.memoryPaths.DefaultDBPath
	handler := srv.httpHandler()
	list := `{"op":"list","agent":"ada"}`
	note := `"agent":"ada","path":"notes.md"`
	for _, body := range []string{list, `{"op":"search","agent":"ada","query":"notes"}`, `{"op":"read",` + note + `}`, `{"op":"delete",` + note + `,"ifMatch":"missing"}`} {
		w := memoryWebRequest(t, handler, body, 503)
		if !strings.Contains(w.Body.String(), `"type":"unavailable"`) || strings.Contains(w.Body.String(), path) {
			t.Fatalf("unavailable error: %s", w.Body)
		}
	}
	memoryWebRequest(t, handler, `{"op":"create","agent":"ada","path":"fragments/02-private/note.md","content":"text"}`, 403)
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("browsing or denied writes created the configured directory: %v", err)
	}

	original := "\t" + strings.Repeat("é", 4095) + "\n" // 8,192 UTF-8 bytes; preserve exact Markdown.
	create := fmt.Sprintf(`{"op":"create",%s,"content":%q}`, note, original)
	created := decodeMemoryResponse[appmemory.WebFragmentSaved](t, memoryWebRequest(t, handler, create, 200))
	if created.Path != "notes.md" || created.Revision == "" {
		t.Fatalf("create receipt: %+v", created)
	}
	memoryWebRequest(t, handler, create, 409)
	read := func() appmemory.WebFragmentRead {
		return decodeMemoryResponse[appmemory.WebFragmentRead](t, memoryWebRequest(t, handler, `{"op":"read",`+note+`}`, 200))
	}
	if got := read(); !got.Editable || got.Revision != created.Revision || got.Content != original || got.Size != 8192 || got.Source != "manual" || got.Sources == nil || len(got.Sources) != 0 {
		t.Fatalf("read result misrepresents the saved fragment: metadata=%+v editable=%v exact=%v", got.FragmentMetadata, got.Editable, got.Content == original)
	}
	update := func(content, ifMatch string, status int) *httptest.ResponseRecorder {
		t.Helper()
		return memoryWebRequest(t, handler, fmt.Sprintf(`{"op":"update",%s,"content":%q,"ifMatch":%q}`, note, content, ifMatch), status)
	}
	updated := decodeMemoryResponse[appmemory.WebFragmentSaved](t, update("new text", created.Revision, 200))
	update("do not clobber", created.Revision, 409)
	if got := read(); got.Revision != updated.Revision || got.Content != "new text" {
		t.Fatalf("update receipt differs from stored data: %+v", got)
	}
	deleteReq := `{"op":"delete",` + note + `,"ifMatch":%q}`
	memoryWebRequest(t, handler, fmt.Sprintf(deleteReq, created.Revision), 409)
	w := memoryWebRequest(t, handler, fmt.Sprintf(deleteReq, updated.Revision), 200)
	if strings.TrimSpace(w.Body.String()) != `{"path":"notes.md"}` {
		t.Fatalf("delete result: %s", w.Body)
	}
	memoryWebRequest(t, handler, `{"op":"read",`+note+`}`, 404)
	w = memoryWebRequest(t, handler, list, 200)
	if strings.TrimSpace(w.Body.String()) != `{"items":[]}` {
		t.Fatalf("empty compatible store: %s", w.Body)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("no configured memory.db: %v", err)
	}
	if _, err := os.Stat(srv.memoryPaths.DBPath); !os.IsNotExist(err) {
		t.Fatalf("unexpected default store: %v", err)
	}
}

func TestWebMemoryRechecksPolicyBeforeEditingExistingText(t *testing.T) {
	srv, _ := memoryWebFixture(t)
	handler := srv.httpHandler()
	const key = `"agent":"ada","path":"notes.md"`
	created := decodeMemoryResponse[appmemory.WebFragmentSaved](t, memoryWebRequest(t, handler,
		`{"op":"create",`+key+`,"content":"  fixture-anchored  "}`, 200))
	// The draft was opened with a legitimate revision under the old policy.
	srv.cfgRef.Memory.Secrets.Patterns = []string{`^fixture-anchored$`}
	memoryWebRequest(t, handler, fmt.Sprintf(`{"op":"update",%s,"ifMatch":%q,"content":"replacement"}`, key, created.Revision), 403)
	memoryWebRequest(t, handler, fmt.Sprintf(`{"op":"delete",%s,"ifMatch":%q}`, key, created.Revision), 403)
	w := memoryWebRequest(t, handler, `{"op":"read",`+key+`}`, 200)
	if strings.Contains(w.Body.String(), "fixture-anchored") || !strings.Contains(w.Body.String(), `"contentOmitted":true`) {
		t.Fatalf("read leaked a value detected after whitespace normalization: %s", w.Body)
	}
	w = memoryWebRequest(t, handler, `{"op":"search","agent":"ada","query":"fixture-anchored"}`, 200)
	if strings.TrimSpace(w.Body.String()) != `{"items":[]}` {
		t.Fatalf("search disclosed protected text: %s", w.Body)
	}
}

func TestWebMemoryBrowsePolicyAndProvenance(t *testing.T) {
	srv, envPath := memoryWebFixture(t)
	path := filepath.Join(t.TempDir(), "explicit.db")
	srv.memoryPaths = appmemory.Paths{DBPath: path, DefaultDBPath: envPath}
	store, err := memorydb.NewStore(memorydb.Config{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const agent, safe = "ada", "fragments/01-safe.md"
	const excluded, protected = "fragments/02-private/a.md", "fragments/03-protected.md"
	safeText := strings.Repeat("é", 70) + " targetword " + strings.Repeat("é", 350)
	for _, f := range []memorydb.Fragment{
		{Agent: agent, Path: safe, Content: safeText, Pinned: true},
		{Agent: agent, Path: excluded, Content: "targetword exclude-this"},
		{Agent: agent, Path: protected, Content: "targetword near safe text\n" + strings.Repeat("padding ", 512) + "fixture-private-548"},
		{Agent: agent, Path: "fragments/04-view-only.md", Content: strings.Repeat("é", 4097)},
		{Agent: agent, Path: "fragments/05-omitted.md", Content: strings.Repeat("targetword ", 7000) + "fixture-private-549"},
		{Agent: agent, Path: "fragments/06-bad-utf8.md", Content: "targetword bad UTF-8\xff"},
		{Agent: agent, Path: "fragments/fixture-private-456.md", Content: "targetword hidden name"},
		{Agent: "other", Path: safe, Content: "targetword another agent"},
	} {
		if err := store.CreateFragment(t.Context(), &f); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"123", "fixture-private-884"} {
		if err := store.AddFragmentSource(t.Context(), agent, protected, id, 0, 2); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 23 {
		if err := store.AddFragmentSource(t.Context(), agent, safe, fmt.Sprintf("chat-%d", i), i, i+2); err != nil {
			t.Fatal(err)
		}
	}
	before, err := store.GetFragment(t.Context(), agent, safe)
	if err != nil || before == nil {
		t.Fatalf("read seed: %+v %v", before, err)
	}

	handler := srv.httpHandler()
	pageWire := `{"op":"list","agent":"ada","prefix":"fragments/","limit":1%s}`
	page := decodeMemoryResponse[appmemory.WebFragmentList](t, memoryWebRequest(t, handler, fmt.Sprintf(pageWire, ""), 200))
	if len(page.Items) != 1 || page.NextCursor != safe || page.Items[0].Path != safe || !page.Items[0].Pinned || page.Items[0].Size != int64(len(safeText)) {
		t.Fatalf("metadata page: %+v", page)
	}
	page = decodeMemoryResponse[appmemory.WebFragmentList](t, memoryWebRequest(t, handler, fmt.Sprintf(pageWire, `,"cursor":`+fmt.Sprintf("%q", page.NextCursor)), 200))
	if len(page.Items) != 1 || page.Items[0].Path != protected {
		t.Fatalf("exclusion consumed a page or crossed an agent: %+v", page)
	}
	w := memoryWebRequest(t, handler, `{"op":"search","agent":"ada","query":"targetword"}`, 200)
	matches := decodeMemoryResponse[appmemory.WebFragmentSearch](t, w)
	if len(matches.Items) != 1 || matches.Items[0].Path != safe || !strings.Contains(matches.Items[0].Excerpt, "targetword") || len(matches.Items[0].Excerpt) > 512 || !utf8.ValidString(matches.Items[0].Excerpt) {
		t.Fatalf("bad search projection: %s", w.Body)
	}
	w = memoryWebRequest(t, handler, `{"op":"search","agent":"other","query":"targetword"}`, 200)
	matches = decodeMemoryResponse[appmemory.WebFragmentSearch](t, w)
	if len(matches.Items) != 1 || !strings.Contains(matches.Items[0].Excerpt, "another agent") {
		t.Fatalf("search crossed agent boundary: %s", w.Body)
	}
	memoryWebRequest(t, handler, `{"op":"search","agent":"ada","query":"\"NEAR(*)\""}`, 200)

	read := func(path string, status int) *httptest.ResponseRecorder {
		t.Helper()
		return memoryWebRequest(t, handler, fmt.Sprintf(`{"op":"read","agent":"ada","path":%q}`, path), status)
	}
	r := decodeMemoryResponse[appmemory.WebFragmentRead](t, read(safe, 200))
	if !r.Editable || !r.SourcesTruncated || len(r.Sources) != 20 || r.Sources[0].SessionID != "chat-22" || r.Sources[0].TurnStart != 22 || r.Sources[0].TurnEnd != 24 || r.Sources[19].SessionID != "chat-3" {
		t.Fatalf("source projection: %+v", r.Sources)
	}
	for _, path := range []string{excluded, "fragments/fixture-private-456.md"} {
		read(path, 404)
	}
	r = decodeMemoryResponse[appmemory.WebFragmentRead](t, read(protected, 200))
	if r.Editable || r.Revision != "" || !strings.Contains(r.Content, "[redacted]") || strings.Contains(r.Content, "fixture-private-") ||
		len(r.Sources) != 0 || !r.SourcesTruncated {
		t.Fatal("read disclosed protected text or made it editable")
	}
	for _, path := range []string{"fragments/04-view-only.md", "fragments/05-omitted.md", "fragments/06-bad-utf8.md"} {
		r := decodeMemoryResponse[appmemory.WebFragmentRead](t, read(path, 200))
		if r.Editable || r.Revision != "" || r.ContentOmitted != (path != "fragments/04-view-only.md") || (r.ContentOmitted && r.Content != "") {
			t.Fatalf("unsafe text surfaced in editor for %s", path)
		}
	}
	for _, path := range []string{excluded, protected, "fragments/04-view-only.md"} {
		memoryWebRequest(t, handler, fmt.Sprintf(`{"op":"update","agent":"ada","path":%q,"ifMatch":"guess","content":"safe"}`, path), 403)
		memoryWebRequest(t, handler, fmt.Sprintf(`{"op":"delete","agent":"ada","path":%q,"ifMatch":"guess"}`, path), 403)
	}
	after, err := store.GetFragment(t.Context(), agent, safe)
	if err != nil || after == nil || after.AccessedAt != nil || after.AccessCount != 0 || !after.UpdatedAt.Equal(before.UpdatedAt) || after.Content != before.Content {
		t.Fatalf("browsing mutated memory: %+v, %v", after, err)
	}
	if _, err := os.Stat(envPath); !os.IsNotExist(err) {
		t.Fatalf("explicit override was ignored or wrote to both stores: %v", err)
	}
}

package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/extensions"
	"github.com/term-llm/term-llm/internal/session"
)

func TestExtensionDatabaseLifecycle(t *testing.T) {
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	e := extensionFixture(t)
	defer e.closeDatabases()
	root := e.manager.Status().Directory
	write := func(name, body string) {
		t.Helper()
		p := filepath.Join(root, "dracula", name)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("extension.yaml", "title: Dracula\nformat_version: 1\njs: main.js\ndatabase: true\n")
	write("database/migrations/001_create.sql", `CREATE TABLE data(k TEXT PRIMARY KEY,v TEXT NOT NULL)`)
	const program = `-- name: put :exec
 -- scope: items :key
 INSERT INTO data VALUES(:key,:value);
 -- name: one :one
 -- scope: items :key
 SELECT v FROM data WHERE k=:key;
 -- name: list :many
 SELECT k,v FROM data ORDER BY k;`
	write("database/queries.sql", program)
	reload := func() string {
		t.Helper()
		if err := e.reload(); err != nil {
			t.Fatal(err)
		}
		return e.manager.Status().Generation
	}
	approve := func() string {
		t.Helper()
		if ok, err := extensions.ApproveDatabase(root, "dracula", func(string, map[string][]byte) (bool, error) { return true, nil }); err != nil || !ok {
			t.Fatalf("approval %v: %v", ok, err)
		}
		return reload()
	}
	generation := approve()
	if _, err := os.Stat(filepath.Join(data, "term-llm", "extension-data")); !os.IsNotExist(err) {
		t.Fatalf("approval/rescan created a database: %v", err)
	}
	store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s := &serveServer{extensions: e, cfg: serveServerConfig{requireAuth: true, token: "test"}}
	mux := http.NewServeMux()
	s.registerExtensionRoutes(mux)
	request := func(ctx context.Context, body string, want int) string {
		t.Helper()
		r := httptest.NewRequestWithContext(ctx, "POST", "/admin/extensions/db", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer test")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != want || !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
			t.Fatalf("want %d got %d %s headers=%v", want, w.Code, w.Body, w.Header())
		}
		return w.Body.String()
	}
	call := func(body string, want int) string {
		t.Helper()
		return request(t.Context(), body, want)
	}
	list := func() string {
		return fmt.Sprintf(`{"id":"dracula","generation":%q,"kind":"query","name":"list"}`, generation)
	}
	stamp := func(body string) (out struct{ Revision, Scope string }) {
		t.Helper()
		if err := json.Unmarshal([]byte(body), &out); err != nil || out.Revision == "" {
			t.Fatalf("missing revision: %s, %v", body, err)
		}
		return out
	}
	probe := func() string {
		return fmt.Sprintf(`{"id":"dracula","generation":%q,"kind":"revision"}`, generation)
	}
	first := stamp(call(probe(), 200))
	if _, err := os.Stat(filepath.Join(data, "term-llm", "extension-data")); !os.IsNotExist(err) {
		t.Fatalf("probing opened SQLite: %v", err)
	}
	call(strings.TrimSuffix(probe(), "}")+`,"name":"put"}`, 400)
	call(list(), 503)
	if !strings.Contains(e.status().Entries[0].Error, "session store") {
		t.Fatal("missing diagnostic")
	}
	s.store = store
	reload()
	start := stamp(call(probe(), 200))
	if first == start || stamp(call(list(), 200)) != start {
		t.Fatal("rescan must replace the revision epoch; reads must not change it")
	}
	call(strings.TrimSuffix(list(), "}")+`,"sql":"SELECT 1"}`, 400)
	call(list()+`{}`, 400)
	call(strings.Replace(list(), "dracula", "missing", 1), 409)
	call(strings.Replace(list(), "list", "put", 1), 422)
	broker := s.ensureEventBroker()
	defer broker.Close()
	sub, err := broker.Subscribe(nil)
	if err != nil {
		t.Fatal(err)
	}
	put := fmt.Sprintf(`{"id":"dracula","generation":%q,"kind":"execute","name":"put","params":{"key":"book","value":"review"}}`, generation)
	got := call(put, 200)
	written := stamp(got)
	if !strings.Contains(got, `"changes":1`) || written.Revision == start.Revision || !strings.HasPrefix(written.Scope, "items:") {
		t.Fatal(got)
	}
	one := fmt.Sprintf(`{"id":"dracula","generation":%q,"kind":"query","name":"one","params":{"key":"book"}}`, generation)
	if stamp(call(one, 200)) != written || stamp(call(strings.Replace(one, "book", "other", 1), 200)).Scope == written.Scope {
		t.Fatal("scope must match only the affected key")
	}
	select {
	case ev := <-sub.Events:
		b, _ := json.Marshal(ev)
		if ev.ExtensionRevision != written.Revision || ev.ExtensionScope != written.Scope || bytes.Contains(b, []byte("book")) {
			t.Fatalf("expected the same opaque invalidation as the write reply: %s", b)
		}
		if ev.Type != serveEventExtensionDBChanged || ev.ExtensionID != "dracula" || !serveEventRelevant(ev, nil) || bytes.Contains(b, []byte("review")) {
			t.Fatal(string(b))
		}
	default:
		t.Fatal("no post-commit event")
	}
	// A server execution deadline is not an incomplete HTTP upload (408).
	expired, cancel := context.WithDeadline(t.Context(), time.Time{})
	defer cancel()
	request(expired, strings.Replace(put, "book", "expired", 1), http.StatusServiceUnavailable)
	call(put, 422)
	if stamp(call(probe(), 200)).Revision != written.Revision {
		t.Fatal("failed writes advanced the revision")
	}
	check := func() {
		t.Helper()
		if got := call(list(), 200); !strings.Contains(got, `"v":"review"`) {
			t.Fatal(got)
		}
	}
	check()
	select {
	case ev := <-sub.Events:
		t.Fatalf("unexpected event %v", ev)
	default:
	}
	write("database/queries.sql", program+"\n-- revision 2")
	reload()
	call(list(), 409)
	call(probe(), 409)
	next := approve()
	call(list(), 409)
	generation = next
	check()
	if err := e.save([]string{}, e.manager.Status().ConfigRevision); err != nil {
		t.Fatal(err)
	}
	call(list(), 409)
	if err := e.save([]string{"dracula"}, e.manager.Status().ConfigRevision); err != nil {
		t.Fatal(err)
	}
	check()

	// Same extension, directory and data home; a different session store must
	// see a new database. Reopening the original store restores its own rows.
	other, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	e.closeDatabases()
	s.store = other
	if got := call(list(), 200); !strings.Contains(got, `"rows":[]`) {
		t.Fatalf("session stores shared extension rows: %s", got)
	}
	e.closeDatabases()
	s.store = store
	check()
}

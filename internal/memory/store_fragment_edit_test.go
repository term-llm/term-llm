package memory

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"github.com/term-llm/term-llm/internal/sqliteutil"
)

func allowInspectedFragment(*InspectedFragment) error { return nil }

func TestOpenReadOnlyMemoryDoesNotInitializeOrMigrate(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing", "memory.db")
	if _, err := OpenReadOnlyStore(t.Context(), Config{Path: missing}); err == nil {
		t.Fatal("opened a missing database")
	}
	if _, err := os.Stat(filepath.Dir(missing)); !os.IsNotExist(err) {
		t.Fatalf("browse created a data directory: %v", err)
	}

	for _, tc := range []struct {
		name, version string
		fts           bool
	}{
		{"legacy", "0", true},
		{"future", strconv.Itoa(memorySchemaVersion + 1), true},
		{"missing FTS marker", strconv.Itoa(memorySchemaVersion), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "memory.db")
			db, err := sql.Open("sqlite", sqliteutil.FileURI(path))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec(schema); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`INSERT INTO memory_meta VALUES (?, ?)`, memorySchemaVersionKey, tc.version); err != nil {
				t.Fatal(err)
			}
			if tc.fts {
				if _, err := db.Exec(`INSERT INTO memory_meta VALUES ('fts_initialized', '1')`); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			cfg := Config{Path: path}
			if _, err := OpenReadOnlyStore(t.Context(), cfg); !errors.Is(err, ErrStoreUnavailable) {
				t.Fatalf("read incompatible store: %v", err)
			}
			if _, err := CreateManualFragment(t.Context(), cfg, "ada", "notes.md", "first"); !errors.Is(err, ErrStoreUnavailable) {
				t.Fatalf("create migrated incompatible store: %v", err)
			}
			after, err := os.ReadFile(path)
			if err != nil || string(before) != string(after) {
				t.Fatalf("incompatible database changed: %v", err)
			}
		})
	}
}

func TestOpenReadOnlyMemorySeesCommittedWALWithoutTouchingRows(t *testing.T) {
	ctx := t.Context()
	cfg := Config{Path: filepath.Join(t.TempDir(), "memory.db")}
	native, err := NewStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer native.Close()
	f := &Fragment{Agent: "ada", Path: "test.md", Content: "uncheckpointed kiwi"}
	if err := native.CreateFragment(ctx, f); err != nil {
		t.Fatal(err)
	}
	// The native connection is still live and its latest commit is in WAL.
	walBefore, err := os.ReadFile(cfg.Path + "-wal")
	if err != nil || len(walBefore) == 0 {
		t.Fatalf("fixture has no WAL data: %v", err)
	}
	browse, err := OpenReadOnlyStore(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	matches := 0
	if err := browse.VisitFragmentMatches(ctx, "ada", "kiwi", 10, func(path, content string, score float64) bool {
		matches++
		if path != f.Path || content != f.Content || score <= 0 {
			t.Errorf("WAL search mismatch: %q %q %g", path, content, score)
		}
		return false
	}); err != nil {
		t.Fatal(err)
	}
	if matches != 1 {
		t.Fatalf("browse did not search committed WAL text: matches=%d", matches)
	}
	read, _, err := browse.InspectFragment(ctx, f.Agent, f.Path, 1)
	if err != nil || read == nil || read.Content == nil || *read.Content != f.Content {
		t.Fatalf("browse did not read committed WAL text: %+v, %v", read, err)
	}
	if err := browse.Close(); err != nil {
		t.Fatal(err)
	}
	if walAfter, err := os.ReadFile(cfg.Path + "-wal"); err != nil || string(walBefore) != string(walAfter) {
		t.Fatalf("browse changed WAL data: %v", err)
	}
}

func TestManualFragmentUpdateDeleteAndRecreate(t *testing.T) {
	ctx := t.Context()
	cfg := Config{Path: filepath.Join(t.TempDir(), "new", "memory.db")}
	const agent, other, path = "ada", "turing", "notes.md"
	const oldText, newText = "previousorchard", "replacementgarden"
	rev, err := CreateManualFragment(ctx, cfg, agent, path, oldText)
	if err != nil || rev == "" {
		t.Fatalf("first create: %q, %v", rev, err)
	}
	if _, err := CreateManualFragment(ctx, cfg, agent, path, "duplicate"); !errors.Is(err, ErrFragmentConflict) {
		t.Fatalf("duplicate: %v", err)
	}
	if _, err := CreateManualFragment(ctx, cfg, other, path, oldText); err != nil {
		t.Fatal(err)
	}
	store, err := NewStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	read := func(agent string) *Fragment {
		t.Helper()
		f, err := store.GetFragment(ctx, agent, path)
		if err != nil || f == nil {
			t.Fatalf("read native: %+v, %v", f, err)
		}
		return f
	}
	original, peer := read(agent), read(other)
	if original.Source != "manual" || original.Content != oldText {
		t.Fatalf("unexpected original: %+v", original)
	}
	assertHits := func(agent, term string, count int) {
		t.Helper()
		hits, err := store.SearchFragments(ctx, term, 10, agent)
		if err != nil || len(hits) != count {
			t.Fatalf("%s search %q: %+v, %v, want %d hits", agent, term, hits, err, count)
		}
	}
	putEmbedding := func(id string) {
		t.Helper()
		if err := store.UpsertEmbedding(ctx, id, "fixture", "test", 2, []float64{1, 2}); err != nil {
			t.Fatal(err)
		}
	}
	assertEmbedding := func(id string, want bool) {
		t.Helper()
		v, err := store.GetEmbedding(ctx, id, "fixture", "test")
		if err != nil || (len(v) > 0) != want {
			t.Fatalf("embedding %s: %v, %v", id, v, err)
		}
	}
	assertSources := func(agent string, want int) {
		t.Helper()
		sources, err := store.GetFragmentSources(ctx, agent, path)
		if err != nil || len(sources) != want {
			t.Fatalf("sources %s: %+v, %v", agent, sources, err)
		}
	}
	for _, f := range []*Fragment{original, peer} {
		putEmbedding(f.ID)
		if err := store.AddFragmentSource(ctx, f.Agent, path, "chat-1", 2, 8); err != nil {
			t.Fatal(err)
		}
	}
	assertHits(agent, oldText, 1)
	if got, err := EditFragment(ctx, cfg, agent, path, rev, new(oldText), allowInspectedFragment); err != nil || got != rev {
		t.Fatalf("no-op revision: %s, %v", got, err)
	}
	if !reflect.DeepEqual(read(agent), original) {
		t.Fatal("no-op changed stored fragment")
	}
	assertEmbedding(original.ID, true)
	updated, err := EditFragment(ctx, cfg, agent, path, rev, new(newText), allowInspectedFragment)
	if err != nil || updated == "" || updated == rev {
		t.Fatalf("changed revision: %s, %v", updated, err)
	}
	assertEmbedding(original.ID, false)
	assertSources(agent, 1)
	assertHits(agent, oldText, 0)
	assertHits(agent, newText, 1)
	if written, err := store.UpsertEmbeddingForContent(ctx, original.ID, oldText, "fixture", "test", 2, []float64{3, 4}); err != nil || written {
		t.Fatalf("late embedding for overwritten text: written=%v err=%v", written, err)
	}
	if _, err := EditFragment(ctx, cfg, agent, path, rev, nil, allowInspectedFragment); !errors.Is(err, ErrFragmentConflict) {
		t.Fatalf("stale delete: %v", err)
	}
	putEmbedding(original.ID)
	if _, err := EditFragment(ctx, cfg, agent, path, updated, nil, allowInspectedFragment); err != nil {
		t.Fatal(err)
	}
	assertEmbedding(original.ID, false)
	assertSources(agent, 0)
	assertHits(agent, newText, 0)
	assertEmbedding(peer.ID, true)
	assertSources(other, 1)
	assertHits(other, oldText, 1)

	// A legacy path-only attribution can exist without a fragment. It must not
	// be inherited by a new manual fragment at the same path.
	if err := store.AddFragmentSource(ctx, agent, path, "orphaned", 1, 2); err != nil {
		t.Fatal(err)
	}
	recreated, err := CreateManualFragment(ctx, cfg, agent, path, oldText)
	if err != nil || recreated == rev || recreated == updated || read(agent).ID == original.ID {
		t.Fatalf("recreated identity: %q, %v", recreated, err)
	}
	for _, content := range []*string{nil, new(newText)} {
		if _, err := EditFragment(ctx, cfg, agent, path, rev, content, allowInspectedFragment); !errors.Is(err, ErrFragmentConflict) {
			t.Fatalf("old revision matched recreated identical text: %v", err)
		}
	}
	if err := store.AddFragmentSourceForID(ctx, agent, path, original.ID, "late-miner-source", 1, 4); err != nil {
		t.Fatal(err)
	}
	if written, err := store.UpsertEmbeddingForContent(ctx, original.ID, oldText, "fixture", "test", 2, []float64{3, 4}); err != nil || written {
		t.Fatalf("late embedding for removed fragment: written=%v err=%v", written, err)
	}
	assertSources(agent, 0)
	assertHits(agent, oldText, 1)
	assertHits(agent, newText, 0)
}

func TestManualFragmentCompetingWriters(t *testing.T) {
	for _, tc := range []struct {
		name string
		ops  [2]*string
	}{
		{"two updates", [2]*string{new("winner-alpha"), new("winner-beta")}},
		{"update and delete", [2]*string{new("winner-alpha"), nil}},
		{"two deletes", [2]*string{nil, nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cfg := Config{Path: filepath.Join(t.TempDir(), "memory.db")}
			const agent, path = "ada", "notes.md"
			rev, err := CreateManualFragment(ctx, cfg, agent, path, "original")
			if err != nil {
				t.Fatal(err)
			}
			start := make(chan struct{})
			type outcome struct {
				content  *string
				revision string
				err      error
			}
			results := make(chan outcome, 2)
			for _, content := range tc.ops {
				go func() {
					<-start
					revision, err := EditFragment(ctx, cfg, agent, path, rev, content, allowInspectedFragment)
					results <- outcome{content, revision, err}
				}()
			}
			close(start)
			winner, loser := <-results, <-results
			if winner.err != nil {
				winner, loser = loser, winner
			}
			if winner.err != nil || !errors.Is(loser.err, ErrFragmentConflict) {
				t.Fatalf("want one committed write and one conflict: %+v, %+v", winner, loser)
			}
			store, err := OpenReadOnlyStore(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			f, _, err := store.InspectFragment(ctx, agent, path, 1)
			if err != nil || (f == nil) != (winner.content == nil) {
				t.Fatalf("unexpected final row: %+v, %v", f, err)
			}
			if f != nil && (*f.Content != *winner.content || f.Revision() != winner.revision) {
				t.Fatal("receipt does not identify committed text")
			}
		})
	}
}

func TestManualFragmentCreateRace(t *testing.T) {
	cfg := Config{Path: filepath.Join(t.TempDir(), "new", "memory.db")}
	start, errs := make(chan struct{}), make(chan error, 2)
	for range 2 {
		go func() {
			<-start
			_, err := CreateManualFragment(t.Context(), cfg, "ada", "one.md", "text")
			errs <- err
		}()
	}
	close(start)
	first, second := <-errs, <-errs
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, ErrFragmentConflict) {
		t.Fatalf("first-use create race: %v, %v", first, second)
	}
}

func TestManualFragmentDeleteRollsBackCleanupOnFailure(t *testing.T) {
	ctx := t.Context()
	cfg := Config{Path: filepath.Join(t.TempDir(), "memory.db")}
	const agent, path, text = "ada", "notes.md", "orchardplum"
	rev, err := CreateManualFragment(ctx, cfg, agent, path, text)
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	f, err := store.GetFragment(ctx, agent, path)
	if err != nil || f == nil {
		t.Fatalf("seeded fragment: %+v, %v", f, err)
	}
	if err := store.AddFragmentSourceForID(ctx, agent, path, f.ID, "one", 1, 2); err != nil {
		t.Fatal(err)
	}
	if written, err := store.UpsertEmbeddingForContent(ctx, f.ID, text, "fixture", "test", 2, []float64{1, 2}); err != nil || !written {
		t.Fatalf("embedding fixture: written=%v err=%v", written, err)
	}
	if _, err := store.db.Exec(`CREATE TRIGGER fail_source_deletion BEFORE DELETE ON memory_fragment_sources
		BEGIN SELECT RAISE(ABORT, 'fixture cleanup failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := EditFragment(ctx, cfg, agent, path, rev, nil, allowInspectedFragment); err == nil {
		t.Fatal("reported committed delete despite source cleanup failure")
	}
	if stored, sources, err := store.InspectFragment(ctx, agent, path, 10); err != nil || stored == nil || stored.Revision() != rev || len(sources) != 1 {
		t.Fatalf("rollback did not preserve fragment and source: %+v, %+v, %v", stored, sources, err)
	}
	if v, err := store.GetEmbedding(ctx, f.ID, "fixture", "test"); err != nil || len(v) != 2 {
		t.Fatalf("rollback did not preserve embedding: %v, %v", v, err)
	}
	if hits, err := store.SearchFragments(ctx, text, 10, agent); err != nil || len(hits) != 1 {
		t.Fatalf("rollback did not preserve FTS: %+v, %v", hits, err)
	}
}

func TestManualFragmentRevisionRejectsNativeTextRoundTrip(t *testing.T) {
	ctx := t.Context()
	cfg := Config{Path: filepath.Join(t.TempDir(), "memory.db")}
	const agent, path, content = "ada", "notes.md", "before"
	rev, err := CreateManualFragment(ctx, cfg, agent, path, content)
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, text := range []string{"after", content} {
		if changed, err := store.UpdateFragment(ctx, agent, path, text); err != nil || !changed {
			t.Fatalf("native update: changed=%v, err=%v", changed, err)
		}
	}
	if _, err := EditFragment(ctx, cfg, agent, path, rev, nil, allowInspectedFragment); !errors.Is(err, ErrFragmentConflict) {
		t.Fatalf("older revision matched when native updates returned to the same text: %v", err)
	}
}

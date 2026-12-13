package recall

import (
	"encoding/json"
	"strings"
	"testing"
)

// Use tiny caches to exercise eviction deterministically in serial tests.
func smallPagingCaches(t *testing.T) {
	t.Helper()
	states, snapshots := cursorStates, searchSnapshots
	cursorStates = newPagingCache[string, []byte](2)
	searchSnapshots = newPagingCache[uint64, *searchSnapshot](2)
	t.Cleanup(func() { cursorStates, searchSnapshots = states, snapshots })
}

func TestRecallCursorEviction(t *testing.T) {
	smallPagingCaches(t)

	a := Access{SessionID: "one"}
	first := encodeCursor(a, Read, readCursor{Offset: 1})
	second := encodeCursor(a, Read, readCursor{Offset: 2})
	third := encodeCursor(a, Read, readCursor{Offset: 3})
	first.publish()
	second.publish()
	var out readCursor
	if decodeCursor(a, Read, third.token, &out) || !decodeCursor(a, Read, first.token, &out) {
		t.Fatal("only returned cursors should be usable")
	}
	if decodeCursor(a, Search, second.token, &out) {
		t.Fatal("wrong tool accepted a read cursor")
	}
	// A rejected lookup must not promote second ahead of first.
	third.publish()
	third.publish()
	if _, err := parseReadRequest(a, Request{Cursor: second.token}); !strings.Contains(string(err), `"stale_cursor"`) {
		t.Fatalf("evicted cursor: %s", err)
	}
	if !decodeCursor(a, Read, first.token, &out) || out.Offset != 1 || !decodeCursor(a, Read, third.token, &out) || out.Offset != 3 {
		t.Fatal("recent cursors should still be usable")
	}
}

func TestSearchSnapshotEviction(t *testing.T) {
	smallPagingCaches(t)
	a := Access{SessionID: "one"}
	for id := uint64(1); id <= 2; id++ {
		searchSnapshots.put(id, &searchSnapshot{id: id, access: a})
	}
	if searchLoadSnapshot(1, Access{SessionID: "other"}) != nil {
		t.Fatal("wrong session accepted a snapshot")
	}
	searchSnapshots.put(3, &searchSnapshot{id: 3, access: a})
	if searchLoadSnapshot(1, a) != nil || searchLoadSnapshot(2, a) == nil {
		t.Fatal("rejected lookup changed snapshot eviction order")
	}
}

func TestSearchPageFittingAfterSnapshotEviction(t *testing.T) {
	smallPagingCaches(t)
	a := Access{SessionID: "one"}
	prior := encodeCursor(a, Search, searchCursor{Snapshot: 1, Position: 0})
	prior.publish()
	var cur searchCursor
	if !decodeCursor(a, Search, prior.token, &cur) {
		t.Fatal("missing initial cursor")
	}
	// The scan still holds the snapshot, but other searches evicted it before render.
	snap := &searchSnapshot{id: cur.Snapshot, access: a, config: searchConfig{limit: 2}}
	items := []searchResult{{position: 1}, {position: 2, hit: searchHit{Snippet: strings.Repeat("x", 512)}}, {position: 3}}
	data := searchRender(snap, cur, items, false, 256)
	var page searchPage
	var next searchCursor
	if json.Unmarshal(data, &page) != nil || page.LimitedBy != "bytes" || !decodeCursor(a, Search, page.Next, &next) || next.Position != 1 {
		t.Fatalf("expected one hit and a continuation: %s", data)
	}
	if searchLoadSnapshot(next.Snapshot, a) != snap {
		t.Fatal("returned a continuation without its snapshot")
	}
	if !decodeCursor(a, Search, prior.token, &cur) {
		t.Fatal("discarded search page evicted the prior cursor")
	}
}

func TestReadPageFittingPreservesPriorCursor(t *testing.T) {
	smallPagingCaches(t)
	a := Access{SessionID: "one"}
	prior := encodeCursor(a, Read, readCursor{Offset: 1})
	prior.publish()
	w := readWindow{entries: []readEntry{{item: readItem{Text: strings.Repeat("x", 1024)}}}}
	data := w.page(a, readRequest{readCursor: readCursor{View: readConversation, Limit: 1}}, 256)
	var page readReply
	var next readCursor
	if json.Unmarshal(data, &page) != nil || len(page.Items) != 1 || !page.Items[0].CutAfter || !decodeCursor(a, Read, page.Newer, &next) || next.Offset != len(page.Items[0].Text) {
		t.Fatalf("expected a clipped read and a continuation: %s", data)
	}
	if !decodeCursor(a, Read, prior.token, &next) {
		t.Fatal("discarded read page evicted the prior cursor")
	}
}

func TestPagingCacheDisabled(t *testing.T) {
	for _, limit := range []int{-1, 0} {
		c := newPagingCache[string, int](limit)
		c.put("key", 1)
		if len(c.entries) != 0 {
			t.Errorf("cache with limit %d retained an entry", limit)
		}
	}
}

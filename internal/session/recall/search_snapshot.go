package recall

import "sync/atomic"

// FTS5's BM25 uses global corpus statistics, even for a scoped MATCH. A new
// tool result can change the scores (and order) of old messages, so neither a
// score seek key nor an offset into a fresh ranking is a safe continuation.
// Keep a small, immutable snapshot of the candidate IDs in rank order. Only
// IDs and the search parameters are retained; payloads and authority are
// loaded anew in each request. Eviction makes a cursor explicitly stale.
const searchSnapshotLimit = 64

type searchCandidate struct {
	id        int64
	group     int
	listingID string // sessions use text IDs; their internal SQLite rowid is not durable
}

type searchSnapshot struct {
	id         uint64
	config     searchConfig
	access     Access
	candidates []searchCandidate
	groups     int
	truncated  bool
}

var searchSnapshotID atomic.Uint64

var searchSnapshots = newPagingCache[uint64, *searchSnapshot](searchSnapshotLimit)

func searchLoadSnapshot(id uint64, a Access) *searchSnapshot {
	return searchSnapshots.getIf(id, func(s *searchSnapshot) bool { return s.access == a })
}

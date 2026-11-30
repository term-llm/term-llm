package modelcatalog

import (
	"slices"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
)

type rowEntry struct {
	rows      []core.ModelInfo
	expiresAt time.Time
}

// RowCache holds successful listings. Its owner synchronizes access.
type RowCache map[string]rowEntry

func (c *RowCache) Store(key string, rows []core.ModelInfo, now time.Time) {
	if len(rows) == 0 {
		return
	}
	if *c == nil {
		*c = make(RowCache)
	}
	(*c)[key] = rowEntry{slices.Clone(rows), now.Add(15 * time.Minute)}
}

// Snapshot borrows immutable rows and reports whether they are fresh. Expired
// successes stay available to stale-on-error consumers.
func (c RowCache) Snapshot(key string, now time.Time) ([]core.ModelInfo, bool) {
	entry := c[key]
	return entry.rows, now.Before(entry.expiresAt)
}

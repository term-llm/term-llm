package recall

import (
	"container/list"
	"sync"
)

// Paging state is immutable once published. Keep recently used entries so
// replaying a cursor or paging back doesn't consume it. A miss means stale.
type pagingCache[K comparable, V any] struct {
	mu      sync.Mutex
	limit   int
	order   list.List
	entries map[K]*list.Element
}

type pagingEntry[K comparable, V any] struct {
	key   K
	value V
}

func newPagingCache[K comparable, V any](limit int) *pagingCache[K, V] {
	return &pagingCache[K, V]{limit: limit, entries: make(map[K]*list.Element)}
}

func (c *pagingCache[K, V]) put(key K, value V) {
	if c.limit <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.entries[key]; e != nil {
		c.order.MoveToFront(e)
		return
	}
	if c.order.Len() >= c.limit {
		old := c.order.Back()
		delete(c.entries, old.Value.(pagingEntry[K, V]).key)
		c.order.Remove(old)
	}
	c.entries[key] = c.order.PushFront(pagingEntry[K, V]{key, value})
}

// getIf refreshes recency only for accepted lookups. The check runs under the lock.
func (c *pagingCache[K, V]) getIf(key K, accept func(V) bool) V {
	c.mu.Lock()
	defer c.mu.Unlock()
	var zero V
	e := c.entries[key]
	if e == nil {
		return zero
	}
	value := e.Value.(pagingEntry[K, V]).value
	if !accept(value) {
		return zero
	}
	c.order.MoveToFront(e)
	return value
}

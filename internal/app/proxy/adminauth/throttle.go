package adminauth

import (
	"sync"
	"time"
)

const (
	throttleLimit  = 8
	throttlePeers  = 1024
	throttleWindow = time.Minute
)

type throttleEntry struct {
	count int
	since time.Time
}

// Throttle bounds invalid secret attempts per key (action and peer) without
// ever locking out a valid secret: callers record only failures. The zero
// value is ready to use.
type Throttle struct {
	mu      sync.Mutex
	entries map[string]throttleEntry
}

// Fail records an invalid attempt and reports whether the key is now limited
// (eight per minute, or a full map for a new key). A limited attempt is not
// recorded.
func (t *Throttle) Fail(key string, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, e := range t.entries {
		if now.Sub(e.since) > throttleWindow {
			delete(t.entries, k)
		}
	}
	e := t.entries[key]
	if e.count >= throttleLimit || (e.count == 0 && len(t.entries) >= throttlePeers) {
		return true
	}
	if t.entries == nil {
		t.entries = make(map[string]throttleEntry)
	}
	if e.count == 0 {
		e.since = now
	}
	e.count++
	t.entries[key] = e
	return false
}

// Clear forgets a key after a valid secret.
func (t *Throttle) Clear(key string) {
	t.mu.Lock()
	delete(t.entries, key)
	t.mu.Unlock()
}

// Len reports tracked keys.
func (t *Throttle) Len() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.entries)
}

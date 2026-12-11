package forwardhttp

import (
	"sync"
	"time"
)

type relayWindow struct {
	started time.Time
	used    int
}

type RelayRateLimits struct {
	mu      sync.Mutex
	windows map[[2]string]relayWindow
	sweep   time.Time
}

// One bucket per caller and route, refilled in full every 60 seconds.
func (l *RelayRateLimits) RetryAfter(caller, route string, limit int, now time.Time) time.Duration {
	const interval = time.Minute
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.windows == nil {
		l.windows = make(map[[2]string]relayWindow)
	}
	if !now.Before(l.sweep) {
		for key, w := range l.windows {
			if now.Sub(w.started) >= interval {
				delete(l.windows, key)
			}
		}
		l.sweep = now.Add(interval)
	}
	key := [2]string{caller, route}
	w := l.windows[key]
	if w.started.IsZero() || now.Sub(w.started) >= interval {
		w = relayWindow{started: now}
	}
	if w.used >= limit {
		return w.started.Add(interval).Sub(now)
	}
	w.used++
	l.windows[key] = w
	return 0
}

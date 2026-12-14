package edgeroutes

import (
	"sync"
	"time"
)

type importLimitKey struct{ uid, intent string }
type importLimitWindow struct {
	until time.Time
	count int
}
type importLimits struct {
	mu        sync.Mutex
	nextSweep time.Time
	windows   map[importLimitKey]importLimitWindow
}

// Preview routes share a budget, while status reads, source listings and each
// mutation have independent budgets. Requests count before broker work.
func (l *importLimits) allow(uid, intent string, now time.Time) bool {
	limit := 12
	switch intent {
	case "source_listing":
		limit = 60
	case "status":
		limit = 120
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.windows == nil {
		l.windows = make(map[importLimitKey]importLimitWindow)
	}
	if !now.Before(l.nextSweep) {
		for k, v := range l.windows {
			if !now.Before(v.until) {
				delete(l.windows, k)
			}
		}
		l.nextSweep = now.Add(time.Minute)
	}
	key := importLimitKey{uid, intent}
	window := l.windows[key]
	if !now.Before(window.until) {
		window = importLimitWindow{until: now.Add(time.Minute)}
	}
	if window.count >= limit {
		return false
	}
	window.count++
	l.windows[key] = window
	return true
}

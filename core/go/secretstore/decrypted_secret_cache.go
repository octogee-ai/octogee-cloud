package secretstore

import (
	"sync"
	"time"
)

const (
	defaultDEKTTL        = 5 * time.Minute
	defaultMaxCachedDEKs = 1024
)

type cachedDEK struct {
	dek       []byte
	expiresAt time.Time
}

type dekCache struct {
	mu         sync.Mutex
	now        func() time.Time
	ttl        time.Duration
	maxEntries int
	entries    map[string]*cachedDEK
}

func newDEKCache(now func() time.Time, ttl time.Duration, maxEntries int) *dekCache {
	if now == nil {
		now = time.Now
	}
	if ttl <= 0 {
		ttl = defaultDEKTTL
	}
	if maxEntries <= 0 {
		maxEntries = defaultMaxCachedDEKs
	}
	return &dekCache{
		now:        now,
		ttl:        ttl,
		maxEntries: maxEntries,
		entries:    make(map[string]*cachedDEK),
	}
}

func (c *dekCache) get(wrappedKey string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[wrappedKey]
	if !ok {
		return nil, false
	}
	if !c.now().Before(entry.expiresAt) {
		clear(entry.dek)
		delete(c.entries, wrappedKey)
		return nil, false
	}
	out := make([]byte, len(entry.dek))
	copy(out, entry.dek)
	return out, true
}

func (c *dekCache) put(wrappedKey string, dek []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if existing, ok := c.entries[wrappedKey]; ok {
		clear(existing.dek)
		delete(c.entries, wrappedKey)
	}
	if len(c.entries) >= c.maxEntries {
		c.makeRoom(now)
	}
	stored := make([]byte, len(dek))
	copy(stored, dek)
	c.entries[wrappedKey] = &cachedDEK{
		dek:       stored,
		expiresAt: now.Add(c.ttl),
	}
}

func (c *dekCache) makeRoom(now time.Time) {
	for key, entry := range c.entries {
		if !now.Before(entry.expiresAt) {
			clear(entry.dek)
			delete(c.entries, key)
		}
	}
	for len(c.entries) >= c.maxEntries {
		var oldestKey string
		var oldestTime time.Time
		first := true
		for key, entry := range c.entries {
			if first || entry.expiresAt.Before(oldestTime) {
				oldestKey = key
				oldestTime = entry.expiresAt
				first = false
			}
		}
		if first {
			return
		}
		clear(c.entries[oldestKey].dek)
		delete(c.entries, oldestKey)
	}
}

func (c *dekCache) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, entry := range c.entries {
		clear(entry.dek)
		delete(c.entries, key)
	}
}

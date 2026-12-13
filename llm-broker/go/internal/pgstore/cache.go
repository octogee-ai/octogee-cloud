package pgstore

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"
)

type cacheEntry[V any] struct {
	hash      string
	value     V
	expiresAt int64
}

type Sha256TtlLruCache[V any] struct {
	mu         sync.Mutex
	ttlMs      int64
	maxEntries int
	now        func() int64
	order      *list.List
	entries    map[string]*list.Element
}

func NewSha256TtlLruCache[V any](ttlMs int64, maxEntries int, now func() int64) *Sha256TtlLruCache[V] {
	if ttlMs < 0 {
		ttlMs = 0
	}
	if maxEntries < 1 {
		maxEntries = 1
	}
	if now == nil {
		now = func() int64 { return time.Now().UnixMilli() }
	}
	return &Sha256TtlLruCache[V]{
		ttlMs:      ttlMs,
		maxEntries: maxEntries,
		now:        now,
		order:      list.New(),
		entries:    make(map[string]*list.Element),
	}
}

func HashKey(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func (c *Sha256TtlLruCache[V]) Get(rawKey string, nowMs int64) (V, bool) {
	return c.GetByHash(HashKey(rawKey), nowMs)
}

func (c *Sha256TtlLruCache[V]) GetByHash(hash string, nowMs int64) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[hash]
	if !ok {
		var zero V
		return zero, false
	}
	entry := elem.Value.(*cacheEntry[V])
	if nowMs >= entry.expiresAt {
		c.order.Remove(elem)
		delete(c.entries, hash)
		var zero V
		return zero, false
	}
	c.order.MoveToBack(elem)
	return entry.value, true
}

func (c *Sha256TtlLruCache[V]) Set(rawKey string, value V, nowMs int64) string {
	hash := HashKey(rawKey)
	c.SetByHash(hash, value, nowMs)
	return hash
}

func (c *Sha256TtlLruCache[V]) SetByHash(hash string, value V, nowMs int64) {
	if c.ttlMs <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[hash]; ok {
		entry := elem.Value.(*cacheEntry[V])
		entry.value = value
		entry.expiresAt = nowMs + c.ttlMs
		c.order.MoveToBack(elem)
		return
	}
	if len(c.entries) >= c.maxEntries {
		c.evictLocked(nowMs)
	}
	elem := c.order.PushBack(&cacheEntry[V]{
		hash:      hash,
		value:     value,
		expiresAt: nowMs + c.ttlMs,
	})
	c.entries[hash] = elem
}

func (c *Sha256TtlLruCache[V]) Delete(rawKey string) bool {
	return c.DeleteByHash(HashKey(rawKey))
}

func (c *Sha256TtlLruCache[V]) DeleteByHash(hash string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[hash]
	if !ok {
		return false
	}
	c.order.Remove(elem)
	delete(c.entries, hash)
	return true
}

func (c *Sha256TtlLruCache[V]) DeleteWhere(pred func(V, string) bool) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	removed := 0
	for elem := c.order.Front(); elem != nil; {
		next := elem.Next()
		entry := elem.Value.(*cacheEntry[V])
		if pred(entry.value, entry.hash) {
			c.order.Remove(elem)
			delete(c.entries, entry.hash)
			removed++
		}
		elem = next
	}
	return removed
}

func (c *Sha256TtlLruCache[V]) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.order.Init()
	clear(c.entries)
}

func (c *Sha256TtlLruCache[V]) evictLocked(nowMs int64) {
	for elem := c.order.Front(); elem != nil; {
		next := elem.Next()
		entry := elem.Value.(*cacheEntry[V])
		if nowMs >= entry.expiresAt {
			c.order.Remove(elem)
			delete(c.entries, entry.hash)
		}
		elem = next
	}
	for len(c.entries) >= c.maxEntries {
		front := c.order.Front()
		if front == nil {
			break
		}
		entry := front.Value.(*cacheEntry[V])
		c.order.Remove(front)
		delete(c.entries, entry.hash)
	}
}

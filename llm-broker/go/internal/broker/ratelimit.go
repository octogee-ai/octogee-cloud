package broker

import (
	"container/list"
	"math"
	"sync"
)

type tokenBucketState struct {
	key       string
	tokens    float64
	updatedAt int64
}

type BoundedTokenBucket struct {
	mu              sync.Mutex
	capacity        float64
	refillPerSecond float64
	maxBuckets      int
	order           *list.List
	buckets         map[string]*list.Element
}

func NewBoundedTokenBucket(capacity float64, refillPerSecond float64, maxBuckets int) *BoundedTokenBucket {
	if capacity < 1 {
		capacity = 1
	}
	if refillPerSecond < 0.001 {
		refillPerSecond = 0.001
	}
	if maxBuckets < 1 {
		maxBuckets = 1
	}
	return &BoundedTokenBucket{
		capacity:        capacity,
		refillPerSecond: refillPerSecond,
		maxBuckets:      maxBuckets,
		order:           list.New(),
		buckets:         make(map[string]*list.Element),
	}
}

func (b *BoundedTokenBucket) refillLocked(key string, nowMs int64) tokenBucketState {
	elem, ok := b.buckets[key]
	if !ok {
		return tokenBucketState{key: key, tokens: b.capacity, updatedAt: nowMs}
	}
	existing := elem.Value.(*tokenBucketState)
	elapsedSeconds := math.Max(0, float64(nowMs-existing.updatedAt)/1000.0)
	tokens := math.Min(b.capacity, existing.tokens+elapsedSeconds*b.refillPerSecond)
	return tokenBucketState{key: key, tokens: tokens, updatedAt: nowMs}
}

func (b *BoundedTokenBucket) storeLocked(state tokenBucketState) {
	if elem, ok := b.buckets[state.key]; ok {
		elem.Value = &state
		b.order.MoveToBack(elem)
		return
	}
	if len(b.buckets) >= b.maxBuckets {
		if front := b.order.Front(); front != nil {
			oldest := front.Value.(*tokenBucketState)
			b.order.Remove(front)
			delete(b.buckets, oldest.key)
		}
	}
	elem := b.order.PushBack(&state)
	b.buckets[state.key] = elem
}

func (b *BoundedTokenBucket) RetryAfterSeconds(key string, nowMs int64) (int, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	state := b.refillLocked(key, nowMs)
	if state.tokens >= 1 {
		return 0, false
	}
	retry := int(math.Max(1, math.Ceil((1.0-state.tokens)/b.refillPerSecond)))
	return retry, true
}

func (b *BoundedTokenBucket) Take(key string, nowMs int64) (allowed bool, retryAfterSeconds int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	state := b.refillLocked(key, nowMs)
	if state.tokens < 1 {
		b.storeLocked(state)
		retry := int(math.Max(1, math.Ceil((1.0-state.tokens)/b.refillPerSecond)))
		return false, retry
	}
	state.tokens -= 1
	b.storeLocked(state)
	return true, 0
}

type fixedWindowEntry struct {
	windowStartMs int64
	count         int
}

type FixedWindowRateLimiter struct {
	mu       sync.Mutex
	windowMs int64
	limit    int
	now      func() int64
	windows  map[string]fixedWindowEntry
}

func NewFixedWindowRateLimiter(windowMs int64, limit int, now func() int64) *FixedWindowRateLimiter {
	return &FixedWindowRateLimiter{
		windowMs: windowMs,
		limit:    limit,
		now:      now,
		windows:  make(map[string]fixedWindowEntry),
	}
}

func (l *FixedWindowRateLimiter) CheckAndIncrement(key string) (allowed bool, remaining int, retryAfterSeconds int) {
	nowMs := l.now()
	winStart := (nowMs / l.windowMs) * l.windowMs
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.windows) > 10000 {
		for k, v := range l.windows {
			if v.windowStartMs < winStart {
				delete(l.windows, k)
			}
		}
	}
	entry, ok := l.windows[key]
	if !ok || entry.windowStartMs < winStart {
		entry = fixedWindowEntry{windowStartMs: winStart, count: 0}
	}
	if entry.count >= l.limit {
		retry := int(math.Max(1, math.Ceil(float64(winStart+l.windowMs-nowMs)/1000.0)))
		return false, 0, retry
	}
	entry.count++
	l.windows[key] = entry
	return true, l.limit - entry.count, 0
}

func (l *FixedWindowRateLimiter) IsLimited(key string) (limited bool, retryAfterSeconds int) {
	nowMs := l.now()
	winStart := (nowMs / l.windowMs) * l.windowMs
	l.mu.Lock()
	defer l.mu.Unlock()
	entry, ok := l.windows[key]
	if !ok || entry.windowStartMs < winStart {
		return false, 0
	}
	if entry.count >= l.limit {
		retry := int(math.Max(1, math.Ceil(float64(winStart+l.windowMs-nowMs)/1000.0)))
		return true, retry
	}
	return false, 0
}

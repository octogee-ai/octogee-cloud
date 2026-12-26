package publicroutes

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestMMCredsCacheLookupRotationExpiryAndEviction(t *testing.T) {
	var clockMu sync.Mutex
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	var nilCache *MMCredsCache
	if _, _, ok := nilCache.LookupByToken("tok"); ok {
		t.Fatal("expected nil cache LookupByToken to return false")
	}

	cache := NewMMCredsCache(clock)
	if _, _, ok := cache.LookupByToken(""); ok {
		t.Fatal("expected empty token LookupByToken to return false")
	}
	if _, _, ok := cache.LookupByToken("missing"); ok {
		t.Fatal("expected missing token LookupByToken to return false")
	}

	// Set + LookupByToken + Get.
	cache.Set("u1", "tok-1", "mm-u1")
	if uid, mmUID, ok := cache.LookupByToken("tok-1"); !ok || uid != "u1" || mmUID != "mm-u1" {
		t.Fatalf("LookupByToken(tok-1) = (%q, %q, %v), want (u1, mm-u1, true)", uid, mmUID, ok)
	}
	if tok, mmUID, ok := cache.Get("u1"); !ok || tok != "tok-1" || mmUID != "mm-u1" {
		t.Fatalf("Get(u1) = (%q, %q, %v), want (tok-1, mm-u1, true)", tok, mmUID, ok)
	}

	// Token rotation must remove old token from the secondary index.
	cache.Set("u1", "tok-2", "mm-u1")
	if _, _, ok := cache.LookupByToken("tok-1"); ok {
		t.Fatal("expected rotated-out tok-1 to be removed from LookupByToken index")
	}
	if uid, mmUID, ok := cache.LookupByToken("tok-2"); !ok || uid != "u1" || mmUID != "mm-u1" {
		t.Fatalf("LookupByToken(tok-2) = (%q, %q, %v), want (u1, mm-u1, true)", uid, mmUID, ok)
	}

	// Explicit invalidation must remove from both primary map and token index.
	cache.Invalidate("u1")
	if _, _, ok := cache.Get("u1"); ok {
		t.Fatal("expected invalidated uid to be absent from Get")
	}
	if _, _, ok := cache.LookupByToken("tok-2"); ok {
		t.Fatal("expected invalidated token to be absent from LookupByToken")
	}

	// Expiry must invalidate both Get and LookupByToken.
	cache.Set("u-exp", "tok-exp", "mm-exp")
	advance(mmCredsCacheTTL + time.Second)
	if _, _, ok := cache.LookupByToken("tok-exp"); ok {
		t.Fatal("expected expired token to miss LookupByToken")
	}
	if _, _, ok := cache.Get("u-exp"); ok {
		t.Fatal("expected expired uid to miss Get")
	}

	// Capacity eviction at realistic production scale (mmCredsCacheMax) must keep token index in sync.
	evictCache := NewMMCredsCache(clock)
	for i := 0; i < mmCredsCacheMax; i++ {
		evictCache.Set(fmt.Sprintf("uid-%d", i), fmt.Sprintf("tok-%d", i), fmt.Sprintf("mm-%d", i))
	}
	evictCache.Set("uid-overflow", "tok-overflow", "mm-overflow")

	if _, _, ok := evictCache.Get("uid-0"); ok {
		t.Fatal("expected oldest entry uid-0 to be evicted from Get")
	}
	if _, _, ok := evictCache.LookupByToken("tok-0"); ok {
		t.Fatal("expected oldest token tok-0 to be evicted from LookupByToken index")
	}
	if uid, mmUID, ok := evictCache.LookupByToken("tok-1"); !ok || uid != "uid-1" || mmUID != "mm-1" {
		t.Fatalf("expected uid-1 to remain after single eviction, got (%q, %q, %v)", uid, mmUID, ok)
	}
	if uid, mmUID, ok := evictCache.LookupByToken("tok-overflow"); !ok || uid != "uid-overflow" || mmUID != "mm-overflow" {
		t.Fatalf("expected overflow entry to be indexed, got (%q, %q, %v)", uid, mmUID, ok)
	}

	// Invalidating and re-setting the first UID must move it to the back of the FIFO queue
	// so the next overflow evicts the second UID instead of the re-set first UID.
	resetCache := NewMMCredsCache(clock)
	for i := 0; i < mmCredsCacheMax; i++ {
		resetCache.Set(fmt.Sprintf("uid-%d", i), fmt.Sprintf("tok-%d", i), fmt.Sprintf("mm-%d", i))
	}
	resetCache.Invalidate("uid-0")
	resetCache.Set("uid-0", "tok-0-reset", "mm-0")
	resetCache.Set("uid-overflow", "tok-overflow", "mm-overflow")

	if uid, mmUID, ok := resetCache.LookupByToken("tok-0-reset"); !ok || uid != "uid-0" || mmUID != "mm-0" {
		t.Fatalf("expected re-set uid-0 to survive eviction, got (%q, %q, %v)", uid, mmUID, ok)
	}
	if _, _, ok := resetCache.Get("uid-1"); ok {
		t.Fatal("expected uid-1 to be evicted after uid-0 was invalidated and re-set")
	}
	if _, _, ok := resetCache.LookupByToken("tok-1"); ok {
		t.Fatal("expected tok-1 to be evicted from LookupByToken index")
	}

	// Refreshing/re-inserting across queue compaction (> 2*mmCredsCacheMax order entries)
	// must also keep the refreshed UID at the back of the compacted FIFO queue.
	compactCache := NewMMCredsCache(clock)
	for i := 0; i < mmCredsCacheMax; i++ {
		compactCache.Set(fmt.Sprintf("uid-%d", i), fmt.Sprintf("tok-%d", i), fmt.Sprintf("mm-%d", i))
	}
	for r := 0; r <= mmCredsCacheMax; r++ {
		compactCache.Invalidate("uid-0")
		compactCache.Set("uid-0", fmt.Sprintf("tok-0-r%d", r), "mm-0")
	}
	compactCache.Set("uid-overflow", "tok-overflow", "mm-overflow")

	lastTok := fmt.Sprintf("tok-0-r%d", mmCredsCacheMax)
	if uid, mmUID, ok := compactCache.LookupByToken(lastTok); !ok || uid != "uid-0" || mmUID != "mm-0" {
		t.Fatalf("expected uid-0 refreshed across compaction to survive eviction, got (%q, %q, %v)", uid, mmUID, ok)
	}
	if _, _, ok := compactCache.Get("uid-1"); ok {
		t.Fatal("expected uid-1 to be evicted after uid-0 was re-inserted across compaction")
	}
	if _, _, ok := compactCache.LookupByToken("tok-1"); ok {
		t.Fatal("expected tok-1 to be evicted from LookupByToken index after compaction")
	}

	// Concurrent Set / Get / LookupByToken / Invalidate under -race.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			uid := fmt.Sprintf("conc-%d", id)
			for i := 0; i < 50; i++ {
				tok := fmt.Sprintf("conc-tok-%d-%d", id, i)
				cache.Set(uid, tok, "mm-"+uid)
				_, _, _ = cache.LookupByToken(tok)
				_, _, _ = cache.Get(uid)
				if i%7 == 0 {
					cache.Invalidate(uid)
				}
			}
		}(g)
	}
	wg.Wait()
}

package broker

import (
	"context"
	"fmt"
	"sync"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/pgstore"
)

type CachedHouseModelResolver struct {
	mu         sync.Mutex
	store      pgstore.StateReader
	ttlMs      int64
	now        func() int64
	onError    func(error)
	fallback   ResolvedHouseModel
	cached     *ResolvedHouseModel
	resolvedAt int64
}

func NewCachedHouseModelResolver(store pgstore.StateReader, ttlMs int64, now func() int64, onError func(error)) *CachedHouseModelResolver {
	if ttlMs <= 0 {
		ttlMs = 60000
	}
	fallback := ResolveHouseModel(DefaultHouseModelRef)
	if fallback == nil {
		panic("compiled default free-tier model ref is not in the catalog")
	}
	return &CachedHouseModelResolver{
		store:    store,
		ttlMs:    ttlMs,
		now:      now,
		onError:  onError,
		fallback: *fallback,
	}
}

func (r *CachedHouseModelResolver) Resolve(ctx context.Context) (*ResolvedHouseModel, error) {
	at := r.now()
	r.mu.Lock()
	if r.cached != nil && at-r.resolvedAt < r.ttlMs {
		cp := *r.cached
		r.mu.Unlock()
		return &cp, nil
	}
	r.mu.Unlock()

	cfg, err := r.store.GetPlatformModelConfig(ctx)
	if err != nil {
		if r.onError != nil {
			r.onError(err)
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.cached != nil {
			cp := *r.cached
			return &cp, nil
		}
		cp := r.fallback
		return &cp, nil
	}

	val := r.fallback
	if cfg != nil {
		if resolved := ResolveHouseModel(cfg.FreeTierModelRef); resolved != nil {
			val = *resolved
		} else if r.onError != nil {
			r.onError(fmt.Errorf("platformConfig/models freeTierModelRef is not a catalog ref: %q — serving %s", cfg.FreeTierModelRef, DefaultHouseModelRef))
		}
	}

	r.mu.Lock()
	r.cached = &val
	r.resolvedAt = at
	r.mu.Unlock()
	cp := val
	return &cp, nil
}

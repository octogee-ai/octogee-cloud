package broker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"math"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/pgstore"
)

const (
	defaultSpendLeaseTTL   = 3 * time.Minute
	defaultMeteringHoldTTL = 5 * time.Minute
	spendLeaseEpsilon      = 1e-12
)

// SpendLeaseStore coordinates in-flight spend reservations and metering holds
// across llm-broker replicas. Passing ttl <= 0 to SetMeteringHold clears any
// active hold for ownerID.
type SpendLeaseStore interface {
	Ready(context.Context) error
	Reserve(ctx context.Context, key string, amountUsd float64, limit pgstore.SpendLimit, ttl time.Duration) (leaseID string, reserved bool, err error)
	ReservedUsd(ctx context.Context, key string) (float64, error)
	Release(ctx context.Context, leaseID string) error
	SetMeteringHold(ctx context.Context, ownerID string, ttl time.Duration) error
	HasMeteringHold(ctx context.Context, ownerID string) (bool, error)
}

type inMemoryLease struct {
	key         string
	amountUsd   float64
	expiresAtMs int64
}

type InMemorySpendLeaseStore struct {
	mu     sync.Mutex
	now    func() int64
	leases map[string]inMemoryLease
	byKey  map[string]map[string]struct{}
	holds  map[string]int64
}

func NewInMemorySpendLeaseStore(now func() int64) *InMemorySpendLeaseStore {
	if now == nil {
		now = func() int64 { return time.Now().UnixMilli() }
	}
	return &InMemorySpendLeaseStore{
		now:    now,
		leases: make(map[string]inMemoryLease),
		byKey:  make(map[string]map[string]struct{}),
		holds:  make(map[string]int64),
	}
}

func leaseTTLMillis(ttl time.Duration) int64 {
	ms := ttl.Milliseconds()
	if ms < 1 {
		return 1
	}
	return ms
}

func newSpendLeaseID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func (s *InMemorySpendLeaseStore) Ready(context.Context) error { return nil }

func validateLeaseReservation(key string, amountUsd float64, ttl time.Duration) error {
	if key == "" {
		return errors.New("spend lease key must not be empty")
	}
	if math.IsNaN(amountUsd) || math.IsInf(amountUsd, 0) || amountUsd < 0 {
		return errors.New("spend lease amount must be a finite non-negative number")
	}
	if ttl <= 0 {
		return errors.New("spend lease ttl must be positive")
	}
	return nil
}

func (s *InMemorySpendLeaseStore) Reserve(_ context.Context, key string, amountUsd float64, limit pgstore.SpendLimit, ttl time.Duration) (string, bool, error) {
	if err := validateLeaseReservation(key, amountUsd, ttl); err != nil {
		return "", false, err
	}
	if limit == nil {
		return "", false, errors.New("spend lease limit callback must not be nil")
	}
	if amountUsd == 0 {
		return "", true, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	limitUsd, err := limit(nil)
	if err != nil {
		return "", false, err
	}
	if math.IsNaN(limitUsd) || math.IsInf(limitUsd, 0) || limitUsd < 0 {
		return "", false, errors.New("spend lease limit must be a finite non-negative number")
	}
	if limitUsd <= 0 {
		return "", false, nil
	}

	nowMs := s.now()
	var active float64
	if ids := s.byKey[key]; len(ids) > 0 {
		for id := range ids {
			entry, ok := s.leases[id]
			if !ok || entry.expiresAtMs <= nowMs {
				delete(s.leases, id)
				delete(ids, id)
				continue
			}
			active += entry.amountUsd
		}
		if len(ids) == 0 {
			delete(s.byKey, key)
		}
	}

	if active+amountUsd > limitUsd+spendLeaseEpsilon {
		return "", false, nil
	}

	leaseID, err := newSpendLeaseID()
	if err != nil {
		return "", false, err
	}
	s.leases[leaseID] = inMemoryLease{
		key:         key,
		amountUsd:   amountUsd,
		expiresAtMs: nowMs + leaseTTLMillis(ttl),
	}
	ids := s.byKey[key]
	if ids == nil {
		ids = make(map[string]struct{})
		s.byKey[key] = ids
	}
	ids[leaseID] = struct{}{}
	return leaseID, true, nil
}

func (s *InMemorySpendLeaseStore) ReservedUsd(_ context.Context, key string) (float64, error) {
	if key == "" {
		return 0, errors.New("spend lease key must not be empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	nowMs := s.now()
	var active float64
	if ids := s.byKey[key]; len(ids) > 0 {
		for id := range ids {
			entry, ok := s.leases[id]
			if !ok || entry.expiresAtMs <= nowMs {
				delete(s.leases, id)
				delete(ids, id)
				continue
			}
			active += entry.amountUsd
		}
		if len(ids) == 0 {
			delete(s.byKey, key)
		}
	}
	return active, nil
}

func (s *InMemorySpendLeaseStore) Release(_ context.Context, leaseID string) error {
	if leaseID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.leases[leaseID]
	if !ok {
		return nil
	}
	delete(s.leases, leaseID)
	if ids := s.byKey[entry.key]; ids != nil {
		delete(ids, leaseID)
		if len(ids) == 0 {
			delete(s.byKey, entry.key)
		}
	}
	return nil
}

func (s *InMemorySpendLeaseStore) SetMeteringHold(_ context.Context, ownerID string, ttl time.Duration) error {
	if ownerID == "" {
		return errors.New("metering hold owner id must not be empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ttl <= 0 {
		delete(s.holds, ownerID)
		return nil
	}
	expiresAtMs := s.now() + leaseTTLMillis(ttl)
	if existing, ok := s.holds[ownerID]; !ok || expiresAtMs > existing {
		s.holds[ownerID] = expiresAtMs
	}
	return nil
}

func (s *InMemorySpendLeaseStore) HasMeteringHold(_ context.Context, ownerID string) (bool, error) {
	if ownerID == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	expiresAtMs, ok := s.holds[ownerID]
	if !ok {
		return false, nil
	}
	if expiresAtMs <= s.now() {
		delete(s.holds, ownerID)
		return false, nil
	}
	return true, nil
}

package turncap

import (
	"crypto/ed25519"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	coreturncap "github.com/octogee-ai/octogee-cloud/core/go/turncap"
)

const (
	defaultTurnIdleTTL        = 15 * time.Minute
	defaultRegistryMaxEntries = 1024
	maxLoopbackBodyBytes      = 16 << 10
)

var (
	ErrTurnNotFound     = errors.New("attested turn not found")
	ErrTurnMismatch     = errors.New("turn capability lookup mismatch")
	ErrTurnConflict     = errors.New("turn identity conflict")
	ErrTurnFinalized    = errors.New("attested turn already finalized")
	ErrSignerConfigured = errors.New("turn capability signer not configured")
)

// TurnRecord holds gateway-edge-attested turn metadata.
// Fields must originate solely from trusted gateway-edge ingress or broker attestation.
type TurnRecord struct {
	WorkspaceID             string
	AgentID                 string
	ActorUID                string
	ActorMattermostUserID   string
	IsOwner                 bool
	ChannelID               string
	TurnID                  string
	RunID                   string
	NativeSessionKey        string
	NativeInputPostID       string
	FailedLookupSessionKey  string
	FailedLookupInputPostID string
	TaintClass              coreturncap.TaintClass
}

// RegistryConfig configures an in-memory bounded TurnRegistry.
type RegistryConfig struct {
	GatewayID  string
	Signer     *coreturncap.Signer
	TTL        time.Duration
	MaxEntries int
	Now        func() time.Time
}

type turnEntry struct {
	nativeOnly      bool // a conventional activity start independently permits the legacy lookup
	nativeExpiresAt time.Time
	record          TurnRecord
	expiresAt       time.Time
	seq             uint64
}

type turnSlot struct {
	runs                map[string]*turnEntry
	hadIdentityConflict bool
	escalatedTaint      coreturncap.TaintClass
}

// Registry stores gateway-edge-attested active turns and mints short-lived
// Ed25519 capability tokens on demand.
type Registry struct {
	mu             sync.Mutex
	gatewayID      string
	signer         *coreturncap.Signer
	ttl            time.Duration
	maxEntries     int
	now            func() time.Time
	seq            uint64
	entries        map[string]*turnSlot
	finalized      map[string]struct{}
	finalizedOrder []string
	pendingNative  map[string]pendingNativeStart
	subagentRoot   map[string]string
	subagentOrder  []string
}

// NewRegistry constructs a bounded thread-safe TurnRegistry.
// cfg.TTL configures the idle turn entry expiration window independently of
// the minted token lifetime (coreturncap.MaxTTL).
func NewRegistry(cfg RegistryConfig) *Registry {
	ttl := cfg.TTL
	if ttl <= 0 {
		ttl = defaultTurnIdleTTL
	}
	maxEntries := cfg.MaxEntries
	if maxEntries <= 0 {
		maxEntries = defaultRegistryMaxEntries
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Registry{
		gatewayID:    strings.TrimSpace(cfg.GatewayID),
		signer:       cfg.Signer,
		ttl:          ttl,
		maxEntries:   maxEntries,
		now:          now,
		entries:      make(map[string]*turnSlot),
		finalized:    make(map[string]struct{}),
		subagentRoot: make(map[string]string),
	}
}

// HasSigner reports whether an Ed25519 turn capability signing key is configured.
func (r *Registry) HasSigner() bool {
	return r != nil && r.signer != nil
}

// Verifier returns a local Ed25519 turn capability Verifier backed by the registry's signing key, or nil if unconfigured.
func (r *Registry) Verifier() *coreturncap.Verifier {
	if r == nil || r.signer == nil {
		return nil
	}
	pub := r.signer.PublicKey()
	v, err := coreturncap.NewVerifier(map[string]ed25519.PublicKey{r.signer.KeyID(): pub}, coreturncap.WithVerifierClock(r.now))
	if err != nil {
		return nil
	}
	return v
}

func turnKey(agentID, turnID string) string {
	return agentID + "\x00" + turnID
}

func finalizedKey(agentID, turnID, runID string) string {
	if runID == "" {
		return agentID + "\x00" + turnID
	}
	return agentID + "\x00" + turnID + "\x00" + runID
}

func validateRecord(rec TurnRecord) error {
	if strings.TrimSpace(rec.WorkspaceID) == "" ||
		strings.TrimSpace(rec.AgentID) == "" ||
		strings.TrimSpace(rec.ActorUID) == "" ||
		strings.TrimSpace(rec.ChannelID) == "" ||
		strings.TrimSpace(rec.TurnID) == "" {
		return coreturncap.ErrInvalidClaims
	}
	if !coreturncap.ValidTaintClass(rec.TaintClass) {
		return coreturncap.ErrInvalidClaims
	}
	if rec.IsOwner && rec.TaintClass == coreturncap.TaintCollaborator {
		return coreturncap.ErrInvalidClaims
	}
	if !rec.IsOwner && rec.TaintClass == coreturncap.TaintTrustedOwner {
		return coreturncap.ErrInvalidClaims
	}
	return nil
}

func (r *Registry) pruneLocked(now time.Time) {
	for k, slot := range r.entries {
		for runID, e := range slot.runs {
			if !e.expiresAt.After(now) {
				e.nativeOnly = true
			}
			if !e.nativeExpiresAt.After(now) {
				e.record.NativeSessionKey, e.record.NativeInputPostID = "", ""
				if e.nativeOnly {
					delete(slot.runs, runID)
				}
			}
		}
		if len(slot.runs) == 0 {
			delete(r.entries, k)
		}
	}
}

func (r *Registry) activeRunCountLocked() int {
	total := 0
	for _, slot := range r.entries {
		total += len(slot.runs)
	}
	return total
}

func (r *Registry) evictOldestLocked() {
	var oldestKey string
	var oldestRun string
	var oldestSeq uint64
	first := true
	for k, slot := range r.entries {
		for runID, e := range slot.runs {
			if first || e.seq < oldestSeq {
				first = false
				oldestKey = k
				oldestRun = runID
				oldestSeq = e.seq
			}
		}
	}
	if !first {
		if slot := r.entries[oldestKey]; slot != nil {
			delete(slot.runs, oldestRun)
			if len(slot.runs) == 0 {
				delete(r.entries, oldestKey)
			}
		}
	}
}

// RecordTurn registers an attested active turn run. Re-recording the same (agentId, turnId, runId)
// requires identical core identity and preserves monotonic taint escalation. Distinct active runs
// in the same (agentId, turnId) thread are tracked independently so overlapping runs cannot
// overwrite one another or downgrade taint.
func (r *Registry) RecordTurn(rec TurnRecord) error {
	if r == nil {
		return ErrSignerConfigured
	}
	if err := validateRecord(rec); err != nil {
		return err
	}
	rec.RunID = strings.TrimSpace(rec.RunID)
	now := r.now().UTC()
	key := turnKey(rec.AgentID, rec.TurnID)
	finKey := finalizedKey(rec.AgentID, rec.TurnID, rec.RunID)

	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked(now)

	if _, done := r.finalized[finKey]; done {
		return ErrTurnFinalized
	}
	if rec.NativeSessionKey != "" {
		if _, done := r.finalized[nativeKey(rec)]; done {
			return ErrTurnFinalized
		}
	}

	hadConflict := false
	var inheritedTaint coreturncap.TaintClass
	slot := r.entries[key]
	if slot != nil {
		hadConflict = slot.hadIdentityConflict
		inheritedTaint = slot.escalatedTaint
		if existing, ok := slot.runs[rec.RunID]; ok {
			if existing.record.WorkspaceID != rec.WorkspaceID ||
				existing.record.ChannelID != rec.ChannelID ||
				existing.record.IsOwner != rec.IsOwner {
				return ErrTurnConflict
			}
			if (existing.record.NativeSessionKey != "" || rec.NativeSessionKey != "") && existing.record.ActorMattermostUserID != rec.ActorMattermostUserID ||
				existing.record.NativeSessionKey != "" && rec.NativeSessionKey != "" && (existing.record.NativeSessionKey != rec.NativeSessionKey || existing.record.NativeInputPostID != rec.NativeInputPostID) {
				return ErrTurnConflict
			}
			if existing.record.ActorUID != rec.ActorUID && !matchesFailedLookup(existing.record, rec) && !matchesFailedLookup(rec, existing.record) {
				return ErrTurnConflict
			}
			escalated, err := coreturncap.EscalateTaint(existing.record.TaintClass, rec.TaintClass)
			if err != nil {
				return err
			}
			if inheritedTaint != "" {
				if merged, err := coreturncap.EscalateTaint(escalated, inheritedTaint); err == nil {
					escalated = merged
				}
			}
			if rec.FailedLookupSessionKey == "" {
				existing.record.FailedLookupSessionKey, existing.record.FailedLookupInputPostID = "", ""
			}
			if rec.NativeSessionKey != "" {
				existing.record.ActorUID = rec.ActorUID
				existing.record.NativeSessionKey, existing.record.NativeInputPostID = rec.NativeSessionKey, rec.NativeInputPostID
				existing.nativeExpiresAt = now.Add(r.ttl)
			} else {
				existing.nativeOnly = false
				existing.expiresAt = now.Add(r.ttl)
			}
			existing.record.TaintClass = escalated
			if existing.record.ActorMattermostUserID == "" && rec.ActorMattermostUserID != "" {
				existing.record.ActorMattermostUserID = rec.ActorMattermostUserID
			}
			r.seq++
			existing.seq = r.seq
			return nil
		}
		for _, other := range slot.runs {
			if other.record.WorkspaceID != rec.WorkspaceID || other.record.ChannelID != rec.ChannelID {
				return ErrTurnConflict
			}
			if other.record.ActorUID != rec.ActorUID || other.record.IsOwner != rec.IsOwner {
				hadConflict = true
			}
		}
	}

	if inheritedTaint != "" {
		if merged, err := coreturncap.EscalateTaint(rec.TaintClass, inheritedTaint); err == nil {
			rec.TaintClass = merged
		}
	}

	for r.activeRunCountLocked() >= r.maxEntries {
		r.evictOldestLocked()
	}
	slot = r.entries[key]
	if slot == nil {
		slot = &turnSlot{runs: make(map[string]*turnEntry)}
		r.entries[key] = slot
	}
	if hadConflict {
		slot.hadIdentityConflict = true
	}
	if inheritedTaint != "" {
		if slot.escalatedTaint == "" {
			slot.escalatedTaint = inheritedTaint
		} else if merged, err := coreturncap.EscalateTaint(slot.escalatedTaint, inheritedTaint); err == nil {
			slot.escalatedTaint = merged
		}
	}
	r.seq++
	entry := &turnEntry{record: rec, seq: r.seq, nativeOnly: rec.NativeSessionKey != ""}
	if entry.nativeOnly {
		entry.nativeExpiresAt = now.Add(r.ttl)
	} else {
		entry.expiresAt = now.Add(r.ttl)
	}
	slot.runs[rec.RunID] = entry
	return nil
}

func (r *Registry) resolveRootRunLocked(agentID, turnID, runID string) string {
	if runID == "" || len(r.subagentRoot) == 0 {
		return runID
	}
	cur := runID
	for range 16 {
		next, ok := r.subagentRoot[finalizedKey(agentID, turnID, cur)]
		if !ok || next == "" || next == cur {
			break
		}
		cur = next
	}
	return cur
}

// RegisterSubagentRun maps a verified child or nested subagent runId to its
// root runId in (agentId, turnId) only when the root run is active, matches the
// verified sender attribution, and childRunID is not already bound to another root.
func (r *Registry) RegisterSubagentRun(agentID, turnID, childRunID, parentRunID, senderMM string) bool {
	if r == nil {
		return false
	}
	agentID = strings.TrimSpace(agentID)
	turnID = strings.TrimSpace(turnID)
	childRunID = strings.TrimSpace(childRunID)
	parentRunID = strings.TrimSpace(parentRunID)
	senderMM = strings.TrimSpace(senderMM)
	if agentID == "" || turnID == "" || childRunID == "" || parentRunID == "" || childRunID == parentRunID {
		return false
	}
	now := r.now().UTC()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked(now)
	if r.subagentRoot == nil {
		r.subagentRoot = make(map[string]string)
	}
	root := r.resolveRootRunLocked(agentID, turnID, parentRunID)
	k := finalizedKey(agentID, turnID, childRunID)
	if existing, exists := r.subagentRoot[k]; exists {
		return existing == root
	}
	slot := r.entries[turnKey(agentID, turnID)]
	if slot == nil {
		return false
	}
	rootEntry, ok := slot.runs[root]
	if !ok {
		return false
	}
	if rootEntry.record.ActorMattermostUserID != "" {
		if senderMM == "" || senderMM != rootEntry.record.ActorMattermostUserID {
			return false
		}
	} else if rootEntry.record.IsOwner && senderMM != "" {
		return false
	}
	maxLinks := r.maxEntries * 4
	if maxLinks <= 0 {
		maxLinks = defaultRegistryMaxEntries * 4
	}
	for len(r.subagentRoot) >= maxLinks && len(r.subagentOrder) > 0 {
		oldest := r.subagentOrder[0]
		r.subagentOrder[0] = ""
		r.subagentOrder = r.subagentOrder[1:]
		delete(r.subagentRoot, oldest)
	}
	if len(r.subagentOrder) == 0 && cap(r.subagentOrder) > maxLinks {
		r.subagentOrder = nil
	}
	r.subagentRoot[k] = root
	r.subagentOrder = append(r.subagentOrder, k)
	return true
}

// TouchTurn renews the idle expiration of an active attested turn on verified activity.
func (r *Registry) TouchTurn(agentID, turnID string) bool {
	return r.TouchTurnForRun(agentID, turnID, "")
}

// TouchTurnForRun renews the idle expiration of an active attested turn for a specific run
// (resolving nested subagent runs to their registered root run).
func (r *Registry) TouchTurnForRun(agentID, turnID, runID string) bool {
	if r == nil {
		return false
	}
	agentID = strings.TrimSpace(agentID)
	turnID = strings.TrimSpace(turnID)
	runID = strings.TrimSpace(runID)
	if agentID == "" || turnID == "" {
		return false
	}
	now := r.now().UTC()

	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked(now)

	effectiveRunID := r.resolveRootRunLocked(agentID, turnID, runID)
	if _, done := r.finalized[finalizedKey(agentID, turnID, effectiveRunID)]; done {
		return false
	}

	slot, ok := r.entries[turnKey(agentID, turnID)]
	if !ok || len(slot.runs) == 0 {
		return false
	}
	if effectiveRunID == "" {
		for _, entry := range slot.runs {
			entry.expiresAt = now.Add(r.ttl)
			r.seq++
			entry.seq = r.seq
		}
		return true
	}
	entry, ok := slot.runs[effectiveRunID]
	if !ok {
		return false
	}
	entry.expiresAt = now.Add(r.ttl)
	r.seq++
	entry.seq = r.seq
	return true
}

func (r *Registry) markFinalizedLocked(key string) {
	if r.finalized == nil {
		r.finalized = make(map[string]struct{})
	}
	if _, exists := r.finalized[key]; exists {
		return
	}
	maxFinalized := r.maxEntries * 4
	if maxFinalized <= 0 {
		maxFinalized = defaultRegistryMaxEntries * 4
	}
	for len(r.finalized) >= maxFinalized && len(r.finalizedOrder) > 0 {
		oldest := r.finalizedOrder[0]
		r.finalizedOrder[0] = ""
		r.finalizedOrder = r.finalizedOrder[1:]
		delete(r.finalized, oldest)
	}
	if len(r.finalizedOrder) == 0 && cap(r.finalizedOrder) > maxFinalized {
		r.finalizedOrder = nil
	}
	r.finalized[key] = struct{}{}
	r.finalizedOrder = append(r.finalizedOrder, key)
}

// IsFinalized reports whether the turn has already received its terminal event.
func (r *Registry) IsFinalized(agentID, turnID string) bool {
	return r.IsFinalizedRun(agentID, turnID, "")
}

// IsFinalizedRun reports whether a specific run in the turn has already finalized.
func (r *Registry) IsFinalizedRun(agentID, turnID, runID string) bool {
	if r == nil {
		return false
	}
	agentID = strings.TrimSpace(agentID)
	turnID = strings.TrimSpace(turnID)
	runID = strings.TrimSpace(runID)
	if agentID == "" || turnID == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	_, done := r.finalized[finalizedKey(agentID, turnID, runID)]
	return done
}

// RemoveTurn removes a turn entry when its terminal event is processed and
// records a tombstone preventing subsequent re-recording of that turn.
func (r *Registry) RemoveTurn(agentID, turnID string) bool {
	return r.RemoveTurnForRun(agentID, turnID, "")
}

// RemoveTurnForRun removes an active turn entry if it belongs to runID and records
// a run-scoped tombstone so later or concurrent runs in the same thread are unaffected.
func (r *Registry) RemoveTurnForRun(agentID, turnID, runID string) bool {
	if r == nil {
		return false
	}
	agentID = strings.TrimSpace(agentID)
	turnID = strings.TrimSpace(turnID)
	runID = strings.TrimSpace(runID)
	if agentID == "" || turnID == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.removeLocked(agentID, turnID, runID)
}

func (r *Registry) removeLocked(agentID, turnID, runID string) bool {
	key := turnKey(agentID, turnID)
	r.markFinalizedLocked(finalizedKey(agentID, turnID, runID))
	slot, existed := r.entries[key]
	if !existed {
		return false
	}
	if runID == "" {
		delete(r.entries, key)
		return len(slot.runs) > 0
	}
	if _, ok := slot.runs[runID]; !ok {
		return false
	}
	delete(slot.runs, runID)
	if len(slot.runs) == 0 {
		delete(r.entries, key)
	}
	return true
}

// EscalateTaint monotonically upgrades the taint class of an active turn.
// Attempts to downgrade an active turn's taint class are ignored and return the current class.
func (r *Registry) EscalateTaint(agentID, turnID string, next coreturncap.TaintClass) (coreturncap.TaintClass, error) {
	return r.EscalateTaintForRun(agentID, turnID, "", next)
}

func (r *Registry) findActiveSlotForRunLocked(agentID, runID string) *turnSlot {
	if runID == "" {
		return nil
	}
	prefix := agentID + "\x00"
	for k, slot := range r.entries {
		if !strings.HasPrefix(k, prefix) || len(slot.runs) == 0 {
			continue
		}
		slotTurnID := k[len(prefix):]
		rootRunID := r.resolveRootRunLocked(agentID, slotTurnID, runID)
		if _, ok := slot.runs[rootRunID]; ok {
			return slot
		}
	}
	return nil
}

// EscalateTaintForRun monotonically upgrades the taint class of an active turn identified
// by (agentID, turnID) or, when turnID is absent/unmatched and runID is provided, by resolving
// runID (including registered child subagent runs) to its active root turn slot.
func (r *Registry) EscalateTaintForRun(agentID, turnID, runID string, next coreturncap.TaintClass) (coreturncap.TaintClass, error) {
	if r == nil {
		return "", ErrSignerConfigured
	}
	if !coreturncap.ValidTaintClass(next) {
		return "", coreturncap.ErrInvalidClaims
	}
	agentID = strings.TrimSpace(agentID)
	turnID = strings.TrimSpace(turnID)
	runID = strings.TrimSpace(runID)
	if agentID == "" || (turnID == "" && runID == "") {
		return "", ErrTurnNotFound
	}
	now := r.now().UTC()

	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked(now)

	var slot *turnSlot
	if turnID != "" {
		if s, ok := r.entries[turnKey(agentID, turnID)]; ok && len(s.runs) > 0 {
			slot = s
		}
	}
	if slot == nil && runID != "" {
		slot = r.findActiveSlotForRunLocked(agentID, runID)
	}
	if slot == nil || len(slot.runs) == 0 {
		return "", ErrTurnNotFound
	}
	var highest coreturncap.TaintClass
	if slot.escalatedTaint == "" {
		slot.escalatedTaint = next
	} else if merged, err := coreturncap.EscalateTaint(slot.escalatedTaint, next); err == nil {
		slot.escalatedTaint = merged
	}
	for _, entry := range slot.runs {
		escalated, err := coreturncap.EscalateTaint(entry.record.TaintClass, slot.escalatedTaint)
		if err != nil {
			return "", err
		}
		entry.record.TaintClass = escalated
		if !entry.nativeOnly {
			entry.expiresAt = now.Add(r.ttl)
		}
		if entry.record.NativeSessionKey != "" && entry.nativeExpiresAt.After(now) {
			entry.nativeExpiresAt = now.Add(r.ttl)
		}
		r.seq++
		entry.seq = r.seq
		if highest == "" {
			highest = escalated
		} else if merged, err := coreturncap.EscalateTaint(highest, escalated); err == nil {
			highest = merged
		}
	}
	return highest, nil
}

// MintForTurn signs a fresh Ed25519 capability token for an attested active turn
// without an explicit runId. When runs with differing identities overlap (or overlapped
// in the active slot), unkeyed minting fails closed with ErrTurnConflict.
func (r *Registry) MintForTurn(agentID, channelID, turnID string) (string, coreturncap.Claims, error) {
	return r.MintForTurnRun(agentID, channelID, turnID, "")
}

// MintForTurnRun signs a fresh Ed25519 capability token for an attested active turn.
// When runID is provided, it resolves subagent chains to the registered root run and
// mints strictly from that run's record (refusing with ErrTurnNotFound if absent).
func (r *Registry) MintForTurnRun(agentID, channelID, turnID, runID string) (string, coreturncap.Claims, error) {
	if r == nil || r.signer == nil || r.gatewayID == "" {
		return "", coreturncap.Claims{}, ErrSignerConfigured
	}
	agentID = strings.TrimSpace(agentID)
	channelID = strings.TrimSpace(channelID)
	turnID = strings.TrimSpace(turnID)
	runID = strings.TrimSpace(runID)
	if agentID == "" || channelID == "" || turnID == "" {
		return "", coreturncap.Claims{}, ErrTurnNotFound
	}
	now := r.now().UTC()

	r.mu.Lock()
	r.pruneLocked(now)
	if runID != "" {
		rootRunID := r.resolveRootRunLocked(agentID, turnID, runID)
		if _, done := r.finalized[finalizedKey(agentID, turnID, rootRunID)]; done {
			r.mu.Unlock()
			return "", coreturncap.Claims{}, ErrTurnFinalized
		}
	} else if _, done := r.finalized[finalizedKey(agentID, turnID, "")]; done {
		r.mu.Unlock()
		return "", coreturncap.Claims{}, ErrTurnFinalized
	}
	slot, ok := r.entries[turnKey(agentID, turnID)]
	if !ok || len(slot.runs) == 0 {
		r.mu.Unlock()
		return "", coreturncap.Claims{}, ErrTurnNotFound
	}

	var merged TurnRecord
	if runID != "" {
		rootRunID := r.resolveRootRunLocked(agentID, turnID, runID)
		entry, exists := slot.runs[rootRunID]
		if !exists || entry.nativeOnly {
			r.mu.Unlock()
			return "", coreturncap.Claims{}, ErrTurnNotFound
		}
		if entry.record.ChannelID != channelID {
			r.mu.Unlock()
			return "", coreturncap.Claims{}, ErrTurnMismatch
		}
		merged = entry.record
		entry.expiresAt = now.Add(r.ttl)
		r.seq++
		entry.seq = r.seq
	} else {
		if slot.hadIdentityConflict {
			r.mu.Unlock()
			return "", coreturncap.Claims{}, ErrTurnConflict
		}
		first := true
		for _, entry := range slot.runs {
			if entry.nativeOnly {
				continue
			}
			if first {
				merged = entry.record
				first = false
				continue
			}
			if entry.record.WorkspaceID != merged.WorkspaceID ||
				entry.record.ActorUID != merged.ActorUID ||
				entry.record.ChannelID != merged.ChannelID ||
				entry.record.IsOwner != merged.IsOwner {
				slot.hadIdentityConflict = true
				r.mu.Unlock()
				return "", coreturncap.Claims{}, ErrTurnConflict
			}
			escalated, err := coreturncap.EscalateTaint(merged.TaintClass, entry.record.TaintClass)
			if err != nil {
				r.mu.Unlock()
				return "", coreturncap.Claims{}, err
			}
			merged.TaintClass = escalated
			if merged.ActorMattermostUserID == "" && entry.record.ActorMattermostUserID != "" {
				merged.ActorMattermostUserID = entry.record.ActorMattermostUserID
			}
		}
		if first {
			r.mu.Unlock()
			return "", coreturncap.Claims{}, ErrTurnNotFound
		}
		if merged.ChannelID != channelID {
			r.mu.Unlock()
			return "", coreturncap.Claims{}, ErrTurnMismatch
		}
		for _, entry := range slot.runs {
			if entry.nativeOnly {
				continue
			}
			entry.expiresAt = now.Add(r.ttl)
			r.seq++
			entry.seq = r.seq
		}
	}
	r.mu.Unlock()

	return r.sign(merged)
}

func (r *Registry) sign(merged TurnRecord) (string, coreturncap.Claims, error) {
	return r.signer.Mint(coreturncap.Claims{
		GatewayID:             r.gatewayID,
		WorkspaceID:           merged.WorkspaceID,
		AgentID:               merged.AgentID,
		ActorUID:              merged.ActorUID,
		ActorMattermostUserID: merged.ActorMattermostUserID,
		IsOwner:               merged.IsOwner,
		ChannelID:             merged.ChannelID,
		TurnID:                merged.TurnID,
		TaintClass:            merged.TaintClass,
	})
}

// HandlerDeps configures the loopback HTTP handler for turn capability tokens.
type HandlerDeps struct {
	Registry     *Registry
	GatewayToken string
}

func isLoopbackRemoteAddr(remoteAddr string) bool {
	host := strings.TrimSpace(remoteAddr)
	if host == "" {
		return false
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func bearerMatches(authHeader, expected string) bool {
	expected = strings.TrimSpace(expected)
	if expected == "" {
		return false
	}
	const prefix = "Bearer "
	if !strings.HasPrefix(authHeader, prefix) {
		return false
	}
	got := strings.TrimSpace(authHeader[len(prefix):])
	if len(got) != len(expected) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// NewLoopbackHandler serves POST /token and POST /taint exclusively on loopback
// requests authenticated with Bearer <OPENCLAW_GATEWAY_TOKEN>.
func NewLoopbackHandler(deps HandlerDeps) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackRemoteAddr(r.RemoteAddr) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden"})
			return
		}
		if !bearerMatches(r.Header.Get("Authorization"), deps.GatewayToken) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden"})
			return
		}
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, maxLoopbackBodyBytes+1))
		if err != nil || len(raw) > maxLoopbackBodyBytes {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_request"})
			return
		}

		switch r.URL.Path {
		case "/token":
			// Only read lookup keys; never trust caller-supplied isOwner, actorUid, or taintClass.
			var req struct {
				AgentID    string `json:"agentId"`
				ChannelID  string `json:"channelId"`
				TurnID     string `json:"turnId"`
				RunID      string `json:"runId"`
				SessionKey string `json:"sessionKey"`
				SenderID   string `json:"senderId"`
			}
			if err := json.Unmarshal(raw, &req); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_request"})
				return
			}
			var token string
			var claims coreturncap.Claims
			if req.SessionKey != "" || req.SenderID != "" {
				var keys map[string]json.RawMessage
				if json.Unmarshal(raw, &keys) != nil || len(keys) != 5 || req.TurnID != "" {
					err = ErrTurnMismatch
				} else {
					token, claims, err = deps.Registry.mintNative(req.AgentID, req.ChannelID, req.RunID, req.SessionKey, req.SenderID)
				}
			} else {
				token, claims, err = deps.Registry.MintForTurnRun(req.AgentID, req.ChannelID, req.TurnID, req.RunID)
			}
			if err != nil {
				switch {
				case errors.Is(err, ErrSignerConfigured):
					writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "turn_capability_unavailable"})
				case errors.Is(err, ErrTurnNotFound):
					writeJSON(w, http.StatusForbidden, map[string]any{"error": "turn_not_found"})
				default:
					writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden"})
				}
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"token":      token,
				"expiresAt":  claims.ExpiresAt,
				"taintClass": claims.TaintClass,
			})
		case "/taint":
			if deps.Registry == nil || !deps.Registry.HasSigner() {
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "turn_capability_unavailable"})
				return
			}
			var req struct {
				AgentID    string `json:"agentId"`
				TurnID     string `json:"turnId"`
				RunID      string `json:"runId"`
				TaintClass string `json:"taintClass"`
			}
			if err := json.Unmarshal(raw, &req); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_request"})
				return
			}
			next := coreturncap.TaintClass(strings.TrimSpace(req.TaintClass))
			if !coreturncap.ValidTaintClass(next) {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_taint_class"})
				return
			}
			effective, err := deps.Registry.EscalateTaintForRun(req.AgentID, req.TurnID, req.RunID, next)
			if err != nil {
				switch {
				case errors.Is(err, ErrSignerConfigured):
					writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "turn_capability_unavailable"})
				case errors.Is(err, ErrTurnNotFound):
					writeJSON(w, http.StatusForbidden, map[string]any{"error": "turn_not_found"})
				default:
					writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden"})
				}
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"taintClass": effective,
			})
		default:
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "not_found"})
		}
	})
}

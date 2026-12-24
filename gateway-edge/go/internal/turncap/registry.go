package turncap

import (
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
	WorkspaceID           string
	AgentID               string
	ActorUID              string
	ActorMattermostUserID string
	IsOwner               bool
	ChannelID             string
	TurnID                string
	RunID                 string
	TaintClass            coreturncap.TaintClass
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
	record    TurnRecord
	expiresAt time.Time
	seq       uint64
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
	entries        map[string]*turnEntry
	finalized      map[string]struct{}
	finalizedOrder []string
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
		gatewayID:  strings.TrimSpace(cfg.GatewayID),
		signer:     cfg.Signer,
		ttl:        ttl,
		maxEntries: maxEntries,
		now:        now,
		entries:    make(map[string]*turnEntry),
		finalized:  make(map[string]struct{}),
	}
}

// HasSigner reports whether an Ed25519 turn capability signing key is configured.
func (r *Registry) HasSigner() bool {
	return r != nil && r.signer != nil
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
	for k, e := range r.entries {
		if !e.expiresAt.After(now) {
			delete(r.entries, k)
		}
	}
}

func (r *Registry) evictOldestLocked() {
	var oldestKey string
	var oldestSeq uint64
	first := true
	for k, e := range r.entries {
		if first || e.seq < oldestSeq {
			first = false
			oldestKey = k
			oldestSeq = e.seq
		}
	}
	if !first {
		delete(r.entries, oldestKey)
	}
}

// RecordTurn registers an attested active turn. Re-recording the same (agentId, turnId, runId)
// requires identical core identity and preserves monotonic taint escalation. Starting a new runId
// in the same thread supersedes the prior run entry without inheriting its taint or tombstone.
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

	if existing, ok := r.entries[key]; ok {
		if rec.RunID != "" && existing.record.RunID != "" && existing.record.RunID != rec.RunID {
			r.seq++
			r.entries[key] = &turnEntry{
				record:    rec,
				expiresAt: now.Add(r.ttl),
				seq:       r.seq,
			}
			return nil
		}
		if existing.record.WorkspaceID != rec.WorkspaceID ||
			existing.record.ActorUID != rec.ActorUID ||
			existing.record.ChannelID != rec.ChannelID ||
			existing.record.IsOwner != rec.IsOwner {
			return ErrTurnConflict
		}
		escalated, err := coreturncap.EscalateTaint(existing.record.TaintClass, rec.TaintClass)
		if err != nil {
			return err
		}
		existing.record.TaintClass = escalated
		if existing.record.ActorMattermostUserID == "" && rec.ActorMattermostUserID != "" {
			existing.record.ActorMattermostUserID = rec.ActorMattermostUserID
		}
		if existing.record.RunID == "" && rec.RunID != "" {
			existing.record.RunID = rec.RunID
		}
		existing.expiresAt = now.Add(r.ttl)
		r.seq++
		existing.seq = r.seq
		return nil
	}

	for len(r.entries) >= r.maxEntries {
		r.evictOldestLocked()
	}
	r.seq++
	r.entries[key] = &turnEntry{
		record:    rec,
		expiresAt: now.Add(r.ttl),
		seq:       r.seq,
	}
	return nil
}

// TouchTurn renews the idle expiration of an active attested turn on verified activity.
func (r *Registry) TouchTurn(agentID, turnID string) bool {
	return r.TouchTurnForRun(agentID, turnID, "")
}

// TouchTurnForRun renews the idle expiration of an active attested turn for a specific run.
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

	if _, done := r.finalized[finalizedKey(agentID, turnID, runID)]; done {
		return false
	}

	entry, ok := r.entries[turnKey(agentID, turnID)]
	if !ok {
		return false
	}
	if runID != "" && entry.record.RunID != "" && entry.record.RunID != runID {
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
// a run-scoped tombstone so later runs in the same thread are unaffected.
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
	key := turnKey(agentID, turnID)

	r.mu.Lock()
	defer r.mu.Unlock()
	r.markFinalizedLocked(finalizedKey(agentID, turnID, runID))
	existing, existed := r.entries[key]
	if !existed {
		return false
	}
	if runID != "" && existing.record.RunID != "" && existing.record.RunID != runID {
		return false
	}
	delete(r.entries, key)
	return true
}

// EscalateTaint monotonically upgrades the taint class of an active turn.
// Attempts to downgrade an active turn's taint class are ignored and return the current class.
func (r *Registry) EscalateTaint(agentID, turnID string, next coreturncap.TaintClass) (coreturncap.TaintClass, error) {
	if r == nil {
		return "", ErrSignerConfigured
	}
	if !coreturncap.ValidTaintClass(next) {
		return "", coreturncap.ErrInvalidClaims
	}
	agentID = strings.TrimSpace(agentID)
	turnID = strings.TrimSpace(turnID)
	if agentID == "" || turnID == "" {
		return "", ErrTurnNotFound
	}
	now := r.now().UTC()

	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked(now)

	entry, ok := r.entries[turnKey(agentID, turnID)]
	if !ok {
		return "", ErrTurnNotFound
	}
	escalated, err := coreturncap.EscalateTaint(entry.record.TaintClass, next)
	if err != nil {
		return "", err
	}
	entry.record.TaintClass = escalated
	entry.expiresAt = now.Add(r.ttl)
	r.seq++
	entry.seq = r.seq
	return escalated, nil
}

// MintForTurn signs a fresh Ed25519 capability token for an attested active turn
// and renews the active turn's idle expiration.
func (r *Registry) MintForTurn(agentID, channelID, turnID string) (string, coreturncap.Claims, error) {
	if r == nil || r.signer == nil || r.gatewayID == "" {
		return "", coreturncap.Claims{}, ErrSignerConfigured
	}
	agentID = strings.TrimSpace(agentID)
	channelID = strings.TrimSpace(channelID)
	turnID = strings.TrimSpace(turnID)
	if agentID == "" || channelID == "" || turnID == "" {
		return "", coreturncap.Claims{}, ErrTurnNotFound
	}
	now := r.now().UTC()

	r.mu.Lock()
	r.pruneLocked(now)
	entry, ok := r.entries[turnKey(agentID, turnID)]
	var rec TurnRecord
	var channelMatch bool
	if ok {
		rec = entry.record
		channelMatch = rec.ChannelID == channelID
		if channelMatch {
			entry.expiresAt = now.Add(r.ttl)
			r.seq++
			entry.seq = r.seq
		}
	}
	r.mu.Unlock()

	if !ok {
		return "", coreturncap.Claims{}, ErrTurnNotFound
	}
	if !channelMatch {
		return "", coreturncap.Claims{}, ErrTurnMismatch
	}
	return r.signer.Mint(coreturncap.Claims{
		GatewayID:             r.gatewayID,
		WorkspaceID:           rec.WorkspaceID,
		AgentID:               rec.AgentID,
		ActorUID:              rec.ActorUID,
		ActorMattermostUserID: rec.ActorMattermostUserID,
		IsOwner:               rec.IsOwner,
		ChannelID:             rec.ChannelID,
		TurnID:                rec.TurnID,
		TaintClass:            rec.TaintClass,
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
				AgentID   string `json:"agentId"`
				ChannelID string `json:"channelId"`
				TurnID    string `json:"turnId"`
			}
			if err := json.Unmarshal(raw, &req); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_request"})
				return
			}
			token, claims, err := deps.Registry.MintForTurn(req.AgentID, req.ChannelID, req.TurnID)
			if err != nil {
				if errors.Is(err, ErrSignerConfigured) {
					writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "turn_capability_unavailable"})
					return
				}
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden"})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"token":      token,
				"expiresAt":  claims.ExpiresAt,
				"taintClass": claims.TaintClass,
			})
		case "/taint":
			var req struct {
				AgentID    string `json:"agentId"`
				TurnID     string `json:"turnId"`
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
			effective, err := deps.Registry.EscalateTaint(req.AgentID, req.TurnID, next)
			if err != nil {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden"})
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

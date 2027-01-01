package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/k8sauth"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/leader"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/sleepdriver"
)

const (
	SleepControlAudience         = "octogee-fleet-sleep"
	DefaultSleepSSEKeepalive     = 15 * time.Second
	defaultSleepSSEWriteTimeout  = 10 * time.Second
	DefaultWakeTimeoutMs         = 15000
	MaxWakeTimeoutMs             = 30000
	DefaultWakeExecutionTimeout  = 60 * time.Second
	DefaultWakeTransitionLeaseMs = int64(90_000)
	DefaultSleepPrepLeaseMs      = int64(90_000)
	DefaultWakeThrashLimit       = 6
	DefaultWakeThrashWindow      = 5 * time.Minute
	DefaultMaxWakeWaiters        = 64
	MaxSleepActivityBatchSize    = 500
	maxFutureActivitySkewMs      = int64(5 * 60_000)
)

var DefaultSleepAllowedServiceAccounts = []string{
	"gateway-router",
	"mattermost-callback-router",
	"octogee-api",
	"builder-wake-relay",
}

var validWakeReasons = map[string]bool{
	"http":                true,
	"ws":                  true,
	"mattermost_post":     true,
	"mattermost_callback": true,
	"schedule":            true,
	"migration":           true,
	"admin":               true,
}

type sleepCallerContextKey struct{}

// SleepCallerInfo identifies a Kubernetes ServiceAccount verified for /internal/sleep/*.
type SleepCallerInfo struct {
	SAName    string
	Namespace string
	PodName   string
	PodUID    string
}

func SleepCallerFromRequest(r *http.Request) (SleepCallerInfo, bool) {
	v, ok := r.Context().Value(sleepCallerContextKey{}).(SleepCallerInfo)
	return v, ok
}

// NewSleepCallerReview wraps a KubernetesTokenReviewer configured for octogee-fleet-sleep.
func NewSleepCallerReview(reviewer *k8sauth.KubernetesTokenReviewer) func(ctx context.Context, token string) (k8sauth.ReviewResult, error) {
	return func(ctx context.Context, token string) (k8sauth.ReviewResult, error) {
		if reviewer == nil {
			return k8sauth.ReviewResult{}, errors.New("sleep token reviewer unavailable")
		}
		return reviewer.Review(ctx, token, k8sauth.ReviewOptions{})
	}
}

type SleepAuthConfig struct {
	Review       func(ctx context.Context, token string) (k8sauth.ReviewResult, error)
	Namespace    string
	AllowedSAs   []string
	LeaderStatus func() leader.Status
	Log          func(string)
}

// NewRequireSleepControlMiddleware enforces strict Kubernetes SA JWT auth
// (audience = "octogee-fleet-sleep"), caller SA allowlist, and leader-only
// execution. InternalServiceKey is NEVER accepted on /internal/sleep/*.
func NewRequireSleepControlMiddleware(cfg SleepAuthConfig) func(http.Handler) http.Handler {
	logFn := cfg.Log
	if logFn == nil {
		logFn = func(string) {}
	}
	saList := cfg.AllowedSAs
	if len(saList) == 0 {
		saList = DefaultSleepAllowedServiceAccounts
	}
	allowedSAs := make(map[string]bool, len(saList))
	for _, sa := range saList {
		if trimmed := strings.TrimSpace(sa); trimmed != "" {
			allowedSAs[trimmed] = true
		}
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Explicitly ignore X-Internal-Service-Key; require projected SA JWT Bearer token.
			authHeader := r.Header.Get("Authorization")
			if !strings.HasPrefix(authHeader, "Bearer ") {
				writeJSON(w, http.StatusUnauthorized, map[string]any{
					"error": "Bearer service account token required",
					"code":  "unauthenticated",
				})
				return
			}
			token := strings.TrimSpace(authHeader[7:])
			if !k8sauth.IsWellFormedServiceAccountJWT(token) {
				writeJSON(w, http.StatusUnauthorized, map[string]any{
					"error": "Invalid service account token",
					"code":  "invalid_token",
				})
				return
			}
			if cfg.Review == nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{
					"error": "Sleep token reviewer unavailable",
					"code":  "auth_unavailable",
				})
				return
			}
			res, err := cfg.Review(r.Context(), token)
			if err != nil {
				logFn(fmt.Sprintf("[sleep-auth] token review failed: %s", err.Error()))
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{
					"error": "Token review unavailable",
					"code":  "auth_unavailable",
				})
				return
			}
			if !res.Authenticated {
				writeJSON(w, http.StatusUnauthorized, map[string]any{
					"error": "Service account token rejected",
					"code":  "unauthenticated",
				})
				return
			}
			if !slices.Contains(res.Audiences, SleepControlAudience) {
				writeJSON(w, http.StatusForbidden, map[string]any{
					"error": "Service account token missing required audience",
					"code":  "forbidden_audience",
				})
				return
			}
			if cfg.Namespace != "" && res.Namespace != cfg.Namespace {
				writeJSON(w, http.StatusForbidden, map[string]any{
					"error": "Caller namespace is not allowed",
					"code":  "forbidden_caller",
				})
				return
			}
			if !allowedSAs[res.SAName] {
				writeJSON(w, http.StatusForbidden, map[string]any{
					"error": "Caller service account is not allowed",
					"code":  "forbidden_caller",
				})
				return
			}

			// Leader-only execution on /internal/sleep/*.
			if cfg.LeaderStatus != nil && !cfg.LeaderStatus().IsLeader {
				w.Header().Set("Retry-After", "1")
				w.Header().Set("X-Octogee-Leader-Required", "true")
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{
					"error": "Standby replica cannot serve sleep control",
					"code":  "leader_required",
				})
				return
			}

			caller := SleepCallerInfo{
				SAName:    res.SAName,
				Namespace: res.Namespace,
				PodName:   res.PodName,
				PodUID:    res.PodUID,
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), sleepCallerContextKey{}, caller)))
		})
	}
}

// GatewaySleepSummary matches docs/sleep-wake-contract.md §2.2.
type GatewaySleepSummary struct {
	GatewayID         string `json:"gatewayId"`
	SleepState        string `json:"sleepState"`
	SleepEpoch        int64  `json:"sleepEpoch"`
	WakeMode          string `json:"wakeMode"`
	Origin            string `json:"origin"`
	LastStateChangeAt int64  `json:"lastStateChangeAt"`
}

func sleepSummaryFromRecord(rec *platformstate.GatewaySleepState) GatewaySleepSummary {
	origin := ""
	if rec.SleepState == platformstate.SleepStateAwake && rec.ActiveEndpointOrigin != nil {
		origin = *rec.ActiveEndpointOrigin
	}
	return GatewaySleepSummary{
		GatewayID:         rec.GatewayID,
		SleepState:        rec.SleepState,
		SleepEpoch:        rec.SleepEpoch,
		WakeMode:          rec.WakeMode,
		Origin:            origin,
		LastStateChangeAt: rec.LastStateChangeAt,
	}
}

type sseCoalesceKey struct {
	sleepState string
	sleepEpoch int64
	wakeMode   string
	origin     string
}

func coalesceKeyFor(s GatewaySleepSummary) sseCoalesceKey {
	return sseCoalesceKey{
		sleepState: s.SleepState,
		sleepEpoch: s.SleepEpoch,
		wakeMode:   s.WakeMode,
		origin:     s.Origin,
	}
}

func writeSleepSSEEvent(w http.ResponseWriter, flusher http.Flusher, id, event string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var sb strings.Builder
	if id != "" {
		sb.WriteString("id: ")
		sb.WriteString(id)
		sb.WriteByte('\n')
	}
	sb.WriteString("event: ")
	sb.WriteString(event)
	sb.WriteByte('\n')
	sb.WriteString("data: ")
	sb.Write(raw)
	sb.WriteString("\n\n")
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(defaultSleepSSEWriteTimeout))
	_, writeErr := w.Write([]byte(sb.String()))
	if writeErr != nil {
		return writeErr
	}
	flusher.Flush()
	_ = rc.SetWriteDeadline(time.Time{})
	return nil
}

func handleSleepEvents(deps *ServerDeps) http.HandlerFunc {
	keepalive := deps.SleepSSEKeepaliveInterval
	if keepalive <= 0 {
		keepalive = DefaultSleepSSEKeepalive
	}
	return func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "streaming unsupported"})
			return
		}
		lastEventID := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
		sub, err := subscribeWatch(r.Context(), deps.WatchClient, deps.Store, platformstate.WatchRequest{
			Aggregate:  "sleepState",
			Filter:     map[string]any{},
			ResumeFrom: lastEventID,
		}, platformstate.WatchOptions{})
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"error": "sleep state stream unavailable",
				"code":  "stream_unavailable",
			})
			return
		}
		defer sub.Close()

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		flusher.Flush()

		lastEmitted := map[string]sseCoalesceKey{}
		ticker := time.NewTicker(keepalive)
		defer ticker.Stop()

		for {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
				if deps.LeaderStatus != nil && !deps.LeaderStatus().IsLeader {
					return
				}
				rc := http.NewResponseController(w)
				_ = rc.SetWriteDeadline(time.Now().Add(defaultSleepSSEWriteTimeout))
				if _, err := w.Write([]byte(": keepalive\n\n")); err != nil {
					return
				}
				flusher.Flush()
				_ = rc.SetWriteDeadline(time.Time{})
			case watchErr, ok := <-sub.Errors:
				if !ok {
					return
				}
				if watchErr != nil && deps.Log != nil {
					deps.Log(fmt.Sprintf("[sleep-sse] watch error: %s", watchErr.Error()))
				}
			case ev, ok := <-sub.Events:
				if !ok {
					return
				}
				if deps.LeaderStatus != nil && !deps.LeaderStatus().IsLeader {
					return
				}
				switch ev.Kind {
				case platformstate.WatchEventResync:
					clear(lastEmitted)
					reason := ev.Reason
					if reason == "" {
						reason = "cursor-expired"
					}
					if err := writeSleepSSEEvent(w, flusher, "", "resync", map[string]any{"reason": reason}); err != nil {
						return
					}
				case platformstate.WatchEventSnapshot:
					clear(lastEmitted)
					gateways := make([]GatewaySleepSummary, 0, len(ev.Records))
					for _, row := range ev.Records {
						rec, decErr := platformstate.DecodeGatewaySleepStateRow(row)
						if decErr != nil {
							continue
						}
						summary := sleepSummaryFromRecord(rec)
						gateways = append(gateways, summary)
						lastEmitted[summary.GatewayID] = coalesceKeyFor(summary)
					}
					sort.Slice(gateways, func(i, j int) bool {
						return gateways[i].GatewayID < gateways[j].GatewayID
					})
					if err := writeSleepSSEEvent(w, flusher, ev.Cursor, "snapshot", map[string]any{
						"cursor":   ev.Cursor,
						"gateways": gateways,
					}); err != nil {
						return
					}
				case platformstate.WatchEventChanges:
					for _, ch := range ev.Changes {
						if ch.Type == platformstate.WatchChangeRemoved || ch.Record == nil {
							delete(lastEmitted, ch.Key)
							if err := writeSleepSSEEvent(w, flusher, ev.Cursor, "remove", map[string]any{"gatewayId": ch.Key}); err != nil {
								return
							}
							continue
						}
						rec, decErr := platformstate.DecodeGatewaySleepStateRow(ch.Record)
						if decErr != nil {
							continue
						}
						summary := sleepSummaryFromRecord(rec)
						ck := coalesceKeyFor(summary)
						// Suppress activity-only updates (where only last_activity_at changed).
						if prev, existed := lastEmitted[summary.GatewayID]; existed && prev == ck {
							continue
						}
						lastEmitted[summary.GatewayID] = ck
						if err := writeSleepSSEEvent(w, flusher, ev.Cursor, "update", summary); err != nil {
							return
						}
					}
				}
			}
		}
	}
}

// WakeRequest matches POST /internal/sleep/{gatewayId}/wake in docs/sleep-wake-contract.md §2.3.
type WakeRequest struct {
	OccurredAtMs int64  `json:"occurredAtMs,omitempty"`
	Reason       string `json:"reason"`
	TimeoutMs    *int   `json:"timeoutMs,omitempty"`
	Async        bool   `json:"async,omitempty"`
}

// WakeResponse matches the 200 OK / 202 Accepted response payloads in §2.3.
type WakeResponse struct {
	GatewayID     string `json:"gatewayId"`
	SleepState    string `json:"sleepState"`
	SleepEpoch    int64  `json:"sleepEpoch"`
	Origin        string `json:"origin,omitempty"`
	WakeMode      string `json:"wakeMode,omitempty"`
	CacheTier     string `json:"cacheTier,omitempty"`
	WakeLatencyMs int64  `json:"wakeLatencyMs,omitempty"`
}

// WakeHTTPError maps wake failures to exact HTTP status codes and contract error codes.
type WakeHTTPError struct {
	Status     int
	Code       string
	Message    string
	RetryAfter int
}

func (e *WakeHTTPError) Error() string {
	return e.Message
}

// SleepResponse describes the outcome of an operator-initiated gateway sleep.
type SleepResponse struct {
	GatewayID       string `json:"gatewayId"`
	SleepState      string `json:"sleepState"`
	SleepEpoch      int64  `json:"sleepEpoch"`
	WakeMode        string `json:"wakeMode,omitempty"`
	SnapshotRef     string `json:"snapshotRef,omitempty"`
	Forced          bool   `json:"forced,omitempty"`
	AlreadySleeping bool   `json:"alreadySleeping,omitempty"`
}

// SleepHTTPError maps sleep failures to HTTP status codes and contract error codes.
type SleepHTTPError struct {
	Status  int
	Code    string
	Message string
	Active  []string
	Detail  string
}

func (e *SleepHTTPError) Error() string {
	return e.Message
}

// WakePreconditionState captures verified gateway, release, and sleep state for a wake or sleep.
type WakePreconditionState struct {
	Root       platformstate.GatewayRoot
	SleepState *platformstate.GatewaySleepState
	Release    *platformstate.GatewayRelease
}

// SleepWakeStore abstracts PostgreSQL operations needed by SleepWakeOrchestrator
// and POST /internal/sleep/activity.
type SleepWakeStore interface {
	sleepdriver.ScheduleStore
	RequestMattermostWake(ctx context.Context, gatewayID string, nowMs int64) error
	CheckWakePreconditions(ctx context.Context, gatewayID, reason string) (*WakePreconditionState, error)
	CheckSleepPreconditions(ctx context.Context, gatewayID string) (*WakePreconditionState, error)
	ResumePreparation(ctx context.Context, gatewayID string, epoch int64, reason, origin string, resume func(*platformstate.GatewayRoot, *platformstate.GatewaySleepState, int64) error) error
	GetSleepState(ctx context.Context, gatewayID string) (*platformstate.GatewaySleepState, error)
	EnsureAwake(ctx context.Context, gatewayID, driver, origin string, nowMs int64) (*platformstate.GatewaySleepState, error)
	BeginSleepPrep(ctx context.Context, gatewayID, owner string, nowMs, deadlineMs int64) (int64, error)
	CommitSleeping(ctx context.Context, gatewayID string, expectedEpoch int64, snapRef, payloadHash string, release int64, nextWakeAt *int64, lastSeenPosts map[string]string, nowMs int64) error
	AbortSleepPrep(ctx context.Context, gatewayID string, expectedEpoch, nowMs int64, reason string) error
	RelinkWarmHome(ctx context.Context, row platformstate.GatewaySleepState, ref string) error
	GuardWarmFreeze(ctx context.Context, gatewayID string, epoch int64, podName, podUID, desired string, stop func(context.Context) error) error
	MarkWarmPostWake(ctx context.Context, gatewayID string, epoch int64) error
	BeginWakeForEvent(ctx context.Context, gatewayID, owner string, nowMs, deadlineMs, occurredAtMs, expectedEpoch int64) (int64, error)
	AbortWake(ctx context.Context, gatewayID string, expectedEpoch, nowMs int64, wakeMode, reason string) error
	CommitWarmAwake(ctx context.Context, id string, epoch int64, name, uid, origin string) error
	CommitAwake(ctx context.Context, gatewayID string, expectedEpoch int64, origin string, nowMs int64) error
	RebindEphemeralWriter(ctx context.Context, gatewayID, podName, podUID string) error
	TouchActivityBatch(ctx context.Context, timestamps map[string]int64) error
}

// PlatformSleepWakeStore implements SleepWakeStore against *platformstate.Store.
type PlatformSleepWakeStore struct {
	Store *platformstate.Store
}

func (s *PlatformSleepWakeStore) RequestMattermostWake(ctx context.Context, gatewayID string, nowMs int64) error {
	if nowMs == 0 {
		at, err := s.Store.SleepState.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		nowMs = at
	}
	return s.Store.SleepState.RequestMattermostWake(ctx, gatewayID, nowMs)
}

func (s *PlatformSleepWakeStore) CheckWakePreconditions(ctx context.Context, gatewayID, reason string) (*WakePreconditionState, error) {
	if s == nil || s.Store == nil {
		return nil, &WakeHTTPError{Status: http.StatusServiceUnavailable, Code: "store_unavailable", Message: "platform state store unavailable"}
	}
	var result *WakePreconditionState
	err := s.Store.Transaction(ctx, platformstate.TransactionOptions{ReadOnly: true, Label: "sleep.wake-preconditions"}, func(tx *platformstate.Store) error {
		root, err := tx.Gateways.GetRoot(ctx, gatewayID)
		if err != nil {
			return err
		}
		if root == nil {
			return &WakeHTTPError{Status: http.StatusNotFound, Code: "gateway_not_found", Message: "gateway not found"}
		}
		if root.DesiredStatus != "running" || root.RetirementClaim != nil || root.RuntimeRestartFence != nil {
			return &WakeHTTPError{Status: http.StatusConflict, Code: "gateway_not_wakeable", Message: "gateway is not in a wakeable desired state"}
		}

		var ownerUID string
		if root.GatewayClass == "isolated" {
			if root.OwnerUID == nil || strings.TrimSpace(*root.OwnerUID) == "" {
				return &WakeHTTPError{Status: http.StatusConflict, Code: "gateway_not_wakeable", Message: "isolated gateway has no assigned owner"}
			}
			ownerUID = *root.OwnerUID
			owner, err := tx.Users.Get(ctx, ownerUID)
			if err != nil {
				return err
			}
			if owner == nil || !AccountAllowsInteractiveAccess(owner) {
				return &WakeHTTPError{Status: http.StatusConflict, Code: "gateway_not_wakeable", Message: "gateway owner account is not active"}
			}
			if owner.Gateway == nil || owner.Gateway.GatewayID != gatewayID {
				return &WakeHTTPError{Status: http.StatusConflict, Code: "gateway_not_wakeable", Message: "owner is not assigned to this gateway"}
			}
			if owner.Fences.RestoreFence != nil || owner.Fences.ComputerRecovery != nil || owner.Fences.RuntimeResetPending() {
				return &WakeHTTPError{Status: http.StatusConflict, Code: "gateway_not_wakeable", Message: "owner has an active recovery fence"}
			}
			if owner.Fences.Migration != nil && reason != "migration" {
				return &WakeHTTPError{Status: http.StatusConflict, Code: "gateway_not_wakeable", Message: "owner migration is in progress"}
			}
			assignments, err := tx.Gateways.ListAssignments(ctx, gatewayID, 0)
			if err != nil {
				return err
			}
			assigned := false
			for _, a := range assignments {
				if a.UID == ownerUID {
					assigned = true
					break
				}
			}
			if !assigned {
				return &WakeHTTPError{Status: http.StatusConflict, Code: "gateway_not_wakeable", Message: "owner has no active gateway assignment"}
			}
		}

		activeOps, err := tx.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
		if err != nil {
			return err
		}
		for _, op := range activeOps {
			touchesGw := ptrStringValue(op.GatewayID) == gatewayID ||
				asString(op.Input["gatewayId"]) == gatewayID ||
				asString(op.Input["fromGatewayId"]) == gatewayID ||
				asString(op.Input["toGatewayId"]) == gatewayID
			touchesOwner := ownerUID != "" && (ptrStringValue(op.InputUID) == ownerUID ||
				asString(op.Input["uid"]) == ownerUID ||
				asString(op.Input["ownerUid"]) == ownerUID)
			if !touchesGw && !touchesOwner {
				continue
			}
			// A migrate-user auto-waking its sleeping source Builder is allowed when reason == "migration".
			if reason == "migration" && op.Kind == "migrate-user" && asString(op.Input["fromGatewayId"]) == gatewayID {
				continue
			}
			return &WakeHTTPError{
				Status:  http.StatusConflict,
				Code:    "gateway_not_wakeable",
				Message: fmt.Sprintf("competing operation %s (%s) is active", op.ID, op.Kind),
			}
		}

		var ss *platformstate.GatewaySleepState
		if tx.SleepState != nil {
			ss, err = tx.SleepState.Get(ctx, gatewayID)
			if err != nil {
				return err
			}
		}
		rel, err := tx.Gateways.GetRelease(ctx, gatewayID, root.DesiredRelease)
		if err != nil {
			return err
		}
		result = &WakePreconditionState{
			Root:       *root,
			SleepState: ss,
			Release:    rel,
		}
		return nil
	})
	return result, err
}

func (s *PlatformSleepWakeStore) CheckSleepPreconditions(ctx context.Context, gatewayID string) (*WakePreconditionState, error) {
	if s == nil || s.Store == nil {
		return nil, &SleepHTTPError{Status: http.StatusServiceUnavailable, Code: "store_unavailable", Message: "platform state store unavailable"}
	}
	var result *WakePreconditionState
	err := s.Store.Transaction(ctx, platformstate.TransactionOptions{ReadOnly: true, Label: "sleep.sleep-preconditions"}, func(tx *platformstate.Store) error {
		root, err := tx.Gateways.GetRoot(ctx, gatewayID)
		if err != nil {
			return err
		}
		if root == nil {
			return &SleepHTTPError{Status: http.StatusNotFound, Code: "gateway_not_found", Message: "gateway not found"}
		}
		if root.GatewayClass != "isolated" {
			return &SleepHTTPError{Status: http.StatusConflict, Code: "gateway_not_sleepable", Message: "only isolated gateways support sleep and wake"}
		}
		if root.DesiredStatus != "running" || root.RetirementClaim != nil || root.RuntimeRestartFence != nil {
			return &SleepHTTPError{Status: http.StatusConflict, Code: "gateway_not_sleepable", Message: "gateway is not in a sleepable desired state"}
		}
		if root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease {
			return &SleepHTTPError{Status: http.StatusConflict, Code: "gateway_not_sleepable", Message: "gateway release is not converged"}
		}
		if root.OwnerUID == nil || strings.TrimSpace(*root.OwnerUID) == "" {
			return &SleepHTTPError{Status: http.StatusConflict, Code: "gateway_not_sleepable", Message: "isolated gateway has no assigned owner"}
		}
		ownerUID := *root.OwnerUID
		owner, err := tx.Users.Get(ctx, ownerUID)
		if err != nil {
			return err
		}
		if owner == nil || !AccountAllowsInteractiveAccess(owner) {
			return &SleepHTTPError{Status: http.StatusConflict, Code: "gateway_not_sleepable", Message: "gateway owner account is not active"}
		}
		if owner.Gateway == nil || owner.Gateway.GatewayID != gatewayID {
			return &SleepHTTPError{Status: http.StatusConflict, Code: "gateway_not_sleepable", Message: "owner is not assigned to this gateway"}
		}
		if owner.Fences.Migration != nil || owner.Fences.RestoreFence != nil ||
			owner.Fences.ComputerRecovery != nil || owner.Fences.RuntimeResetPending() {
			return &SleepHTTPError{Status: http.StatusConflict, Code: "gateway_not_sleepable", Message: "owner has an active migration or recovery fence"}
		}
		if owner.Home.HomeArchive != nil && owner.Home.HomeArchive["phase"] != "restored" {
			return &SleepHTTPError{Status: http.StatusConflict, Code: "gateway_not_sleepable", Message: "owner home archive is not restored"}
		}
		if lease := owner.ActivationLease; lease != nil {
			status, _ := lease["status"].(string)
			if status == "provisioning" || status == "activating" || status == "returning" ||
				lease["returnOperationId"] != nil || lease["returnRequestedAt"] != nil {
				return &SleepHTTPError{Status: http.StatusConflict, Code: "gateway_not_sleepable", Message: "owner activation lease transition is in progress"}
			}
		}

		activeOps, err := tx.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
		if err != nil {
			return err
		}
		for _, op := range activeOps {
			touchesGw := ptrStringValue(op.GatewayID) == gatewayID ||
				asString(op.Input["gatewayId"]) == gatewayID ||
				asString(op.Input["fromGatewayId"]) == gatewayID ||
				asString(op.Input["toGatewayId"]) == gatewayID ||
				asString(op.Input["sourceGatewayId"]) == gatewayID ||
				asString(op.Input["targetGatewayId"]) == gatewayID
			touchesOwner := ptrStringValue(op.InputUID) == ownerUID ||
				asString(op.Input["uid"]) == ownerUID ||
				asString(op.Input["ownerUid"]) == ownerUID
			if touchesGw || touchesOwner {
				return &SleepHTTPError{
					Status:  http.StatusConflict,
					Code:    "gateway_not_sleepable",
					Message: fmt.Sprintf("competing operation %s (%s) is active", op.ID, op.Kind),
				}
			}
		}

		var ss *platformstate.GatewaySleepState
		if tx.SleepState != nil {
			ss, err = tx.SleepState.Get(ctx, gatewayID)
			if err != nil {
				return err
			}
		}
		rel, err := tx.Gateways.GetRelease(ctx, gatewayID, root.DesiredRelease)
		if err != nil {
			return err
		}
		result = &WakePreconditionState{
			Root:       *root,
			SleepState: ss,
			Release:    rel,
		}
		return nil
	})
	return result, err
}

func (s *PlatformSleepWakeStore) DatabaseTime(ctx context.Context) (int64, error) {
	return s.Store.SleepState.DatabaseTime(ctx)
}

func (s *PlatformSleepWakeStore) ResumePreparation(ctx context.Context, gatewayID string, epoch int64, reason, origin string, resume func(*platformstate.GatewayRoot, *platformstate.GatewaySleepState, int64) error) error {
	return s.Store.ResumePreparationAt(ctx, gatewayID, epoch, reason, origin, resume)
}

func (s *PlatformSleepWakeStore) GetSleepState(ctx context.Context, gatewayID string) (*platformstate.GatewaySleepState, error) {
	if s == nil || s.Store == nil || s.Store.SleepState == nil {
		return nil, nil
	}
	return s.Store.SleepState.Get(ctx, gatewayID)
}

func (s *PlatformSleepWakeStore) EnsureAwake(ctx context.Context, gatewayID, driver, origin string, nowMs int64) (*platformstate.GatewaySleepState, error) {
	return s.Store.SleepState.EnsureAwake(ctx, gatewayID, driver, origin, nowMs)
}

func (s *PlatformSleepWakeStore) BeginSleepPrep(ctx context.Context, gatewayID, owner string, nowMs, deadlineMs int64) (int64, error) {
	return s.Store.SleepState.BeginSleepPrep(ctx, gatewayID, owner, nowMs, deadlineMs)
}

func (s *PlatformSleepWakeStore) CommitSleeping(ctx context.Context, gatewayID string, expectedEpoch int64, snapRef, payloadHash string, release int64, nextWakeAt *int64, lastSeenPosts map[string]string, nowMs int64) error {
	return s.Store.SleepState.CommitSleeping(ctx, gatewayID, expectedEpoch, snapRef, payloadHash, release, nextWakeAt, lastSeenPosts, nowMs)
}

func (s *PlatformSleepWakeStore) AbortSleepPrep(ctx context.Context, gatewayID string, expectedEpoch, nowMs int64, reason string) error {
	return s.Store.SleepState.AbortSleepPrep(ctx, gatewayID, expectedEpoch, nowMs, reason)
}

func (s *PlatformSleepWakeStore) ResolveNextScheduledWakeAt(ctx context.Context, gatewayID, ownerUID string, nowMs int64) (*int64, error) {
	if s == nil || s.Store == nil || s.Store.Pool() == nil {
		return nil, nil
	}
	return s.Store.SleepState.NextScheduledWakeAt(ctx, gatewayID, ownerUID, nowMs)
}

func (s *PlatformSleepWakeStore) RelinkWarmHome(ctx context.Context, row platformstate.GatewaySleepState, ref string) error {
	return s.Store.SleepState.RelinkWarmHome(ctx, row, ref)
}

func (s *PlatformSleepWakeStore) GuardDeploymentFreeze(ctx context.Context, gatewayID string, epoch int64, identity string, stop func(context.Context) error) error {
	return s.Store.GuardDeploymentFreeze(ctx, gatewayID, epoch, identity, stop)
}

func (s *PlatformSleepWakeStore) GuardWarmFreeze(ctx context.Context, gatewayID string, epoch int64, podName, podUID, desired string, stop func(context.Context) error) error {
	return s.Store.GuardWarmFreeze(ctx, gatewayID, epoch, podName, podUID, desired, stop)
}

func (s *PlatformSleepWakeStore) MarkWarmPostWake(ctx context.Context, id string, epoch int64) error {
	return s.Store.SleepState.MarkWarmPostWake(ctx, id, epoch)
}

func (s *PlatformSleepWakeStore) BeginWakeForEvent(ctx context.Context, gatewayID, owner string, nowMs, deadlineMs, occurredAtMs, expectedEpoch int64) (int64, error) {
	return s.Store.SleepState.BeginWakeForEvent(ctx, gatewayID, owner, nowMs, deadlineMs, occurredAtMs, expectedEpoch)
}

func (s *PlatformSleepWakeStore) AbortWake(ctx context.Context, gatewayID string, expectedEpoch, nowMs int64, wakeMode, reason string) error {
	return s.Store.SleepState.AbortWake(ctx, gatewayID, expectedEpoch, nowMs, wakeMode, reason)
}

func (s *PlatformSleepWakeStore) CommitWarmAwake(ctx context.Context, id string, epoch int64, name, uid, origin string) error {
	return s.Store.CommitWarmAwake(ctx, id, epoch, name, uid, origin)
}

func (s *PlatformSleepWakeStore) CommitAwake(ctx context.Context, gatewayID string, expectedEpoch int64, origin string, nowMs int64) error {
	return s.Store.SleepState.CommitAwake(ctx, gatewayID, expectedEpoch, origin, nowMs)
}

func (s *PlatformSleepWakeStore) RebindEphemeralWriter(ctx context.Context, gatewayID, podName, podUID string) error {
	if podUID == "" {
		return nil
	}
	return s.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "sleep.rebind-ephemeral-writer"}, func(tx *platformstate.Store) error {
		root, err := tx.Gateways.GetRoot(ctx, gatewayID)
		if err != nil || root == nil || root.EphemeralWriter == nil {
			return err
		}
		next := maps.Clone(root.EphemeralWriter)
		prevUID := asString(next["podUid"])
		prevName := asString(next["podName"])
		if prevUID == podUID && (podName == "" || prevName == podName) && next["exclusion"] == nil {
			return nil
		}
		next["podUid"] = podUID
		if podName != "" {
			next["podName"] = podName
		}
		// Clear stale node binding and any prior exclusion so observeWriter binds the restored pod's new node.
		delete(next, "node")
		delete(next, "exclusion")
		fence := &platformstate.GatewayRootFence{Revision: root.Revision}
		if root.Allocation != nil {
			gen := root.Allocation.Generation
			fence.HasAllocGeneration = true
			fence.AllocationGeneration = &gen
		}
		return tx.Gateways.PatchRoot(ctx, gatewayID, map[string]any{"ephemeralWriter": next}, fence)
	})
}

func (s *PlatformSleepWakeStore) TouchActivityBatch(ctx context.Context, timestamps map[string]int64) error {
	return s.Store.SleepState.TouchActivityBatch(ctx, timestamps)
}

type SleepWakeOrchestratorDeps struct {
	Store               SleepWakeStore
	Driver              sleepdriver.SandboxSleepDriver
	Supervisor          sleepdriver.SupervisorLifecycleClient
	TryLockGateway      func(gatewayID string) func()
	Namespace           string
	OwnerIdentity       string
	Now                 func() time.Time
	Log                 func(string)
	ThrashLimit         int
	ThrashWindow        time.Duration
	MaxWaitersPerGw     int
	ExecutionTimeout    time.Duration
	TransitionLeaseMs   int64
	PrepLeaseMs         int64
	FallbackOriginForGw func(gatewayID string) string
}

type inFlightWake struct {
	epoch   int64
	ready   chan struct{}
	done    chan struct{}
	result  WakeResponse
	err     error
	waiters int
}

type SleepWakeOrchestrator struct {
	store             SleepWakeStore
	driver            sleepdriver.SandboxSleepDriver
	supervisor        sleepdriver.SupervisorLifecycleClient
	tryLockGateway    func(gatewayID string) func()
	namespace         string
	ownerIdentity     string
	now               func() time.Time
	log               func(string)
	thrashLimiter     *RateLimiter
	maxWaiters        int
	executionTimeout  time.Duration
	transitionLeaseMs int64
	prepLeaseMs       int64
	fallbackOrigin    func(string) string

	mu                     sync.Mutex
	inFlight               map[string]*inFlightWake
	pendingAnnotationClear map[string][]string
	clearedAnnotation      map[string]map[string]bool
	directClaimsInFlight   sync.Map
}

func NewSleepWakeOrchestrator(deps SleepWakeOrchestratorDeps) *SleepWakeOrchestrator {
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logFn := deps.Log
	if logFn == nil {
		logFn = func(string) {}
	}
	owner := strings.TrimSpace(deps.OwnerIdentity)
	if owner == "" {
		owner = "fleet-controller-leader"
	}
	thrashLimit := deps.ThrashLimit
	if thrashLimit <= 0 {
		thrashLimit = DefaultWakeThrashLimit
	}
	thrashWindow := deps.ThrashWindow
	if thrashWindow <= 0 {
		thrashWindow = DefaultWakeThrashWindow
	}
	maxWaiters := deps.MaxWaitersPerGw
	if maxWaiters <= 0 {
		maxWaiters = DefaultMaxWakeWaiters
	}
	execTimeout := deps.ExecutionTimeout
	if execTimeout <= 0 {
		execTimeout = DefaultWakeExecutionTimeout
	}
	leaseMs := deps.TransitionLeaseMs
	if leaseMs <= 0 {
		leaseMs = DefaultWakeTransitionLeaseMs
	}
	prepLeaseMs := deps.PrepLeaseMs
	if prepLeaseMs <= 0 {
		prepLeaseMs = DefaultSleepPrepLeaseMs
	}
	ns := deps.Namespace
	if ns == "" {
		ns = "default"
	}
	fallbackOrigin := deps.FallbackOriginForGw
	if fallbackOrigin == nil {
		fallbackOrigin = func(gatewayID string) string {
			return fmt.Sprintf("http://gateway-edge-%s.%s.svc.cluster.local:3001", gatewayID, ns)
		}
	}
	return &SleepWakeOrchestrator{
		store:                  deps.Store,
		driver:                 deps.Driver,
		supervisor:             deps.Supervisor,
		tryLockGateway:         deps.TryLockGateway,
		namespace:              ns,
		ownerIdentity:          owner,
		now:                    nowFn,
		log:                    logFn,
		thrashLimiter:          NewRateLimiter(thrashLimit, thrashWindow, nowFn),
		maxWaiters:             maxWaiters,
		executionTimeout:       execTimeout,
		transitionLeaseMs:      leaseMs,
		prepLeaseMs:            prepLeaseMs,
		fallbackOrigin:         fallbackOrigin,
		inFlight:               map[string]*inFlightWake{},
		pendingAnnotationClear: map[string][]string{},
		clearedAnnotation:      map[string]map[string]bool{},
	}
}

func (o *SleepWakeOrchestrator) recordPendingAnnotationClear(gatewayID, snapshotID string) {
	if gatewayID == "" || snapshotID == "" {
		return
	}
	o.mu.Lock()
	if o.pendingAnnotationClear == nil {
		o.pendingAnnotationClear = map[string][]string{}
	}
	if !slices.Contains(o.pendingAnnotationClear[gatewayID], snapshotID) {
		o.pendingAnnotationClear[gatewayID] = append(o.pendingAnnotationClear[gatewayID], snapshotID)
	}
	if cleared := o.clearedAnnotation[gatewayID]; cleared != nil {
		delete(cleared, snapshotID)
		if len(cleared) == 0 {
			delete(o.clearedAnnotation, gatewayID)
		}
	}
	o.mu.Unlock()
}

func (o *SleepWakeOrchestrator) getPendingAnnotationClears(gatewayID string) []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.pendingAnnotationClear == nil {
		return nil
	}
	cur := o.pendingAnnotationClear[gatewayID]
	if len(cur) == 0 {
		return nil
	}
	out := make([]string, len(cur))
	copy(out, cur)
	return out
}

func (o *SleepWakeOrchestrator) markAnnotationCleared(gatewayID, snapshotID string) {
	if gatewayID == "" || snapshotID == "" {
		return
	}
	o.mu.Lock()
	if cur := o.pendingAnnotationClear[gatewayID]; len(cur) > 0 {
		filtered := cur[:0]
		for _, id := range cur {
			if id != snapshotID {
				filtered = append(filtered, id)
			}
		}
		if len(filtered) == 0 {
			delete(o.pendingAnnotationClear, gatewayID)
		} else {
			o.pendingAnnotationClear[gatewayID] = filtered
		}
	}
	if o.clearedAnnotation == nil {
		o.clearedAnnotation = map[string]map[string]bool{}
	}
	if o.clearedAnnotation[gatewayID] == nil {
		o.clearedAnnotation[gatewayID] = map[string]bool{}
	}
	o.clearedAnnotation[gatewayID][snapshotID] = true
	o.mu.Unlock()
}

func (o *SleepWakeOrchestrator) forgetClearedAnnotation(gatewayID, snapshotID string) {
	if gatewayID == "" {
		return
	}
	o.mu.Lock()
	if o.clearedAnnotation != nil {
		if snapshotID == "" {
			delete(o.clearedAnnotation, gatewayID)
		} else if cleared := o.clearedAnnotation[gatewayID]; cleared != nil {
			delete(cleared, snapshotID)
			if len(cleared) == 0 {
				delete(o.clearedAnnotation, gatewayID)
			}
		}
	}
	o.mu.Unlock()
}

func (o *SleepWakeOrchestrator) pendingAnnotationsForWake(gatewayID, wakeMode, snapID, storedSnapRef string) []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []string
	if cur := o.pendingAnnotationClear[gatewayID]; len(cur) > 0 {
		out = append(out, cur...)
	}
	// After controller restart or leader failover (or when an older pending ID
	// already sits in pendingAnnotationClear alongside a newer durable aborted
	// snapshot_ref), AbortWake leaves storedSnapRef durably in GatewaySleepState
	// while transitioning wake_mode to cold_boot / cold_upgrade. Include
	// storedSnapRef unless already confirmed cleared in this process.
	includeStored := storedSnapRef != "" &&
		(wakeMode == platformstate.WakeModeColdBoot ||
			wakeMode == platformstate.WakeModeColdUpgrade ||
			(snapID != "" && storedSnapRef != snapID))
	if includeStored && !o.clearedAnnotation[gatewayID][storedSnapRef] && !slices.Contains(out, storedSnapRef) {
		out = append(out, storedSnapRef)
	}
	return out
}

func (o *SleepWakeOrchestrator) clearRestoreAnnotationWithStopFallback(
	ctx context.Context,
	cleaner sleepdriver.RestoreAnnotationCleaner,
	target sleepdriver.GatewaySleepTarget,
	snapshotID string,
) (bool, error) {
	cleared, err := cleaner.ClearRestoreAnnotation(ctx, target, snapshotID)
	if err != nil || cleared {
		return cleared, err
	}
	stopper, ok := o.driver.(sleepdriver.RestoreAnnotationStopper)
	if !ok {
		return false, nil
	}
	if _, stopErr := stopper.StopWorkloadForRestoreAnnotation(ctx, target, snapshotID); stopErr != nil {
		return false, fmt.Errorf("stop active workload before clearing stale restore annotation: %w", stopErr)
	}
	return cleaner.ClearRestoreAnnotation(ctx, target, snapshotID)
}

func (o *SleepWakeOrchestrator) DriverName() string {
	if o == nil || o.driver == nil {
		return sleepdriver.NoopDriverName
	}
	return o.driver.Name()
}

func (o *SleepWakeOrchestrator) CheckAdminWake(ctx context.Context, gatewayID string) (*WakePreconditionState, error) {
	if o == nil || o.store == nil {
		return nil, &WakeHTTPError{
			Status:  http.StatusServiceUnavailable,
			Code:    "wake_unavailable",
			Message: "sleep wake orchestrator unavailable",
		}
	}
	pre, err := o.store.CheckWakePreconditions(ctx, gatewayID, "admin")
	if err != nil {
		return nil, err
	}
	if pre.Root.GatewayClass != "isolated" {
		return nil, &WakeHTTPError{
			Status:  http.StatusConflict,
			Code:    "gateway_not_wakeable",
			Message: "only isolated gateways support sleep and wake",
		}
	}
	if pre.Root.DesiredStatus != "running" || pre.Root.RetirementClaim != nil || pre.Root.RuntimeRestartFence != nil {
		return nil, &WakeHTTPError{
			Status:  http.StatusConflict,
			Code:    "gateway_not_wakeable",
			Message: "gateway is not in a wakeable desired state",
		}
	}
	if o.driver == nil || sleepdriver.IsNoop(o.driver) {
		return nil, &WakeHTTPError{
			Status:  http.StatusConflict,
			Code:    "sleep_unsupported",
			Message: "sandbox sleep driver does not support wake",
		}
	}
	if pre.SleepState != nil && pre.SleepState.SleepState == platformstate.SleepStateSleepingPrep {
		return nil, &WakeHTTPError{
			Status:  http.StatusConflict,
			Code:    "gateway_not_wakeable",
			Message: "gateway is preparing to sleep",
		}
	}
	return pre, nil
}

func (o *SleepWakeOrchestrator) CheckAdminSleep(ctx context.Context, gatewayID string) (*WakePreconditionState, error) {
	if o == nil || o.store == nil {
		return nil, &SleepHTTPError{
			Status:  http.StatusServiceUnavailable,
			Code:    "sleep_unavailable",
			Message: "sleep orchestrator unavailable",
		}
	}
	pre, err := o.store.CheckSleepPreconditions(ctx, gatewayID)
	if err != nil {
		return nil, err
	}
	if pre.Root.GatewayClass != "isolated" {
		return nil, &SleepHTTPError{
			Status:  http.StatusConflict,
			Code:    "gateway_not_sleepable",
			Message: "only isolated gateways support sleep and wake",
		}
	}
	if pre.Root.DesiredStatus != "running" || pre.Root.RetirementClaim != nil || pre.Root.RuntimeRestartFence != nil {
		return nil, &SleepHTTPError{
			Status:  http.StatusConflict,
			Code:    "gateway_not_sleepable",
			Message: "gateway is not in a sleepable desired state",
		}
	}
	if pre.Root.LiveRelease == nil || *pre.Root.LiveRelease != pre.Root.DesiredRelease {
		return nil, &SleepHTTPError{
			Status:  http.StatusConflict,
			Code:    "gateway_not_sleepable",
			Message: "gateway release is not converged",
		}
	}
	if o.driver == nil || sleepdriver.IsNoop(o.driver) {
		return nil, &SleepHTTPError{
			Status:  http.StatusConflict,
			Code:    "sleep_unsupported",
			Message: "sandbox sleep driver does not support sleep",
		}
	}
	if pre.SleepState != nil {
		switch pre.SleepState.SleepState {
		case platformstate.SleepStateSleepingPrep:
			return nil, &SleepHTTPError{
				Status:  http.StatusConflict,
				Code:    "gateway_not_sleepable",
				Message: "gateway is already preparing to sleep",
			}
		case platformstate.SleepStateWaking:
			return nil, &SleepHTTPError{
				Status:  http.StatusConflict,
				Code:    "gateway_not_sleepable",
				Message: "gateway is currently waking",
			}
		}
	}
	return pre, nil
}

// TriggerSleep executes the fenced BeginSleepPrep -> prepare-sleep -> Freeze ->
// CommitSleeping lifecycle for an operator-requested sleep.
func (o *SleepWakeOrchestrator) TriggerSleep(ctx context.Context, gatewayID, _ string, force bool) (SleepResponse, int, error) {
	pre, err := o.CheckAdminSleep(ctx, gatewayID)
	if err != nil {
		var sErr *SleepHTTPError
		if errors.As(err, &sErr) {
			return SleepResponse{}, sErr.Status, sErr
		}
		return SleepResponse{}, http.StatusInternalServerError, err
	}
	if pre.SleepState != nil && pre.SleepState.SleepState == platformstate.SleepStateSleeping {
		return SleepResponse{
			GatewayID:       gatewayID,
			SleepState:      platformstate.SleepStateSleeping,
			SleepEpoch:      pre.SleepState.SleepEpoch,
			WakeMode:        pre.SleepState.WakeMode,
			SnapshotRef:     ptrStringValue(pre.SleepState.SnapshotRef),
			Forced:          force,
			AlreadySleeping: true,
		}, http.StatusOK, nil
	}

	if o.tryLockGateway != nil {
		unlock := o.tryLockGateway(gatewayID)
		if unlock == nil {
			return SleepResponse{}, http.StatusConflict, &SleepHTTPError{
				Status:  http.StatusConflict,
				Code:    "gateway_busy",
				Message: "another gateway operation is currently in progress",
			}
		}
		defer unlock()
	}

	nowMs := o.now().UnixMilli()
	ss := pre.SleepState
	if ss == nil {
		ensured, err := o.store.EnsureAwake(ctx, gatewayID, o.driver.Name(), "", nowMs)
		if err != nil {
			return SleepResponse{}, http.StatusInternalServerError, err
		}
		ss = ensured
		if ss != nil && ss.SleepState == platformstate.SleepStateSleeping {
			return SleepResponse{
				GatewayID:       gatewayID,
				SleepState:      platformstate.SleepStateSleeping,
				SleepEpoch:      ss.SleepEpoch,
				WakeMode:        ss.WakeMode,
				SnapshotRef:     ptrStringValue(ss.SnapshotRef),
				Forced:          force,
				AlreadySleeping: true,
			}, http.StatusOK, nil
		}
	}

	due, err := sleepdriver.ScheduleDue(ctx, o.store, gatewayID, ptrStringValue(pre.Root.OwnerUID))
	if err != nil {
		return SleepResponse{}, http.StatusServiceUnavailable, err
	}
	if due {
		return SleepResponse{}, http.StatusConflict, &SleepHTTPError{Status: http.StatusConflict, Code: "busy", Message: "owner automation due or missing next run time"}
	}
	payloadHash := ""
	if pre.Release != nil {
		payloadHash = pre.Release.PayloadHash
	}
	podName := asString(pre.Root.EphemeralWriter["podName"])
	podUID := asString(pre.Root.EphemeralWriter["podUid"])
	prevOrigin := ""
	var lastActivityAt int64
	var prevLastSeen map[string]string
	if ss != nil {
		lastActivityAt = ss.LastActivityAt
		if ss.ActiveEndpointOrigin != nil {
			prevOrigin = *ss.ActiveEndpointOrigin
		}
		if len(ss.LastSeenPosts) > 0 {
			prevLastSeen = make(map[string]string, len(ss.LastSeenPosts))
			maps.Copy(prevLastSeen, ss.LastSeenPosts)
		}
	}
	target := sleepdriver.GatewaySleepTarget{
		GatewayID:   gatewayID,
		Namespace:   o.namespace,
		PodName:     podName,
		PodUID:      podUID,
		Release:     int64(pre.Root.DesiredRelease),
		PayloadHash: payloadHash,

		WakeMode:       platformstate.WakeModeSnapshot,
		PreviousOrigin: prevOrigin,
		LastSeenPosts:  prevLastSeen,
	}

	if err := sleepdriver.PinSleepDeployment(ctx, o.driver, &target, &pre.Root); err != nil {
		if errors.Is(err, sleepdriver.ErrSleepInspection) {
			return SleepResponse{}, http.StatusServiceUnavailable, &SleepHTTPError{Status: http.StatusServiceUnavailable, Code: "sleep_unavailable", Message: "cannot inspect gateway workload"}
		}
		return SleepResponse{}, http.StatusConflict, &SleepHTTPError{Status: http.StatusConflict, Code: "gateway_not_sleepable", Message: err.Error()}
	}
	target.Preparation.Leader = o.ownerIdentity
	nowMs = o.now().UnixMilli()
	epoch, err := o.store.BeginSleepPrep(ctx, gatewayID, target.Preparation.Identity(), nowMs, nowMs+o.prepLeaseMs)
	if err != nil {
		var fence *platformstate.FenceMismatchError
		if errors.As(err, &fence) {
			return SleepResponse{}, http.StatusConflict, &SleepHTTPError{
				Status:  http.StatusConflict,
				Code:    "gateway_not_sleepable",
				Message: err.Error(),
			}
		}
		return SleepResponse{}, http.StatusInternalServerError, err
	}

	abortPrep := func(abortReason string) {
		abortCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if aErr := o.store.AbortSleepPrep(abortCtx, gatewayID, epoch, o.now().UnixMilli(), abortReason); aErr != nil {
			o.log(fmt.Sprintf("[sleep-admin] AbortSleepPrep failed gateway=%s epoch=%d: %s", gatewayID, epoch, aErr.Error()))
		}
	}

	target.SleepEpoch = epoch
	lastSeenPosts := target.LastSeenPosts
	recoverPrep := func(reason string) {
		live, err := o.store.CheckSleepPreconditions(ctx, gatewayID)
		if err != nil || live == nil {
			o.log(fmt.Sprintf("[sleep-admin] cannot revalidate preparation gateway=%s: %v", gatewayID, err))
			return
		}
		err = o.store.ResumePreparation(ctx, gatewayID, epoch, reason, target.ResumeOrigin(), func(root *platformstate.GatewayRoot, state *platformstate.GatewaySleepState, through int64) error {
			lease := sleepdriver.PreparationLease{Root: root, ReplayThroughMs: through, State: state, Owner: target.Preparation.Identity(), GatewayOwner: ptrStringValue(pre.Root.OwnerUID)}
			return sleepdriver.ResumeAfterFailedSleep(ctx, o.driver, o.supervisor, target, lease, o.now().UnixMilli(), lastSeenPosts)
		})
		if err != nil {
			o.log(fmt.Sprintf("[sleep-admin] resume after failed sleep gateway=%s: %v", gatewayID, err))
			return
		}
	}
	if o.supervisor != nil {
		prepResp, err := o.supervisor.PrepareSleep(ctx, target, sleepdriver.PrepareSleepRequest{
			Epoch:       epoch,
			GatewayID:   gatewayID,
			IdleSinceMs: lastActivityAt,
			Force:       force,
		})
		if err != nil {
			var busyErr *sleepdriver.PrepareSleepBusyError
			if errors.As(err, &busyErr) {
				abortPrep(busyErr.Error())
				msg := strings.TrimSpace(busyErr.Detail)
				if msg == "" {
					msg = busyErr.Error()
				}
				return SleepResponse{}, http.StatusConflict, &SleepHTTPError{
					Status:  http.StatusConflict,
					Code:    "busy",
					Message: msg,
					Active:  busyErr.Active,
					Detail:  busyErr.Detail,
				}
			}
			recoverPrep(fmt.Sprintf("prepare-sleep failed: %s", err.Error()))
			return SleepResponse{}, http.StatusBadGateway, &SleepHTTPError{
				Status:  http.StatusBadGateway,
				Code:    "prepare_sleep_failed",
				Message: fmt.Sprintf("prepare-sleep failed: %s", err.Error()),
			}
		}
		if !prepResp.Ready {
			recoverPrep("prepare-sleep reported ready=false")
			return SleepResponse{}, http.StatusBadGateway, &SleepHTTPError{
				Status:  http.StatusBadGateway,
				Code:    "prepare_sleep_failed",
				Message: "prepare-sleep reported ready=false",
			}
		}
		lastSeenPosts = prepResp.LastSeenPostByChannel
		// SECURITY INVARIANT: prepResp.NextScheduledWakeAt from the untrusted
		// container is ignored; next_scheduled_wake_at comes from PostgreSQL.
	}

	snapRef, err := sleepdriver.FreezePrepared(ctx, o.driver, o.store, target)
	if err != nil {
		recoverPrep(fmt.Sprintf("freeze failed: %s", err.Error()))
		if errors.Is(err, sleepdriver.ErrSleepUnsupported) {
			return SleepResponse{}, http.StatusConflict, &SleepHTTPError{
				Status:  http.StatusConflict,
				Code:    "sleep_unsupported",
				Message: err.Error(),
			}
		}
		return SleepResponse{}, http.StatusBadGateway, &SleepHTTPError{
			Status:  http.StatusBadGateway,
			Code:    "freeze_failed",
			Message: fmt.Sprintf("freeze failed: %s", err.Error()),
		}
	}

	commitNow := o.now().UnixMilli()
	// Tickets can change during prepare or freeze. The deployment is already
	// stopped, so preserve the snapshot and wake immediately on lookup failure.
	nextWakeAt, err := sleepdriver.ReadSchedule(ctx, o.store, gatewayID, ptrStringValue(pre.Root.OwnerUID))
	if err != nil {
		o.log(fmt.Sprintf("[sleep-admin] schedule lookup after freeze failed, requesting immediate wake gateway=%s: %s", gatewayID, err))
		nextWakeAt = new(int64(1)) // Due immediately even if the controller clock runs ahead.
	}
	snapHash := snapRef.PayloadHash
	if snapHash == "" {
		snapHash = payloadHash
	}
	snapRelease := snapRef.Release
	if snapRelease == 0 {
		snapRelease = int64(pre.Root.DesiredRelease)
	}
	if err := o.store.CommitSleeping(ctx, gatewayID, epoch, snapRef.ID, snapHash, snapRelease, nextWakeAt, lastSeenPosts, commitNow); err != nil {
		var fence *platformstate.FenceMismatchError
		if errors.As(err, &fence) {
			// Expired warm preparation recovery may have adopted this exact
			// object. A lost fence is not proof that it is unreferenced.
			o.log(fmt.Sprintf("[sleep-admin] CommitSleeping fence mismatch after freeze gateway=%s epoch=%d: %s", gatewayID, epoch, err.Error()))
			if snapRef.ID != "" && o.driver.Name() != sleepdriver.WarmPoolGCSDriverName {
				delCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				_ = o.driver.DeleteSnapshot(delCtx, target, snapRef)
				cancel()
			}
			return SleepResponse{}, http.StatusConflict, &SleepHTTPError{
				Status:  http.StatusConflict,
				Code:    "gateway_not_sleepable",
				Message: err.Error(),
			}
		}
		// Freeze already scaled the Deployment to 0 replicas. Do NOT delete
		// snapRef or call AbortSleepPrep (which would mark the gateway awake
		// with 0 replicas); leave the row in sleeping_prep so SleepReaper's
		// stuck-prep recovery restores the Deployment before reverting state.
		return SleepResponse{}, http.StatusInternalServerError, err
	}

	// Evict prior cleared-annotation markers for this gateway across sleep cycles.
	o.forgetClearedAnnotation(gatewayID, "")
	wakeMode := platformstate.WakeModeSnapshot
	if snapRef.ID == "" {
		wakeMode = platformstate.WakeModeColdBoot
	}
	return SleepResponse{
		GatewayID:   gatewayID,
		SleepState:  platformstate.SleepStateSleeping,
		SleepEpoch:  epoch,
		WakeMode:    wakeMode,
		SnapshotRef: snapRef.ID,
		Forced:      force,
	}, http.StatusOK, nil
}

func (o *SleepWakeOrchestrator) TouchActivityBatch(ctx context.Context, timestamps map[string]int64) error {
	if o == nil || o.store == nil {
		return &WakeHTTPError{Status: http.StatusServiceUnavailable, Code: "store_unavailable", Message: "sleep state store unavailable"}
	}
	return o.store.TouchActivityBatch(ctx, timestamps)
}

func (o *SleepWakeOrchestrator) Wake(ctx context.Context, gatewayID string, req WakeRequest) (WakeResponse, int, error) {
	if o == nil || o.store == nil {
		return WakeResponse{}, http.StatusServiceUnavailable, &WakeHTTPError{
			Status:  http.StatusServiceUnavailable,
			Code:    "wake_unavailable",
			Message: "sleep wake orchestrator unavailable",
		}
	}
	timeoutMs := DefaultWakeTimeoutMs
	if req.TimeoutMs != nil {
		if *req.TimeoutMs <= 0 {
			return WakeResponse{}, http.StatusBadRequest, &WakeHTTPError{
				Status:  http.StatusBadRequest,
				Code:    "invalid_timeout",
				Message: "timeoutMs must be a positive integer",
			}
		}
		timeoutMs = min(*req.TimeoutMs, MaxWakeTimeoutMs)
	}

	// If a stale event lost admission, its joiners still need independent
	// wake decisions. Keep their original wait budget across re-admission.
	ctx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMs)*time.Millisecond)
	defer cancel()
	until, _ := ctx.Deadline()
	// Initial admission belongs to the whole flight, even if its first
	// caller disconnects. A re-admitted joiner has only its remaining budget.
	admission := context.Background()
	for {
		resp, status, err := o.admitWake(ctx, admission, gatewayID, req, timeoutMs)
		if !errors.Is(err, errRetryWakeAdmission) {
			return resp, status, err
		}
		admission = ctx
		timeoutMs = int(time.Until(until).Milliseconds())
		if timeoutMs <= 0 || ctx.Err() != nil {
			return WakeResponse{}, http.StatusGatewayTimeout, &WakeHTTPError{Status: http.StatusGatewayTimeout, Code: "wake_timeout", Message: "timed out waiting for wake admission"}
		}
	}
}

var errRetryWakeAdmission = errors.New("wake event belongs to an earlier sleep cycle")

func staleWakeEvent(ss *platformstate.GatewaySleepState, at int64) bool {
	return at > 0 && ss.ReplayFromMs != nil && at < *ss.ReplayFromMs
}

func (o *SleepWakeOrchestrator) admitWake(ctx, admission context.Context, gatewayID string, req WakeRequest, timeoutMs int) (WakeResponse, int, error) {
	// Fast path: join an already-in-flight single-flight wake for this gateway.
	o.mu.Lock()
	if existing, ok := o.inFlight[gatewayID]; ok {
		if existing.waiters >= o.maxWaiters {
			o.mu.Unlock()
			return WakeResponse{}, http.StatusTooManyRequests, &WakeHTTPError{
				Status:     http.StatusTooManyRequests,
				Code:       "wake_rate_limited",
				Message:    "wake hold queue is full",
				RetryAfter: 2,
			}
		}
		existing.waiters++
		o.mu.Unlock()
		if req.Async {
			return o.awaitAsyncFlightReady(ctx, gatewayID, existing)
		}
		return o.awaitFlight(ctx, gatewayID, existing, time.Duration(timeoutMs)*time.Millisecond)
	}
	o.mu.Unlock()

	pre, err := o.store.CheckWakePreconditions(ctx, gatewayID, req.Reason)
	if err != nil {
		var wErr *WakeHTTPError
		if errors.As(err, &wErr) {
			return WakeResponse{}, wErr.Status, wErr
		}
		return WakeResponse{}, http.StatusInternalServerError, err
	}

	ss := pre.SleepState
	if ss == nil || ss.SleepState == platformstate.SleepStateAwake {
		origin := ""
		var epoch int64
		wakeMode := platformstate.WakeModeSnapshot
		if ss != nil {
			epoch = ss.SleepEpoch
			wakeMode = ss.WakeMode
			if ss.ActiveEndpointOrigin != nil {
				origin = *ss.ActiveEndpointOrigin
			}
		}
		if origin == "" {
			origin = o.fallbackOrigin(gatewayID)
		}
		return WakeResponse{
			GatewayID:     gatewayID,
			SleepState:    platformstate.SleepStateAwake,
			SleepEpoch:    epoch,
			Origin:        origin,
			WakeMode:      wakeMode,
			CacheTier:     "already_awake",
			WakeLatencyMs: 0,
		}, http.StatusOK, nil
	}

	if staleWakeEvent(ss, req.OccurredAtMs) {
		return WakeResponse{GatewayID: gatewayID, SleepState: ss.SleepState, SleepEpoch: ss.SleepEpoch}, http.StatusAccepted, nil
	}
	// Older release changes cleared the reference without removing the
	// portable archive. Never search earlier epochs or boot an empty home.
	if ss.SleepState == platformstate.SleepStateSleeping && ss.SleepDriver == platformstate.SleepDriverWarmPoolGCS &&
		ss.WakeMode == platformstate.WakeModeColdUpgrade && ss.SnapshotRef == nil && ss.SleepEpoch > 0 && o.driver != nil && o.driver.Name() == sleepdriver.WarmPoolGCSDriverName {
		if homes, ok := o.driver.(interface {
			UploadedHome(context.Context, string, int64) (string, error)
		}); ok {
			ref, err := homes.UploadedHome(ctx, gatewayID, ss.SleepEpoch)
			if err != nil {
				return WakeResponse{}, http.StatusServiceUnavailable, fmt.Errorf("verify legacy warm home: %w", err)
			}
			if ref != "" {
				if err := o.store.RelinkWarmHome(ctx, *ss, ref); err != nil {
					var fence *platformstate.FenceMismatchError
					if errors.As(err, &fence) {
						return WakeResponse{}, http.StatusConflict, errRetryWakeAdmission
					}
					return WakeResponse{}, http.StatusServiceUnavailable, err
				}
				ss.SnapshotRef = &ref
			}
		}
	}
	if ss.SleepState == platformstate.SleepStateSleeping && ss.SleepDriver == platformstate.SleepDriverWarmPoolGCS &&
		(strings.TrimSpace(ptrStringValue(ss.SnapshotRef)) == "" || o.driver == nil || o.driver.Name() != sleepdriver.WarmPoolGCSDriverName) {
		return WakeResponse{}, http.StatusConflict, &WakeHTTPError{Status: http.StatusConflict, Code: "gateway_not_wakeable", Message: "warm home archive or matching driver unavailable"}
	}
	if ss.SleepState == platformstate.SleepStateSleepingPrep {
		if req.Async && (req.Reason == "mattermost_post" || req.Reason == "mattermost_callback") {
			at := req.OccurredAtMs
			if at == 0 && ss.ReplayFromMs != nil {
				// Bind untimed legacy requests to the observed preparation.
				at = *ss.ReplayFromMs
			}
			if err := o.store.RequestMattermostWake(ctx, gatewayID, at); err != nil {
				return WakeResponse{}, http.StatusServiceUnavailable, err
			}
			return WakeResponse{GatewayID: gatewayID, SleepState: ss.SleepState, SleepEpoch: ss.SleepEpoch}, http.StatusAccepted, nil
		}
		return WakeResponse{}, http.StatusConflict, &WakeHTTPError{
			Status:  http.StatusConflict,
			Code:    "gateway_not_wakeable",
			Message: "gateway is preparing to sleep",
		}
	}
	if ss.SleepState == platformstate.SleepStateWaking {
		if req.Async {
			return WakeResponse{
				GatewayID:  gatewayID,
				SleepState: platformstate.SleepStateWaking,
				SleepEpoch: ss.SleepEpoch,
			}, http.StatusAccepted, nil
		}
		return o.pollUntilAwake(ctx, gatewayID, time.Duration(timeoutMs)*time.Millisecond)
	}

	// Single-flight admission under lock.
	o.mu.Lock()
	if existing, ok := o.inFlight[gatewayID]; ok {
		if existing.waiters >= o.maxWaiters {
			o.mu.Unlock()
			return WakeResponse{}, http.StatusTooManyRequests, &WakeHTTPError{
				Status:     http.StatusTooManyRequests,
				Code:       "wake_rate_limited",
				Message:    "wake hold queue is full",
				RetryAfter: 2,
			}
		}
		existing.waiters++
		o.mu.Unlock()
		if req.Async {
			return o.awaitAsyncFlightReady(ctx, gatewayID, existing)
		}
		return o.awaitFlight(ctx, gatewayID, existing, time.Duration(timeoutMs)*time.Millisecond)
	}

	allowed, _, resetAt := o.thrashLimiter.Take(gatewayID)
	if !allowed {
		o.mu.Unlock()
		retrySec := int(math.Ceil(resetAt.Sub(o.now()).Seconds()))
		if retrySec < 1 {
			retrySec = 1
		}
		return WakeResponse{}, http.StatusTooManyRequests, &WakeHTTPError{
			Status:     http.StatusTooManyRequests,
			Code:       "wake_rate_limited",
			Message:    "per-gateway wake rate limit exceeded",
			RetryAfter: retrySec,
		}
	}

	if o.driver == nil || sleepdriver.IsNoop(o.driver) {
		o.thrashLimiter.Refund(gatewayID)
		o.mu.Unlock()
		return WakeResponse{}, http.StatusServiceUnavailable, &WakeHTTPError{
			Status:  http.StatusServiceUnavailable,
			Code:    "sleep_driver_unavailable",
			Message: "sandbox sleep driver does not support wake",
		}
	}

	flight := &inFlightWake{
		ready:   make(chan struct{}),
		done:    make(chan struct{}),
		waiters: 1,
	}
	if req.Async {
		flight.waiters = 0
	}
	o.inFlight[gatewayID] = flight
	o.mu.Unlock()

	nowMs := o.now().UnixMilli()
	beginCtx, beginCancel := context.WithTimeout(admission, 10*time.Second)
	owner := o.ownerIdentity
	if ss.SleepDriver == platformstate.SleepDriverWarmPoolGCS {
		owner = platformstate.WarmRestoring
	}
	epoch, err := o.store.BeginWakeForEvent(beginCtx, gatewayID, owner, nowMs, nowMs+o.transitionLeaseMs, req.OccurredAtMs, ss.SleepEpoch)
	if err != nil {
		var fence *platformstate.FenceMismatchError
		if errors.As(err, &fence) {
			cur, gErr := o.store.GetSleepState(beginCtx, gatewayID)
			if gErr == nil && cur != nil && (cur.SleepEpoch != ss.SleepEpoch || staleWakeEvent(cur, req.OccurredAtMs)) {
				beginCancel()
				o.mu.Lock()
				delete(o.inFlight, gatewayID)
				o.thrashLimiter.Refund(gatewayID)
				o.mu.Unlock()
				flight.err = errRetryWakeAdmission
				close(flight.done)
				close(flight.ready)
				if !staleWakeEvent(cur, req.OccurredAtMs) {
					// Re-read eligibility and snapshot together within the original budget.
					return WakeResponse{}, 0, errRetryWakeAdmission
				}
				return WakeResponse{GatewayID: gatewayID, SleepState: cur.SleepState, SleepEpoch: cur.SleepEpoch}, http.StatusAccepted, nil
			}
			if gErr == nil && cur != nil && cur.SleepState == platformstate.SleepStateAwake {
				origin := ""
				if cur.ActiveEndpointOrigin != nil {
					origin = *cur.ActiveEndpointOrigin
				}
				if origin == "" {
					origin = o.fallbackOrigin(gatewayID)
				}
				resp := WakeResponse{
					GatewayID:     gatewayID,
					SleepState:    platformstate.SleepStateAwake,
					SleepEpoch:    cur.SleepEpoch,
					Origin:        origin,
					WakeMode:      cur.WakeMode,
					CacheTier:     "already_awake",
					WakeLatencyMs: 0,
				}
				beginCancel()
				o.mu.Lock()
				delete(o.inFlight, gatewayID)
				o.mu.Unlock()
				o.thrashLimiter.Refund(gatewayID)
				flight.epoch = cur.SleepEpoch
				flight.result = resp
				close(flight.done)
				close(flight.ready)
				return resp, http.StatusOK, nil
			}
			beginCancel()
			conflictErr := &WakeHTTPError{
				Status:  http.StatusConflict,
				Code:    "gateway_not_wakeable",
				Message: err.Error(),
			}
			o.mu.Lock()
			delete(o.inFlight, gatewayID)
			o.mu.Unlock()
			o.thrashLimiter.Refund(gatewayID)
			flight.err = conflictErr
			close(flight.done)
			close(flight.ready)
			return WakeResponse{}, http.StatusConflict, conflictErr
		}
		beginCancel()
		o.mu.Lock()
		delete(o.inFlight, gatewayID)
		o.mu.Unlock()
		o.thrashLimiter.Refund(gatewayID)
		if admission.Err() != nil {
			// Independent callers can retry within their own deadline.
			flight.err = errRetryWakeAdmission
			close(flight.done)
			close(flight.ready)
			return WakeResponse{}, http.StatusGatewayTimeout, &WakeHTTPError{Status: http.StatusGatewayTimeout, Code: "wake_timeout", Message: "timed out waiting for wake admission"}
		}
		failedErr := &WakeHTTPError{Status: http.StatusBadGateway, Code: "wake_failed", Message: err.Error()}
		flight.err = failedErr
		close(flight.done)
		close(flight.ready)
		return WakeResponse{}, http.StatusBadGateway, failedErr
	}
	beginCancel()

	flight.epoch = epoch
	close(flight.ready)

	go o.executeWake(gatewayID, pre, epoch, nowMs, flight)

	if req.Async {
		return WakeResponse{
			GatewayID:  gatewayID,
			SleepState: platformstate.SleepStateWaking,
			SleepEpoch: epoch,
		}, http.StatusAccepted, nil
	}
	return o.awaitFlight(ctx, gatewayID, flight, time.Duration(timeoutMs)*time.Millisecond)
}

func (o *SleepWakeOrchestrator) awaitAsyncFlightReady(ctx context.Context, gatewayID string, flight *inFlightWake) (WakeResponse, int, error) {
	defer func() {
		o.mu.Lock()
		if flight.waiters > 0 {
			flight.waiters--
		}
		o.mu.Unlock()
	}()
	select {
	case <-flight.ready:
	case <-ctx.Done():
		return WakeResponse{}, http.StatusGatewayTimeout, &WakeHTTPError{
			Status:  http.StatusGatewayTimeout,
			Code:    "wake_timeout",
			Message: "caller context cancelled while waiting for wake",
		}
	}
	select {
	case <-flight.done:
		if flight.err == errRetryWakeAdmission {
			return WakeResponse{}, 0, flight.err
		}
		if flight.err != nil {
			var wErr *WakeHTTPError
			if errors.As(flight.err, &wErr) {
				return WakeResponse{}, wErr.Status, wErr
			}
			return WakeResponse{}, http.StatusBadGateway, &WakeHTTPError{
				Status:  http.StatusBadGateway,
				Code:    "wake_failed",
				Message: flight.err.Error(),
			}
		}
		return flight.result, http.StatusOK, nil
	default:
		return WakeResponse{
			GatewayID:  gatewayID,
			SleepState: platformstate.SleepStateWaking,
			SleepEpoch: flight.epoch,
		}, http.StatusAccepted, nil
	}
}

func (o *SleepWakeOrchestrator) executeWake(gatewayID string, pre *WakePreconditionState, epoch, startedAtMs int64, flight *inFlightWake) {
	defer func() {
		o.mu.Lock()
		delete(o.inFlight, gatewayID)
		o.mu.Unlock()
		close(flight.done)
	}()

	wakeCtx, cancel := context.WithTimeout(context.Background(), o.executionTimeout)
	defer cancel()

	ss := pre.SleepState
	wakeMode := ss.WakeMode
	if wakeMode == "" {
		wakeMode = platformstate.WakeModeSnapshot
	}

	var snapID, storedSnapRef, snapHash string
	var snapRelease int64
	if ss.SnapshotRef != nil {
		storedSnapRef = strings.TrimSpace(*ss.SnapshotRef)
		snapID = storedSnapRef
	}
	if ss.SnapshotPayloadHash != nil {
		snapHash = *ss.SnapshotPayloadHash
	}
	if ss.SnapshotRelease != nil {
		snapRelease = *ss.SnapshotRelease
	}
	// If snapshot was invalidated for cold_upgrade or is absent, clear ref.ID so driver cold-boots.
	// Unlike CRIU snapshots, warm-pool-gcs /home/node tar.zst archives are
	// compatible across cold_upgrade release bumps, so preserve snapID only
	// when the stored snapshot itself was produced by warm-pool-gcs.
	isWarmPoolGCS := ss.SleepDriver == platformstate.SleepDriverWarmPoolGCS
	if isWarmPoolGCS {
		// A failed older wake may have left cold_boot alongside a valid home.
		wakeMode = sleepdriver.WarmWakeMode(wakeMode, snapRelease, int64(pre.Root.DesiredRelease))
	} else if wakeMode == platformstate.WakeModeColdBoot || wakeMode == platformstate.WakeModeColdUpgrade {
		snapID = ""
	}
	if snapID == "" && wakeMode == platformstate.WakeModeSnapshot {
		wakeMode = platformstate.WakeModeColdBoot
	}

	payloadHash := ""
	var gwImage, edgeImage string
	if pre.Release != nil {
		payloadHash = pre.Release.PayloadHash
		gwImage, edgeImage = releaseImagesFromPayload(pre.Release.Payload)
	}
	podName := asString(pre.Root.EphemeralWriter["podName"])
	podUID := asString(pre.Root.EphemeralWriter["podUid"])
	prevOrigin := ""
	if ss.ActiveEndpointOrigin != nil {
		prevOrigin = *ss.ActiveEndpointOrigin
	}
	lastSeen := make(map[string]string, len(ss.LastSeenPosts))
	maps.Copy(lastSeen, ss.LastSeenPosts)

	target := sleepdriver.GatewaySleepTarget{
		GatewayID:      gatewayID,
		Namespace:      o.namespace,
		PodName:        podName,
		PodUID:         podUID,
		Release:        int64(pre.Root.DesiredRelease),
		PayloadHash:    payloadHash,
		SleepEpoch:     epoch,
		WakeMode:       wakeMode,
		PreviousOrigin: prevOrigin,
		LastSeenPosts:  lastSeen,
		RevisionID:     gatewayID,
		OwnerUID:       ptrStringValue(pre.Root.OwnerUID),
		BuilderSlug:    ptrStringValue(pre.Root.BuilderSlug),
		GatewayImage:   gwImage,
		EdgeImage:      edgeImage,
	}
	ref := sleepdriver.SnapshotRef{
		Driver:      ss.SleepDriver,
		ID:          snapID,
		PayloadHash: snapHash,
		Release:     snapRelease,
	}

	promotedWarmPod := false
	abortWake := func(abortErr error, restoreAttempted bool) {
		if promotedWarmPod {
			// A live bare Pod cannot be rolled back by clearing a Deployment
			// annotation. Keep waking fenced for reinspection and PostWake.
			flight.err = abortErr
			return
		}
		abortMode := platformstate.WakeModeColdBoot
		if wakeMode == platformstate.WakeModeColdUpgrade {
			abortMode = platformstate.WakeModeColdUpgrade
		} else if (isWarmPoolGCS || !restoreAttempted) && wakeMode == platformstate.WakeModeSnapshot {
			abortMode = platformstate.WakeModeSnapshot
		}
		abortCtx, abortCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer abortCancel()
		if isWarmPoolGCS {
			// No restore annotations exist on a bare Pod.
			if err := o.store.AbortWake(abortCtx, gatewayID, epoch, o.now().UnixMilli(), abortMode, abortErr.Error()); err != nil {
				abortErr = errors.Join(abortErr, err)
			}
			flight.err = abortErr
			return
		}
		candidates := o.getPendingAnnotationClears(gatewayID)
		if restoreAttempted && snapID != "" && !slices.Contains(candidates, snapID) {
			candidates = append(candidates, snapID)
		}
		if len(candidates) == 0 && (abortMode == platformstate.WakeModeColdBoot || abortMode == platformstate.WakeModeColdUpgrade) && storedSnapRef != "" {
			candidates = append(candidates, storedSnapRef)
		}
		if len(candidates) > 0 {
			if !restoreAttempted {
				for _, id := range candidates {
					o.recordPendingAnnotationClear(gatewayID, id)
				}
			} else if cleaner, ok := o.driver.(sleepdriver.RestoreAnnotationCleaner); ok {
				// Clean up stale restore annotations (scaling down the aborted
				// Deployment only while it still carries that exact annotation)
				// BEFORE AbortWake releases the wake epoch row, so another
				// orchestrator cannot start a new wake concurrently with cleanup.
				for _, id := range candidates {
					cleared, clearErr := o.clearRestoreAnnotationWithStopFallback(abortCtx, cleaner, target, id)
					if clearErr != nil {
						o.recordPendingAnnotationClear(gatewayID, id)
						o.log(fmt.Sprintf("[sleep-wake] ClearRestoreAnnotation on abort failed gateway=%s epoch=%d snapshot=%s: %s", gatewayID, epoch, id, clearErr.Error()))
					} else if !cleared {
						o.recordPendingAnnotationClear(gatewayID, id)
						o.log(fmt.Sprintf("[sleep-wake] ClearRestoreAnnotation on abort deferred gateway=%s epoch=%d snapshot=%s", gatewayID, epoch, id))
					} else {
						o.markAnnotationCleared(gatewayID, id)
					}
				}
			} else {
				for _, id := range candidates {
					o.recordPendingAnnotationClear(gatewayID, id)
				}
			}
		}
		dbAbortCtx, dbAbortCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer dbAbortCancel()
		if aErr := o.store.AbortWake(dbAbortCtx, gatewayID, epoch, o.now().UnixMilli(), abortMode, abortErr.Error()); aErr != nil {
			o.log(fmt.Sprintf("[sleep-wake] AbortWake failed gateway=%s epoch=%d: %s", gatewayID, epoch, aErr.Error()))
		}
		flight.err = abortErr
	}

	if pendingSnapIDs := o.pendingAnnotationsForWake(gatewayID, wakeMode, snapID, storedSnapRef); len(pendingSnapIDs) > 0 {
		if cleaner, ok := o.driver.(sleepdriver.RestoreAnnotationCleaner); ok {
			for _, pendingSnapID := range pendingSnapIDs {
				cleared, clearErr := o.clearRestoreAnnotationWithStopFallback(wakeCtx, cleaner, target, pendingSnapID)
				if clearErr != nil {
					o.recordPendingAnnotationClear(gatewayID, pendingSnapID)
					o.log(fmt.Sprintf("[sleep-wake] ClearRestoreAnnotation retry before wake failed gateway=%s epoch=%d snapshot=%s: %s", gatewayID, epoch, pendingSnapID, clearErr.Error()))
					abortWake(fmt.Errorf("clear stale restore annotation failed: %w", clearErr), false)
					return
				}
				if !cleared {
					o.recordPendingAnnotationClear(gatewayID, pendingSnapID)
					o.log(fmt.Sprintf("[sleep-wake] ClearRestoreAnnotation retry before wake deferred gateway=%s epoch=%d snapshot=%s", gatewayID, epoch, pendingSnapID))
					abortWake(fmt.Errorf("clear stale restore annotation deferred for %s: deployment still active", pendingSnapID), false)
					return
				}
				o.markAnnotationCleared(gatewayID, pendingSnapID)
			}
		}
	}
	if snapID != "" {
		o.forgetClearedAnnotation(gatewayID, snapID)
	}

	wakeRes, err := o.driver.Restore(wakeCtx, target, ref)
	if err != nil {
		abortWake(fmt.Errorf("restore failed: %w", err), true)
		return
	}
	promotedWarmPod = isWarmPoolGCS
	if promotedWarmPod {
		if err := o.store.MarkWarmPostWake(wakeCtx, gatewayID, epoch); err != nil {
			flight.err = fmt.Errorf("fence warm PostWake: %w", err)
			return
		}
	}
	origin := strings.TrimSpace(wakeRes.Origin)
	if origin == "" {
		origin = o.fallbackOrigin(gatewayID)
	}

	restoredPodName := wakeRes.PodName
	if restoredPodName == "" {
		restoredPodName = podName
	}
	restoredPodUID := wakeRes.PodUID

	if o.supervisor != nil {
		postReq := sleepdriver.PostWakeRequest{
			Epoch:                 epoch,
			GatewayID:             gatewayID,
			WakeMode:              wakeMode,
			SleptAtMs:             ss.ReplayFrom(),
			LastSeenPostByChannel: lastSeen,
		}
		postTarget := target
		postTarget.PodName = restoredPodName
		postTarget.PodUID = restoredPodUID
		postResp, err := sleepdriver.PostWake(wakeCtx, o.store, o.supervisor, origin, postTarget, postReq)
		if err != nil {
			abortWake(fmt.Errorf("post-wake failed: %w", err), true)
			return
		}
		if !postResp.Ready {
			abortWake(errors.New("post-wake reported ready=false"), true)
			return
		}
		if postResp.PodUID != "" {
			if promotedWarmPod && postResp.PodUID != restoredPodUID {
				abortWake(errors.New("post-wake returned a different warm pod UID"), true)
				return
			}
			restoredPodUID = postResp.PodUID
		}
	}

	// Warm pre-bind already installed this writer. Rebinding here could
	// overwrite a newer slot after a delayed PostWake response.
	if !promotedWarmPod && pre.Root.EphemeralWriter != nil && restoredPodUID != "" {
		if err := o.store.RebindEphemeralWriter(wakeCtx, gatewayID, restoredPodName, restoredPodUID); err != nil {
			abortWake(fmt.Errorf("rebind ephemeralWriter failed: %w", err), true)
			return
		}
	}

	completedAtMs := o.now().UnixMilli()
	if promotedWarmPod {
		verifier, ok := o.driver.(interface {
			VerifyWarmWriter(context.Context, sleepdriver.GatewaySleepTarget, sleepdriver.WakeResult) error
		})
		if !ok {
			flight.err = errors.New("warm writer verification unavailable")
			return
		}
		if err := verifier.VerifyWarmWriter(wakeCtx, target, wakeRes); err != nil {
			flight.err = fmt.Errorf("verify warm writer after PostWake: %w", err)
			return
		}
		err = o.store.CommitWarmAwake(wakeCtx, gatewayID, epoch, restoredPodName, restoredPodUID, origin)
	} else {
		err = o.store.CommitAwake(wakeCtx, gatewayID, epoch, origin, completedAtMs)
	}
	if err != nil {
		// CommitAwake may have committed in Postgres before wakeCtx expired or
		// the connection dropped. Re-read durable sleep state with a fresh
		// context BEFORE touching the running Deployment, because a healthy
		// snapshot wake intentionally leaves its restore annotation on the
		// running Deployment.
		verifyCtx, verifyCancel := context.WithTimeout(context.Background(), 10*time.Second)
		curState, stateErr := o.store.GetSleepState(verifyCtx, gatewayID)
		verifyCancel()
		if stateErr != nil {
			if promotedWarmPod {
				flight.err = fmt.Errorf("commit warm wake uncertain: %w", err)
				return
			}
			// Cannot confirm whether CommitAwake committed or this epoch is
			// still owned. Do NOT scale down a potentially awake workload;
			// attempt only a fenced AbortWake (rejected if already awake or
			// superseded) and surface the error.
			abortMode := platformstate.WakeModeColdBoot
			if wakeMode == platformstate.WakeModeColdUpgrade {
				abortMode = platformstate.WakeModeColdUpgrade
			}
			dbAbortCtx, dbAbortCancel := context.WithTimeout(context.Background(), 10*time.Second)
			if aErr := o.store.AbortWake(dbAbortCtx, gatewayID, epoch, o.now().UnixMilli(), abortMode, fmt.Sprintf("commit awake failed: %s", err.Error())); aErr != nil {
				o.log(fmt.Sprintf("[sleep-wake] AbortWake after uncertain CommitAwake failed gateway=%s epoch=%d: %s", gatewayID, epoch, aErr.Error()))
			}
			dbAbortCancel()
			if snapID != "" {
				o.recordPendingAnnotationClear(gatewayID, snapID)
			}
			flight.err = fmt.Errorf("commit awake failed: %w", err)
			return
		}
		if curState != nil && curState.SleepState == platformstate.SleepStateAwake && curState.SleepEpoch == epoch {
			// CommitAwake actually persisted before the client-side error;
			// complete the wake normally without touching the healthy pod.
			if curState.ActiveEndpointOrigin != nil && strings.TrimSpace(*curState.ActiveEndpointOrigin) != "" {
				origin = strings.TrimSpace(*curState.ActiveEndpointOrigin)
			}
		} else if curState == nil || curState.SleepState != platformstate.SleepStateWaking || curState.SleepEpoch != epoch {
			// Epoch is no longer owned (already superseded or transitioned);
			// skip workload cleanup and AbortWake.
			flight.err = fmt.Errorf("commit awake failed: %w", err)
			return
		} else {
			// Confirmed row is still waking at our exact epoch: safe to run
			// pre-AbortWake cleanup + fenced AbortWake.
			abortWake(fmt.Errorf("commit awake failed: %w", err), true)
			return
		}
	}
	o.forgetClearedAnnotation(gatewayID, "")

	latencyMs := wakeRes.WakeLatencyMs
	if latencyMs <= 0 {
		latencyMs = max(int64(0), completedAtMs-startedAtMs)
	}
	cacheTier := wakeRes.CacheTier
	if cacheTier == "" {
		switch wakeMode {
		case platformstate.WakeModeColdUpgrade:
			cacheTier = "cold_upgrade"
		case platformstate.WakeModeColdBoot:
			cacheTier = "cold_boot"
		default:
			cacheTier = "warm"
		}
	}

	flight.result = WakeResponse{
		GatewayID:     gatewayID,
		SleepState:    platformstate.SleepStateAwake,
		SleepEpoch:    epoch,
		Origin:        origin,
		WakeMode:      wakeMode,
		CacheTier:     cacheTier,
		WakeLatencyMs: latencyMs,
	}
}

func (o *SleepWakeOrchestrator) awaitFlight(ctx context.Context, gatewayID string, flight *inFlightWake, timeout time.Duration) (WakeResponse, int, error) {
	defer func() {
		o.mu.Lock()
		if flight.waiters > 0 {
			flight.waiters--
		}
		o.mu.Unlock()
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-flight.done:
		if flight.err == errRetryWakeAdmission {
			return WakeResponse{}, 0, flight.err
		}
		if flight.err != nil {
			var wErr *WakeHTTPError
			if errors.As(flight.err, &wErr) {
				return WakeResponse{}, wErr.Status, wErr
			}
			return WakeResponse{}, http.StatusBadGateway, &WakeHTTPError{
				Status:  http.StatusBadGateway,
				Code:    "wake_failed",
				Message: flight.err.Error(),
			}
		}
		return flight.result, http.StatusOK, nil
	case <-timer.C:
		return WakeResponse{}, http.StatusGatewayTimeout, &WakeHTTPError{
			Status:  http.StatusGatewayTimeout,
			Code:    "wake_timeout",
			Message: fmt.Sprintf("gateway %s did not wake within %dms", gatewayID, timeout.Milliseconds()),
		}
	case <-ctx.Done():
		return WakeResponse{}, http.StatusGatewayTimeout, &WakeHTTPError{
			Status:  http.StatusGatewayTimeout,
			Code:    "wake_timeout",
			Message: "caller context cancelled while waiting for wake",
		}
	}
}

func (o *SleepWakeOrchestrator) pollUntilAwake(ctx context.Context, gatewayID string, timeout time.Duration) (WakeResponse, int, error) {
	started := o.now().UnixMilli()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-deadline.C:
			return WakeResponse{}, http.StatusGatewayTimeout, &WakeHTTPError{
				Status:  http.StatusGatewayTimeout,
				Code:    "wake_timeout",
				Message: fmt.Sprintf("gateway %s remained waking past %dms", gatewayID, timeout.Milliseconds()),
			}
		case <-ctx.Done():
			return WakeResponse{}, http.StatusGatewayTimeout, &WakeHTTPError{
				Status:  http.StatusGatewayTimeout,
				Code:    "wake_timeout",
				Message: "caller context cancelled while waiting for wake",
			}
		case <-ticker.C:
			cur, err := o.store.GetSleepState(ctx, gatewayID)
			if err != nil {
				return WakeResponse{}, http.StatusInternalServerError, err
			}
			if cur == nil {
				return WakeResponse{}, http.StatusNotFound, &WakeHTTPError{Status: http.StatusNotFound, Code: "gateway_not_found", Message: "gateway sleep state missing"}
			}
			if cur.SleepState == platformstate.SleepStateAwake {
				origin := ""
				if cur.ActiveEndpointOrigin != nil {
					origin = *cur.ActiveEndpointOrigin
				}
				if origin == "" {
					origin = o.fallbackOrigin(gatewayID)
				}
				return WakeResponse{
					GatewayID:     gatewayID,
					SleepState:    platformstate.SleepStateAwake,
					SleepEpoch:    cur.SleepEpoch,
					Origin:        origin,
					WakeMode:      cur.WakeMode,
					CacheTier:     "warm",
					WakeLatencyMs: max(int64(0), o.now().UnixMilli()-started),
				}, http.StatusOK, nil
			}
			if cur.SleepState == platformstate.SleepStateSleeping {
				return WakeResponse{}, http.StatusBadGateway, &WakeHTTPError{
					Status:  http.StatusBadGateway,
					Code:    "wake_failed",
					Message: "in-progress wake aborted back to sleeping",
				}
			}
		}
	}
}

func handleSleepWake(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		gatewayID := strings.TrimSpace(r.PathValue("gatewayId"))
		if !isValidGatewayID(gatewayID) {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": "invalid gatewayId",
				"code":  "invalid_gateway_id",
			})
			return
		}
		var req WakeRequest
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": "malformed JSON request body",
				"code":  "invalid_request",
			})
			return
		}
		if !validWakeReasons[req.Reason] {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": fmt.Sprintf("invalid wake reason %q", req.Reason),
				"code":  "invalid_reason",
			})
			return
		}
		if req.OccurredAtMs < 0 || (req.OccurredAtMs != 0 && (!req.Async || (req.Reason != "mattermost_post" && req.Reason != "mattermost_callback"))) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid wake event timestamp", "code": "invalid_request"})
			return
		}
		if req.TimeoutMs != nil && *req.TimeoutMs <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": "timeoutMs must be a positive integer",
				"code":  "invalid_timeout",
			})
			return
		}
		if deps.SleepOrchestrator == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"error": "sleep wake orchestrator unavailable",
				"code":  "wake_unavailable",
			})
			return
		}

		resp, status, err := deps.SleepOrchestrator.Wake(r.Context(), gatewayID, req)
		if err != nil {
			var wErr *WakeHTTPError
			if errors.As(err, &wErr) {
				if wErr.RetryAfter > 0 {
					w.Header().Set("Retry-After", strconv.Itoa(wErr.RetryAfter))
				}
				writeJSON(w, wErr.Status, map[string]any{
					"error": wErr.Message,
					"code":  wErr.Code,
				})
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"error": err.Error(),
				"code":  "internal_error",
			})
			return
		}
		writeJSON(w, status, resp)
	}
}

type sleepActivityRequest struct {
	Gateways map[string]int64 `json:"gateways"`
}

func handleSleepActivity(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req sleepActivityRequest
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256*1024))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": "malformed JSON request body",
				"code":  "invalid_request",
			})
			return
		}
		if req.Gateways == nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": "gateways map is required",
				"code":  "invalid_request",
			})
			return
		}
		if len(req.Gateways) > MaxSleepActivityBatchSize {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": fmt.Sprintf("activity batch exceeds maximum of %d entries", MaxSleepActivityBatchSize),
				"code":  "batch_too_large",
			})
			return
		}
		nowFn := deps.Now
		if nowFn == nil {
			nowFn = time.Now
		}
		maxAllowedTs := nowFn().UnixMilli() + maxFutureActivitySkewMs
		for gwID, ts := range req.Gateways {
			if !isValidGatewayID(gwID) || ts <= 0 || ts > maxAllowedTs {
				writeJSON(w, http.StatusBadRequest, map[string]any{
					"error": fmt.Sprintf("invalid gateway activity entry %q", gwID),
					"code":  "invalid_request",
				})
				return
			}
		}

		if len(req.Gateways) > 0 {
			switch {
			case deps.SleepOrchestrator != nil:
				if err := deps.SleepOrchestrator.TouchActivityBatch(r.Context(), req.Gateways); err != nil {
					writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error(), "code": "internal_error"})
					return
				}
			case deps.Store != nil && deps.Store.SleepState != nil:
				if err := deps.Store.SleepState.TouchActivityBatch(r.Context(), req.Gateways); err != nil {
					writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error(), "code": "internal_error"})
					return
				}
			default:
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "sleep state store unavailable", "code": "store_unavailable"})
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"accepted": len(req.Gateways)})
	}
}

func decodeAdminWakeBody(r *http.Request) (string, error) {
	body, err := decodeJSONObjectBody(r)
	if err != nil {
		return "", err
	}
	for k := range body {
		if k != "reason" {
			return "", fmt.Errorf("unknown field %q", k)
		}
	}
	var reason string
	if raw, ok := body["reason"]; ok && raw != nil {
		s, isStr := raw.(string)
		if !isStr {
			return "", errors.New("reason must be a string")
		}
		reason = strings.TrimSpace(s)
		if reason == "" {
			return "", errors.New("reason must not be empty")
		}
	}
	return reason, nil
}

func decodeAdminSleepBody(r *http.Request) (string, bool, error) {
	body, err := decodeJSONObjectBody(r)
	if err != nil {
		return "", false, err
	}
	for k := range body {
		if k != "reason" && k != "force" {
			return "", false, fmt.Errorf("unknown field %q", k)
		}
	}
	var reason string
	if raw, ok := body["reason"]; ok && raw != nil {
		s, isStr := raw.(string)
		if !isStr {
			return "", false, errors.New("reason must be a string")
		}
		reason = strings.TrimSpace(s)
		if reason == "" {
			return "", false, errors.New("reason must not be empty")
		}
	}
	var force bool
	if raw, ok := body["force"]; ok && raw != nil {
		b, isBool := raw.(bool)
		if !isBool {
			return "", false, errors.New("force must be a boolean")
		}
		force = b
	}
	return reason, force, nil
}

func writeStandbyLeaderRequired(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	w.Header().Set("X-Octogee-Leader-Required", "true")
	writeJSON(w, http.StatusServiceUnavailable, map[string]any{
		"error": "Standby replica cannot serve sleep control",
		"code":  "leader_required",
	})
}

func sleepPreActionStatus(pre *WakePreconditionState, driverName string) map[string]any {
	curState := platformstate.SleepStateAwake
	var curEpoch int64
	wakeMode := platformstate.WakeModeSnapshot
	if pre.SleepState != nil {
		curState = pre.SleepState.SleepState
		curEpoch = pre.SleepState.SleepEpoch
		if pre.SleepState.WakeMode != "" {
			wakeMode = pre.SleepState.WakeMode
		}
		if pre.SleepState.SleepDriver != "" {
			driverName = pre.SleepState.SleepDriver
		}
	}
	return map[string]any{
		"desiredStatus":  pre.Root.DesiredStatus,
		"desiredRelease": pre.Root.DesiredRelease,
		"sleepState":     curState,
		"sleepEpoch":     curEpoch,
		"wakeMode":       wakeMode,
		"sleepDriver":    driverName,
	}
}

func handleAdminWakeGateway(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		id := strings.TrimSpace(r.PathValue("id"))
		if !isValidGatewayID(id) {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": "invalid gatewayId",
				"code":  "invalid_gateway_id",
			})
			return
		}
		operatorReason, err := decodeAdminWakeBody(r)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": err.Error(),
				"code":  "invalid_request",
			})
			return
		}
		if deps.SleepOrchestrator == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"error": "sleep wake orchestrator unavailable",
				"code":  "wake_unavailable",
			})
			return
		}

		pre, err := deps.SleepOrchestrator.CheckAdminWake(ctx, id)
		if err != nil {
			var wErr *WakeHTTPError
			if errors.As(err, &wErr) {
				if wErr.RetryAfter > 0 {
					w.Header().Set("Retry-After", strconv.Itoa(wErr.RetryAfter))
				}
				writeJSON(w, wErr.Status, map[string]any{
					"error": wErr.Message,
					"code":  wErr.Code,
				})
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"error": err.Error(),
				"code":  "internal_error",
			})
			return
		}

		why := adminFleetRequestReason
		if operatorReason != "" {
			why = operatorReason
		}
		mutation := map[string]any{
			"kind":      "wake-gateway",
			"gatewayId": id,
		}
		if operatorReason != "" {
			mutation["reason"] = operatorReason
		}
		if pre.SleepState == nil || pre.SleepState.SleepState == platformstate.SleepStateAwake {
			mutation["alreadyAwake"] = true
		}

		input := MutationInput{
			Req:             r,
			What:            "wake gateway",
			Why:             why,
			Target:          map[string]any{"gatewayId": id},
			PreActionStatus: sleepPreActionStatus(pre, deps.SleepOrchestrator.DriverName()),
			Mutation:        mutation,
		}

		if IsDryRunRequest(r) {
			WriteDryRunResponse(w, BuildDryRunPlan(input))
			return
		}

		if deps.LeaderStatus != nil && !deps.LeaderStatus().IsLeader {
			writeStandbyLeaderRequired(w)
			return
		}

		type wakeOutcome struct {
			status int
			body   map[string]any
		}
		var retryAfter int
		_, out, runErr := RunAuditedMutation(ctx, deps.Auditor, input, nil, func(aCtx context.Context, claim AuditClaim) (wakeOutcome, MutationClassification, error) {
			resp, status, wErr := deps.SleepOrchestrator.Wake(aCtx, id, WakeRequest{Reason: "admin"})
			if wErr != nil {
				var httpErr *WakeHTTPError
				if errors.As(wErr, &httpErr) {
					retryAfter = httpErr.RetryAfter
					return wakeOutcome{}, MutationClassification{Outcome: "failed", Error: httpErr.Message}, &HTTPRefusalError{
						Status: httpErr.Status,
						Body: map[string]any{
							"error": httpErr.Message,
							"code":  httpErr.Code,
						},
					}
				}
				return wakeOutcome{}, MutationClassification{Outcome: "failed", Error: wErr.Error()}, wErr
			}
			payload := map[string]any{
				"gatewayId":   resp.GatewayID,
				"sleepState":  resp.SleepState,
				"sleepEpoch":  resp.SleepEpoch,
				"operationId": claim.AuditID,
			}
			if resp.Origin != "" {
				payload["origin"] = resp.Origin
			}
			if resp.WakeMode != "" {
				payload["wakeMode"] = resp.WakeMode
			}
			if resp.CacheTier != "" {
				payload["cacheTier"] = resp.CacheTier
			}
			if resp.WakeLatencyMs > 0 {
				payload["wakeLatencyMs"] = resp.WakeLatencyMs
			}
			if status == 0 {
				status = http.StatusOK
			}
			return wakeOutcome{status: status, body: payload}, MutationClassification{Outcome: "completed"}, nil
		})
		if runErr != nil {
			if retryAfter > 0 {
				w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			}
			if RespondAuditOrRefusalError(w, runErr) {
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"error": runErr.Error(),
				"code":  "internal_error",
			})
			return
		}
		writeJSON(w, out.status, out.body)
	}
}

func handleAdminSleepGateway(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		id := strings.TrimSpace(r.PathValue("id"))
		if !isValidGatewayID(id) {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": "invalid gatewayId",
				"code":  "invalid_gateway_id",
			})
			return
		}
		operatorReason, force, err := decodeAdminSleepBody(r)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": err.Error(),
				"code":  "invalid_request",
			})
			return
		}
		if deps.SleepOrchestrator == nil && deps.SleepTrigger == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"error": "sleep orchestrator unavailable",
				"code":  "sleep_unavailable",
			})
			return
		}

		var pre *WakePreconditionState
		driverName := sleepdriver.NoopDriverName
		if deps.SleepOrchestrator != nil {
			driverName = deps.SleepOrchestrator.DriverName()
			pre, err = deps.SleepOrchestrator.CheckAdminSleep(ctx, id)
			if err != nil {
				var sErr *SleepHTTPError
				if errors.As(err, &sErr) {
					body := map[string]any{
						"error": sErr.Message,
						"code":  sErr.Code,
					}
					if len(sErr.Active) > 0 {
						body["active"] = sErr.Active
					}
					if sErr.Detail != "" {
						body["detail"] = sErr.Detail
					}
					writeJSON(w, sErr.Status, body)
					return
				}
				writeJSON(w, http.StatusInternalServerError, map[string]any{
					"error": err.Error(),
					"code":  "internal_error",
				})
				return
			}
		}

		why := adminFleetRequestReason
		if operatorReason != "" {
			why = operatorReason
		}
		mutation := map[string]any{
			"kind":      "sleep-gateway",
			"gatewayId": id,
			"force":     force,
		}
		if operatorReason != "" {
			mutation["reason"] = operatorReason
		}
		if pre != nil && pre.SleepState != nil && pre.SleepState.SleepState == platformstate.SleepStateSleeping {
			mutation["alreadySleeping"] = true
		}

		preStatus := map[string]any{"sleepDriver": driverName}
		if pre != nil {
			preStatus = sleepPreActionStatus(pre, driverName)
		}

		input := MutationInput{
			Req:             r,
			What:            "put gateway to sleep",
			Why:             why,
			Target:          map[string]any{"gatewayId": id},
			PreActionStatus: preStatus,
			Mutation:        mutation,
			Forced:          force,
		}

		if IsDryRunRequest(r) {
			WriteDryRunResponse(w, BuildDryRunPlan(input))
			return
		}

		if deps.LeaderStatus != nil && !deps.LeaderStatus().IsLeader {
			writeStandbyLeaderRequired(w)
			return
		}

		trigger := deps.SleepTrigger
		if trigger == nil {
			trigger = deps.SleepOrchestrator.TriggerSleep
		}

		type sleepOutcome struct {
			status int
			body   map[string]any
		}
		_, out, runErr := RunAuditedMutation(ctx, deps.Auditor, input, nil, func(aCtx context.Context, claim AuditClaim) (sleepOutcome, MutationClassification, error) {
			resp, status, sErr := trigger(aCtx, id, operatorReason, force)
			if sErr != nil {
				var httpErr *SleepHTTPError
				if errors.As(sErr, &httpErr) {
					body := map[string]any{
						"error": httpErr.Message,
						"code":  httpErr.Code,
					}
					if len(httpErr.Active) > 0 {
						body["active"] = httpErr.Active
					}
					if httpErr.Detail != "" {
						body["detail"] = httpErr.Detail
					}
					return sleepOutcome{}, MutationClassification{Outcome: "failed", Error: httpErr.Message}, &HTTPRefusalError{
						Status: httpErr.Status,
						Body:   body,
					}
				}
				return sleepOutcome{}, MutationClassification{Outcome: "failed", Error: sErr.Error()}, sErr
			}
			payload := map[string]any{
				"gatewayId":   resp.GatewayID,
				"sleepState":  resp.SleepState,
				"sleepEpoch":  resp.SleepEpoch,
				"operationId": claim.AuditID,
			}
			if resp.WakeMode != "" {
				payload["wakeMode"] = resp.WakeMode
			}
			if resp.SnapshotRef != "" {
				payload["snapshotRef"] = resp.SnapshotRef
			}
			if resp.Forced {
				payload["forced"] = true
			}
			if resp.AlreadySleeping {
				payload["alreadySleeping"] = true
			}
			if status == 0 {
				status = http.StatusOK
			}
			return sleepOutcome{status: status, body: payload}, MutationClassification{Outcome: "completed"}, nil
		})
		if runErr != nil {
			if RespondAuditOrRefusalError(w, runErr) {
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"error": runErr.Error(),
				"code":  "internal_error",
			})
			return
		}
		writeJSON(w, out.status, out.body)
	}
}

func releaseImagesFromPayload(payload map[string]any) (gwImage, edgeImage string) {
	if payload == nil {
		return "", ""
	}
	if profiles, ok := payload["profileImages"].(map[string]any); ok {
		iso, ok := profiles["isolated"].(map[string]any)
		if !ok {
			iso, _ = profiles["builder"].(map[string]any)
		}
		if iso != nil {
			gwImage = sleepdriver.FormatImageRef(asString(iso["imageRepository"]), asString(iso["imageTag"]))
		}
	}
	if gwImage == "" {
		gwImage = sleepdriver.FormatImageRef(asString(payload["imageRepository"]), asString(payload["imageTag"]))
	}
	if edge, ok := payload["gatewayEdgeImage"].(map[string]any); ok {
		edgeImage = sleepdriver.FormatImageRef(asString(edge["imageRepository"]), asString(edge["imageTag"]))
	}
	return gwImage, edgeImage
}

// ClaimDirectWarmPod claims a pre-warmed standby "S" pod directly for a newly
// allocated isolated Builder (cold boot with no prior snapshot) and records the
// gateway as awake in gateway_sleep_state.
func (o *SleepWakeOrchestrator) ClaimDirectWarmPod(ctx context.Context, root platformstate.GatewayRoot, relPayload map[string]any) (sleepdriver.WakeResult, error) {
	if o == nil || o.driver == nil || o.driver.Name() != sleepdriver.WarmPoolGCSDriverName {
		return sleepdriver.WakeResult{}, errors.New("warm-pool-gcs driver is not active")
	}
	if _, busy := o.directClaimsInFlight.LoadOrStore(root.GatewayID, struct{}{}); busy {
		return sleepdriver.WakeResult{}, fmt.Errorf("direct warm pod claim already in progress for gateway %s", root.GatewayID)
	}
	defer o.directClaimsInFlight.Delete(root.GatewayID)

	if o.store != nil {
		existingSS, err := o.store.GetSleepState(ctx, root.GatewayID)
		if err != nil {
			return sleepdriver.WakeResult{}, fmt.Errorf("check sleep state before direct warm claim for %s: %w", root.GatewayID, err)
		}
		if existingSS != nil && existingSS.SleepState != platformstate.SleepStateAwake {
			return sleepdriver.WakeResult{}, errors.New("direct allocation cannot replace a sleeping or transitioning gateway")
		}
		if existingSS != nil &&
			existingSS.SleepDriver == platformstate.SleepDriverWarmPoolGCS &&
			existingSS.ActiveEndpointOrigin != nil &&
			strings.TrimSpace(*existingSS.ActiveEndpointOrigin) != "" {
			return sleepdriver.WakeResult{
				Origin:    strings.TrimSpace(*existingSS.ActiveEndpointOrigin),
				PodName:   asString(root.EphemeralWriter["podName"]),
				PodUID:    asString(root.EphemeralWriter["podUid"]),
				CacheTier: "warm",
			}, nil
		}
	}

	gwImg, edgeImg := releaseImagesFromPayload(relPayload)
	target := sleepdriver.GatewaySleepTarget{
		GatewayID:    root.GatewayID,
		RevisionID:   root.GatewayID,
		OwnerUID:     ptrStringValue(root.OwnerUID),
		BuilderSlug:  ptrStringValue(root.BuilderSlug),
		Namespace:    o.namespace,
		Release:      int64(root.DesiredRelease),
		PayloadHash:  helm.CanonicalFingerprint(relPayload),
		SleepEpoch:   0,
		WakeMode:     platformstate.WakeModeColdBoot,
		GatewayImage: gwImg,
		EdgeImage:    edgeImg,
	}
	wakeRes, err := o.driver.Restore(ctx, target, sleepdriver.SnapshotRef{
		Driver: sleepdriver.WarmPoolGCSDriverName,
	})
	if err != nil {
		return sleepdriver.WakeResult{}, err
	}
	origin := strings.TrimSpace(wakeRes.Origin)
	if origin == "" {
		origin = o.fallbackOrigin(root.GatewayID)
	}
	if o.store != nil {
		if _, err := o.store.EnsureAwake(ctx, root.GatewayID, sleepdriver.WarmPoolGCSDriverName, origin, o.now().UnixMilli()); err != nil {
			return wakeRes, fmt.Errorf("record direct warm pod awake state: %w", err)
		}
	}
	return wakeRes, nil
}

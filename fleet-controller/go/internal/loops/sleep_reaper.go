package loops

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/sleepdriver"
)

const (
	DefaultIdleSleepMs                 = int64(15 * 60_000)
	DefaultSleepPrepLeaseMs            = int64(90_000)
	DefaultMaxConsecutiveBusyDeferrals = 6
	DefaultSleepReaperQueryLimit       = 100
	DefaultMaxConcurrentScheduledWakes = 4
	DefaultMaxScheduledWakeJitter      = 2 * time.Second
)

// SleepCandidate holds the authoritative control-plane state for an awake
// isolated Builder being evaluated for idle sleep.
type SleepCandidate struct {
	Root            platformstate.GatewayRoot
	SleepState      platformstate.GatewaySleepState
	Owner           *platformstate.PlatformUserRecord
	Release         *platformstate.GatewayRelease
	HasCompetingOps bool
}

// SleepReaperStore abstracts the platform state queries and fenced transitions
// used by SleepReaper so it works directly with *platformstate.Store and can be
// exercised deterministically in unit tests.
type SleepReaperStore interface {
	sleepdriver.ScheduleStore
	ListIdleSleepCandidates(ctx context.Context, nowMs, idleSleepMs int64) ([]SleepCandidate, error)
	GetGatewayRoot(ctx context.Context, gatewayID string) (*platformstate.GatewayRoot, error)
	ResumePreparation(ctx context.Context, gatewayID string, epoch int64, reason, origin string, resume func(*platformstate.GatewayRoot, *platformstate.GatewaySleepState, int64) error) error
	GetSleepState(ctx context.Context, gatewayID string) (*platformstate.GatewaySleepState, error)
	BeginSleepPrep(ctx context.Context, gatewayID, owner string, nowMs, deadlineMs int64) (int64, error)
	CommitSleeping(ctx context.Context, gatewayID string, expectedEpoch int64, snapRef, payloadHash string, release int64, nextWakeAt *int64, lastSeenPosts map[string]string, nowMs int64) error
	AbortSleepPrep(ctx context.Context, gatewayID string, expectedEpoch, nowMs int64, reason string) error
	GuardWarmDiscard(ctx context.Context, id string, epoch int64, name, uid, ref string, remove func(context.Context) error) error
	GuardWarmFreeze(ctx context.Context, gatewayID string, epoch int64, podName, podUID, desired string, stop func(context.Context) error) error
	CommitRecoveredWarmHome(ctx context.Context, row platformstate.GatewaySleepState, ref string) error
	RecoverWarmPreparation(ctx context.Context, row platformstate.GatewaySleepState, nowMs, deadlineMs int64, podName, podUID string) error
	ClaimExpiredSleepPrep(ctx context.Context, gatewayID string, expectedEpoch int64, owner string, nowMs, deadlineMs int64) (int64, error)
	ClaimExpiredWaking(ctx context.Context, gatewayID string, expectedEpoch int64, owner string, nowMs, deadlineMs int64) (int64, error)
	ClaimOwnedCleanup(ctx context.Context, gatewayID string, expectedEpoch int64, expectedOwner, cleanupOwner string, nowMs, deadlineMs int64) (int64, error)
	ClaimRecoveryWake(ctx context.Context, gatewayID, expectedState string, expectedEpoch int64, owner string, nowMs, deadlineMs int64) (int64, error)
	ClaimSleepingCleanup(ctx context.Context, gatewayID string, expectedSleepingEpoch int64, owner string, nowMs, deadlineMs int64) (int64, string, error)
	BindCleanupOwner(ctx context.Context, gatewayID string, expectedEpoch int64, reason, deploymentUID string) (int64, error)
	CommitWarmAwake(ctx context.Context, id string, epoch int64, name, uid, origin string) error
	CommitAwake(ctx context.Context, gatewayID string, expectedEpoch int64, origin string, nowMs int64) error
	AbortWake(ctx context.Context, gatewayID string, expectedEpoch, nowMs int64, wakeMode, reason string) error
	ListExpiredTransitions(ctx context.Context, nowMs int64, limit int) ([]platformstate.GatewaySleepState, error)
	ListDueScheduledWakes(ctx context.Context, nowMs int64, limit int) ([]platformstate.GatewaySleepState, error)
}

// PlatformSleepReaperStore adapts *platformstate.Store to SleepReaperStore.
type PlatformSleepReaperStore struct {
	Store *platformstate.Store
}

func (s *PlatformSleepReaperStore) ListIdleSleepCandidates(ctx context.Context, nowMs, idleSleepMs int64) ([]SleepCandidate, error) {
	if s == nil || s.Store == nil || s.Store.SleepState == nil {
		return nil, errors.New("sleep reaper requires platform state store")
	}
	var out []SleepCandidate
	err := s.Store.Transaction(ctx, platformstate.TransactionOptions{ReadOnly: true, Label: "sleep-reaper.list-candidates"}, func(tx *platformstate.Store) error {
		sleepRows, err := tx.SleepState.List(ctx)
		if err != nil {
			return err
		}
		if len(sleepRows) == 0 {
			return nil
		}
		roots, err := tx.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{GatewayClass: "isolated"})
		if err != nil {
			return err
		}
		rootByID := make(map[string]platformstate.GatewayRoot, len(roots))
		for _, r := range roots {
			rootByID[r.GatewayID] = r
		}
		activeOps, err := tx.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
		if err != nil {
			return err
		}
		busyGw := map[string]bool{}
		busyOwner := map[string]bool{}
		for _, op := range activeOps {
			if op.GatewayID != nil && *op.GatewayID != "" {
				busyGw[*op.GatewayID] = true
			}
			for _, field := range []string{"gatewayId", "fromGatewayId", "toGatewayId", "sourceGatewayId", "targetGatewayId"} {
				if id, ok := op.Input[field].(string); ok && id != "" {
					busyGw[id] = true
				}
			}
			if op.InputUID != nil && *op.InputUID != "" {
				busyOwner[*op.InputUID] = true
			}
			for _, field := range []string{"uid", "ownerUid"} {
				if uid, ok := op.Input[field].(string); ok && uid != "" {
					busyOwner[uid] = true
				}
			}
		}

		for _, ss := range sleepRows {
			if ss.SleepState != platformstate.SleepStateAwake {
				continue
			}
			if nowMs-ss.LastActivityAt < idleSleepMs {
				continue
			}
			if ss.LastWokeAt != nil && nowMs-*ss.LastWokeAt < idleSleepMs {
				continue
			}
			root, ok := rootByID[ss.GatewayID]
			if !ok {
				continue
			}
			if root.GatewayClass != "isolated" || root.DesiredStatus != "running" ||
				root.RetirementClaim != nil || root.RuntimeRestartFence != nil ||
				root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease {
				continue
			}
			var owner *platformstate.PlatformUserRecord
			ownerUID := ""
			if root.OwnerUID != nil && *root.OwnerUID != "" {
				ownerUID = *root.OwnerUID
				owner, err = tx.Users.Get(ctx, ownerUID)
				if err != nil {
					return err
				}
			}
			rel, err := tx.Gateways.GetRelease(ctx, root.GatewayID, root.DesiredRelease)
			if err != nil {
				return err
			}
			competing := busyGw[root.GatewayID] || (ownerUID != "" && busyOwner[ownerUID])
			out = append(out, SleepCandidate{
				Root:            root,
				SleepState:      ss,
				Owner:           owner,
				Release:         rel,
				HasCompetingOps: competing,
			})
		}
		return nil
	})
	return out, err
}

// ResolveNextScheduledWakeAt derives the authoritative next scheduled wake
// timestamp directly from the PostgreSQL schedule ledger (never trusting
// in-container timestamps from untrusted UID 1000 processes).
func (s *PlatformSleepReaperStore) ResolveNextScheduledWakeAt(ctx context.Context, gatewayID, ownerUID string, nowMs int64) (*int64, error) {
	if s == nil || s.Store == nil || s.Store.Pool() == nil {
		return nil, nil
	}
	return s.Store.SleepState.NextScheduledWakeAt(ctx, gatewayID, ownerUID, nowMs)
}

func (s *PlatformSleepReaperStore) GetGatewayRoot(ctx context.Context, gatewayID string) (*platformstate.GatewayRoot, error) {
	if s == nil || s.Store == nil || s.Store.Gateways == nil {
		return nil, nil
	}
	return s.Store.Gateways.GetRoot(ctx, gatewayID)
}

func (s *PlatformSleepReaperStore) DatabaseTime(ctx context.Context) (int64, error) {
	return s.Store.SleepState.DatabaseTime(ctx)
}

func (s *PlatformSleepReaperStore) ResumePreparation(ctx context.Context, gatewayID string, epoch int64, reason, origin string, resume func(*platformstate.GatewayRoot, *platformstate.GatewaySleepState, int64) error) error {
	return s.Store.ResumePreparationAt(ctx, gatewayID, epoch, reason, origin, resume)
}

func (s *PlatformSleepReaperStore) GetSleepState(ctx context.Context, gatewayID string) (*platformstate.GatewaySleepState, error) {
	if s == nil || s.Store == nil || s.Store.SleepState == nil {
		return nil, nil
	}
	return s.Store.SleepState.Get(ctx, gatewayID)
}

func (s *PlatformSleepReaperStore) BeginSleepPrep(ctx context.Context, gatewayID, owner string, nowMs, deadlineMs int64) (int64, error) {
	return s.Store.SleepState.BeginSleepPrep(ctx, gatewayID, owner, nowMs, deadlineMs)
}

func (s *PlatformSleepReaperStore) CommitSleeping(ctx context.Context, gatewayID string, expectedEpoch int64, snapRef, payloadHash string, release int64, nextWakeAt *int64, lastSeenPosts map[string]string, nowMs int64) error {
	return s.Store.SleepState.CommitSleeping(ctx, gatewayID, expectedEpoch, snapRef, payloadHash, release, nextWakeAt, lastSeenPosts, nowMs)
}

func (s *PlatformSleepReaperStore) AbortSleepPrep(ctx context.Context, gatewayID string, expectedEpoch, nowMs int64, reason string) error {
	return s.Store.SleepState.AbortSleepPrep(ctx, gatewayID, expectedEpoch, nowMs, reason)
}

func (s *PlatformSleepReaperStore) GuardWarmDiscard(ctx context.Context, id string, epoch int64, name, uid, ref string, remove func(context.Context) error) error {
	return s.Store.GuardWarmDiscard(ctx, id, epoch, name, uid, ref, remove)
}

func (s *PlatformSleepReaperStore) GuardDeploymentFreeze(ctx context.Context, gatewayID string, epoch int64, identity string, stop func(context.Context) error) error {
	return s.Store.GuardDeploymentFreeze(ctx, gatewayID, epoch, identity, stop)
}

func (s *PlatformSleepReaperStore) GuardWarmFreeze(ctx context.Context, gatewayID string, epoch int64, podName, podUID, desired string, stop func(context.Context) error) error {
	return s.Store.GuardWarmFreeze(ctx, gatewayID, epoch, podName, podUID, desired, stop)
}

func (s *PlatformSleepReaperStore) CommitRecoveredWarmHome(ctx context.Context, row platformstate.GatewaySleepState, ref string) error {
	return s.Store.CommitRecoveredWarmHome(ctx, row, ref)
}

func (s *PlatformSleepReaperStore) RecoverWarmPreparation(ctx context.Context, row platformstate.GatewaySleepState, nowMs, deadlineMs int64, podName, podUID string) error {
	return s.Store.RecoverWarmPreparation(ctx, row, nowMs, deadlineMs, podName, podUID)
}

func (s *PlatformSleepReaperStore) ClaimExpiredSleepPrep(ctx context.Context, gatewayID string, expectedEpoch int64, owner string, nowMs, deadlineMs int64) (int64, error) {
	return s.Store.SleepState.ClaimExpiredSleepPrep(ctx, gatewayID, expectedEpoch, owner, nowMs, deadlineMs)
}

func (s *PlatformSleepReaperStore) ClaimExpiredWaking(ctx context.Context, gatewayID string, expectedEpoch int64, owner string, nowMs, deadlineMs int64) (int64, error) {
	return s.Store.SleepState.ClaimExpiredWaking(ctx, gatewayID, expectedEpoch, owner, nowMs, deadlineMs)
}

func (s *PlatformSleepReaperStore) ClaimOwnedCleanup(ctx context.Context, gatewayID string, expectedEpoch int64, expectedOwner, cleanupOwner string, nowMs, deadlineMs int64) (int64, error) {
	return s.Store.SleepState.ClaimOwnedCleanup(ctx, gatewayID, expectedEpoch, expectedOwner, cleanupOwner, nowMs, deadlineMs)
}

func (s *PlatformSleepReaperStore) ClaimRecoveryWake(ctx context.Context, gatewayID, expectedState string, expectedEpoch int64, owner string, nowMs, deadlineMs int64) (int64, error) {
	return s.Store.SleepState.ClaimRecoveryWake(ctx, gatewayID, expectedState, expectedEpoch, owner, nowMs, deadlineMs)
}

func (s *PlatformSleepReaperStore) ClaimSleepingCleanup(ctx context.Context, gatewayID string, expectedSleepingEpoch int64, owner string, nowMs, deadlineMs int64) (int64, string, error) {
	return s.Store.SleepState.ClaimSleepingCleanup(ctx, gatewayID, expectedSleepingEpoch, owner, nowMs, deadlineMs)
}

func (s *PlatformSleepReaperStore) BindCleanupOwner(ctx context.Context, gatewayID string, expectedEpoch int64, reason, deploymentUID string) (int64, error) {
	return s.Store.SleepState.BindCleanupOwner(ctx, gatewayID, expectedEpoch, reason, deploymentUID)
}

func (s *PlatformSleepReaperStore) CommitWarmAwake(ctx context.Context, id string, epoch int64, name, uid, origin string) error {
	return s.Store.CommitWarmAwake(ctx, id, epoch, name, uid, origin)
}

func (s *PlatformSleepReaperStore) CommitAwake(ctx context.Context, gatewayID string, expectedEpoch int64, origin string, nowMs int64) error {
	return s.Store.SleepState.CommitAwake(ctx, gatewayID, expectedEpoch, origin, nowMs)
}

func (s *PlatformSleepReaperStore) AbortWake(ctx context.Context, gatewayID string, expectedEpoch, nowMs int64, wakeMode, reason string) error {
	return s.Store.SleepState.AbortWake(ctx, gatewayID, expectedEpoch, nowMs, wakeMode, reason)
}

func (s *PlatformSleepReaperStore) ListExpiredTransitions(ctx context.Context, nowMs int64, limit int) ([]platformstate.GatewaySleepState, error) {
	return s.Store.SleepState.ListExpiredTransitions(ctx, nowMs, limit)
}

func (s *PlatformSleepReaperStore) ListDueScheduledWakes(ctx context.Context, nowMs int64, limit int) ([]platformstate.GatewaySleepState, error) {
	return s.Store.SleepState.ListDueScheduledWakes(ctx, nowMs, limit)
}

type SleepReaperDeps struct {
	Store                       SleepReaperStore
	Driver                      sleepdriver.SandboxSleepDriver
	KubeClient                  sleepdriver.KubeRESTClient
	Supervisor                  sleepdriver.SupervisorLifecycleClient
	WakeGateway                 func(ctx context.Context, gatewayID, reason string) error
	TryLockGateway              func(gatewayID string) func()
	Namespace                   string
	EdgePort                    int
	PollInterval                time.Duration
	OwnerIdentity               string
	IdleSleepMs                 int64
	PrepLeaseMs                 int64
	MaxConsecutiveBusyDeferrals int
	QueryLimit                  int
	MaxConcurrentScheduledWakes int
	MaxScheduledWakeJitter      time.Duration
	JitterFn                    func(gatewayID string, maxJitter time.Duration) time.Duration
	Now                         func() time.Time
	Logger                      *servicelogger.Logger
}

type busyDeferralState struct {
	count          int
	lastActivityAt int64
}

type SleepReaper struct {
	store             SleepReaperStore
	driver            sleepdriver.SandboxSleepDriver
	kubeClient        sleepdriver.KubeRESTClient
	supervisor        sleepdriver.SupervisorLifecycleClient
	wakeGateway       func(ctx context.Context, gatewayID, reason string) error
	tryLockGateway    func(gatewayID string) func()
	namespace         string
	edgePort          int
	pollInterval      time.Duration
	ownerIdentity     string
	idleSleepMs       int64
	prepLeaseMs       int64
	maxBusyDeferrals  int
	queryLimit        int
	maxConcurrentWake int
	maxJitter         time.Duration
	jitterFn          func(gatewayID string, maxJitter time.Duration) time.Duration
	now               func() time.Time
	logger            *servicelogger.Logger

	mu        sync.Mutex
	deferrals map[string]busyDeferralState
}

func NewSleepReaper(deps SleepReaperDeps) *SleepReaper {
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	ns := deps.Namespace
	if ns == "" {
		ns = "default"
	}
	owner := deps.OwnerIdentity
	if owner == "" {
		owner = "fleet-controller-leader"
	}
	idleMs := deps.IdleSleepMs
	if idleMs <= 0 {
		idleMs = DefaultIdleSleepMs
	}
	prepLeaseMs := deps.PrepLeaseMs
	if prepLeaseMs <= 0 {
		prepLeaseMs = DefaultSleepPrepLeaseMs
	}
	maxDeferrals := deps.MaxConsecutiveBusyDeferrals
	if maxDeferrals <= 0 {
		maxDeferrals = DefaultMaxConsecutiveBusyDeferrals
	}
	queryLimit := deps.QueryLimit
	if queryLimit <= 0 {
		queryLimit = DefaultSleepReaperQueryLimit
	}
	maxWake := deps.MaxConcurrentScheduledWakes
	if maxWake <= 0 {
		maxWake = DefaultMaxConcurrentScheduledWakes
	}
	maxJitter := deps.MaxScheduledWakeJitter
	if maxJitter < 0 {
		maxJitter = 0
	} else if maxJitter == 0 && deps.JitterFn == nil {
		maxJitter = DefaultMaxScheduledWakeJitter
	}
	jitterFn := deps.JitterFn
	if jitterFn == nil {
		jitterFn = deterministicWakeJitter
	}
	edgePort := deps.EdgePort
	if edgePort <= 0 {
		edgePort = sleepdriver.DefaultEdgePort
	}
	pollInterval := deps.PollInterval
	if pollInterval <= 0 {
		pollInterval = sleepdriver.DefaultPollInterval
	}
	return &SleepReaper{
		store:             deps.Store,
		driver:            deps.Driver,
		kubeClient:        deps.KubeClient,
		supervisor:        deps.Supervisor,
		wakeGateway:       deps.WakeGateway,
		tryLockGateway:    deps.TryLockGateway,
		namespace:         ns,
		edgePort:          edgePort,
		pollInterval:      pollInterval,
		ownerIdentity:     owner,
		idleSleepMs:       idleMs,
		prepLeaseMs:       prepLeaseMs,
		maxBusyDeferrals:  maxDeferrals,
		queryLimit:        queryLimit,
		maxConcurrentWake: maxWake,
		maxJitter:         maxJitter,
		jitterFn:          jitterFn,
		now:               nowFn,
		logger:            deps.Logger,
		deferrals:         map[string]busyDeferralState{},
	}
}

func deterministicWakeJitter(gatewayID string, maxJitter time.Duration) time.Duration {
	if maxJitter <= 0 {
		return 0
	}
	sum := sha256.Sum256([]byte(gatewayID))
	n := binary.BigEndian.Uint64(sum[:8])
	return time.Duration(n % uint64(maxJitter))
}

type IdleSleepResult struct {
	Evaluated int
	Slept     int
	Deferred  int
	Skipped   int
	Failed    int
}

func ownerAllowsIdleSleep(root platformstate.GatewayRoot, owner *platformstate.PlatformUserRecord) bool {
	if owner == nil {
		return false
	}
	if owner.AccountLifecycle != nil && owner.AccountLifecycle.Status != "" && owner.AccountLifecycle.Status != "active" {
		return false
	}
	if owner.Gateway == nil || owner.Gateway.GatewayID != root.GatewayID {
		return false
	}
	if owner.Fences.Migration != nil || owner.Fences.RestoreFence != nil ||
		owner.Fences.ComputerRecovery != nil || owner.Fences.RuntimeResetPending() {
		return false
	}
	if owner.Home.HomeArchive != nil && owner.Home.HomeArchive["phase"] != "restored" {
		return false
	}
	lease := owner.ActivationLease
	if lease != nil {
		status, _ := lease["status"].(string)
		if status == "provisioning" || status == "activating" || status == "returning" {
			return false
		}
		if lease["returnOperationId"] != nil || lease["returnRequestedAt"] != nil {
			return false
		}
	}
	return true
}

// RunIdleSleepTick scans awake isolated Builders past idleSleepMs and freezes
// eligible gateways. It is strictly a no-op when the configured driver is noop.
func (r *SleepReaper) RunIdleSleepTick(ctx context.Context) (IdleSleepResult, error) {
	if sleepdriver.IsNoop(r.driver) {
		return IdleSleepResult{}, nil
	}
	if r.store == nil {
		return IdleSleepResult{}, errors.New("sleep reaper store unavailable")
	}
	nowMs := r.now().UnixMilli()
	candidates, err := r.store.ListIdleSleepCandidates(ctx, nowMs, r.idleSleepMs)
	if err != nil {
		return IdleSleepResult{}, err
	}
	r.pruneBusyDeferrals(candidates)

	res := IdleSleepResult{Evaluated: len(candidates)}
	for _, cand := range candidates {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		gwID := cand.Root.GatewayID
		if cand.HasCompetingOps || !ownerAllowsIdleSleep(cand.Root, cand.Owner) {
			res.Skipped++
			continue
		}
		var unlock func()
		if r.tryLockGateway != nil {
			unlock = r.tryLockGateway(gwID)
			if unlock == nil {
				res.Skipped++
				continue
			}
		}
		outcome := r.sleepOne(ctx, cand, r.now().UnixMilli())
		if unlock != nil {
			unlock()
		}
		switch outcome {
		case "slept":
			res.Slept++
		case "deferred":
			res.Deferred++
		case "skipped":
			res.Skipped++
		default:
			res.Failed++
		}
	}
	return res, nil
}

func (r *SleepReaper) sleepOne(ctx context.Context, cand SleepCandidate, nowMs int64) string {
	gwID := cand.Root.GatewayID
	ownerUID := ""
	if cand.Root.OwnerUID != nil {
		ownerUID = *cand.Root.OwnerUID
	}
	due, err := sleepdriver.ScheduleDue(ctx, r.store, gwID, ownerUID)
	if err != nil {
		r.warn("read schedule before sleep", gwID, err)
		return "failed"
	}
	if due {
		return "deferred"
	}
	payloadHash := ""
	if cand.Release != nil {
		payloadHash = cand.Release.PayloadHash
	}
	podName, _ := cand.Root.EphemeralWriter["podName"].(string)
	podUID, _ := cand.Root.EphemeralWriter["podUid"].(string)
	prevOrigin := ""
	if cand.SleepState.ActiveEndpointOrigin != nil {
		prevOrigin = *cand.SleepState.ActiveEndpointOrigin
	}
	target := sleepdriver.GatewaySleepTarget{
		GatewayID:   gwID,
		Namespace:   r.namespace,
		PodName:     podName,
		PodUID:      podUID,
		Release:     int64(cand.Root.DesiredRelease),
		PayloadHash: payloadHash,

		WakeMode:       platformstate.WakeModeSnapshot,
		PreviousOrigin: prevOrigin,
		LastSeenPosts:  cand.SleepState.LastSeenPosts,
	}

	if err := sleepdriver.PinSleepDeployment(ctx, r.driver, &target, &cand.Root); err != nil {
		r.warn("pin sleep deployment", gwID, err)
		return "failed"
	}
	target.Preparation.Leader = r.ownerIdentity
	nowMs = r.now().UnixMilli()
	epoch, err := r.store.BeginSleepPrep(ctx, gwID, target.Preparation.Identity(), nowMs, nowMs+r.prepLeaseMs)
	if err != nil {
		var fence *platformstate.FenceMismatchError
		if errors.As(err, &fence) {
			return "skipped"
		}
		r.warn("begin sleep prep failed", gwID, err)
		return "failed"
	}

	abortPrep := func(reason string) {
		abortCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if aErr := r.store.AbortSleepPrep(abortCtx, gwID, epoch, r.now().UnixMilli(), reason); aErr != nil {
			r.warn("abort sleep prep failed", gwID, aErr)
		}
	}

	force := r.shouldForcePrepareSleep(gwID, cand.SleepState.LastActivityAt)
	target.SleepEpoch = epoch
	lastSeenPosts := target.LastSeenPosts
	recoverPrep := func(reason string) {
		err := r.store.ResumePreparation(ctx, gwID, epoch, reason, target.ResumeOrigin(), func(root *platformstate.GatewayRoot, live *platformstate.GatewaySleepState, through int64) error {
			lease := sleepdriver.PreparationLease{Root: root, ReplayThroughMs: through, State: live, Owner: target.Preparation.Identity(), GatewayOwner: ownerUID}
			return sleepdriver.ResumeAfterFailedSleep(ctx, r.driver, r.supervisor, target, lease, r.now().UnixMilli(), lastSeenPosts)
		})
		if err != nil {
			r.warn("resume after failed sleep", gwID, err)
			return
		}
	}
	if r.supervisor != nil {
		prepResp, err := r.supervisor.PrepareSleep(ctx, target, sleepdriver.PrepareSleepRequest{
			Epoch:       epoch,
			GatewayID:   gwID,
			IdleSinceMs: cand.SleepState.LastActivityAt,
			Force:       force,
		})
		if err != nil {
			var busyErr *sleepdriver.PrepareSleepBusyError
			if errors.As(err, &busyErr) {
				r.recordBusyDeferral(gwID, cand.SleepState.LastActivityAt)
				abortPrep(busyErr.Error())
				return "deferred"
			}
			recoverPrep(fmt.Sprintf("prepare-sleep failed: %s", err.Error()))
			r.warn("prepare-sleep failed", gwID, err)
			return "failed"
		}
		if !prepResp.Ready {
			recoverPrep("prepare-sleep reported ready=false")
			return "failed"
		}
		lastSeenPosts = prepResp.LastSeenPostByChannel
		// SECURITY INVARIANT: prepResp.NextScheduledWakeAt from the untrusted
		// container is intentionally ignored; next_scheduled_wake_at is derived
		// exclusively from the authoritative PostgreSQL schedule ledger below.
	}

	snapRef, err := sleepdriver.FreezePrepared(ctx, r.driver, r.store, target)
	if err != nil {
		recoverPrep(fmt.Sprintf("freeze failed: %s", err.Error()))
		if !errors.Is(err, sleepdriver.ErrSleepUnsupported) {
			r.warn("freeze failed", gwID, err)
		}
		return "failed"
	}

	commitNow := r.now().UnixMilli()
	// Tickets can change during prepare or freeze. The deployment is already
	// stopped, so preserve the snapshot and wake immediately on lookup failure.
	nextWakeAt, err := sleepdriver.ReadSchedule(ctx, r.store, gwID, ownerUID)
	if err != nil {
		r.warn("schedule lookup after freeze failed, requesting immediate wake", gwID, err)
		nextWakeAt = new(int64(1)) // Due immediately even if the controller clock runs ahead.
	}
	snapHash := snapRef.PayloadHash
	if snapHash == "" {
		snapHash = payloadHash
	}
	snapRelease := snapRef.Release
	if snapRelease == 0 {
		snapRelease = int64(cand.Root.DesiredRelease)
	}
	if err := r.store.CommitSleeping(ctx, gwID, epoch, snapRef.ID, snapHash, snapRelease, nextWakeAt, lastSeenPosts, commitNow); err != nil {
		var fence *platformstate.FenceMismatchError
		if errors.As(err, &fence) {
			// An expired warm preparation may have committed the same archive.
			// Leave recovery to the winner, including any subsequent wake.
			if r.driver.Name() == sleepdriver.WarmPoolGCSDriverName {
				r.warn("lost warm sleep fence; retaining archive", gwID, err)
				return "failed"
			}
			r.warn("commit sleeping fence mismatch; deleting unreferenced snapshot", gwID, err)
			if snapRef.ID != "" {
				delCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				_ = r.driver.DeleteSnapshot(delCtx, target, snapRef)
				cancel()
			}
			if fence.Actual == platformstate.SleepStateAwake || fence.Actual == platformstate.SleepStateWaking {
				r.reconcileStaleFreezeReplicas(gwID, target, defaultMaxTakeoverReconciles)
			}
			return "failed"
		}
		// Freeze already scaled the Deployment to 0 replicas. Leave the row in
		// sleeping_prep and preserve snapRef so expired-prep recovery restores
		// the Deployment before marking the gateway awake.
		r.warn("commit sleeping failed after freeze; preserving snapshot and sleeping_prep for recovery", gwID, err)
		return "failed"
	}
	r.clearBusyDeferral(gwID)
	return "slept"
}

func (r *SleepReaper) recoveryBudget() time.Duration {
	budget := min(time.Duration(r.prepLeaseMs/2)*time.Millisecond, 90*time.Second)
	if budget <= 0 {
		return time.Millisecond
	}
	return budget
}

func isCleanupScaleDownOwner(owner *string) bool {
	return owner != nil && platformstate.IsCleanupScaleDownOwner(*owner)
}

func isRecoveryRestoreOwner(owner *string) bool {
	return owner != nil && platformstate.IsRecoveryRestoreOwner(*owner)
}

func isLiveNonCleanupAwakeOrWaking(row *platformstate.GatewaySleepState) bool {
	if row == nil {
		return false
	}
	if row.SleepState == platformstate.SleepStateAwake {
		return true
	}
	return row.SleepState == platformstate.SleepStateWaking && !isCleanupScaleDownOwner(row.TransitionOwner)
}

type readyPodWakeOutcome int

const (
	readyPodWakeCommitted readyPodWakeOutcome = iota
	readyPodWakeDeferred
	readyPodWakePostFailed
	readyPodWakeStopped
)

// Without a Deployment, InspectGatewayWorkload verifies the bare claimed
// slot labels and owner references. Reject overlapping or terminating writers.
func readyForWake(st sleepdriver.GatewayWorkloadStatus) bool {
	if st.AmbiguousRollout || st.ReadyPod == nil || st.ReadyPod.UID == "" {
		return false
	}
	if st.DeploymentExists {
		return st.Replicas > 0
	}
	return st.ActivePods == 1 && st.ActivePod != nil && !st.ActivePod.Terminating && st.ActivePod.UID == st.ReadyPod.UID
}

// captureRestoredPodIdentity returns the pod UID and origin to target with
// PostWake and verify before CommitAwake. When KubeClient is available and
// driver.Restore omitted PodUID, inspection MUST establish a single unambiguous
// Ready pod with a non-empty UID (and matching origin when provided); otherwise
// an error is returned so PostWake never runs with an empty expected UID.
func (r *SleepReaper) captureRestoredPodIdentity(ctx context.Context, gwID string, wakeRes sleepdriver.WakeResult) (podUID, origin string, err error) {
	podUID = strings.TrimSpace(wakeRes.PodUID)
	origin = strings.TrimSpace(wakeRes.Origin)
	if r.kubeClient == nil || podUID != "" {
		return podUID, origin, nil
	}
	st, inspectErr := sleepdriver.InspectGatewayWorkload(ctx, r.kubeClient, r.namespace, gwID, r.edgePort)
	if inspectErr != nil {
		return "", "", fmt.Errorf("inspect restored pod identity: %w", inspectErr)
	}
	if !readyForWake(st) {
		return "", "", errors.New("restored pod identity unavailable or rollout ambiguous")
	}
	podUID = strings.TrimSpace(st.ReadyPod.UID)
	inspectedOrigin := strings.TrimSpace(st.ReadyPod.Origin)
	if origin != "" && inspectedOrigin != "" && inspectedOrigin != origin {
		return "", "", fmt.Errorf("restored pod origin mismatch: restore=%q inspected=%q", origin, inspectedOrigin)
	}
	if origin == "" {
		origin = inspectedOrigin
	}
	return podUID, origin, nil
}

// confirmPodBeforeCommit reinspects the Kubernetes workload right before
// CommitAwake when KubeClient is available, ensuring a single unambiguous
// Ready pod is serving and (when expectedPodUID is known) its UID still matches
// the pod PostWake ran against.
func (r *SleepReaper) confirmPodBeforeCommit(ctx context.Context, gwID, expectedPodUID, fallbackOrigin string) (string, bool) {
	if r.kubeClient == nil {
		return fallbackOrigin, true
	}
	st, err := sleepdriver.InspectGatewayWorkload(ctx, r.kubeClient, r.namespace, gwID, r.edgePort)
	if err != nil || !readyForWake(st) {
		r.warn("reaper observed pod identity change or rollout ambiguity before commit awake; deferring reconciliation", gwID, err)
		return "", false
	}
	if (!st.DeploymentExists && expectedPodUID == "") || (expectedPodUID != "" && st.ReadyPod.UID != expectedPodUID) {
		r.warn("reaper observed pod UID replacement before commit awake; deferring reconciliation", gwID, nil)
		return "", false
	}
	origin := strings.TrimSpace(st.ReadyPod.Origin)
	if origin == "" {
		origin = fallbackOrigin
	}
	return origin, true
}

// completeReadyPodWake runs bounded PostWake (if configured), rechecks
// desired-running intent and pod UID on a fresh 10s context, and calls
// CommitAwake. Shared across waking expiry, noop desired-running recovery,
// cancelled cleanup recovery, and recovery-restore resumption.
func (r *SleepReaper) completeReadyPodWake(
	parentCtx, rowCtx context.Context,
	row platformstate.GatewaySleepState,
	epoch int64,
	wakeMode string,
	podName, podUID, podOrigin string,
	budget time.Duration,
) (readyPodWakeOutcome, error) {
	gwID, sleptAtMs, lastSeenPosts := row.GatewayID, row.ReplayFrom(), row.LastSeenPosts
	if r.supervisor != nil {
		postBudget := max(budget/2, time.Millisecond)
		postCtx, cancelPost := context.WithTimeout(rowCtx, postBudget)
		postTarget := sleepdriver.GatewaySleepTarget{
			GatewayID:     gwID,
			Namespace:     r.namespace,
			PodName:       podName,
			PodUID:        podUID,
			SleepEpoch:    epoch,
			WakeMode:      wakeMode,
			LastSeenPosts: lastSeenPosts,
		}
		postResp, postErr := sleepdriver.PostWake(postCtx, r.store, r.supervisor, podOrigin, postTarget, sleepdriver.PostWakeRequest{
			Epoch:                 epoch,
			GatewayID:             gwID,
			WakeMode:              wakeMode,
			SleptAtMs:             sleptAtMs,
			LastSeenPostByChannel: lastSeenPosts,
		})
		cancelPost()
		if postErr == nil && postResp.PodUID != "" && podUID != "" && postResp.PodUID != podUID {
			return readyPodWakeDeferred, errors.New("post-wake returned a different pod UID")
		}
		if postErr != nil || !postResp.Ready {
			if parentCtx.Err() != nil {
				return readyPodWakeDeferred, parentCtx.Err()
			}
			if postErr == nil {
				postErr = errors.New("post-wake reported ready=false")
			}
			return readyPodWakePostFailed, postErr
		}
	}
	commitCtx, cancelCommit := context.WithTimeout(context.WithoutCancel(parentCtx), 10*time.Second)
	defer cancelCommit()
	stillRunning, recheckErr := r.isGatewayDesiredRunning(commitCtx, gwID)
	if recheckErr != nil {
		return readyPodWakeDeferred, recheckErr
	}
	if !stillRunning {
		return readyPodWakeStopped, nil
	}
	confirmedOrigin, ok := r.confirmPodBeforeCommit(commitCtx, gwID, podUID, podOrigin)
	if !ok {
		return readyPodWakeDeferred, nil
	}
	if row.SleepDriver == platformstate.SleepDriverWarmPoolGCS {
		if err := r.store.CommitWarmAwake(commitCtx, gwID, epoch, podName, podUID, confirmedOrigin); err != nil {
			return readyPodWakeDeferred, err
		}
		return readyPodWakeCommitted, nil
	}
	if commitErr := r.store.CommitAwake(commitCtx, gwID, epoch, confirmedOrigin, r.now().UnixMilli()); commitErr != nil {
		r.checkSleepingOwnershipLoss(gwID, sleepdriver.GatewaySleepTarget{
			GatewayID:     gwID,
			Namespace:     r.namespace,
			SleepEpoch:    epoch,
			WakeMode:      wakeMode,
			LastSeenPosts: lastSeenPosts,
		}, defaultMaxTakeoverReconciles)
		return readyPodWakeDeferred, commitErr
	}
	return readyPodWakeCommitted, nil
}

// resumeRecoveryRestore drives driver.Restore -> desiredRunning recheck ->
// pod identity capture -> completeReadyPodWake for a waking row owned by
// TransitionOwnerRecoveryRestore at 0 replicas (either after a pre-Restore
// crash during stale-Freeze recovery or after a stopped cleanup that crashed
// at 0 replicas before the gateway was requested running again).
func (r *SleepReaper) resumeRecoveryRestore(
	parentCtx, rowCtx context.Context,
	row platformstate.GatewaySleepState,
	claimedEpoch int64,
	wakeMode string,
	budget time.Duration,
	res *ExpiredTransitionResult,
) (bool, error) {
	restoreTarget := sleepdriver.GatewaySleepTarget{
		GatewayID:     row.GatewayID,
		Namespace:     r.namespace,
		SleepEpoch:    claimedEpoch,
		WakeMode:      wakeMode,
		LastSeenPosts: row.LastSeenPosts,
	}
	wakeRes, restoreErr := r.driver.Restore(rowCtx, restoreTarget, sleepdriver.SnapshotRef{})
	if restoreErr != nil {
		// Always run bounded sleeping-ownership reconciliation BEFORE returning
		// even on parent cancellation so a delayed scale-up followed by
		// cancellation never strands a live pod on a sleeping row.
		r.checkSleepingOwnershipLoss(row.GatewayID, restoreTarget, defaultMaxTakeoverReconciles)
		if parentCtx.Err() != nil {
			return false, parentCtx.Err()
		}
		r.warn("reaper failed to resume recovery restore for expired waking row; retaining recovery waking state", row.GatewayID, restoreErr)
		return false, nil
	}
	stillRunning, recheckErr := r.isGatewayDesiredRunningFresh(parentCtx, row.GatewayID)
	if recheckErr != nil {
		r.checkSleepingOwnershipLoss(row.GatewayID, restoreTarget, defaultMaxTakeoverReconciles)
		return false, recheckErr
	}
	if !stillRunning {
		r.abortStoppedRecoveryWake(row.GatewayID, claimedEpoch, platformstate.TransitionOwnerRecoveryRestore, restoreTarget, defaultMaxTakeoverReconciles)
		return false, nil
	}
	podUID, podOrigin, podIDErr := r.captureRestoredPodIdentity(rowCtx, row.GatewayID, wakeRes)
	if podIDErr != nil {
		r.checkSleepingOwnershipLoss(row.GatewayID, restoreTarget, defaultMaxTakeoverReconciles)
		if parentCtx.Err() != nil {
			return false, parentCtx.Err()
		}
		r.warn("reaper could not verify restored pod identity after resumed recovery restore; leaving row in waking", row.GatewayID, podIDErr)
		return false, nil
	}
	outcome, wakeErr := r.completeReadyPodWake(parentCtx, rowCtx, row, claimedEpoch, wakeMode, wakeRes.PodName, podUID, podOrigin, budget)
	switch outcome {
	case readyPodWakeCommitted:
		res.ReapedWake++
		return true, nil
	case readyPodWakeStopped:
		r.abortStoppedRecoveryWake(row.GatewayID, claimedEpoch, platformstate.TransitionOwnerRecoveryRestore, restoreTarget, defaultMaxTakeoverReconciles)
		return false, nil
	case readyPodWakePostFailed:
		r.checkSleepingOwnershipLoss(row.GatewayID, restoreTarget, defaultMaxTakeoverReconciles)
		r.warn("reaper post-wake failed after resumed recovery restore; leaving row in waking", row.GatewayID, wakeErr)
		return false, nil
	case readyPodWakeDeferred:
		r.checkSleepingOwnershipLoss(row.GatewayID, restoreTarget, defaultMaxTakeoverReconciles)
		return false, wakeErr
	}
	return false, nil
}

func (r *SleepReaper) isGatewayDesiredRunning(ctx context.Context, gatewayID string) (bool, error) {
	root, err := r.store.GetGatewayRoot(ctx, gatewayID)
	if err != nil {
		return false, err
	}
	return root != nil && root.DesiredStatus == "running" && root.RetirementClaim == nil, nil
}

const defaultMaxTakeoverReconciles = 3

func preserveWakeMode(mode string) string {
	if mode == "" {
		return platformstate.WakeModeColdBoot
	}
	return mode
}

func (r *SleepReaper) isGatewayDesiredRunningFresh(ctx context.Context, gatewayID string) (bool, error) {
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	return r.isGatewayDesiredRunning(checkCtx, gatewayID)
}

func (r *SleepReaper) handleSleepingOwnershipLoss(gwID string, live *platformstate.GatewaySleepState, target sleepdriver.GatewaySleepTarget, remainingTakeovers int) {
	if r.kubeClient == nil || live == nil || live.SleepState != platformstate.SleepStateSleeping {
		return
	}
	if remainingTakeovers > 0 {
		r.reconcileStaleRestoreOnSleeping(gwID, live.SleepEpoch, live.WakeMode, target, remainingTakeovers-1)
		return
	}
	// Even at the recursion bound, durably claim cleanup ownership in Postgres
	// so the expired-waking reaper scales the workload back to 0 without
	// stranding a live pod on a sleeping row.
	claimCtx, cancelClaim := context.WithTimeout(context.Background(), 10*time.Second)
	claimNow := r.now().UnixMilli()
	cleanupOwner := platformstate.FormatCleanupOwner(platformstate.CleanupReasonSleepingCleanup, "")
	if _, _, claimErr := r.store.ClaimSleepingCleanup(claimCtx, gwID, live.SleepEpoch, cleanupOwner, claimNow, claimNow+r.prepLeaseMs); claimErr != nil {
		r.warn("reconcile stale freeze failed to record durable cleanup claim after takeover budget", gwID, claimErr)
	}
	cancelClaim()
}

func (r *SleepReaper) checkSleepingOwnershipLoss(gwID string, target sleepdriver.GatewaySleepTarget, remainingTakeovers int) {
	if r.kubeClient == nil {
		return
	}
	checkCtx, cancelCheck := context.WithTimeout(context.Background(), 10*time.Second)
	live, err := r.store.GetSleepState(checkCtx, gwID)
	cancelCheck()
	if err == nil && live != nil && live.SleepState == platformstate.SleepStateSleeping {
		r.handleSleepingOwnershipLoss(gwID, live, target, remainingTakeovers)
	}
}

func (r *SleepReaper) shouldSkipStoppedAbort(ctx context.Context, gwID string) bool {
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	nowRunning, err := r.isGatewayDesiredRunning(checkCtx, gwID)
	if err != nil {
		r.warn("reaper failed to recheck intent after stopped scale-to-0; retaining stopped cleanup waking state", gwID, err)
		return true
	}
	if nowRunning {
		r.warn("reaper observed gateway return to desired running during stopped scale-to-0; retaining stopped cleanup owner for recovery", gwID, nil)
		return true
	}
	return false
}

func (r *SleepReaper) observeDeploymentPrecondition(ctx context.Context, gwID string) (exists bool, uid, rv string, err error) {
	if r.kubeClient == nil {
		return false, "", "", nil
	}
	st, inspectErr := sleepdriver.InspectGatewayWorkload(ctx, r.kubeClient, r.namespace, gwID, r.edgePort)
	if inspectErr != nil {
		return false, "", "", inspectErr
	}
	return st.DeploymentExists, st.DeploymentUID, st.DeploymentResourceVersion, nil
}

func (r *SleepReaper) scaleToZeroWithObserved(ctx context.Context, gwID string, depExists bool, depUID, depRV string) error {
	if r.kubeClient == nil {
		return errors.New("kube client unavailable")
	}
	if !depExists {
		return sleepdriver.WaitForGatewayZeroPods(ctx, r.kubeClient, r.namespace, gwID, r.pollInterval)
	}
	return sleepdriver.ScaleGatewayToZeroBound(ctx, r.kubeClient, r.namespace, gwID, r.pollInterval, depUID, depRV)
}

// reconcileStaleFreezeReplicas restores a gateway Deployment back to 1 replica
// when a stalled Freeze finished scaling to 0 after another leader had already
// reclaimed the expired sleeping_prep row and transitioned the gateway to
// waking/awake. It re-reads live sleep state with bounded retries for transient
// DB errors and concurrent waking->awake transitions, revalidates
// desired-running intent before PostWake and CommitAwake, persists the
// replacement pod origin on a fresh bounded context, and uses a durable
// ClaimSleepingCleanup fence if ownership was lost to sleeping.
func (r *SleepReaper) reconcileStaleFreezeReplicas(gwID string, target sleepdriver.GatewaySleepTarget, remainingTakeovers int) {
	if sleepdriver.IsNoop(r.driver) {
		return
	}
	reconcileCtx, cancel := context.WithTimeout(context.Background(), r.recoveryBudget())
	defer cancel()

	const maxClaimAttempts = 3
	var desiredRunning bool
	var rootErr error
	for attempt := 0; attempt < maxClaimAttempts; attempt++ {
		desiredRunning, rootErr = r.isGatewayDesiredRunning(reconcileCtx, gwID)
		if rootErr == nil || reconcileCtx.Err() != nil {
			break
		}
	}
	if rootErr != nil {
		r.warn("reconcile stale freeze failed to load gateway root", gwID, rootErr)
		return
	}
	if !desiredRunning {
		return
	}

	var cur *platformstate.GatewaySleepState
	var recoveryEpoch int64
	claimed := false
	for attempt := 0; attempt < maxClaimAttempts; attempt++ {
		if reconcileCtx.Err() != nil {
			break
		}
		live, stateErr := r.store.GetSleepState(reconcileCtx, gwID)
		if stateErr != nil {
			if attempt+1 < maxClaimAttempts && reconcileCtx.Err() == nil {
				continue
			}
			r.warn("reconcile stale freeze failed to load live sleep state", gwID, stateErr)
			return
		}
		if !isLiveNonCleanupAwakeOrWaking(live) {
			return
		}
		// When KubeClient is available and the row is already awake, verify the
		// Deployment actually needs restoration before claiming recovery wake
		// (avoiding disrupting a gateway whose replicas were already recovered).
		if live.SleepState == platformstate.SleepStateAwake && r.kubeClient != nil {
			status, inspectErr := sleepdriver.InspectGatewayWorkload(reconcileCtx, r.kubeClient, r.namespace, gwID, r.edgePort)
			if inspectErr != nil {
				r.warn("reconcile stale freeze failed to inspect awake workload; skipping takeover", gwID, inspectErr)
				return
			}
			if !status.IsFullyStopped() && status.Replicas > 0 {
				return
			}
		}
		claimNow := r.now().UnixMilli()
		ep, claimErr := r.store.ClaimRecoveryWake(reconcileCtx, gwID, live.SleepState, live.SleepEpoch, platformstate.TransitionOwnerRecoveryRestore, claimNow, claimNow+r.prepLeaseMs)
		if claimErr == nil {
			cur = live
			recoveryEpoch = ep
			claimed = true
			break
		}
		var claimFence *platformstate.FenceMismatchError
		if errors.As(claimErr, &claimFence) {
			if claimFence.Actual == platformstate.SleepStateAwake || claimFence.Actual == platformstate.SleepStateWaking {
				continue
			}
			r.warn("reconcile stale freeze lost recovery wake fence; skipping restore", gwID, claimErr)
			return
		}
		if attempt+1 < maxClaimAttempts && reconcileCtx.Err() == nil {
			continue
		}
		r.warn("reconcile stale freeze failed to claim recovery wake", gwID, claimErr)
		return
	}
	if !claimed {
		r.warn("reconcile stale freeze exhausted recovery wake claim retries", gwID, errors.New("concurrent sleep state transitions"))
		return
	}

	recoveryWakeMode := platformstate.WakeModeColdBoot
	if cur.WakeMode == platformstate.WakeModeColdUpgrade {
		recoveryWakeMode = platformstate.WakeModeColdUpgrade
	}
	lastSeen := cur.LastSeenPosts
	if len(lastSeen) == 0 {
		lastSeen = target.LastSeenPosts
	}
	restoreTarget := sleepdriver.GatewaySleepTarget{
		GatewayID:     gwID,
		Namespace:     r.namespace,
		Release:       target.Release,
		PayloadHash:   target.PayloadHash,
		SleepEpoch:    recoveryEpoch,
		WakeMode:      recoveryWakeMode,
		LastSeenPosts: lastSeen,
	}

	wakeRes, restoreErr := r.driver.Restore(reconcileCtx, restoreTarget, sleepdriver.SnapshotRef{})
	if restoreErr != nil {
		// Check whether ownership was lost to sleeping while Restore was slow;
		// otherwise leave the row in waking at recoveryEpoch for the waking
		// reaper to inspect and reconcile safely.
		r.checkSleepingOwnershipLoss(gwID, restoreTarget, remainingTakeovers)
		r.warn("reconcile stale freeze failed to restore deployment replicas; leaving row in waking", gwID, restoreErr)
		return
	}

	// Revalidate desired-running intent AFTER Restore and BEFORE PostWake so a
	// stop or retirement arriving during Restore never dispatches supervisor work.
	stillRunning, recheckErr := r.isGatewayDesiredRunningFresh(context.Background(), gwID)
	if recheckErr != nil {
		r.checkSleepingOwnershipLoss(gwID, restoreTarget, remainingTakeovers)
		r.warn("reconcile stale freeze failed to revalidate desired status before post-wake", gwID, recheckErr)
		return
	}
	if !stillRunning {
		if r.kubeClient != nil {
			r.abortStoppedRecoveryWake(gwID, recoveryEpoch, platformstate.TransitionOwnerRecoveryRestore, restoreTarget, remainingTakeovers)
		} else {
			r.warn("reconcile stale freeze skipped post-wake after gateway stopped without KubeClient", gwID, errors.New("gateway no longer desired running"))
		}
		return
	}

	podUID, podOrigin, podIDErr := r.captureRestoredPodIdentity(reconcileCtx, gwID, wakeRes)
	if podIDErr != nil {
		r.checkSleepingOwnershipLoss(gwID, restoreTarget, remainingTakeovers)
		r.warn("reconcile stale freeze could not verify restored pod identity before post-wake; leaving row in waking", gwID, podIDErr)
		return
	}

	if r.supervisor != nil {
		postTarget := restoreTarget
		postTarget.PodName = wakeRes.PodName
		postTarget.PodUID = podUID
		if postResp, postErr := sleepdriver.PostWake(reconcileCtx, r.store, r.supervisor, podOrigin, postTarget, sleepdriver.PostWakeRequest{
			Epoch:                 recoveryEpoch,
			GatewayID:             gwID,
			WakeMode:              recoveryWakeMode,
			SleptAtMs:             cur.ReplayFrom(),
			LastSeenPostByChannel: lastSeen,
		}); postErr != nil || !postResp.Ready {
			if postErr == nil {
				postErr = errors.New("post-wake reported ready=false")
			}
			r.checkSleepingOwnershipLoss(gwID, restoreTarget, remainingTakeovers)
			r.warn("reconcile stale freeze post-wake failed; leaving row in waking", gwID, postErr)
			return
		}
	}
	// Use a fresh bounded context to revalidate desired-running intent, verify
	// the restored pod UID did not change during PostWake, and CommitAwake so a
	// slow Restore/PostWake near reconcileCtx expiry still detects stop,
	// replacement, or ownership loss cleanly.
	commitCtx, cancelCommit := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelCommit()
	stillRunning, recheckErr = r.isGatewayDesiredRunning(commitCtx, gwID)
	if recheckErr != nil {
		r.checkSleepingOwnershipLoss(gwID, restoreTarget, remainingTakeovers)
		r.warn("reconcile stale freeze failed to revalidate desired status before commit awake", gwID, recheckErr)
		return
	}
	if !stillRunning {
		if r.kubeClient != nil {
			r.abortStoppedRecoveryWake(gwID, recoveryEpoch, platformstate.TransitionOwnerRecoveryRestore, restoreTarget, remainingTakeovers)
		} else {
			r.warn("reconcile stale freeze skipped commit awake after gateway stopped without KubeClient", gwID, errors.New("gateway no longer desired running"))
		}
		return
	}
	confirmedOrigin, podOK := r.confirmPodBeforeCommit(commitCtx, gwID, podUID, podOrigin)
	if !podOK {
		// If another leader transitioned the row to sleeping while the pod was
		// disappearing, clean up via ClaimSleepingCleanup instead of stranding.
		r.checkSleepingOwnershipLoss(gwID, restoreTarget, remainingTakeovers)
		return
	}
	if commitErr := r.store.CommitAwake(commitCtx, gwID, recoveryEpoch, confirmedOrigin, r.now().UnixMilli()); commitErr != nil {
		r.checkSleepingOwnershipLoss(gwID, restoreTarget, remainingTakeovers)
		r.warn("reconcile stale freeze failed to commit awake", gwID, commitErr)
	}
}

// abortStoppedRecoveryWake observes the Deployment's identity/version before
// authorizing cleanup, revalidates stop intent, re-fences the live waking row
// via ClaimOwnedCleanup under a structured stopped cleanup owner carrying
// depUID, revalidates stop intent again after claiming, scales the Deployment
// back to 0 bound to that identity/version, and aborts back to sleeping. If
// another recovery already returned the row to sleeping while Restore was
// pending, it delegates to the fenced sleeping cleanup path instead of
// stranding the pod.
func (r *SleepReaper) abortStoppedRecoveryWake(gwID string, recoveryEpoch int64, expectedOwner string, target sleepdriver.GatewaySleepTarget, remainingTakeovers int) {
	if r.kubeClient == nil {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.Background(), r.recoveryBudget())
	defer cancel()

	depExists, depUID, depRV, inspectErr := r.observeDeploymentPrecondition(cleanupCtx, gwID)
	if inspectErr != nil {
		r.warn("reconcile stale freeze failed to inspect stopped gateway deployment before cleanup", gwID, inspectErr)
		return
	}

	// Revalidate stop intent AFTER inspecting the Deployment and BEFORE
	// claiming cleanup or scaling down so a gateway restarted during inspection
	// is never scaled to zero.
	nowRunning, intentErr := r.isGatewayDesiredRunning(cleanupCtx, gwID)
	if intentErr != nil {
		r.warn("reconcile stale freeze failed to revalidate stop intent before cleanup", gwID, intentErr)
		return
	}
	if nowRunning {
		r.warn("reconcile stale freeze observed gateway return to desired running during inspection; skipping cleanup scale-down", gwID, nil)
		return
	}

	fenceNow := r.now().UnixMilli()
	cleanupOwner := platformstate.FormatCleanupOwner(platformstate.CleanupReasonStopped, depUID)
	abortEpoch, fenceErr := r.store.ClaimOwnedCleanup(cleanupCtx, gwID, recoveryEpoch, expectedOwner, cleanupOwner, fenceNow, fenceNow+r.prepLeaseMs)
	if fenceErr != nil {
		var claimFence *platformstate.FenceMismatchError
		if errors.As(fenceErr, &claimFence) && claimFence.Actual == platformstate.SleepStateSleeping {
			live, getErr := r.store.GetSleepState(cleanupCtx, gwID)
			if getErr == nil && live != nil && live.SleepState == platformstate.SleepStateSleeping {
				r.handleSleepingOwnershipLoss(gwID, live, target, remainingTakeovers)
				return
			}
		}
		r.warn("reconcile stale freeze failed to fence stopped gateway before scale-down", gwID, fenceErr)
		return
	}
	// Revalidate stop intent AFTER claiming cleanup and BEFORE issuing the
	// destructive scale-to-0 PATCH.
	nowRunning, intentErr = r.isGatewayDesiredRunning(cleanupCtx, gwID)
	if intentErr != nil || nowRunning {
		r.warn("reconcile stale freeze aborted scale-down after post-claim intent recheck", gwID, intentErr)
		return
	}
	abortMode := preserveWakeMode(target.WakeMode)
	if scaleErr := r.scaleToZeroWithObserved(cleanupCtx, gwID, depExists, depUID, depRV); scaleErr != nil {
		r.reconcileIfSupersededAfterScaleDown(context.Background(), gwID, abortEpoch, target, remainingTakeovers)
		r.warn("reconcile stale freeze failed to scale stopped gateway to 0; retaining cleanup waking state", gwID, scaleErr)
		return
	}
	if r.shouldSkipStoppedAbort(context.Background(), gwID) {
		return
	}
	abortCtx, cancelAbort := context.WithTimeout(context.Background(), 10*time.Second)
	abortErr := r.store.AbortWake(abortCtx, gwID, abortEpoch, r.now().UnixMilli(), abortMode, "reconciled: gateway stopped during recovery")
	cancelAbort()
	if abortErr != nil {
		r.reconcileIfSupersededAfterScaleDown(context.Background(), gwID, abortEpoch, target, remainingTakeovers)
		r.warn("reconcile stale freeze failed to abort stopped recovery wake", gwID, abortErr)
	}
}

// reconcileStaleRestoreOnSleeping first tries to inspect the Deployment so the
// observed Deployment UID is persisted atomically inside ClaimSleepingCleanup
// (leaving zero unbound window on the happy path). If inspection fails
// transiently, it still records a durable unbound ClaimSleepingCleanup fence so
// the expired-waking reaper will retry inspection and cleanup later.
func (r *SleepReaper) reconcileStaleRestoreOnSleeping(gwID string, expectedSleepingEpoch int64, preservedWakeMode string, target sleepdriver.GatewaySleepTarget, remainingTakeovers int) {
	if r.kubeClient == nil {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.Background(), r.recoveryBudget())
	defer cancel()

	status, inspectErr := sleepdriver.InspectGatewayWorkload(cleanupCtx, r.kubeClient, r.namespace, gwID, r.edgePort)
	if inspectErr != nil {
		// Transient Kubernetes inspection failure or timeout: use a fresh
		// bounded context so an expired inspection budget never prevents
		// recording the durable cleanup claim.
		claimCtx, cancelClaim := context.WithTimeout(context.Background(), 10*time.Second)
		claimNow := r.now().UnixMilli()
		unboundOwner := platformstate.FormatCleanupOwner(platformstate.CleanupReasonSleepingCleanup, "")
		_, _, claimErr := r.store.ClaimSleepingCleanup(claimCtx, gwID, expectedSleepingEpoch, unboundOwner, claimNow, claimNow+r.prepLeaseMs)
		cancelClaim()
		if claimErr != nil {
			r.warn("reconcile stale restore failed to record durable sleeping cleanup after inspection error", gwID, claimErr)
			return
		}
		r.warn("reconcile stale restore failed to inspect deployment; recorded durable cleanup claim for retry", gwID, inspectErr)
		return
	}
	if status.IsFullyStopped() {
		return
	}

	claimNow := r.now().UnixMilli()
	cleanupOwner := platformstate.FormatCleanupOwner(platformstate.CleanupReasonSleepingCleanup, status.DeploymentUID)
	cleanupEpoch, claimedWakeMode, claimErr := r.store.ClaimSleepingCleanup(cleanupCtx, gwID, expectedSleepingEpoch, cleanupOwner, claimNow, claimNow+r.prepLeaseMs)
	if claimErr != nil {
		// Another leader (e.g. BeginWake) already moved the row out of sleeping
		// at expectedSleepingEpoch; do not scale down their workload.
		r.warn("reconcile stale restore skipped scale-down after losing sleeping cleanup fence", gwID, claimErr)
		return
	}

	abortMode := preserveWakeMode(claimedWakeMode)
	if claimedWakeMode == "" {
		abortMode = preserveWakeMode(preservedWakeMode)
	}
	if scaleErr := r.scaleToZeroWithObserved(cleanupCtx, gwID, status.DeploymentExists, status.DeploymentUID, status.DeploymentResourceVersion); scaleErr != nil {
		r.reconcileIfSupersededAfterScaleDown(context.Background(), gwID, cleanupEpoch, target, remainingTakeovers)
		r.warn("reconcile stale restore failed to scale deployment back to 0; retaining cleanup waking state", gwID, scaleErr)
		return
	}

	abortCtx, cancelAbort := context.WithTimeout(context.Background(), 10*time.Second)
	abortErr := r.store.AbortWake(abortCtx, gwID, cleanupEpoch, r.now().UnixMilli(), abortMode, "reconciled: scaled down stale compensating restore")
	cancelAbort()
	if abortErr != nil {
		r.reconcileIfSupersededAfterScaleDown(context.Background(), gwID, cleanupEpoch, target, remainingTakeovers)
		r.warn("reconcile stale restore failed to abort cleanup wake", gwID, abortErr)
	}
}

// reconcileIfSupersededAfterScaleDown checks live sleep state on a fresh
// bounded context after an ambiguous ScaleGatewayToZero or AbortWake error.
// If another leader superseded scaleEpoch and moved the row to awake or
// non-cleanup waking AND the workload actually needs restoration (replicas == 0
// or stopped), it reconciles replicas and reports true. If an earlier AbortWake
// succeeded (lost response) and another actor already woke a live workload, it
// leaves the healthy gateway untouched.
func (r *SleepReaper) reconcileIfSupersededAfterScaleDown(ctx context.Context, gwID string, scaleEpoch int64, target sleepdriver.GatewaySleepTarget, remainingTakeovers int) bool {
	if remainingTakeovers <= 0 {
		return false
	}
	checkCtx, cancelCheck := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancelCheck()
	cur, getErr := r.store.GetSleepState(checkCtx, gwID)
	if getErr != nil || cur == nil || cur.SleepEpoch <= scaleEpoch || !isLiveNonCleanupAwakeOrWaking(cur) {
		return false
	}
	if r.kubeClient != nil {
		status, inspectErr := sleepdriver.InspectGatewayWorkload(checkCtx, r.kubeClient, r.namespace, gwID, r.edgePort)
		if inspectErr != nil {
			r.warn("reconcile after scale-down failed to inspect workload; skipping takeover of newer epoch", gwID, inspectErr)
			return false
		}
		if !status.IsFullyStopped() && status.Replicas > 0 {
			return false
		}
	}
	r.reconcileStaleFreezeReplicas(gwID, target, remainingTakeovers-1)
	return true
}

func (r *SleepReaper) shouldForcePrepareSleep(gatewayID string, lastActivityAt int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.deferrals[gatewayID]
	if !ok {
		return false
	}
	if st.lastActivityAt != lastActivityAt {
		delete(r.deferrals, gatewayID)
		return false
	}
	return st.count >= r.maxBusyDeferrals
}

func (r *SleepReaper) recordBusyDeferral(gatewayID string, lastActivityAt int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.deferrals[gatewayID]
	if st.lastActivityAt != lastActivityAt {
		st = busyDeferralState{count: 0, lastActivityAt: lastActivityAt}
	}
	st.count++
	r.deferrals[gatewayID] = st
}

func (r *SleepReaper) clearBusyDeferral(gatewayID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.deferrals, gatewayID)
}

func (r *SleepReaper) pruneBusyDeferrals(candidates []SleepCandidate) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.deferrals) == 0 {
		return
	}
	active := make(map[string]int64, len(candidates))
	for _, c := range candidates {
		active[c.Root.GatewayID] = c.SleepState.LastActivityAt
	}
	for gwID, st := range r.deferrals {
		lastAct, ok := active[gwID]
		if !ok || lastAct != st.lastActivityAt {
			delete(r.deferrals, gwID)
		}
	}
}

type ExpiredTransitionResult struct {
	Scanned    int
	ReapedPrep int
	ReapedWake int
	FenceRaces int
}

// RunExpiredTransitionReaperTick recovers stuck sleeping_prep and waking rows
// whose transition_deadline_at <= nowMs. Run on leader startup and periodically.
func (r *SleepReaper) RunExpiredTransitionReaperTick(ctx context.Context) (ExpiredTransitionResult, error) {
	if r.store == nil {
		return ExpiredTransitionResult{}, errors.New("sleep reaper store unavailable")
	}
	listNowMs := r.now().UnixMilli()
	expired, err := r.store.ListExpiredTransitions(ctx, listNowMs, r.queryLimit)
	if err != nil {
		return ExpiredTransitionResult{}, err
	}
	res := ExpiredTransitionResult{Scanned: len(expired)}
	for _, row := range expired {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		reapErr := r.reapExpiredRow(ctx, row, &res)
		if reapErr != nil {
			var fence *platformstate.FenceMismatchError
			if errors.As(reapErr, &fence) {
				res.FenceRaces++
				continue
			}
			return res, reapErr
		}
	}
	return res, nil
}

func (r *SleepReaper) reapExpiredRow(ctx context.Context, row platformstate.GatewaySleepState, res *ExpiredTransitionResult) error {
	if row.SleepDriver == platformstate.SleepDriverWarmPoolGCS {
		return r.reapWarmTransition(ctx, row, res)
	}
	rowNowMs := r.now().UnixMilli()
	var reapErr error
	reaped := false

	switch row.SleepState {
	case platformstate.SleepStateSleepingPrep:
		if r.tryLockGateway != nil {
			unlock := r.tryLockGateway(row.GatewayID)
			if unlock == nil {
				return nil
			}
			defer unlock()
		}
		if sleepdriver.IsNoop(r.driver) {
			reapErr = r.store.AbortSleepPrep(ctx, row.GatewayID, row.SleepEpoch, rowNowMs, "reaped: sleep_prep transition deadline expired")
			if reapErr == nil {
				res.ReapedPrep++
				reaped = true
			}
			break
		}
		// Never restore a gateway that is stopped, retiring, or deleted.
		root, rootErr := r.store.GetGatewayRoot(ctx, row.GatewayID)
		if rootErr != nil {
			return rootErr
		}
		if root == nil || root.DesiredStatus != "running" || root.RetirementClaim != nil {
			reapErr = r.store.AbortSleepPrep(ctx, row.GatewayID, row.SleepEpoch, rowNowMs, "reaped: sleep_prep expired while gateway not desired running")
			if reapErr == nil {
				res.ReapedPrep++
				reaped = true
			}
			break
		}
		// Atomically fence the expired sleeping_prep row into waking BEFORE
		// touching Kubernetes so a concurrent CommitSleeping cannot race
		// and be cold-booted after committing sleeping.
		wakeEpoch, claimErr := r.store.ClaimExpiredSleepPrep(ctx, row.GatewayID, row.SleepEpoch, r.ownerIdentity, rowNowMs, rowNowMs+r.prepLeaseMs)
		if claimErr != nil {
			return claimErr
		}
		rowCtx, cancelRow := context.WithTimeout(ctx, r.recoveryBudget())
		defer cancelRow()

		restoreTarget := sleepdriver.GatewaySleepTarget{
			GatewayID:     row.GatewayID,
			Namespace:     r.namespace,
			SleepEpoch:    wakeEpoch,
			WakeMode:      platformstate.WakeModeColdBoot,
			LastSeenPosts: row.LastSeenPosts,
		}
		wakeRes, restoreErr := r.driver.Restore(rowCtx, restoreTarget, sleepdriver.SnapshotRef{})
		if restoreErr != nil {
			// Always run bounded sleeping-ownership reconciliation BEFORE
			// returning even on parent cancellation so a delayed scale-up
			// followed by cancellation never strands a live pod on a sleeping row.
			r.checkSleepingOwnershipLoss(row.GatewayID, restoreTarget, defaultMaxTakeoverReconciles)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// Only revert waking -> sleeping immediately on a deterministic
			// Kubernetes API 4xx rejection when workload inspection also
			// confirms the gateway is fully stopped (no pre-existing live pod).
			if sleepdriver.IsDeterministicKubeRejection(restoreErr) {
				canAbort := false
				if r.kubeClient == nil {
					canAbort = true
				} else {
					checkCtx, cancelCheck := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
					st, inspectErr := sleepdriver.InspectGatewayWorkload(checkCtx, r.kubeClient, r.namespace, row.GatewayID, r.edgePort)
					cancelCheck()
					canAbort = inspectErr == nil && st.IsFullyStopped()
				}
				if canAbort {
					r.warn("reaper restore deterministically rejected for expired sleep_prep; reverting to sleeping cold_boot", row.GatewayID, restoreErr)
					abortCtx, cancelAbort := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
					_ = r.store.AbortWake(abortCtx, row.GatewayID, wakeEpoch, r.now().UnixMilli(), platformstate.WakeModeColdBoot, "reaped: restore rejected after sleep_prep expiry")
					cancelAbort()
				} else {
					r.warn("reaper restore rejected for expired sleep_prep but workload not confirmed stopped; leaving row in waking", row.GatewayID, restoreErr)
				}
			} else {
				r.warn("reaper restore failed ambiguously or timed out for expired sleep_prep; leaving row in waking for reconciliation", row.GatewayID, restoreErr)
			}
			return nil
		}
		// Revalidate desired-running intent AFTER Restore and BEFORE PostWake so
		// a stop or retirement arriving during Restore never dispatches supervisor work.
		stillRunning, recheckErr := r.isGatewayDesiredRunningFresh(ctx, row.GatewayID)
		if recheckErr != nil {
			r.checkSleepingOwnershipLoss(row.GatewayID, restoreTarget, defaultMaxTakeoverReconciles)
			return recheckErr
		}
		if !stillRunning {
			if r.kubeClient != nil {
				r.abortStoppedRecoveryWake(row.GatewayID, wakeEpoch, r.ownerIdentity, restoreTarget, defaultMaxTakeoverReconciles)
			} else {
				r.warn("reaper skipped post-wake after gateway stopped during sleep_prep restore without KubeClient", row.GatewayID, errors.New("gateway no longer desired running"))
			}
			return nil
		}
		podUID, podOrigin, podIDErr := r.captureRestoredPodIdentity(rowCtx, row.GatewayID, wakeRes)
		if podIDErr != nil {
			r.checkSleepingOwnershipLoss(row.GatewayID, restoreTarget, defaultMaxTakeoverReconciles)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			r.warn("reaper could not verify restored pod identity before post-wake for expired sleep_prep; leaving row in waking", row.GatewayID, podIDErr)
			return nil
		}
		if r.supervisor != nil {
			postTarget := restoreTarget
			postTarget.PodName = wakeRes.PodName
			postTarget.PodUID = podUID
			postResp, postErr := sleepdriver.PostWake(rowCtx, r.store, r.supervisor, podOrigin, postTarget, sleepdriver.PostWakeRequest{
				Epoch:                 wakeEpoch,
				GatewayID:             row.GatewayID,
				WakeMode:              platformstate.WakeModeColdBoot,
				SleptAtMs:             row.ReplayFrom(),
				LastSeenPostByChannel: row.LastSeenPosts,
			})
			if postErr != nil || !postResp.Ready {
				r.checkSleepingOwnershipLoss(row.GatewayID, restoreTarget, defaultMaxTakeoverReconciles)
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if postErr == nil {
					postErr = errors.New("post-wake reported ready=false")
				}
				// driver.Restore already brought a live pod up; leave the row in
				// waking so the waking-expiry branch retries PostWake or scales
				// back to 0 before ever reverting to sleeping.
				r.warn("reaper post-wake failed after restore for expired sleep_prep; leaving row in waking", row.GatewayID, postErr)
				return nil
			}
		}
		stillRunning, recheckErr = r.isGatewayDesiredRunningFresh(ctx, row.GatewayID)
		if recheckErr != nil {
			r.checkSleepingOwnershipLoss(row.GatewayID, restoreTarget, defaultMaxTakeoverReconciles)
			return recheckErr
		}
		if !stillRunning {
			if r.kubeClient != nil {
				r.abortStoppedRecoveryWake(row.GatewayID, wakeEpoch, r.ownerIdentity, restoreTarget, defaultMaxTakeoverReconciles)
			} else {
				r.warn("reaper skipped commit awake after gateway stopped during sleep_prep post-wake without KubeClient", row.GatewayID, errors.New("gateway no longer desired running"))
			}
			return nil
		}
		commitCtx, cancelCommit := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		confirmedOrigin, podOK := r.confirmPodBeforeCommit(commitCtx, row.GatewayID, podUID, podOrigin)
		if !podOK {
			cancelCommit()
			r.checkSleepingOwnershipLoss(row.GatewayID, restoreTarget, defaultMaxTakeoverReconciles)
			return nil
		}
		reapErr = r.store.CommitAwake(commitCtx, row.GatewayID, wakeEpoch, confirmedOrigin, r.now().UnixMilli())
		cancelCommit()
		if reapErr != nil {
			r.checkSleepingOwnershipLoss(row.GatewayID, restoreTarget, defaultMaxTakeoverReconciles)
		} else {
			res.ReapedPrep++
			reaped = true
		}
	case platformstate.SleepStateWaking:
		if r.tryLockGateway != nil {
			unlock := r.tryLockGateway(row.GatewayID)
			if unlock == nil {
				return nil
			}
			defer unlock()
		}
		isCleanup := isCleanupScaleDownOwner(row.TransitionOwner)
		isRecoveryRestore := isRecoveryRestoreOwner(row.TransitionOwner)
		wakeMode := platformstate.WakeModeColdBoot
		if isCleanup {
			// Preserve the sleeping gateway's existing wake_mode (e.g.
			// cold_upgrade) across cleanup claim and abort, including crash
			// recovery of an expired cleanup row.
			wakeMode = preserveWakeMode(row.WakeMode)
		} else if row.WakeMode == platformstate.WakeModeColdUpgrade {
			wakeMode = platformstate.WakeModeColdUpgrade
		}

		// Handle cleanup ownership AND noop-driver restarts safely: never mark
		// any waking row sleeping without KubeClient confirming the workload is
		// stopped (even after restarting with SLEEP_DRIVER=noop), and revalidate
		// stop intent and authorized Deployment identity before retrying
		// destructive scale-down.
		if isCleanup {
			if r.kubeClient == nil {
				r.warn("reaper cannot resume cleanup scale-down without KubeClient; retaining cleanup waking state", row.GatewayID, errors.New("kube client unavailable"))
				return nil
			}
			_, cleanupReason, authorizedUID := platformstate.ParseCleanupOwner(*row.TransitionOwner)
			budget := r.recoveryBudget()
			rowCtx, cancelRow := context.WithTimeout(ctx, budget)
			defer cancelRow()
			status, inspectErr := sleepdriver.InspectGatewayWorkload(rowCtx, r.kubeClient, r.namespace, row.GatewayID, r.edgePort)
			if inspectErr != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				r.warn("reaper failed to inspect deployment before cleanup scale-down; retaining cleanup waking state", row.GatewayID, inspectErr)
				return nil
			}
			if status.IsFullyStopped() {
				// If stopped cleanup crashed after scaling to 0 and the gateway
				// was switched back to desired running before this sweep, resume
				// recovery restoration instead of abandoning it to sleeping.
				if cleanupReason == platformstate.CleanupReasonStopped {
					desiredRunning, rootErr := r.isGatewayDesiredRunning(rowCtx, row.GatewayID)
					if rootErr != nil {
						return rootErr
					}
					if desiredRunning {
						if sleepdriver.IsNoop(r.driver) {
							r.warn("reaper cannot resume stopped-cleanup recovery under noop driver while desired running; retaining waking state", row.GatewayID, nil)
							return nil
						}
						recEpoch, claimErr := r.store.ClaimExpiredWaking(ctx, row.GatewayID, row.SleepEpoch, platformstate.TransitionOwnerRecoveryRestore, rowNowMs, rowNowMs+r.prepLeaseMs)
						if claimErr != nil {
							return claimErr
						}
						reaped, reapErr = r.resumeRecoveryRestore(ctx, rowCtx, row, recEpoch, wakeMode, budget, res)
						break
					}
				}
				claimedEpoch, claimErr := r.store.ClaimExpiredWaking(ctx, row.GatewayID, row.SleepEpoch, *row.TransitionOwner, rowNowMs, rowNowMs+r.prepLeaseMs)
				if claimErr != nil {
					return claimErr
				}
				abortCtx, cancelAbort := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				reapErr = r.store.AbortWake(abortCtx, row.GatewayID, claimedEpoch, r.now().UnixMilli(), wakeMode, "reaped: completed cleanup scale-to-zero")
				cancelAbort()
				if reapErr == nil {
					res.ReapedWake++
					reaped = true
				}
				break
			}

			// Revalidate cleanup authorization when the workload is still live:
			// 1. If cleanup was authorized for a stopped/retired gateway and the
			//    gateway is desired running again, DO NOT scale it down.
			// 2. If cleanup was bound to an authorized Deployment UID and a
			//    different replacement Deployment now exists, OR if cleanup has
			//    no bound Deployment UID (e.g. fallback sleeping-cleanup after
			//    an inspection failure): require independent stop authorization
			//    before adopting and scaling down the live Deployment.
			identityReplaced := authorizedUID != "" && status.DeploymentExists && status.DeploymentUID != "" && status.DeploymentUID != authorizedUID
			unboundLiveTarget := authorizedUID == "" && status.DeploymentExists
			if cleanupReason == platformstate.CleanupReasonStopped || identityReplaced || unboundLiveTarget {
				desiredRunning, rootErr := r.isGatewayDesiredRunning(rowCtx, row.GatewayID)
				if rootErr != nil {
					return rootErr
				}
				if desiredRunning {
					if !status.AmbiguousRollout && status.DeploymentExists && status.Replicas > 0 && status.ReadyPod != nil {
						claimedEpoch, claimErr := r.store.ClaimExpiredWaking(ctx, row.GatewayID, row.SleepEpoch, r.ownerIdentity, rowNowMs, rowNowMs+r.prepLeaseMs)
						if claimErr != nil {
							return claimErr
						}
						outcome, wakeErr := r.completeReadyPodWake(ctx, rowCtx, row, claimedEpoch, wakeMode, status.ReadyPod.Name, status.ReadyPod.UID, status.ReadyPod.Origin, budget)
						if outcome == readyPodWakeCommitted {
							res.ReapedWake++
							reaped = true
						} else if wakeErr != nil && outcome == readyPodWakeDeferred {
							reapErr = wakeErr
						}
					} else {
						r.warn("reaper cancelled cleanup scale-down after intent reversal, replacement, or unbound target; retaining waking state", row.GatewayID, nil)
					}
					break
				}
				if identityReplaced || unboundLiveTarget {
					cleanupReason = platformstate.CleanupReasonStopped
					authorizedUID = status.DeploymentUID
				}
			}

			ownerToClaim := *row.TransitionOwner
			if status.DeploymentUID != "" {
				bindReason := cleanupReason
				if bindReason == "" {
					bindReason = platformstate.CleanupReasonSleepingCleanup
				}
				if authorizedUID == "" || identityReplaced || unboundLiveTarget {
					ownerToClaim = platformstate.FormatCleanupOwner(bindReason, status.DeploymentUID)
				}
			}
			claimedEpoch, claimErr := r.store.ClaimExpiredWaking(ctx, row.GatewayID, row.SleepEpoch, ownerToClaim, rowNowMs, rowNowMs+r.prepLeaseMs)
			if claimErr != nil {
				return claimErr
			}
			cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), budget)
			defer cancelCleanup()
			// Revalidate stop intent AFTER claiming cleanup and BEFORE issuing
			// the destructive scale-to-0 PATCH so a restart arriving after the
			// DB claim never scales down a newly desired-running gateway.
			if cleanupReason == platformstate.CleanupReasonStopped {
				nowRunning, intentErr := r.isGatewayDesiredRunning(cleanupCtx, row.GatewayID)
				if intentErr != nil {
					return intentErr
				}
				if nowRunning {
					if !status.AmbiguousRollout && status.DeploymentExists && status.Replicas > 0 && status.ReadyPod != nil {
						outcome, wakeErr := r.completeReadyPodWake(ctx, rowCtx, row, claimedEpoch, wakeMode, status.ReadyPod.Name, status.ReadyPod.UID, status.ReadyPod.Origin, budget)
						if outcome == readyPodWakeCommitted {
							res.ReapedWake++
							reaped = true
						} else if wakeErr != nil && outcome == readyPodWakeDeferred {
							reapErr = wakeErr
						}
					} else {
						r.warn("reaper cancelled stopped cleanup after post-claim intent recheck; retaining waking state", row.GatewayID, nil)
					}
					break
				}
			}
			scaleTarget := sleepdriver.GatewaySleepTarget{
				GatewayID:     row.GatewayID,
				Namespace:     r.namespace,
				SleepEpoch:    claimedEpoch,
				WakeMode:      wakeMode,
				LastSeenPosts: row.LastSeenPosts,
			}
			if scaleErr := r.scaleToZeroWithObserved(cleanupCtx, row.GatewayID, status.DeploymentExists, status.DeploymentUID, status.DeploymentResourceVersion); scaleErr != nil {
				if r.reconcileIfSupersededAfterScaleDown(ctx, row.GatewayID, claimedEpoch, scaleTarget, defaultMaxTakeoverReconciles) {
					res.FenceRaces++
					return nil
				}
				r.warn("reaper failed to resume cleanup scale-to-0; retaining cleanup waking state", row.GatewayID, scaleErr)
				return nil
			}
			if cleanupReason == platformstate.CleanupReasonStopped && r.shouldSkipStoppedAbort(ctx, row.GatewayID) {
				break
			}
			abortCtx, cancelAbort := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			reapErr = r.store.AbortWake(abortCtx, row.GatewayID, claimedEpoch, r.now().UnixMilli(), wakeMode, "reaped: completed cleanup scale-to-zero")
			cancelAbort()
			if reapErr == nil {
				res.ReapedWake++
				reaped = true
			} else {
				var abortFence *platformstate.FenceMismatchError
				if errors.As(reapErr, &abortFence) {
					if abortFence.Actual == platformstate.SleepStateAwake || abortFence.Actual == platformstate.SleepStateWaking {
						r.reconcileStaleFreezeReplicas(row.GatewayID, scaleTarget, defaultMaxTakeoverReconciles)
					}
				} else if r.reconcileIfSupersededAfterScaleDown(ctx, row.GatewayID, claimedEpoch, scaleTarget, defaultMaxTakeoverReconciles) {
					res.FenceRaces++
					return nil
				}
			}
			break
		}

		if sleepdriver.IsNoop(r.driver) {
			if r.kubeClient == nil {
				r.warn("reaper cannot confirm stopped workload under noop driver without KubeClient; retaining waking state", row.GatewayID, errors.New("kube client unavailable"))
				return nil
			}
			budget := r.recoveryBudget()
			rowCtx, cancelRow := context.WithTimeout(ctx, budget)
			defer cancelRow()
			status, inspectErr := sleepdriver.InspectGatewayWorkload(rowCtx, r.kubeClient, r.namespace, row.GatewayID, r.edgePort)
			if inspectErr != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				r.warn("reaper failed to inspect workload under noop driver for expired waking row; retaining waking state", row.GatewayID, inspectErr)
				return nil
			}
			if status.AmbiguousRollout {
				r.warn("reaper detected competing ready pods under noop driver; deferring reconciliation", row.GatewayID, errors.New("multiple competing ready pods"))
				return nil
			}
			if status.IsFullyStopped() {
				if isRecoveryRestore {
					desiredRunning, rootErr := r.isGatewayDesiredRunning(rowCtx, row.GatewayID)
					if rootErr != nil {
						return rootErr
					}
					if desiredRunning {
						r.warn("reaper cannot resume recovery restore under noop driver while gateway desired running; retaining waking state", row.GatewayID, nil)
						return nil
					}
				}
				reapErr = r.store.AbortWake(ctx, row.GatewayID, row.SleepEpoch, rowNowMs, wakeMode, "reaped: waking transition deadline expired")
				if reapErr == nil {
					res.ReapedWake++
					reaped = true
				}
				break
			}
			// Workload is still live under noop driver: check desired-running
			// intent before claiming cleanup or scaling down so a healthy
			// desired-running gateway is NEVER scaled to zero.
			desiredRunning, rootErr := r.isGatewayDesiredRunning(rowCtx, row.GatewayID)
			if rootErr != nil {
				return rootErr
			}
			if desiredRunning {
				// Gateway should run: finish PostWake + CommitAwake if a single
				// Ready pod is serving, or retain waking without scaling down.
				if status.DeploymentExists && status.Replicas > 0 && status.ReadyPod != nil {
					claimedEpoch, claimErr := r.store.ClaimExpiredWaking(ctx, row.GatewayID, row.SleepEpoch, r.ownerIdentity, rowNowMs, rowNowMs+r.prepLeaseMs)
					if claimErr != nil {
						return claimErr
					}
					outcome, wakeErr := r.completeReadyPodWake(ctx, rowCtx, row, claimedEpoch, wakeMode, status.ReadyPod.Name, status.ReadyPod.UID, status.ReadyPod.Origin, budget)
					switch outcome {
					case readyPodWakeCommitted:
						res.ReapedWake++
						reaped = true
					case readyPodWakePostFailed:
						r.warn("reaper post-wake failed under noop driver for desired-running waking row; retaining waking state", row.GatewayID, wakeErr)
					case readyPodWakeStopped:
						r.warn("reaper observed gateway stop before commit awake under noop driver; deferring reconciliation", row.GatewayID, errors.New("gateway no longer desired running"))
					case readyPodWakeDeferred:
						reapErr = wakeErr
					}
				} else {
					r.warn("reaper observed non-ready live workload for desired-running waking row under noop driver; retaining waking state", row.GatewayID, errors.New("workload not ready"))
				}
				break
			}
			// Gateway is stopped or retired with a live workload under noop
			// driver: acquire structured stopped cleanup ownership, scale down
			// bound to observed Deployment UID/resourceVersion, and only abort
			// once stopped.
			if ctx.Err() != nil {
				return ctx.Err()
			}
			cleanupOwner := platformstate.FormatCleanupOwner(platformstate.CleanupReasonStopped, status.DeploymentUID)
			abortEpoch, claimErr := r.store.ClaimExpiredWaking(ctx, row.GatewayID, row.SleepEpoch, cleanupOwner, rowNowMs, rowNowMs+r.prepLeaseMs)
			if claimErr != nil {
				return claimErr
			}
			cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), budget)
			defer cancelCleanup()
			if nowRunning, intentErr := r.isGatewayDesiredRunning(cleanupCtx, row.GatewayID); intentErr != nil {
				return intentErr
			} else if nowRunning {
				r.warn("reaper cancelled noop stopped cleanup after post-claim intent recheck; retaining waking state", row.GatewayID, nil)
				break
			}
			if scaleErr := r.scaleToZeroWithObserved(cleanupCtx, row.GatewayID, status.DeploymentExists, status.DeploymentUID, status.DeploymentResourceVersion); scaleErr != nil {
				r.warn("reaper failed to scale stopped waking workload under noop driver; retaining cleanup waking state", row.GatewayID, scaleErr)
				return nil
			}
			if r.shouldSkipStoppedAbort(ctx, row.GatewayID) {
				break
			}
			abortCtx, cancelAbort := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			reapErr = r.store.AbortWake(abortCtx, row.GatewayID, abortEpoch, r.now().UnixMilli(), wakeMode, "reaped: waking transition deadline expired after scale-to-zero")
			cancelAbort()
			if reapErr == nil {
				res.ReapedWake++
				reaped = true
			}
			break
		}

		// Atomically claim and fence the expired waking row BEFORE inspecting
		// or mutating Kubernetes so any stalled previous waker on row.SleepEpoch
		// cannot concurrently CommitAwake. Preserve TransitionOwnerRecoveryRestore
		// across claims so a crash before Restore still resumes restoration.
		claimOwner := r.ownerIdentity
		if isRecoveryRestore {
			claimOwner = platformstate.TransitionOwnerRecoveryRestore
		}
		claimedEpoch, claimErr := r.store.ClaimExpiredWaking(ctx, row.GatewayID, row.SleepEpoch, claimOwner, rowNowMs, rowNowMs+r.prepLeaseMs)
		if claimErr != nil {
			return claimErr
		}

		budget := r.recoveryBudget()
		rowCtx, cancelRow := context.WithTimeout(ctx, budget)
		defer cancelRow()

		if r.kubeClient != nil {
			status, inspectErr := sleepdriver.InspectGatewayWorkload(rowCtx, r.kubeClient, r.namespace, row.GatewayID, r.edgePort)
			if inspectErr != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				r.warn("reaper failed to inspect workload for expired waking row; retaining waking state", row.GatewayID, inspectErr)
				return nil
			}
			if status.AmbiguousRollout {
				r.warn("reaper detected competing ready pods during rollout for expired waking row; deferring reconciliation", row.GatewayID, errors.New("multiple competing ready pods"))
				return nil
			}
			if status.IsFullyStopped() {
				// If this row came from stale-Freeze recovery compensation
				// (which crashed before calling driver.Restore), resume
				// restoration while the gateway is still desired running
				// instead of abandoning a previously awake gateway to sleeping.
				if isRecoveryRestore {
					desiredRunning, rootErr := r.isGatewayDesiredRunning(rowCtx, row.GatewayID)
					if rootErr != nil {
						return rootErr
					}
					if desiredRunning {
						reaped, reapErr = r.resumeRecoveryRestore(ctx, rowCtx, row, claimedEpoch, wakeMode, budget, res)
						break
					}
				}
				abortCtx, cancelAbort := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				reapErr = r.store.AbortWake(abortCtx, row.GatewayID, claimedEpoch, r.now().UnixMilli(), wakeMode, "reaped: waking transition deadline expired")
				cancelAbort()
				if reapErr == nil {
					res.ReapedWake++
					reaped = true
				}
				break
			}

			// Re-query gateway desired-running intent AFTER claim & workload
			// inspection so a concurrent stop/retirement or return-to-running
			// takes the right branch.
			desiredRunning, rootErr := r.isGatewayDesiredRunning(rowCtx, row.GatewayID)
			if rootErr != nil {
				return rootErr
			}

			// If recovery restoration was interrupted after scaling replicas >= 1
			// but before a pod became Ready, retain TransitionOwnerRecoveryRestore
			// while the gateway is still desired running instead of falling
			// through to rollback scale-down.
			if isRecoveryRestore && desiredRunning && (status.ReadyPod == nil || !status.DeploymentExists || status.Replicas <= 0) {
				r.warn("reaper observed recovery-restore pod still starting; retaining recovery waking state", row.GatewayID, nil)
				return nil
			}

			postFailed := false
			if desiredRunning && status.DeploymentExists && status.Replicas > 0 && status.ReadyPod != nil {
				outcome, wakeErr := r.completeReadyPodWake(ctx, rowCtx, row, claimedEpoch, wakeMode, status.ReadyPod.Name, status.ReadyPod.UID, status.ReadyPod.Origin, budget)
				switch outcome {
				case readyPodWakeCommitted:
					res.ReapedWake++
					reaped = true
					break
				case readyPodWakePostFailed:
					postFailed = true
					r.warn("reaper post-wake retry failed for expired waking row; fencing before scale-to-zero", row.GatewayID, wakeErr)
				case readyPodWakeStopped:
					desiredRunning = false
				case readyPodWakeDeferred:
					if wakeErr != nil {
						return wakeErr
					}
					return nil
				}
				if reaped {
					break
				}
			}

			// Never begin destructive rollback if the parent reaper context was
			// cancelled (controller shutdown / leadership loss).
			if ctx.Err() != nil {
				return ctx.Err()
			}

			// Use a fresh bounded cleanup context decoupled from rowCtx/postCtx
			// so a timed-out PostWake cannot cancel rollback fencing and wedge
			// the waking row forever.
			cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), budget)
			defer cancelCleanup()

			// If we entered rollback solely because !desiredRunning (not a
			// PostWake failure) while a live Ready pod exists, revalidate intent
			// right before scaling down so a gateway that flipped back to
			// running is not scaled to zero.
			if !postFailed && !desiredRunning && status.DeploymentExists && status.Replicas > 0 && status.ReadyPod != nil {
				nowRunning, recheckErr := r.isGatewayDesiredRunning(cleanupCtx, row.GatewayID)
				if recheckErr != nil {
					return recheckErr
				}
				if nowRunning {
					r.warn("reaper observed gateway return to desired running before scale-down; deferring waking reconciliation", row.GatewayID, errors.New("gateway desired running"))
					return nil
				}
			}

			// Atomically transition our live owned waking lease into structured
			// cleanup ownership via ClaimOwnedCleanup BEFORE EVERY destructive
			// ScaleGatewayToZero, encoding both cleanup reason (stopped vs
			// rollback) and authorized Deployment UID.
			cleanupReason := platformstate.CleanupReasonRollback
			if !postFailed && !desiredRunning {
				cleanupReason = platformstate.CleanupReasonStopped
			}
			cleanupOwner := platformstate.FormatCleanupOwner(cleanupReason, status.DeploymentUID)
			fenceNow := r.now().UnixMilli()
			abortEpoch, fenceErr := r.store.ClaimOwnedCleanup(cleanupCtx, row.GatewayID, claimedEpoch, claimOwner, cleanupOwner, fenceNow, fenceNow+r.prepLeaseMs)
			if fenceErr != nil {
				return fenceErr
			}
			if cleanupReason == platformstate.CleanupReasonStopped {
				if nowRunning, intentErr := r.isGatewayDesiredRunning(cleanupCtx, row.GatewayID); intentErr != nil {
					return intentErr
				} else if nowRunning {
					r.warn("reaper cancelled stopped rollback after post-claim intent recheck; retaining waking state", row.GatewayID, nil)
					return nil
				}
			}
			scaleTarget := sleepdriver.GatewaySleepTarget{
				GatewayID:     row.GatewayID,
				Namespace:     r.namespace,
				SleepEpoch:    abortEpoch,
				WakeMode:      wakeMode,
				LastSeenPosts: row.LastSeenPosts,
			}
			// Scale back to 0 bound to the Deployment UID and resourceVersion
			// observed before authorizing cleanup, and confirm zero active pods
			// before marking the gateway sleeping.
			if scaleErr := r.scaleToZeroWithObserved(cleanupCtx, row.GatewayID, status.DeploymentExists, status.DeploymentUID, status.DeploymentResourceVersion); scaleErr != nil {
				// On ambiguous scale-to-zero failure (e.g. patch committed then
				// pod-termination wait timed out), re-check live ownership: if
				// another leader concurrently advanced the row to awake/waking
				// at a newer epoch, reconcile replicas so an awake gateway is
				// not left scaled to 0.
				if r.reconcileIfSupersededAfterScaleDown(ctx, row.GatewayID, abortEpoch, scaleTarget, defaultMaxTakeoverReconciles) {
					res.FenceRaces++
					return nil
				}
				r.warn("reaper failed to scale expired waking deployment to 0; retaining waking state", row.GatewayID, scaleErr)
				return nil
			}
			if cleanupReason == platformstate.CleanupReasonStopped && r.shouldSkipStoppedAbort(ctx, row.GatewayID) {
				break
			}
			abortCtx, cancelAbort := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			reapErr = r.store.AbortWake(abortCtx, row.GatewayID, abortEpoch, r.now().UnixMilli(), wakeMode, "reaped: waking transition deadline expired after scale-to-zero")
			cancelAbort()
			if reapErr == nil {
				res.ReapedWake++
				reaped = true
			} else {
				var abortFence *platformstate.FenceMismatchError
				if errors.As(reapErr, &abortFence) {
					if abortFence.Actual == platformstate.SleepStateAwake || abortFence.Actual == platformstate.SleepStateWaking {
						r.reconcileStaleFreezeReplicas(row.GatewayID, scaleTarget, defaultMaxTakeoverReconciles)
					}
				} else if r.reconcileIfSupersededAfterScaleDown(ctx, row.GatewayID, abortEpoch, scaleTarget, defaultMaxTakeoverReconciles) {
					// Transient/timeout AbortWake error after another leader
					// already superseded abortEpoch and committed awake:
					// reconciled Deployment replicas back up.
					res.FenceRaces++
					return nil
				}
			}
			break
		}

		// Non-noop driver without a direct KubeClient (e.g. non-K8s or mock
		// driver): without workload inspection confirming 0 replicas, NEVER
		// call AbortWake (even if a retry Restore is rejected with 4xx, an
		// earlier Restore may already have started a live pod).
		desiredRunning, rootErr := r.isGatewayDesiredRunning(rowCtx, row.GatewayID)
		if rootErr != nil {
			return rootErr
		}
		if !desiredRunning {
			r.warn("reaper cannot confirm stopped workload without KubeClient for expired waking row; retaining waking state", row.GatewayID, errors.New("kube client unavailable"))
			return nil
		}
		restoreTarget := sleepdriver.GatewaySleepTarget{
			GatewayID:     row.GatewayID,
			Namespace:     r.namespace,
			SleepEpoch:    claimedEpoch,
			WakeMode:      wakeMode,
			LastSeenPosts: row.LastSeenPosts,
		}
		wakeRes, restoreErr := r.driver.Restore(rowCtx, restoreTarget, sleepdriver.SnapshotRef{})
		if restoreErr != nil {
			r.warn("reaper retry restore failed without KubeClient for expired waking row; retaining waking state", row.GatewayID, restoreErr)
			return nil
		}
		// Revalidate desired-running intent AFTER Restore and BEFORE PostWake so
		// a stop or retirement arriving during Restore never dispatches supervisor work.
		stillRunning, recheckErr := r.isGatewayDesiredRunningFresh(ctx, row.GatewayID)
		if recheckErr != nil {
			return recheckErr
		}
		if !stillRunning {
			r.warn("reaper skipped post-wake after gateway stopped during restore without KubeClient; retaining waking state", row.GatewayID, errors.New("gateway no longer desired running"))
			return nil
		}
		if r.supervisor != nil {
			postTarget := restoreTarget
			postTarget.PodName = wakeRes.PodName
			postTarget.PodUID = wakeRes.PodUID
			postResp, postErr := sleepdriver.PostWake(rowCtx, r.store, r.supervisor, wakeRes.Origin, postTarget, sleepdriver.PostWakeRequest{
				Epoch:                 claimedEpoch,
				GatewayID:             row.GatewayID,
				WakeMode:              wakeMode,
				SleptAtMs:             row.ReplayFrom(),
				LastSeenPostByChannel: row.LastSeenPosts,
			})
			if postErr != nil || !postResp.Ready {
				if postErr == nil {
					postErr = errors.New("post-wake reported ready=false")
				}
				r.warn("reaper post-wake retry failed for expired waking row; retaining waking state", row.GatewayID, postErr)
				return nil
			}
		}
		commitCtx, cancelCommit := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		stillRunning, recheckErr = r.isGatewayDesiredRunning(commitCtx, row.GatewayID)
		if recheckErr != nil {
			cancelCommit()
			return recheckErr
		}
		if !stillRunning {
			cancelCommit()
			r.warn("reaper skipped commit awake after gateway stopped without KubeClient; retaining waking state", row.GatewayID, errors.New("gateway no longer desired running"))
			return nil
		}
		reapErr = r.store.CommitAwake(commitCtx, row.GatewayID, claimedEpoch, wakeRes.Origin, r.now().UnixMilli())
		cancelCommit()
		if reapErr == nil {
			res.ReapedWake++
			reaped = true
		}
	default:
		return nil
	}
	if reapErr != nil {
		return reapErr
	}
	if reaped && r.logger != nil {
		r.logger.Warn("reaped expired sleep transition", servicelogger.Fields{
			"gatewayId":  row.GatewayID,
			"sleepState": row.SleepState,
			"sleepEpoch": row.SleepEpoch,
		})
	}
	return nil
}

type ScheduledWakeResult struct {
	Due       int
	Succeeded int
	Failed    int
}

// RunDueScheduledWakesTick wakes sleeping gateways whose next_scheduled_wake_at
// is due, using a bounded concurrency semaphore and per-gateway jitter.
func (r *SleepReaper) RunDueScheduledWakesTick(ctx context.Context) (ScheduledWakeResult, error) {
	if r.store == nil {
		return ScheduledWakeResult{}, errors.New("sleep reaper store unavailable")
	}
	if r.wakeGateway == nil {
		return ScheduledWakeResult{}, nil
	}
	nowMs, err := r.store.DatabaseTime(ctx)
	if err != nil {
		return ScheduledWakeResult{}, err
	}
	due, err := r.store.ListDueScheduledWakes(ctx, nowMs, r.queryLimit)
	if err != nil {
		return ScheduledWakeResult{}, err
	}
	res := ScheduledWakeResult{Due: len(due)}
	if len(due) == 0 {
		return res, nil
	}

	sem := make(chan struct{}, r.maxConcurrentWake)
	var wg sync.WaitGroup
	var resMu sync.Mutex

	for _, row := range due {
		if ctx.Err() != nil {
			break
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break
		}
		if ctx.Err() != nil {
			<-sem
			break
		}
		gwID := row.GatewayID
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()

			if jitter := r.jitterFn(gwID, r.maxJitter); jitter > 0 {
				timer := time.NewTimer(jitter)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}

			err := r.wakeGateway(ctx, gwID, "schedule")
			resMu.Lock()
			if err != nil {
				res.Failed++
				r.warn("scheduled wake failed", gwID, err)
			} else {
				res.Succeeded++
			}
			resMu.Unlock()
		}()
	}
	wg.Wait()
	return res, ctx.Err()
}

func (r *SleepReaper) warn(msg, gatewayID string, err error) {
	if r.logger != nil {
		errText := ""
		if err != nil {
			errText = err.Error()
		}
		r.logger.Warn(msg, servicelogger.Fields{"gatewayId": gatewayID, "error": errText})
	}
}

package platformstate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	SleepStateAwake        = "awake"
	SleepStateSleepingPrep = "sleeping_prep"
	SleepStateSleeping     = "sleeping"
	SleepStateWaking       = "waking"

	WakeModeSnapshot    = "snapshot"
	WakeModeColdUpgrade = "cold_upgrade"
	WakeModeColdBoot    = "cold_boot"

	SleepDriverNoop           = "noop"
	SleepDriverGKEPodSnapshot = "gke-pod-snapshot"
	SleepDriverK8sCheckpoint  = "k8s-checkpoint"
	SleepDriverKataCLH        = "kata-clh"
	SleepDriverGCESuspend     = "gce-suspend"
	SleepDriverWarmPoolGCS    = "warm-pool-gcs"

	// TransitionOwnerCleanupScaleDown marks a waking row created solely to
	// scale down a stale compensating restore or rollback and revert back to
	// sleeping. Structured values append ":<reason>" or ":<reason>:<uid>" via
	// FormatCleanupOwner so crash recovery can revalidate stop intent and
	// Deployment identity before retrying destructive scale-down.
	TransitionOwnerCleanupScaleDown = "reaper:cleanup-scale-down"

	// TransitionOwnerRecoveryRestore marks a waking row claimed by stale-Freeze
	// compensation so crash recovery after a pre-Restore crash resumes Restore
	// instead of aborting a previously awake gateway to sleeping.
	TransitionOwnerRecoveryRestore = "reaper:recovery-restore"

	CleanupReasonStopped         = "stopped"
	CleanupReasonRollback        = "rollback"
	CleanupReasonSleepingCleanup = "sleeping-cleanup"

	defaultSleepQueryLimit = 100
)

// FormatCleanupOwner encodes a cleanup reason and optional authorized
// Deployment UID into transition_owner using the TransitionOwnerCleanupScaleDown
// prefix (without requiring a DB schema migration).
func FormatCleanupOwner(reason, deploymentUID string) string {
	r := strings.ReplaceAll(strings.TrimSpace(reason), ":", "_")
	uid := strings.TrimSpace(deploymentUID)
	if r == "" && uid == "" {
		return TransitionOwnerCleanupScaleDown
	}
	if r == "" {
		r = CleanupReasonRollback
	}
	if uid == "" {
		return TransitionOwnerCleanupScaleDown + ":" + r
	}
	return TransitionOwnerCleanupScaleDown + ":" + r + ":" + uid
}

// IsCleanupScaleDownOwner reports whether owner carries the cleanup scale-down
// marker (either legacy bare TransitionOwnerCleanupScaleDown or structured
// "reaper:cleanup-scale-down:<reason>[:<uid>]").
func IsCleanupScaleDownOwner(owner string) bool {
	return owner == TransitionOwnerCleanupScaleDown || strings.HasPrefix(owner, TransitionOwnerCleanupScaleDown+":")
}

// ParseCleanupOwner parses a cleanup transition_owner into its cleanup marker,
// reason, and optional authorized Deployment UID.
func ParseCleanupOwner(owner string) (isCleanup bool, reason string, authorizedUID string) {
	if owner == TransitionOwnerCleanupScaleDown {
		return true, "", ""
	}
	prefix := TransitionOwnerCleanupScaleDown + ":"
	if !strings.HasPrefix(owner, prefix) {
		return false, "", ""
	}
	rest := strings.TrimPrefix(owner, prefix)
	r, uid, _ := strings.Cut(rest, ":")
	return true, strings.TrimSpace(r), strings.TrimSpace(uid)
}

// IsRecoveryRestoreOwner reports whether owner marks a stale-Freeze recovery
// restore claim.
func IsRecoveryRestoreOwner(owner string) bool {
	return owner == TransitionOwnerRecoveryRestore
}

type GatewaySleepState struct {
	GatewayID            string            `json:"gatewayId"`
	SleepState           string            `json:"sleepState"`
	SleepDriver          string            `json:"sleepDriver"`
	SleepEpoch           int64             `json:"sleepEpoch"`
	SnapshotRef          *string           `json:"snapshotRef,omitempty"`
	SnapshotPayloadHash  *string           `json:"snapshotPayloadHash,omitempty"`
	SnapshotRelease      *int64            `json:"snapshotRelease,omitempty"`
	WakeMode             string            `json:"wakeMode"`
	LastActivityAt       int64             `json:"lastActivityAt"`
	LastStateChangeAt    int64             `json:"lastStateChangeAt"`
	ReplayFromMs         *int64            `json:"replayFromMs,omitempty"`
	LastWokeAt           *int64            `json:"lastWokeAt,omitempty"`
	NextScheduledWakeAt  *int64            `json:"nextScheduledWakeAt,omitempty"`
	LastSeenPosts        map[string]string `json:"lastSeenPosts"`
	ActiveEndpointOrigin *string           `json:"activeEndpointOrigin,omitempty"`
	TransitionOwner      *string           `json:"transitionOwner,omitempty"`
	TransitionStartedAt  *int64            `json:"transitionStartedAt,omitempty"`
	TransitionDeadlineAt *int64            `json:"transitionDeadlineAt,omitempty"`
	LastSleepError       *string           `json:"lastSleepError,omitempty"`
	Revision             string            `json:"revision"`
}

// ReplayFrom is fixed at the start of a sleep cycle. Wake retries, leader
// changes and snapshot invalidation all move LastStateChangeAt forward.
func (s GatewaySleepState) ReplayFrom() int64 {
	if s.ReplayFromMs != nil {
		return *s.ReplayFromMs
	}
	return s.LastStateChangeAt // Snapshot created before migration 43.
}

func isValidWakeMode(mode string) bool {
	switch mode {
	case WakeModeSnapshot, WakeModeColdUpgrade, WakeModeColdBoot:
		return true
	default:
		return false
	}
}

func isValidSleepState(state string) bool {
	switch state {
	case SleepStateAwake, SleepStateSleepingPrep, SleepStateSleeping, SleepStateWaking:
		return true
	default:
		return false
	}
}

// DecodeGatewaySleepStateRow decodes a raw gateway_sleep_state row (such as one
// returned by Watch for the "sleepState" aggregate) into a typed record.
func DecodeGatewaySleepStateRow(row map[string]any) (*GatewaySleepState, error) {
	gwID, ok := rowString(row, "gateway_id")
	if !ok || gwID == "" {
		return nil, &MalformedRecordError{Record: RecordKey{Aggregate: "sleep-state", Key: gwID}, Detail: "missing gateway_id"}
	}
	key := RecordKey{Aggregate: "sleep-state", Key: gwID}
	state, ok := rowString(row, "sleep_state")
	if !ok || !isValidSleepState(state) {
		return nil, &MalformedRecordError{Record: key, Detail: fmt.Sprintf("invalid sleep_state %q", state)}
	}
	driver, ok := rowString(row, "sleep_driver")
	if !ok || driver == "" {
		return nil, &MalformedRecordError{Record: key, Detail: "missing sleep_driver"}
	}
	wakeMode, ok := rowString(row, "wake_mode")
	if !ok || !isValidWakeMode(wakeMode) {
		return nil, &MalformedRecordError{Record: key, Detail: fmt.Sprintf("invalid wake_mode %q", wakeMode)}
	}
	epoch, ok := rowInt64(row, "sleep_epoch")
	if !ok {
		return nil, &MalformedRecordError{Record: key, Detail: "missing sleep_epoch"}
	}
	lastActivityAt, ok := rowInt64(row, "last_activity_at")
	if !ok {
		return nil, &MalformedRecordError{Record: key, Detail: "missing last_activity_at"}
	}
	lastStateChangeAt, ok := rowInt64(row, "last_state_change_at")
	if !ok {
		return nil, &MalformedRecordError{Record: key, Detail: "missing last_state_change_at"}
	}

	posts := make(map[string]string)
	if rawPosts, exists := row["last_seen_posts_json"]; exists && rawPosts != nil {
		switch m := rawPosts.(type) {
		case map[string]any:
			for ch, val := range m {
				s, ok := val.(string)
				if !ok {
					return nil, &MalformedRecordError{Record: key, Detail: fmt.Sprintf("last_seen_posts_json[%q] is not a string", ch)}
				}
				posts[ch] = s
			}
		case map[string]string:
			for ch, val := range m {
				posts[ch] = val
			}
		default:
			return nil, &MalformedRecordError{Record: key, Detail: "last_seen_posts_json is not an object"}
		}
	}

	rec := &GatewaySleepState{
		GatewayID:         gwID,
		SleepState:        state,
		SleepDriver:       driver,
		SleepEpoch:        epoch,
		WakeMode:          wakeMode,
		LastActivityAt:    lastActivityAt,
		LastStateChangeAt: lastStateChangeAt,
		LastSeenPosts:     posts,
		Revision:          revisionOfRow(row),
	}
	if v, ok := rowString(row, "snapshot_ref"); ok {
		rec.SnapshotRef = &v
	}
	if v, ok := rowString(row, "snapshot_payload_hash"); ok {
		rec.SnapshotPayloadHash = &v
	}
	if v, ok := rowInt64(row, "snapshot_release"); ok {
		rec.SnapshotRelease = &v
	}
	if v, ok := rowInt64(row, "replay_from_ms"); ok {
		rec.ReplayFromMs = &v
	}
	if v, ok := rowInt64(row, "last_woke_at"); ok {
		rec.LastWokeAt = &v
	}
	if v, ok := rowInt64(row, "next_scheduled_wake_at"); ok {
		rec.NextScheduledWakeAt = &v
	}
	if v, ok := rowString(row, "active_endpoint_origin"); ok {
		rec.ActiveEndpointOrigin = &v
	}
	if v, ok := rowString(row, "transition_owner"); ok {
		rec.TransitionOwner = &v
	}
	if v, ok := rowInt64(row, "transition_started_at"); ok {
		rec.TransitionStartedAt = &v
	}
	if v, ok := rowInt64(row, "transition_deadline_at"); ok {
		rec.TransitionDeadlineAt = &v
	}
	if v, ok := rowString(row, "last_sleep_error"); ok {
		rec.LastSleepError = &v
	}
	return rec, nil
}

func decodeSleepStateRows(rows []map[string]any, err error) ([]GatewaySleepState, error) {
	if err != nil {
		return nil, err
	}
	out := make([]GatewaySleepState, 0, len(rows))
	for _, row := range rows {
		rec, err := DecodeGatewaySleepStateRow(row)
		if err != nil {
			return nil, err
		}
		out = append(out, *rec)
	}
	return out, nil
}

type SleepStateRepo struct {
	session Session
}

func sleepStateKey(gatewayID string) RecordKey {
	return RecordKey{Aggregate: "sleep-state", Key: gatewayID}
}

// ResumePreparation serializes a failed-freeze resume with stop, retirement
// and pod replacement. A supervisor call cannot be retried by the transaction.
// Leave the sleep row writable for incoming posts during the bounded RPC.
func (s *Store) ResumePreparation(ctx context.Context, gatewayID string, epoch int64, reason string, resume func(*GatewayRoot, *GatewaySleepState, int64) error) error {
	return s.ResumePreparationAt(ctx, gatewayID, epoch, reason, "", resume)
}

// ResumePreparationAt restores the confirmed origin when a paused
// promoted Pod resumes before its original wake could publish it.
func (s *Store) ResumePreparationAt(ctx context.Context, gatewayID string, epoch int64, reason, origin string, resume func(*GatewayRoot, *GatewaySleepState, int64) error) error {
	return s.withPreparationFence(ctx, gatewayID, epoch, SleepStateSleepingPrep, func(tx *Store, root *GatewayRoot, state *GatewaySleepState, through int64) error {
		// through caps cron catch-up only. Mattermost reconnects first,
		// then scans from ReplayFrom with no upper cutoff. A successful
		// resume covers posts made during this call, including ones that
		// wrote a deadline after the cron sample.
		if err := resume(root, state, through); err != nil {
			return err
		}
		at, err := tx.SleepState.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		return tx.SleepState.abortSleepPrep(ctx, gatewayID, epoch, at, reason, origin)
	})
}

func pausedWarmWriter(root *GatewayRoot, name, uid string) bool {
	return root.DesiredStatus == "paused" && root.RetirementClaim == nil && root.RuntimeRestartFence == nil &&
		name != "" && uid != "" && root.EphemeralWriter["podName"] == name && root.EphemeralWriter["podUid"] == uid
}

// GuardWarmFreeze serializes a warm slot's retirement with resume, owner
// changes and lease takeover. No database locks are held while uploading.
func (s *Store) GuardWarmFreeze(ctx context.Context, gatewayID string, epoch int64, podName, podUID, desired string, stop func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return s.withPreparationFence(ctx, gatewayID, epoch, SleepStateSleepingPrep, func(_ *Store, root *GatewayRoot, state *GatewaySleepState, now int64) error {
		if (desired != "running" && desired != "paused") || root.DesiredStatus != desired ||
			root.RetirementClaim != nil || root.RuntimeRestartFence != nil ||
			podName == "" || podUID == "" || root.EphemeralWriter["podName"] != podName || root.EphemeralWriter["podUid"] != podUID ||
			state.SleepDriver != SleepDriverWarmPoolGCS || state.TransitionDeadlineAt == nil || *state.TransitionDeadlineAt <= now {
			return errors.New("warm preparation or writer changed")
		}
		if stop == nil {
			return nil
		}
		return stop(ctx)
	})
}

// DeploymentPreparation is encoded in transition_owner, like cleanup-scale-down.
// The lease and workload IDs are published atomically with the preparation epoch.
type DeploymentPreparation struct {
	Leader, OwnerUID, DeploymentUID, PodUID string
	Release                                 int64
}

func (p DeploymentPreparation) Identity() string {
	if p.DeploymentUID == "" {
		return p.Leader
	}
	b, _ := json.Marshal(p)
	return "deployment-prep:" + string(b)
}

func PreparedDeployment(owner *string) (DeploymentPreparation, bool) {
	var p DeploymentPreparation
	if owner == nil {
		return p, false
	}
	raw, ok := strings.CutPrefix(*owner, "deployment-prep:")
	if !ok || json.Unmarshal([]byte(raw), &p) != nil {
		return p, false
	}
	return p, p.DeploymentUID != "" && p.PodUID != "" && p.OwnerUID != "" && p.Leader != ""
}

func (p DeploymentPreparation) Owns(root *GatewayRoot) bool {
	return root.GatewayClass == "isolated" && root.SizingTier != nil && *root.SizingTier == "s" &&
		root.DesiredStatus == "running" && root.RetirementClaim == nil && root.RuntimeRestartFence == nil &&
		root.EphemeralWriter == nil && root.OwnerUID != nil && *root.OwnerUID == p.OwnerUID
}

// GuardDeploymentFreeze covers the first sleep after migration from Shared.
// The controller must separately verify the Deployment and Pod UIDs in stop.
// Never use this path for a claimed slot, even if its binding is incomplete.
func (s *Store) GuardDeploymentFreeze(ctx context.Context, gatewayID string, epoch int64, identity string, stop func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return s.withPreparationFence(ctx, gatewayID, epoch, SleepStateSleepingPrep, func(_ *Store, root *GatewayRoot, state *GatewaySleepState, now int64) error {
		pin, ok := PreparedDeployment(state.TransitionOwner)
		if !ok || *state.TransitionOwner != identity || !pin.Owns(root) ||
			root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease || int64(root.DesiredRelease) != pin.Release ||
			state.SleepDriver != SleepDriverWarmPoolGCS || state.TransitionDeadlineAt == nil || *state.TransitionDeadlineAt <= now || stop == nil {
			return errors.New("deployment preparation or ownership changed")
		}
		return stop(ctx)
	})
}

func (s *Store) withPreparationFence(ctx context.Context, gatewayID string, epoch int64, expectedState string, apply func(*Store, *GatewayRoot, *GatewaySleepState, int64) error) error {
	return s.Transaction(ctx, TransactionOptions{Label: "sleep.resume-preparation", readCommitted: true, MaxAttempts: 1, IdleInTxSessionTimeout: "40s"}, func(tx *Store) error {
		// A webhook insert takes KEY SHARE on the gateway. Only serialize
		// changes to the root itself. The final epoch CAS fences the sleep row.
		rows, err := SelectRecords(ctx, tx.Gateways.session, "sleepState.lockIntent", "SELECT * FROM $schema.gateways WHERE gateway_id=$1 FOR NO KEY UPDATE", gatewayID)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return &MissingRecordError{Record: sleepStateKey(gatewayID)}
		}
		root := decodeGatewayRootRow(rows[0])
		// Match the transition trigger, including on old controllers. Acquire
		// before reading so a prior takeover is visible under READ COMMITTED.
		var acquired bool
		if err := tx.SleepState.session.QueryRow(ctx, "sleepState.lockPreparation",
			`SELECT pg_try_advisory_xact_lock(hashtextextended('$schema.gateway_sleep_state'::regclass::oid::text || ':' || $1::text, 0))`, gatewayID).Scan(&acquired); err != nil {
			return err
		}
		if !acquired {
			return fmt.Errorf("sleep preparation is changing")
		}
		state, err := tx.SleepState.Get(ctx, gatewayID)
		if err != nil {
			return err
		}
		if state == nil || state.SleepEpoch != epoch || state.SleepState != expectedState {
			return &FenceMismatchError{Record: sleepStateKey(gatewayID), Fence: "sleepTransition", Expected: fmt.Sprintf("%s/%d", expectedState, epoch), Actual: "changed"}
		}
		through, err := tx.SleepState.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		return apply(tx, root, state, through)
	})
}

// DatabaseTime samples the same clock as replay boundaries and wake receipts.
func (r *SleepStateRepo) DatabaseTime(ctx context.Context) (int64, error) {
	var now int64
	err := r.session.QueryRow(ctx, "sleepState.databaseTime", `SELECT floor(extract(epoch FROM statement_timestamp())*1000)::bigint`).Scan(&now)
	return now, err
}

func (r *SleepStateRepo) Get(ctx context.Context, gatewayID string) (*GatewaySleepState, error) {
	rows, err := SelectRecords(ctx, r.session, "sleepState.get", "SELECT * FROM $schema.gateway_sleep_state WHERE gateway_id = $1::text", gatewayID)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return DecodeGatewaySleepStateRow(rows[0])
}

func (r *SleepStateRepo) List(ctx context.Context) ([]GatewaySleepState, error) {
	return decodeSleepStateRows(SelectRecords(ctx, r.session, "sleepState.list", "SELECT * FROM $schema.gateway_sleep_state ORDER BY gateway_id"))
}

// EnsureAwake idempotently creates a gateway_sleep_state row in the awake state.
// If the row already exists and is awake, it refreshes the driver (when non-empty)
// and active_endpoint_origin (when non-empty). If the row exists in a non-awake
// state, it is left untouched and returned as-is.
func (r *SleepStateRepo) EnsureAwake(ctx context.Context, gatewayID, driver, origin string, nowMs int64) (*GatewaySleepState, error) {
	if strings.TrimSpace(gatewayID) == "" {
		return nil, &MalformedRecordError{Record: sleepStateKey(gatewayID), Detail: "gatewayId is required"}
	}
	driverProvided := strings.TrimSpace(driver) != ""
	if !driverProvided {
		driver = SleepDriverNoop
	}
	key := sleepStateKey(gatewayID)

	var result *GatewaySleepState
	err := r.session.Atomically(ctx, "sleepState.ensureAwake", func(fenced Session) error {
		if fenced.ReadOnly() {
			return &UnsupportedOperationError{Backend: "postgresql", Operation: "sleepState.ensureAwake", Reason: "write-in-read-only-transaction"}
		}
		rowsRaw, err := fenced.QueryRaw(
			ctx,
			`INSERT INTO $schema.gateway_sleep_state (
			   gateway_id, sleep_state, sleep_driver, sleep_epoch, wake_mode,
			   last_activity_at, last_state_change_at, active_endpoint_origin
			 ) VALUES ($1::text, 'awake', $2::text, 0, 'snapshot', $3::bigint, $3::bigint, NULLIF($4::text, ''))
			 ON CONFLICT (gateway_id) DO UPDATE
			   SET sleep_driver = CASE WHEN $5::boolean THEN EXCLUDED.sleep_driver ELSE gateway_sleep_state.sleep_driver END,
			       active_endpoint_origin = COALESCE(EXCLUDED.active_endpoint_origin, gateway_sleep_state.active_endpoint_origin)
			   WHERE gateway_sleep_state.sleep_state = 'awake'
			 RETURNING *`,
			gatewayID, driver, nowMs, origin, driverProvided,
		)
		if err != nil {
			return TranslateWriteError(err, key)
		}
		rows, err := scanRows(rowsRaw)
		if err != nil {
			return TranslateWriteError(err, key)
		}
		if len(rows) == 0 {
			existingRaw, err := fenced.QueryRaw(ctx, "SELECT * FROM $schema.gateway_sleep_state WHERE gateway_id = $1::text", gatewayID)
			if err != nil {
				return err
			}
			rows, err = scanRows(existingRaw)
			if err != nil {
				return err
			}
			if len(rows) == 0 {
				return &MissingRecordError{Record: key}
			}
		}
		rec, err := DecodeGatewaySleepStateRow(rows[0])
		if err != nil {
			return err
		}
		result = rec
		return nil
	})
	return result, err
}

// BeginSleepPrep atomically transitions awake -> sleeping_prep, increments
// sleep_epoch, records the transition owner and deadline, and returns the new
// fencing epoch.
func (r *SleepStateRepo) BeginSleepPrep(ctx context.Context, gatewayID, owner string, nowMs, deadlineMs int64) (int64, error) {
	key := sleepStateKey(gatewayID)
	if strings.TrimSpace(gatewayID) == "" {
		return 0, &MalformedRecordError{Record: key, Detail: "gatewayId is required"}
	}
	if strings.TrimSpace(owner) == "" {
		return 0, &MalformedRecordError{Record: key, Detail: "transition owner is required"}
	}
	if deadlineMs < nowMs {
		return 0, &MalformedRecordError{Record: key, Detail: "transition deadline must not precede nowMs"}
	}

	var newEpoch int64
	err := r.session.Atomically(ctx, "sleepState.beginSleepPrep", func(fenced Session) error {
		if fenced.ReadOnly() {
			return &UnsupportedOperationError{Backend: "postgresql", Operation: "sleepState.beginSleepPrep", Reason: "write-in-read-only-transaction"}
		}
		rowsRaw, err := fenced.QueryRaw(
			ctx,
			`UPDATE $schema.gateway_sleep_state
			 SET sleep_state = 'sleeping_prep',
			     snapshot_release = CASE WHEN sleep_driver='warm-pool-gcs' THEN
			         (SELECT COALESCE(CASE WHEN ephemeral_writer->>'warmRelease' ~ '^[1-9][0-9]{0,17}$'
			                         THEN (ephemeral_writer->>'warmRelease')::bigint END,
			                     live_release, desired_release) FROM $schema.gateways WHERE gateway_id=$1)
			         ELSE snapshot_release END,
			     next_scheduled_wake_at = NULL,
			     sleep_epoch = sleep_epoch + 1,
			     last_state_change_at = $3::bigint,
			     transition_owner = $2::text,
			     transition_started_at = $3::bigint,
			     transition_deadline_at = $4::bigint,
			     last_sleep_error = NULL
			 WHERE gateway_id = $1::text
			   AND sleep_state = 'awake'
			 RETURNING sleep_epoch`,
			gatewayID, owner, nowMs, deadlineMs,
		)
		if err != nil {
			return TranslateWriteError(err, key)
		}
		rows, err := scanRows(rowsRaw)
		if err != nil {
			return TranslateWriteError(err, key)
		}
		if len(rows) > 0 {
			epoch, ok := rowInt64(rows[0], "sleep_epoch")
			if !ok {
				return &MalformedRecordError{Record: key, Detail: "missing returned sleep_epoch"}
			}
			newEpoch = epoch
			return nil
		}
		return failSleepStateFence(ctx, fenced, key, SleepStateAwake, nil)
	})
	return newEpoch, err
}

// CommitSleeping atomically transitions sleeping_prep -> sleeping fenced by
// expectedEpoch, persisting snapshot metadata, scheduled wake cursor, and
// Mattermost high-water marks while clearing transition lease fields.
func (r *SleepStateRepo) CommitSleeping(
	ctx context.Context,
	gatewayID string,
	expectedEpoch int64,
	snapRef string,
	payloadHash string,
	release int64,
	nextWakeAt *int64,
	lastSeenPosts map[string]string,
	nowMs int64,
) error {
	key := sleepStateKey(gatewayID)
	if strings.TrimSpace(gatewayID) == "" {
		return &MalformedRecordError{Record: key, Detail: "gatewayId is required"}
	}
	if expectedEpoch < 0 {
		return &MalformedRecordError{Record: key, Detail: "expectedEpoch must be non-negative"}
	}
	if lastSeenPosts == nil {
		lastSeenPosts = map[string]string{}
	}
	postsJSON, err := json.Marshal(lastSeenPosts)
	if err != nil {
		return &MalformedRecordError{Record: key, Detail: fmt.Sprintf("marshal lastSeenPosts: %v", err)}
	}

	return r.session.Atomically(ctx, "sleepState.commitSleeping", func(fenced Session) error {
		tag, err := fenced.Exec(
			ctx, "sleepState.commitSleeping", key,
			`UPDATE $schema.gateway_sleep_state
			 SET sleep_state = 'sleeping',
			     snapshot_ref = NULLIF($3::text, ''),
			     snapshot_payload_hash = NULLIF($4::text, ''),
			     snapshot_release = CASE WHEN $5::bigint < 0 THEN NULL
                      WHEN sleep_driver='warm-pool-gcs' THEN COALESCE(snapshot_release,$5::bigint)
                      ELSE $5::bigint END,
			     wake_mode = CASE WHEN NULLIF($3::text, '') IS NULL THEN 'cold_boot' ELSE 'snapshot' END,
			     last_state_change_at = $6::bigint,
			     next_scheduled_wake_at = LEAST(next_scheduled_wake_at, $7::bigint),
			     last_seen_posts_json = $8::jsonb,
			     active_endpoint_origin = NULL,
			     transition_owner = NULL,
			     transition_started_at = NULL,
			     transition_deadline_at = NULL,
			     last_sleep_error = NULL
			 WHERE gateway_id = $1::text
			   AND sleep_state = 'sleeping_prep'
			   AND sleep_epoch = $2::bigint
			 RETURNING revision`,
			gatewayID, expectedEpoch, snapRef, payloadHash, release, nowMs, nextWakeAt, string(postsJSON),
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			return nil
		}
		return failSleepStateFence(ctx, fenced, key, SleepStateSleepingPrep, &expectedEpoch)
	})
}

// AbortSleepPrep atomically reverts sleeping_prep -> awake fenced by
// expectedEpoch, clearing transition lease fields and recording reason in
// last_sleep_error.
func (r *SleepStateRepo) AbortSleepPrep(ctx context.Context, gatewayID string, expectedEpoch, nowMs int64, reason string) error {
	return r.abortSleepPrep(ctx, gatewayID, expectedEpoch, nowMs, reason, "")
}

func (r *SleepStateRepo) abortSleepPrep(ctx context.Context, gatewayID string, expectedEpoch, nowMs int64, reason, origin string) error {
	key := sleepStateKey(gatewayID)
	if strings.TrimSpace(gatewayID) == "" {
		return &MalformedRecordError{Record: key, Detail: "gatewayId is required"}
	}
	if expectedEpoch < 0 {
		return &MalformedRecordError{Record: key, Detail: "expectedEpoch must be non-negative"}
	}

	return r.session.Atomically(ctx, "sleepState.abortSleepPrep", func(fenced Session) error {
		tag, err := fenced.Exec(
			ctx, "sleepState.abortSleepPrep", key,
			`UPDATE $schema.gateway_sleep_state
			 SET sleep_state = 'awake',
			     replay_from_ms = NULL,
			     active_endpoint_origin = COALESCE(NULLIF($5::text,''), active_endpoint_origin),
			     snapshot_release = CASE WHEN sleep_driver='warm-pool-gcs' THEN NULL ELSE snapshot_release END,
			     snapshot_ref = CASE WHEN sleep_driver='warm-pool-gcs' THEN NULL ELSE snapshot_ref END,
			     snapshot_payload_hash = CASE WHEN sleep_driver='warm-pool-gcs' THEN NULL ELSE snapshot_payload_hash END,
			     next_scheduled_wake_at = NULL,
			     last_state_change_at = $3::bigint,
			     transition_owner = NULL,
			     transition_started_at = NULL,
			     transition_deadline_at = NULL,
			     last_sleep_error = NULLIF($4::text, '')
			 WHERE gateway_id = $1::text
			   AND sleep_state = 'sleeping_prep'
			   AND sleep_epoch = $2::bigint
			 RETURNING revision`,
			gatewayID, expectedEpoch, nowMs, reason, origin,
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			return nil
		}
		return failSleepStateFence(ctx, fenced, key, SleepStateSleepingPrep, &expectedEpoch)
	})
}

// Only a wake still in the restoring phase can be discarded. Older
// controllers left no evidence of whether PostWake reached the writer.
const (
	WarmRestoring  = "warm:restoring"
	WarmResuming   = "warm:resuming"
	WarmDiscarding = "warm:discarding"
)

// RelinkWarmHome repairs only the legacy cold-upgrade invalidation of
// this exact sleep cycle. A concurrent wake or retirement wins the fence.
func (r *SleepStateRepo) RelinkWarmHome(ctx context.Context, row GatewaySleepState, ref string) error {
	key := sleepStateKey(row.GatewayID)
	if row.SleepEpoch < 1 || strings.TrimSpace(ref) == "" {
		return &MalformedRecordError{Record: key, Detail: "invalid warm home recovery"}
	}
	tag, err := r.session.Exec(ctx, "sleepState.relinkWarmHome", key,
		`UPDATE $schema.gateway_sleep_state SET snapshot_ref=$3
         WHERE gateway_id=$1 AND sleep_epoch=$2 AND revision::text=$4
           AND sleep_state='sleeping' AND sleep_driver='warm-pool-gcs'
           AND wake_mode='cold_upgrade' AND snapshot_ref IS NULL
           AND EXISTS(SELECT 1 FROM $schema.gateways WHERE gateway_id=$1 AND desired_status='running' AND retirement_claim IS NULL FOR NO KEY UPDATE)
         RETURNING revision`, row.GatewayID, row.SleepEpoch, ref, row.Revision)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return &FenceMismatchError{Record: key, Fence: "sleepRevision", Expected: row.Revision, Actual: "changed"}
	}
	return nil
}

// MarkWarmPostWake must commit before the first supervisor call. A
// concurrent takeover either wins the epoch or sees this marker.
func (r *SleepStateRepo) MarkWarmPostWake(ctx context.Context, id string, epoch int64) error {
	key := sleepStateKey(id)
	return r.session.Atomically(ctx, "sleepState.markWarmPostWake", func(fenced Session) error {
		tag, err := fenced.Exec(ctx, "sleepState.markWarmPostWake", key,
			`UPDATE $schema.gateway_sleep_state SET transition_owner=$3
             WHERE gateway_id=$1 AND sleep_epoch=$2 AND sleep_state='waking'
               AND sleep_driver='warm-pool-gcs' AND transition_owner=$4 RETURNING revision`, id, epoch, WarmResuming, WarmRestoring)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return failSleepStateFence(ctx, fenced, key, SleepStateWaking, &epoch)
		}
		return nil
	})
}

// CommitWarmAwake holds the writer binding stable between verification
// and publishing the origin. A pre-bind may have changed during PostWake.
func (s *Store) CommitWarmAwake(ctx context.Context, id string, epoch int64, name, uid, origin string) error {
	return s.withPreparationFence(ctx, id, epoch, SleepStateWaking, func(tx *Store, root *GatewayRoot, live *GatewaySleepState, now int64) error {
		if live.SleepDriver != SleepDriverWarmPoolGCS || root.DesiredStatus != "running" || root.RetirementClaim != nil || root.RuntimeRestartFence != nil ||
			name == "" || uid == "" || origin == "" || root.EphemeralWriter["podName"] != name || root.EphemeralWriter["podUid"] != uid {
			return &FenceMismatchError{Record: sleepStateKey(id), Fence: "warmWriter", Expected: uid, Actual: "changed"}
		}
		return tx.SleepState.CommitAwake(ctx, id, epoch, origin, now)
	})
}

// GuardWarmDiscard serializes deletion of a never-resumed writer with
// intent changes. The caller has already claimed a new epoch and checked
// storage. Hold both rows only during the UID/version-bound Pod DELETE.
func (s *Store) GuardWarmDiscard(ctx context.Context, id string, epoch int64, name, uid, ref string, remove func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return s.withPreparationFence(ctx, id, epoch, SleepStateWaking, func(tx *Store, root *GatewayRoot, _ *GatewaySleepState, _ int64) error {
		if root.DesiredStatus != "running" || root.RetirementClaim != nil || root.RuntimeRestartFence != nil ||
			root.EphemeralWriter["podName"] != name || root.EphemeralWriter["podUid"] != uid || name == "" || uid == "" || ref == "" {
			return &FenceMismatchError{Record: sleepStateKey(id), Fence: "warmWriter", Expected: uid, Actual: "changed"}
		}
		rows, err := SelectRecords(ctx, tx.SleepState.session, "sleepState.lockDiscard",
			`SELECT gateway_id FROM $schema.gateway_sleep_state
             WHERE gateway_id=$1 AND sleep_epoch=$2 AND sleep_state='waking'
               AND sleep_driver='warm-pool-gcs' AND transition_owner=$3 AND snapshot_ref=$4
               AND transition_deadline_at > floor(extract(epoch from clock_timestamp())*1000)::bigint
             FOR UPDATE`, id, epoch, WarmDiscarding, ref)
		if err != nil {
			return err
		}
		if len(rows) != 1 {
			return &FenceMismatchError{Record: sleepStateKey(id), Fence: "warmDiscard", Expected: epoch, Actual: "changed"}
		}
		return remove(ctx)
	})
}

// RecoverWarmPreparation either claims a fresh supervisor epoch for a live
// writer or records a missing archive and backs off before checking again.
// Neither case may expose an empty home as awake or ready to restore.
func (s *Store) RecoverWarmPreparation(ctx context.Context, row GatewaySleepState, nowMs, deadlineMs int64, podName, podUID string) error {
	missing := podName == "" && podUID == ""
	key := sleepStateKey(row.GatewayID)
	if (row.SleepState != SleepStateSleepingPrep && (missing || row.SleepState != SleepStateWaking)) || row.TransitionDeadlineAt == nil || deadlineMs <= nowMs || row.SleepEpoch < 1 || row.GatewayID == "" {
		return &MalformedRecordError{Record: key, Detail: "invalid warm preparation lease"}
	}
	// Every new PUT gets a unique object key. A late previous upload
	// cannot replace this attempt, even after the writer is removed.
	next := row.SleepEpoch + 1
	reason := "retrying paused warm preparation"
	if missing {
		next = row.SleepEpoch
		reason = fmt.Sprintf("warm home missing after pod exit: restore homes/%s/sleep-e%d.tar.zst to resume recovery", row.GatewayID, row.SleepEpoch)
	}
	return s.withPreparationFence(ctx, row.GatewayID, row.SleepEpoch, row.SleepState, func(tx *Store, root *GatewayRoot, live *GatewaySleepState, _ int64) error {
		if !missing && !pausedWarmWriter(root, podName, podUID) {
			return &FenceMismatchError{Record: key, Fence: "pausedWriter", Expected: podUID, Actual: "changed"}
		}
		release := root.DesiredRelease
		if root.LiveRelease != nil {
			release = *root.LiveRelease
		}
		if n, ok := rowInt(root.EphemeralWriter, "warmRelease"); ok && n > 0 {
			release = n
		}
		fenced := tx.SleepState.session
		tag, err := fenced.Exec(ctx, "sleepState.recoverWarmPreparation", key,
			`UPDATE $schema.gateway_sleep_state
			 SET sleep_state='sleeping_prep', sleep_epoch=$3, transition_owner='reaper:warm-prep',
			     snapshot_release=CASE WHEN sleep_state='waking' THEN $4::bigint ELSE snapshot_release END,
			     transition_started_at=$5, transition_deadline_at=$6, last_sleep_error=$7
			 WHERE gateway_id=$1 AND sleep_epoch=$2 AND sleep_state=$9
			   AND sleep_driver='warm-pool-gcs' AND transition_deadline_at=$8
			   AND transition_deadline_at <= $5
			 RETURNING revision`, row.GatewayID, row.SleepEpoch, next, release, nowMs, deadlineMs, reason, *row.TransitionDeadlineAt, row.SleepState)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return failSleepStateFence(ctx, fenced, key, row.SleepState, &row.SleepEpoch)
		}
		return nil
	})
}

// CommitRecoveredWarmHome samples intent after storage verification.
// Hold the same gateway lock through scheduling so a restart cannot be
// lost between reading the gateway and publishing the recovered home.
func (s *Store) CommitRecoveredWarmHome(ctx context.Context, row GatewaySleepState, ref string) error {
	return s.withPreparationFence(ctx, row.GatewayID, row.SleepEpoch, SleepStateSleepingPrep, func(tx *Store, root *GatewayRoot, live *GatewaySleepState, now int64) error {
		if live.SleepDriver != SleepDriverWarmPoolGCS || strings.TrimSpace(ref) == "" {
			return errors.New("invalid recovered warm home")
		}
		release := int64(root.DesiredRelease)
		if live.SnapshotRelease != nil && *live.SnapshotRelease > 0 {
			release = *live.SnapshotRelease
		} else if root.LiveRelease != nil {
			release = int64(*root.LiveRelease)
		}
		var due *int64
		if root.DesiredStatus == "running" && root.RetirementClaim == nil {
			due = new(int64(1))
		}
		return tx.SleepState.CommitSleeping(ctx, row.GatewayID, row.SleepEpoch, ref, "", release, due, live.LastSeenPosts, now)
	})
}

// ClaimExpiredSleepPrep atomically fences an expired sleeping_prep row by
// transitioning sleeping_prep -> waking with sleep_epoch = sleep_epoch + 1 and
// wake_mode = 'cold_boot'. Any racing CommitSleeping on expectedEpoch fails
// with FenceMismatchError, and the row stays out of 'awake' until the caller
// restores the Deployment and commits awake (or aborts wake).
func (r *SleepStateRepo) ClaimExpiredSleepPrep(ctx context.Context, gatewayID string, expectedEpoch int64, owner string, nowMs, deadlineMs int64) (int64, error) {
	key := sleepStateKey(gatewayID)
	if strings.TrimSpace(gatewayID) == "" {
		return 0, &MalformedRecordError{Record: key, Detail: "gatewayId is required"}
	}
	if expectedEpoch < 0 {
		return 0, &MalformedRecordError{Record: key, Detail: "expectedEpoch must be non-negative"}
	}
	if strings.TrimSpace(owner) == "" {
		return 0, &MalformedRecordError{Record: key, Detail: "transition owner is required"}
	}
	if deadlineMs < nowMs {
		return 0, &MalformedRecordError{Record: key, Detail: "transition deadline must not precede nowMs"}
	}

	var newEpoch int64
	err := r.session.Atomically(ctx, "sleepState.claimExpiredSleepPrep", func(fenced Session) error {
		if fenced.ReadOnly() {
			return &UnsupportedOperationError{Backend: "postgresql", Operation: "sleepState.claimExpiredSleepPrep", Reason: "write-in-read-only-transaction"}
		}
		rowsRaw, err := fenced.QueryRaw(
			ctx,
			`UPDATE $schema.gateway_sleep_state
			 SET sleep_state = 'waking',
			     sleep_epoch = sleep_epoch + 1,
			     wake_mode = 'cold_boot',
			     last_state_change_at = $4::bigint,
			     transition_owner = $3::text,
			     transition_started_at = $4::bigint,
			     transition_deadline_at = $5::bigint,
			     last_sleep_error = 'reaped: sleep_prep transition deadline expired'
			 WHERE gateway_id = $1::text
			   AND sleep_state = 'sleeping_prep'
			   AND sleep_epoch = $2::bigint
			 RETURNING sleep_epoch`,
			gatewayID, expectedEpoch, owner, nowMs, deadlineMs,
		)
		if err != nil {
			return TranslateWriteError(err, key)
		}
		rows, err := scanRows(rowsRaw)
		if err != nil {
			return TranslateWriteError(err, key)
		}
		if len(rows) > 0 {
			epoch, ok := rowInt64(rows[0], "sleep_epoch")
			if !ok {
				return &MalformedRecordError{Record: key, Detail: "missing returned sleep_epoch"}
			}
			newEpoch = epoch
			return nil
		}
		return failSleepStateFence(ctx, fenced, key, SleepStateSleepingPrep, &expectedEpoch)
	})
	return newEpoch, err
}

// ClaimExpiredWaking atomically fences an expired waking row by incrementing
// sleep_epoch and installing a fresh transition lease while remaining in
// waking. Any concurrent CommitAwake, AbortWake, or competing reaper claim on
// expectedEpoch fails with FenceMismatchError, ensuring only the sole winner
// performs destructive reconciliation (such as scaling a Deployment to 0).
func (r *SleepStateRepo) ClaimExpiredWaking(ctx context.Context, gatewayID string, expectedEpoch int64, owner string, nowMs, deadlineMs int64) (int64, error) {
	key := sleepStateKey(gatewayID)
	if strings.TrimSpace(gatewayID) == "" {
		return 0, &MalformedRecordError{Record: key, Detail: "gatewayId is required"}
	}
	if expectedEpoch < 0 {
		return 0, &MalformedRecordError{Record: key, Detail: "expectedEpoch must be non-negative"}
	}
	if strings.TrimSpace(owner) == "" {
		return 0, &MalformedRecordError{Record: key, Detail: "transition owner is required"}
	}
	if deadlineMs < nowMs {
		return 0, &MalformedRecordError{Record: key, Detail: "transition deadline must not precede nowMs"}
	}

	var newEpoch int64
	err := r.session.Atomically(ctx, "sleepState.claimExpiredWaking", func(fenced Session) error {
		if fenced.ReadOnly() {
			return &UnsupportedOperationError{Backend: "postgresql", Operation: "sleepState.claimExpiredWaking", Reason: "write-in-read-only-transaction"}
		}
		rowsRaw, err := fenced.QueryRaw(
			ctx,
			`UPDATE $schema.gateway_sleep_state
			 SET sleep_epoch = sleep_epoch + 1,
			     transition_owner = $3::text,
			     transition_started_at = $4::bigint,
			     transition_deadline_at = $5::bigint,
			     last_sleep_error = 'reaped: waking transition deadline expired'
			 WHERE gateway_id = $1::text
			   AND sleep_state = 'waking'
			   AND sleep_epoch = $2::bigint
			   AND transition_deadline_at IS NOT NULL
			   AND transition_deadline_at <= $4::bigint
               AND ($3::text NOT IN ($6,$7) OR (sleep_driver='warm-pool-gcs' AND transition_owner IN ($6,$7)))
			 RETURNING sleep_epoch`,
			gatewayID, expectedEpoch, owner, nowMs, deadlineMs, WarmDiscarding, WarmRestoring,
		)
		if err != nil {
			return TranslateWriteError(err, key)
		}
		rows, err := scanRows(rowsRaw)
		if err != nil {
			return TranslateWriteError(err, key)
		}
		if len(rows) > 0 {
			epoch, ok := rowInt64(rows[0], "sleep_epoch")
			if !ok {
				return &MalformedRecordError{Record: key, Detail: "missing returned sleep_epoch"}
			}
			newEpoch = epoch
			return nil
		}
		return failSleepStateFence(ctx, fenced, key, SleepStateWaking, &expectedEpoch)
	})
	return newEpoch, err
}

// ClaimOwnedCleanup atomically transitions an active waking row currently owned
// by expectedOwner at expectedEpoch into cleanup ownership (cleanupOwner),
// incrementing sleep_epoch and refreshing the transition deadline without
// requiring the current lease to have expired. Used for inline rollback or
// stopped-gateway cleanup by the active owner.
func (r *SleepStateRepo) ClaimOwnedCleanup(ctx context.Context, gatewayID string, expectedEpoch int64, expectedOwner, cleanupOwner string, nowMs, deadlineMs int64) (int64, error) {
	key := sleepStateKey(gatewayID)
	if strings.TrimSpace(gatewayID) == "" {
		return 0, &MalformedRecordError{Record: key, Detail: "gatewayId is required"}
	}
	if expectedEpoch < 0 {
		return 0, &MalformedRecordError{Record: key, Detail: "expectedEpoch must be non-negative"}
	}
	if strings.TrimSpace(expectedOwner) == "" {
		return 0, &MalformedRecordError{Record: key, Detail: "expectedOwner is required"}
	}
	if IsCleanupScaleDownOwner(expectedOwner) {
		return 0, &MalformedRecordError{Record: key, Detail: fmt.Sprintf("expectedOwner %q must not already carry cleanup scale-down prefix", expectedOwner)}
	}
	if !IsCleanupScaleDownOwner(cleanupOwner) {
		return 0, &MalformedRecordError{Record: key, Detail: fmt.Sprintf("cleanupOwner %q must carry cleanup scale-down prefix", cleanupOwner)}
	}
	if deadlineMs < nowMs {
		return 0, &MalformedRecordError{Record: key, Detail: "transition deadline must not precede nowMs"}
	}

	var newEpoch int64
	err := r.session.Atomically(ctx, "sleepState.claimOwnedCleanup", func(fenced Session) error {
		if fenced.ReadOnly() {
			return &UnsupportedOperationError{Backend: "postgresql", Operation: "sleepState.claimOwnedCleanup", Reason: "write-in-read-only-transaction"}
		}
		rowsRaw, err := fenced.QueryRaw(
			ctx,
			`UPDATE $schema.gateway_sleep_state
			 SET sleep_epoch = sleep_epoch + 1,
			     transition_owner = $4::text,
			     transition_started_at = $5::bigint,
			     transition_deadline_at = $6::bigint,
			     last_sleep_error = 'reconciling owned waking cleanup'
			 WHERE gateway_id = $1::text
			   AND sleep_state = 'waking'
			   AND sleep_epoch = $2::bigint
			   AND transition_owner = $3::text
			   AND transition_owner <> $7::text
			   AND transition_owner NOT LIKE ($7::text || ':%')
			 RETURNING sleep_epoch`,
			gatewayID, expectedEpoch, expectedOwner, cleanupOwner, nowMs, deadlineMs, TransitionOwnerCleanupScaleDown,
		)
		if err != nil {
			return TranslateWriteError(err, key)
		}
		rows, err := scanRows(rowsRaw)
		if err != nil {
			return TranslateWriteError(err, key)
		}
		if len(rows) > 0 {
			epoch, ok := rowInt64(rows[0], "sleep_epoch")
			if !ok {
				return &MalformedRecordError{Record: key, Detail: "missing returned sleep_epoch"}
			}
			newEpoch = epoch
			return nil
		}
		return failSleepStateFence(ctx, fenced, key, SleepStateWaking, &expectedEpoch)
	})
	return newEpoch, err
}

// ClaimRecoveryWake atomically transitions an awake or waking gateway into
// waking at sleep_epoch = sleep_epoch + 1 (wake_mode = 'cold_boot') fenced by
// expectedState and expectedEpoch. Used by stale-Freeze compensation to take
// exclusive fenced ownership before restoring a Deployment, preventing a
// compensating restore after a concurrent transition to sleeping, supplying a
// live monotonic epoch to PostWake, and persisting the replacement pod origin
// via CommitAwake.
func (r *SleepStateRepo) ClaimRecoveryWake(ctx context.Context, gatewayID, expectedState string, expectedEpoch int64, owner string, nowMs, deadlineMs int64) (int64, error) {
	key := sleepStateKey(gatewayID)
	if strings.TrimSpace(gatewayID) == "" {
		return 0, &MalformedRecordError{Record: key, Detail: "gatewayId is required"}
	}
	if expectedState != SleepStateAwake && expectedState != SleepStateWaking {
		return 0, &MalformedRecordError{Record: key, Detail: fmt.Sprintf("invalid expectedState %q (must be awake or waking)", expectedState)}
	}
	if expectedEpoch < 0 {
		return 0, &MalformedRecordError{Record: key, Detail: "expectedEpoch must be non-negative"}
	}
	if strings.TrimSpace(owner) == "" {
		return 0, &MalformedRecordError{Record: key, Detail: "transition owner is required"}
	}
	if deadlineMs < nowMs {
		return 0, &MalformedRecordError{Record: key, Detail: "transition deadline must not precede nowMs"}
	}

	var newEpoch int64
	err := r.session.Atomically(ctx, "sleepState.claimRecoveryWake", func(fenced Session) error {
		if fenced.ReadOnly() {
			return &UnsupportedOperationError{Backend: "postgresql", Operation: "sleepState.claimRecoveryWake", Reason: "write-in-read-only-transaction"}
		}
		rowsRaw, err := fenced.QueryRaw(
			ctx,
			`UPDATE $schema.gateway_sleep_state
			 SET sleep_state = 'waking',
			     sleep_epoch = sleep_epoch + 1,
			     wake_mode = CASE WHEN wake_mode = 'cold_upgrade' THEN 'cold_upgrade' ELSE 'cold_boot' END,
			     last_state_change_at = $5::bigint,
			     transition_owner = $4::text,
			     transition_started_at = $5::bigint,
			     transition_deadline_at = $6::bigint,
			     last_sleep_error = 'reconciling stale freeze scale-to-zero'
			 WHERE gateway_id = $1::text
			   AND sleep_state = $2::text
			   AND sleep_epoch = $3::bigint
			   AND COALESCE(transition_owner, '') <> $7::text
			   AND COALESCE(transition_owner, '') NOT LIKE ($7::text || ':%')
			 RETURNING sleep_epoch`,
			gatewayID, expectedState, expectedEpoch, owner, nowMs, deadlineMs, TransitionOwnerCleanupScaleDown,
		)
		if err != nil {
			return TranslateWriteError(err, key)
		}
		rows, err := scanRows(rowsRaw)
		if err != nil {
			return TranslateWriteError(err, key)
		}
		if len(rows) > 0 {
			epoch, ok := rowInt64(rows[0], "sleep_epoch")
			if !ok {
				return &MalformedRecordError{Record: key, Detail: "missing returned sleep_epoch"}
			}
			newEpoch = epoch
			return nil
		}
		return failSleepStateFence(ctx, fenced, key, expectedState, &expectedEpoch)
	})
	return newEpoch, err
}

// ClaimSleepingCleanup atomically transitions a sleeping gateway at
// expectedSleepingEpoch into waking with transition_owner set to owner
// (typically TransitionOwnerCleanupScaleDown) while preserving both
// last_state_change_at and the row's existing wake_mode (e.g. cold_upgrade),
// returning the new fencing epoch and the preserved wake_mode.
// Leaving the sleeping state excludes concurrent BeginWake calls while
// ScaleGatewayToZero runs, and carrying the cleanup owner lets expired-waking
// reapers resume scale-to-zero after a crash without ever calling PostWake or
// CommitAwake.
func (r *SleepStateRepo) ClaimSleepingCleanup(ctx context.Context, gatewayID string, expectedSleepingEpoch int64, owner string, nowMs, deadlineMs int64) (int64, string, error) {
	key := sleepStateKey(gatewayID)
	if strings.TrimSpace(gatewayID) == "" {
		return 0, "", &MalformedRecordError{Record: key, Detail: "gatewayId is required"}
	}
	if expectedSleepingEpoch < 0 {
		return 0, "", &MalformedRecordError{Record: key, Detail: "expectedSleepingEpoch must be non-negative"}
	}
	if !IsCleanupScaleDownOwner(owner) {
		return 0, "", &MalformedRecordError{Record: key, Detail: fmt.Sprintf("transition owner %q must carry cleanup scale-down prefix", owner)}
	}
	if deadlineMs < nowMs {
		return 0, "", &MalformedRecordError{Record: key, Detail: "transition deadline must not precede nowMs"}
	}

	var newEpoch int64
	var preservedWakeMode string
	err := r.session.Atomically(ctx, "sleepState.claimSleepingCleanup", func(fenced Session) error {
		if fenced.ReadOnly() {
			return &UnsupportedOperationError{Backend: "postgresql", Operation: "sleepState.claimSleepingCleanup", Reason: "write-in-read-only-transaction"}
		}
		rowsRaw, err := fenced.QueryRaw(
			ctx,
			`UPDATE $schema.gateway_sleep_state
			 SET sleep_state = 'waking',
			     sleep_epoch = sleep_epoch + 1,
			     wake_mode = COALESCE(NULLIF(wake_mode, ''), 'cold_boot'),
			     transition_owner = $3::text,
			     transition_started_at = $4::bigint,
			     transition_deadline_at = $5::bigint,
			     last_sleep_error = 'reconciling stale restore cleanup'
			 WHERE gateway_id = $1::text
			   AND sleep_state = 'sleeping'
			   AND sleep_epoch = $2::bigint
			 RETURNING sleep_epoch, wake_mode`,
			gatewayID, expectedSleepingEpoch, owner, nowMs, deadlineMs,
		)
		if err != nil {
			return TranslateWriteError(err, key)
		}
		rows, err := scanRows(rowsRaw)
		if err != nil {
			return TranslateWriteError(err, key)
		}
		if len(rows) > 0 {
			epoch, ok := rowInt64(rows[0], "sleep_epoch")
			if !ok {
				return &MalformedRecordError{Record: key, Detail: "missing returned sleep_epoch"}
			}
			newEpoch = epoch
			preservedWakeMode, _ = rowString(rows[0], "wake_mode")
			if preservedWakeMode == "" {
				preservedWakeMode = WakeModeColdBoot
			}
			return nil
		}
		return failSleepStateFence(ctx, fenced, key, SleepStateSleeping, &expectedSleepingEpoch)
	})
	return newEpoch, preservedWakeMode, err
}

// BindCleanupOwner atomically binds deploymentUID onto an existing
// cleanup-owned waking row at expectedEpoch for the same cleanup reason (or an
// identical replay) and increments sleep_epoch so any stale reaper holding
// expectedEpoch cannot erase the binding. Rejects changing the cleanup reason
// or overwriting an already-bound different Deployment UID with
// FenceMismatchError.
func (r *SleepStateRepo) BindCleanupOwner(ctx context.Context, gatewayID string, expectedEpoch int64, reason, deploymentUID string) (int64, error) {
	key := sleepStateKey(gatewayID)
	if strings.TrimSpace(gatewayID) == "" {
		return 0, &MalformedRecordError{Record: key, Detail: "gatewayId is required"}
	}
	if expectedEpoch < 0 {
		return 0, &MalformedRecordError{Record: key, Detail: "expectedEpoch must be non-negative"}
	}
	cleanReason := strings.TrimSpace(reason)
	cleanUID := strings.TrimSpace(deploymentUID)
	if cleanReason == "" {
		return 0, &MalformedRecordError{Record: key, Detail: "cleanup reason is required"}
	}
	if strings.Contains(cleanReason, ":") {
		return 0, &MalformedRecordError{Record: key, Detail: fmt.Sprintf("cleanup reason %q must not contain ':'", cleanReason)}
	}
	if cleanUID == "" {
		return 0, &MalformedRecordError{Record: key, Detail: "deploymentUID is required"}
	}
	unboundOwner := FormatCleanupOwner(cleanReason, "")
	boundOwner := FormatCleanupOwner(cleanReason, cleanUID)

	var newEpoch int64
	err := r.session.Atomically(ctx, "sleepState.bindCleanupOwner", func(fenced Session) error {
		if fenced.ReadOnly() {
			return &UnsupportedOperationError{Backend: "postgresql", Operation: "sleepState.bindCleanupOwner", Reason: "write-in-read-only-transaction"}
		}
		rowsRaw, err := fenced.QueryRaw(
			ctx,
			`UPDATE $schema.gateway_sleep_state
			 SET transition_owner = $4::text,
			     sleep_epoch = sleep_epoch + 1
			 WHERE gateway_id = $1::text
			   AND sleep_state = 'waking'
			   AND sleep_epoch = $2::bigint
			   AND (transition_owner = $3::text OR transition_owner = $4::text)
			 RETURNING sleep_epoch`,
			gatewayID, expectedEpoch, unboundOwner, boundOwner,
		)
		if err != nil {
			return TranslateWriteError(err, key)
		}
		rows, err := scanRows(rowsRaw)
		if err != nil {
			return TranslateWriteError(err, key)
		}
		if len(rows) > 0 {
			epoch, ok := rowInt64(rows[0], "sleep_epoch")
			if !ok {
				return &MalformedRecordError{Record: key, Detail: "missing returned sleep_epoch"}
			}
			newEpoch = epoch
			return nil
		}
		return failSleepStateFence(ctx, fenced, key, SleepStateWaking, &expectedEpoch)
	})
	return newEpoch, err
}

// BeginWake atomically transitions sleeping -> waking, increments sleep_epoch,
// records the transition owner and deadline, and returns the new fencing epoch.
func (r *SleepStateRepo) BeginWake(ctx context.Context, gatewayID, owner string, nowMs, deadlineMs int64) (int64, error) {
	return r.beginWake(ctx, gatewayID, owner, nowMs, deadlineMs, 0, nil)
}

// BeginWakeForEvent binds the authorized snapshot and replay window to the
// observed epoch. Untimed requests skip only the event cutoff.
func (r *SleepStateRepo) BeginWakeForEvent(ctx context.Context, gatewayID, owner string, nowMs, deadlineMs, occurredAtMs, expectedEpoch int64) (int64, error) {
	return r.beginWake(ctx, gatewayID, owner, nowMs, deadlineMs, occurredAtMs, &expectedEpoch)
}

func (r *SleepStateRepo) beginWake(ctx context.Context, gatewayID, owner string, nowMs, deadlineMs, occurredAtMs int64, expectedEpoch *int64) (int64, error) {
	key := sleepStateKey(gatewayID)
	if strings.TrimSpace(gatewayID) == "" {
		return 0, &MalformedRecordError{Record: key, Detail: "gatewayId is required"}
	}
	if strings.TrimSpace(owner) == "" {
		return 0, &MalformedRecordError{Record: key, Detail: "transition owner is required"}
	}
	if deadlineMs < nowMs {
		return 0, &MalformedRecordError{Record: key, Detail: "transition deadline must not precede nowMs"}
	}

	var newEpoch int64
	err := r.session.Atomically(ctx, "sleepState.beginWake", func(fenced Session) error {
		if fenced.ReadOnly() {
			return &UnsupportedOperationError{Backend: "postgresql", Operation: "sleepState.beginWake", Reason: "write-in-read-only-transaction"}
		}
		rowsRaw, err := fenced.QueryRaw(
			ctx,
			`UPDATE $schema.gateway_sleep_state
			 SET sleep_state = 'waking',
			     sleep_epoch = sleep_epoch + 1,
			     last_state_change_at = $3::bigint,
			     transition_owner = $2::text,
			     transition_started_at = $3::bigint,
			     transition_deadline_at = $4::bigint,
			     last_sleep_error = NULL
			 WHERE gateway_id = $1::text
			   AND sleep_state = 'sleeping'
			   AND ($6::bigint IS NULL OR sleep_epoch = $6::bigint)
			   AND ($5::bigint = 0 OR replay_from_ms IS NULL OR replay_from_ms <= $5::bigint)
			 RETURNING sleep_epoch`,
			gatewayID, owner, nowMs, deadlineMs, occurredAtMs, expectedEpoch,
		)
		if err != nil {
			return TranslateWriteError(err, key)
		}
		rows, err := scanRows(rowsRaw)
		if err != nil {
			return TranslateWriteError(err, key)
		}
		if len(rows) > 0 {
			epoch, ok := rowInt64(rows[0], "sleep_epoch")
			if !ok {
				return &MalformedRecordError{Record: key, Detail: "missing returned sleep_epoch"}
			}
			newEpoch = epoch
			return nil
		}
		return failSleepStateFence(ctx, fenced, key, SleepStateSleeping, expectedEpoch)
	})
	return newEpoch, err
}

// AbortWake atomically reverts waking -> sleeping fenced by expectedEpoch (used
// when a wake fails or is reaped after transition_deadline_at).
func (r *SleepStateRepo) AbortWake(ctx context.Context, gatewayID string, expectedEpoch, nowMs int64, wakeMode, reason string) error {
	key := sleepStateKey(gatewayID)
	if strings.TrimSpace(gatewayID) == "" {
		return &MalformedRecordError{Record: key, Detail: "gatewayId is required"}
	}
	if expectedEpoch < 0 {
		return &MalformedRecordError{Record: key, Detail: "expectedEpoch must be non-negative"}
	}
	if wakeMode == "" {
		wakeMode = WakeModeColdBoot
	}
	if !isValidWakeMode(wakeMode) {
		return &MalformedRecordError{Record: key, Detail: fmt.Sprintf("invalid wakeMode %q", wakeMode)}
	}

	return r.session.Atomically(ctx, "sleepState.abortWake", func(fenced Session) error {
		tag, err := fenced.Exec(
			ctx, "sleepState.abortWake", key,
			`UPDATE $schema.gateway_sleep_state
			 SET sleep_state = 'sleeping',
			     wake_mode = CASE WHEN wake_mode = 'cold_upgrade' THEN 'cold_upgrade' ELSE $3::text END,
			     last_state_change_at = $4::bigint,
			     transition_owner = NULL,
			     transition_started_at = NULL,
			     transition_deadline_at = NULL,
			     last_sleep_error = NULLIF($5::text, '')
			 WHERE gateway_id = $1::text
			   AND sleep_state = 'waking'
			   AND sleep_epoch = $2::bigint
			 RETURNING revision`,
			gatewayID, expectedEpoch, wakeMode, nowMs, reason,
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			return nil
		}
		return failSleepStateFence(ctx, fenced, key, SleepStateWaking, &expectedEpoch)
	})
}

// CommitAwake atomically transitions waking -> awake fenced by expectedEpoch,
// clearing next_scheduled_wake_at, transition lease fields, and single-use
// snapshot metadata while recording last_woke_at and active_endpoint_origin.
func (r *SleepStateRepo) CommitAwake(ctx context.Context, gatewayID string, expectedEpoch int64, origin string, nowMs int64) error {
	key := sleepStateKey(gatewayID)
	if strings.TrimSpace(gatewayID) == "" {
		return &MalformedRecordError{Record: key, Detail: "gatewayId is required"}
	}
	if expectedEpoch < 0 {
		return &MalformedRecordError{Record: key, Detail: "expectedEpoch must be non-negative"}
	}

	return r.session.Atomically(ctx, "sleepState.commitAwake", func(fenced Session) error {
		tag, err := fenced.Exec(
			ctx, "sleepState.commitAwake", key,
			`UPDATE $schema.gateway_sleep_state
			 SET sleep_state = 'awake',
			     replay_from_ms = NULL,
			     snapshot_ref = NULL,
			     snapshot_payload_hash = NULL,
			     snapshot_release = NULL,
			     wake_mode = 'snapshot',
			     last_activity_at = GREATEST(last_activity_at, $4::bigint),
			     last_state_change_at = $4::bigint,
			     last_woke_at = $4::bigint,
			     next_scheduled_wake_at = NULL,
			     active_endpoint_origin = NULLIF($3::text, ''),
			     transition_owner = NULL,
			     transition_started_at = NULL,
			     transition_deadline_at = NULL,
			     last_sleep_error = NULL
			 WHERE gateway_id = $1::text
			   AND sleep_state = 'waking'
			   AND sleep_epoch = $2::bigint
			 RETURNING revision`,
			gatewayID, expectedEpoch, origin, nowMs,
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			return nil
		}
		return failSleepStateFence(ctx, fenced, key, SleepStateWaking, &expectedEpoch)
	})
}

// ResetAssignmentCursor expires the prior owner's Mattermost positions during
// a placement change. Preserve the driver's sleep epoch and endpoint. A wake
// still replaying the old owner's history must finish before this can commit.
func (r *SleepStateRepo) ResetAssignmentCursor(ctx context.Context, gatewayID string, epoch, assignedAt int64) error {
	key := sleepStateKey(gatewayID)
	if strings.TrimSpace(gatewayID) == "" || epoch < 0 || assignedAt <= 0 {
		return &MalformedRecordError{Record: key, Detail: "invalid assignment replay boundary"}
	}
	return r.session.Atomically(ctx, "sleepState.resetAssignmentCursor", func(fenced Session) error {
		tag, err := fenced.Exec(ctx, "sleepState.resetAssignmentCursor", key,
			`UPDATE $schema.gateway_sleep_state
			 SET last_seen_posts_json = '{}'::jsonb,
			     last_activity_at = GREATEST(last_activity_at, $3::bigint)
			 WHERE gateway_id = $1::text AND sleep_state = 'awake' AND sleep_epoch = $2::bigint
			 RETURNING revision`, gatewayID, epoch, assignedAt)
		if err == nil && tag.RowsAffected() == 0 {
			return failSleepStateFence(ctx, fenced, key, SleepStateAwake, &epoch)
		}
		return err
	})
}

// InvalidateSnapshot nulls snapshot_ref, snapshot_payload_hash, and
// snapshot_release and updates wake_mode (defaulting to cold_upgrade) while
// preserving sleep_state and last_seen_posts_json for rolling releases.
func (r *SleepStateRepo) InvalidateSnapshot(ctx context.Context, gatewayID, wakeMode string, nowMs int64) error {
	key := sleepStateKey(gatewayID)
	if strings.TrimSpace(gatewayID) == "" {
		return &MalformedRecordError{Record: key, Detail: "gatewayId is required"}
	}
	if wakeMode == "" {
		wakeMode = WakeModeColdUpgrade
	}
	if !isValidWakeMode(wakeMode) {
		return &MalformedRecordError{Record: key, Detail: fmt.Sprintf("invalid wakeMode %q", wakeMode)}
	}

	tag, err := r.session.Exec(
		ctx, "sleepState.invalidateSnapshot", key,
		`UPDATE $schema.gateway_sleep_state
		 SET snapshot_ref = NULL,
		     snapshot_payload_hash = NULL,
		     snapshot_release = NULL,
		     wake_mode = $2::text,
		     last_state_change_at = $3::bigint
		 WHERE gateway_id = $1::text
		 RETURNING revision`,
		gatewayID, wakeMode, nowMs,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return &MissingRecordError{Record: key}
	}
	return nil
}

// TouchActivityBatch monotonically advances last_activity_at for each gateway
// in timestamps whose reported timestamp exceeds the stored value.
func (r *SleepStateRepo) TouchActivityBatch(ctx context.Context, timestamps map[string]int64) error {
	if len(timestamps) == 0 {
		return nil
	}
	ids := make([]string, 0, len(timestamps))
	for gwID := range timestamps {
		if strings.TrimSpace(gwID) == "" {
			continue
		}
		ids = append(ids, gwID)
	}
	if len(ids) == 0 {
		return nil
	}
	sort.Strings(ids)
	ts := make([]int64, len(ids))
	for i, gwID := range ids {
		ts[i] = timestamps[gwID]
	}

	_, err := r.session.Exec(
		ctx, "sleepState.touchActivityBatch", sleepStateKey("*"),
		`UPDATE $schema.gateway_sleep_state AS s
		 SET last_activity_at = GREATEST(s.last_activity_at, v.ts)
		 FROM unnest($1::text[], $2::bigint[]) AS v(gateway_id, ts)
		 WHERE s.gateway_id = v.gateway_id
		   AND v.ts > s.last_activity_at`,
		ids, ts,
	)
	return err
}

func (r *SleepStateRepo) ListDueScheduledWakes(ctx context.Context, nowMs int64, limit int) ([]GatewaySleepState, error) {
	if limit <= 0 {
		limit = defaultSleepQueryLimit
	}
	return decodeSleepStateRows(SelectRecords(
		ctx, r.session, "sleepState.listDueScheduledWakes",
		`SELECT *
		 FROM $schema.gateway_sleep_state
		 WHERE sleep_state = 'sleeping'
		   AND next_scheduled_wake_at IS NOT NULL
		   AND next_scheduled_wake_at <= $1::bigint
		 ORDER BY next_scheduled_wake_at ASC, gateway_id ASC
		 LIMIT $2::integer`,
		nowMs, limit,
	))
}

func (r *SleepStateRepo) ListExpiredTransitions(ctx context.Context, nowMs int64, limit int) ([]GatewaySleepState, error) {
	if limit <= 0 {
		limit = defaultSleepQueryLimit
	}
	return decodeSleepStateRows(SelectRecords(
		ctx, r.session, "sleepState.listExpiredTransitions",
		`SELECT *
		 FROM $schema.gateway_sleep_state
		 WHERE sleep_state IN ('sleeping_prep', 'waking')
		   AND transition_deadline_at IS NOT NULL
		   AND transition_deadline_at <= $1::bigint
		 ORDER BY transition_deadline_at ASC, gateway_id ASC
		 LIMIT $2::integer`,
		nowMs, limit,
	))
}

// ClearSnapshotRef clears snapshot_ref, snapshot_payload_hash, and
// snapshot_release after external snapshot storage deletion has been confirmed.
func (r *SleepStateRepo) ClearSnapshotRef(ctx context.Context, gatewayID string) error {
	key := sleepStateKey(gatewayID)
	if strings.TrimSpace(gatewayID) == "" {
		return &MalformedRecordError{Record: key, Detail: "gatewayId is required"}
	}
	tag, err := r.session.Exec(
		ctx, "sleepState.clearSnapshotRef", key,
		`UPDATE $schema.gateway_sleep_state
		 SET snapshot_ref = NULL,
		     snapshot_payload_hash = NULL,
		     snapshot_release = NULL
		 WHERE gateway_id = $1::text
		 RETURNING revision`,
		gatewayID,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return &MissingRecordError{Record: key}
	}
	return nil
}

// DeleteRow deletes the gateway_sleep_state row only when snapshot_ref IS NULL.
// If the row is already absent, DeleteRow succeeds idempotently. If a snapshot
// reference is still present, DeleteRow fails closed with FenceMismatchError so
// account erasure cannot orphan snapshot objects.
func (r *SleepStateRepo) DeleteRow(ctx context.Context, gatewayID string) error {
	key := sleepStateKey(gatewayID)
	if strings.TrimSpace(gatewayID) == "" {
		return &MalformedRecordError{Record: key, Detail: "gatewayId is required"}
	}
	return r.session.Atomically(ctx, "sleepState.deleteRow", func(fenced Session) error {
		tag, err := fenced.Exec(
			ctx, "sleepState.deleteRow", key,
			`DELETE FROM $schema.gateway_sleep_state
			 WHERE gateway_id = $1::text
			   AND snapshot_ref IS NULL
			 RETURNING 1 AS deleted`,
			gatewayID,
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			return nil
		}
		rowsRaw, err := fenced.QueryRaw(ctx, "SELECT snapshot_ref FROM $schema.gateway_sleep_state WHERE gateway_id = $1::text", gatewayID)
		if err != nil {
			return err
		}
		rows, err := scanRows(rowsRaw)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		actual, _ := rowString(rows[0], "snapshot_ref")
		return &FenceMismatchError{Record: key, Fence: "snapshotRef", Expected: nil, Actual: actual}
	})
}

func failSleepStateFence(ctx context.Context, fenced Session, key RecordKey, expectedState string, expectedEpoch *int64) error {
	rowsRaw, err := fenced.QueryRaw(ctx, "SELECT sleep_state, sleep_epoch FROM $schema.gateway_sleep_state WHERE gateway_id = $1::text", key.Key)
	if err != nil {
		return err
	}
	rows, err := scanRows(rowsRaw)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return &MissingRecordError{Record: key}
	}
	curState, _ := rowString(rows[0], "sleep_state")
	if curState != expectedState {
		return &FenceMismatchError{Record: key, Fence: "sleepState", Expected: expectedState, Actual: curState}
	}
	if expectedEpoch != nil {
		curEpoch, _ := rowInt64(rows[0], "sleep_epoch")
		if curEpoch != *expectedEpoch {
			return &FenceMismatchError{Record: key, Fence: "sleepEpoch", Expected: *expectedEpoch, Actual: curEpoch}
		}
	}
	return &FenceMismatchError{Record: key, Fence: "sleepState", Expected: expectedState, Actual: curState}
}

// RequestMattermostWake coalesces wake signals into the durable due-wake
// schedule, including posts that race with freeze or a failed restore.
// CommitSleeping retains the earlier deadline. Only an awake gateway
// consumes it. An untracked or already awake gateway needs no wake.
func (r *SleepStateRepo) RequestMattermostWake(ctx context.Context, gatewayID string, nowMs int64) error {
	return errors.Join(r.requestPodWake(ctx, gatewayID, nowMs), (&FleetRegistryRepo{session: r.session}).RequestIdleVMWake(ctx, gatewayID, nowMs))
}

func (r *SleepStateRepo) requestPodWake(ctx context.Context, gatewayID string, nowMs int64) error {
	key := sleepStateKey(gatewayID)
	if strings.TrimSpace(gatewayID) == "" || nowMs <= 0 {
		return &MalformedRecordError{Record: key, Detail: "gatewayId and wake timestamp required"}
	}
	_, err := r.session.Exec(ctx, "sleepState.requestMattermostWake", key,
		`UPDATE $schema.gateway_sleep_state
		 SET next_scheduled_wake_at = LEAST(next_scheduled_wake_at, $2::bigint, floor(extract(epoch FROM statement_timestamp()) * 1000)::bigint)
		 WHERE gateway_id = $1::text AND sleep_state <> 'awake'
		   AND (replay_from_ms IS NULL OR replay_from_ms <= $2::bigint)
		   AND (next_scheduled_wake_at IS NULL OR next_scheduled_wake_at > LEAST($2::bigint, floor(extract(epoch FROM statement_timestamp()) * 1000)::bigint))`,
		gatewayID, nowMs)
	return err
}

// NextScheduledWakeAt treats a live schedule without a known next run as
// due now. Owner automation tickets can exist without a nextRunAtMs field.
func (r *SleepStateRepo) NextScheduledWakeAt(ctx context.Context, gatewayID, ownerUID string, nowMs int64) (*int64, error) {
	var next *int64
	err := r.session.QueryRow(ctx, "sleepState.nextScheduledWakeAt", `
		SELECT MIN(CASE WHEN scheduled.ms ~ '^[1-9][0-9]{0,17}$'
		             OR (scheduled.ms ~ '^[1-9][0-9]{18}$' AND scheduled.ms COLLATE "C" <= '9223372036854775807')
		             THEN scheduled.ms::bigint ELSE $3::bigint END)
		  FROM $schema.gateway_tickets
		  CROSS JOIN LATERAL (SELECT ltrim(access_grant->>'nextRunAtMs', '0') AS ms) scheduled
		 WHERE gateway_id=$1::text AND ($2::text='' OR uid=$2::text)
		   AND expires_at > $3::bigint
		   AND access_grant->>'purpose'='owner-automation-schedule'`, gatewayID, ownerUID, nowMs).Scan(&next)
	return next, err
}

// RememberWebhookTime pins the earliest observation across deliveries, even if
// wake persistence fails and a different API replica handles the next attempt.
// An empty gatewayID reserves a signed event before resolving its channel.
// Collect a bounded batch of expired fingerprints with each new delivery.
func (r *SleepStateRepo) RememberWebhookTime(ctx context.Context, gatewayID string, key [32]byte, observed int64) (int64, error) {
	var at int64
	err := r.session.QueryRow(ctx, "sleepState.rememberWebhookTime", `
 WITH expired AS (
   DELETE FROM $schema.gateway_wake_receipts WHERE ctid IN (
     SELECT ctid FROM $schema.gateway_wake_receipts
     WHERE expires_at < floor(extract(epoch FROM statement_timestamp())*1000)::bigint
       AND event_key <> $2::bytea
     ORDER BY expires_at LIMIT 16 FOR UPDATE SKIP LOCKED
   )
 )
 INSERT INTO $schema.gateway_wake_receipts AS saved (gateway_id,event_key,occurred_at_ms,expires_at)
 VALUES (NULLIF($1::text,''),$2,LEAST($3::bigint,floor(extract(epoch FROM statement_timestamp())*1000)::bigint),
   floor(extract(epoch FROM statement_timestamp())*1000)::bigint+600000)
 ON CONFLICT (event_key) DO UPDATE SET
   gateway_id = COALESCE(saved.gateway_id, EXCLUDED.gateway_id),
   occurred_at_ms = LEAST(saved.occurred_at_ms, EXCLUDED.occurred_at_ms),
   expires_at = GREATEST(saved.expires_at, EXCLUDED.expires_at)
 RETURNING occurred_at_ms`, gatewayID, key[:], observed).Scan(&at)
	return at, err
}

package platformstate

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestMigration39GatewaySleepStateContract(t *testing.T) {
	mig := Migrations[38]
	if mig.Version != 39 || mig.Name != "gateway-sleep-state" {
		t.Fatalf("migration at index 38 = (%d, %q), want (39, %q)", mig.Version, mig.Name, "gateway-sleep-state")
	}
	for _, want := range []string{
		"CREATE TABLE gateway_sleep_state",
		"REFERENCES gateways (gateway_id) ON DELETE RESTRICT",
		"CHECK (sleep_state IN ('awake', 'sleeping_prep', 'sleeping', 'waking'))",
		"CHECK (wake_mode IN ('snapshot', 'cold_upgrade', 'cold_boot'))",
		"CREATE INDEX idx_gateway_sleep_due_wake",
		"CREATE INDEX idx_gateway_sleep_transition_deadline",
		"EXECUTE FUNCTION bump_revision()",
		"EXECUTE FUNCTION record_change('sleepState', 'gateway_id', 'filter:gateway_id', 'filter:sleep_state')",
	} {
		if !strings.Contains(mig.SQL, want) {
			t.Errorf("migration 39 SQL missing %q", want)
		}
	}
	if strings.Contains(mig.SQL, "ON DELETE CASCADE") {
		t.Fatalf("migration 39 must use ON DELETE RESTRICT, never ON DELETE CASCADE")
	}
}

func TestSleepStateWatchSource(t *testing.T) {
	allSrc, err := buildWatchSource(WatchRequest{Aggregate: "sleepState"})
	if err != nil {
		t.Fatalf("buildWatchSource unfiltered: %v", err)
	}
	if allSrc.Aggregate != "sleepState" {
		t.Fatalf("Aggregate = %q, want sleepState", allSrc.Aggregate)
	}
	allParams := &SQLParams{}
	if sql := allSrc.SelectAll(allParams); sql != "SELECT * FROM $schema.gateway_sleep_state WHERE true ORDER BY gateway_id" {
		t.Fatalf("SelectAll unfiltered = %q", sql)
	}
	if got := allSrc.KeyOf(map[string]any{"gateway_id": "gw-1"}); got != "gw-1" {
		t.Fatalf("KeyOf = %q, want gw-1", got)
	}
	if !allSrc.MayMatch(map[string][]any{"gateway_id": {"gw-1"}, "sleep_state": {"sleeping"}}) {
		t.Fatalf("unfiltered MayMatch rejected change")
	}

	filteredSrc, err := buildWatchSource(WatchRequest{
		Aggregate: "sleepState",
		Filter:    map[string]any{"gatewayId": "gw-1", "sleepState": SleepStateSleeping},
	})
	if err != nil {
		t.Fatalf("buildWatchSource filtered: %v", err)
	}
	p := &SQLParams{}
	selectKeys := filteredSrc.SelectKeys([]string{"gw-1", "gw-2"}, p)
	if selectKeys != "SELECT * FROM $schema.gateway_sleep_state WHERE gateway_id = ANY($1::text[]) AND gateway_id = $2::text AND sleep_state = $3::text" {
		t.Fatalf("SelectKeys filtered = %q", selectKeys)
	}
	wantVals := []any{[]string{"gw-1", "gw-2"}, "gw-1", SleepStateSleeping}
	if !reflect.DeepEqual(p.Values, wantVals) {
		t.Fatalf("SelectKeys params = %#v, want %#v", p.Values, wantVals)
	}
	if !filteredSrc.MayMatch(map[string][]any{"gateway_id": {"gw-1"}, "sleep_state": {SleepStateSleeping, SleepStateAwake}}) {
		t.Fatalf("expected MayMatch true when gateway and sleep_state overlap")
	}
	if filteredSrc.MayMatch(map[string][]any{"gateway_id": {"gw-2"}, "sleep_state": {SleepStateSleeping}}) {
		t.Fatalf("expected MayMatch false for different gateway_id")
	}
	if filteredSrc.MayMatch(map[string][]any{"gateway_id": {"gw-1"}, "sleep_state": {SleepStateAwake}}) {
		t.Fatalf("expected MayMatch false for non-matching sleep_state")
	}
}

func TestDecodeGatewaySleepStateRow(t *testing.T) {
	row := map[string]any{
		"gateway_id":             "gw-starter-1",
		"sleep_state":            SleepStateSleeping,
		"sleep_driver":           SleepDriverGKEPodSnapshot,
		"sleep_epoch":            int64(7),
		"snapshot_ref":           "ps-gw-starter-1-7",
		"snapshot_payload_hash":  "sha256:abc",
		"snapshot_release":       int64(12),
		"wake_mode":              WakeModeSnapshot,
		"last_activity_at":       int64(1000),
		"last_state_change_at":   int64(2000),
		"last_woke_at":           int64(500),
		"next_scheduled_wake_at": int64(9000),
		"last_seen_posts_json":   map[string]any{"ch-1": "post-42"},
		"active_endpoint_origin": nil,
		"transition_owner":       nil,
		"transition_started_at":  nil,
		"transition_deadline_at": nil,
		"last_sleep_error":       nil,
		"revision":               int64(99),
	}
	rec, err := DecodeGatewaySleepStateRow(row)
	if err != nil {
		t.Fatalf("DecodeGatewaySleepStateRow: %v", err)
	}
	if rec.GatewayID != "gw-starter-1" || rec.SleepState != SleepStateSleeping || rec.SleepDriver != SleepDriverGKEPodSnapshot || rec.SleepEpoch != 7 {
		t.Fatalf("unexpected core fields: %+v", rec)
	}
	if rec.SnapshotRef == nil || *rec.SnapshotRef != "ps-gw-starter-1-7" || rec.SnapshotPayloadHash == nil || *rec.SnapshotPayloadHash != "sha256:abc" || rec.SnapshotRelease == nil || *rec.SnapshotRelease != 12 {
		t.Fatalf("unexpected snapshot fields: %+v", rec)
	}
	if rec.LastWokeAt == nil || *rec.LastWokeAt != 500 || rec.NextScheduledWakeAt == nil || *rec.NextScheduledWakeAt != 9000 {
		t.Fatalf("unexpected timestamps: %+v", rec)
	}
	if !reflect.DeepEqual(rec.LastSeenPosts, map[string]string{"ch-1": "post-42"}) {
		t.Fatalf("LastSeenPosts = %#v", rec.LastSeenPosts)
	}
	if rec.Revision != "99" || rec.ActiveEndpointOrigin != nil || rec.TransitionOwner != nil {
		t.Fatalf("unexpected optional fields: %+v", rec)
	}

	for name, bad := range map[string]map[string]any{
		"missing gateway_id": {"sleep_state": SleepStateAwake},
		"invalid sleep_state": {
			"gateway_id": "gw-1", "sleep_state": "hibernated", "sleep_driver": SleepDriverNoop,
			"wake_mode": WakeModeSnapshot, "sleep_epoch": int64(0), "last_activity_at": int64(1), "last_state_change_at": int64(1),
		},
		"invalid wake_mode": {
			"gateway_id": "gw-1", "sleep_state": SleepStateAwake, "sleep_driver": SleepDriverNoop,
			"wake_mode": "invalid", "sleep_epoch": int64(0), "last_activity_at": int64(1), "last_state_change_at": int64(1),
		},
		"non-string last_seen_posts value": {
			"gateway_id": "gw-1", "sleep_state": SleepStateAwake, "sleep_driver": SleepDriverNoop,
			"wake_mode": WakeModeSnapshot, "sleep_epoch": int64(0), "last_activity_at": int64(1), "last_state_change_at": int64(1),
			"last_seen_posts_json": map[string]any{"ch-1": 123},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var malformed *MalformedRecordError
			if _, err := DecodeGatewaySleepStateRow(bad); !errors.As(err, &malformed) {
				t.Fatalf("expected MalformedRecordError, got %v", err)
			}
		})
	}
}

func TestSleepStateRepoInputValidation(t *testing.T) {
	repo := &SleepStateRepo{}
	ctx := t.Context()

	var malformed *MalformedRecordError
	if _, err := repo.EnsureAwake(ctx, "", SleepDriverNoop, "", 100); !errors.As(err, &malformed) {
		t.Fatalf("EnsureAwake empty gatewayID: got %v", err)
	}
	if _, err := repo.BeginSleepPrep(ctx, "gw-1", "", 100, 200); !errors.As(err, &malformed) {
		t.Fatalf("BeginSleepPrep empty owner: got %v", err)
	}
	if _, err := repo.BeginSleepPrep(ctx, "gw-1", "leader-1", 200, 100); !errors.As(err, &malformed) {
		t.Fatalf("BeginSleepPrep deadline < now: got %v", err)
	}
	if _, err := repo.BeginWake(ctx, "gw-1", "", 100, 200); !errors.As(err, &malformed) {
		t.Fatalf("BeginWake empty owner: got %v", err)
	}
	if _, err := repo.BeginWake(ctx, "gw-1", "leader-1", 200, 100); !errors.As(err, &malformed) {
		t.Fatalf("BeginWake deadline < now: got %v", err)
	}
	if err := repo.CommitSleeping(ctx, "gw-1", -1, "snap", "hash", 1, nil, nil, 100); !errors.As(err, &malformed) {
		t.Fatalf("CommitSleeping negative epoch: got %v", err)
	}
	if err := repo.AbortSleepPrep(ctx, "gw-1", -1, 100, "busy"); !errors.As(err, &malformed) {
		t.Fatalf("AbortSleepPrep negative epoch: got %v", err)
	}
	if _, err := repo.ClaimExpiredSleepPrep(ctx, "gw-1", -1, "leader-1", 100, 200); !errors.As(err, &malformed) {
		t.Fatalf("ClaimExpiredSleepPrep negative epoch: got %v", err)
	}
	if _, err := repo.ClaimExpiredSleepPrep(ctx, "gw-1", 1, "", 100, 200); !errors.As(err, &malformed) {
		t.Fatalf("ClaimExpiredSleepPrep empty owner: got %v", err)
	}
	if _, err := repo.ClaimExpiredSleepPrep(ctx, "gw-1", 1, "leader-1", 200, 100); !errors.As(err, &malformed) {
		t.Fatalf("ClaimExpiredSleepPrep deadline < now: got %v", err)
	}
	if _, err := repo.ClaimExpiredWaking(ctx, "gw-1", -1, "leader-1", 100, 200); !errors.As(err, &malformed) {
		t.Fatalf("ClaimExpiredWaking negative epoch: got %v", err)
	}
	if _, err := repo.ClaimExpiredWaking(ctx, "gw-1", 1, "", 100, 200); !errors.As(err, &malformed) {
		t.Fatalf("ClaimExpiredWaking empty owner: got %v", err)
	}
	if _, err := repo.ClaimExpiredWaking(ctx, "gw-1", 1, "leader-1", 200, 100); !errors.As(err, &malformed) {
		t.Fatalf("ClaimExpiredWaking deadline < now: got %v", err)
	}
	if _, err := repo.ClaimRecoveryWake(ctx, "gw-1", SleepStateSleeping, 1, "leader-1", 100, 200); !errors.As(err, &malformed) {
		t.Fatalf("ClaimRecoveryWake sleeping expectedState: got %v", err)
	}
	if _, err := repo.ClaimRecoveryWake(ctx, "gw-1", SleepStateAwake, -1, "leader-1", 100, 200); !errors.As(err, &malformed) {
		t.Fatalf("ClaimRecoveryWake negative epoch: got %v", err)
	}
	if _, err := repo.ClaimRecoveryWake(ctx, "gw-1", SleepStateAwake, 1, "", 100, 200); !errors.As(err, &malformed) {
		t.Fatalf("ClaimRecoveryWake empty owner: got %v", err)
	}
	if _, err := repo.ClaimRecoveryWake(ctx, "gw-1", SleepStateAwake, 1, "leader-1", 200, 100); !errors.As(err, &malformed) {
		t.Fatalf("ClaimRecoveryWake deadline < now: got %v", err)
	}
	if _, _, err := repo.ClaimSleepingCleanup(ctx, "gw-1", -1, TransitionOwnerCleanupScaleDown, 100, 200); !errors.As(err, &malformed) {
		t.Fatalf("ClaimSleepingCleanup negative epoch: got %v", err)
	}
	if _, _, err := repo.ClaimSleepingCleanup(ctx, "gw-1", 1, "", 100, 200); !errors.As(err, &malformed) {
		t.Fatalf("ClaimSleepingCleanup empty owner: got %v", err)
	}
	if _, _, err := repo.ClaimSleepingCleanup(ctx, "gw-1", 1, TransitionOwnerCleanupScaleDown, 200, 100); !errors.As(err, &malformed) {
		t.Fatalf("ClaimSleepingCleanup deadline < now: got %v", err)
	}
	if _, err := repo.BindCleanupOwner(ctx, "", 1, CleanupReasonSleepingCleanup, "uid-1"); !errors.As(err, &malformed) {
		t.Fatalf("BindCleanupOwner empty gatewayID: got %v", err)
	}
	if _, err := repo.BindCleanupOwner(ctx, "gw-1", -1, CleanupReasonSleepingCleanup, "uid-1"); !errors.As(err, &malformed) {
		t.Fatalf("BindCleanupOwner negative epoch: got %v", err)
	}
	if _, err := repo.BindCleanupOwner(ctx, "gw-1", 1, "", "uid-1"); !errors.As(err, &malformed) {
		t.Fatalf("BindCleanupOwner empty reason: got %v", err)
	}
	if _, err := repo.BindCleanupOwner(ctx, "gw-1", 1, CleanupReasonSleepingCleanup, ""); !errors.As(err, &malformed) {
		t.Fatalf("BindCleanupOwner empty deploymentUID: got %v", err)
	}
	if _, err := repo.ClaimOwnedCleanup(ctx, "", 1, "owner-a", TransitionOwnerCleanupScaleDown, 100, 200); !errors.As(err, &malformed) {
		t.Fatalf("ClaimOwnedCleanup empty gatewayID: got %v", err)
	}
	if _, err := repo.ClaimOwnedCleanup(ctx, "gw-1", 1, "", TransitionOwnerCleanupScaleDown, 100, 200); !errors.As(err, &malformed) {
		t.Fatalf("ClaimOwnedCleanup empty expectedOwner: got %v", err)
	}
	if _, err := repo.ClaimOwnedCleanup(ctx, "gw-1", 1, "owner-a", "not-cleanup", 100, 200); !errors.As(err, &malformed) {
		t.Fatalf("ClaimOwnedCleanup non-cleanup owner: got %v", err)
	}
	if err := repo.CommitAwake(ctx, "gw-1", -1, "http://10.0.0.1:3001", 100); !errors.As(err, &malformed) {
		t.Fatalf("CommitAwake negative epoch: got %v", err)
	}
	if err := repo.InvalidateSnapshot(ctx, "gw-1", "not-a-mode", 100); !errors.As(err, &malformed) {
		t.Fatalf("InvalidateSnapshot bad mode: got %v", err)
	}
	if err := repo.AbortWake(ctx, "gw-1", 1, 100, "not-a-mode", "timeout"); !errors.As(err, &malformed) {
		t.Fatalf("AbortWake bad mode: got %v", err)
	}
	if err := repo.TouchActivityBatch(ctx, nil); err != nil {
		t.Fatalf("TouchActivityBatch empty map: got %v", err)
	}
	if err := repo.ClearSnapshotRef(ctx, ""); !errors.As(err, &malformed) {
		t.Fatalf("ClearSnapshotRef empty gatewayID: got %v", err)
	}
	if err := repo.DeleteRow(ctx, ""); !errors.As(err, &malformed) {
		t.Fatalf("DeleteRow empty gatewayID: got %v", err)
	}
}

func TestPostgresSleepStateLifecycleAndErasureSafety(t *testing.T) {
	store, cleanup := openTestPool(t, "go_sleep_state_test")
	defer cleanup()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	// Create backing gateways row (FK ON DELETE RESTRICT).
	if err := store.Gateways.CreateRoot(ctx, map[string]any{
		"gatewayId":           "gw-sleep-1",
		"createdAt":           int64(1000),
		"createdBy":           "ci",
		"updatedAt":           int64(1000),
		"updatedBy":           "ci",
		"latestRelease":       1,
		"desiredRelease":      1,
		"desiredStatus":       "running",
		"configSchemaVersion": 1,
		"gatewayClass":        "isolated",
		"imageProfile":        "isolated",
	}); err != nil {
		t.Fatalf("CreateRoot: %v", err)
	}

	// Watch sleepState changes over change_log + LISTEN/NOTIFY.
	sub, err := store.Watch(ctx, WatchRequest{Aggregate: "sleepState"}, WatchOptions{PollInterval: 100 * time.Millisecond})
	if err != nil {
		t.Fatalf("Watch sleepState: %v", err)
	}
	defer sub.Close()
	select {
	case ev := <-sub.Events:
		if ev.Kind != WatchEventSnapshot {
			t.Fatalf("expected snapshot event, got %+v", ev)
		}
	case err := <-sub.Errors:
		t.Fatalf("watch error: %v", err)
	case <-ctx.Done():
		t.Fatalf("timed out waiting for watch snapshot")
	}

	// EnsureAwake creates initial row.
	rec, err := store.SleepState.EnsureAwake(ctx, "gw-sleep-1", SleepDriverGKEPodSnapshot, "http://10.4.0.10:3001", 1000)
	if err != nil {
		t.Fatalf("EnsureAwake: %v", err)
	}
	if rec.SleepState != SleepStateAwake || rec.SleepEpoch != 0 || rec.SleepDriver != SleepDriverGKEPodSnapshot {
		t.Fatalf("unexpected initial state: %+v", rec)
	}
	if rec.ActiveEndpointOrigin == nil || *rec.ActiveEndpointOrigin != "http://10.4.0.10:3001" {
		t.Fatalf("unexpected origin: %+v", rec.ActiveEndpointOrigin)
	}

	// Watch receives added event.
	select {
	case ev := <-sub.Events:
		if ev.Kind != WatchEventChanges || len(ev.Changes) != 1 || ev.Changes[0].Key != "gw-sleep-1" {
			t.Fatalf("expected watch change for gw-sleep-1, got %+v", ev)
		}
		decoded, err := DecodeGatewaySleepStateRow(ev.Changes[0].Record)
		if err != nil || decoded.SleepState != SleepStateAwake {
			t.Fatalf("DecodeGatewaySleepStateRow from watch: %+v err=%v", decoded, err)
		}
	case err := <-sub.Errors:
		t.Fatalf("watch error: %v", err)
	case <-ctx.Done():
		t.Fatalf("timed out waiting for watch change")
	}

	// TouchActivityBatch only advances monotonically.
	if err := store.SleepState.TouchActivityBatch(ctx, map[string]int64{"gw-sleep-1": 1500, "gw-nonexistent": 9999}); err != nil {
		t.Fatalf("TouchActivityBatch advance: %v", err)
	}
	if err := store.SleepState.TouchActivityBatch(ctx, map[string]int64{"gw-sleep-1": 1200}); err != nil {
		t.Fatalf("TouchActivityBatch stale: %v", err)
	}
	got, err := store.SleepState.Get(ctx, "gw-sleep-1")
	if err != nil || got == nil || got.LastActivityAt != 1500 {
		t.Fatalf("LastActivityAt after monotonic batch = %+v, err=%v", got, err)
	}

	// BeginSleepPrep -> AbortSleepPrep on busy -> BeginSleepPrep again.
	epoch1, err := store.SleepState.BeginSleepPrep(ctx, "gw-sleep-1", "leader-a", 2000, 2500)
	if err != nil || epoch1 != 1 {
		t.Fatalf("BeginSleepPrep 1: epoch=%d err=%v", epoch1, err)
	}
	var fenceErr *FenceMismatchError
	if _, err := store.SleepState.BeginSleepPrep(ctx, "gw-sleep-1", "leader-b", 2100, 2600); !errors.As(err, &fenceErr) {
		t.Fatalf("duplicate BeginSleepPrep expected FenceMismatchError, got %v", err)
	}
	expired, err := store.SleepState.ListExpiredTransitions(ctx, 2500, 10)
	if err != nil || len(expired) != 1 || expired[0].GatewayID != "gw-sleep-1" {
		t.Fatalf("ListExpiredTransitions = %+v, err=%v", expired, err)
	}
	if err := store.SleepState.AbortSleepPrep(ctx, "gw-sleep-1", 999, 2200, "wrong-epoch"); !errors.As(err, &fenceErr) {
		t.Fatalf("AbortSleepPrep wrong epoch expected FenceMismatchError, got %v", err)
	}
	if err := store.SleepState.AbortSleepPrep(ctx, "gw-sleep-1", epoch1, 2200, "busy:llm_turn"); err != nil {
		t.Fatalf("AbortSleepPrep: %v", err)
	}

	// BeginSleepPrep -> CommitSleeping.
	epoch2, err := store.SleepState.BeginSleepPrep(ctx, "gw-sleep-1", "leader-a", 3000, 3500)
	if err != nil || epoch2 != 2 {
		t.Fatalf("BeginSleepPrep 2: epoch=%d err=%v", epoch2, err)
	}
	nextWake := int64(5000)
	if err := store.SleepState.CommitSleeping(ctx, "gw-sleep-1", epoch1, "ps-stale", "sha-stale", 1, &nextWake, nil, 3100); !errors.As(err, &fenceErr) {
		t.Fatalf("CommitSleeping stale epoch expected FenceMismatchError, got %v", err)
	}
	if err := store.SleepState.CommitSleeping(ctx, "gw-sleep-1", epoch2, "ps-gw-sleep-1-2", "sha256:rel1", 1, &nextWake, map[string]string{"ch-1": "post-10"}, 3100); err != nil {
		t.Fatalf("CommitSleeping: %v", err)
	}

	// EnsureAwake must NOT clobber a sleeping gateway.
	stillSleeping, err := store.SleepState.EnsureAwake(ctx, "gw-sleep-1", SleepDriverNoop, "http://ignored:3001", 3200)
	if err != nil || stillSleeping.SleepState != SleepStateSleeping {
		t.Fatalf("EnsureAwake clobbered sleeping row: %+v err=%v", stillSleeping, err)
	}

	// Due scheduled wakes uses idx_gateway_sleep_due_wake.
	dueBefore, err := store.SleepState.ListDueScheduledWakes(ctx, 4999, 10)
	if err != nil || len(dueBefore) != 0 {
		t.Fatalf("ListDueScheduledWakes before due = %+v err=%v", dueBefore, err)
	}
	dueAt, err := store.SleepState.ListDueScheduledWakes(ctx, 5000, 10)
	if err != nil || len(dueAt) != 1 || dueAt[0].GatewayID != "gw-sleep-1" {
		t.Fatalf("ListDueScheduledWakes at due = %+v err=%v", dueAt, err)
	}

	// DeleteRow MUST fail closed while snapshot_ref is non-null.
	if err := store.SleepState.DeleteRow(ctx, "gw-sleep-1"); !errors.As(err, &fenceErr) || fenceErr.Fence != "snapshotRef" {
		t.Fatalf("DeleteRow with snapshot_ref expected snapshotRef FenceMismatchError, got %v", err)
	}

	// Rolling release invalidation nulls snapshot metadata, sets cold_upgrade, preserves last_seen_posts_json.
	if err := store.SleepState.InvalidateSnapshot(ctx, "gw-sleep-1", WakeModeColdUpgrade, 5100); err != nil {
		t.Fatalf("InvalidateSnapshot: %v", err)
	}
	afterInv, err := store.SleepState.Get(ctx, "gw-sleep-1")
	if err != nil || afterInv == nil || afterInv.WakeMode != WakeModeColdUpgrade || afterInv.SnapshotRef != nil || afterInv.LastSeenPosts["ch-1"] != "post-10" {
		t.Fatalf("unexpected state after InvalidateSnapshot: %+v err=%v", afterInv, err)
	}

	// BeginWake -> ClaimExpiredWaking rejects live lease, succeeds after deadline -> CommitAwake consumes snapshot and records last_woke_at.
	epoch3, err := store.SleepState.BeginWake(ctx, "gw-sleep-1", "leader-a", 6000, 6500)
	if err != nil || epoch3 != 3 {
		t.Fatalf("BeginWake: epoch=%d err=%v", epoch3, err)
	}
	// Early ClaimExpiredWaking against an unexpired lease (nowMs=6400 < deadline=6500) MUST fail with FenceMismatchError.
	if _, err := store.SleepState.ClaimExpiredWaking(ctx, "gw-sleep-1", epoch3, "leader-b", 6400, 7000); !errors.As(err, &fenceErr) {
		t.Fatalf("ClaimExpiredWaking against unexpired lease expected FenceMismatchError, got %v", err)
	}
	stillLive, err := store.SleepState.Get(ctx, "gw-sleep-1")
	if err != nil || stillLive == nil || stillLive.SleepEpoch != epoch3 || stillLive.TransitionOwner == nil || *stillLive.TransitionOwner != "leader-a" {
		t.Fatalf("unexpired waking row must stay untouched after early claim: %+v err=%v", stillLive, err)
	}
	epoch3Claimed, err := store.SleepState.ClaimExpiredWaking(ctx, "gw-sleep-1", epoch3, "leader-b", 6600, 7000)
	if err != nil || epoch3Claimed != 4 {
		t.Fatalf("ClaimExpiredWaking: epoch=%d err=%v", epoch3Claimed, err)
	}
	// ClaimExpiredWaking must preserve last_state_change_at (6000 from BeginWake)
	// while refreshing transition_started_at/transition_deadline_at.
	afterClaim, err := store.SleepState.Get(ctx, "gw-sleep-1")
	if err != nil || afterClaim == nil || afterClaim.LastStateChangeAt != 6000 ||
		afterClaim.TransitionStartedAt == nil || *afterClaim.TransitionStartedAt != 6600 ||
		afterClaim.TransitionDeadlineAt == nil || *afterClaim.TransitionDeadlineAt != 7000 {
		t.Fatalf("after ClaimExpiredWaking = %+v err=%v, want LastStateChangeAt=6000 TransitionStartedAt=6600 TransitionDeadlineAt=7000", afterClaim, err)
	}
	// Stale waker on epoch3 is now fenced out of CommitAwake.
	if err := store.SleepState.CommitAwake(ctx, "gw-sleep-1", epoch3, "http://10.4.0.21:3001", 6650); !errors.As(err, &fenceErr) {
		t.Fatalf("CommitAwake stale epoch3 expected FenceMismatchError, got %v", err)
	}
	if err := store.SleepState.CommitAwake(ctx, "gw-sleep-1", epoch3Claimed, "http://10.4.0.22:3001", 6700); err != nil {
		t.Fatalf("CommitAwake: %v", err)
	}
	// ClaimExpiredWaking after CommitAwake fails with FenceMismatchError.
	if _, err := store.SleepState.ClaimExpiredWaking(ctx, "gw-sleep-1", epoch3Claimed, "leader-c", 6750, 7100); !errors.As(err, &fenceErr) {
		t.Fatalf("ClaimExpiredWaking on awake row expected FenceMismatchError, got %v", err)
	}
	// ClaimRecoveryWake transitions awake -> waking (cold_boot) with monotonic epoch,
	// rejects stale epochs even when expectedState matches current waking state,
	// succeeds for current waking state + current epoch, and persists replacement
	// origin on CommitAwake.
	recEpoch, err := store.SleepState.ClaimRecoveryWake(ctx, "gw-sleep-1", SleepStateAwake, epoch3Claimed, "leader-a", 6800, 7200)
	if err != nil || recEpoch != 5 {
		t.Fatalf("ClaimRecoveryWake: epoch=%d err=%v", recEpoch, err)
	}
	if _, err := store.SleepState.ClaimRecoveryWake(ctx, "gw-sleep-1", SleepStateAwake, epoch3Claimed, "leader-b", 6810, 7210); !errors.As(err, &fenceErr) {
		t.Fatalf("duplicate ClaimRecoveryWake (awake, stale epoch) expected FenceMismatchError, got %v", err)
	}
	if _, err := store.SleepState.ClaimRecoveryWake(ctx, "gw-sleep-1", SleepStateWaking, epoch3Claimed, "leader-b", 6815, 7215); !errors.As(err, &fenceErr) {
		t.Fatalf("ClaimRecoveryWake (waking, stale epoch) expected FenceMismatchError, got %v", err)
	}
	recEpoch2, err := store.SleepState.ClaimRecoveryWake(ctx, "gw-sleep-1", SleepStateWaking, recEpoch, "leader-b", 6820, 7220)
	if err != nil || recEpoch2 != 6 {
		t.Fatalf("ClaimRecoveryWake (waking, current epoch): epoch=%d err=%v", recEpoch2, err)
	}
	if err := store.SleepState.CommitAwake(ctx, "gw-sleep-1", recEpoch2, "http://10.4.0.23:3001", 6850); err != nil {
		t.Fatalf("CommitAwake after ClaimRecoveryWake: %v", err)
	}
	awake, err := store.SleepState.Get(ctx, "gw-sleep-1")
	if err != nil || awake == nil || awake.SleepState != SleepStateAwake || awake.SleepEpoch != recEpoch2 ||
		awake.ActiveEndpointOrigin == nil || *awake.ActiveEndpointOrigin != "http://10.4.0.23:3001" ||
		awake.LastWokeAt == nil || *awake.LastWokeAt != 6850 || awake.NextScheduledWakeAt != nil || awake.SnapshotRef != nil {
		t.Fatalf("unexpected state after ClaimRecoveryWake + CommitAwake: %+v err=%v", awake, err)
	}

	// ClaimSleepingCleanup transitions sleeping -> waking with cleanup owner,
	// preserves last_state_change_at and existing wake_mode (e.g. cold_upgrade),
	// atomically excludes concurrent BeginWake, and cannot be stolen by
	// ClaimRecoveryWake.
	prepClean, err := store.SleepState.BeginSleepPrep(ctx, "gw-sleep-1", "leader-a", 6900, 6950)
	if err != nil {
		t.Fatalf("BeginSleepPrep for cleanup test: %v", err)
	}
	if err := store.SleepState.CommitSleeping(ctx, "gw-sleep-1", prepClean, "ps-upg", "sha256:upg", 1, nil, nil, 6910); err != nil {
		t.Fatalf("CommitSleeping for cleanup test: %v", err)
	}
	if err := store.SleepState.InvalidateSnapshot(ctx, "gw-sleep-1", WakeModeColdUpgrade, 6915); err != nil {
		t.Fatalf("InvalidateSnapshot cold_upgrade before cleanup: %v", err)
	}
	cleanupOwner := FormatCleanupOwner(CleanupReasonSleepingCleanup, "")
	cleanupEpoch, claimedWakeMode, err := store.SleepState.ClaimSleepingCleanup(ctx, "gw-sleep-1", prepClean, cleanupOwner, 6920, 6990)
	if err != nil || cleanupEpoch != prepClean+1 || claimedWakeMode != WakeModeColdUpgrade {
		t.Fatalf("ClaimSleepingCleanup: epoch=%d wakeMode=%q err=%v", cleanupEpoch, claimedWakeMode, err)
	}
	if _, err := store.SleepState.BindCleanupOwner(ctx, "gw-sleep-1", cleanupEpoch-1, CleanupReasonSleepingCleanup, "dep-uid-clean-1"); !errors.As(err, &fenceErr) {
		t.Fatalf("BindCleanupOwner stale epoch expected FenceMismatchError, got %v", err)
	}
	// Initial binding bumps sleep_epoch and rejects a stale ClaimExpiredWaking at pre-bind epoch.
	boundEpoch, err := store.SleepState.BindCleanupOwner(ctx, "gw-sleep-1", cleanupEpoch, CleanupReasonSleepingCleanup, "dep-uid-clean-1")
	if err != nil || boundEpoch != cleanupEpoch+1 {
		t.Fatalf("BindCleanupOwner initial: epoch=%d err=%v", boundEpoch, err)
	}
	if _, err := store.SleepState.ClaimExpiredWaking(ctx, "gw-sleep-1", cleanupEpoch, cleanupOwner, 7000, 7100); !errors.As(err, &fenceErr) {
		t.Fatalf("stale ClaimExpiredWaking at pre-bind epoch expected FenceMismatchError, got %v", err)
	}
	// Conflicting UID or conflicting reason MUST be rejected with FenceMismatchError.
	if _, err := store.SleepState.BindCleanupOwner(ctx, "gw-sleep-1", boundEpoch, CleanupReasonSleepingCleanup, "dep-uid-other"); !errors.As(err, &fenceErr) {
		t.Fatalf("BindCleanupOwner conflicting UID expected FenceMismatchError, got %v", err)
	}
	if _, err := store.SleepState.BindCleanupOwner(ctx, "gw-sleep-1", boundEpoch, CleanupReasonStopped, "dep-uid-clean-1"); !errors.As(err, &fenceErr) {
		t.Fatalf("BindCleanupOwner conflicting reason expected FenceMismatchError, got %v", err)
	}
	// Identical replay succeeds and advances epoch.
	replayedEpoch, err := store.SleepState.BindCleanupOwner(ctx, "gw-sleep-1", boundEpoch, CleanupReasonSleepingCleanup, "dep-uid-clean-1")
	if err != nil || replayedEpoch != boundEpoch+1 {
		t.Fatalf("BindCleanupOwner identical replay: epoch=%d err=%v", replayedEpoch, err)
	}
	cleanupEpoch = replayedEpoch
	cleanupRow, err := store.SleepState.Get(ctx, "gw-sleep-1")
	if err != nil || cleanupRow == nil || cleanupRow.SleepState != SleepStateWaking ||
		cleanupRow.LastStateChangeAt != 6915 || cleanupRow.WakeMode != WakeModeColdUpgrade ||
		cleanupRow.TransitionOwner == nil || !IsCleanupScaleDownOwner(*cleanupRow.TransitionOwner) {
		t.Fatalf("unexpected cleanup row: %+v err=%v", cleanupRow, err)
	}
	if ok, reason, uid := ParseCleanupOwner(*cleanupRow.TransitionOwner); !ok || reason != CleanupReasonSleepingCleanup || uid != "dep-uid-clean-1" {
		t.Fatalf("ParseCleanupOwner(%q) = (%v, %q, %q), want (true, %q, %q)", *cleanupRow.TransitionOwner, ok, reason, uid, CleanupReasonSleepingCleanup, "dep-uid-clean-1")
	}
	if _, err := store.SleepState.BeginWake(ctx, "gw-sleep-1", "leader-c", 6925, 6995); !errors.As(err, &fenceErr) {
		t.Fatalf("concurrent BeginWake during cleanup expected FenceMismatchError, got %v", err)
	}
	if _, err := store.SleepState.ClaimRecoveryWake(ctx, "gw-sleep-1", SleepStateWaking, cleanupEpoch, "leader-c", 6930, 6995); !errors.As(err, &fenceErr) {
		t.Fatalf("ClaimRecoveryWake must not steal structured cleanup row, got %v", err)
	}
	// AbortWake with WakeModeColdBoot fallback MUST still preserve stored WakeModeColdUpgrade!
	if err := store.SleepState.AbortWake(ctx, "gw-sleep-1", cleanupEpoch, 6940, WakeModeColdBoot, "cleanup done"); err != nil {
		t.Fatalf("AbortWake after cleanup: %v", err)
	}
	afterCleanup, err := store.SleepState.Get(ctx, "gw-sleep-1")
	if err != nil || afterCleanup == nil || afterCleanup.SleepState != SleepStateSleeping || afterCleanup.WakeMode != WakeModeColdUpgrade {
		t.Fatalf("after cleanup AbortWake = %+v err=%v, want sleeping cold_upgrade", afterCleanup, err)
	}

	// ClaimOwnedCleanup transitions a live waking lease owned by expectedOwner into cleanup ownership.
	ownedEpoch, err := store.SleepState.BeginWake(ctx, "gw-sleep-1", "leader-owned", 6945, 7050)
	if err != nil {
		t.Fatalf("BeginWake for ClaimOwnedCleanup: %v", err)
	}
	ownedCleanup := FormatCleanupOwner(CleanupReasonRollback, "dep-uid-owned")
	if _, err := store.SleepState.ClaimOwnedCleanup(ctx, "gw-sleep-1", ownedEpoch, "wrong-owner", ownedCleanup, 6946, 7060); !errors.As(err, &fenceErr) {
		t.Fatalf("ClaimOwnedCleanup wrong owner expected FenceMismatchError, got %v", err)
	}
	if _, err := store.SleepState.ClaimOwnedCleanup(ctx, "gw-sleep-1", ownedEpoch-1, "leader-owned", ownedCleanup, 6946, 7060); !errors.As(err, &fenceErr) {
		t.Fatalf("ClaimOwnedCleanup stale epoch expected FenceMismatchError, got %v", err)
	}
	claimedOwnedEpoch, err := store.SleepState.ClaimOwnedCleanup(ctx, "gw-sleep-1", ownedEpoch, "leader-owned", ownedCleanup, 6946, 7060)
	if err != nil || claimedOwnedEpoch != ownedEpoch+1 {
		t.Fatalf("ClaimOwnedCleanup: epoch=%d err=%v", claimedOwnedEpoch, err)
	}
	if err := store.SleepState.AbortWake(ctx, "gw-sleep-1", claimedOwnedEpoch, 6948, WakeModeColdBoot, "owned cleanup done"); err != nil {
		t.Fatalf("AbortWake after ClaimOwnedCleanup: %v", err)
	}
	backAwakeEpoch, err := store.SleepState.BeginWake(ctx, "gw-sleep-1", "leader-a", 6950, 6999)
	if err != nil {
		t.Fatalf("BeginWake after cleanup AbortWake: %v", err)
	}
	// ClaimRecoveryWake taking over a cold_upgrade waking row must preserve
	// cold_upgrade (not overwrite it with cold_boot) so a subsequent AbortWake
	// keeps cold_upgrade intact.
	recUpgradeEpoch, err := store.SleepState.ClaimRecoveryWake(ctx, "gw-sleep-1", SleepStateWaking, backAwakeEpoch, "leader-b", 6955, 6999)
	if err != nil || recUpgradeEpoch != backAwakeEpoch+1 {
		t.Fatalf("ClaimRecoveryWake on cold_upgrade waking row: epoch=%d err=%v", recUpgradeEpoch, err)
	}
	recUpgradeRow, err := store.SleepState.Get(ctx, "gw-sleep-1")
	if err != nil || recUpgradeRow == nil || recUpgradeRow.SleepState != SleepStateWaking || recUpgradeRow.WakeMode != WakeModeColdUpgrade {
		t.Fatalf("after ClaimRecoveryWake on cold_upgrade = %+v err=%v, want waking cold_upgrade", recUpgradeRow, err)
	}
	if err := store.SleepState.AbortWake(ctx, "gw-sleep-1", recUpgradeEpoch, 6958, recUpgradeRow.WakeMode, "restore failed"); err != nil {
		t.Fatalf("AbortWake preserving cold_upgrade: %v", err)
	}
	afterAbortUpgrade, err := store.SleepState.Get(ctx, "gw-sleep-1")
	if err != nil || afterAbortUpgrade == nil || afterAbortUpgrade.SleepState != SleepStateSleeping || afterAbortUpgrade.WakeMode != WakeModeColdUpgrade {
		t.Fatalf("after AbortWake on cold_upgrade = %+v err=%v, want sleeping cold_upgrade", afterAbortUpgrade, err)
	}
	backAwakeEpoch2, err := store.SleepState.BeginWake(ctx, "gw-sleep-1", "leader-a", 6959, 6999)
	if err != nil {
		t.Fatalf("BeginWake after cold_upgrade abort: %v", err)
	}
	if err := store.SleepState.CommitAwake(ctx, "gw-sleep-1", backAwakeEpoch2, "http://10.4.0.24:3001", 6960); err != nil {
		t.Fatalf("CommitAwake after cleanup test: %v", err)
	}

	// Erasure flow: Commit a snapshot, verify FK ON DELETE RESTRICT, clear snapshot, delete row, delete gateway.
	epoch4, err := store.SleepState.BeginSleepPrep(ctx, "gw-sleep-1", "leader-a", 7000, 7500)
	if err != nil {
		t.Fatalf("BeginSleepPrep 4: %v", err)
	}
	if err := store.SleepState.CommitSleeping(ctx, "gw-sleep-1", epoch4, "ps-final", "sha256:rel2", 2, nil, nil, 7100); err != nil {
		t.Fatalf("CommitSleeping 4: %v", err)
	}
	if _, err := store.Pool().Exec(ctx, Qualify("DELETE FROM $schema.gateways WHERE gateway_id = $1", store.Schema()), "gw-sleep-1"); SQLState(err) != sqlStateForeignKeyViolation {
		t.Fatalf("expected FK ON DELETE RESTRICT violation (23503), got %v", err)
	}
	if err := store.SleepState.ClearSnapshotRef(ctx, "gw-sleep-1"); err != nil {
		t.Fatalf("ClearSnapshotRef: %v", err)
	}
	if err := store.SleepState.DeleteRow(ctx, "gw-sleep-1"); err != nil {
		t.Fatalf("DeleteRow after ClearSnapshotRef: %v", err)
	}
	if err := store.SleepState.DeleteRow(ctx, "gw-sleep-1"); err != nil {
		t.Fatalf("idempotent DeleteRow: %v", err)
	}
	all, err := store.SleepState.List(ctx)
	if err != nil || len(all) != 0 {
		t.Fatalf("List after DeleteRow = %+v err=%v", all, err)
	}
}

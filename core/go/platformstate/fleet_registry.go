package platformstate

import (
	"context"
	"encoding/json"
	"maps"
	"reflect"
	"strings"
	"time"
)

type FleetRegistryRecord struct {
	// WakeAssignment is derived in the same snapshot as the heartbeat, never
	// written back as registry metadata or exposed on the registry wire.
	WakeAssignment          string         `json:"-"`
	IdleAssignmentCurrent   bool           `json:"-"`
	GatewayID               string         `json:"gatewayId"`
	Release                 int            `json:"release"`
	Lifecycle               string         `json:"lifecycle"`
	RetiredAt               *int64         `json:"retiredAt,omitempty"`
	CreatedAt               int64          `json:"createdAt"`
	CreatedByOperationID    *string        `json:"createdByOperationId"`
	Runtime                 *string        `json:"runtime,omitempty"`
	Helm                    map[string]any `json:"helm"`
	Heartbeat               map[string]any `json:"heartbeat"`
	Kubernetes              map[string]any `json:"kubernetes,omitempty"`
	PodReplacements         map[string]any `json:"podReplacements,omitempty"`
	LastError               map[string]any `json:"lastError"`
	VMSpec                  map[string]any `json:"vmSpec,omitempty"`
	VM                      map[string]any `json:"vm,omitempty"`
	VMInstance              map[string]any `json:"vmInstance,omitempty"`
	VMHome                  map[string]any `json:"vmHome,omitempty"`
	VMStopOnPark            map[string]any `json:"vmStopOnPark,omitempty"`
	VMBootRecovery          map[string]any `json:"vmBootRecovery,omitempty"`
	VMPreemption            map[string]any `json:"vmPreemption,omitempty"`
	VMDisk                  map[string]any `json:"vmDisk,omitempty"`
	VMImages                map[string]any `json:"vmImages,omitempty"`
	VMEgress                map[string]any `json:"vmEgress,omitempty"`
	SurgeCrashLoopEvictions map[string]any `json:"surgeCrashLoopEvictions,omitempty"`
	OpenClawHealthyBuild    any            `json:"openclawHealthyBuild,omitempty"`
	Revision                string         `json:"revision"`
}

// VMOwnedBy matches the independently observed VM to its expected tenant.
func (r *FleetRegistryRecord) VMOwnedBy(uid, slug string) bool {
	return r != nil && r.VMInstance["ownerUid"] == uid && r.VMInstance["builderSlug"] == slug
}

type FleetRegistryFence struct {
	Revision     string
	Lifecycles   []string
	HasVMInstID  bool
	VMInstanceID *string
}

var fleetRegistryTable = TableSpec{
	Table:      "fleet_registry",
	Aggregate:  "fleet-registry",
	KeyColumns: []string{"gateway_id"},
	Columns: []ColumnSpec{
		col("gatewayId", ColText),
		col("release", ColInteger),
		col("lifecycle", ColText),
		col("retiredAt", ColBigint),
		col("createdAt", ColBigint),
		col("createdByOperationId", ColText, withNullAsNull()),
		col("runtime", ColText),
		col("helm", ColJSONB),
		col("heartbeat", ColJSONB),
		col("kubernetes", ColJSONB),
		col("podReplacements", ColJSONB),
		col("lastError", ColJSONB),
		col("vmSpec", ColJSONB),
		col("vm", ColJSONB),
		col("vmInstance", ColJSONB),
		col("vmHome", ColJSONB),
		col("vmStopOnPark", ColJSONB),
		col("vmBootRecovery", ColJSONB),
		col("vmPreemption", ColJSONB),
		col("vmDisk", ColJSONB),
		col("vmImages", ColJSONB),
		col("vmEgress", ColJSONB),
		col("surgeCrashLoopEvictions", ColJSONB),
		col("openclawHealthyBuild", ColJSONB),
	},
	ImmutableFields: []string{"gatewayId", "createdAt"},
}

var (
	frColLifecycle    = col("lifecycle", ColText)
	frColVMInstanceID = col("vmInstanceId", ColText, withColumn("vm_instance_id"))
)

func decodeFleetRegistryRow(row map[string]any) (*FleetRegistryRecord, error) {
	gwID, _ := rowString(row, "gateway_id")
	hb, ok := row["heartbeat"].(map[string]any)
	if !ok {
		return nil, &MalformedRecordError{Record: RecordKey{Aggregate: "fleet-registry", Key: gwID}, Detail: "heartbeat is not a map"}
	}
	var rec FleetRegistryRecord
	rec.GatewayID = gwID
	rec.WakeAssignment, _ = rowString(row, "wake_assignment")
	rec.IdleAssignmentCurrent, _ = row["idle_assignment_current"].(bool)
	rec.Release, _ = rowInt(row, "release")
	rec.Lifecycle, _ = rowString(row, "lifecycle")
	if v, ok := rowInt64(row, "retired_at"); ok {
		rec.RetiredAt = &v
	}
	rec.CreatedAt, _ = rowInt64(row, "created_at")
	if v, ok := rowString(row, "created_by_operation_id"); ok {
		rec.CreatedByOperationID = &v
	}
	if v, ok := rowString(row, "runtime"); ok {
		rec.Runtime = &v
	}
	rec.Helm, _ = row["helm"].(map[string]any)
	rec.Heartbeat = hb
	rec.Kubernetes, _ = row["kubernetes"].(map[string]any)
	rec.PodReplacements, _ = row["pod_replacements"].(map[string]any)
	rec.LastError, _ = row["last_error"].(map[string]any)
	rec.VMSpec, _ = row["vm_spec"].(map[string]any)
	rec.VM, _ = row["vm"].(map[string]any)
	rec.VMInstance, _ = row["vm_instance"].(map[string]any)
	rec.VMHome, _ = row["vm_home"].(map[string]any)
	rec.VMStopOnPark, _ = row["vm_stop_on_park"].(map[string]any)
	rec.VMBootRecovery, _ = row["vm_boot_recovery"].(map[string]any)
	rec.VMPreemption, _ = row["vm_preemption"].(map[string]any)
	rec.VMDisk, _ = row["vm_disk"].(map[string]any)
	rec.VMImages, _ = row["vm_images"].(map[string]any)
	rec.VMEgress, _ = row["vm_egress"].(map[string]any)
	rec.SurgeCrashLoopEvictions, _ = row["surge_crash_loop_evictions"].(map[string]any)
	rec.OpenClawHealthyBuild = row["openclaw_healthy_build"]
	rec.Revision = revisionOfRow(row)
	return &rec, nil
}

func fleetRegistryFences(fence *FleetRegistryFence) []FenceCheck {
	if fence == nil {
		return nil
	}
	var checks []FenceCheck
	checks = append(checks, RevisionFence(fence.Revision)...)
	if len(fence.Lifecycles) > 0 {
		vals := make([]any, len(fence.Lifecycles))
		for i, l := range fence.Lifecycles {
			vals[i] = l
		}
		checks = append(checks, OneOfFence("status", frColLifecycle, vals)...)
	}
	if fence.HasVMInstID {
		if fence.VMInstanceID == nil {
			checks = append(checks, EqualsFence("present", frColVMInstanceID, nil)...)
		} else {
			checks = append(checks, EqualsFence("present", frColVMInstanceID, *fence.VMInstanceID)...)
		}
	}
	return checks
}

type FleetRegistryRepo struct {
	session Session
}

// A retained VM keeps its owner metadata after return. Bind each receipt
// to the current assignment and boot, including legacy exemptions. Empty
// and conflicting assignments need a separate boot check at write time.
const wakeBootSQL = `jsonb_build_array(f.vm->'instanceId',f.vm->'startedAt',f.vm->'status')`
const wakeAssignmentSQL = `CASE WHEN f.runtime='gce-vm' THEN (
 SELECT CASE WHEN count(*)=0 THEN ''
 WHEN count(*)=1 AND bool_and(a.uid=f.vm_instance->>'ownerUid' AND a.slug=f.vm_instance->>'builderSlug')
 THEN max(encode(sha256(convert_to(jsonb_build_array(a.gateway_id,a.uid,a.slug,a.epoch,a.created_at,` + wakeBootSQL + `)::text,'UTF8')),'hex'))
 ELSE 'conflict' END
 FROM $schema.gateway_assignments a WHERE a.gateway_id=f.gateway_id
 ) END`

// The boot-specific WakeAssignment changes on suspend and resume. Project
// the stable assignment boundary separately, only for outstanding VM sleeps.
const fleetRead = `SELECT f.*, ` + wakeAssignmentSQL + ` AS wake_assignment,
 CASE WHEN f.runtime='gce-vm' AND f.vm_home ? 'idleSleep' THEN EXISTS (
   SELECT 1 FROM $schema.gateway_assignments a
   WHERE a.gateway_id=f.gateway_id AND a.state='serving'
     AND a.uid=f.vm_home#>>'{idleSleep,uid}' AND a.slug=f.vm_home#>>'{idleSleep,slug}'
     AND a.epoch::text=f.vm_home#>>'{idleSleep,assignmentEpoch}'
     AND a.created_at::text=f.vm_home#>>'{idleSleep,assignedAt}'
 ) ELSE false END AS idle_assignment_current FROM $schema.fleet_registry f`

func (r *FleetRegistryRecord) HasWakeOwner() bool {
	return r.WakeAssignment != "" && r.WakeAssignment != "conflict"
}

// WakeReceiptCurrent distinguishes participating writers from old Fleet
// versions that update lastHeartbeatAt but deep-merge a stale receipt.
func (r *FleetRegistryRecord) WakeReceiptCurrent() bool {
	h := r.Heartbeat
	switch h["coachObservedAt"].(type) {
	case float64, int64:
		return h["coachObservedAt"] == h["lastHeartbeatAt"]
	}
	return false
}

// An unassigned VM has no channel to wait on. A legacy response to an
// explicit probe only exempts its own assignment, not the next owner.
func (r *FleetRegistryRecord) WakeGateActive() bool {
	// A legacy poll can update lastHeartbeatAt during a leader handover.
	// It cannot clear an explicit pending receipt for this owner and boot.
	// WakeAssignment includes the VM identity, start time and owner epoch.
	if boot, ok := rowInt64(r.Heartbeat, "coachReadyForBoot"); ok && boot == 0 && r.WakeOwnerMatches() {
		return true
	}
	return r.WakeAssignment != "" && r.WakeReceiptCurrent() && (!r.WakeOwnerMatches() || r.Heartbeat["coachReadyForBoot"] != nil)
}

// ParkUnsettled reports a park the controller has not finished or cancelled.
// The VM may already be suspended, so its recorded boot proves nothing yet.
// A return move holds the same fields after its owner is served elsewhere.
func (r *FleetRegistryRecord) ParkUnsettled() bool {
	return r.VMHome["idleSleep"] != nil || r.VMHome["parkRequestedAt"] != nil && r.VMHome["returnOperationId"] == nil
}

// ServerNowMillis samples the database clock used by ServerNowMarker.
func (r *FleetRegistryRepo) ServerNowMillis(ctx context.Context) (int64, error) {
	return ServerNowMillis(ctx, r.session)
}

// WithIdleVMOwner holds the current owner, assignment and lease through
// one bounded supervisor RPC. Never retry the RPC inside the transaction.
// Leave the VM registry writable for inbound wake requests and heartbeats.
// The explicit row locks protect ownership. READ COMMITTED avoids delaying
// unrelated serializable, deferrable readers for the duration of the RPC.
// NO KEY UPDATE serializes lifecycle calls but permits webhook FK checks.
func (s *Store) WithIdleVMOwner(ctx context.Context, id, uid string, run func(*Store) error) error {
	return s.Transaction(ctx, TransactionOptions{Label: "fleetRegistry.idleVMOwner", readCommitted: true, MaxAttempts: 1, IdleInTxSessionTimeout: "40s"}, func(tx *Store) error {
		var locked bool
		err := tx.FleetRegistry.session.QueryRow(ctx, "fleetRegistry.lockIdleVMOwner", `
			SELECT true FROM $schema.gateways g
			JOIN $schema.gateway_assignments a ON a.gateway_id=g.gateway_id
			JOIN $schema.users u ON u.uid=a.uid
			WHERE g.gateway_id=$1 AND a.uid=$2
			FOR NO KEY UPDATE OF g NOWAIT FOR SHARE OF a,u NOWAIT`, id, uid).Scan(&locked)
		if err != nil {
			return err
		}
		return run(tx)
	})
}

// RequestIdleVMWake records activity only for enrolled VM guests. A post
// racing a checkpoint must survive the handoff between prepare and suspend.
// Include recent activity that predates the claim, but never move a replay
// boundary after a supervisor may have accepted it. An operator pause has no
// idleSleep receipt, so it never causes a start.
func (r *FleetRegistryRepo) RequestIdleVMWake(ctx context.Context, gatewayID string, nowMs int64) error {
	if strings.TrimSpace(gatewayID) == "" || nowMs <= 0 {
		return &MalformedRecordError{Record: RecordKey{Aggregate: "fleet-registry", Key: gatewayID}, Detail: "gatewayId and wake timestamp required"}
	}
	_, err := r.session.Exec(ctx, "fleetRegistry.requestIdleVMWake", RecordKey{Aggregate: "fleet-registry", Key: gatewayID},
		`UPDATE $schema.fleet_registry
        SET vm_home = jsonb_set(
          CASE WHEN jsonb_typeof(vm_home->'idleSleep')='object'
            THEN jsonb_set(vm_home,'{idleSleep}', (vm_home->'idleSleep') ||
              jsonb_build_object('wakeRequestedAt', COALESCE((vm_home#>>'{idleSleep,wakeRequestedAt}')::bigint,$2::bigint)) ||
              CASE WHEN vm_home#>>'{idleSleep,wakeDispatch}' IS NULL AND $2::bigint < (vm_home#>>'{idleSleep,eventFromMs}')::bigint
                THEN jsonb_build_object('eventFromMs',$2::bigint) ELSE '{}'::jsonb END)
            ELSE vm_home END,
          '{idleActivityAt}',to_jsonb(GREATEST((vm_home->>'idleActivityAt')::bigint, $2::bigint)))
        WHERE gateway_id=$1::text AND runtime='gce-vm' AND (vm_home ? 'idleActivityAt' OR jsonb_typeof(vm_home->'idleSleep')='object')
          AND COALESCE((vm_home#>>'{idleSleep,activityFromMs}')::bigint, (vm_home#>>'{idleSleep,eventFromMs}')::bigint, (vm_home#>>'{idleSleep,epoch}')::bigint, 0) <= $2::bigint`, gatewayID, nowMs)
	return err
}

// IdleCoachPending keeps a disconnected guest off the route after its
// allocation disappears. Unlike an active sleep receipt it never blocks a
// new lease or migration. The same owner on the same instance must complete
// recovery. A replacement owner needs a fresh Coach observation.
func (r *FleetRegistryRecord) IdleCoachPending() bool {
	pending, _ := r.VMHome["idleDisconnected"].(map[string]any)
	if pending == nil || pending["instanceId"] != r.VM["instanceId"] {
		return false
	}
	if pending["uid"] != nil && pending["uid"] == r.VMInstance["ownerUid"] && pending["slug"] == r.VMInstance["builderSlug"] {
		return true
	}
	since, _ := rowInt64(pending, "at")
	at, _ := rowInt64(r.Heartbeat, "coachObservedAt")
	boot, _ := rowInt64(r.VM, "startedAt")
	ready, _ := rowInt64(r.Heartbeat, "coachReadyForBoot")
	return !r.WakeOwnerMatches() || !r.WakeReceiptCurrent() || at <= since || boot <= 0 || ready != boot
}

func (r *FleetRegistryRecord) WakeOwnerMatches() bool {
	return r.HasWakeOwner() && r.Heartbeat["coachAssignment"] == r.WakeAssignment
}

func (r *FleetRegistryRepo) Get(ctx context.Context, gatewayID string) (*FleetRegistryRecord, error) {
	rows, err := SelectRecords(ctx, r.session, "fleetRegistry.get", fleetRead+" WHERE gateway_id=$1::text", gatewayID)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return decodeFleetRegistryRow(rows[0])
}

func (r *FleetRegistryRepo) GetMany(ctx context.Context, gatewayIDs []string) (map[string]FleetRegistryRecord, error) {
	out := make(map[string]FleetRegistryRecord)
	if len(gatewayIDs) == 0 {
		return out, nil
	}
	rows, err := SelectRecords(ctx, r.session, "fleetRegistry.getMany", fleetRead+" WHERE gateway_id = ANY($1::text[]) ORDER BY gateway_id", gatewayIDs)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		rec, err := decodeFleetRegistryRow(row)
		if err != nil {
			return nil, err
		}
		out[rec.GatewayID] = *rec
	}
	return out, nil
}

func (r *FleetRegistryRepo) List(ctx context.Context, runtimeFilter string) ([]FleetRegistryRecord, error) {
	var rows []map[string]any
	var err error
	if runtimeFilter == "" {
		rows, err = SelectRecords(ctx, r.session, "fleetRegistry.list", fleetRead+" ORDER BY gateway_id")
	} else {
		rows, err = SelectRecords(ctx, r.session, "fleetRegistry.list", fleetRead+" WHERE runtime = $1::text ORDER BY gateway_id", runtimeFilter)
	}
	return decodeFleetRows(rows, err)
}

func (r *FleetRegistryRepo) ListNativeReturnHolds(ctx context.Context) ([]FleetRegistryRecord, error) {
	return decodeFleetRows(SelectRecords(ctx, r.session, "fleetRegistry.listNativeReturnHolds", fleetRead+" WHERE runtime='gce-vm' AND vm_home->>'returnOperationId' <> '' ORDER BY gateway_id"))
}

func decodeFleetRows(rows []map[string]any, err error) ([]FleetRegistryRecord, error) {
	if err != nil {
		return nil, err
	}
	out := make([]FleetRegistryRecord, 0, len(rows))
	for _, row := range rows {
		rec, err := decodeFleetRegistryRow(row)
		if err != nil {
			return nil, err
		}
		out = append(out, *rec)
	}
	return out, nil
}

func (r *FleetRegistryRepo) FindByVMInstanceID(ctx context.Context, instanceID string) (*FleetRegistryRecord, error) {
	rows, err := SelectRecords(ctx, r.session, "fleetRegistry.findByVmInstanceId", fleetRead+" WHERE vm_instance_id = $1::text", instanceID)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return decodeFleetRegistryRow(rows[0])
}

func (r *FleetRegistryRepo) Create(ctx context.Context, record map[string]any) error {
	return InsertRecord(ctx, r.session, "fleetRegistry.create", fleetRegistryTable, record, false)
}

func (r *FleetRegistryRepo) Upsert(ctx context.Context, gatewayID string, initial, patch map[string]any) error {
	if initGW, _ := initial["gatewayId"].(string); initGW != gatewayID {
		return &MalformedRecordError{Record: RecordKey{Aggregate: "fleet-registry", Key: gatewayID}, Detail: "initial record names mismatched gateway"}
	}
	_, err := UpsertRecord(ctx, r.session, "fleetRegistry.upsert", fleetRegistryTable, initial, patch)
	return err
}

func (r *FleetRegistryRepo) Patch(ctx context.Context, gatewayID string, patch map[string]any, fence *FleetRegistryFence) error {
	return UpdateRecord(ctx, r.session, "fleetRegistry.patch", RecordTarget{Table: fleetRegistryTable, Key: []any{gatewayID}}, patch, fleetRegistryFences(fence))
}

func (r *FleetRegistryRepo) RecordHeartbeat(ctx context.Context, gatewayID string, heartbeat map[string]any) error {
	if _, gated := heartbeat["coachReadyForBoot"]; gated {
		return &MalformedRecordError{Record: RecordKey{Aggregate: "fleet-registry", Key: gatewayID}, Detail: "missing wake observation"}
	}
	return r.writeHeartbeat(ctx, gatewayID, heartbeat, nil)
}

func (r *FleetRegistryRepo) writeHeartbeat(ctx context.Context, gatewayID string, heartbeat map[string]any, after *map[string]any) error {
	raw, err := json.Marshal(heartbeat)
	if err != nil {
		return err
	}
	key := RecordKey{Aggregate: "fleet-registry", Key: gatewayID}
	const update = `WITH stamp AS MATERIALIZED (SELECT $schema.now_ms() AS ms)
		 UPDATE $schema.fleet_registry
		 SET heartbeat = $schema.jsonb_merge_deep(heartbeat, $1::jsonb
		   || jsonb_build_object('lastHeartbeatAt', stamp.ms)
		   || CASE WHEN $1::jsonb ? 'emptyPrelaunchRoster' THEN jsonb_build_object('prelaunchObservedAt', stamp.ms) ELSE '{}'::jsonb END
		   || CASE WHEN $1::jsonb ? 'coachReadyForBoot' THEN jsonb_build_object('coachObservedAt', stamp.ms) ELSE '{}'::jsonb END)
		 FROM stamp WHERE gateway_id = $2::text`
	if after != nil {
		// The gated caller holds the registry row lock. Return the actual
		// deep-merged heartbeat, including any fields the report omitted.
		err := r.session.QueryRow(ctx, "fleetRegistry.recordHeartbeat", update+" RETURNING heartbeat", string(raw), gatewayID).Scan(after)
		return TranslateWriteError(err, key)
	}
	tag, err := r.session.Exec(ctx, "fleetRegistry.recordHeartbeat", key, update, string(raw), gatewayID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return &MissingRecordError{Record: key}
	}
	return nil
}

// WakeGeneration identifies one mount, including the time before its first
// confirmation. The initial boot and assignment fingerprint is stable across
// polls. Each unmount rotates it to a unique registry revision.
func (r *FleetRegistryRecord) WakeGeneration() string {
	if !r.HasWakeOwner() {
		return ""
	}
	if generation, _ := r.Heartbeat["coachGeneration"].(string); generation != "" && r.WakeOwnerMatches() {
		return generation
	}
	return r.WakeAssignment
}

// Lock the registry before inspecting ownership. The gateway lock excludes
// inserts through the assignment FK, including when the roster is empty.
// Never wait for a second lock behind a migration holding them in reverse.
func (r *FleetRegistryRepo) lockWakeTarget(ctx context.Context, id string) (bool, error) {
	for _, query := range []string{
		"SELECT 1 FROM $schema.fleet_registry WHERE gateway_id=$1 FOR UPDATE",
		"SELECT 1 FROM $schema.gateways WHERE gateway_id=$1 FOR UPDATE NOWAIT",
	} {
		tag, err := r.session.ExecRaw(ctx, query, id)
		if err != nil || tag.RowsAffected() != 1 {
			return false, err
		}
	}
	_, err := r.session.ExecRaw(ctx, "SELECT 1 FROM $schema.gateway_assignments WHERE gateway_id=$1 FOR SHARE NOWAIT", id)
	return err == nil, err
}

// WakeHeartbeatWrite describes the committed transition under the registry
// lock. Skipped names why a report was not recorded. It then has no transition.
type WakeHeartbeatWrite struct {
	Before, After  map[string]any
	Skipped        string
	RevocationOnly bool // A replay revoked Coach readiness but kept a newer health observation.
}

// The config endpoint rewrites configStatus on its own schedule, and no
// heartbeat report carries it. It says nothing about the order of two polls.
func sameWakeObservation(a, b map[string]any) bool {
	a, b = maps.Clone(a), maps.Clone(b)
	delete(a, "configStatus")
	delete(b, "configStatus")
	return maps.EqualFunc(a, b, func(x, y any) bool { return reflect.DeepEqual(x, y) })
}

// RecordWakeHeartbeat reads the assignment in a fresh statement after the
// lock wait. If an unmount overlaps confirmation, the observation order is
// unknown. Revoke only that mount, preserving newer health and timestamps.
func (s *Store) RecordWakeHeartbeat(ctx context.Context, observed FleetRegistryRecord, report map[string]any) (*WakeHeartbeatWrite, error) {
	var written *WakeHeartbeatWrite
	id := observed.GatewayID
	mounted, ok := report["mountedCustomers"].([]any)
	unmounted := ok && len(mounted) == 0 && report["coachReadyForBoot"] == float64(0)
	// An initial marker can conflict with a different first marker
	// committed while this poll was in flight. Retry either change.
	previousMount, _ := observed.Heartbeat["coachMount"].(string)
	if !observed.WakeOwnerMatches() {
		previousMount = "" // A marker from an earlier boot or owner is not our starting mount.
	}
	nextMount, _ := report["coachMount"].(string)
	mayRevoke := unmounted || previousMount != nextMount
	invalidatePrelaunch := report["emptyPrelaunchRoster"] == false && observed.WakeAssignment == ""
	retryConflict := mayRevoke || invalidatePrelaunch
	if _, bounded := ctx.Deadline(); retryConflict && !bounded {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, DefaultRetryBudget)
		defer cancel()
	}
	write := func(tx *Store) error {
		written = &WakeHeartbeatWrite{Skipped: "gateway missing"}
		r := tx.FleetRegistry
		if locked, err := r.lockWakeTarget(ctx, id); err != nil || !locked {
			return err
		}
		live, err := r.Get(ctx, id)
		if err != nil || live == nil {
			return err
		}
		if live.Runtime == nil || *live.Runtime != "gce-vm" {
			written.Skipped = "gateway is not a VM"
			return nil
		}
		for _, key := range []string{"instanceId", "startedAt", "status"} {
			if !reflect.DeepEqual(live.VM[key], observed.VM[key]) {
				written.Skipped = "VM changed"
				return nil
			}
		}
		if live.WakeAssignment != observed.WakeAssignment {
			written.Skipped = "assignment changed"
			return nil
		}
		// Only a probe started in this generation can make it ready. Compare
		// against the locked marker, including when both polls began empty.
		// A missing marker on a delayed timeout is not a new mount.
		liveMount, _ := live.Heartbeat["coachMount"].(string)
		revoke := unmounted || mayRevoke && live.WakeOwnerMatches() && liveMount != "" && liveMount != nextMount
		generation := observed.WakeGeneration()
		if !sameWakeObservation(live.Heartbeat, observed.Heartbeat) {
			// Overlapping polls cannot establish the order of a guest
			// becoming occupied and an empty observation. Withdraw only the
			// vacancy proof. Preserve newer health, timestamps and config.
			// Even an already negative row can have a newer empty poll
			// in flight. Invalidate that snapshot with a distinct generation.
			if invalidatePrelaunch {
				h := maps.Clone(live.Heartbeat)
				h["emptyPrelaunchRoster"] = false
				h["prelaunchGeneration"] = live.Revision
				written.Skipped = "heartbeat changed"
				return r.Patch(ctx, id, map[string]any{"heartbeat": h}, nil)
			}
			if !revoke || generation == "" || generation != live.WakeGeneration() || !live.WakeOwnerMatches() {
				written.Skipped = "heartbeat changed"
				return nil
			}
			h := maps.Clone(live.Heartbeat)
			h["mountedCustomers"], h["coachMount"] = mounted, nextMount
			h["coachReadyForBoot"], h["coachGeneration"] = float64(0), live.Revision
			written = &WakeHeartbeatWrite{Before: live.Heartbeat, After: h, RevocationOnly: true}
			return r.Patch(ctx, id, map[string]any{"heartbeat": h}, nil)
		}
		h := maps.Clone(report)
		if revoke {
			generation = live.Revision
			h["coachReadyForBoot"] = float64(0)
		}
		// Before assignment every older gated writer sets coachGeneration
		// to "". Pair it with this report to distinguish those writes even
		// when they land in the same millisecond as an empty observation.
		if invalidatePrelaunch {
			h["prelaunchGeneration"] = live.Revision
		} else if !revoke && live.WakeAssignment == "" && h["emptyPrelaunchRoster"] == true {
			generation = live.Revision
			h["prelaunchGeneration"] = generation
		}
		h["coachGeneration"] = generation
		written = &WakeHeartbeatWrite{Before: live.Heartbeat}
		return r.writeHeartbeat(ctx, id, h, &written.After)
	}
	opts := TransactionOptions{Label: "fleetRegistry.wakeHeartbeat", readCommitted: true}
	for attempt := 1; ; attempt++ {
		err := s.Transaction(ctx, opts, write)
		if err == nil {
			return written, nil
		}
		if SQLState(err) != sqlStateLockNotAvailable {
			return nil, err
		}
		if !retryConflict {
			return &WakeHeartbeatWrite{Skipped: "gateway locked"}, nil
		}
		// An unmount may be observable for only one poll. Release every
		// lock before retrying with the original boot and mount fences.
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(contentionBackoff(s.retry, attempt)):
		}
	}
}

func (r *FleetRegistryRepo) Delete(ctx context.Context, gatewayID string) error {
	return DeleteRecord(ctx, r.session, "fleetRegistry.delete", RecordTarget{Table: fleetRegistryTable, Key: []any{gatewayID}}, nil)
}

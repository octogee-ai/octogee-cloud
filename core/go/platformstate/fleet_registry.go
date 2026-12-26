package platformstate

import (
	"context"
	"encoding/json"
)

type FleetRegistryRecord struct {
	// WakeAssignment is derived in the same snapshot as the heartbeat, never
	// written back as registry metadata or exposed on the registry wire.
	WakeAssignment          string         `json:"-"`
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
const fleetRead = `SELECT f.*, ` + wakeAssignmentSQL + ` AS wake_assignment FROM $schema.fleet_registry f`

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
	return r.WakeAssignment != "" && r.WakeReceiptCurrent() && (!r.WakeOwnerMatches() || r.Heartbeat["coachReadyForBoot"] != nil)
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
	_, err := r.RecordHeartbeatIfCurrent(ctx, gatewayID, heartbeat, nil)
	return err
}

// RecordHeartbeatIfCurrent fences every wake observation against the boot
// and assignment captured before polling. A late negative probe cannot
// replace a newer sample. Only loss of an already confirmed mount may
// supersede a refresh of that confirmation. In that case invalidate just
// the mount and receipt, retaining the newer health, version and timestamp.
func (r *FleetRegistryRepo) RecordHeartbeatIfCurrent(ctx context.Context, gatewayID string, heartbeat map[string]any, observed *FleetRegistryRecord) (bool, error) {
	raw, err := json.Marshal(heartbeat)
	if err != nil {
		return false, err
	}
	var expected any
	if _, gated := heartbeat["coachReadyForBoot"]; gated {
		if observed == nil || observed.GatewayID != gatewayID {
			return false, &MalformedRecordError{Record: RecordKey{Aggregate: "fleet-registry", Key: gatewayID}, Detail: "missing wake observation"}
		}
		fence := map[string]any{
			"assignment": observed.WakeAssignment,
			"heartbeat":  observed.Heartbeat,
			"boot":       []any{observed.VM["instanceId"], observed.VM["startedAt"], observed.VM["status"]},
		}
		mounted, ok := heartbeat["mountedCustomers"].([]any)
		if ok && len(mounted) == 0 && heartbeat["coachReadyForBoot"] == float64(0) &&
			observed.WakeReceiptCurrent() && observed.WakeOwnerMatches() {
			if boot, ok := observed.Heartbeat["coachReadyForBoot"].(float64); ok && boot > 0 && boot == observed.VM["startedAt"] {
				fence["unmountedBoot"] = boot
			}
		}
		prior, err := json.Marshal(fence)
		if err != nil {
			return false, err
		}
		expected = string(prior)
	}
	key := RecordKey{Aggregate: "fleet-registry", Key: gatewayID}
	tag, err := r.session.Exec(
		ctx, "fleetRegistry.recordHeartbeat", key,
		`WITH stamp AS MATERIALIZED (SELECT $schema.now_ms() AS ms)
		 UPDATE $schema.fleet_registry f
		 SET heartbeat = CASE WHEN $3::jsonb IS NOT NULL AND f.heartbeat <> ($3::jsonb->'heartbeat')
		   THEN f.heartbeat || '{"coachReadyForBoot":0,"mountedCustomers":[]}'::jsonb
		   ELSE $schema.jsonb_merge_deep(f.heartbeat, $1::jsonb
		     || jsonb_build_object('lastHeartbeatAt', stamp.ms)
		     || CASE WHEN $1::jsonb ? 'coachReadyForBoot' THEN jsonb_build_object('coachObservedAt', stamp.ms) ELSE '{}'::jsonb END)
		   END
		 FROM stamp WHERE f.gateway_id = $2::text AND ($3::jsonb IS NULL OR (
		   (`+wakeAssignmentSQL+`) = ($3::jsonb->>'assignment')
		   AND `+wakeBootSQL+` = ($3::jsonb->'boot')
		   AND (f.heartbeat = ($3::jsonb->'heartbeat') OR (
		     ($3::jsonb->'unmountedBoot') = (f.heartbeat->'coachReadyForBoot')
		     AND (f.heartbeat->'coachObservedAt') = (f.heartbeat->'lastHeartbeatAt')
		     AND (f.heartbeat->>'coachAssignment') = ($3::jsonb->>'assignment')))))
		 RETURNING revision`,
		string(raw), gatewayID, expected,
	)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 && expected == nil {
		return false, &MissingRecordError{Record: key}
	}
	return tag.RowsAffected() != 0, nil
}

func (r *FleetRegistryRepo) Delete(ctx context.Context, gatewayID string) error {
	return DeleteRecord(ctx, r.session, "fleetRegistry.delete", RecordTarget{Table: fleetRegistryTable, Key: []any{gatewayID}}, nil)
}

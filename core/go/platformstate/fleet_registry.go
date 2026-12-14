package platformstate

import (
	"context"
	"encoding/json"
)

type FleetRegistryRecord struct {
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

func (r *FleetRegistryRepo) Get(ctx context.Context, gatewayID string) (*FleetRegistryRecord, error) {
	row, err := SelectByKey(ctx, r.session, "fleetRegistry.get", RecordTarget{Table: fleetRegistryTable, Key: []any{gatewayID}})
	if err != nil || row == nil {
		return nil, err
	}
	return decodeFleetRegistryRow(row)
}

func (r *FleetRegistryRepo) GetMany(ctx context.Context, gatewayIDs []string) (map[string]FleetRegistryRecord, error) {
	out := make(map[string]FleetRegistryRecord)
	if len(gatewayIDs) == 0 {
		return out, nil
	}
	rows, err := SelectRecords(ctx, r.session, "fleetRegistry.getMany", "SELECT * FROM $schema.fleet_registry WHERE gateway_id = ANY($1::text[]) ORDER BY gateway_id", gatewayIDs)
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
		rows, err = SelectRecords(ctx, r.session, "fleetRegistry.list", "SELECT * FROM $schema.fleet_registry ORDER BY gateway_id")
	} else {
		rows, err = SelectRecords(ctx, r.session, "fleetRegistry.list", "SELECT * FROM $schema.fleet_registry WHERE runtime = $1::text ORDER BY gateway_id", runtimeFilter)
	}
	return decodeFleetRows(rows, err)
}

func (r *FleetRegistryRepo) ListNativeReturnHolds(ctx context.Context) ([]FleetRegistryRecord, error) {
	return decodeFleetRows(SelectRecords(ctx, r.session, "fleetRegistry.listNativeReturnHolds", "SELECT * FROM $schema.fleet_registry WHERE runtime='gce-vm' AND vm_home->>'returnOperationId' <> '' ORDER BY gateway_id"))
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
	rows, err := SelectRecords(ctx, r.session, "fleetRegistry.findByVmInstanceId", "SELECT * FROM $schema.fleet_registry WHERE vm_instance_id = $1::text", instanceID)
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
	raw, err := json.Marshal(heartbeat)
	if err != nil {
		return err
	}
	key := RecordKey{Aggregate: "fleet-registry", Key: gatewayID}
	tag, err := r.session.Exec(
		ctx, "fleetRegistry.recordHeartbeat", key,
		`UPDATE $schema.fleet_registry
		 SET heartbeat = $schema.jsonb_merge_deep(heartbeat, $1::jsonb || jsonb_build_object('lastHeartbeatAt', $schema.now_ms()))
		 WHERE gateway_id = $2::text RETURNING revision`,
		string(raw), gatewayID,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return &MissingRecordError{Record: key}
	}
	return nil
}

func (r *FleetRegistryRepo) Delete(ctx context.Context, gatewayID string) error {
	return DeleteRecord(ctx, r.session, "fleetRegistry.delete", RecordTarget{Table: fleetRegistryTable, Key: []any{gatewayID}}, nil)
}

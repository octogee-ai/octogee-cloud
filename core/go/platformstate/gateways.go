package platformstate

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
)

type GatewayLastError struct {
	Slug    *string `json:"slug"`
	Message string  `json:"message"`
	At      int64   `json:"at"`
}

type GatewayConfigBackfill struct {
	SourceRelease     int    `json:"sourceRelease"`
	SourcePayloadHash string `json:"sourcePayloadHash"`
	At                int64  `json:"at"`
}

type IsolatedGatewayAllocation struct {
	Kind             string `json:"kind"`
	SchemaVersion    int    `json:"schemaVersion"`
	LeaseID          string `json:"leaseId"`
	Generation       int    `json:"generation"`
	ClaimedByUID     string `json:"claimedByUid"`
	EphemeralHomeGiB *int   `json:"ephemeralHomeGiB,omitempty"`
}

type GatewayRoot struct {
	GatewayID                       string                     `json:"gatewayId"`
	CreatedAt                       int64                      `json:"createdAt"`
	CreatedBy                       string                     `json:"createdBy"`
	UpdatedAt                       int64                      `json:"updatedAt"`
	UpdatedBy                       string                     `json:"updatedBy"`
	LatestRelease                   int                        `json:"latestRelease"`
	DesiredRelease                  int                        `json:"desiredRelease"`
	LiveRelease                     *int                       `json:"liveRelease"`
	DesiredStatus                   string                     `json:"desiredStatus"`
	RetireAfter                     *int64                     `json:"retireAfter,omitempty"`
	RetirementVersion               *int                       `json:"retirementVersion,omitempty"`
	RetirementClaim                 map[string]any             `json:"retirementClaim,omitempty"`
	RuntimeRestartFence             map[string]any             `json:"runtimeRestartFence,omitempty"`
	ConfigSchemaVersion             int                        `json:"configSchemaVersion"`
	Profile                         *string                    `json:"profile"`
	GatewayClass                    string                     `json:"gatewayClass"`
	ImageProfile                    string                     `json:"imageProfile"`
	SizingTier                      *string                    `json:"sizingTier"`
	SizingProfile                   *string                    `json:"sizingProfile,omitempty"`
	GCPProject                      *string                    `json:"gcpProject"`
	GatewayContainerSecurityContext map[string]any             `json:"gatewayContainerSecurityContext"`
	ServiceAccountName              *string                    `json:"serviceAccountName"`
	ServiceAccount                  map[string]any             `json:"serviceAccount"`
	BuilderAccess                   map[string]any             `json:"builderAccess"`
	OwnerUID                        *string                    `json:"ownerUid"`
	BuilderSlug                     *string                    `json:"builderSlug"`
	ModelBrokerLimits               map[string]any             `json:"modelBrokerLimits"`
	AgentStoreShardID               *string                    `json:"agentStoreShardId,omitempty"`
	Allocation                      *IsolatedGatewayAllocation `json:"allocation,omitempty"`
	LastError                       *GatewayLastError          `json:"lastError,omitempty"`
	LastPreStopFlush                map[string]any             `json:"lastPreStopFlush,omitempty"`
	EphemeralWriter                 map[string]any             `json:"ephemeralWriter,omitempty"`
	ConfigBackfill                  *GatewayConfigBackfill     `json:"configBackfill,omitempty"`
	TurnCapabilityPublicKey         *string                    `json:"turnCapabilityPublicKey,omitempty"`
	TurnCapabilityKeyID             *string                    `json:"turnCapabilityKeyId,omitempty"`
	Revision                        string                     `json:"revision"`
}

type GatewayRootFence struct {
	Revision             string
	UpdatedAt            *int64
	LatestRelease        *int
	HasRetirementVersion bool
	RetirementVersion    *int
	DesiredStatuses      []string
	HasAllocGeneration   bool
	AllocationGeneration *int
	LastErrorSlug        *string
}

type GatewayRootFilter struct {
	GatewayClass      string
	OwnerUID          string
	AgentStoreShardID string
}

type GatewayRelease struct {
	GatewayID     string         `json:"gatewayId"`
	Release       int            `json:"release"`
	CreatedAt     int64          `json:"createdAt"`
	CreatedBy     string         `json:"createdBy"`
	SourceRelease *int           `json:"sourceRelease"`
	Note          *string        `json:"note"`
	PayloadHash   string         `json:"payloadHash"`
	Payload       map[string]any `json:"payload"`
}

type AppendGatewayReleaseInput struct {
	GatewayID             string
	ExpectedLatestRelease int
	CreatedAt             int64
	CreatedBy             string
	SourceRelease         *int
	Note                  *string
	Payload               map[string]any
	PayloadHash           string
	Activate              bool
	UpdatedBy             string
}

type GatewayAssignment struct {
	GatewayID                  string           `json:"gatewayId"`
	UID                        string           `json:"uid"`
	Slug                       string           `json:"slug"`
	Source                     string           `json:"source"`
	State                      string           `json:"state"`
	Epoch                      int              `json:"epoch"`
	CreatedAt                  int64            `json:"createdAt"`
	UpdatedAt                  int64            `json:"updatedAt"`
	UpdatedByOperationID       *string          `json:"updatedByOperationId"`
	HandoffProgress            []map[string]any `json:"handoffProgress,omitempty"`
	SharedSurgeForwardRecovery map[string]any   `json:"sharedSurgeForwardRecovery,omitempty"`
	Revision                   string           `json:"revision"`
}

type GatewayAssignmentFence struct {
	Revision  string
	Epoch     *int
	UpdatedAt *int64
	States    []string
}

var gatewaysTable = TableSpec{
	Table:      "gateways",
	Aggregate:  "gateway",
	KeyColumns: []string{"gateway_id"},
	Columns: []ColumnSpec{
		col("gatewayId", ColText),
		col("createdAt", ColBigint),
		col("createdBy", ColText),
		col("updatedAt", ColBigint),
		col("updatedBy", ColText),
		col("latestRelease", ColInteger),
		col("desiredRelease", ColInteger),
		col("liveRelease", ColInteger, withNullAsNull()),
		col("desiredStatus", ColText),
		col("retireAfter", ColBigint),
		col("retirementVersion", ColInteger),
		col("retirementClaim", ColJSONB),
		col("runtimeRestartFence", ColJSONB),
		col("configSchemaVersion", ColInteger),
		col("profile", ColText, withNullAsNull()),
		col("gatewayClass", ColText),
		col("imageProfile", ColText),
		col("sizingTier", ColText, withNullAsNull()),
		col("sizingProfile", ColText),
		col("gcpProject", ColText, withNullAsNull()),
		col("gatewayContainerSecurityContext", ColJSONB, withNullAsNull()),
		col("serviceAccountName", ColText, withNullAsNull()),
		col("serviceAccount", ColJSONB, withNullAsNull()),
		col("builderAccess", ColJSONB, withColumn("user_access"), withNullAsNull()),
		col("ownerUid", ColText, withNullAsNull()),
		col("builderSlug", ColText, withColumn("user_slug"), withNullAsNull()),
		col("modelBrokerLimits", ColJSONB, withNullAsNull()),
		col("agentStoreShardId", ColText),
		col("allocationLeaseId", ColText),
		col("allocationGeneration", ColInteger),
		col("allocationClaimedByUid", ColText),
		col("allocationEphemeralHomeGiB", ColInteger, withColumn("allocation_ephemeral_home_gib")),
		col("lastError", ColJSONB),
		col("lastPreStopFlush", ColJSONB),
		col("ephemeralWriter", ColJSONB),
		col("configBackfill", ColJSONB),
	},
	ImmutableFields: []string{"gatewayId", "createdAt", "createdBy", "latestRelease"},
}

var releaseAppendTable = TableSpec{
	Table:           gatewaysTable.Table,
	Aggregate:       gatewaysTable.Aggregate,
	KeyColumns:      gatewaysTable.KeyColumns,
	Columns:         gatewaysTable.Columns,
	ImmutableFields: []string{"gatewayId", "createdAt", "createdBy"},
}

var gatewayReleasesTable = TableSpec{
	Table:      "gateway_releases",
	Aggregate:  "gateway-release",
	KeyColumns: []string{"gateway_id", "release"},
	Columns: []ColumnSpec{
		col("gatewayId", ColText),
		col("release", ColInteger),
		col("createdAt", ColBigint),
		col("createdBy", ColText),
		col("sourceRelease", ColInteger, withNullAsNull()),
		col("note", ColText, withNullAsNull()),
		col("payloadHash", ColText),
		col("payload", ColJSONB),
	},
}

var gatewayAssignmentsTable = TableSpec{
	Table:      "gateway_assignments",
	Aggregate:  "gateway-assignment",
	KeyColumns: []string{"gateway_id", "uid"},
	Columns: []ColumnSpec{
		col("gatewayId", ColText),
		col("uid", ColText),
		col("slug", ColText),
		col("source", ColText),
		col("state", ColText),
		col("epoch", ColInteger),
		col("createdAt", ColBigint),
		col("updatedAt", ColBigint),
		col("updatedByOperationId", ColText, withNullAsNull()),
		col("handoffProgress", ColJSONB),
		col("sharedSurgeForwardRecovery", ColJSONB),
	},
	ImmutableFields: []string{"gatewayId", "uid", "createdAt"},
}

var gatewayVMRuntimeTable = TableSpec{
	Table:      "gateway_vm_runtime",
	Aggregate:  "gateway-vm-runtime",
	KeyColumns: []string{"gateway_id"},
	Columns: []ColumnSpec{
		col("gatewayId", ColText),
		col("bundle", ColJSONB),
	},
}

type GatewayTurnCapabilityKey struct {
	GatewayID    string `json:"gatewayId"`
	KID          string `json:"kid"`
	PublicKeyPEM string `json:"publicKeyPem"`
	UpdatedAt    int64  `json:"updatedAt"`
	Revision     string `json:"revision"`
}

var gatewayTurnCapabilityKeysTable = TableSpec{
	Table:      "gateway_turn_capability_keys",
	Aggregate:  "gateway",
	KeyColumns: []string{"gateway_id"},
	Columns: []ColumnSpec{
		col("gatewayId", ColText),
		col("kid", ColText),
		col("publicKeyPem", ColText),
		col("updatedAt", ColBigint),
	},
}

var (
	gwColUpdatedAt         = col("updatedAt", ColBigint)
	gwColLatestRelease     = col("latestRelease", ColInteger)
	gwColRetirementVersion = col("retirementVersion", ColInteger)
	gwColDesiredStatus     = col("desiredStatus", ColText)
	gwColAllocGeneration   = col("allocationGeneration", ColInteger)
	gwColRestartFence      = col("runtimeRestartFence", ColJSONB)
	gwColShardID           = col("agentStoreShardId", ColText)
	gwColLastErrorSlug     = col("lastErrorSlug", ColText, withColumn("last_error_slug"))
	assignColEpoch         = col("epoch", ColInteger)
	assignColUpdatedAt     = col("updatedAt", ColBigint)
	assignColState         = col("state", ColText)
)

func decodeGatewayRootRow(row map[string]any) *GatewayRoot {
	var r GatewayRoot
	r.GatewayID, _ = rowString(row, "gateway_id")
	r.CreatedAt, _ = rowInt64(row, "created_at")
	r.CreatedBy, _ = rowString(row, "created_by")
	r.UpdatedAt, _ = rowInt64(row, "updated_at")
	r.UpdatedBy, _ = rowString(row, "updated_by")
	r.LatestRelease, _ = rowInt(row, "latest_release")
	r.DesiredRelease, _ = rowInt(row, "desired_release")
	if v, ok := rowInt(row, "live_release"); ok {
		r.LiveRelease = &v
	}
	r.DesiredStatus, _ = rowString(row, "desired_status")
	if v, ok := rowInt64(row, "retire_after"); ok {
		r.RetireAfter = &v
	}
	if v, ok := rowInt(row, "retirement_version"); ok {
		r.RetirementVersion = &v
	}
	r.RetirementClaim, _ = row["retirement_claim"].(map[string]any)
	r.RuntimeRestartFence, _ = row["runtime_restart_fence"].(map[string]any)
	r.ConfigSchemaVersion, _ = rowInt(row, "config_schema_version")
	if v, ok := rowString(row, "profile"); ok {
		r.Profile = &v
	}
	r.GatewayClass, _ = rowString(row, "gateway_class")
	r.ImageProfile, _ = rowString(row, "image_profile")
	if v, ok := rowString(row, "sizing_tier"); ok {
		r.SizingTier = &v
	}
	if v, ok := rowString(row, "sizing_profile"); ok {
		r.SizingProfile = &v
	}
	if v, ok := rowString(row, "gcp_project"); ok {
		r.GCPProject = &v
	}
	r.GatewayContainerSecurityContext, _ = row["gateway_container_security_context"].(map[string]any)
	if v, ok := rowString(row, "service_account_name"); ok {
		r.ServiceAccountName = &v
	}
	r.ServiceAccount, _ = row["service_account"].(map[string]any)
	r.BuilderAccess, _ = row["user_access"].(map[string]any)
	if v, ok := rowString(row, "owner_uid"); ok {
		r.OwnerUID = &v
	}
	if v, ok := rowString(row, "user_slug"); ok {
		r.BuilderSlug = &v
	}
	r.ModelBrokerLimits, _ = row["model_broker_limits"].(map[string]any)
	if v, ok := rowString(row, "agent_store_shard_id"); ok {
		r.AgentStoreShardID = &v
	}
	if leaseID, ok := rowString(row, "allocation_lease_id"); ok {
		gen, _ := rowInt(row, "allocation_generation")
		claimedBy, _ := rowString(row, "allocation_claimed_by_uid")
		alloc := &IsolatedGatewayAllocation{
			Kind:          "disposable-builder",
			SchemaVersion: 1,
			LeaseID:       leaseID,
			Generation:    gen,
			ClaimedByUID:  claimedBy,
		}
		if gib, ok := rowInt(row, "allocation_ephemeral_home_gib"); ok {
			alloc.EphemeralHomeGiB = &gib
		}
		r.Allocation = alloc
	}
	if m, ok := row["last_error"].(map[string]any); ok {
		le := &GatewayLastError{}
		if s, ok := m["slug"].(string); ok {
			le.Slug = &s
		}
		le.Message, _ = m["message"].(string)
		if at, ok := m["at"].(float64); ok {
			le.At = int64(at)
		}
		r.LastError = le
	}
	r.LastPreStopFlush, _ = row["last_pre_stop_flush"].(map[string]any)
	r.EphemeralWriter, _ = row["ephemeral_writer"].(map[string]any)
	if m, ok := row["config_backfill"].(map[string]any); ok {
		cb := &GatewayConfigBackfill{}
		if sr, ok := m["sourceRelease"].(float64); ok {
			cb.SourceRelease = int(sr)
		}
		cb.SourcePayloadHash, _ = m["sourcePayloadHash"].(string)
		if at, ok := m["at"].(float64); ok {
			cb.At = int64(at)
		}
		r.ConfigBackfill = cb
	}
	r.Revision = revisionOfRow(row)
	return &r
}

func decodeGatewayReleaseRow(row map[string]any) GatewayRelease {
	gwID, _ := rowString(row, "gateway_id")
	rel, _ := rowInt(row, "release")
	createdAt, _ := rowInt64(row, "created_at")
	createdBy, _ := rowString(row, "created_by")
	hash, _ := rowString(row, "payload_hash")
	payload, _ := row["payload"].(map[string]any)
	var sr *int
	if v, ok := rowInt(row, "source_release"); ok {
		sr = &v
	}
	var note *string
	if v, ok := rowString(row, "note"); ok {
		note = &v
	}
	return GatewayRelease{
		GatewayID:     gwID,
		Release:       rel,
		CreatedAt:     createdAt,
		CreatedBy:     createdBy,
		SourceRelease: sr,
		Note:          note,
		PayloadHash:   hash,
		Payload:       payload,
	}
}

func decodeGatewayAssignmentRow(row map[string]any) GatewayAssignment {
	gwID, _ := rowString(row, "gateway_id")
	uid, _ := rowString(row, "uid")
	slug, _ := rowString(row, "slug")
	source, _ := rowString(row, "source")
	state, _ := rowString(row, "state")
	epoch, _ := rowInt(row, "epoch")
	createdAt, _ := rowInt64(row, "created_at")
	updatedAt, _ := rowInt64(row, "updated_at")
	var opID *string
	if v, ok := rowString(row, "updated_by_operation_id"); ok {
		opID = &v
	}
	var progress []map[string]any
	if arr, ok := row["handoff_progress"].([]any); ok {
		for _, item := range arr {
			if m, ok := item.(map[string]any); ok {
				progress = append(progress, m)
			}
		}
	}
	recovery, _ := row["shared_surge_forward_recovery"].(map[string]any)
	return GatewayAssignment{
		GatewayID:                  gwID,
		UID:                        uid,
		Slug:                       slug,
		Source:                     source,
		State:                      state,
		Epoch:                      epoch,
		CreatedAt:                  createdAt,
		UpdatedAt:                  updatedAt,
		UpdatedByOperationID:       opID,
		HandoffProgress:            progress,
		SharedSurgeForwardRecovery: recovery,
		Revision:                   revisionOfRow(row),
	}
}

func gatewayRootFences(fence *GatewayRootFence) []FenceCheck {
	if fence == nil {
		return nil
	}
	var checks []FenceCheck
	checks = append(checks, RevisionFence(fence.Revision)...)
	if fence.UpdatedAt != nil {
		checks = append(checks, EqualsFence("updatedAt", gwColUpdatedAt, *fence.UpdatedAt)...)
	}
	if fence.LatestRelease != nil {
		checks = append(checks, EqualsFence("latestRelease", gwColLatestRelease, *fence.LatestRelease)...)
	}
	if fence.HasRetirementVersion {
		if fence.RetirementVersion == nil {
			checks = append(checks, EqualsFence("retirementVersion", gwColRetirementVersion, nil)...)
		} else {
			checks = append(checks, EqualsFence("retirementVersion", gwColRetirementVersion, *fence.RetirementVersion)...)
		}
	}
	if len(fence.DesiredStatuses) > 0 {
		vals := make([]any, len(fence.DesiredStatuses))
		for i, s := range fence.DesiredStatuses {
			vals[i] = s
		}
		checks = append(checks, OneOfFence("status", gwColDesiredStatus, vals)...)
	}
	if fence.HasAllocGeneration {
		if fence.AllocationGeneration == nil {
			checks = append(checks, EqualsFence("generation", gwColAllocGeneration, nil)...)
		} else {
			checks = append(checks, EqualsFence("generation", gwColAllocGeneration, *fence.AllocationGeneration)...)
		}
	}
	if fence.LastErrorSlug != nil {
		checks = append(checks, EqualsFence("present", gwColLastErrorSlug, *fence.LastErrorSlug)...)
	}
	return checks
}

func gatewayAssignmentFences(fence *GatewayAssignmentFence) []FenceCheck {
	if fence == nil {
		return nil
	}
	var checks []FenceCheck
	checks = append(checks, RevisionFence(fence.Revision)...)
	if fence.Epoch != nil {
		checks = append(checks, EqualsFence("epoch", assignColEpoch, *fence.Epoch)...)
	}
	if fence.UpdatedAt != nil {
		checks = append(checks, EqualsFence("updatedAt", assignColUpdatedAt, *fence.UpdatedAt)...)
	}
	if len(fence.States) > 0 {
		vals := make([]any, len(fence.States))
		for i, s := range fence.States {
			vals[i] = s
		}
		checks = append(checks, OneOfFence("status", assignColState, vals)...)
	}
	return checks
}

type GatewaysRepo struct {
	session Session
}

func (r *GatewaysRepo) GetRoot(ctx context.Context, gatewayID string) (*GatewayRoot, error) {
	row, err := SelectByKey(ctx, r.session, "gateways.roots.get", RecordTarget{Table: gatewaysTable, Key: []any{gatewayID}})
	if err != nil || row == nil {
		return nil, err
	}
	return decodeGatewayRootRow(row), nil
}

// GetRootForUpdate locks this gateway until the caller's transaction ends.
func (r *GatewaysRepo) GetRootForUpdate(ctx context.Context, gatewayID string) (*GatewayRoot, error) {
	if !r.session.Transactional() {
		return nil, fmt.Errorf("gateway lock requires a transaction")
	}
	rows, err := SelectRecords(ctx, r.session, "gateways.roots.getForUpdate", "SELECT * FROM $schema.gateways WHERE gateway_id=$1::text FOR UPDATE", gatewayID)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return decodeGatewayRootRow(rows[0]), nil
}

// HoldSharedGateway runs fn while the gateway row, its assignments and all agent
// store registrations are locked against writers. It never queues behind one.
func (s *Store) HoldSharedGateway(ctx context.Context, gatewayID string, fn func(*Store) error) error {
	return s.Transaction(ctx, TransactionOptions{readCommitted: true, MaxAttempts: 1, Label: "gateways.holdShared"}, func(tx *Store) error {
		session := tx.Gateways.session
		tag, err := session.ExecRaw(ctx, "SELECT 1 FROM $schema.gateways WHERE gateway_id=$1 FOR UPDATE NOWAIT", gatewayID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return &MissingRecordError{Record: RecordKey{Aggregate: "gateway", Key: gatewayID}}
		}
		if _, err := session.ExecRaw(ctx, "SELECT 1 FROM $schema.gateway_assignments WHERE gateway_id=$1 FOR SHARE NOWAIT", gatewayID); err != nil {
			return err
		}
		if _, err := session.ExecRaw(ctx, "LOCK TABLE $schema.agent_stores IN SHARE MODE NOWAIT"); err != nil {
			return err
		}
		return fn(tx)
	})
}

func (r *GatewaysRepo) GetRoots(ctx context.Context, gatewayIDs []string) (map[string]GatewayRoot, error) {
	out := make(map[string]GatewayRoot)
	if len(gatewayIDs) == 0 {
		return out, nil
	}
	rows, err := SelectRecords(ctx, r.session, "gateways.roots.getMany", "SELECT * FROM $schema.gateways WHERE gateway_id = ANY($1::text[]) ORDER BY gateway_id", gatewayIDs)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		root := decodeGatewayRootRow(row)
		out[root.GatewayID] = *root
	}
	return out, nil
}

func (r *GatewaysRepo) ListRoots(ctx context.Context, filter GatewayRootFilter) ([]GatewayRoot, error) {
	params := &SQLParams{}
	var conds []string
	if filter.GatewayClass != "" {
		conds = append(conds, "gateway_class = "+params.Add(filter.GatewayClass, "text"))
	}
	if filter.OwnerUID != "" {
		conds = append(conds, "owner_uid = "+params.Add(filter.OwnerUID, "text"))
	}
	if filter.AgentStoreShardID != "" {
		conds = append(conds, "COALESCE(agent_store_shard_id, 'agent_store_01') = "+params.Add(filter.AgentStoreShardID, "text"))
	}
	where := ""
	if len(conds) > 0 {
		where = "WHERE " + strings.Join(conds, " AND ")
	}
	rows, err := SelectRecords(ctx, r.session, "gateways.roots.list", "SELECT * FROM $schema.gateways "+where+" ORDER BY gateway_id", params.Values...)
	if err != nil {
		return nil, err
	}
	out := make([]GatewayRoot, 0, len(rows))
	for _, row := range rows {
		out = append(out, *decodeGatewayRootRow(row))
	}
	return out, nil
}

func (r *GatewaysRepo) FindRootByServiceAccountName(ctx context.Context, saName string) (*GatewayRoot, error) {
	rows, err := SelectRecords(ctx, r.session, "gateways.roots.findByServiceAccountName", "SELECT * FROM $schema.gateways WHERE service_account_name = $1::text ORDER BY gateway_id LIMIT 2", saName)
	if err != nil {
		return nil, err
	}
	if len(rows) > 1 {
		keys := make([]string, len(rows))
		for i, row := range rows {
			keys[i], _ = rowString(row, "gateway_id")
		}
		return nil, &DuplicateRecordError{Aggregate: "gateway", Lookup: "serviceAccountName", Value: saName, KeysFound: keys}
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return decodeGatewayRootRow(rows[0]), nil
}

func prepareGatewayRootFields(gatewayID string, raw map[string]any) (map[string]any, error) {
	fields := make(map[string]any, len(raw))
	maps.Copy(fields, raw)
	if alloc, hasAlloc := fields["allocation"]; hasAlloc {
		delete(fields, "allocation")
		if alloc == nil || isClearValue(alloc) {
			fields["allocationLeaseId"] = nil
			fields["allocationGeneration"] = nil
			fields["allocationClaimedByUid"] = nil
			fields["allocationEphemeralHomeGiB"] = nil
		} else if am, ok := alloc.(map[string]any); ok {
			fields["allocationLeaseId"] = am["leaseId"]
			fields["allocationGeneration"] = am["generation"]
			fields["allocationClaimedByUid"] = am["claimedByUid"]
			fields["allocationEphemeralHomeGiB"] = am["ephemeralHomeGiB"]
		} else if typed, ok := alloc.(*IsolatedGatewayAllocation); ok && typed != nil {
			fields["allocationLeaseId"] = typed.LeaseID
			fields["allocationGeneration"] = typed.Generation
			fields["allocationClaimedByUid"] = typed.ClaimedByUID
			fields["allocationEphemeralHomeGiB"] = typed.EphemeralHomeGiB
		}
	}
	if shard, ok := fields["agentStoreShardId"].(string); ok && !IsValidAgentStoreShardID(shard) {
		return nil, &MalformedRecordError{Record: RecordKey{Aggregate: "gateway", Key: gatewayID}, Detail: fmt.Sprintf("agentStoreShardId %q is invalid", shard)}
	}
	return fields, nil
}

func (r *GatewaysRepo) CreateRoot(ctx context.Context, root map[string]any) error {
	gwID, _ := root["gatewayId"].(string)
	fields, err := prepareGatewayRootFields(gwID, root)
	if err != nil {
		return err
	}
	return InsertRecord(ctx, r.session, "gateways.roots.create", gatewaysTable, fields, false)
}

func (r *GatewaysRepo) PatchRoot(ctx context.Context, gatewayID string, patch map[string]any, fence *GatewayRootFence) error {
	fields, err := prepareGatewayRootFields(gatewayID, patch)
	if err != nil {
		return err
	}
	fences := gatewayRootFences(fence)
	if shard, exists := fields["agentStoreShardId"]; exists {
		if shard == nil || isClearValue(shard) {
			fences = append(fences, EqualsFence("present", gwColShardID, nil)...)
		} else {
			fences = append(fences, NullOrEqualsFence("present", gwColShardID, shard)...)
		}
	}
	return UpdateRecord(ctx, r.session, "gateways.roots.patch", RecordTarget{Table: gatewaysTable, Key: []any{gatewayID}}, fields, fences)
}

func (r *GatewaysRepo) CompareAndSetRuntimeRestartFence(ctx context.Context, gatewayID string, expected, next map[string]any) error {
	var nextVal any = Clear
	if next != nil {
		nextVal = next
	}
	var expectedValue any
	if expected != nil {
		expectedValue = expected
	}
	fences := []FenceCheck{{Fence: "runtimeRestartFence", Column: &gwColRestartFence, Match: FenceEquals, Expected: expectedValue}}
	return UpdateRecord(ctx, r.session, "gateways.roots.compareAndSetRuntimeRestartFence", RecordTarget{Table: gatewaysTable, Key: []any{gatewayID}}, map[string]any{
		"runtimeRestartFence": nextVal,
	}, fences)
}

func (r *GatewaysRepo) DeleteRootChildren(ctx context.Context, gatewayID string) error {
	_, err := r.session.ExecRaw(ctx, "DELETE FROM $schema.gateway_releases WHERE gateway_id = $1::text", gatewayID)
	return err
}

func (r *GatewaysRepo) DeleteRoot(ctx context.Context, gatewayID string, fence *GatewayRootFence) error {
	return DeleteRecord(ctx, r.session, "gateways.roots.delete", RecordTarget{Table: gatewaysTable, Key: []any{gatewayID}}, gatewayRootFences(fence))
}

func (r *GatewaysRepo) GetRelease(ctx context.Context, gatewayID string, release int) (*GatewayRelease, error) {
	row, err := SelectByKey(ctx, r.session, "gateways.releases.get", RecordTarget{Table: gatewayReleasesTable, Key: []any{gatewayID, release}})
	if err != nil || row == nil {
		return nil, err
	}
	rel := decodeGatewayReleaseRow(row)
	return &rel, nil
}

func (r *GatewaysRepo) ListReleases(ctx context.Context, gatewayID string, asc bool, limit int) ([]GatewayRelease, error) {
	params := &SQLParams{}
	gwSQL := params.Add(gatewayID, "text")
	dir := "DESC"
	if asc {
		dir = "ASC"
	}
	limitSQL := ""
	if limit > 0 {
		limitSQL = " LIMIT " + params.Add(limit, "integer")
	}
	rows, err := SelectRecords(ctx, r.session, "gateways.releases.list", fmt.Sprintf("SELECT * FROM $schema.gateway_releases WHERE gateway_id = %s ORDER BY release %s%s", gwSQL, dir, limitSQL), params.Values...)
	if err != nil {
		return nil, err
	}
	out := make([]GatewayRelease, 0, len(rows))
	for _, row := range rows {
		out = append(out, decodeGatewayReleaseRow(row))
	}
	return out, nil
}

func (r *GatewaysRepo) AppendRelease(ctx context.Context, input AppendGatewayReleaseInput) (int, error) {
	nextRelease := input.ExpectedLatestRelease + 1
	rootPatch := map[string]any{
		"latestRelease": nextRelease,
		"updatedAt":     input.CreatedAt,
		"updatedBy":     input.UpdatedBy,
	}
	if input.Activate {
		rootPatch["desiredRelease"] = nextRelease
	}
	doc := map[string]any{
		"gatewayId":     input.GatewayID,
		"release":       nextRelease,
		"createdAt":     input.CreatedAt,
		"createdBy":     input.CreatedBy,
		"sourceRelease": input.SourceRelease,
		"note":          input.Note,
		"payloadHash":   input.PayloadHash,
		"payload":       input.Payload,
	}
	err := r.session.Atomically(ctx, "gateways.releases.append", func(tx Session) error {
		if err := UpdateRecord(ctx, tx, "gateways.releases.append", RecordTarget{Table: releaseAppendTable, Key: []any{input.GatewayID}}, rootPatch, EqualsFence("latestRelease", gwColLatestRelease, input.ExpectedLatestRelease)); err != nil {
			return err
		}
		return InsertRecord(ctx, tx, "gateways.releases.append", gatewayReleasesTable, doc, false)
	})
	if err != nil {
		return 0, err
	}
	return nextRelease, nil
}

func (r *GatewaysRepo) CreateInitialRelease(ctx context.Context, release GatewayRelease) error {
	return InsertRecord(ctx, r.session, "gateways.releases.createInitial", gatewayReleasesTable, map[string]any{
		"gatewayId":     release.GatewayID,
		"release":       release.Release,
		"createdAt":     release.CreatedAt,
		"createdBy":     release.CreatedBy,
		"sourceRelease": release.SourceRelease,
		"note":          release.Note,
		"payloadHash":   release.PayloadHash,
		"payload":       release.Payload,
	}, false)
}

func (r *GatewaysRepo) ReplaceRelease(ctx context.Context, release GatewayRelease) error {
	return InsertRecord(ctx, r.session, "gateways.releases.replace", gatewayReleasesTable, map[string]any{
		"gatewayId":     release.GatewayID,
		"release":       release.Release,
		"createdAt":     release.CreatedAt,
		"createdBy":     release.CreatedBy,
		"sourceRelease": release.SourceRelease,
		"note":          release.Note,
		"payloadHash":   release.PayloadHash,
		"payload":       release.Payload,
	}, true)
}

func (r *GatewaysRepo) GetAssignment(ctx context.Context, gatewayID, uid string) (*GatewayAssignment, error) {
	row, err := SelectByKey(ctx, r.session, "gateways.assignments.get", RecordTarget{Table: gatewayAssignmentsTable, Key: []any{gatewayID, uid}})
	if err != nil || row == nil {
		return nil, err
	}
	a := decodeGatewayAssignmentRow(row)
	return &a, nil
}

func (r *GatewaysRepo) ListAssignments(ctx context.Context, gatewayID string, limit int) ([]GatewayAssignment, error) {
	params := &SQLParams{}
	gwSQL := params.Add(gatewayID, "text")
	limitSQL := ""
	if limit > 0 {
		limitSQL = " LIMIT " + params.Add(limit, "integer")
	}
	rows, err := SelectRecords(ctx, r.session, "gateways.assignments.list", fmt.Sprintf("SELECT * FROM $schema.gateway_assignments WHERE gateway_id = %s ORDER BY uid%s", gwSQL, limitSQL), params.Values...)
	if err != nil {
		return nil, err
	}
	return decodeAssignmentRows(rows), nil
}

func (r *GatewaysRepo) IsEmpty(ctx context.Context, gatewayID string) (bool, error) {
	rows, err := SelectRecords(ctx, r.session, "gateways.assignments.isEmpty", "SELECT 1 AS present FROM $schema.gateway_assignments WHERE gateway_id = $1::text LIMIT 1", gatewayID)
	if err != nil {
		return false, err
	}
	return len(rows) == 0, nil
}

func (r *GatewaysRepo) FindAssignmentBySlug(ctx context.Context, gatewayID, slug string) (*GatewayAssignment, error) {
	rows, err := SelectRecords(ctx, r.session, "gateways.assignments.findBySlug", "SELECT * FROM $schema.gateway_assignments WHERE gateway_id = $1::text AND slug = $2::text", gatewayID, slug)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	a := decodeGatewayAssignmentRow(rows[0])
	return &a, nil
}

func (r *GatewaysRepo) ListAssignmentsForUID(ctx context.Context, uid string) ([]GatewayAssignment, error) {
	rows, err := SelectRecords(ctx, r.session, "gateways.assignments.listForUid", "SELECT * FROM $schema.gateway_assignments WHERE uid = $1::text ORDER BY gateway_id", uid)
	if err != nil {
		return nil, err
	}
	return decodeAssignmentRows(rows), nil
}

// StableAssignment returns the user's sole serving assignment at this gateway.
// A nil result means no authority, including a staged rebuild or surge recovery.
// Count all rows for the UID before matching the requested gateway and slug.
func (r *GatewaysRepo) StableAssignment(ctx context.Context, gatewayID, uid, slug string) (*GatewayAssignment, error) {
	rows, err := r.ListAssignmentsForUID(ctx, uid)
	a := soleServingAssignment(rows, slug)
	if a == nil || a.GatewayID != gatewayID {
		return nil, err
	}
	return a, nil
}

// soleServingAssignment requires the complete assignment roster for one UID.
// An operator hold can retain one assignment while the selection is cleared.
func soleServingAssignment(rows []GatewayAssignment, slug string) *GatewayAssignment {
	if len(rows) != 1 || rows[0].Slug != slug || rows[0].State != "serving" || rows[0].SharedSurgeForwardRecovery != nil {
		return nil
	}
	return &rows[0]
}

var ErrUnsettledPlacement = errors.New("no single settled assignment for this user")

// SettledGateway resolves the selected placement or the retained assignment
// of an operator hold. Read the user and the entire roster in one transaction.
// Call before changing placement. The deferred selection FK binds the
// committed selection to the sole row only at transaction boundaries.
func (r *GatewaysRepo) SettledGateway(ctx context.Context, u *PlatformUserRecord) (*GatewayRoot, error) {
	rows, err := r.ListAssignmentsForUID(ctx, u.UID)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	if u.Slug == nil || u.Gateway == nil && u.OpenClaw.ManagedBy != "operator" {
		return nil, ErrUnsettledPlacement
	}
	a := soleServingAssignment(rows, *u.Slug)
	if a == nil {
		return nil, ErrUnsettledPlacement
	}
	root, err := r.GetRoot(ctx, a.GatewayID)
	if err != nil {
		return nil, err
	}
	if root == nil {
		return nil, ErrUnsettledPlacement
	}
	if root.GatewayClass == "shared" {
		if root.OwnerUID != nil || root.BuilderSlug != nil || root.Allocation != nil {
			return nil, ErrUnsettledPlacement
		}
	} else if root.OwnerUID == nil || *root.OwnerUID != u.UID || root.BuilderSlug == nil || *root.BuilderSlug != a.Slug {
		return nil, ErrUnsettledPlacement
	}
	return root, nil
}

func (r *GatewaysRepo) ListAllAssignments(ctx context.Context) ([]GatewayAssignment, error) {
	rows, err := SelectRecords(ctx, r.session, "gateways.assignments.listAll", "SELECT * FROM $schema.gateway_assignments ORDER BY gateway_id, uid")
	if err != nil {
		return nil, err
	}
	return decodeAssignmentRows(rows), nil
}

func decodeAssignmentRows(rows []map[string]any) []GatewayAssignment {
	out := make([]GatewayAssignment, 0, len(rows))
	for _, row := range rows {
		out = append(out, decodeGatewayAssignmentRow(row))
	}
	return out
}

func assignmentMap(a GatewayAssignment) map[string]any {
	m := map[string]any{
		"gatewayId":            a.GatewayID,
		"uid":                  a.UID,
		"slug":                 a.Slug,
		"source":               a.Source,
		"state":                a.State,
		"epoch":                a.Epoch,
		"createdAt":            a.CreatedAt,
		"updatedAt":            a.UpdatedAt,
		"updatedByOperationId": a.UpdatedByOperationID,
	}
	if a.HandoffProgress != nil {
		m["handoffProgress"] = a.HandoffProgress
	}
	if a.SharedSurgeForwardRecovery != nil {
		m["sharedSurgeForwardRecovery"] = a.SharedSurgeForwardRecovery
	}
	return m
}

func (r *GatewaysRepo) CreateAssignment(ctx context.Context, a GatewayAssignment) error {
	return InsertRecord(ctx, r.session, "gateways.assignments.create", gatewayAssignmentsTable, assignmentMap(a), false)
}

func (r *GatewaysRepo) PutAssignment(ctx context.Context, a GatewayAssignment) error {
	return InsertRecord(ctx, r.session, "gateways.assignments.put", gatewayAssignmentsTable, assignmentMap(a), true)
}

func (r *GatewaysRepo) PatchAssignment(ctx context.Context, gatewayID, uid string, patch map[string]any, fence *GatewayAssignmentFence) error {
	return UpdateRecord(ctx, r.session, "gateways.assignments.patch", RecordTarget{Table: gatewayAssignmentsTable, Key: []any{gatewayID, uid}}, patch, gatewayAssignmentFences(fence))
}

func (r *GatewaysRepo) DeleteAssignment(ctx context.Context, gatewayID, uid string, fence *GatewayAssignmentFence) error {
	return DeleteRecord(ctx, r.session, "gateways.assignments.delete", RecordTarget{Table: gatewayAssignmentsTable, Key: []any{gatewayID, uid}}, gatewayAssignmentFences(fence))
}

func (r *GatewaysRepo) GetVMRuntime(ctx context.Context, gatewayID string) (map[string]any, string, error) {
	row, err := SelectByKey(ctx, r.session, "gateways.vmRuntime.get", RecordTarget{Table: gatewayVMRuntimeTable, Key: []any{gatewayID}})
	if err != nil || row == nil {
		return nil, "", err
	}
	bundle, _ := row["bundle"].(map[string]any)
	return bundle, revisionOfRow(row), nil
}

func (r *GatewaysRepo) PutVMRuntime(ctx context.Context, gatewayID string, bundle map[string]any) error {
	if bid, _ := bundle["gatewayId"].(string); bid != gatewayID {
		return &MalformedRecordError{Record: RecordKey{Aggregate: "gateway-vm-runtime", Key: gatewayID}, Detail: fmt.Sprintf("bundle names gateway %q", bid)}
	}
	cleaned := make(map[string]any, len(bundle))
	maps.Copy(cleaned, bundle)
	delete(cleaned, "revision")
	return InsertRecord(ctx, r.session, "gateways.vmRuntime.put", gatewayVMRuntimeTable, map[string]any{
		"gatewayId": gatewayID,
		"bundle":    cleaned,
	}, true)
}

func (r *GatewaysRepo) DeleteVMRuntime(ctx context.Context, gatewayID string) error {
	return DeleteRecord(ctx, r.session, "gateways.vmRuntime.delete", RecordTarget{Table: gatewayVMRuntimeTable, Key: []any{gatewayID}}, nil)
}

func (r *GatewaysRepo) GetTurnCapabilityKey(ctx context.Context, gatewayID string) (*GatewayTurnCapabilityKey, error) {
	row, err := SelectByKey(ctx, r.session, "gateways.turnCapabilityKey.get", RecordTarget{Table: gatewayTurnCapabilityKeysTable, Key: []any{gatewayID}})
	if err != nil || row == nil {
		return nil, err
	}
	gwID, _ := rowString(row, "gateway_id")
	kid, _ := rowString(row, "kid")
	pubPEM, _ := rowString(row, "public_key_pem")
	updatedAt, _ := rowInt64(row, "updated_at")
	return &GatewayTurnCapabilityKey{
		GatewayID:    gwID,
		KID:          kid,
		PublicKeyPEM: pubPEM,
		UpdatedAt:    updatedAt,
		Revision:     revisionOfRow(row),
	}, nil
}

func (r *GatewaysRepo) PutTurnCapabilityKey(ctx context.Context, gatewayID, kid, publicKeyPEM string, updatedAt int64, expectedGatewayRevision string) error {
	record := RecordKey{Aggregate: gatewayTurnCapabilityKeysTable.Aggregate, Key: gatewayID}
	if strings.TrimSpace(expectedGatewayRevision) == "" {
		return &MalformedRecordError{
			Record: record,
			Detail: "expected gateway revision is required to publish a turn capability key",
		}
	}
	return r.session.Atomically(ctx, "gateways.turnCapabilityKey.put", func(tx Session) error {
		rowsRaw, err := tx.Query(
			ctx,
			"gateways.turnCapabilityKey.put",
			"SELECT revision FROM $schema.gateways WHERE gateway_id = $1::text FOR SHARE",
			gatewayID,
		)
		if err != nil {
			return err
		}
		rows, err := scanRows(rowsRaw)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return &MissingRecordError{Record: record}
		}
		actualRevision := revisionOfRow(rows[0])
		if actualRevision != expectedGatewayRevision {
			return &FenceMismatchError{
				Record:   record,
				Fence:    "revision",
				Expected: expectedGatewayRevision,
				Actual:   actualRevision,
			}
		}
		existingRaw, err := tx.Query(
			ctx,
			"gateways.turnCapabilityKey.put",
			"SELECT kid, public_key_pem, updated_at FROM $schema.gateway_turn_capability_keys WHERE gateway_id = $1::text FOR UPDATE",
			gatewayID,
		)
		if err != nil {
			return err
		}
		existingRows, err := scanRows(existingRaw)
		if err != nil {
			return err
		}
		if len(existingRows) > 0 {
			existingKID, _ := rowString(existingRows[0], "kid")
			existingPEM, _ := rowString(existingRows[0], "public_key_pem")
			existingUpdatedAt, _ := rowInt64(existingRows[0], "updated_at")
			if updatedAt < existingUpdatedAt {
				if existingKID == kid && existingPEM == publicKeyPEM {
					return nil
				}
				return &FenceMismatchError{
					Record:   record,
					Fence:    "updatedAt",
					Expected: updatedAt,
					Actual:   existingUpdatedAt,
				}
			}
		}
		tag, err := tx.Exec(
			ctx,
			"gateways.turnCapabilityKey.put",
			record,
			`INSERT INTO $schema.gateway_turn_capability_keys AS existing (gateway_id, kid, public_key_pem, updated_at)
 VALUES ($1::text, $2::text, $3::text, $4::bigint)
 ON CONFLICT (gateway_id) DO UPDATE SET
   kid = EXCLUDED.kid,
   public_key_pem = EXCLUDED.public_key_pem,
   updated_at = EXCLUDED.updated_at
 WHERE EXCLUDED.updated_at >= existing.updated_at`,
			gatewayID,
			kid,
			publicKeyPEM,
			updatedAt,
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return &FenceMismatchError{
				Record:   record,
				Fence:    "updatedAt",
				Expected: updatedAt,
			}
		}
		return nil
	})
}

func (r *GatewaysRepo) ListFleetReleases(ctx context.Context) (map[string]map[int]GatewayRelease, error) {
	rows, err := SelectRecords(ctx, r.session, "gateways.releases.fleet", `SELECT rel.* FROM $schema.gateway_releases rel
 JOIN $schema.gateways g ON g.gateway_id=rel.gateway_id AND rel.release IN (g.live_release,g.latest_release)
 WHERE g.desired_status <> 'retired'`)
	if err != nil {
		return nil, err
	}
	out := map[string]map[int]GatewayRelease{}
	for _, row := range rows {
		rel := decodeGatewayReleaseRow(row)
		if out[rel.GatewayID] == nil {
			out[rel.GatewayID] = map[int]GatewayRelease{}
		}
		out[rel.GatewayID][rel.Release] = rel
	}
	return out, nil
}

// DesiredImageTags reads the selected release even during rollback, when it
// can differ from both the newest and the currently serving release.
func (r *GatewaysRepo) DesiredImageTags(ctx context.Context) (map[string]string, error) {
	rows, err := SelectRecords(ctx, r.session, "gateways.releases.desiredImageTags", `SELECT rel.gateway_id, rel.payload->>'imageTag' AS image_tag
 FROM $schema.gateway_releases rel
 JOIN $schema.gateways g ON g.gateway_id=rel.gateway_id AND g.desired_release=rel.release
 WHERE jsonb_typeof(rel.payload->'imageTag')='string'`)
	if err != nil {
		return nil, err
	}
	tags := make(map[string]string, len(rows))
	for _, row := range rows {
		id, _ := rowString(row, "gateway_id")
		tags[id], _ = rowString(row, "image_tag")
	}
	return tags, nil
}

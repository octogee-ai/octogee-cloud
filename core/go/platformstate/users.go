package platformstate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

var agentStoreShardIDRe = regexp.MustCompile(`^agent_store_[0-9]{2,4}$`)

func IsValidAgentStoreShardID(id string) bool {
	return agentStoreShardIDRe.MatchString(id)
}

type UserProvisioning struct {
	Status       string `json:"status,omitempty"`
	StartedAt    *int64 `json:"startedAt,omitempty"`
	GitRepoURL   string `json:"gitRepoUrl,omitempty"`
	GitCreatedAt *int64 `json:"gitCreatedAt,omitempty"`
}

type IsolatedGatewayMirror struct {
	GatewayID         string `json:"gatewayId"`
	GatewayAssignedAt *int64 `json:"gatewayAssignedAt,omitempty"`
	GatewayProfile    string `json:"gatewayProfile,omitempty"`
	ControlUIEnabled  *bool  `json:"controlUiEnabled,omitempty"`
}

type UserOpenClawState struct {
	Status        string         `json:"status,omitempty"`
	Version       string         `json:"version,omitempty"`
	AgentID       string         `json:"agentId,omitempty"`
	CustomerDir   string         `json:"customerDir,omitempty"`
	ProvisionedAt *int64         `json:"provisionedAt,omitempty"`
	Mounted       *bool          `json:"mounted,omitempty"`
	ManagedBy     string         `json:"managedBy,omitempty"`
	Greeting      map[string]any `json:"greeting,omitempty"`
	Toolchain     map[string]any `json:"toolchain,omitempty"`
}

type UserAgentRoster struct {
	AgentIDs        []string `json:"agentIds"`
	ActivatedAgents []string `json:"activatedAgents"`
}

type AccountLifecycle struct {
	Status      string `json:"status"`
	DeletionID  string `json:"deletionId,omitempty"`
	SuspendedAt *int64 `json:"suspendedAt,omitempty"`
	EraseAfter  *int64 `json:"eraseAfter,omitempty"`
}

type UserActivationLease map[string]any

type UserFences struct {
	RestoreFence                     map[string]any `json:"restoreFence,omitempty"`
	ComputerRecovery                 map[string]any `json:"computerRecovery,omitempty"`
	Migration                        map[string]any `json:"migration,omitempty"`
	PendingNativeSchedulerRetirement map[string]any `json:"pendingNativeSchedulerRetirement,omitempty"`
	RuntimeReset                     map[string]any `json:"runtimeReset,omitempty"`
}

func (f UserFences) RuntimeResetPending() bool {
	return f.RuntimeReset != nil && f.RuntimeReset["status"] != "acknowledged"
}

type UserHomeState struct {
	Computer                 map[string]any   `json:"computer,omitempty"`
	HomeCheckpoint           map[string]any   `json:"homeCheckpoint,omitempty"`
	HomeDisk                 map[string]any   `json:"homeDisk,omitempty"`
	HomeArchive              map[string]any   `json:"homeArchive,omitempty"`
	HomeStorage              map[string]any   `json:"homeStorage,omitempty"`
	HomeMigration            map[string]any   `json:"homeMigration,omitempty"`
	HomeErasure              []map[string]any `json:"homeErasure,omitempty"`
	HomeCapacity             map[string]any   `json:"homeCapacity,omitempty"`
	ProjectStorageNativeBoot *bool            `json:"projectStorageNativeBoot,omitempty"`
}

type PlatformUserRecord struct {
	OpenShellFleetScope string                 `json:"-"`
	UID                 string                 `json:"uid"`
	Slug                *string                `json:"slug"`
	MattermostUserID    *string                `json:"mattermostUserId"`
	Admitted            bool                   `json:"admitted"`
	Persona             map[string]any         `json:"persona"`
	WorkspaceID         *string                `json:"workspaceId"`
	Role                *string                `json:"role"`
	CreatedAt           *int64                 `json:"createdAt"`
	UpdatedAt           int64                  `json:"updatedAt"`
	Provisioning        UserProvisioning       `json:"provisioning"`
	Gateway             *IsolatedGatewayMirror `json:"gateway"`
	OpenClaw            UserOpenClawState      `json:"openclaw"`
	Agents              UserAgentRoster        `json:"agents"`
	AccountLifecycle    *AccountLifecycle      `json:"accountLifecycle"`
	ActivationLease     UserActivationLease    `json:"activationLease"`
	Fences              UserFences             `json:"fences"`
	Home                UserHomeState          `json:"home"`
	DisplayName         *string                `json:"displayName,omitempty"`
	AvatarObjectPath    *string                `json:"avatarObjectPath,omitempty"`
	AgentStoreShardID   *string                `json:"agentStoreShardId,omitempty"`
	ScheduleCheckpoint  map[string]any         `json:"scheduleCheckpoint,omitempty"`
	WorkspaceCheckpoint map[string]any         `json:"workspaceCheckpoint,omitempty"`
	Revision            string                 `json:"revision"`
}

type UserAccountRecord struct {
	UID       string `json:"uid"`
	Name      string `json:"name"`
	Email     string `json:"email"`
	CreatedAt int64  `json:"createdAt"`
	Revision  string `json:"revision"`
}

type AgentStoreRecord struct {
	Kind            string  `json:"kind"`
	StoreID         string  `json:"storeId"`
	AgentID         string  `json:"agentId,omitempty"`
	Family          string  `json:"family,omitempty"`
	Schema          string  `json:"schema"`
	GatewayID       *string `json:"gatewayId"`
	Generation      *int    `json:"generation"`
	AssignmentEpoch *int    `json:"assignmentEpoch"`
	RecordedAt      int64   `json:"recordedAt"`
	Revision        string  `json:"revision"`
}

type NewUserRecord struct {
	UID               string
	CreatedAt         any
	AgentStoreShardID *string
}

type AdmitUserInput struct {
	Slug                  string
	Persona               map[string]any
	CreatedAt             any
	ProvisioningStartedAt any
	AgentStoreShardID     *string
}

type UserFence struct {
	Revision           string
	HasGatewayID       bool
	GatewayID          *string
	ProvisioningStatus string
}

type ActivationLeaseFence struct {
	HasLeaseID    bool
	LeaseID       *string
	HasGeneration bool
	Generation    *int
	Statuses      []string
}

type GatewayFenceHolders struct {
	Assigned         []PlatformUserRecord `json:"assigned"`
	ComputerRecovery []PlatformUserRecord `json:"computerRecovery"`
}

type IsolatedGatewayFilter struct {
	OpenClawStatus string
	Limit          int
}

type PageRequest struct {
	Limit int
	After string
}

type UserPage struct {
	Items []PlatformUserRecord
	Next  *string
}

func userKey(uid string) RecordKey {
	return RecordKey{Aggregate: "builder", Key: uid}
}

var selectUsersSQL = fmt.Sprintf(
	`SELECT b.*, %s AS channel_host_user_id, ARRAY(SELECT a.agent_id FROM $schema.user_agents a WHERE a.uid = b.uid ORDER BY a.agent_id) AS agent_ids FROM $schema.users b`,
	managedExternalUserIDSQL("user", "b.uid"),
)

var validLeaseStatuses = []string{"requested", "provisioning", "activating", "active", "returning", "parked", "failed"}

func decodeUserRow(row map[string]any) (*PlatformUserRecord, error) {
	uid, _ := rowString(row, "uid")
	key := userKey(uid)

	var rec PlatformUserRecord
	rec.OpenShellFleetScope, _ = rowString(row, "openshell_fleet_scope")
	rec.UID = uid
	rec.Revision = revisionOfRow(row)
	if s, ok := rowString(row, "slug"); ok {
		rec.Slug = &s
	}
	if s, ok := rowString(row, "channel_host_user_id"); ok {
		rec.MattermostUserID = &s
	}
	rec.Admitted, _ = rowBool(row, "admitted")
	if m, ok := row["persona"].(map[string]any); ok {
		rec.Persona = m
	}
	if s, ok := rowString(row, "workspace_id"); ok {
		rec.WorkspaceID = &s
	}
	if s, ok := rowString(row, "role"); ok {
		rec.Role = &s
	}
	if n, ok := rowInt64(row, "created_at"); ok {
		rec.CreatedAt = &n
	}
	rec.UpdatedAt, _ = rowInt64(row, "updated_at")

	rec.Provisioning.Status, _ = rowString(row, "provisioning_status")
	if n, ok := rowInt64(row, "provisioning_started_at"); ok {
		rec.Provisioning.StartedAt = &n
	}
	rec.Provisioning.GitRepoURL, _ = rowString(row, "git_repo_url")
	if n, ok := rowInt64(row, "git_created_at"); ok {
		rec.Provisioning.GitCreatedAt = &n
	}

	if gwID, ok := rowString(row, "gateway_id"); ok {
		gw := &IsolatedGatewayMirror{GatewayID: gwID}
		if n, ok := rowInt64(row, "gateway_assigned_at"); ok {
			gw.GatewayAssignedAt = &n
		}
		gw.GatewayProfile, _ = rowString(row, "gateway_profile")
		if b, ok := rowBool(row, "control_ui_enabled"); ok {
			gw.ControlUIEnabled = &b
		}
		rec.Gateway = gw
	}

	rec.OpenClaw.Status, _ = rowString(row, "openclaw_status")
	rec.OpenClaw.Version, _ = rowString(row, "openclaw_version")
	rec.OpenClaw.AgentID, _ = rowString(row, "agent_id")
	rec.OpenClaw.CustomerDir, _ = rowString(row, "user_dir")
	if n, ok := rowInt64(row, "provisioned_at"); ok {
		rec.OpenClaw.ProvisionedAt = &n
	}
	if b, ok := rowBool(row, "mounted"); ok {
		rec.OpenClaw.Mounted = &b
	}
	rec.OpenClaw.ManagedBy, _ = rowString(row, "managed_by")
	if m, ok := row["greeting"].(map[string]any); ok {
		rec.OpenClaw.Greeting = m
	}
	if m, ok := row["toolchain"].(map[string]any); ok {
		rec.OpenClaw.Toolchain = m
	}

	rec.Agents = UserAgentRoster{
		AgentIDs:        nonNilStrings(rowStringSlice(row, "agent_ids")),
		ActivatedAgents: nonNilStrings(rowStringSlice(row, "activated_agents")),
	}

	if lcStatus, ok := rowString(row, "lifecycle_status"); ok {
		lc := &AccountLifecycle{Status: lcStatus}
		lc.DeletionID, _ = rowString(row, "lifecycle_deletion_id")
		if n, ok := rowInt64(row, "lifecycle_suspended_at"); ok {
			lc.SuspendedAt = &n
		}
		if n, ok := rowInt64(row, "lifecycle_erase_after"); ok {
			lc.EraseAfter = &n
		}
		rec.AccountLifecycle = lc
	}

	if row["activation_lease"] != nil {
		lease, ok := row["activation_lease"].(map[string]any)
		if !ok {
			return nil, &MalformedRecordError{Record: key, Detail: "activation_lease is not a map"}
		}
		if _, ok := lease["leaseId"].(string); !ok {
			return nil, &MalformedRecordError{Record: key, Detail: "activation_lease.leaseId is not a string"}
		}
		if status, _ := lease["status"].(string); !slices.Contains(validLeaseStatuses, status) {
			return nil, &MalformedRecordError{Record: key, Detail: fmt.Sprintf("activation_lease.status %q is invalid", status)}
		}
		rec.ActivationLease = lease
	}

	if m, ok := row["restore_fence"].(map[string]any); ok {
		rec.Fences.RestoreFence = m
	}
	if m, ok := row["computer_recovery"].(map[string]any); ok {
		rec.Fences.ComputerRecovery = m
	}
	if m, ok := row["migration_marker"].(map[string]any); ok {
		rec.Fences.Migration = m
	}
	if m, ok := row["pending_native_scheduler_retirement"].(map[string]any); ok {
		rec.Fences.PendingNativeSchedulerRetirement = m
	}
	if m, ok := row["runtime_reset"].(map[string]any); ok {
		rec.Fences.RuntimeReset = m
	}

	if m, ok := row["computer"].(map[string]any); ok {
		rec.Home.Computer = m
	}
	if m, ok := row["home_checkpoint"].(map[string]any); ok {
		rec.Home.HomeCheckpoint = m
	}
	if m, ok := row["home_disk"].(map[string]any); ok {
		rec.Home.HomeDisk = m
	}
	if m, ok := row["home_archive"].(map[string]any); ok {
		rec.Home.HomeArchive = m
	}
	if m, ok := row["home_storage"].(map[string]any); ok {
		rec.Home.HomeStorage = m
	}
	if m, ok := row["home_migration"].(map[string]any); ok {
		rec.Home.HomeMigration = m
	}
	if arr, ok := row["home_erasure"].([]any); ok {
		erasure := make([]map[string]any, 0, len(arr))
		for _, item := range arr {
			if m, ok := item.(map[string]any); ok {
				erasure = append(erasure, m)
			}
		}
		rec.Home.HomeErasure = erasure
	}
	if m, ok := row["home_capacity"].(map[string]any); ok {
		rec.Home.HomeCapacity = m
	}
	if b, ok := row["project_storage_native_boot"].(bool); ok {
		rec.Home.ProjectStorageNativeBoot = &b
	}

	if s, ok := rowString(row, "display_name"); ok {
		rec.DisplayName = &s
	}
	if s, ok := rowString(row, "avatar_object_path"); ok {
		rec.AvatarObjectPath = &s
	}
	if s, ok := rowString(row, "agent_store_shard_id"); ok {
		rec.AgentStoreShardID = &s
	}
	if m, ok := row["schedule_checkpoint"].(map[string]any); ok {
		rec.ScheduleCheckpoint = m
	}
	if m, ok := row["workspace_checkpoint"].(map[string]any); ok {
		rec.WorkspaceCheckpoint = m
	}
	return &rec, nil
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

type UsersRepo struct {
	session Session
}

func (r *UsersRepo) Get(ctx context.Context, uid string) (*PlatformUserRecord, error) {
	rows, err := SelectRecords(ctx, r.session, "builders.records.get", selectUsersSQL+" WHERE b.uid = $1::text", uid)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return decodeUserRow(rows[0])
}

// ChangeFleetEnrollment compares the previous enrollment before pinning
// an assignment generation or clearing the pin
// during erasure. Both serialize with account suspension on the owner row.
func (r *UsersRepo) ChangeFleetEnrollment(ctx context.Context, uid, expected, next string) error {
	if !r.session.Transactional() || expected == next {
		return errors.New("invalid fleet enrollment transition")
	}
	tag, err := r.session.Exec(ctx, "builders.records.fleetEnrollment", userKey(uid), `
 UPDATE $schema.users SET openshell_fleet_scope=NULLIF($3::text,'')
 WHERE uid=$1 AND openshell_fleet_scope IS NOT DISTINCT FROM NULLIF($2::text,'')
 AND (($3<>'' AND coalesce(lifecycle_status,'active')='active' AND lifecycle_deletion_id IS NULL)
 OR ($3='' AND lifecycle_status='erasing' AND lifecycle_deletion_id IS NOT NULL))`, uid, expected, next)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("fleet enrollment changed")
	}
	return nil
}

func (r *UsersRepo) GetRole(ctx context.Context, uid string) (*string, error) {
	rows, err := SelectRecords(ctx, r.session, "builders.records.getRole", "SELECT role FROM $schema.users WHERE uid = $1::text", uid)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	if role, ok := rowString(rows[0], "role"); ok {
		return &role, nil
	}
	return nil, nil
}

func (r *UsersRepo) GetMany(ctx context.Context, uids []string) (map[string]PlatformUserRecord, error) {
	out := make(map[string]PlatformUserRecord)
	if len(uids) == 0 {
		return out, nil
	}
	rows, err := SelectRecords(ctx, r.session, "builders.records.getMany", selectUsersSQL+" WHERE b.uid = ANY($1::text[])", uids)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		rec, err := decodeUserRow(row)
		if err != nil {
			return nil, err
		}
		out[rec.UID] = *rec
	}
	return out, nil
}

func (r *UsersRepo) FindBySlug(ctx context.Context, slug string) (*PlatformUserRecord, error) {
	rows, err := SelectRecords(ctx, r.session, "builders.records.findBySlug", selectUsersSQL+" WHERE b.slug = $1::text", slug)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return decodeUserRow(rows[0])
}

func (r *UsersRepo) FindByMattermostUserID(ctx context.Context, mattermostUserID string) (*PlatformUserRecord, error) {
	sqlText := selectUsersSQL + " WHERE b.uid = " + managedOwnerIDSQL("user", "$1::text")
	rows, err := SelectRecords(ctx, r.session, "builders.records.findByMattermostUserId", sqlText, mattermostUserID)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return decodeUserRow(rows[0])
}

func (r *UsersRepo) FindByVMInstanceID(ctx context.Context, instanceID string) (*PlatformUserRecord, error) {
	rows, err := SelectRecords(ctx, r.session, "builders.records.findByComputerInstanceId", selectUsersSQL+" WHERE b.computer_instance_id = $1::text", instanceID)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return decodeUserRow(rows[0])
}

func (r *UsersRepo) ListByGateway(ctx context.Context, gatewayID string, filter IsolatedGatewayFilter) ([]PlatformUserRecord, error) {
	params := &SQLParams{}
	conds := []string{"b.gateway_id = " + params.Add(gatewayID, "text")}
	if filter.OpenClawStatus != "" {
		conds = append(conds, "b.openclaw_status = "+params.Add(filter.OpenClawStatus, "text"))
	}
	limitSQL := ""
	if filter.Limit > 0 {
		limitSQL = " LIMIT " + params.Add(filter.Limit, "integer")
	}
	rows, err := SelectRecords(ctx, r.session, "builders.records.listByGateway", selectUsersSQL+" WHERE "+strings.Join(conds, " AND ")+" ORDER BY b.uid"+limitSQL, params.Values...)
	if err != nil {
		return nil, err
	}
	return decodeUserRows(rows)
}

func (r *UsersRepo) ListSlugsByGateway(ctx context.Context, gatewayIDs []string) (map[string][]string, error) {
	out := make(map[string][]string, len(gatewayIDs))
	if len(gatewayIDs) == 0 {
		return out, nil
	}
	rows, err := SelectRecords(ctx, r.session, "builders.records.listSlugsByGateway", "SELECT gateway_id, slug FROM $schema.users WHERE gateway_id = ANY($1::text[]) AND slug IS NOT NULL ORDER BY gateway_id, uid", gatewayIDs)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		gatewayID, _ := rowString(row, "gateway_id")
		slug, _ := rowString(row, "slug")
		out[gatewayID] = append(out[gatewayID], slug)
	}
	return out, nil
}

func (r *UsersRepo) ListAdmitted(ctx context.Context) ([]PlatformUserRecord, error) {
	rows, err := SelectRecords(ctx, r.session, "builders.records.listAdmitted", selectUsersSQL+" WHERE b.admitted ORDER BY b.uid")
	if err != nil {
		return nil, err
	}
	return decodeUserRows(rows)
}

func (r *UsersRepo) ListAll(ctx context.Context) ([]PlatformUserRecord, error) {
	rows, err := SelectRecords(ctx, r.session, "builders.records.listAll", selectUsersSQL+" WHERE TRUE ORDER BY b.uid")
	if err != nil {
		return nil, err
	}
	return decodeUserRows(rows)
}

func (r *UsersRepo) List(ctx context.Context, page PageRequest) (UserPage, error) {
	params := &SQLParams{}
	where := "TRUE"
	if page.After != "" {
		anchors, err := SelectRecords(ctx, r.session, "builders.records.list", "SELECT created_at FROM $schema.users WHERE uid = $1::text", page.After)
		if err != nil {
			return UserPage{}, err
		}
		if len(anchors) == 0 {
			return UserPage{}, &MissingRecordError{Record: userKey(page.After)}
		}
		createdAt, hasCreated := rowInt64(anchors[0], "created_at")
		uidParam := params.Add(page.After, "text")
		if !hasCreated {
			where = fmt.Sprintf("b.created_at IS NULL AND b.uid < %s", uidParam)
		} else {
			where = fmt.Sprintf("(b.created_at IS NULL OR (b.created_at, b.uid) < (%s, %s))", params.Add(createdAt, "bigint"), uidParam)
		}
	}
	limitParam := params.Add(page.Limit+1, "integer")
	rows, err := SelectRecords(
		ctx, r.session, "builders.records.list",
		selectUsersSQL+" WHERE "+where+" ORDER BY b.created_at DESC NULLS LAST, b.uid DESC LIMIT "+limitParam,
		params.Values...,
	)
	if err != nil {
		return UserPage{}, err
	}
	items, err := decodeUserRows(rows[:min(len(rows), page.Limit)])
	if err != nil {
		return UserPage{}, err
	}
	var next *string
	if len(rows) > page.Limit && len(items) > 0 {
		n := items[len(items)-1].UID
		next = &n
	}
	return UserPage{Items: items, Next: next}, nil
}

func (r *UsersRepo) ListGatewayFenceHolders(ctx context.Context, gatewayID string) (GatewayFenceHolders, error) {
	rows, err := SelectRecords(
		ctx, r.session, "builders.records.listGatewayFenceHolders",
		selectUsersSQL+` WHERE b.gateway_id = $1::text OR b.computer_recovery_gateway_id = $1::text ORDER BY b.uid`,
		gatewayID,
	)
	if err != nil {
		return GatewayFenceHolders{}, err
	}
	var res GatewayFenceHolders
	for _, row := range rows {
		rec, err := decodeUserRow(row)
		if err != nil {
			return GatewayFenceHolders{}, err
		}
		if s, _ := rowString(row, "gateway_id"); s == gatewayID {
			res.Assigned = append(res.Assigned, *rec)
		}
		if s, _ := rowString(row, "computer_recovery_gateway_id"); s == gatewayID {
			res.ComputerRecovery = append(res.ComputerRecovery, *rec)
		}
	}
	return res, nil
}

func decodeUserRows(rows []map[string]any) ([]PlatformUserRecord, error) {
	out := make([]PlatformUserRecord, 0, len(rows))
	for _, row := range rows {
		rec, err := decodeUserRow(row)
		if err != nil {
			return nil, err
		}
		out = append(out, *rec)
	}
	return out, nil
}

func (r *UsersRepo) Create(ctx context.Context, input NewUserRecord) error {
	if input.AgentStoreShardID != nil && *input.AgentStoreShardID != "" && !IsValidAgentStoreShardID(*input.AgentStoreShardID) {
		return &MalformedRecordError{Record: userKey(input.UID), Detail: fmt.Sprintf("agentStoreShardId %q is invalid", *input.AgentStoreShardID)}
	}
	params := &SQLParams{}
	createdAtSQL, err := encodeColumn(col("createdAt", ColBigint), input.CreatedAt, params, nil)
	if err != nil {
		return err
	}
	var shardArg any
	if input.AgentStoreShardID != nil {
		shardArg = *input.AgentStoreShardID
	}
	shardSQL, err := encodeColumn(col("agentStoreShardId", ColText), shardArg, params, nil)
	if err != nil {
		return err
	}
	uidSQL := params.Add(input.UID, "text")
	sqlText := fmt.Sprintf(
		`INSERT INTO $schema.users AS b (uid, created_at, agent_store_shard_id)
		 VALUES (%s, %s, %s)
		 ON CONFLICT (uid) DO UPDATE SET created_at = EXCLUDED.created_at,
		   agent_store_shard_id = COALESCE(b.agent_store_shard_id, EXCLUDED.agent_store_shard_id)`,
		uidSQL, createdAtSQL, shardSQL,
	)
	_, err = r.session.Exec(ctx, "builders.records.create", userKey(input.UID), sqlText, params.Values...)
	return err
}

func (r *UsersRepo) Admit(ctx context.Context, uid string, input AdmitUserInput) error {
	if input.AgentStoreShardID != nil && *input.AgentStoreShardID != "" && !IsValidAgentStoreShardID(*input.AgentStoreShardID) {
		return &MalformedRecordError{Record: userKey(uid), Detail: fmt.Sprintf("agentStoreShardId %q is invalid", *input.AgentStoreShardID)}
	}
	var now *int64
	if containsServerNow(input.Persona) {
		n, err := ServerNowMillis(ctx, r.session)
		if err != nil {
			return err
		}
		now = &n
	}
	params := &SQLParams{}
	uidSQL := params.Add(uid, "text")
	slugSQL := params.Add(input.Slug, "text")
	personaSQL, err := encodeColumn(col("persona", ColJSONB), input.Persona, params, now)
	if err != nil {
		return err
	}
	createdSQL, err := encodeColumn(col("createdAt", ColBigint), input.CreatedAt, params, now)
	if err != nil {
		return err
	}
	startedSQL, err := encodeColumn(col("provisioningStartedAt", ColBigint), input.ProvisioningStartedAt, params, now)
	if err != nil {
		return err
	}
	var shardVal any
	if input.AgentStoreShardID != nil {
		shardVal = *input.AgentStoreShardID
	}
	shardSQL, err := encodeColumn(col("agentStoreShardId", ColText), shardVal, params, now)
	if err != nil {
		return err
	}
	sqlText := fmt.Sprintf(
		`INSERT INTO $schema.users AS b (uid, slug, persona, created_at, provisioning_started_at, agent_store_shard_id, admitted, provisioning_status)
		 VALUES (%s, %s, %s, %s, %s, %s, true, 'in_progress')
		 ON CONFLICT (uid) DO UPDATE SET slug = COALESCE(b.slug, EXCLUDED.slug), persona = EXCLUDED.persona,
		   created_at = COALESCE(b.created_at, EXCLUDED.created_at),
		   provisioning_started_at = EXCLUDED.provisioning_started_at,
		   agent_store_shard_id = COALESCE(b.agent_store_shard_id, EXCLUDED.agent_store_shard_id),
		   admitted = true, provisioning_status = EXCLUDED.provisioning_status
		 WHERE b.provisioning_status IS NULL AND (b.slug IS NULL OR b.slug = EXCLUDED.slug)
		   AND (b.agent_store_shard_id IS NULL OR EXCLUDED.agent_store_shard_id IS NULL OR b.agent_store_shard_id = EXCLUDED.agent_store_shard_id)
		 RETURNING b.revision`,
		uidSQL, slugSQL, personaSQL, createdSQL, startedSQL, shardSQL,
	)
	return r.session.Atomically(ctx, "builders.records.admit", func(fenced Session) error {
		tag, err := fenced.Exec(ctx, "builders.records.admit", userKey(uid), sqlText, params.Values...)
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			return nil
		}
		cur, err := r.getRawInTx(ctx, fenced, uid)
		if err != nil {
			return err
		}
		if cur == nil {
			return &MissingRecordError{Record: userKey(uid)}
		}
		if cur.Provisioning.Status != "" {
			return &FenceMismatchError{Record: userKey(uid), Fence: "absent", Expected: map[string]any{"provisioningStatus": nil}, Actual: map[string]any{"provisioningStatus": cur.Provisioning.Status}}
		}
		if cur.Slug != nil && *cur.Slug != input.Slug {
			return &FenceMismatchError{Record: userKey(uid), Fence: "present", Expected: map[string]any{"slug": input.Slug}, Actual: map[string]any{"slug": *cur.Slug}}
		}
		if cur.AgentStoreShardID != nil && input.AgentStoreShardID != nil && *cur.AgentStoreShardID != *input.AgentStoreShardID {
			return &FenceMismatchError{Record: userKey(uid), Fence: "present", Expected: map[string]any{"agentStoreShardId": *input.AgentStoreShardID}, Actual: map[string]any{"agentStoreShardId": *cur.AgentStoreShardID}}
		}
		return errors.New("admit left user unchanged")
	})
}

var userPatchTopColumns = map[string]ColumnSpec{
	"slug":                col("slug", ColText),
	"workspaceId":         col("workspaceId", ColText),
	"role":                col("role", ColText),
	"displayName":         col("displayName", ColText),
	"avatarObjectPath":    col("avatarObjectPath", ColText),
	"agentStoreShardId":   col("agentStoreShardId", ColText),
	"scheduleCheckpoint":  col("scheduleCheckpoint", ColJSONB),
	"workspaceCheckpoint": col("workspaceCheckpoint", ColJSONB),
}

var userPatchGroupColumns = map[string]map[string]ColumnSpec{
	"provisioning": {
		"status":       col("provisioningStatus", ColText),
		"startedAt":    col("provisioningStartedAt", ColBigint),
		"gitRepoUrl":   col("gitRepoUrl", ColText),
		"gitCreatedAt": col("gitCreatedAt", ColBigint),
	},
	"openclaw": {
		"status":        col("openclawStatus", ColText),
		"version":       col("openclawVersion", ColText),
		"agentId":       col("agentId", ColText),
		"customerDir":   col("customerDir", ColText, withColumn("user_dir")),
		"provisionedAt": col("provisionedAt", ColBigint),
		"mounted":       col("mounted", ColBoolean),
		"managedBy":     col("managedBy", ColText),
		"greeting":      col("greeting", ColJSONB),
		"toolchain":     col("toolchain", ColJSONB),
	},
	"home": {
		"computer":                 col("computer", ColJSONB),
		"homeCheckpoint":           col("homeCheckpoint", ColJSONB),
		"homeDisk":                 col("homeDisk", ColJSONB),
		"homeArchive":              col("homeArchive", ColJSONB),
		"homeStorage":              col("homeStorage", ColJSONB),
		"homeMigration":            col("homeMigration", ColJSONB),
		"homeErasure":              col("homeErasure", ColJSONB),
		"homeCapacity":             col("homeCapacity", ColJSONB),
		"projectStorageNativeBoot": col("projectStorageNativeBoot", ColJSONB),
	},
	"gateway": {
		"gatewayId":         col("gatewayId", ColText),
		"gatewayAssignedAt": col("gatewayAssignedAt", ColBigint),
		"gatewayProfile":    col("gatewayProfile", ColText),
		"controlUiEnabled":  col("controlUiEnabled", ColBoolean),
	},
}

var userLifecycleColumns = map[string]ColumnSpec{
	"status":      col("lifecycleStatus", ColText),
	"deletionId":  col("lifecycleDeletionId", ColText),
	"suspendedAt": col("lifecycleSuspendedAt", ColBigint),
	"eraseAfter":  col("lifecycleEraseAfter", ColBigint),
}

var userFenceColumns = map[string]ColumnSpec{
	"restoreFence":                     col("restoreFence", ColJSONB),
	"computerRecovery":                 col("computerRecovery", ColJSONB),
	"migration":                        col("migration", ColJSONB, withColumn("migration_marker")),
	"pendingNativeSchedulerRetirement": col("pendingNativeSchedulerRetirement", ColJSONB),
	"runtimeReset":                     col("runtimeReset", ColJSONB),
}

func (r *UsersRepo) getRawInTx(ctx context.Context, session Session, uid string) (*PlatformUserRecord, error) {
	rowsRaw, err := session.QueryRaw(ctx, selectUsersSQL+" WHERE b.uid = $1::text", uid)
	if err != nil {
		return nil, err
	}
	rows, err := scanRows(rowsRaw)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return decodeUserRow(rows[0])
}

func (r *UsersRepo) Patch(ctx context.Context, uid string, patch map[string]any, fence *UserFence) error {
	if rawShard, ok := patch["agentStoreShardId"].(string); ok && !IsValidAgentStoreShardID(rawShard) {
		return &MalformedRecordError{Record: userKey(uid), Detail: fmt.Sprintf("agentStoreShardId %q is invalid", rawShard)}
	}
	mmVal, hasMM := patch["mattermostUserId"]

	type assign struct {
		spec ColumnSpec
		val  any
	}
	var assigns []assign
	for k, v := range patch {
		if k == "mattermostUserId" {
			continue
		}
		if spec, ok := userPatchTopColumns[k]; ok {
			assigns = append(assigns, assign{spec, v})
			continue
		}
		if k == "accountLifecycle" {
			if isClearValue(v) {
				for _, spec := range userLifecycleColumns {
					assigns = append(assigns, assign{spec, Clear})
				}
				continue
			}
			lc, ok := v.(map[string]any)
			if !ok {
				return errors.New("user patch accountLifecycle must be a map or clear")
			}
			for lk, spec := range userLifecycleColumns {
				if lv, exists := lc[lk]; exists {
					assigns = append(assigns, assign{spec, lv})
				} else {
					assigns = append(assigns, assign{spec, nil})
				}
			}
			continue
		}
		if grp, ok := userPatchGroupColumns[k]; ok {
			gm, isMap := v.(map[string]any)
			if !isMap {
				return fmt.Errorf("user patch %s must be a map", k)
			}
			for gk, gv := range gm {
				spec, exists := grp[gk]
				if !exists {
					return fmt.Errorf("user patch %s.%s has no stored field", k, gk)
				}
				assigns = append(assigns, assign{spec, gv})
			}
			continue
		}
		return fmt.Errorf("user patch %s has no stored field", k)
	}

	applyFields := func(target Session) error {
		var now *int64
		for _, a := range assigns {
			if !isClearValue(a.val) && a.spec.Type == ColJSONB && containsServerNow(a.val) {
				n, err := ServerNowMillis(ctx, target)
				if err != nil {
					return err
				}
				now = &n
				break
			}
		}
		params := &SQLParams{}
		var sets []string
		for _, a := range assigns {
			if a.val == nil || isClearValue(a.val) {
				sets = append(sets, a.spec.Column+" = NULL")
			} else {
				enc, err := encodeColumn(a.spec, a.val, params, now)
				if err != nil {
					return err
				}
				sets = append(sets, a.spec.Column+" = "+enc)
			}
		}
		if len(sets) == 0 {
			sets = append(sets, "uid = uid")
		}
		conds := []string{"uid = " + params.Add(uid, "text")}
		if fence != nil {
			if fence.Revision != "" {
				conds = append(conds, "revision::text = "+params.Add(fence.Revision, "text"))
			}
			if fence.HasGatewayID {
				if fence.GatewayID == nil {
					conds = append(conds, "gateway_id IS NULL")
				} else {
					conds = append(conds, "gateway_id = "+params.Add(*fence.GatewayID, "text"))
				}
			}
			if fence.ProvisioningStatus == "absent" {
				conds = append(conds, "provisioning_status IS NULL")
			} else if fence.ProvisioningStatus != "" {
				conds = append(conds, "provisioning_status = "+params.Add(fence.ProvisioningStatus, "text"))
			}
		}
		if shardVal, ok := patch["agentStoreShardId"].(string); ok {
			conds = append(conds, fmt.Sprintf("(agent_store_shard_id IS NULL OR agent_store_shard_id = %s)", params.Add(shardVal, "text")))
		}
		sqlText := fmt.Sprintf("UPDATE $schema.users SET %s WHERE %s RETURNING revision", strings.Join(sets, ", "), strings.Join(conds, " AND "))

		hasFences := fence != nil && (fence.Revision != "" || fence.HasGatewayID || fence.ProvisioningStatus != "")
		if !hasFences && patch["agentStoreShardId"] == nil {
			tag, err := target.Exec(ctx, "builders.records.patch", userKey(uid), sqlText, params.Values...)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return &MissingRecordError{Record: userKey(uid)}
			}
			return nil
		}
		return target.Atomically(ctx, "builders.records.patch", func(fenced Session) error {
			tag, err := fenced.Exec(ctx, "builders.records.patch", userKey(uid), sqlText, params.Values...)
			if err != nil {
				return err
			}
			if tag.RowsAffected() > 0 {
				return nil
			}
			cur, err := r.getRawInTx(ctx, fenced, uid)
			if err != nil {
				return err
			}
			if cur == nil {
				return &MissingRecordError{Record: userKey(uid)}
			}
			if fence != nil {
				if fence.Revision != "" && fence.Revision != cur.Revision {
					return &FenceMismatchError{Record: userKey(uid), Fence: "revision", Expected: fence.Revision, Actual: cur.Revision}
				}
				if fence.HasGatewayID {
					var curGW *string
					if cur.Gateway != nil {
						curGW = &cur.Gateway.GatewayID
					}
					if (fence.GatewayID == nil) != (curGW == nil) || (fence.GatewayID != nil && curGW != nil && *fence.GatewayID != *curGW) {
						return &FenceMismatchError{Record: userKey(uid), Fence: "gatewayId", Expected: fence.GatewayID, Actual: curGW}
					}
				}
				if fence.ProvisioningStatus == "absent" && cur.Provisioning.Status != "" {
					return &FenceMismatchError{Record: userKey(uid), Fence: "absent", Expected: nil, Actual: cur.Provisioning.Status}
				}
				if fence.ProvisioningStatus != "" && fence.ProvisioningStatus != "absent" && fence.ProvisioningStatus != cur.Provisioning.Status {
					return &FenceMismatchError{Record: userKey(uid), Fence: "status", Expected: fence.ProvisioningStatus, Actual: cur.Provisioning.Status}
				}
			}
			if shardVal, ok := patch["agentStoreShardId"].(string); ok && cur.AgentStoreShardID != nil && *cur.AgentStoreShardID != shardVal {
				return &FenceMismatchError{Record: userKey(uid), Fence: "present", Expected: shardVal, Actual: *cur.AgentStoreShardID}
			}
			return errors.New("patch left user unchanged")
		})
	}

	if !hasMM {
		return applyFields(r.session)
	}
	return r.session.Atomically(ctx, "builders.records.patch", func(tx Session) error {
		if err := applyFields(tx); err != nil {
			return err
		}
		if mmVal == nil || isClearValue(mmVal) {
			return ClearManagedChannelIdentity(ctx, tx, "builders.records.patch", userKey(uid), "user", uid)
		}
		mmID, ok := mmVal.(string)
		if !ok {
			return errors.New("mattermostUserId must be a string")
		}
		return LinkChannelIdentity(ctx, tx, "builders.records.patch", userKey(uid), ChannelIdentity{
			Provider:       ManagedChannelProvider,
			Installation:   ManagedChannelInstallation,
			ExternalUserID: mmID,
			OwnerKind:      "user",
			OwnerID:        uid,
		}, "builder", "mattermostUserId")
	})
}

func (r *UsersRepo) SetGatewayMirror(ctx context.Context, uid string, mirror any, fence *UserFence) error {
	if isClearValue(mirror) || mirror == nil {
		return r.Patch(ctx, uid, map[string]any{
			"gateway": map[string]any{
				"gatewayId":         Clear,
				"gatewayAssignedAt": Clear,
				"gatewayProfile":    Clear,
				"controlUiEnabled":  Clear,
			},
		}, fence)
	}
	return r.Patch(ctx, uid, map[string]any{"gateway": mirror}, fence)
}

func (r *UsersRepo) AddAgents(ctx context.Context, uid string, agentIDs []string) error {
	if len(agentIDs) == 0 {
		return nil
	}
	tag, err := r.session.Exec(
		ctx, "builders.records.addAgents", userKey(uid),
		`WITH touched AS (UPDATE $schema.users SET uid = uid WHERE uid = $1::text RETURNING uid),
		 roster AS (INSERT INTO $schema.user_agents (uid, agent_id)
		   SELECT DISTINCT touched.uid, agent.id FROM touched, unnest($2::text[]) AS agent (id) ON CONFLICT DO NOTHING)
		 SELECT uid FROM touched`,
		uid, agentIDs,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return &MissingRecordError{Record: userKey(uid)}
	}
	return nil
}

// ErrUserMoving reports that a move between gateways holds the user, whose
// projects and agents must not change until it settles.
var ErrUserMoving = errors.New("user is moving between gateways")

// A move clears its fence at cutover, but compares the user's agents until its
// operation ends.
const userMoving = `(u.migration_marker IS NOT NULL OR EXISTS (
	SELECT 1 FROM $schema.operations o WHERE o.kind = 'migrate-user' AND o.status = 'running' AND o.input_uid = u.uid))`

// refuseWhile locks the user row, so a move cannot start before the caller
// commits, and returns ErrUserMoving if moving is true for the locked row.
// Callers may update the row later; a shared lock would let two of them
// deadlock there.
func refuseWhile(ctx context.Context, session Session, moving string, args ...any) error {
	var held bool
	err := session.QueryRow(ctx, "builders.records.moving", "SELECT "+moving+" FROM $schema.users u WHERE u.uid = $1::text FOR NO KEY UPDATE", args...).Scan(&held)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err == nil && held {
		err = ErrUserMoving
	}
	return err
}

func refuseWhileMoving(ctx context.Context, session Session, uid string) error {
	return refuseWhile(ctx, session, userMoving, uid)
}

// RefuseWhileMoving returns ErrUserMoving while a move holds the user. In a
// transaction it also keeps a move from starting until the commit. Call it
// before the first write.
func (r *UsersRepo) RefuseWhileMoving(ctx context.Context, uid string) error {
	return refuseWhileMoving(ctx, r.session, uid)
}

// ErrAccountInactive reports that the account is suspended, being deleted or
// gone.
var ErrAccountInactive = errors.New("account is not active")

func refuseSetup(ctx context.Context, session Session, uid string) error {
	var inactive, moving bool
	err := session.QueryRow(ctx, "builders.records.setup", "SELECT coalesce(u.lifecycle_status, 'active') <> 'active', "+userMoving+" FROM $schema.users u WHERE u.uid = $1::text FOR NO KEY UPDATE", uid).Scan(&inactive, &moving)
	switch {
	case errors.Is(err, pgx.ErrNoRows) || err == nil && inactive:
		// A closed account never becomes ready, so this comes before the move,
		// which callers retry.
		return ErrAccountInactive
	case err == nil && moving:
		return ErrUserMoving
	}
	return err
}

// RefuseSetup locks and refuses like RefuseWhileMoving, but first returns
// ErrAccountInactive for an account that must not get new projects, agents or
// credentials.
func (r *UsersRepo) RefuseSetup(ctx context.Context, uid string) error {
	return refuseSetup(ctx, r.session, uid)
}

// RegisterAgents adds agents like AddAgents, but returns ErrUserMoving if one
// of them is new while a move holds the user.
func (r *UsersRepo) RegisterAgents(ctx context.Context, uid string, agentIDs []string) error {
	return r.session.Atomically(ctx, "builders.records.registerAgents", func(session Session) error {
		if err := refuseWhile(
			ctx, session,
			userMoving+` AND EXISTS (
			   SELECT 1 FROM unnest($2::text[]) AS agent (id)
			   WHERE NOT EXISTS (SELECT 1 FROM $schema.user_agents a WHERE a.uid = u.uid AND a.agent_id = agent.id))`,
			uid, agentIDs,
		); err != nil {
			return err
		}
		return (&UsersRepo{session: session}).AddAgents(ctx, uid, agentIDs)
	})
}

func (r *UsersRepo) RemoveAgents(ctx context.Context, uid string, agentIDs []string) error {
	if len(agentIDs) == 0 {
		return nil
	}
	tag, err := r.session.Exec(
		ctx, "builders.records.removeAgents", userKey(uid),
		`WITH touched AS (UPDATE $schema.users SET uid = uid WHERE uid = $1::text RETURNING uid),
		 roster AS (DELETE FROM $schema.user_agents a USING touched WHERE a.uid = touched.uid AND a.agent_id = ANY($2::text[]))
		 SELECT uid FROM touched`,
		uid, agentIDs,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return &MissingRecordError{Record: userKey(uid)}
	}
	return nil
}

func (r *UsersRepo) SetActivatedAgents(ctx context.Context, uid string, activatedAgents []string) error {
	tag, err := r.session.Exec(
		ctx, "builders.records.setActivatedAgents", userKey(uid),
		"UPDATE $schema.users SET activated_agents = $2::text[] WHERE uid = $1::text RETURNING revision",
		uid, activatedAgents,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return &MissingRecordError{Record: userKey(uid)}
	}
	return nil
}

func (r *UsersRepo) SetActivationLease(ctx context.Context, uid string, lease any, fence ActivationLeaseFence) error {
	var now *int64
	if !isClearValue(lease) && containsServerNow(lease) {
		n, err := ServerNowMillis(ctx, r.session)
		if err != nil {
			return err
		}
		now = &n
	}
	params := &SQLParams{}
	var valSQL string
	if lease == nil || isClearValue(lease) {
		valSQL = "NULL"
	} else {
		var err error
		valSQL, err = encodeColumn(col("activationLease", ColJSONB), lease, params, now)
		if err != nil {
			return err
		}
	}
	conds := []string{"uid = " + params.Add(uid, "text")}
	if fence.HasLeaseID {
		if fence.LeaseID == nil {
			conds = append(conds, "lease_id IS NULL")
		} else {
			conds = append(conds, "lease_id = "+params.Add(*fence.LeaseID, "text"))
		}
	}
	if fence.HasGeneration {
		if fence.Generation == nil {
			conds = append(conds, "lease_generation IS NULL")
		} else {
			conds = append(conds, "lease_generation = "+params.Add(*fence.Generation, "integer"))
		}
	}
	if len(fence.Statuses) > 0 {
		conds = append(conds, "lease_status = ANY("+params.Add(fence.Statuses, "text[]")+")")
	}
	sqlText := fmt.Sprintf("UPDATE $schema.users SET activation_lease = %s WHERE %s RETURNING revision", valSQL, strings.Join(conds, " AND "))

	return r.session.Atomically(ctx, "builders.records.setActivationLease", func(fenced Session) error {
		tag, err := fenced.Exec(ctx, "builders.records.setActivationLease", userKey(uid), sqlText, params.Values...)
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			return nil
		}
		cur, err := r.getRawInTx(ctx, fenced, uid)
		if err != nil {
			return err
		}
		if cur == nil {
			return &MissingRecordError{Record: userKey(uid)}
		}
		return &FenceMismatchError{Record: userKey(uid), Fence: "leaseId", Expected: fence.LeaseID, Actual: cur.ActivationLease}
	})
}

func (r *UsersRepo) SetFence(ctx context.Context, uid, fenceName string, value any, expected any) error {
	spec, ok := userFenceColumns[fenceName]
	if !ok {
		return fmt.Errorf("user fence %s has no stored field", fenceName)
	}
	var now *int64
	if !isClearValue(value) && containsServerNow(value) {
		n, err := ServerNowMillis(ctx, r.session)
		if err != nil {
			return err
		}
		now = &n
	}
	params := &SQLParams{}
	var valSQL string
	if nilFenceValue(value) || isClearValue(value) {
		valSQL = "NULL"
	} else {
		var err error
		valSQL, err = encodeColumn(spec, value, params, now)
		if err != nil {
			return err
		}
	}
	conds := []string{"uid = " + params.Add(uid, "text")}
	// An omitted expectation is unconditional. A typed nil carries the
	// explicit assertion that no fence was present in the snapshot.
	if expected != nil && nilFenceValue(expected) {
		expected = "absent"
	}
	if expected == "absent" {
		conds = append(conds, spec.Column+" IS NULL")
	} else if expected != nil {
		b, err := json.Marshal(expected)
		if err != nil {
			return err
		}
		conds = append(conds, fmt.Sprintf("%s = %s", spec.Column, params.Add(string(b), "jsonb")))
	}
	sqlText := fmt.Sprintf("UPDATE $schema.users SET %s = %s WHERE %s RETURNING revision", spec.Column, valSQL, strings.Join(conds, " AND "))
	if expected == nil {
		tag, err := r.session.Exec(ctx, "builders.records.setFence", userKey(uid), sqlText, params.Values...)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return &MissingRecordError{Record: userKey(uid)}
		}
		return nil
	}
	return r.session.Atomically(ctx, "builders.records.setFence", func(fenced Session) error {
		tag, err := fenced.Exec(ctx, "builders.records.setFence", userKey(uid), sqlText, params.Values...)
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			return nil
		}
		cur, err := r.getRawInTx(ctx, fenced, uid)
		if err != nil {
			return err
		}
		if cur == nil {
			return &MissingRecordError{Record: userKey(uid)}
		}
		return &FenceMismatchError{Record: userKey(uid), Fence: fenceName, Expected: expected, Actual: cur.Fences}
	})
}

func (r *UsersRepo) Delete(ctx context.Context, uid string) error {
	_, err := r.session.Exec(ctx, "builders.records.delete", userKey(uid), "DELETE FROM $schema.users WHERE uid = $1::text", uid)
	return err
}

type UserAccountsRepo struct {
	session Session
}

var userAccountsTable = TableSpec{
	Table:      "user_accounts",
	Aggregate:  "user-account",
	KeyColumns: []string{"uid"},
	Columns: []ColumnSpec{
		col("uid", ColText),
		col("name", ColText),
		col("email", ColText),
		col("createdAt", ColBigint),
	},
}

func decodeUserAccountRow(row map[string]any) UserAccountRecord {
	uid, _ := rowString(row, "uid")
	name, _ := rowString(row, "name")
	email, _ := rowString(row, "email")
	createdAt, _ := rowInt64(row, "created_at")
	return UserAccountRecord{
		UID:       uid,
		Name:      name,
		Email:     email,
		CreatedAt: createdAt,
		Revision:  revisionOfRow(row),
	}
}

func (r *UserAccountsRepo) Get(ctx context.Context, uid string) (*UserAccountRecord, error) {
	row, err := SelectByKey(ctx, r.session, "users.accounts.get", RecordTarget{Table: userAccountsTable, Key: []any{uid}})
	if err != nil || row == nil {
		return nil, err
	}
	acc := decodeUserAccountRow(row)
	return &acc, nil
}

func (r *UserAccountsRepo) GetMany(ctx context.Context, uids []string) (map[string]UserAccountRecord, error) {
	out := make(map[string]UserAccountRecord)
	if len(uids) == 0 {
		return out, nil
	}
	rows, err := SelectRecords(ctx, r.session, "users.accounts.getMany", "SELECT * FROM $schema.user_accounts WHERE uid = ANY($1::text[]) ORDER BY uid", uids)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		acc := decodeUserAccountRow(row)
		out[acc.UID] = acc
	}
	return out, nil
}

func (r *UserAccountsRepo) ListAll(ctx context.Context) ([]UserAccountRecord, error) {
	rows, err := SelectRecords(ctx, r.session, "users.accounts.listAll", "SELECT * FROM $schema.user_accounts ORDER BY uid")
	if err != nil {
		return nil, err
	}
	out := make([]UserAccountRecord, 0, len(rows))
	for _, row := range rows {
		out = append(out, decodeUserAccountRow(row))
	}
	return out, nil
}

func (r *UserAccountsRepo) Create(ctx context.Context, account UserAccountRecord) error {
	return InsertRecord(ctx, r.session, "users.accounts.create", userAccountsTable, map[string]any{
		"uid":       account.UID,
		"name":      account.Name,
		"email":     account.Email,
		"createdAt": account.CreatedAt,
	}, false)
}

type AgentStoresRepo struct {
	session Session
}

var agentStoresTable = TableSpec{
	Table:      "agent_stores",
	Aggregate:  "agent-store",
	KeyColumns: []string{"uid", "store_key"},
	Columns: []ColumnSpec{
		col("uid", ColText),
		col("storeKey", ColText),
		col("storeId", ColText),
		col("agentId", ColText),
		col("family", ColText),
		col("schema", ColText),
		col("gatewayId", ColText),
		col("generation", ColInteger),
		col("assignmentEpoch", ColInteger),
		col("recordedAt", ColBigint),
	},
}

func AgentStoreKeyOf(rec AgentStoreRecord) (string, error) {
	switch rec.Kind {
	case "gateway-state":
		return "_gateway-state", nil
	case "auxiliary":
		return "_gateway-" + rec.Family, nil
	default:
		if strings.HasPrefix(rec.AgentID, "_") {
			return "", fmt.Errorf("agent store id %s collides with reserved gateway store keys", rec.AgentID)
		}
		return rec.AgentID, nil
	}
}

func (r *AgentStoresRepo) List(ctx context.Context, uid string) ([]AgentStoreRecord, error) {
	rows, err := SelectRecords(ctx, r.session, "builders.agentStores.list", "SELECT * FROM $schema.agent_stores WHERE uid = $1::text ORDER BY store_key", uid)
	if err != nil {
		return nil, err
	}
	out := make([]AgentStoreRecord, 0, len(rows))
	for _, row := range rows {
		kind, _ := rowString(row, "store_kind")
		storeKey, _ := rowString(row, "store_key")
		storeID, _ := rowString(row, "store_id")
		schema, _ := rowString(row, "schema")
		rec := AgentStoreRecord{
			Kind:     kind,
			StoreID:  storeID,
			Schema:   schema,
			Revision: revisionOfRow(row),
		}
		rec.RecordedAt, _ = rowInt64(row, "recorded_at")
		if s, ok := rowString(row, "gateway_id"); ok {
			rec.GatewayID = &s
		}
		if g, ok := rowInt(row, "generation"); ok {
			rec.Generation = &g
		}
		if e, ok := rowInt(row, "assignment_epoch"); ok {
			rec.AssignmentEpoch = &e
		}
		switch kind {
		case "auxiliary":
			rec.Family, _ = rowString(row, "family")
		case "agent":
			rec.AgentID = storeKey
		}
		out = append(out, rec)
	}
	return out, nil
}

func (r *AgentStoresRepo) NamesStore(ctx context.Context, schema, storeID string) (bool, error) {
	rows, err := SelectRecords(ctx, r.session, "builders.agentStores.namesStore", "SELECT uid FROM $schema.agent_stores WHERE schema = $1::text OR store_id = $2::text LIMIT 1", schema, storeID)
	return len(rows) > 0, err
}

func (r *AgentStoresRepo) Put(ctx context.Context, uid string, rec AgentStoreRecord) error {
	storeKey, err := AgentStoreKeyOf(rec)
	if err != nil {
		return err
	}
	var agentID, family any
	if rec.Kind == "agent" {
		agentID = rec.AgentID
	}
	if rec.Kind == "auxiliary" {
		family = rec.Family
	}
	return InsertRecord(ctx, r.session, "builders.agentStores.put", agentStoresTable, map[string]any{
		"uid":             uid,
		"storeKey":        storeKey,
		"storeId":         rec.StoreID,
		"agentId":         agentID,
		"family":          family,
		"schema":          rec.Schema,
		"gatewayId":       rec.GatewayID,
		"generation":      rec.Generation,
		"assignmentEpoch": rec.AssignmentEpoch,
		"recordedAt":      rec.RecordedAt,
	}, true)
}

func (r *AgentStoresRepo) Delete(ctx context.Context, uid, storeKey string) error {
	return DeleteRecord(ctx, r.session, "builders.agentStores.delete", RecordTarget{Table: agentStoresTable, Key: []any{uid, storeKey}}, nil)
}

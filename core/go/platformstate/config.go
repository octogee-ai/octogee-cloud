package platformstate

import (
	"context"
	"maps"
)

const (
	orchestratorID     = "orchestrator"
	writerQuiescenceID = "platformMigrationWriterQuiescence"
	mattermostAdminID  = "mattermostAdmin"
)

type SharedGatewayAutoscalingConfig struct {
	Enabled            bool `json:"enabled"`
	BuildersPerGateway int  `json:"buildersPerGateway"`
}

type OrchestratorConfig struct {
	SharedGatewayAutoscaling     *SharedGatewayAutoscalingConfig `json:"sharedGatewayAutoscaling"`
	SizingProfiles               map[string]any                  `json:"sizingProfiles"`
	DefaultGatewayID             *string                         `json:"defaultGatewayId"`
	DisposableGatewayIdleMs      *int64                          `json:"disposableGatewayIdleMs"`
	PlacementUpdatedAt           *int64                          `json:"placementUpdatedAt"`
	PlacementUpdatedBy           *string                         `json:"placementUpdatedBy"`
	PlacementAutomationOwner     string                          `json:"placementAutomationOwner"`
	PlacementAutomationYieldedAt *int64                          `json:"placementAutomationYieldedAt"`
	Revision                     string                          `json:"revision"`
}

type PlatformConfigEntry struct {
	Key       string         `json:"key"`
	Value     map[string]any `json:"value"`
	UpdatedAt *int64         `json:"updatedAt"`
	UpdatedBy *string        `json:"updatedBy"`
	Revision  string         `json:"revision"`
}

type MattermostAdminIdentity struct {
	UserID    string  `json:"userId"`
	ProxyURL  *string `json:"proxyUrl"`
	UpdatedAt int64   `json:"updatedAt"`
	Revision  string  `json:"revision"`
}

var orchestratorTable = TableSpec{
	Table:      "orchestrator_config",
	Aggregate:  "orchestrator-config",
	KeyColumns: []string{"id"},
	Columns: []ColumnSpec{
		col("id", ColText),
		col("sharedAutoscalingEnabled", ColBoolean),
		col("sharedUsersPerGateway", ColInteger, withColumn("shared_users_per_gateway")),
		col("defaultGatewayId", ColText, withNullAsNull()),
		col("disposableGatewayIdleMs", ColBigint, withNullAsNull()),
		col("placementUpdatedAt", ColBigint, withNullAsNull()),
		col("placementUpdatedBy", ColText, withNullAsNull()),
		col("placementAutomationOwner", ColText),
		col("placementAutomationYieldedAt", ColBigint, withNullAsNull()),
		col("sizingProfiles", ColJSONB),
	},
	ImmutableFields: []string{"id"},
}

var platformConfigTable = TableSpec{
	Table:      "platform_config",
	Aggregate:  "platform-config",
	KeyColumns: []string{"key"},
	Columns: []ColumnSpec{
		col("key", ColText),
		col("value", ColJSONB),
		col("updatedAt", ColBigint, withNullAsNull()),
		col("updatedBy", ColText, withNullAsNull()),
	},
}

var writerQuiescenceTable = TableSpec{
	Table:      "writer_quiescence",
	Aggregate:  "writer-quiescence",
	KeyColumns: []string{"id"},
	Columns: []ColumnSpec{
		col("id", ColText),
		col("record", ColJSONB),
	},
}

var mattermostAdminTable = TableSpec{
	Table:      "channel_host_admin",
	Aggregate:  "mattermost-admin",
	KeyColumns: []string{"id"},
	Columns: []ColumnSpec{
		col("id", ColText),
		col("userId", ColText),
		col("proxyUrl", ColText, withNullAsNull()),
		col("updatedAt", ColBigint),
	},
}

type ConfigRepo struct {
	session Session
}

func (r *ConfigRepo) GetOrchestrator(ctx context.Context) (*OrchestratorConfig, error) {
	return r.orchestrator(ctx, true)
}

// GetStoredOrchestrator preserves a missing autoscaling pair for conditional imports.
func (r *ConfigRepo) GetStoredOrchestrator(ctx context.Context) (*OrchestratorConfig, error) {
	return r.orchestrator(ctx, false)
}

func (r *ConfigRepo) orchestrator(ctx context.Context, defaults bool) (*OrchestratorConfig, error) {
	row, err := SelectByKey(ctx, r.session, "config.orchestrator.get", RecordTarget{Table: orchestratorTable, Key: []any{orchestratorID}})
	if err != nil || row == nil {
		return nil, err
	}
	var c OrchestratorConfig
	// Kind can create this row by installing only a sizing profile. Match
	// parseSharedGatewayAutoscalingConfig(undefined) for the absent pair.
	enabled, hasEnabled := rowBool(row, "shared_autoscaling_enabled")
	perGW, hasLimit := rowInt(row, "shared_users_per_gateway")
	if row["shared_autoscaling_enabled"] == nil && row["shared_users_per_gateway"] == nil {
		enabled, perGW = true, 10
	} else if !hasEnabled || !hasLimit || perGW < 2 {
		return nil, &MalformedRecordError{Record: RecordKey{Aggregate: orchestratorTable.Aggregate, Key: orchestratorID}, Detail: "invalid shared gateway autoscaling configuration"}
	}
	if defaults || hasEnabled {
		c.SharedGatewayAutoscaling = &SharedGatewayAutoscalingConfig{Enabled: enabled, BuildersPerGateway: perGW}
	}
	c.SizingProfiles, _ = row["sizing_profiles"].(map[string]any)
	if c.SizingProfiles == nil {
		c.SizingProfiles = map[string]any{}
	}
	if v, ok := rowString(row, "default_gateway_id"); ok {
		c.DefaultGatewayID = &v
	}
	if v, ok := rowInt64(row, "disposable_gateway_idle_ms"); ok {
		c.DisposableGatewayIdleMs = &v
	}
	if v, ok := rowInt64(row, "placement_updated_at"); ok {
		c.PlacementUpdatedAt = &v
	}
	if v, ok := rowString(row, "placement_updated_by"); ok {
		c.PlacementUpdatedBy = &v
	}
	c.PlacementAutomationOwner, _ = rowString(row, "placement_automation_owner")
	if v, ok := rowInt64(row, "placement_automation_yielded_at"); ok {
		c.PlacementAutomationYieldedAt = &v
	}
	c.Revision = revisionOfRow(row)
	return &c, nil
}

func (r *ConfigRepo) GetSizingProfile(ctx context.Context, sizingKey string) (map[string]any, error) {
	cfg, err := r.GetOrchestrator(ctx)
	if err != nil {
		return nil, err
	}
	if cfg != nil {
		if prof, ok := cfg.SizingProfiles[sizingKey].(map[string]any); ok {
			return prof, nil
		}
	}
	return nil, &MissingRecordError{Record: RecordKey{Aggregate: "orchestrator-config", Key: orchestratorID + "/sizingProfiles/" + sizingKey}}
}

func (r *ConfigRepo) PatchOrchestrator(ctx context.Context, patch map[string]any, revision string) error {
	fields := make(map[string]any, len(patch))
	maps.Copy(fields, patch)
	if auto, ok := fields["sharedGatewayAutoscaling"].(map[string]any); ok {
		delete(fields, "sharedGatewayAutoscaling")
		fields["sharedAutoscalingEnabled"] = auto["enabled"]
		fields["sharedUsersPerGateway"] = auto["buildersPerGateway"]
	}
	if revision != "" {
		return UpdateRecord(ctx, r.session, "config.orchestrator.patch", RecordTarget{Table: orchestratorTable, Key: []any{orchestratorID}}, fields, RevisionFence(revision))
	}
	_, err := UpsertRecord(ctx, r.session, "config.orchestrator.patch", orchestratorTable, map[string]any{"id": orchestratorID}, fields)
	return err
}

func (r *ConfigRepo) GetPlatformConfig(ctx context.Context, key string) (*PlatformConfigEntry, error) {
	row, err := SelectByKey(ctx, r.session, "config.platform.get", RecordTarget{Table: platformConfigTable, Key: []any{key}})
	if err != nil || row == nil {
		return nil, err
	}
	k, _ := rowString(row, "key")
	val, _ := row["value"].(map[string]any)
	var updatedAt *int64
	if v, ok := rowInt64(row, "updated_at"); ok {
		updatedAt = &v
	}
	var updatedBy *string
	if v, ok := rowString(row, "updated_by"); ok {
		updatedBy = &v
	}
	return &PlatformConfigEntry{
		Key:       k,
		Value:     val,
		UpdatedAt: updatedAt,
		UpdatedBy: updatedBy,
		Revision:  revisionOfRow(row),
	}, nil
}

func (r *ConfigRepo) PutPlatformConfig(ctx context.Context, key string, value map[string]any, updatedBy string, updatedAt any) error {
	return InsertRecord(ctx, r.session, "config.platform.put", platformConfigTable, map[string]any{
		"key":       key,
		"value":     value,
		"updatedBy": updatedBy,
		"updatedAt": updatedAt,
	}, true)
}

func (r *ConfigRepo) DeletePlatformConfig(ctx context.Context, key string) error {
	return DeleteRecord(ctx, r.session, "config.platform.delete", RecordTarget{Table: platformConfigTable, Key: []any{key}}, nil)
}

func (r *ConfigRepo) GetWriterQuiescence(ctx context.Context) (map[string]any, string, error) {
	row, err := SelectByKey(ctx, r.session, "config.writerQuiescence.get", RecordTarget{Table: writerQuiescenceTable, Key: []any{writerQuiescenceID}})
	if err != nil || row == nil {
		return nil, "", err
	}
	rec, _ := row["record"].(map[string]any)
	return rec, revisionOfRow(row), nil
}

func (r *ConfigRepo) PutWriterQuiescence(ctx context.Context, record map[string]any) error {
	cleaned := make(map[string]any, len(record))
	maps.Copy(cleaned, record)
	delete(cleaned, "revision")
	return InsertRecord(ctx, r.session, "config.writerQuiescence.put", writerQuiescenceTable, map[string]any{
		"id":     writerQuiescenceID,
		"record": cleaned,
	}, true)
}

func (r *ConfigRepo) DeleteWriterQuiescence(ctx context.Context) error {
	return DeleteRecord(ctx, r.session, "config.writerQuiescence.delete", RecordTarget{Table: writerQuiescenceTable, Key: []any{writerQuiescenceID}}, nil)
}

func (r *ConfigRepo) GetMattermostAdmin(ctx context.Context) (*MattermostAdminIdentity, error) {
	row, err := SelectByKey(ctx, r.session, "config.mattermostAdmin.get", RecordTarget{Table: mattermostAdminTable, Key: []any{mattermostAdminID}})
	if err != nil || row == nil {
		return nil, err
	}
	userID, _ := rowString(row, "user_id")
	var proxyURL *string
	if v, ok := rowString(row, "proxy_url"); ok {
		proxyURL = &v
	}
	updatedAt, _ := rowInt64(row, "updated_at")
	return &MattermostAdminIdentity{
		UserID:    userID,
		ProxyURL:  proxyURL,
		UpdatedAt: updatedAt,
		Revision:  revisionOfRow(row),
	}, nil
}

func (r *ConfigRepo) PutMattermostAdmin(ctx context.Context, userID string, proxyURL *string, updatedAt any) error {
	return InsertRecord(ctx, r.session, "config.mattermostAdmin.put", mattermostAdminTable, map[string]any{
		"id":        mattermostAdminID,
		"userId":    userID,
		"proxyUrl":  proxyURL,
		"updatedAt": updatedAt,
	}, true)
}

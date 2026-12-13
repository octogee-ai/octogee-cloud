package platformstate

import (
	"context"
	"maps"
)

const (
	sharedPoolScalerID = "sharedPoolScaler"
	platformReleaseID  = "platformRelease"
)

type SharedPoolScalerState struct {
	SchemaVersion  int              `json:"schemaVersion"`
	ActionSequence int64            `json:"actionSequence"`
	LastActionAt   *int64           `json:"lastActionAt"`
	Replacements   []map[string]any `json:"replacements"`
	LastAction     map[string]any   `json:"lastAction,omitempty"`
	UpdatedAt      *int64           `json:"updatedAt,omitempty"`
	Revision       string           `json:"revision"`
}

type SharedPoolScalerFence struct {
	Revision       string
	ActionSequence *int64
}

type PlatformReleaseRecord struct {
	SchemaVersion     int     `json:"schemaVersion"`
	PayloadHash       string  `json:"payloadHash"`
	ImageTag          string  `json:"imageTag"`
	OpenClawSourceSHA *string `json:"openclawSourceSha"`
	WrittenAt         int64   `json:"writtenAt"`
	Revision          string  `json:"revision"`
}

var scalerTable = TableSpec{
	Table:      "shared_pool_scaler_state",
	Aggregate:  "shared-pool-scaler",
	KeyColumns: []string{"id"},
	Columns: []ColumnSpec{
		col("id", ColText),
		col("schemaVersion", ColInteger),
		col("actionSequence", ColBigint),
		col("lastActionAt", ColBigint, withNullAsNull()),
		col("replacements", ColJSONB),
		col("lastAction", ColJSONB),
		col("updatedAt", ColBigint),
	},
	ImmutableFields: []string{"id", "schemaVersion"},
}

var platformReleaseTable = TableSpec{
	Table:      "platform_release_record",
	Aggregate:  "platform-release",
	KeyColumns: []string{"id"},
	Columns: []ColumnSpec{
		col("id", ColText),
		col("schemaVersion", ColInteger),
		col("payloadHash", ColText),
		col("imageTag", ColText),
		col("openclawSourceSha", ColText, withNullAsNull()),
		col("writtenAt", ColBigint),
	},
}

var (
	scalerKey          = RecordKey{Aggregate: "shared-pool-scaler", Key: sharedPoolScalerID}
	scalerColActionSeq = col("actionSequence", ColBigint)
)

type ControllerStateRepo struct {
	session Session
}

func decodeScalerRow(row map[string]any) SharedPoolScalerState {
	sv, _ := rowInt(row, "schema_version")
	seq, _ := rowInt64(row, "action_sequence")
	var lastAt *int64
	if v, ok := rowInt64(row, "last_action_at"); ok {
		lastAt = &v
	}
	var updatedAt *int64
	if v, ok := rowInt64(row, "updated_at"); ok {
		updatedAt = &v
	}
	repls := []map[string]any{}
	if arr, ok := row["replacements"].([]any); ok {
		for _, item := range arr {
			if m, ok := item.(map[string]any); ok {
				repls = append(repls, m)
			}
		}
	}
	lastAction, _ := row["last_action"].(map[string]any)
	return SharedPoolScalerState{
		SchemaVersion:  sv,
		ActionSequence: seq,
		LastActionAt:   lastAt,
		Replacements:   repls,
		LastAction:     lastAction,
		UpdatedAt:      updatedAt,
		Revision:       revisionOfRow(row),
	}
}

func (r *ControllerStateRepo) GetSharedPoolScaler(ctx context.Context) (*SharedPoolScalerState, error) {
	row, err := SelectByKey(ctx, r.session, "controllerState.sharedPoolScaler.get", RecordTarget{Table: scalerTable, Key: []any{sharedPoolScalerID}})
	if err != nil || row == nil {
		return nil, err
	}
	s := decodeScalerRow(row)
	return &s, nil
}

func (r *ControllerStateRepo) PutSharedPoolScaler(ctx context.Context, state SharedPoolScalerState, absent bool, fence *SharedPoolScalerFence) error {
	if state.SchemaVersion != 1 {
		return &MalformedRecordError{Record: scalerKey, Detail: "schemaVersion must be 1"}
	}
	repls := make([]any, len(state.Replacements))
	for i, item := range state.Replacements {
		repls[i] = item
	}
	fields := map[string]any{
		"actionSequence": state.ActionSequence,
		"lastActionAt":   state.LastActionAt,
		"replacements":   repls,
	}
	if state.LastAction != nil {
		fields["lastAction"] = state.LastAction
	} else {
		fields["lastAction"] = Clear
	}
	if state.UpdatedAt != nil {
		fields["updatedAt"] = *state.UpdatedAt
	} else {
		fields["updatedAt"] = Clear
	}

	if absent {
		initial := map[string]any{"id": sharedPoolScalerID, "schemaVersion": state.SchemaVersion}
		for k, v := range fields {
			if !isClearValue(v) {
				initial[k] = v
			}
		}
		return r.session.Atomically(ctx, "controllerState.sharedPoolScaler.put", func(fenced Session) error {
			affected, err := UpsertRecord(ctx, fenced, "controllerState.sharedPoolScaler.put", scalerTable, initial, map[string]any{})
			if err != nil {
				return err
			}
			if affected > 0 {
				return nil
			}
			rowsRaw, err := fenced.QueryRaw(ctx, "SELECT revision FROM $schema.shared_pool_scaler_state WHERE id = $1::text", sharedPoolScalerID)
			if err != nil {
				return err
			}
			rows, err := scanRows(rowsRaw)
			if err != nil {
				return err
			}
			var actual any
			if len(rows) > 0 {
				actual = revisionOfRow(rows[0])
			}
			return &FenceMismatchError{Record: scalerKey, Fence: "absent", Expected: "absent", Actual: actual}
		})
	}
	var checks []FenceCheck
	if fence != nil {
		checks = append(checks, RevisionFence(fence.Revision)...)
		if fence.ActionSequence != nil {
			checks = append(checks, EqualsFence("actionSequence", scalerColActionSeq, *fence.ActionSequence)...)
		}
	}
	return UpdateRecord(ctx, r.session, "controllerState.sharedPoolScaler.put", RecordTarget{Table: scalerTable, Key: []any{sharedPoolScalerID}}, fields, checks)
}

func (r *ControllerStateRepo) PatchSharedPoolScaler(ctx context.Context, patch map[string]any, fence *SharedPoolScalerFence) error {
	fields := make(map[string]any, len(patch))
	maps.Copy(fields, patch)
	var checks []FenceCheck
	if fence != nil {
		checks = append(checks, RevisionFence(fence.Revision)...)
		if fence.ActionSequence != nil {
			checks = append(checks, EqualsFence("actionSequence", scalerColActionSeq, *fence.ActionSequence)...)
		}
	}
	return UpdateRecord(ctx, r.session, "controllerState.sharedPoolScaler.patch", RecordTarget{Table: scalerTable, Key: []any{sharedPoolScalerID}}, fields, checks)
}

func (r *ControllerStateRepo) GetPlatformRelease(ctx context.Context) (*PlatformReleaseRecord, error) {
	row, err := SelectByKey(ctx, r.session, "controllerState.platformRelease.get", RecordTarget{Table: platformReleaseTable, Key: []any{platformReleaseID}})
	if err != nil || row == nil {
		return nil, err
	}
	sv, _ := rowInt(row, "schema_version")
	hash, _ := rowString(row, "payload_hash")
	tag, _ := rowString(row, "image_tag")
	writtenAt, _ := rowInt64(row, "written_at")
	var sha *string
	if s, ok := rowString(row, "openclaw_source_sha"); ok {
		sha = &s
	}
	return &PlatformReleaseRecord{
		SchemaVersion:     sv,
		PayloadHash:       hash,
		ImageTag:          tag,
		OpenClawSourceSHA: sha,
		WrittenAt:         writtenAt,
		Revision:          revisionOfRow(row),
	}, nil
}

func (r *ControllerStateRepo) PutPlatformRelease(ctx context.Context, rec PlatformReleaseRecord) error {
	return InsertRecord(ctx, r.session, "controllerState.platformRelease.put", platformReleaseTable, map[string]any{
		"id":                platformReleaseID,
		"schemaVersion":     rec.SchemaVersion,
		"payloadHash":       rec.PayloadHash,
		"imageTag":          rec.ImageTag,
		"openclawSourceSha": rec.OpenClawSourceSHA,
		"writtenAt":         rec.WrittenAt,
	}, true)
}

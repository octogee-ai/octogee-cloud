package platformstate

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
)

const (
	UserMattermostSecretID         = "mattermost"
	DefaultAgentMattermostSecretID = "coachMattermost"
	ProjectAgentSecretPrefix       = "projectAgentMattermost-"
)

func SecretKindOf(secretID string) string {
	switch {
	case secretID == UserMattermostSecretID:
		return "builder-mattermost"
	case secretID == DefaultAgentMattermostSecretID:
		return "coach-mattermost"
	case strings.HasPrefix(secretID, ProjectAgentSecretPrefix):
		return "project-agent-mattermost"
	default:
		return "connector"
	}
}

type UserSecret struct {
	Kind                  string         `json:"kind"`
	SecretID              string         `json:"secretId"`
	ProjectID             *string        `json:"projectId,omitempty"`
	PersonalToken         string         `json:"personalToken,omitempty"`
	MattermostUserID      *string        `json:"mattermostUserId,omitempty"`
	CreatedAt             *int64         `json:"createdAt,omitempty"`
	RotatedAt             *int64         `json:"rotatedAt,omitempty"`
	EncryptedAccessToken  *string        `json:"encryptedAccessToken,omitempty"`
	EncryptedRefreshToken *string        `json:"encryptedRefreshToken,omitempty"`
	Detail                map[string]any `json:"detail,omitempty"`
	Revision              string         `json:"revision"`
}

type ModelBrokerTokenLimits struct {
	SpendWindowUsd    *float64 `json:"spendWindowUsd"`
	SpendWeekUsd      *float64 `json:"spendWeekUsd"`
	RequestsPerMinute *float64 `json:"requestsPerMinute"`
}

type ModelBrokerToken struct {
	TokenHash  string                 `json:"tokenHash"`
	GatewayID  string                 `json:"gatewayId"`
	OwnerUID   *string                `json:"ownerUid"`
	Provider   string                 `json:"provider"`
	Purpose    string                 `json:"purpose"`
	SecretName string                 `json:"secretName"`
	CreatedAt  int64                  `json:"createdAt"`
	ExpiresAt  *int64                 `json:"expiresAt"`
	Limits     ModelBrokerTokenLimits `json:"limits"`
	RailPolicy map[string]any         `json:"railPolicy"`
	Trace      map[string]any         `json:"trace"`
	Revoked    bool                   `json:"revoked"`
	RevokedAt  *int64                 `json:"revokedAt"`
	Revision   string                 `json:"revision"`
}

type ModelBrokerGatewayToken struct {
	PointerKey string  `json:"pointerKey"`
	GatewayID  string  `json:"gatewayId"`
	OwnerUID   *string `json:"ownerUid"`
	Provider   string  `json:"provider"`
	SecretName string  `json:"secretName"`
	TokenHash  string  `json:"tokenHash"`
	UpdatedAt  int64   `json:"updatedAt"`
	Revision   string  `json:"revision"`
}

type ModelCredentialRecord struct {
	UID         string  `json:"uid"`
	Active      bool    `json:"active"`
	Provider    string  `json:"provider"`
	Mode        string  `json:"mode"`
	Status      string  `json:"status"`
	ReasonCode  string  `json:"reasonCode"`
	SecretName  string  `json:"secretName"`
	Fingerprint *string `json:"fingerprint"`
	KeyHash     *string `json:"keyHash"`
	BaseURL     *string `json:"baseUrl"`
	Model       *string `json:"model"`
	AddedAt     int64   `json:"addedAt"`
	LastUsedAt  *int64  `json:"lastUsedAt"`
	Revision    string  `json:"revision"`
}

type GatewayTicket struct {
	TicketID  string         `json:"ticketId"`
	UID       string         `json:"uid"`
	GatewayID string         `json:"gatewayId"`
	ExpiresAt int64          `json:"expiresAt"`
	Grant     map[string]any `json:"grant"`
	Revision  string         `json:"revision"`
}

type ControlTicket struct {
	TicketHash string         `json:"ticketHash"`
	GatewayID  string         `json:"gatewayId"`
	UID        string         `json:"uid"`
	CreatedAt  int64          `json:"createdAt"`
	ExpiresAt  int64          `json:"expiresAt"`
	RedeemedAt *int64         `json:"redeemedAt"`
	Grant      map[string]any `json:"grant"`
	Revision   string         `json:"revision"`
}

type ControlSession struct {
	SessionHash  string         `json:"sessionHash"`
	GatewayID    string         `json:"gatewayId"`
	UID          string         `json:"uid"`
	CreatedAt    *int64         `json:"createdAt"`
	ExpiresAt    int64          `json:"expiresAt"`
	AttachmentID *string        `json:"attachmentId"`
	Grant        map[string]any `json:"grant"`
	Revision     string         `json:"revision"`
}

var userSecretsTable = TableSpec{
	Table:      "user_secrets",
	Aggregate:  "builder-secret",
	KeyColumns: []string{"uid", "secret_id"},
	Columns: []ColumnSpec{
		col("uid", ColText),
		col("secretId", ColText),
		col("personalToken", ColText),
		col("encryptedPersonalToken", ColText),
		col("mattermostUserId", ColText, withColumn("channel_host_user_id"), withNullAsNull()),
		col("encryptedAccessToken", ColText, withNullAsNull()),
		col("encryptedRefreshToken", ColText, withNullAsNull()),
		col("detail", ColJSONB),
		col("createdAt", ColBigint, withNullAsNull()),
		col("rotatedAt", ColBigint, withNullAsNull()),
	},
}

var modelCredentialsTable = TableSpec{
	Table:      "user_model_credentials",
	Aggregate:  "model-credential",
	KeyColumns: []string{"uid"},
	Columns: []ColumnSpec{
		col("uid", ColText),
		col("active", ColBoolean),
		col("provider", ColText),
		col("mode", ColText),
		col("status", ColText),
		col("reasonCode", ColText),
		col("secretName", ColText),
		col("fingerprint", ColText, withNullAsNull()),
		col("keyHash", ColText, withNullAsNull()),
		col("baseUrl", ColText, withNullAsNull()),
		col("model", ColText, withNullAsNull()),
		col("addedAt", ColBigint),
		col("lastUsedAt", ColBigint, withNullAsNull()),
	},
}

var modelBrokerTokensTable = TableSpec{
	Table:      "model_broker_tokens",
	Aggregate:  "model-broker-token",
	KeyColumns: []string{"token_hash"},
	Columns: []ColumnSpec{
		col("tokenHash", ColText),
		col("gatewayId", ColText),
		col("ownerUid", ColText, withNullAsNull()),
		col("provider", ColText),
		col("purpose", ColText),
		col("secretName", ColText),
		col("createdAt", ColBigint),
		col("expiresAt", ColBigint, withNullAsNull()),
		col("limitSpendWindowUsd", ColDouble, withNullAsNull()),
		col("limitSpendWeekUsd", ColDouble, withNullAsNull()),
		col("limitRequestsPerMinute", ColDouble, withNullAsNull()),
		col("railPolicy", ColJSONB),
		col("trace", ColJSONB, withNullAsNull()),
		col("revoked", ColBoolean),
		col("revokedAt", ColBigint, withNullAsNull()),
	},
}

var modelBrokerGatewayTokensTable = TableSpec{
	Table:      "model_broker_gateway_tokens",
	Aggregate:  "model-broker-gateway-token",
	KeyColumns: []string{"pointer_key"},
	Columns: []ColumnSpec{
		col("pointerKey", ColText),
		col("gatewayId", ColText),
		col("ownerUid", ColText, withNullAsNull()),
		col("provider", ColText),
		col("secretName", ColText),
		col("tokenHash", ColText),
		col("updatedAt", ColBigint),
	},
}

var gatewayTicketsTable = TableSpec{
	Table:      "gateway_tickets",
	Aggregate:  "gateway-ticket",
	KeyColumns: []string{"ticket_id"},
	Columns: []ColumnSpec{
		col("ticketId", ColText),
		col("uid", ColText),
		col("gatewayId", ColText),
		col("expiresAt", ColBigint),
		col("grant", ColJSONB, withColumn("access_grant")),
	},
}

var controlTicketsTable = TableSpec{
	Table:      "control_tickets",
	Aggregate:  "control-ticket",
	KeyColumns: []string{"ticket_hash"},
	Columns: []ColumnSpec{
		col("ticketHash", ColText),
		col("gatewayId", ColText),
		col("uid", ColText),
		col("createdAt", ColBigint),
		col("expiresAt", ColBigint),
		col("redeemedAt", ColBigint, withNullAsNull()),
		col("grant", ColJSONB, withColumn("access_grant")),
	},
}

var controlSessionsTable = TableSpec{
	Table:      "control_sessions",
	Aggregate:  "control-session",
	KeyColumns: []string{"session_hash"},
	Columns: []ColumnSpec{
		col("sessionHash", ColText),
		col("gatewayId", ColText),
		col("uid", ColText),
		col("createdAt", ColBigint, withNullAsNull()),
		col("expiresAt", ColBigint),
		col("attachmentId", ColText, withNullAsNull()),
		col("grant", ColJSONB, withColumn("access_grant")),
	},
}

var accessAuditTable = TableSpec{
	Table:      "gateway_access_audit",
	Aggregate:  "gateway-access-audit",
	KeyColumns: []string{"id"},
	Columns: []ColumnSpec{
		col("id", ColText),
		col("at", ColBigint),
		col("gatewayId", ColText),
		col("uid", ColText, withNullAsNull()),
		col("reason", ColText),
		col("detail", ColJSONB),
	},
}

type SecretsRepo struct {
	session   Session
	encryptor secretstore.Encryptor
}

func (r *SecretsRepo) decodeUserSecret(ctx context.Context, uid string, row map[string]any) (*UserSecret, error) {
	secretID, _ := rowString(row, "secret_id")
	kind, _ := rowString(row, "secret_kind")
	rev := revisionOfRow(row)

	if kind == "connector" {
		var accessTok, refreshTok *string
		if v, ok := rowString(row, "encrypted_access_token"); ok {
			accessTok = &v
		}
		if v, ok := rowString(row, "encrypted_refresh_token"); ok {
			refreshTok = &v
		}
		detail, _ := row["detail"].(map[string]any)
		return &UserSecret{
			Kind:                  kind,
			SecretID:              secretID,
			EncryptedAccessToken:  accessTok,
			EncryptedRefreshToken: refreshTok,
			Detail:                detail,
			Revision:              rev,
		}, nil
	}

	var personalToken string
	if encPT, ok := rowString(row, "encrypted_personal_token"); ok && encPT != "" {
		if r.encryptor == nil {
			return nil, fmt.Errorf("secrets.get: %s/%s requires encryptor", uid, secretID)
		}
		secCtx, err := secretstore.SecretEncryptionContext("user_secrets", uid, secretID)
		if err != nil {
			return nil, err
		}
		opened, err := r.encryptor.Open(ctx, encPT, secCtx)
		if err != nil {
			return nil, err
		}
		personalToken = opened.Plaintext
	} else if pt, ok := rowString(row, "personal_token"); ok && pt != "" {
		personalToken = pt
	} else {
		return nil, fmt.Errorf("secrets.get: %s/%s has no personal token", uid, secretID)
	}

	var projectID, mmUserID *string
	if v, ok := rowString(row, "project_id"); ok {
		projectID = &v
	}
	if v, ok := rowString(row, "channel_host_user_id"); ok {
		mmUserID = &v
	}
	var createdAt, rotatedAt *int64
	if v, ok := rowInt64(row, "created_at"); ok {
		createdAt = &v
	}
	if v, ok := rowInt64(row, "rotated_at"); ok {
		rotatedAt = &v
	}
	return &UserSecret{
		Kind:             kind,
		SecretID:         secretID,
		ProjectID:        projectID,
		PersonalToken:    personalToken,
		MattermostUserID: mmUserID,
		CreatedAt:        createdAt,
		RotatedAt:        rotatedAt,
		Revision:         rev,
	}, nil
}

func (r *SecretsRepo) Get(ctx context.Context, uid, secretID string) (*UserSecret, error) {
	row, err := SelectByKey(ctx, r.session, "secrets.get", RecordTarget{Table: userSecretsTable, Key: []any{uid, secretID}})
	if err != nil || row == nil {
		return nil, err
	}
	return r.decodeUserSecret(ctx, uid, row)
}

func (r *SecretsRepo) List(ctx context.Context, uid, kind string) ([]UserSecret, error) {
	var rows []map[string]any
	var err error
	if kind == "" {
		rows, err = SelectRecords(ctx, r.session, "secrets.list", "SELECT * FROM $schema.user_secrets WHERE uid = $1::text ORDER BY secret_id", uid)
	} else {
		rows, err = SelectRecords(ctx, r.session, "secrets.list", "SELECT * FROM $schema.user_secrets WHERE uid = $1::text AND secret_kind = $2::text ORDER BY secret_id", uid, kind)
	}
	if err != nil {
		return nil, err
	}
	out := make([]UserSecret, 0, len(rows))
	for _, row := range rows {
		sec, err := r.decodeUserSecret(ctx, uid, row)
		if err != nil {
			return nil, err
		}
		out = append(out, *sec)
	}
	return out, nil
}

func (r *SecretsRepo) Put(ctx context.Context, uid string, secret UserSecret) error {
	derivedKind := SecretKindOf(secret.SecretID)
	if secret.Kind != "" && derivedKind != secret.Kind {
		return fmt.Errorf("secrets.put: secret id %s holds a %s secret, not %s", secret.SecretID, derivedKind, secret.Kind)
	}
	if derivedKind == "connector" {
		detail := secret.Detail
		if detail == nil {
			detail = map[string]any{}
		}
		return InsertRecord(ctx, r.session, "secrets.put", userSecretsTable, map[string]any{
			"uid":                   uid,
			"secretId":              secret.SecretID,
			"encryptedAccessToken":  secret.EncryptedAccessToken,
			"encryptedRefreshToken": secret.EncryptedRefreshToken,
			"detail":                detail,
		}, true)
	}
	if r.encryptor == nil {
		return fmt.Errorf("secrets.put: encryptor is required for %s", secret.SecretID)
	}
	secCtx, err := secretstore.SecretEncryptionContext("user_secrets", uid, secret.SecretID)
	if err != nil {
		return err
	}
	encPT, err := r.encryptor.Encrypt(ctx, secret.PersonalToken, secCtx)
	if err != nil {
		return err
	}
	return InsertRecord(ctx, r.session, "secrets.put", userSecretsTable, map[string]any{
		"uid":                    uid,
		"secretId":               secret.SecretID,
		"encryptedPersonalToken": encPT,
		"mattermostUserId":       secret.MattermostUserID,
		"createdAt":              secret.CreatedAt,
		"rotatedAt":              secret.RotatedAt,
	}, true)
}

func (r *SecretsRepo) Delete(ctx context.Context, uid, secretID string) error {
	return DeleteRecord(ctx, r.session, "secrets.delete", RecordTarget{Table: userSecretsTable, Key: []any{uid, secretID}}, nil)
}

func (r *SecretsRepo) GetModelCredential(ctx context.Context, uid string) (*ModelCredentialRecord, error) {
	row, err := SelectByKey(ctx, r.session, "users.modelCredentials.get", RecordTarget{Table: modelCredentialsTable, Key: []any{uid}})
	if err != nil || row == nil {
		return nil, err
	}
	var c ModelCredentialRecord
	c.UID, _ = rowString(row, "uid")
	c.Active, _ = rowBool(row, "active")
	c.Provider, _ = rowString(row, "provider")
	c.Mode, _ = rowString(row, "mode")
	c.Status, _ = rowString(row, "status")
	c.ReasonCode, _ = rowString(row, "reason_code")
	c.SecretName, _ = rowString(row, "secret_name")
	if v, ok := rowString(row, "fingerprint"); ok {
		c.Fingerprint = &v
	}
	if v, ok := rowString(row, "key_hash"); ok {
		c.KeyHash = &v
	}
	if v, ok := rowString(row, "base_url"); ok {
		c.BaseURL = &v
	}
	if v, ok := rowString(row, "model"); ok {
		c.Model = &v
	}
	c.AddedAt, _ = rowInt64(row, "added_at")
	if v, ok := rowInt64(row, "last_used_at"); ok {
		c.LastUsedAt = &v
	}
	c.Revision = revisionOfRow(row)
	return &c, nil
}

func (r *SecretsRepo) PutModelCredential(ctx context.Context, cred ModelCredentialRecord) error {
	return InsertRecord(ctx, r.session, "users.modelCredentials.put", modelCredentialsTable, map[string]any{
		"uid":         cred.UID,
		"active":      cred.Active,
		"provider":    cred.Provider,
		"mode":        cred.Mode,
		"status":      cred.Status,
		"reasonCode":  cred.ReasonCode,
		"secretName":  cred.SecretName,
		"fingerprint": cred.Fingerprint,
		"keyHash":     cred.KeyHash,
		"baseUrl":     cred.BaseURL,
		"model":       cred.Model,
		"addedAt":     cred.AddedAt,
		"lastUsedAt":  cred.LastUsedAt,
	}, true)
}

func (r *SecretsRepo) DeleteModelCredential(ctx context.Context, uid string) error {
	return DeleteRecord(ctx, r.session, "users.modelCredentials.delete", RecordTarget{Table: modelCredentialsTable, Key: []any{uid}}, nil)
}

type AccessRepo struct {
	session Session
}

func decodeModelBrokerTokenRow(row map[string]any) ModelBrokerToken {
	var t ModelBrokerToken
	t.TokenHash, _ = rowString(row, "token_hash")
	t.GatewayID, _ = rowString(row, "gateway_id")
	if v, ok := rowString(row, "owner_uid"); ok {
		t.OwnerUID = &v
	}
	t.Provider, _ = rowString(row, "provider")
	t.Purpose, _ = rowString(row, "purpose")
	t.SecretName, _ = rowString(row, "secret_name")
	t.CreatedAt, _ = rowInt64(row, "created_at")
	if v, ok := rowInt64(row, "expires_at"); ok {
		t.ExpiresAt = &v
	}
	if v, ok := row["limit_spend_window_usd"].(float64); ok {
		t.Limits.SpendWindowUsd = &v
	}
	if v, ok := row["limit_spend_week_usd"].(float64); ok {
		t.Limits.SpendWeekUsd = &v
	}
	if v, ok := row["limit_requests_per_minute"].(float64); ok {
		t.Limits.RequestsPerMinute = &v
	}
	t.RailPolicy, _ = row["rail_policy"].(map[string]any)
	t.Trace, _ = row["trace"].(map[string]any)
	t.Revoked, _ = rowBool(row, "revoked")
	if v, ok := rowInt64(row, "revoked_at"); ok {
		t.RevokedAt = &v
	}
	t.Revision = revisionOfRow(row)
	return t
}

func (r *AccessRepo) GetModelBrokerToken(ctx context.Context, tokenHash string) (*ModelBrokerToken, error) {
	row, err := SelectByKey(ctx, r.session, "access.modelBrokerTokens.get", RecordTarget{Table: modelBrokerTokensTable, Key: []any{tokenHash}})
	if err != nil || row == nil {
		return nil, err
	}
	t := decodeModelBrokerTokenRow(row)
	return &t, nil
}

func (r *AccessRepo) RevokeOwnerModelBrokerTokensOutsideGateway(ctx context.Context, ownerUID, gatewayID string, nowMs int64) error {
	_, err := r.session.Exec(ctx, "access.modelBrokerTokens.revokeOwnerOutsideGateway", RecordKey{Aggregate: "model-broker-token", Key: ownerUID},
		`UPDATE $schema.model_broker_tokens SET revoked = true, revoked_at = $3::bigint
		 WHERE owner_uid = $1::text AND gateway_id <> $2::text AND NOT revoked
		   AND (expires_at IS NULL OR expires_at > $3::bigint)`,
		ownerUID, gatewayID, nowMs)
	return err
}

func (r *AccessRepo) DeleteExpiredOwnerModelBrokerTokens(ctx context.Context, ownerUID string, nowMs int64) error {
	_, err := r.session.Exec(ctx, "access.modelBrokerTokens.deleteExpiredForOwner", RecordKey{Aggregate: "model-broker-token", Key: ownerUID},
		`DELETE FROM $schema.model_broker_tokens
		 WHERE owner_uid = $1::text AND expires_at IS NOT NULL AND expires_at <= $2::bigint`,
		ownerUID, nowMs)
	return err
}

func (r *AccessRepo) CreateModelBrokerToken(ctx context.Context, token ModelBrokerToken) error {
	m := map[string]any{
		"tokenHash":              token.TokenHash,
		"gatewayId":              token.GatewayID,
		"ownerUid":               token.OwnerUID,
		"provider":               token.Provider,
		"purpose":                token.Purpose,
		"secretName":             token.SecretName,
		"createdAt":              token.CreatedAt,
		"expiresAt":              token.ExpiresAt,
		"limitSpendWindowUsd":    token.Limits.SpendWindowUsd,
		"limitSpendWeekUsd":      token.Limits.SpendWeekUsd,
		"limitRequestsPerMinute": token.Limits.RequestsPerMinute,
		"railPolicy":             token.RailPolicy,
		"revoked":                token.Revoked,
		"revokedAt":              token.RevokedAt,
	}
	if token.Trace != nil {
		m["trace"] = token.Trace
	}
	return InsertRecord(ctx, r.session, "access.modelBrokerTokens.create", modelBrokerTokensTable, m, false)
}

func (r *AccessRepo) RevokeModelBrokerToken(ctx context.Context, tokenHash string, revokedAt int64) error {
	return UpdateRecord(ctx, r.session, "access.modelBrokerTokens.revoke", RecordTarget{Table: modelBrokerTokensTable, Key: []any{tokenHash}}, map[string]any{
		"revoked":   true,
		"revokedAt": revokedAt,
	}, nil)
}

func (r *AccessRepo) DeleteModelBrokerToken(ctx context.Context, tokenHash string) error {
	return DeleteRecord(ctx, r.session, "access.modelBrokerTokens.delete", RecordTarget{Table: modelBrokerTokensTable, Key: []any{tokenHash}}, nil)
}

func (r *AccessRepo) GetModelBrokerGatewayToken(ctx context.Context, pointerKey string) (*ModelBrokerGatewayToken, error) {
	row, err := SelectByKey(ctx, r.session, "access.modelBrokerGatewayTokens.get", RecordTarget{Table: modelBrokerGatewayTokensTable, Key: []any{pointerKey}})
	if err != nil || row == nil {
		return nil, err
	}
	var p ModelBrokerGatewayToken
	p.PointerKey, _ = rowString(row, "pointer_key")
	p.GatewayID, _ = rowString(row, "gateway_id")
	if v, ok := rowString(row, "owner_uid"); ok {
		p.OwnerUID = &v
	}
	p.Provider, _ = rowString(row, "provider")
	p.SecretName, _ = rowString(row, "secret_name")
	p.TokenHash, _ = rowString(row, "token_hash")
	p.UpdatedAt, _ = rowInt64(row, "updated_at")
	p.Revision = revisionOfRow(row)
	return &p, nil
}

func (r *AccessRepo) PutModelBrokerGatewayToken(ctx context.Context, ptr ModelBrokerGatewayToken) error {
	return InsertRecord(ctx, r.session, "access.modelBrokerGatewayTokens.put", modelBrokerGatewayTokensTable, map[string]any{
		"pointerKey": ptr.PointerKey,
		"gatewayId":  ptr.GatewayID,
		"ownerUid":   ptr.OwnerUID,
		"provider":   ptr.Provider,
		"secretName": ptr.SecretName,
		"tokenHash":  ptr.TokenHash,
		"updatedAt":  ptr.UpdatedAt,
	}, true)
}

func (r *AccessRepo) DeleteModelBrokerGatewayToken(ctx context.Context, pointerKey string) error {
	return DeleteRecord(ctx, r.session, "access.modelBrokerGatewayTokens.delete", RecordTarget{Table: modelBrokerGatewayTokensTable, Key: []any{pointerKey}}, nil)
}

func (r *AccessRepo) GetGatewayTicket(ctx context.Context, ticketID string) (*GatewayTicket, error) {
	row, err := SelectByKey(ctx, r.session, "access.gatewayTickets.get", RecordTarget{Table: gatewayTicketsTable, Key: []any{ticketID}})
	if err != nil || row == nil {
		return nil, err
	}
	tid, _ := rowString(row, "ticket_id")
	uid, _ := rowString(row, "uid")
	gwID, _ := rowString(row, "gateway_id")
	exp, _ := rowInt64(row, "expires_at")
	grant, _ := row["access_grant"].(map[string]any)
	return &GatewayTicket{TicketID: tid, UID: uid, GatewayID: gwID, ExpiresAt: exp, Grant: grant, Revision: revisionOfRow(row)}, nil
}

func (r *AccessRepo) CreateGatewayTicket(ctx context.Context, ticket GatewayTicket) error {
	return InsertRecord(ctx, r.session, "access.gatewayTickets.create", gatewayTicketsTable, map[string]any{
		"ticketId":  ticket.TicketID,
		"uid":       ticket.UID,
		"gatewayId": ticket.GatewayID,
		"expiresAt": ticket.ExpiresAt,
		"grant":     ticket.Grant,
	}, false)
}

func (r *AccessRepo) DeleteGatewayTicket(ctx context.Context, ticketID string, revision string) error {
	return DeleteRecord(ctx, r.session, "access.gatewayTickets.delete", RecordTarget{Table: gatewayTicketsTable, Key: []any{ticketID}}, RevisionFence(revision))
}

func (r *AccessRepo) GetControlTicket(ctx context.Context, ticketHash string) (*ControlTicket, error) {
	row, err := SelectByKey(ctx, r.session, "access.controlTickets.get", RecordTarget{Table: controlTicketsTable, Key: []any{ticketHash}})
	if err != nil || row == nil {
		return nil, err
	}
	th, _ := rowString(row, "ticket_hash")
	gwID, _ := rowString(row, "gateway_id")
	uid, _ := rowString(row, "uid")
	createdAt, _ := rowInt64(row, "created_at")
	exp, _ := rowInt64(row, "expires_at")
	var redeemedAt *int64
	if v, ok := rowInt64(row, "redeemed_at"); ok {
		redeemedAt = &v
	}
	grant, _ := row["access_grant"].(map[string]any)
	return &ControlTicket{TicketHash: th, GatewayID: gwID, UID: uid, CreatedAt: createdAt, ExpiresAt: exp, RedeemedAt: redeemedAt, Grant: grant, Revision: revisionOfRow(row)}, nil
}

func (r *AccessRepo) CreateControlTicket(ctx context.Context, ticket ControlTicket) error {
	return InsertRecord(ctx, r.session, "access.controlTickets.create", controlTicketsTable, map[string]any{
		"ticketHash": ticket.TicketHash,
		"gatewayId":  ticket.GatewayID,
		"uid":        ticket.UID,
		"createdAt":  ticket.CreatedAt,
		"expiresAt":  ticket.ExpiresAt,
		"redeemedAt": ticket.RedeemedAt,
		"grant":      ticket.Grant,
	}, false)
}

func (r *AccessRepo) MarkControlTicketRedeemed(ctx context.Context, ticketHash string, redeemedAt int64) error {
	return UpdateRecord(ctx, r.session, "access.controlTickets.markRedeemed", RecordTarget{Table: controlTicketsTable, Key: []any{ticketHash}}, map[string]any{
		"redeemedAt": redeemedAt,
	}, EqualsFence("absent", col("redeemedAt", ColBigint), nil))
}

func (r *AccessRepo) GetControlSession(ctx context.Context, sessionHash string) (*ControlSession, error) {
	row, err := SelectByKey(ctx, r.session, "access.controlSessions.get", RecordTarget{Table: controlSessionsTable, Key: []any{sessionHash}})
	if err != nil || row == nil {
		return nil, err
	}
	sh, _ := rowString(row, "session_hash")
	gwID, _ := rowString(row, "gateway_id")
	uid, _ := rowString(row, "uid")
	var createdAt *int64
	if v, ok := rowInt64(row, "created_at"); ok {
		createdAt = &v
	}
	exp, _ := rowInt64(row, "expires_at")
	var attID *string
	if v, ok := rowString(row, "attachment_id"); ok {
		attID = &v
	}
	grant, _ := row["access_grant"].(map[string]any)
	return &ControlSession{SessionHash: sh, GatewayID: gwID, UID: uid, CreatedAt: createdAt, ExpiresAt: exp, AttachmentID: attID, Grant: grant, Revision: revisionOfRow(row)}, nil
}

func (r *AccessRepo) PutControlSession(ctx context.Context, cs ControlSession) error {
	return InsertRecord(ctx, r.session, "access.controlSessions.put", controlSessionsTable, map[string]any{
		"sessionHash":  cs.SessionHash,
		"gatewayId":    cs.GatewayID,
		"uid":          cs.UID,
		"createdAt":    cs.CreatedAt,
		"expiresAt":    cs.ExpiresAt,
		"attachmentId": cs.AttachmentID,
		"grant":        cs.Grant,
	}, true)
}

func (r *AccessRepo) DeleteControlSession(ctx context.Context, sessionHash string) error {
	return DeleteRecord(ctx, r.session, "access.controlSessions.delete", RecordTarget{Table: controlSessionsTable, Key: []any{sessionHash}}, nil)
}

func (r *AccessRepo) RecordAccessDenial(ctx context.Context, at int64, gatewayID string, uid *string, reason string, detail map[string]any) (string, error) {
	bucket := at / 60_000
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s\x00", gatewayID)
	if uid != nil {
		_, _ = fmt.Fprintf(h, "%s", *uid)
	}
	_, _ = fmt.Fprintf(h, "\x00%s\x00%d", reason, bucket)
	id := "denied-" + hex.EncodeToString(h.Sum(nil))
	if err := InsertRecord(ctx, r.session, "access.accessAudit.record", accessAuditTable, map[string]any{
		"id":        id,
		"at":        at,
		"gatewayId": gatewayID,
		"uid":       uid,
		"reason":    reason,
		"detail":    detail,
	}, true); err != nil {
		return "", err
	}
	return id, nil
}

func randomHexToken(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

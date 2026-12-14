package platformstate

import (
	"context"
	"errors"
)

var connectorIntegrations = TableSpec{Table: "user_connector_integrations", Aggregate: "connector-integration", KeyColumns: []string{"uid", "connector_id"}, Columns: []ColumnSpec{
	col("uid", ColText), col("connectorId", ColText), col("status", ColText), col("accountLabel", ColText), col("scopes", ColJSONB), col("captureMethod", ColText), col("error", ColText), col("detail", ColJSONB), col("connectedAt", ColBigint), col("verifiedAt", ColBigint), col("updatedAt", ColBigint),
}}
var connectorFlows = TableSpec{Table: "connect_flows", Aggregate: "connect-flow", KeyColumns: []string{"flow_id"}, Columns: []ColumnSpec{
	col("flowId", ColText), col("uid", ColText), col("connectorId", ColText), col("kind", ColText), col("requestedScopes", ColJSONB), col("codeVerifier", ColText), col("encryptedDeviceCode", ColText), col("createdAt", ColBigint), col("expireAt", ColBigint), col("consumedAt", ColBigint), col("outcome", ColText),
}}

func connectorWireRecord(table TableSpec, row map[string]any) map[string]any {
	out := make(map[string]any, len(table.Columns))
	for _, c := range table.Columns {
		out[c.Field] = row[c.Column]
	}
	return out
}
func (r *UsersRepo) ListConnectors(ctx context.Context, uid, id string) ([]map[string]any, error) {
	rows, err := SelectRecords(ctx, r.session, "users.connectorIntegrations.list", "SELECT * FROM $schema.user_connector_integrations WHERE uid=$1 AND ($2::text='' OR connector_id=$2) ORDER BY connector_id", uid, id)
	if err != nil {
		return nil, err
	}
	for i, row := range rows {
		rows[i] = connectorWireRecord(connectorIntegrations, row)
	}
	return rows, nil
}
func (r *UsersRepo) PutConnector(ctx context.Context, input map[string]any) error {
	return InsertRecord(ctx, r.session, "users.connectorIntegrations.put", connectorIntegrations, input, true)
}
func (r *UsersRepo) CreateConnectFlow(ctx context.Context, flow map[string]any) error {
	return InsertRecord(ctx, r.session, "users.connectFlows.create", connectorFlows, flow, false)
}
func (r *UsersRepo) GetConnectFlow(ctx context.Context, id string) (map[string]any, error) {
	row, err := SelectByKey(ctx, r.session, "users.connectFlows.get", RecordTarget{Table: connectorFlows, Key: []any{id}})
	if err != nil || row == nil {
		return nil, err
	}
	return connectorWireRecord(connectorFlows, row), nil
}
func (r *UsersRepo) PatchConnectFlow(ctx context.Context, id string, patch map[string]any) error {
	return UpdateRecord(ctx, r.session, "users.connectFlows.update", RecordTarget{Table: connectorFlows, Key: []any{id}}, patch, nil)
}

func (r *SecretsRepo) UpdateConnectorTokens(ctx context.Context, uid string, original UserSecret, access, refresh string, detail map[string]any) error {
	if original.Kind != "connector" || SecretKindOf(original.SecretID) != "connector" || original.Revision == "" || original.EncryptedAccessToken == nil {
		return errors.New("connector update requires original secret revision")
	}
	fences := append(RevisionFence(original.Revision), EqualsFence("accessToken", col("encryptedAccessToken", ColText), *original.EncryptedAccessToken)...)
	return UpdateRecord(ctx, r.session, "secrets.updateConnectorTokens", RecordTarget{Table: userSecretsTable, Key: []any{uid, original.SecretID}}, map[string]any{"encryptedAccessToken": access, "encryptedRefreshToken": refresh, "detail": detail}, fences)
}

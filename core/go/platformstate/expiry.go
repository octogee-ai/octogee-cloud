package platformstate

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const ChangeLogRetentionMs int64 = 24 * 60 * 60 * 1000

type ExpirySweepResult struct {
	Operations             int `json:"operations"`
	OperationAudits        int `json:"operationAudits"`
	AccessGrants           int `json:"accessGrants"`
	ModelBrokerUsageEvents int `json:"modelBrokerUsageEvents"`
	SubscriptionFlows      int `json:"subscriptionFlows"`
	ConnectFlows           int `json:"connectFlows"`
}

type expiringTable struct {
	table     string
	aggregate string
	key       string
	expiry    string
}

var (
	expOperations             = expiringTable{table: "operations", aggregate: "operation", key: "id", expiry: "expire_at"}
	expOperationAudits        = expiringTable{table: "operation_audits", aggregate: "operation-audit", key: "id", expiry: "expire_at"}
	expModelBrokerUsageEvents = expiringTable{table: "model_broker_usage_events", aggregate: "model-broker-usage", key: "event_id", expiry: "expires_at"}
	expSubscriptionFlows      = expiringTable{table: "subscription_flows", aggregate: "subscription-flow", key: "flow_id", expiry: "expire_at"}
	expConnectFlows           = expiringTable{table: "connect_flows", aggregate: "connect-flow", key: "flow_id", expiry: "expire_at"}
	expAccessGrants           = []expiringTable{
		{table: "gateway_tickets", aggregate: "gateway-ticket", key: "ticket_id", expiry: "expires_at"},
		{table: "gateway_ticket_mint_log", aggregate: "gateway-ticket", key: "id", expiry: "expires_at"},
		{table: "control_tickets", aggregate: "control-ticket", key: "ticket_hash", expiry: "expires_at"},
		{table: "control_sessions", aggregate: "control-session", key: "session_hash", expiry: "expires_at"},
	}
)

func deleteExpired(ctx context.Context, pool *pgxpool.Pool, schemaIdent string, retry RetryPolicy, target expiringTable, nowMs int64, limit int) (int, error) {
	if limit <= 0 {
		return 0, nil
	}
	label := "sweepExpired " + target.table
	var deleted int
	err := WithTransaction(ctx, pool, schemaIdent, retry, TransactionOptions{Label: label}, func(session Session) error {
		sqlText := fmt.Sprintf(
			`DELETE FROM $schema.%s
			 WHERE %s IN (
			   SELECT %s FROM $schema.%s
			   WHERE %s < $1::bigint
			   ORDER BY %s
			   LIMIT $2::integer
			 )`,
			target.table, target.key, target.key, target.table, target.expiry, target.expiry,
		)
		tag, err := session.Exec(ctx, label, RecordKey{Aggregate: target.aggregate, Key: "expired"}, sqlText, nowMs, limit)
		if err != nil {
			return err
		}
		deleted = int(tag.RowsAffected())
		return nil
	})
	return deleted, err
}

func purgeChangeLog(ctx context.Context, pool *pgxpool.Pool, schemaIdent string, retry RetryPolicy, nowMs int64) error {
	label := "sweepExpired change_log"
	return WithTransaction(ctx, pool, schemaIdent, retry, TransactionOptions{Label: label}, func(session Session) error {
		_, err := session.ExecRaw(
			ctx,
			`WITH purged AS (
			   DELETE FROM $schema.change_log
			   WHERE committed_at < $1::bigint AND txid < pg_snapshot_xmin(pg_current_snapshot())
			   RETURNING txid
			 )
			 INSERT INTO $schema.change_log_retention (id, purged_through)
			 SELECT true, max(txid) FROM purged HAVING count(*) > 0
			 ON CONFLICT (id) DO UPDATE
			   SET purged_through = GREATEST($schema.change_log_retention.purged_through, EXCLUDED.purged_through)`,
			nowMs-ChangeLogRetentionMs,
		)
		return err
	})
}

func SweepExpired(ctx context.Context, pool *pgxpool.Pool, schema string, nowMs int64, limit int) (ExpirySweepResult, error) {
	if schema == "" {
		schema = DefaultSchema
	}
	schemaIdent := schema
	if !strings.HasPrefix(schemaIdent, `"`) {
		schemaIdent = pgx.Identifier{schema}.Sanitize()
	}
	retry := DefaultRetryPolicy()

	var res ExpirySweepResult
	var err error
	if res.Operations, err = deleteExpired(ctx, pool, schemaIdent, retry, expOperations, nowMs, limit); err != nil {
		return res, err
	}
	if res.OperationAudits, err = deleteExpired(ctx, pool, schemaIdent, retry, expOperationAudits, nowMs, limit); err != nil {
		return res, err
	}
	for _, target := range expAccessGrants {
		n, err := deleteExpired(ctx, pool, schemaIdent, retry, target, nowMs, limit-res.AccessGrants)
		if err != nil {
			return res, err
		}
		res.AccessGrants += n
	}
	if res.ModelBrokerUsageEvents, err = deleteExpired(ctx, pool, schemaIdent, retry, expModelBrokerUsageEvents, nowMs, limit); err != nil {
		return res, err
	}
	if res.SubscriptionFlows, err = deleteExpired(ctx, pool, schemaIdent, retry, expSubscriptionFlows, nowMs, limit); err != nil {
		return res, err
	}
	if res.ConnectFlows, err = deleteExpired(ctx, pool, schemaIdent, retry, expConnectFlows, nowMs, limit); err != nil {
		return res, err
	}
	if err := purgeChangeLog(ctx, pool, schemaIdent, retry, nowMs); err != nil {
		return res, err
	}
	return res, nil
}

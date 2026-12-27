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
	guard     string
}

// A parked Builder can wake after the journal retention window. Keep the
// successful return while the same owner still needs it to retire schedules.
// Clearing the receipt makes the original expiry effective on the next sweep.
const keepPendingRetirement = `AND NOT EXISTS (
 SELECT 1 FROM $schema.users u
 WHERE candidate.kind = 'migrate-user' AND candidate.status = 'succeeded'
   AND candidate.input_uid_raw = u.uid
   AND u.pending_native_scheduler_retirement->>'uid' = u.uid
   AND u.pending_native_scheduler_retirement->>'returnOperationId' = candidate.id
)`

// Ordinary account erasure is due after 90 days. Its independent journal
// proofs expire after 30. Protect only the operations referenced by an open,
// still-owned deletion. Filter before LIMIT so held proofs cannot block the
// ordinary sweep. Retirement may still be on the owner's root when suspension
// starts, before the controller has recorded its proof on the job.
const keepOpenDeletionProofs = `AND NOT EXISTS (
 SELECT 1 FROM $schema.user_deletion_jobs d
 JOIN $schema.users u ON u.uid = d.uid AND u.lifecycle_deletion_id = d.deletion_id
 WHERE d.status IN ('suspension_pending','suspending','hibernating')
   AND u.lifecycle_status IN ('deletion_scheduled','erasing')
   AND u.lifecycle_erase_after = d.erase_after AND u.slug IS NOT DISTINCT FROM d.slug
   AND d.requested_by <> ''
   AND (
     (candidate.kind IN ('suspend-user','erase-user') AND candidate.id IN (d.suspension_operation_id, d.erasure_operation_id)
       AND candidate.input_uid_raw = d.uid AND candidate.input->>'deletionId' = d.deletion_id)
     OR (candidate.kind = 'gateway-vm' AND candidate.input_uid = d.uid
       AND candidate.input->>'ownerUid' = d.uid AND candidate.input->>'action' = 'archive'
       AND candidate.id = u.home_archive->>'operationId' AND candidate.gateway_id = u.home_archive->>'gatewayId')
     OR (candidate.kind = 'retire-gateway' AND (
       (candidate.id = d.retired_gateway_proofs->candidate.input_gateway_id->>'operationId'
         AND candidate.input_gateway_id = d.retired_gateway_proofs->candidate.input_gateway_id->>'gatewayId'
         AND (candidate.output->>'ownerUid' = d.uid OR (
           -- Bundled suspension wrote a deletion-specific ID and no output.
           candidate.output->>'ownerUid' IS NULL AND candidate.input_uid_raw IS NULL
           AND candidate.id = 'delete-retire-' || d.deletion_id || '-' || candidate.input_gateway_id
         )))
       OR EXISTS (SELECT 1 FROM $schema.gateways g WHERE g.gateway_id = candidate.input_gateway_id
         AND g.owner_uid = d.uid AND g.gateway_class = 'isolated' AND g.desired_status = 'retired'
         AND g.retirement_claim->>'operationId' = candidate.id)
     ))
   )
)`

var (
	expOperations             = expiringTable{table: "operations", aggregate: "operation", key: "id", expiry: "expire_at", guard: keepPendingRetirement + " " + keepOpenDeletionProofs}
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
			   SELECT %s FROM $schema.%s AS candidate
			   WHERE %s < $1::bigint %s
			   ORDER BY %s
			   LIMIT $2::integer
			 )`,
			target.table, target.key, target.key, target.table, target.expiry, target.guard, target.expiry,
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

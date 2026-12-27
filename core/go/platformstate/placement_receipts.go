package platformstate

import (
	"context"
	"fmt"
	"maps"
)

var placementReceiptTable = TableSpec{
	Table: "placement_receipts", Aggregate: "placement-receipt", KeyColumns: []string{"uid", "receipt_id"},
	Columns: []ColumnSpec{
		col("uid", ColText), col("receiptId", ColText), col("schemaVersion", ColInteger), col("kind", ColText), col("at", ColBigint),
		col("builderSlug", ColText, withColumn("user_slug")), col("leaseId", ColText), col("generation", ColInteger), col("cause", ColText), col("sizingTier", ColText),
		col("entitlementTier", ColText), col("gatewayId", ColText), col("sharedGatewayId", ColText), col("requestedAt", ColBigint), col("wakeDurationMs", ColBigint),
		col("activeDurationMs", ColBigint), col("operationId", ColText), col("retirementOperationId", ColText), col("operatorTerminated", ColBoolean), col("error", ColText),
	},
}

func (r *UsersRepo) CreatePlacementReceipt(ctx context.Context, uid string, fields map[string]any) error {
	doc := maps.Clone(fields)
	lease, _ := rowString(doc, "leaseId")
	generation, ok := rowInt(doc, "generation")
	kind, _ := rowString(doc, "kind")
	if !ok || generation < 1 || lease == "" || kind == "" {
		return &MalformedRecordError{Record: RecordKey{Aggregate: "placement-receipt", Key: uid}, Detail: "missing receipt identity"}
	}
	doc["uid"] = uid
	doc["schemaVersion"] = 1
	doc["receiptId"] = fmt.Sprintf("%s-%d-%s", lease, generation, kind)
	return InsertRecord(ctx, r.session, "builders.placementReceipts.create", placementReceiptTable, doc, false)
}
func (r *UsersRepo) ListPlacementReceipts(ctx context.Context, uid string, limit int) ([]map[string]any, bool, error) {
	if limit <= 0 || limit > 200 {
		return nil, false, fmt.Errorf("invalid placement receipt limit %d", limit)
	}
	rows, err := SelectRecords(ctx, r.session, "builders.placementReceipts.list", "SELECT * FROM $schema.placement_receipts WHERE uid=$1::text ORDER BY at DESC,receipt_id DESC LIMIT $2::integer", uid, limit+1)
	if err != nil {
		return nil, false, err
	}
	out := make([]map[string]any, 0, min(len(rows), limit))
	for _, row := range rows[:min(len(rows), limit)] {
		item := map[string]any{}
		for _, c := range placementReceiptTable.Columns {
			if c.Field != "uid" {
				item[c.Field] = row[c.Column]
			}
		}
		out = append(out, item)
	}
	return out, len(rows) > limit, nil
}

// HasUnmovedBuilderRetirement verifies the unique placement receipt for a
// retired gateway that never served its owner. Inspect all references, not
// the latest page for this UID, so a conflicting owner or move fails closed.
func (r *UsersRepo) HasUnmovedBuilderRetirement(ctx context.Context, uid, slug, gateway, retirement string, claimed, completed int64) (bool, error) {
	rows, err := SelectRecords(ctx, r.session, "builders.placementReceipts.unmovedRetirement", `
 SELECT count(*) FILTER (WHERE retirement_operation_id = $4) = 1
 AND bool_and(uid = $1 AND user_slug IS NOT DISTINCT FROM $2 AND gateway_id = $3
   AND schema_version = 1 AND kind IN ('activation-failed','returned')
   AND requested_at IS NOT NULL AND requested_at > 0 AND requested_at <= $5
   AND at >= requested_at AND at <= $6 AND (
     (retirement_operation_id IS NULL AND kind = 'activation-failed' AND at <= $5)
     OR (retirement_operation_id IS NOT NULL AND retirement_operation_id = $4
       AND at >= $5 AND $4 = 'placement-retire-' || uid || '-' || gateway_id || '-g' || generation::text)))
 AND NOT EXISTS (
   SELECT FROM $schema.operations WHERE kind = 'migrate-user'
   AND (gateway_id = $3 OR input->>'fromGatewayId' = $3 OR input->>'toGatewayId' = $3)
   AND (status NOT IN ('failed','rolled-back') OR cutover_committed_at IS NOT NULL
     OR input_uid IS DISTINCT FROM $1 OR input_uid_raw IS DISTINCT FROM $1
     OR input->>'userSlug' IS DISTINCT FROM $2 OR completed_at IS NULL
     OR created_at <= 0 OR completed_at < created_at OR completed_at > $5)
 ) AS verified
 FROM $schema.placement_receipts WHERE gateway_id = $3 OR retirement_operation_id = $4`,
		uid, slug, gateway, retirement, claimed, completed)
	if err != nil || len(rows) != 1 {
		return false, err
	}
	return rows[0]["verified"] == true, nil
}

func (r *UsersRepo) GetPlacementReceipt(ctx context.Context, uid, lease string, generation int, kind string) (map[string]any, error) {
	id := fmt.Sprintf("%s-%d-%s", lease, generation, kind)
	row, err := SelectByKey(ctx, r.session, "builders.placementReceipts.get", RecordTarget{Table: placementReceiptTable, Key: []any{uid, id}})
	if err != nil || row == nil {
		return nil, err
	}
	receipt := map[string]any{}
	for _, c := range placementReceiptTable.Columns {
		receipt[c.Field] = row[c.Column]
	}
	return receipt, nil
}

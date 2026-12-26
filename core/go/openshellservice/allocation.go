package openshellservice

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

// Controller observations are not worker events. They have no worker boot,
// monotonic anchor or sequence and must never impersonate one. One durable
// pair per immutable placement, committed with the provider transitions.
// Always execute after placementSchema in the same transaction. Its
// os_one_create index statement holds SHARE on provider_writes before
// we touch allocations, including upgrades that add retry_only below.
const allocationSchema = `
CREATE TABLE IF NOT EXISTS openshell_test.allocations (
 placement text PRIMARY KEY REFERENCES openshell_test.placements(id),
 tenant text NOT NULL, builder text NOT NULL, worker text NOT NULL, epoch bigint NOT NULL,
 creating boolean NOT NULL DEFAULT false, removing boolean NOT NULL DEFAULT false,
 disputed boolean NOT NULL DEFAULT false, started_at timestamptz, stopped_at timestamptz
);
CREATE INDEX IF NOT EXISTS os_allocations_by_owner ON openshell_test.allocations(tenant,builder);
-- Existing disputes have no reliable cause. Do not reclassify them.
DO $allocation$
BEGIN
 IF NOT EXISTS (SELECT FROM pg_attribute WHERE attrelid='openshell_test.allocations'::regclass AND attname='retry_only' AND NOT attisdropped) THEN
  ALTER TABLE openshell_test.allocations ADD COLUMN retry_only boolean NOT NULL DEFAULT false;
 END IF;
END $allocation$;

-- Every writer, including an older controller, commits the guard before
-- dispatch. Keep attempts through guard deletion and lost provider commits.
-- A retry cannot prove that an earlier write had no external effects.
CREATE OR REPLACE FUNCTION openshell_test.record_allocation_attempt() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
 UPDATE openshell_test.allocations
 SET retry_only=retry_only OR (NOT disputed AND CASE WHEN NEW.creating THEN creating ELSE removing END),
     disputed=disputed OR CASE WHEN NEW.creating THEN creating ELSE removing END,
     creating=creating OR NEW.creating, removing=removing OR NOT NEW.creating
 WHERE placement=NEW.placement;
 RETURN NULL;
END $$;
CREATE OR REPLACE TRIGGER record_allocation_attempt AFTER INSERT ON openshell_test.provider_writes
 FOR EACH ROW EXECUTE FUNCTION openshell_test.record_allocation_attempt();
`

// Cross-check the database clock against the controller at each observation.
// A slow transaction or clock anomaly can quarantine usage, never block cleanup.
func recordAllocation(ctx context.Context, tx pgx.Tx, id string, start bool, at time.Time) error {
	const tolerance = 2 * time.Second
	_, err := tx.Exec(ctx, `
 UPDATE openshell_test.allocations
 SET started_at=CASE WHEN $2 THEN coalesce(started_at,$3) ELSE started_at END,
     stopped_at=CASE WHEN NOT $2 THEN coalesce(stopped_at,$3) ELSE stopped_at END,
     disputed=disputed OR $4, retry_only=retry_only AND NOT $4
 WHERE placement=$1`, id, start, at, time.Since(at).Abs() > tolerance)
	return err
}

type allocations struct {
	allocatedMS    int64
	pending, facts int
}

// Never join controller evidence into a worker's clock or deduplication
// domain. Read both sources in the same snapshot and share the replay cap.
func readAllocations(ctx context.Context, tx pgx.Tx, q usage.Query, limit int, overlaps []string) (allocations, error) {
	var a allocations
	rows, err := tx.Query(ctx, `
 WITH conflicts AS (SELECT DISTINCT unnest($4::text[]) AS placement)
 SELECT (p.body->>'reservedAt')::timestamptz,
    least(a.started_at, a.stopped_at, p.removed_at, (p.body->>'confirmedAt')::timestamptz,
          (p.body->>'fencedAt')::timestamptz, (p.body->>'expiresAt')::timestamptz),
    a.started_at, a.stopped_at,
    a.retry_only OR c.placement IS NOT NULL,
    (a.disputed AND NOT a.retry_only) OR
    (a.placement,a.tenant,a.builder,a.worker,a.epoch::text) IS DISTINCT FROM
    (p.body->>'placementId',p.body->>'tenantId',p.body->>'builderId',p.body->>'workerId',p.body->>'epoch') OR
    (a.started_at IS NOT NULL AND a.started_at IS DISTINCT FROM (p.body->>'confirmedAt')::timestamptz) OR
    a.stopped_at IS DISTINCT FROM p.removed_at OR
    coalesce(p.body->>'removalGeneration','0') <> '0' OR
    (a.started_at IS NOT NULL AND (
        (p.body->>'expiresAt') IS NULL OR
        a.started_at >= least((p.body->>'expiresAt')::timestamptz,(p.body->>'fencedAt')::timestamptz))) OR
    (a.stopped_at IS NOT NULL AND (
        NOT a.removing OR (p.body->>'fencedAt') IS NULL OR
        a.stopped_at < (p.body->>'fencedAt')::timestamptz OR a.stopped_at > clock_timestamp()))
 FROM openshell_test.allocations a JOIN openshell_test.placements p ON p.id=a.placement
 LEFT JOIN conflicts c ON c.placement=a.placement
 WHERE a.tenant=$1 AND a.builder=$2
    AND (a.creating OR a.started_at IS NOT NULL OR p.body->>'confirmedAt' IS NOT NULL OR c.placement IS NOT NULL)
 LIMIT $3`, q.TenantID, q.BuilderID, limit+1, overlaps)
	if err != nil {
		return a, err
	}
	defer rows.Close()
	for rows.Next() {
		var reserved, earliest, start, stop *time.Time
		var uncertain, unreliable bool
		if err := rows.Scan(&reserved, &earliest, &start, &stop, &uncertain, &unreliable); err != nil {
			return a, err
		}
		a.facts++
		if stop != nil {
			a.facts++
		}
		if a.facts > limit {
			return a, ErrReportLimit
		}
		switch {
		// Check chronology at database precision before either timestamp
		// can exclude the interval from the requested millisecond window.
		case reserved == nil || reserved.IsZero() || earliest == nil || reserved.After(*earliest):
			a.pending++
		case start != nil && stop != nil && stop.Before(*start):
			a.pending++
		case reserved.UnixMilli() >= q.ToMS:
			continue
		// A retry or second source makes the exact duration uncertain.
		// A trustworthy removal still bounds the affected periods.
		case !unreliable && stop != nil && stop.UnixMilli() <= q.FromMS:
			continue
		case start == nil || unreliable || uncertain:
			a.pending++
		case start.UnixMilli() >= q.ToMS:
			continue
		case stop == nil:
			a.pending++
		default:
			a.allocatedMS += max(int64(0), min(q.ToMS, stop.UnixMilli())-max(q.FromMS, start.UnixMilli()))
		}
	}
	return a, rows.Err()
}

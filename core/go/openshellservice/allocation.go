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
const allocationSchema = `
CREATE TABLE IF NOT EXISTS openshell_test.allocations (
 placement text PRIMARY KEY REFERENCES openshell_test.placements(id),
 tenant text NOT NULL, builder text NOT NULL, worker text NOT NULL, epoch bigint NOT NULL,
 creating boolean NOT NULL DEFAULT false, removing boolean NOT NULL DEFAULT false,
 disputed boolean NOT NULL DEFAULT false, started_at timestamptz, stopped_at timestamptz
);
CREATE INDEX IF NOT EXISTS os_allocations_owner ON openshell_test.allocations(tenant,builder) WHERE creating;
`

// The guard commits before dispatch. A retry cannot establish that a prior
// attempt made no changes (e.g. a successful remove followed by lost COMMIT).
// Do not extend the measured interval up to the next inventory scan.
const allocationAttempt = `
UPDATE openshell_test.allocations
SET disputed=disputed OR CASE WHEN $2 THEN creating ELSE removing END,
    creating=creating OR $2, removing=removing OR NOT $2
WHERE placement=$1`

// Cross-check the database clock against the controller at each observation.
// A slow transaction or clock anomaly can quarantine usage, never block cleanup.
func recordAllocation(ctx context.Context, tx pgx.Tx, id string, start bool, at time.Time) error {
	const tolerance = 2 * time.Second
	_, err := tx.Exec(ctx, `
 UPDATE openshell_test.allocations
 SET started_at=CASE WHEN $2 THEN coalesce(started_at,$3) ELSE started_at END,
     stopped_at=CASE WHEN NOT $2 THEN coalesce(stopped_at,$3) ELSE stopped_at END,
     disputed=disputed OR $4
 WHERE placement=$1`, id, start, at, time.Since(at).Abs() > tolerance)
	return err
}

type allocations struct {
	allocatedMS    int64
	pending, facts int
}

// Never join controller evidence into a worker's clock or deduplication
// domain. Read both sources in the same snapshot and share the replay cap.
func readAllocations(ctx context.Context, tx pgx.Tx, q usage.Query, limit int) (allocations, error) {
	var a allocations
	rows, err := tx.Query(ctx, `
 SELECT a.started_at, a.stopped_at, a.disputed OR
    (a.placement,a.tenant,a.builder,a.worker,a.epoch::text) IS DISTINCT FROM
    (p.body->>'placementId',p.body->>'tenantId',p.body->>'builderId',p.body->>'workerId',p.body->>'epoch') OR
    a.started_at IS DISTINCT FROM (p.body->>'confirmedAt')::timestamptz OR
    a.stopped_at IS DISTINCT FROM p.removed_at OR
    coalesce(p.body->>'removalGeneration','0') <> '0' OR
    (a.started_at IS NOT NULL AND (
        (p.body->>'expiresAt') IS NULL OR
        a.started_at >= least((p.body->>'expiresAt')::timestamptz,(p.body->>'fencedAt')::timestamptz))) OR
    (a.stopped_at IS NOT NULL AND (
        NOT a.removing OR (p.body->>'fencedAt') IS NULL OR
        a.stopped_at < (p.body->>'fencedAt')::timestamptz OR a.stopped_at > clock_timestamp()))
 FROM openshell_test.allocations a JOIN openshell_test.placements p ON p.id=a.placement
 WHERE a.tenant=$1 AND a.builder=$2 AND a.creating LIMIT $3`, q.TenantID, q.BuilderID, limit+1)
	if err != nil {
		return a, err
	}
	defer rows.Close()
	for rows.Next() {
		var start, stop *time.Time
		var disputed bool
		if err := rows.Scan(&start, &stop, &disputed); err != nil {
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
		case start == nil || disputed:
			a.pending++
		case start.UnixMilli() >= q.ToMS:
			continue
		case stop == nil:
			a.pending++
		case stop.Before(*start):
			a.pending++
		default:
			a.allocatedMS += max(int64(0), min(q.ToMS, stop.UnixMilli())-max(q.FromMS, start.UnixMilli()))
		}
	}
	return a, rows.Err()
}

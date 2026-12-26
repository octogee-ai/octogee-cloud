package openshellservice

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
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

-- Older workers can still forward allocations on the same sequence as
-- sessions. Preserve those observations for clock, collision and receipt
-- checks, but only the controller may supply this placement's duration.
-- Apply this to every collector and to both initial and later disputes.
CREATE OR REPLACE FUNCTION openshell_test.exclude_forwarded_allocation() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
 IF EXISTS (SELECT FROM openshell_test.allocations WHERE placement=NEW.body->>'placementId') THEN
  NEW.excluded := true;
 END IF;
 RETURN NEW;
END $$;
CREATE OR REPLACE TRIGGER exclude_forwarded_allocation BEFORE INSERT ON openshell_test.usage_events
 FOR EACH ROW WHEN (NEW.body->>'kind' IN ('allocation_start','allocation_stop'))
 EXECUTE FUNCTION openshell_test.exclude_forwarded_allocation();
CREATE OR REPLACE TRIGGER exclude_forwarded_allocation BEFORE INSERT ON openshell_test.usage_disputes
 FOR EACH ROW WHEN (NEW.body->>'kind' IN ('allocation_start','allocation_stop'))
 EXECUTE FUNCTION openshell_test.exclude_forwarded_allocation();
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

// A malformed JSON timestamp must quarantine only its own allocation.
// Casting in SQL would abort the entire report. Missing optional fields
// (confirmation and fence) are normal during provisioning.
func parseEvidenceTime(raw *string) (time.Time, bool) {
	if raw == nil {
		return time.Time{}, true
	}
	s := *raw
	const seconds = len("2006-01-02T15:04:05")
	if len(s) < seconds+1 || len(s) > seconds+10+6 || s[13] != ':' {
		return time.Time{}, false
	}
	// Go accepts a single-digit hour, comma fractions, excess precision
	// and zone offsets like -00:60. Check these before normalization.
	zone := len(s) - 1
	if s[zone] != 'Z' {
		zone = len(s) - 6
		if zone < seconds || s[zone+1:zone+3] > "23" || s[zone+4:] > "59" {
			return time.Time{}, false
		}
	}
	if zone != seconds && (s[seconds] != '.' || zone > seconds+10) {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	return t, err == nil
}

// Never join controller evidence into a worker's clock or deduplication
// domain. Read both sources in the same snapshot and share the replay cap.
func readAllocations(ctx context.Context, tx pgx.Tx, q usage.Query, limit int, overlaps []string, offline bool) (allocations, error) {
	var a allocations
	// A raw row limit could hide the only overlapping allocation behind
	// years of clean removals. Stream the owner snapshot with a separate
	// time budget of at most half the HTTP request allowance. Also bound
	// server work before the first row arrives, without raising a shorter
	// database timeout. SET LOCAL expires with this read-only transaction.
	const scanBudget = 30 * time.Second
	ctx, cancel := context.WithTimeout(ctx, scanBudget)
	defer cancel()
	var asOf time.Time
	if err := tx.QueryRow(ctx, `
 SELECT statement_timestamp(),
        pg_catalog.set_config('statement_timeout', least(nullif(setting::bigint,0), $1::bigint)::text, true)
 FROM pg_catalog.pg_settings WHERE name='statement_timeout'`, scanBudget.Milliseconds()).Scan(&asOf, nil); err != nil {
		return a, err
	}
	// The cursor closes at transaction end. Each FETCH can drain cleanly
	// on budget refusal without canceling the underlying pool connection.
	// Use one clock cutoff for all batches, even during a slow scan.
	_, err := tx.Exec(ctx, `
 DECLARE report_allocations NO SCROLL CURSOR FOR
 WITH conflicts AS (SELECT DISTINCT unnest($3::text[]) AS placement)
 SELECT p.body->>'reservedAt', p.body->>'expiresAt', p.body->>'confirmedAt', p.body->>'fencedAt',
    a.started_at, a.stopped_at, p.removed_at,
    a.retry_only OR c.placement IS NOT NULL,
    (a.disputed AND NOT a.retry_only) OR
    (a.placement,a.tenant,a.builder,a.worker,a.epoch::text) IS DISTINCT FROM
    (p.body->>'placementId',p.body->>'tenantId',p.body->>'builderId',p.body->>'workerId',p.body->>'epoch') OR
    (a.started_at IS NOT NULL AND NOT a.creating) OR
    a.stopped_at IS DISTINCT FROM p.removed_at OR
    coalesce(p.body->>'removalGeneration','0') <> '0' OR
    (a.stopped_at IS NOT NULL AND (NOT a.removing OR a.stopped_at > $4))
 FROM openshell_test.allocations a JOIN openshell_test.placements p ON p.id=a.placement
 LEFT JOIN conflicts c ON c.placement=a.placement
 WHERE a.tenant=$1 AND a.builder=$2
    AND (a.creating OR a.started_at IS NOT NULL OR p.body->>'confirmedAt' IS NOT NULL OR c.placement IS NOT NULL)`,
		q.TenantID, q.BuilderID, overlaps, asOf)
	if err != nil {
		return a, err
	}
	for {
		rows, err := tx.Query(ctx, "FETCH FORWARD 2048 FROM report_allocations")
		if err != nil {
			return a, err
		}
		err = a.readBatch(ctx, rows, q, limit)
		if err != nil || rows.CommandTag().RowsAffected() == 0 {
			// Offline replay may retry at the compact limit or continue to
			// the next closed day within this same repeatable-read view.
			if offline && (err == nil || err == ErrReportLimit) {
				if _, closeErr := tx.Exec(ctx, "CLOSE report_allocations"); closeErr != nil {
					return a, closeErr
				}
			}
			return a, err
		}
	}
}

func (a *allocations) readBatch(ctx context.Context, rows pgx.Rows, q usage.Query, limit int) error {
	defer rows.Close()
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		var reservation, expiry, confirmation, fence *string
		var start, stop, removed pgtype.Timestamptz
		var uncertain, unreliable bool
		if err := rows.Scan(&reservation, &expiry, &confirmation, &fence, &start, &stop, &removed, &uncertain, &unreliable); err != nil {
			return err
		}
		reserved, okReservation := parseEvidenceTime(reservation)
		expires, okExpiry := parseEvidenceTime(expiry)
		confirmed, okConfirmation := parseEvidenceTime(confirmation)
		fenced, okFence := parseEvidenceTime(fence)
		if !okReservation || !okExpiry || !okConfirmation || !okFence || reserved.IsZero() || !reserved.Before(expires) ||
			start.InfinityModifier != pgtype.Finite || stop.InfinityModifier != pgtype.Finite || removed.InfinityModifier != pgtype.Finite {
			unreliable = true
		}
		// Check chronology at database precision before either timestamp
		// can exclude the interval from the requested millisecond window.
		if start.Valid && start.Time.Before(reserved) || stop.Valid && stop.Time.Before(reserved) ||
			removed.Valid && removed.Time.Before(reserved) || !confirmed.IsZero() && confirmed.Before(reserved) ||
			!fenced.IsZero() && fenced.Before(reserved) || start.Valid && stop.Valid && stop.Time.Before(start.Time) {
			unreliable = true
		}
		// A legacy controller may confirm without recording a start. Its
		// confirmation must still agree with the lease and removal bounds.
		if !confirmed.IsZero() && (!confirmed.Before(expires) ||
			!fenced.IsZero() && !confirmed.Before(fenced) || removed.Valid && confirmed.After(removed.Time)) {
			unreliable = true
		}
		if start.Valid && !start.Time.Equal(confirmed) || stop.Valid && (fenced.IsZero() || stop.Time.Before(fenced)) {
			unreliable = true
		}
		switch {
		case unreliable:
			// Neither boundary is safe for excluding contradictory evidence.
			a.pending++
		case reserved.UnixMilli() >= q.ToMS:
			continue
		// A retry or second source makes the exact duration uncertain.
		// A trustworthy removal still bounds the affected periods.
		case stop.Valid && stop.Time.UnixMilli() <= q.FromMS:
			continue
		case !start.Valid || uncertain:
			a.pending++
		case start.Time.UnixMilli() >= q.ToMS:
			continue
		case !stop.Valid:
			a.pending++
		default:
			a.allocatedMS += max(int64(0), min(q.ToMS, stop.Time.UnixMilli())-max(q.FromMS, start.Time.UnixMilli()))
		}
		// Pending evidence shares the budget with confirmed intervals.
		a.facts++
		if stop.Valid {
			a.facts++
		}
		if a.facts > limit {
			return ErrReportLimit
		}
	}
	return rows.Err()
}

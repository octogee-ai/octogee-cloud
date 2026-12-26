package openshellservice

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

const (
	dailyReplay   = 100000
	compactReplay = 250000
)

// Only offline snapshots can spill to an ordered stream. Preserve the live
// replay cutoff and avoid an external sort when the day fits in memory.
func (a UsageArchive) projectDay(ctx context.Context, tx pgx.Tx, q usage.Query, proofs []ClockProof, cutoff time.Time) (verifiedDay, error) {
	data, err := readProjection(ctx, tx, q, dailyReplay, true)
	if err != nil && !errors.Is(err, ErrReportLimit) {
		return verifiedDay{}, err
	}
	compact := errors.Is(err, ErrReportLimit)
	v, err := a.verifyClocks(ctx, proofs, cutoff)
	if err != nil {
		return verifiedDay{}, err
	}
	var r usage.Report
	if compact {
		r, err = compactDay(ctx, tx, q, v)
	} else {
		for _, e := range data.events {
			if err := ctx.Err(); err != nil {
				return verifiedDay{}, err
			}
			if v.reject(e) {
				data.pending.Sources[usage.Source{WorkerID: e.WorkerID, BootID: e.BootID}] = true
			}
		}
		r, err = data.project(q)
	}
	if err != nil {
		return verifiedDay{}, err
	}
	if err := ctx.Err(); err != nil {
		return verifiedDay{}, err
	}
	return v.totals(r), nil
}

// Reuse exactly the collector's visibility, lease, receipt, and overlap
// decisions. There is no timestamp predicate. A distant disputed or open
// attempt can change the current day. The inner budget limits the sort.
// PostgreSQL may spill to disk. pgx reads the ordered stream incrementally.
const compactSQL = `WITH facts(n,body,blocked,gap,late,expiry,fence,overlap) AS (` + projectionSQL + `)
 SELECT * FROM facts ORDER BY
 (body->>'workerId') COLLATE "C",(body->>'bootId') COLLATE "C",
 (body->>'placementId') COLLATE "C",(body->>'epoch')::bigint,
 (body->>'attemptId') COLLATE "C",split_part(body->>'kind','_',1) COLLATE "C"`

func compactDay(ctx context.Context, tx pgx.Tx, q usage.Query, clocks *clockVerifier) (usage.Report, error) {
	rows, err := tx.Query(ctx, compactSQL, q.TenantID, q.BuilderID, compactReplay+1)
	if err != nil {
		return usage.Report{}, err
	}
	defer rows.Close()
	var overlaps []string
	var count, seen int
	r, err := usage.ProjectOrdered(ctx, q, func(yield func(usage.Observation, error) bool) {
		for rows.Next() {
			var row usage.Observation
			var expiry, fence string
			var duplicate bool
			if err := rows.Scan(&count, &row.Event, &row.Conflict, &row.Gap, &row.Late, &expiry, &fence, &duplicate); err != nil {
				yield(row, err)
				return
			}
			seen++
			if count > compactReplay || seen > count {
				yield(row, ErrReportLimit)
				return
			}
			e := row.Event
			if duplicate {
				overlaps = append(overlaps, e.PlacementID)
				continue
			}
			row.Conflict = clocks.reject(e) || row.Conflict
			if e.Kind == usage.SessionStop && lateSessionStop(e.UnixMS, expiry, fence) {
				row.Late = true
			}
			if !yield(row, nil) {
				return
			}
		}
		if err := rows.Err(); err != nil {
			yield(usage.Observation{}, err)
		}
	})
	if err != nil {
		return usage.Report{}, err
	}
	if seen != count {
		return usage.Report{}, pool.ErrConflict
	}
	owned, err := readAllocations(ctx, tx, q, compactReplay-count, overlaps, true)
	if err != nil {
		return usage.Report{}, err
	}
	r.Pending += owned.pending
	r.AllocatedMS += owned.allocatedMS
	return r, nil
}

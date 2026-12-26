package openshellservice

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

// UsageArchive is an offline TEST operator tool. No migration, pruning,
// export or correction runs on the controller's request path.
type UsageArchive struct {
	DB        *pgxpool.Pool
	Authority ed25519.PublicKey
}

const dayMS = int64(86400000)

// MaxClockProofs bounds both JSON expansion and signature checks.
const MaxClockProofs = 4096

// Install needs a separate, disposable TEST ledger initialized by the pool.
func (a UsageArchive) Install(ctx context.Context) error {
	_, err := a.DB.Exec(ctx, `
 CREATE TABLE IF NOT EXISTS openshell_test.usage_days (
   tenant text NOT NULL, builder text NOT NULL, day_ms bigint NOT NULL,
   revision integer NOT NULL CHECK(revision BETWEEN 1 AND 64),
   as_of timestamptz NOT NULL DEFAULT statement_timestamp(),
   summary jsonb NOT NULL,
   PRIMARY KEY(tenant,builder,day_ms,revision)
 );
 CREATE TABLE IF NOT EXISTS openshell_test.usage_retention (
   tenant text NOT NULL, builder text NOT NULL, floor_ms bigint NOT NULL,
   PRIMARY KEY(tenant,builder)
 );`)
	return err
}

// ClockSample binds an external UTC observation to one worker boot. It
// must come from an independent witness, never the worker or this tool.
type ClockSample struct {
	WorkerID      string `json:"workerId"`
	BootID        string `json:"bootId"`
	MonotonicMS   int64  `json:"monotonicMs"`
	UTCMS         int64  `json:"utcMs"`
	UncertaintyMS int64  `json:"uncertaintyMs"`
}

type ClockProof struct {
	Sample    ClockSample `json:"sample"`
	Signature []byte      `json:"signature"`
}

type DailyTotals struct {
	BuilderMS       int64  `json:"builderMs"`
	SessionMS       int64  `json:"sessionMs"`
	RunningMS       int64  `json:"runningMs"`
	AllocatedMS     int64  `json:"allocatedMs"`
	Pending         int    `json:"pending"`
	UnverifiedBoots int    `json:"unverifiedBoots"`
	WitnessDigest   string `json:"witnessDigest"`
}

// DailyUsage is a replacement snapshot, never a delta or a settlement.
// Pending counts cannot be summed across midnight.
type DailyUsage struct {
	usage.Query
	Revision int       `json:"revision"`
	AsOf     time.Time `json:"asOf"`
	DailyTotals
}

func dayQuery(q usage.Query) bool {
	_, err := usage.Project(nil, q)
	return err == nil && q.Environment == "test" && q.FromMS%dayMS == 0 && q.ToMS%dayMS == 0 && q.ToMS-q.FromMS <= 31*dayMS
}

// Intersect all independent bounds on each boot's fixed UTC offset.
// Each event needs coverage within 24 hours. A suspect observation
// quarantines the boot, even when another sample is more favorable.
func (a UsageArchive) reconcile(ctx context.Context, data projectionInput, proofs []ClockProof, now time.Time) (DailyTotals, error) {
	var totals DailyTotals
	if err := ctx.Err(); err != nil {
		return totals, err
	}
	type bounds struct {
		minimum, maximum int64
		times            []int64
	}
	byBoot := make(map[usage.Source]bounds, len(proofs))
	proofs = slices.Clone(proofs)
	slices.SortFunc(proofs, func(x, y ClockProof) int {
		a, b := x.Sample, y.Sample
		return cmp.Or(strings.Compare(a.WorkerID, b.WorkerID), strings.Compare(a.BootID, b.BootID), cmp.Compare(a.MonotonicMS, b.MonotonicMS))
	})
	// Verify a fleet bundle but only commit evidence for boots in this
	// owner's projection. Unrelated rotations must not spend revisions.
	for _, e := range data.events {
		if err := ctx.Err(); err != nil {
			return totals, err
		}
		byBoot[usage.Source{WorkerID: e.WorkerID, BootID: e.BootID}] = bounds{}
	}
	digest := sha256.New()
	for _, proof := range proofs {
		if err := ctx.Err(); err != nil {
			return totals, err
		}
		c := proof.Sample
		key := usage.Source{WorkerID: c.WorkerID, BootID: c.BootID}
		if c.WorkerID == "" || c.BootID == "" || len(c.WorkerID) > 256 || len(c.BootID) > 256 || c.MonotonicMS < 0 || c.UTCMS <= c.MonotonicMS || c.UTCMS > now.UnixMilli() || c.UncertaintyMS < 0 || c.UncertaintyMS > 100 {
			return totals, pool.ErrInvalid
		}
		raw, err := json.Marshal(c)
		if err != nil || !ed25519.Verify(a.Authority, append([]byte("openshell-test-clock-v1\n"), raw...), proof.Signature) {
			return totals, pool.ErrInvalid
		}
		window, relevant := byBoot[key]
		if !relevant {
			continue
		}
		anchor, tolerance := c.UTCMS-c.MonotonicMS, 1000-c.UncertaintyMS
		if len(window.times) == 0 {
			window.minimum, window.maximum = anchor-tolerance, anchor+tolerance
		} else {
			if window.times[len(window.times)-1] == c.MonotonicMS {
				return totals, pool.ErrInvalid
			}
			window.minimum = max(window.minimum, anchor-tolerance)
			window.maximum = min(window.maximum, anchor+tolerance)
		}
		window.times = append(window.times, c.MonotonicMS)
		byBoot[key] = window
		digest.Write(a.Authority)
		digest.Write(proof.Signature)
	}
	totals.WitnessDigest = hex.EncodeToString(digest.Sum(nil))
	disputed := make(map[usage.Source]bool)
	for _, e := range data.events {
		if err := ctx.Err(); err != nil {
			return totals, err
		}
		key := usage.Source{WorkerID: e.WorkerID, BootID: e.BootID}
		b := byBoot[key]
		i := sort.Search(len(b.times), func(i int) bool { return b.times[i] >= e.MonotonicMS-dayMS })
		anchor := e.UnixMS - e.MonotonicMS
		if e.MonotonicMS < 0 || e.UnixMS < e.MonotonicMS || anchor < b.minimum || anchor > b.maximum ||
			i == len(b.times) || b.times[i]-dayMS > e.MonotonicMS {
			disputed[key] = true
			data.pending.Sources[key] = true
		}
	}
	totals.UnverifiedBoots = len(disputed)
	return totals, nil
}

// Only one maintenance writer. Acquire the lock before the first snapshot
// query, fail fast on contention, and never lock live collector tables.
func (a UsageArchive) maintain(ctx context.Context, fn func(pgx.Tx, time.Time) error) error {
	return pgx.BeginTxFunc(ctx, a.DB, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "LOCK TABLE openshell_test.usage_days IN SHARE ROW EXCLUSIVE MODE NOWAIT"); err != nil {
			return err
		}
		var now time.Time
		if err := tx.QueryRow(ctx, "SELECT statement_timestamp()").Scan(&now); err != nil {
			return err
		}
		if time.Since(now).Abs() > 2*time.Second {
			return pool.ErrConflict
		}
		return fn(tx, now)
	})
}

// Refresh replays a closed UTC day against fresh controller evidence. Supply
// zero for the first capture and the latest known revision for corrections.
// A failed refresh leaves the previous, explicitly dated snapshot intact.
func (a UsageArchive) Refresh(ctx context.Context, q usage.Query, expected int, proofs []ClockProof) (DailyUsage, error) {
	var out DailyUsage
	if !dayQuery(q) || q.ToMS-q.FromMS != dayMS || expected < 0 || expected > 64 ||
		len(proofs) > MaxClockProofs || len(proofs) > 0 && len(a.Authority) != ed25519.PublicKeySize {
		return out, pool.ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	err := a.maintain(ctx, func(tx pgx.Tx, now time.Time) error {
		cutoff := now
		if local := time.Now(); local.Before(cutoff) {
			cutoff = local
		}
		if q.ToMS > cutoff.UnixMilli() {
			return pool.ErrInvalid
		}
		var expired bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM openshell_test.usage_retention WHERE tenant=$1 AND builder=$2 AND floor_ms>$3)`, q.TenantID, q.BuilderID, q.FromMS).Scan(&expired); err != nil {
			return err
		}
		if expired {
			return pool.ErrStale
		}
		out.Query = q
		err := tx.QueryRow(ctx, `SELECT revision,as_of,summary FROM openshell_test.usage_days
   WHERE tenant=$1 AND builder=$2 AND day_ms=$3 ORDER BY revision DESC LIMIT 1`, q.TenantID, q.BuilderID, q.FromMS).Scan(&out.Revision, &out.AsOf, &out.DailyTotals)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if out.Revision != expected || now.Before(out.AsOf) {
			return pool.ErrConflict
		}
		data, err := readProjection(ctx, tx, q, 100000)
		if err != nil {
			return err
		}
		totals, err := a.reconcile(ctx, data, proofs, cutoff)
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		r, err := data.project(q)
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		totals.Pending = r.Pending
		totals.BuilderMS, totals.SessionMS, totals.RunningMS, totals.AllocatedMS = r.BuilderMS, r.SessionMS, r.RunningMS, r.AllocatedMS
		if out.Revision > 0 && totals == out.DailyTotals {
			return nil
		}
		if out.Revision == 64 {
			return ErrReportLimit
		}
		out.Revision++
		out.DailyTotals = totals
		out.AsOf = now
		_, err = tx.Exec(ctx, `INSERT INTO openshell_test.usage_days(tenant,builder,day_ms,revision,as_of,summary) VALUES($1,$2,$3,$4,$5,$6)`, q.TenantID, q.BuilderID, q.FromMS, out.Revision, now, totals)
		return err
	})
	if err != nil {
		return DailyUsage{}, err
	}
	return out, nil
}

// Read returns latest revisions, or all corrections in order. Never
// represent a missing day as observed zero usage.
func (a UsageArchive) Read(ctx context.Context, q usage.Query, history bool) ([]DailyUsage, error) {
	if !dayQuery(q) {
		return nil, pool.ErrInvalid
	}
	rows, err := a.DB.Query(ctx, `SELECT day_ms,revision,as_of,summary FROM openshell_test.usage_days
 WHERE tenant=$1 AND builder=$2 AND day_ms>=$3 AND day_ms<$4
 AND NOT EXISTS(SELECT FROM openshell_test.usage_retention WHERE tenant=$1 AND builder=$2 AND floor_ms>$3)
 ORDER BY day_ms,revision`, q.TenantID, q.BuilderID, q.FromMS, q.ToMS)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []DailyUsage
	next := q.FromMS
	previous := 0
	for rows.Next() {
		day := DailyUsage{Query: q}
		if err := rows.Scan(&day.FromMS, &day.Revision, &day.AsOf, &day.DailyTotals); err != nil {
			return nil, err
		}
		day.ToMS = day.FromMS + dayMS
		if day.FromMS == next {
			previous = 0
			next = day.ToMS
		}
		if day.ToMS != next || day.Revision != previous+1 {
			return nil, pool.ErrConflict
		}
		if !history && previous > 0 {
			result = result[:len(result)-1]
		}
		result = append(result, day)
		previous = day.Revision
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if next != q.ToMS {
		return nil, pool.ErrStale
	}
	return result, nil
}

// Prune retires at most 128 complete days per explicit call, including
// their correction history. Never delete or edit raw evidence. The durable
// floor prevents expired snapshots being recaptured after a policy change.
func (a UsageArchive) Prune(ctx context.Context, tenant, builder string, keepDays int) (int64, error) {
	if keepDays < 30 || keepDays > 3650 || !dayQuery(usage.Query{Environment: "test", TenantID: tenant, BuilderID: builder, ToMS: dayMS}) {
		return 0, pool.ErrInvalid
	}
	var removed int64
	err := a.maintain(ctx, func(tx pgx.Tx, now time.Time) error {
		floor := min(now.UnixMilli(), time.Now().UnixMilli())/dayMS*dayMS - int64(keepDays)*dayMS
		if err := tx.QueryRow(ctx, `INSERT INTO openshell_test.usage_retention AS r VALUES($1,$2,$3)
    ON CONFLICT(tenant,builder) DO UPDATE SET floor_ms=greatest(r.floor_ms,excluded.floor_ms) RETURNING floor_ms`, tenant, builder, floor).Scan(&floor); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `WITH expired AS (
   SELECT day_ms FROM openshell_test.usage_days WHERE tenant=$1 AND builder=$2 AND day_ms<$3 AND revision=1 ORDER BY day_ms LIMIT 128
  ), deleted AS (
   DELETE FROM openshell_test.usage_days d USING expired x WHERE d.tenant=$1 AND d.builder=$2 AND d.day_ms=x.day_ms RETURNING d.day_ms
  ) SELECT count(DISTINCT day_ms) FROM deleted`, tenant, builder, floor).Scan(&removed)
	})
	if err != nil {
		return 0, err
	}
	return removed, nil
}

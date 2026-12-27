package openshellservice

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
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
 ALTER TABLE openshell_test.usage_days ADD COLUMN IF NOT EXISTS witness_index bytea, ADD COLUMN IF NOT EXISTS masked_index bytea;
 CREATE INDEX IF NOT EXISTS os_unindexed_corrections ON openshell_test.usage_days(tenant,builder,day_ms)
   WHERE revision>1 AND witness_index IS NULL;
 CREATE TABLE IF NOT EXISTS openshell_test.usage_withdrawals (
   tenant text NOT NULL, builder text NOT NULL, day_ms bigint NOT NULL,
   fingerprint bytea NOT NULL CHECK(octet_length(fingerprint)=32),
   PRIMARY KEY(tenant,builder,fingerprint,day_ms)
 );
 CREATE INDEX IF NOT EXISTS os_withdrawal_floor ON openshell_test.usage_withdrawals(tenant,builder,day_ms);
 CREATE TABLE IF NOT EXISTS openshell_test.usage_runs (
   tenant text NOT NULL, builder text NOT NULL, through_ms bigint NOT NULL,
   lookback_days integer NOT NULL CHECK(lookback_days BETWEEN 1 AND 3),
   ran_at timestamptz NOT NULL, pending_days integer NOT NULL,
   max_revision integer NOT NULL, revision_count integer NOT NULL, PRIMARY KEY(tenant,builder)
 );
 ALTER TABLE openshell_test.usage_runs ADD COLUMN IF NOT EXISTS invalidated boolean NOT NULL DEFAULT false;
 CREATE TABLE IF NOT EXISTS openshell_test.usage_retention (
   tenant text NOT NULL, builder text NOT NULL, floor_ms bigint NOT NULL,
   PRIMARY KEY(tenant,builder)
 );
 -- Preserve pre-upgrade floors at generation one. Removing the default
 -- also rejects legacy upserts which omit an expected generation.
 ALTER TABLE openshell_test.usage_retention
   ADD COLUMN IF NOT EXISTS generation bigint NOT NULL DEFAULT 1,
   ADD COLUMN IF NOT EXISTS keep_days integer;
 ALTER TABLE openshell_test.usage_retention ALTER COLUMN generation DROP DEFAULT;`)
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

type clockBounds struct {
	minimum, maximum          int64
	times                     []int64
	seen, disputed, duplicate bool
}

type clockVerifier struct {
	authority  ed25519.PublicKey
	proofs     []ClockProof
	byBoot     map[usage.Source]*clockBounds
	unverified int
}

// Verify the bounded bundle once. The owner-scoped digest is finalized
// after replay so the compactor need never retain the full worker history.
func (a UsageArchive) verifyClocks(ctx context.Context, proofs []ClockProof, now time.Time) (*clockVerifier, error) {
	v := &clockVerifier{authority: a.Authority, proofs: slices.Clone(proofs), byBoot: make(map[usage.Source]*clockBounds, len(proofs))}
	slices.SortFunc(v.proofs, func(x, y ClockProof) int {
		a, b := x.Sample, y.Sample
		return cmp.Or(strings.Compare(a.WorkerID, b.WorkerID), strings.Compare(a.BootID, b.BootID), cmp.Compare(a.MonotonicMS, b.MonotonicMS))
	})
	for _, proof := range v.proofs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c := proof.Sample
		key := usage.Source{WorkerID: c.WorkerID, BootID: c.BootID}
		if c.WorkerID == "" || c.BootID == "" || len(c.WorkerID) > 256 || len(c.BootID) > 256 || c.MonotonicMS < 0 || c.UTCMS <= c.MonotonicMS || c.UTCMS > now.UnixMilli() || c.UncertaintyMS < 0 || c.UncertaintyMS > 100 {
			return nil, pool.ErrInvalid
		}
		raw, err := json.Marshal(c)
		if err != nil || !ed25519.Verify(a.Authority, append([]byte("openshell-test-clock-v1\n"), raw...), proof.Signature) {
			return nil, pool.ErrInvalid
		}
		window := v.byBoot[key]
		anchor, tolerance := c.UTCMS-c.MonotonicMS, 1000-c.UncertaintyMS
		if window == nil {
			window = &clockBounds{minimum: anchor - tolerance, maximum: anchor + tolerance}
			v.byBoot[key] = window
		} else {
			if window.times[len(window.times)-1] == c.MonotonicMS {
				window.duplicate = true
			}
			window.minimum = max(window.minimum, anchor-tolerance)
			window.maximum = min(window.maximum, anchor+tolerance)
		}
		window.times = append(window.times, c.MonotonicMS)
	}
	return v, nil
}

// Intersect all independent bounds on each boot's fixed UTC offset.
// Each event needs coverage within 24 hours. One suspect observation
// quarantines the boot even if another sample is more favorable.
func (v *clockVerifier) reject(e usage.Event) bool {
	key := usage.Source{WorkerID: e.WorkerID, BootID: e.BootID}
	b := v.byBoot[key]
	if b == nil {
		b = &clockBounds{}
		v.byBoot[key] = b
	}
	b.seen = true
	if b.disputed {
		return true
	}
	i := sort.Search(len(b.times), func(i int) bool { return b.times[i] >= e.MonotonicMS-dayMS })
	anchor := e.UnixMS - e.MonotonicMS
	if e.MonotonicMS < 0 || e.UnixMS < e.MonotonicMS || anchor < b.minimum || anchor > b.maximum ||
		i == len(b.times) || b.times[i]-dayMS > e.MonotonicMS {
		b.disputed = true
		v.unverified++
	}
	return b.disputed
}

type verifiedDay struct {
	DailyTotals
	witnesses       []byte
	authority       ed25519.PublicKey
	signatures      [][]byte
	submitted       []byte
	submittedDigest string
}

// A changed digest can be reconciled unattended only when every previous
// signed sample survives. Canonical source/time order preserves the relative
// order of prior samples even when an earlier observation arrives late.
func (d verifiedDay) extends(previous []byte, old DailyTotals) bool {
	if old.UnverifiedBoots != 0 || len(previous)%sha256.Size != 0 || len(d.witnesses) <= len(previous) {
		return false
	}
	if len(previous) == 0 {
		empty := sha256.Sum256(nil)
		return old.WitnessDigest == hex.EncodeToString(empty[:])
	}
	digest := sha256.New()
	for i, sig := range d.signatures {
		if bytes.Equal(d.witnesses[i*sha256.Size:(i+1)*sha256.Size], previous[:sha256.Size]) {
			digest.Write(d.authority)
			digest.Write(sig)
			previous = previous[sha256.Size:]
			if len(previous) == 0 {
				// A truncated or stale index must not authorize dropping a sample.
				return hex.EncodeToString(digest.Sum(nil)) == old.WitnessDigest
			}
		}
	}
	return false
}

// A withdrawn signature still verifies. A withdrawal applies to every
// scheduled day for this owner, including days with no previous revision.
// Use bounded exact fingerprint probes. The retention floor applies even
// when a physical cleanup batch has yet to reach the withdrawing day.
func (d verifiedDay) checkWithdrawals(ctx context.Context, tx pgx.Tx, q usage.Query) error {
	if len(d.witnesses) == 0 {
		return nil
	}
	hashes := slices.Collect(slices.Chunk(d.witnesses, sha256.Size))
	var blocked bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(
 SELECT FROM openshell_test.usage_withdrawals WHERE tenant=$1 AND builder=$2
 AND fingerprint=ANY($3::bytea[]) AND day_ms>=coalesce((
 SELECT floor_ms FROM openshell_test.usage_retention WHERE tenant=$1 AND builder=$2),0))`, q.TenantID, q.BuilderID, hashes).Scan(&blocked)
	if err != nil {
		return err
	}
	if blocked {
		return pool.ErrConflict
	}
	return nil
}

// Before the first indexed replacement, accept either the exact visible
// proof set or the exact historical bundle. A controller overlap may have
// removed the last visible observation since the original manual capture.
func (d verifiedDay) hydrateIndex(ctx context.Context, tx pgx.Tx, latest DailyUsage) ([]byte, error) {
	empty := sha256.Sum256(nil)
	var restored []byte
	switch latest.WitnessDigest {
	case hex.EncodeToString(empty[:]):
		restored = []byte{}
	case d.WitnessDigest:
		restored = d.witnesses
	case d.submittedDigest:
		restored = d.submitted
	default:
		return nil, pool.ErrConflict
	}
	_, err := tx.Exec(ctx, `UPDATE openshell_test.usage_days SET witness_index=$5
 WHERE tenant=$1 AND builder=$2 AND day_ms=$3 AND revision=$4`, latest.TenantID, latest.BuilderID, latest.FromMS, latest.Revision, restored)
	return restored, err
}

// Keep an association with a masked observation only if it belonged to
// this day before the controller took over. Other owners' samples never
// enter this index. Only a manual request can withdraw a masked sample.
func (d verifiedDay) maskedWitnesses(previous, masked []byte, manual bool) ([]byte, [][]byte, error) {
	const limit = MaxClockProofs * sha256.Size
	if len(previous)%sha256.Size != 0 || len(masked)%sha256.Size != 0 || len(previous) > limit || len(masked) > limit {
		return nil, nil, pool.ErrConflict
	}
	if len(previous)+len(masked) == 0 {
		return nil, nil, nil
	}
	type fingerprint = [sha256.Size]byte
	visible := make(map[fingerprint]bool)
	for h := range slices.Chunk(d.witnesses, sha256.Size) {
		visible[fingerprint(h)] = true
	}
	supplied := make(map[fingerprint]bool)
	for h := range slices.Chunk(d.submitted, sha256.Size) {
		supplied[fingerprint(h)] = true
	}
	var keep []byte
	var removed [][]byte
	for _, index := range [][]byte{masked, previous} {
		for h := range slices.Chunk(index, sha256.Size) {
			if visible[fingerprint(h)] {
				continue
			}
			switch {
			case supplied[fingerprint(h)]:
				keep = append(keep, h...)
			case manual:
				removed = append(removed, h)
			default:
				// The visible digest cannot attest to masked evidence.
				return nil, nil, pool.ErrConflict
			}
		}
	}
	if len(keep) > limit {
		return nil, nil, ErrReportLimit
	}
	return keep, removed, nil
}

// Only visible proofs can clear a withdrawal. A fleet bundle containing
// an unrelated or masked sample does not reinstate that sample.
func (d verifiedDay) updateWithdrawals(ctx context.Context, tx pgx.Tx, q usage.Query, removed [][]byte) error {
	if len(removed) > 0 {
		if _, err := tx.Exec(ctx, `INSERT INTO openshell_test.usage_withdrawals(tenant,builder,day_ms,fingerprint)
 SELECT $1,$2,$3,unnest($4::bytea[]) ON CONFLICT DO NOTHING`, q.TenantID, q.BuilderID, q.FromMS, removed); err != nil {
			return err
		}
		// A correction outside the monitored window can invalidate its
		// supporting evidence. Keep the last-run receipt visibly stale.
		if _, err := tx.Exec(ctx, `UPDATE openshell_test.usage_runs SET invalidated=true WHERE tenant=$1 AND builder=$2`, q.TenantID, q.BuilderID); err != nil {
			return err
		}
	}
	if len(d.witnesses) > 0 {
		_, err := tx.Exec(ctx, `DELETE FROM openshell_test.usage_withdrawals
 WHERE tenant=$1 AND builder=$2 AND day_ms=$3 AND fingerprint=ANY($4::bytea[])`, q.TenantID, q.BuilderID, q.FromMS, slices.Collect(slices.Chunk(d.witnesses, sha256.Size)))
		return err
	}
	return nil
}

func (v *clockVerifier) totals(r usage.Report) (verifiedDay, error) {
	// An empty bytea represents a reviewed empty set. NULL identifies
	// pre-upgrade rows that still have only a digest.
	day := verifiedDay{witnesses: []byte{}, submitted: []byte{}, authority: v.authority, DailyTotals: DailyTotals{UnverifiedBoots: v.unverified, Pending: r.Pending, BuilderMS: r.BuilderMS, SessionMS: r.SessionMS, RunningMS: r.RunningMS, AllocatedMS: r.AllocatedMS}}
	digest, all := sha256.New(), sha256.New()
	for _, proof := range v.proofs {
		c := proof.Sample
		window := v.byBoot[usage.Source{WorkerID: c.WorkerID, BootID: c.BootID}]
		// Every sample has already passed signature and timestamp checks.
		// Duplicate monotonic readings conflict only on a projected boot.
		if window.seen && window.duplicate {
			return verifiedDay{}, pool.ErrInvalid
		}
		part := sha256.New()
		part.Write(v.authority)
		part.Write(proof.Signature)
		fp := part.Sum(nil)
		day.submitted = append(day.submitted, fp...)
		all.Write(v.authority)
		all.Write(proof.Signature)
		if window.seen {
			digest.Write(v.authority)
			digest.Write(proof.Signature)
			day.witnesses = append(day.witnesses, fp...)
			day.signatures = append(day.signatures, proof.Signature)
		}
	}
	day.WitnessDigest = hex.EncodeToString(digest.Sum(nil))
	day.submittedDigest = hex.EncodeToString(all.Sum(nil))
	return day, nil
}

// Only one maintenance writer. Acquire the lock before the first snapshot
// query, fail fast on contention, and never lock live collector tables.
func (a UsageArchive) maintain(ctx context.Context, fn func(pgx.Tx, time.Time) error) error {
	conn, err := a.DB.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	// Inspect tighter operator limits on the same connection outside the
	// transaction. No snapshot query may precede the maintenance lock.
	var statement, lock, idle int
	err = conn.QueryRow(ctx, `SELECT
	 least(max(nullif(setting::int,0)) FILTER(WHERE name='statement_timeout'),30000),
	 least(max(nullif(setting::int,0)) FILTER(WHERE name='lock_timeout'),1000),
	 least(max(nullif(setting::int,0)) FILTER(WHERE name='idle_in_transaction_session_timeout'),60000)
	 FROM pg_catalog.pg_settings WHERE name IN ('statement_timeout','lock_timeout','idle_in_transaction_session_timeout')`).Scan(&statement, &lock, &idle)
	if err != nil {
		return err
	}
	return pgx.BeginTxFunc(ctx, conn, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
		limits := fmt.Sprintf("SET LOCAL statement_timeout=%d; SET LOCAL lock_timeout=%d; SET LOCAL idle_in_transaction_session_timeout=%d; ", statement, lock, idle)
		if _, err := tx.Exec(ctx, limits+"LOCK TABLE openshell_test.usage_days IN SHARE ROW EXCLUSIVE MODE NOWAIT"); err != nil {
			var pg *pgconn.PgError
			if errors.As(err, &pg) && pg.Code == "55P03" {
				return errors.Join(errWriterBusy, err)
			}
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

// Reindex restores a single retained receipt from its exact, independently
// signed observations. Ordered replay reconstructs withdrawals without
// recomputing historic totals from today's journal or spending revisions.
func (a UsageArchive) Reindex(ctx context.Context, q usage.Query, revision int, proofs []ClockProof) error {
	if !dayQuery(q) || q.ToMS-q.FromMS != dayMS || revision < 1 || revision > 64 ||
		len(proofs) > MaxClockProofs || len(a.Authority) != ed25519.PublicKeySize {
		return pool.ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	return a.maintain(ctx, func(tx pgx.Tx, now time.Time) error {
		var digest string
		var current, previous, masked []byte
		err := tx.QueryRow(ctx, `SELECT d.summary->>'witnessDigest',d.witness_index,p.witness_index,p.masked_index
 FROM openshell_test.usage_days d LEFT JOIN openshell_test.usage_days p
 ON (p.tenant,p.builder,p.day_ms,p.revision)=(d.tenant,d.builder,d.day_ms,d.revision-1)
 WHERE d.tenant=$1 AND d.builder=$2 AND d.day_ms=$3 AND d.revision=$4
 AND NOT EXISTS (SELECT FROM openshell_test.usage_retention WHERE tenant=$1 AND builder=$2 AND floor_ms>$3)`,
			q.TenantID, q.BuilderID, q.FromMS, revision).Scan(&digest, &current, &previous, &masked)
		if errors.Is(err, pgx.ErrNoRows) {
			return pool.ErrStale
		}
		if err != nil {
			return err
		}
		v, err := a.verifyClocks(ctx, proofs, now)
		if err != nil {
			return err
		}
		// The operator supplies the owner-visible subset from this receipt.
		// The digest, not the current journal, establishes membership.
		for _, boot := range v.byBoot {
			boot.seen = true
		}
		day, err := v.totals(usage.Report{})
		if err != nil {
			return err
		}
		if day.WitnessDigest != digest {
			return pool.ErrConflict
		}
		if current != nil {
			if !bytes.Equal(current, day.witnesses) {
				return pool.ErrConflict
			}
			return nil // A retry must never undo a later withdrawal.
		}
		// A first receipt can never approve or withdraw evidence, including
		// when a prior version left an indexed correction after it.
		if revision > 1 {
			// Replay changes only at the end of an uninterrupted indexed
			// prefix. At most 64 receipts share the owner and day.
			var next bool
			err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE revision<$4)=$4::int-1
 AND count(*) FILTER (WHERE revision>$4)=0 FROM openshell_test.usage_days
 WHERE tenant=$1 AND builder=$2 AND day_ms=$3 AND witness_index IS NOT NULL`,
				q.TenantID, q.BuilderID, q.FromMS, revision).Scan(&next)
			if err != nil {
				return err
			}
			if !next {
				return pool.ErrConflict
			}
			// A digest-only writer could not preserve masked associations.
			// Treat every missing observation as withdrawn.
			_, removed, err := day.maskedWitnesses(previous, masked, true)
			if err != nil {
				return err
			}
			if err := day.updateWithdrawals(ctx, tx, q, removed); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `UPDATE openshell_test.usage_days SET witness_index=$5
 WHERE tenant=$1 AND builder=$2 AND day_ms=$3 AND revision=$4`, q.TenantID, q.BuilderID, q.FromMS, revision, day.witnesses)
		return err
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
		return a.refreshDay(ctx, tx, q, &expected, proofs, now, &out)
	})
	if err != nil {
		return DailyUsage{}, err
	}
	return out, nil
}

// Only a scheduled reconciliation can use the revision read under the
// maintenance lock. Manual requests must present their expected revision.
func (a UsageArchive) refreshDay(ctx context.Context, tx pgx.Tx, q usage.Query, expected *int, proofs []ClockProof, now time.Time, out *DailyUsage) error {
	cutoff := now
	if local := time.Now(); local.Before(cutoff) {
		cutoff = local
	}
	if q.ToMS > cutoff.UnixMilli() {
		return pool.ErrInvalid
	}
	var expired, unresolved bool
	if err := tx.QueryRow(ctx, `SELECT
 EXISTS(SELECT FROM openshell_test.usage_retention WHERE tenant=$1 AND builder=$2 AND floor_ms>$3),
 EXISTS(SELECT FROM openshell_test.usage_days WHERE tenant=$1 AND builder=$2 AND day_ms=$3
 AND revision>1 AND witness_index IS NULL)`, q.TenantID, q.BuilderID, q.FromMS).Scan(&expired, &unresolved); err != nil {
		return err
	}
	if expired {
		return pool.ErrStale
	}
	if unresolved {
		return pool.ErrConflict
	}
	out.Query = q
	var previous, masked []byte
	err := tx.QueryRow(ctx, `SELECT revision,as_of,summary,witness_index,masked_index FROM openshell_test.usage_days
   WHERE tenant=$1 AND builder=$2 AND day_ms=$3 ORDER BY revision DESC LIMIT 1`, q.TenantID, q.BuilderID, q.FromMS).Scan(&out.Revision, &out.AsOf, &out.DailyTotals, &previous, &masked)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	// A controller allocation may supersede a worker fact, leaving the
	// same empty digest. Only an explicit review may release a quarantine.
	if (expected != nil && out.Revision != *expected) || now.Before(out.AsOf) || (expected == nil && out.UnverifiedBoots > 0) {
		return pool.ErrConflict
	}
	day, err := a.projectDay(ctx, tx, q, proofs, cutoff)
	if err != nil {
		return err
	}
	totals := day.DailyTotals
	if expected != nil && out.Revision == 1 && previous == nil {
		previous, err = day.hydrateIndex(ctx, tx, *out)
		if err != nil {
			return err
		}
	}
	keep, removed, err := day.maskedWitnesses(previous, masked, expected != nil)
	if err != nil {
		return err
	}
	if expected == nil {
		if totals.UnverifiedBoots > 0 {
			return pool.ErrConflict
		}
		if out.Revision > 0 && totals.WitnessDigest != out.WitnessDigest && !day.extends(previous, out.DailyTotals) {
			return pool.ErrConflict
		}
		if err := day.checkWithdrawals(ctx, tx, q); err != nil {
			return err
		}
	} else if out.Revision > 0 && (day.WitnessDigest != out.WitnessDigest || len(removed) != 0) {
		if err := day.updateWithdrawals(ctx, tx, q, removed); err != nil {
			return err
		}
	}
	if out.Revision > 0 && totals == out.DailyTotals && bytes.Equal(keep, masked) {
		return nil
	}
	if out.Revision > 0 && previous == nil {
		// An unchanged legacy receipt may be reported. Never create an
		// indexed successor while its predecessor still needs review.
		return pool.ErrConflict
	}
	if out.Revision == 64 {
		return ErrReportLimit
	}
	out.Revision++
	out.DailyTotals = totals
	out.AsOf = now
	_, err = tx.Exec(ctx, `INSERT INTO openshell_test.usage_days(tenant,builder,day_ms,revision,as_of,summary,witness_index,masked_index) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, q.TenantID, q.BuilderID, q.FromMS, out.Revision, now, totals, day.witnesses, keep)
	return err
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

// RetentionState represents the last accepted policy. Generation zero
// means no previous request. Migrated floors have an unknown KeepDays.
type RetentionState struct {
	Generation        int64 `json:"generation"`
	FloorMS           int64 `json:"floorMs"`
	KeepDays          int   `json:"keepDays,omitempty"`
	DaysPruned        int64 `json:"daysPruned"`
	WithdrawalsPruned int64 `json:"withdrawalsPruned"`
}

func validOwner(tenant, builder string) bool {
	return dayQuery(usage.Query{Environment: "test", TenantID: tenant, BuilderID: builder, ToMS: dayMS})
}

func (a UsageArchive) Retention(ctx context.Context, tenant, builder string) (RetentionState, error) {
	var state RetentionState
	if !validOwner(tenant, builder) {
		return state, pool.ErrInvalid
	}
	err := a.DB.QueryRow(ctx, `SELECT generation,floor_ms,coalesce(keep_days,0) FROM openshell_test.usage_retention WHERE tenant=$1 AND builder=$2`, tenant, builder).Scan(&state.Generation, &state.FloorMS, &state.KeepDays)
	if errors.Is(err, pgx.ErrNoRows) {
		return RetentionState{}, nil
	}
	return state, err
}

// Prune retires at most 128 days. Each call, even a retry, must match
// the last accepted generation. Never resurrect previously expired rows.
func (a UsageArchive) Prune(ctx context.Context, tenant, builder string, keepDays int, expected int64) (RetentionState, error) {
	var result RetentionState
	if keepDays < 30 || keepDays > 3650 || expected < 0 || !validOwner(tenant, builder) {
		return result, pool.ErrInvalid
	}
	err := a.maintain(ctx, func(tx pgx.Tx, now time.Time) error {
		floor := min(now.UnixMilli(), time.Now().UnixMilli())/dayMS*dayMS - int64(keepDays)*dayMS
		err := tx.QueryRow(ctx, `INSERT INTO openshell_test.usage_retention AS r (tenant,builder,floor_ms,keep_days,generation)
    SELECT $1, $2, $3, $4, 1 WHERE $5::bigint=0 OR EXISTS(
      SELECT FROM openshell_test.usage_retention WHERE tenant=$1 AND builder=$2 AND generation=$5)
    ON CONFLICT(tenant,builder) DO UPDATE SET floor_ms=greatest(r.floor_ms,excluded.floor_ms),
      generation=r.generation+1,keep_days=excluded.keep_days WHERE r.generation=$5
    RETURNING generation,floor_ms,keep_days`, tenant, builder, floor, keepDays, expected).Scan(&result.Generation, &result.FloorMS, &result.KeepDays)
		if errors.Is(err, pgx.ErrNoRows) {
			return pool.ErrConflict
		}
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM openshell_test.usage_withdrawals WHERE ctid IN (
 SELECT ctid FROM openshell_test.usage_withdrawals
 WHERE tenant=$1 AND builder=$2 AND day_ms<$3 ORDER BY day_ms LIMIT 8192)`, tenant, builder, result.FloorMS)
		if err != nil {
			return err
		}
		result.WithdrawalsPruned = tag.RowsAffected()
		return tx.QueryRow(ctx, `WITH expired AS (
   SELECT day_ms FROM openshell_test.usage_days WHERE tenant=$1 AND builder=$2 AND day_ms<$3 AND revision=1 ORDER BY day_ms LIMIT 128
  ), deleted AS (
   DELETE FROM openshell_test.usage_days d USING expired x WHERE d.tenant=$1 AND d.builder=$2 AND d.day_ms=x.day_ms RETURNING d.day_ms
  ) SELECT count(DISTINCT day_ms) FROM deleted`, tenant, builder, result.FloorMS).Scan(&result.DaysPruned)
	})
	if err != nil {
		return RetentionState{}, err
	}
	return result, nil
}

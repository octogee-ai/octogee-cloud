package openshellservice

import (
	"context"
	"crypto/ed25519"
	"time"

	"github.com/jackc/pgx/v5"
	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

// WitnessedReport is a provisional, point-in-time projection, not a ledger
// revision. Independent clock evidence covers time, not event completeness.
type WitnessedReport struct {
	Report        usage.Report `json:"report"`
	AsOf          time.Time    `json:"asOf"`
	WitnessDigest string       `json:"witnessDigest"`
}

// WitnessReport replays a closed TEST window against the collector's journal.
// Keep the live replay budget and check withdrawals in the same snapshot.
// Nothing in this path installs tables or advances an accounting revision.
func (a UsageArchive) WitnessReport(ctx context.Context, q usage.Query, proofs []ClockProof) (WitnessedReport, error) {
	return a.witnessReport(ctx, q, proofs, nil)
}

func (a UsageArchive) witnessReport(ctx context.Context, q usage.Query, proofs []ClockProof, audit *auditSnapshot) (WitnessedReport, error) {
	var empty WitnessedReport
	if !validLiveQuery(q) || len(proofs) == 0 || len(proofs) > MaxClockProofs || len(a.Authority) != ed25519.PublicKeySize {
		return empty, pool.ErrInvalid
	}
	tx, err := a.DB.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return empty, err
	}
	defer rollbackUsage(ctx, tx)
	var now time.Time
	var retained, unresolved bool
	if err = tx.QueryRow(ctx, `SELECT statement_timestamp(), NOT EXISTS(
      SELECT FROM openshell_test.usage_retention WHERE tenant=$1 AND builder=$2 AND floor_ms>$3), `+legacyCorrections, q.TenantID, q.BuilderID, q.FromMS).Scan(&now, &retained, &unresolved); err != nil {
		return empty, err
	}
	if unresolved {
		return empty, pool.ErrConflict
	}
	local := time.Now()
	cutoff := min(now.UnixMilli(), local.UnixMilli())
	if !retained || q.ToMS > cutoff || local.Sub(now).Abs() > 2*time.Second {
		return empty, pool.ErrStale
	}
	clocks, err := a.verifyClocks(ctx, proofs, time.UnixMilli(cutoff))
	if err != nil {
		return empty, err
	}
	data, err := readProjection(ctx, tx, q, liveReplay, false)
	if err != nil {
		return empty, err
	}
	// A positive total from one session does not resolve a second disputed
	// boot or a gap hidden by the reporter's window. Check retained history.
	if len(data.pending.Sources) > 0 || len(data.pending.Gaps) > 0 {
		return empty, pool.ErrConflict
	}
	for _, event := range data.events {
		if clocks.reject(event) {
			return empty, pool.ErrConflict
		}
	}
	day, err := clocks.totals(usage.Report{})
	if err != nil {
		return empty, err
	}
	if err = day.checkWithdrawals(ctx, tx, q); err != nil {
		return empty, err
	}
	if audit != nil {
		if err = audit.read(ctx, tx, q, data.events); err != nil {
			return empty, err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return empty, err
	}
	report, err := data.project(q)
	if err != nil {
		return empty, err
	}
	if report.Pending != 0 || report.BuilderMS <= 0 || report.RunningMS < report.SessionMS {
		return empty, pool.ErrConflict
	}
	return WitnessedReport{Report: report, AsOf: now.UTC(), WitnessDigest: day.WitnessDigest}, nil
}

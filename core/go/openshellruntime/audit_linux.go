package openshellruntime

import (
	"context"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

// AuditPlacement is the controller's only trusted operation. Measure a fresh
// guarded inventory and grant check after dispatch, independently of the
// producer's timestamps. Never issue a receipt on a failed check, canceled
// job or unconfirmed stop. The caller must durably claim the session first.
func (r *Runtime) AuditPlacement(ctx context.Context, q Request) (usage.AuditReceipt, error) {
	var receipt usage.AuditReceipt
	job, done := boundedProbe(ctx, 30*time.Second)
	defer done()
	err := r.Do(job, q, func(leased context.Context) error {
		w := r.state
		// Bound inventory like the provider preflight. A slow provider
		// cannot consume the rest of the lease doing an audit.
		probe, cancel := boundedProbe(leased, usage.AuditCheckLimit)
		defer cancel()
		from := time.Now()
		p, err := w.admit(probe, q)
		if err != nil {
			return err
		}
		if err = w.checkWorkspace(probe, p); err != nil {
			return err
		}
		to := time.Now()
		wall := to.Round(0).Sub(from.Round(0))
		if wall < 0 || (wall-to.Sub(from)).Abs() > time.Millisecond {
			return pool.ErrStale
		}
		receipt = usage.AuditReceipt{
			Kind: usage.PlacementAudit, WorkerID: p.WorkerID, BootID: w.cfg.Lifecycle.BootID,
			TrustedAssignment: usage.TrustedAssignment{
				TenantID: p.TenantID, BuilderID: p.BuilderID, PlacementID: p.PlacementID, WorkspaceID: p.WorkspaceID,
				Epoch: p.Epoch, WorkloadID: q.WorkloadID, SessionID: q.SessionID,
			},
			FromMS: from.UnixMilli(), ToMS: to.UnixMilli(),
		}
		if !receipt.Valid() {
			return pool.ErrInvalid
		}
		return nil
	})
	if err != nil {
		return usage.AuditReceipt{}, err
	}
	return receipt, nil
}

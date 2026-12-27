package platformstate

import (
	"context"
	"errors"
	"time"
)

var ErrVMClaimed = errors.New("VM lifecycle operation in progress")

// WithVMClaim serializes mutation of a reusable Compute Engine name. Never
// retry the callback, which can issue a non-transactional cloud request.
func (s *Store) WithVMClaim(ctx context.Context, project, zone, name string, fn func(context.Context, *Store) error) error {
	if project == "" || zone == "" || name == "" {
		return errors.New("VM claim requires project, zone and name")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	return s.Transaction(ctx, TransactionOptions{Label: "fleet.vmClaim", MaxAttempts: 1, IdleInTxSessionTimeout: "150s", readCommitted: true}, func(tx *Store) error {
		var acquired bool
		key := "octogee:vm:" + project + "/" + zone + "/" + name
		if err := tx.FleetRegistry.session.QueryRow(ctx, "fleet.vmClaim", "SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0))", key).Scan(&acquired); err != nil {
			return err
		}
		if !acquired {
			return ErrVMClaimed
		}
		return fn(ctx, tx)
	})
}

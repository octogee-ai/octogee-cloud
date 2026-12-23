package main

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"os"
	"syscall"
	"time"
)

// Directory locks are per volume. Never remove another live process's
// snapshots, even with two PID namespaces sharing the temporary mount.
func ownSnapshots(tmp string) (*os.File, error) {
	dir, err := os.Open(tmp)
	if err != nil {
		return nil, err
	}
	if syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		dir.Close()
		return nil, errors.New("credential volume already in use")
	}
	return dir, nil
}

type ownershipKey struct{}

func ownership(ctx context.Context) context.Context {
	if owner, ok := ctx.Value(ownershipKey{}).(context.Context); ok {
		return owner
	}
	return context.Background()
}

var errOwnershipLost = errors.New("controller ownership heartbeat failed")

// The session stays open through the last handler and queue cleanup.
// A lost database session also stops admission. Durable placement
// guards remain authoritative during an unplanned disconnect.
func ownController(init, parent context.Context, cfg *pgx.ConnConfig) (context.Context, func(), error) {
	session, err := pgx.ConnectConfig(init, cfg.Copy())
	if err != nil {
		return nil, nil, errors.New("cannot open controller ownership session")
	}
	closeSession := func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = session.Close(ctx)
	}
	var claimed bool
	if session.QueryRow(init, "SELECT pg_try_advisory_lock(1627,2)").Scan(&claimed) != nil || !claimed {
		closeSession()
		return nil, nil, errors.New("controller ownership unavailable")
	}
	owner, lost := context.WithCancelCause(context.Background())
	ctx, stop := context.WithCancelCause(context.WithValue(parent, ownershipKey{}, owner))
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-owner.Done():
				return
			case <-ticker.C:
				// Parent cancellation requests a drain. Never interrupt a ping
				// and drop the session lock merely because draining began.
				probe, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				err := session.Ping(probe)
				cancel()
				if err != nil {
					lost(errOwnershipLost)
					stop(errOwnershipLost)
					return
				}
			}
		}
	}()
	return ctx, func() { lost(nil); stop(nil); <-done; closeSession() }, nil
}

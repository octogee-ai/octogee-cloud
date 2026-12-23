package main

import (
	"context"
	"errors"
	"os"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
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

// A heartbeat can lag the loss of the ownership session. Fence each
// checkout, including queue claims, detached cleanup and readiness. The
// provider transaction keeps its connection through the entire CLI call.
// A successor cannot publish its generation until earlier loans finish.
func fencePool(ctx context.Context, session *pgx.Conn, cfg *pgxpool.Config) error {
	var generation string
	err := pgx.BeginTxFunc(ctx, session, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(1627,3);
 CREATE SCHEMA IF NOT EXISTS openshell_test;
 CREATE TABLE IF NOT EXISTS openshell_test.controller_owner(
 singleton boolean PRIMARY KEY CHECK(singleton), generation uuid NOT NULL, pid int NOT NULL)`); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO openshell_test.controller_owner VALUES(true,gen_random_uuid(),pg_backend_pid())
 ON CONFLICT(singleton) DO UPDATE SET generation=excluded.generation,pid=excluded.pid
 RETURNING generation::text`).Scan(&generation)
	})
	if err != nil {
		return err
	}
	cfg.PrepareConn = func(ctx context.Context, conn *pgx.Conn) (bool, error) {
		// Use a fresh snapshot after taking the lock. Any failure destroys
		// the connection so a session lock can never return to the pool.
		if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock_shared(1627,3)"); err != nil {
			return false, err
		}
		var current bool
		err := conn.QueryRow(ctx, `SELECT EXISTS (
 SELECT FROM openshell_test.controller_owner o JOIN pg_catalog.pg_locks l ON l.pid=o.pid
 WHERE o.singleton AND o.generation=$1::text::uuid AND l.locktype='advisory'
 AND l.database=(SELECT oid FROM pg_database WHERE datname=current_database())
 AND l.classid=1627 AND l.objid=2 AND l.objsubid=2 AND l.mode='ExclusiveLock' AND l.granted)`, generation).Scan(&current)
		if err != nil {
			return false, err
		}
		if !current {
			return false, errOwnershipLost
		}
		return true, nil
	}
	cfg.AfterRelease = func(conn *pgx.Conn) bool {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		var released bool
		return conn.QueryRow(ctx, "SELECT pg_advisory_unlock_shared(1627,3)").Scan(&released) == nil && released
	}
	return nil
}

// The session stays open through the last handler and queue cleanup.
// A lost database session also stops admission. Durable placement
// guards remain authoritative during an unplanned disconnect.
func ownController(init, parent context.Context, cfg *pgxpool.Config) (context.Context, func(), error) {
	return ownControllerWithHeartbeat(init, parent, cfg, time.Second)
}

func ownControllerWithHeartbeat(init, parent context.Context, cfg *pgxpool.Config, interval time.Duration) (context.Context, func(), error) {
	session, err := pgx.ConnectConfig(init, cfg.ConnConfig.Copy())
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
	if err := fencePool(init, session, cfg); err != nil {
		closeSession()
		return nil, nil, errors.New("controller ownership fence unavailable")
	}
	owner, lost := context.WithCancelCause(context.Background())
	ctx, stop := context.WithCancelCause(context.WithValue(parent, ownershipKey{}, owner))
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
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

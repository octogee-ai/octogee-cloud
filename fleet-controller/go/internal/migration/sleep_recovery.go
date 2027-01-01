package migration

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

// Each advisory lock needs one connection while its callback uses another.
// Share the budget across stores backed by the same pool. Never queue a
// second worker behind a held slot while it may itself hold a connection.
var builderLocks = struct {
	sync.Mutex
	active map[*pgxpool.Pool]int32
}{active: make(map[*pgxpool.Pool]int32)}

func reserveBuilderLock(pool *pgxpool.Pool) (func(), error) {
	limit := pool.Stat().MaxConns() / 2
	if limit == 0 {
		return nil, errors.New("builder recovery requires at least two database connections")
	}
	builderLocks.Lock()
	defer builderLocks.Unlock()
	if builderLocks.active[pool] >= limit {
		return nil, ErrWakePending
	}
	builderLocks.active[pool]++
	return func() {
		builderLocks.Lock()
		defer builderLocks.Unlock()
		builderLocks.active[pool]--
		if builderLocks.active[pool] == 0 {
			delete(builderLocks.active, pool)
		}
	}, nil
}

// A quiesce may still be polling, or a schedule removal may already be on
// the wire when another replica sees a sleeping target. Serialize only this
// user's source mutations and their journal transitions. Try once so a busy
// source never ties up a second migration worker. The transaction owns only
// an advisory lock, never the external effects or their retry policy.
func withBuilderSource(ctx context.Context, w TransferWorker, in HandoffRequest, work func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, 14*time.Minute)
	defer cancel()
	release, err := reserveBuilderLock(w.DB.Pool())
	if err != nil {
		return err
	}
	defer release()
	tx, err := w.DB.Pool().Begin(ctx)
	if err != nil {
		return err
	}
	defer func() {
		cleanup, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		_ = tx.Rollback(cleanup)
	}()
	if _, err := tx.Exec(ctx, "SET LOCAL idle_in_transaction_session_timeout = '15min'"); err != nil {
		return err
	}
	var locked bool
	key := "builder-source:" + w.DB.Schema() + ":" + in.UID
	if err := tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0))", key).Scan(&locked); err != nil {
		return err
	}
	if !locked {
		return ErrWakePending
	}
	return work(ctx)
}

// RecoverDrainedBuilder restores ingress while an isolated target is unavailable.
// ReadMove pins a quiescing activation to its uncommitted Shared source.
// A pre-copy has no serving rights. Retain the rollback and its cleanup obligation
// until the normal worker can unmount it. Never reverse a claimed final transfer.
func RecoverDrainedBuilder(ctx context.Context, w TransferWorker, initial MoveState, src surge.SurgePod, verify func(context.Context, MoveState) error) error {
	op, in := initial.Operation, initial.Request
	if op.Status != "running" || op.CutoverCommittedAt != nil || in.BuilderLease == "" || initial.Assignment.State != "quiescing" ||
		op.SchedulerHandoff["builderAcknowledgment"] != nil || op.SchedulerHandoff["forwardRecovery"] != nil ||
		(initial.Transfer != nil && initial.Transfer.RestoredTo != "") || len(op.Steps) < 2 {
		return nil
	}
	step, status := currentStep(op), "running"
	rollback := RollingBack(op)
	if rollback {
		step, status = stepFromEnd(op.Steps, 2), "failed"
	}
	if step["status"] != status {
		return nil
	}
	// Wake can only interrupt the quiesced or captured Builder segments.
	// A failed capture may already hold a snapshot for rollback.
	phase, _ := step["name"].(string)
	switch {
	case captureMove[phase].run != nil || resumeBusy[phase].run != nil:
		if initial.Transfer != nil && !rollback {
			return errors.New("unexpected schedule transfer before drain")
		}
	case stageMove[phase].run != nil:
		if initial.Transfer == nil {
			return errors.New("missing source schedule transfer")
		}
	default:
		return nil
	}
	return withBuilderSource(ctx, w, in, func(ctx context.Context) error {
		if _, err := checkReplayBoundary(ctx, w.DB, in); !errors.Is(err, ErrWakePending) {
			return err
		}
		task, err := w.DB.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(in.MigrationID, "final"))
		if err != nil || task != nil {
			return err
		}
		pinned, err := recordedPod(op.Output["sourceEndpoint"])
		if err != nil || pinned.UID != src.UID || pinned.GatewayContainerID != src.GatewayContainerID || pinned.PodIP != src.PodIP {
			return errors.New("drained Shared source changed")
		}
		m := moveSession{SharedMove: SharedMove{Worker: w, Source: src, CheckPair: verify}, MoveState: initial, wake: &initial}
		_, run := m.plan()
		if run == nil {
			return errMoveCheckpoint
		}
		return run(ctx)
	})
}

// Normal rollback enters after cleanup. A sleeping target needs a durable
// rollback first and keeps it open until the destination can be cleaned.
func (m *moveSession) restoreSource(ctx context.Context) error {
	w, in := m.Worker, m.Request
	if m.phase != revertStep {
		// advance fences the operation revision and checks again that no
		// competing worker has claimed the final import.
		if err := m.advance(ctx, revertStep, nil); err != nil {
			return err
		}
		live, err := w.DB.Journal.GetOperation(ctx, m.Operation.ID)
		if err != nil {
			return err
		}
		if live == nil || !RollingBack(*live) {
			return errors.New("migration rollback changed")
		}
		m.Operation, m.phase = *live, revertStep
	}
	if err := m.check(ctx); err != nil {
		return err
	}
	if err := m.resume(ctx); err != nil || m.wake == nil && m.Transfer == nil {
		return err
	}
	if m.wake == nil {
		if err := m.check(ctx); err != nil {
			return err
		}
		return w.Client.RestoreJobs(ctx, m.src, m.Transfer.Records)
	}
	// The reservation transaction below reads the full move under its
	// own fence. Only the external endpoint check must precede it.
	if err := m.CheckPair(ctx, m.MoveState); err != nil {
		return err
	}
	// Reserve the transfer across the 330s RPC and final source check.
	// Roll back the reservation and serving change together. Never retry
	// a transaction with an external effect.
	ctx, cancel := context.WithTimeout(ctx, 345*time.Second)
	defer cancel()
	return w.DB.Transaction(ctx, platformstate.TransactionOptions{Label: "migration.restore-shared-during-wake", MaxAttempts: 1, IdleInTxSessionTimeout: "360s"}, func(tx *platformstate.Store) error {
		if _, err := m.read(ctx, tx); err != nil {
			return err
		}
		now := w.Now().UnixMilli()
		if m.Transfer != nil {
			if err := m.recordRestoration(ctx, tx, in.From, now); err != nil {
				return err
			}
			if err := w.Client.RestoreJobs(ctx, m.src, m.Transfer.Records); err != nil {
				return err
			}
		}
		if err := m.CheckPair(ctx, *m.wake); err != nil {
			return err
		}
		return m.sourceState(ctx, tx, drainStep, now)
	})
}

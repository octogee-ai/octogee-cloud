package openshellservice

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
)

// PlacementAuthority is an in-process controller capability for one worker
// and realm. Never pass the service, DB or provider credentials to a workload.
type PlacementAuthority struct {
	service         *Service
	workerID, realm string
}

// PlacementAuthority binds to the controller's independently pinned route.
// Disabling allocation metering closes admissions but preserves late stops.
func (s *Service) PlacementAuthority(workerID, realm string) (*PlacementAuthority, error) {
	if s == nil || s.db == nil || !pool.ValidWorkerID(workerID) || realm == "" || s.routes[workerID].realm != realm {
		return nil, pool.ErrInvalid
	}
	return &PlacementAuthority{service: s, workerID: workerID, realm: realm}, nil
}

func (a *PlacementAuthority) valid(id string, epoch uint64) bool {
	return a != nil && a.service != nil && id != "" && len(id) <= 63 && epoch > 0 && epoch <= math.MaxInt64
}

// Resolve only by immutable placement ID. Cross-check the owner at reservation,
// the independently pinned provider ID and the controller's confirmation.
// A disputed duration must not erase the binding required to record a stop.
const lookupBinding = `SELECT p.body, a.disputed OR a.retry_only OR a.removing OR a.stopped_at IS NOT NULL OR p.removed_at IS NOT NULL
 FROM openshell_test.placements p
 JOIN openshell_test.allocations a ON a.placement=p.id
 JOIN openshell_test.provider_identity i ON i.placement=p.id
 JOIN openshell_test.routes r ON r.worker=a.worker
 WHERE p.id=$1 AND a.worker=$2 AND r.realm=$3 AND a.creating
 AND a.started_at=(p.body->>'confirmedAt')::timestamptz
 AND (a.tenant,a.builder,a.epoch::text,i.workspace_id)=
     (p.body->>'tenantId',p.body->>'builderId',p.body->>'epoch',p.body->>'workspaceId')`

func (a *PlacementAuthority) binding(row pgx.Row, id string, epoch uint64) (pool.Placement, bool, error) {
	var p pool.Placement
	var closing bool
	err := row.Scan(&p, &closing)
	if errors.Is(err, pgx.ErrNoRows) {
		err = pool.ErrStale
	}
	if err != nil {
		return pool.Placement{}, false, err
	}
	if p.PlacementID != id || p.Epoch != epoch || p.WorkerID != a.workerID || p.Realm != a.realm ||
		p.TenantID == "" || p.BuilderID == "" || p.WorkspaceID == "" || p.AgentID == "" || p.WorkspaceName != pool.WorkspaceName(p.AgentID) ||
		p.ReservedAt.IsZero() || p.ConfirmedAt.Before(p.ReservedAt) || !p.ConfirmedAt.Before(p.ExpiresAt) ||
		(p.Phase != "active" && p.Phase != "fenced" && p.Phase != "verified") {
		return pool.Placement{}, false, pool.ErrStale
	}
	return p, closing, nil
}

// Placement resolves a confirmation for openshellproducer.Owner. Owner
// atomically retains this snapshot with its boot ordinal and replays that
// copy thereafter. Historical attribution is never permission to start.
func (a *PlacementAuthority) Placement(ctx context.Context, id string, epoch uint64, sequence int64) (pool.Placement, error) {
	if !a.valid(id, epoch) || sequence <= 0 {
		return pool.Placement{}, pool.ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, queueTimeout)
	defer cancel()
	p, _, err := a.binding(a.service.db.QueryRow(ctx, lookupBinding, id, a.workerID, a.realm), id, epoch)
	return p, err
}

// Admit checks a live metered placement without renewing the lease or
// invoking the provider. Revalidate before each start and while active.
// The trusted backend must also verify its own inventory and identity.
func (a *PlacementAuthority) Admit(ctx context.Context, id string, epoch uint64) (pool.Placement, error) {
	if !a.valid(id, epoch) {
		return pool.Placement{}, pool.ErrInvalid
	}
	s := a.service
	if !s.foreground.TryRLock() {
		return pool.Placement{}, pool.ErrCapacity
	}
	defer s.foreground.RUnlock()
	if !s.meterAllocations || s.stopped {
		return pool.Placement{}, pool.ErrStale
	}
	ctx, cancel := context.WithTimeout(ctx, queueTimeout)
	defer cancel()
	var p pool.Placement
	var deadline time.Time
	err := s.lifecycleTx(ctx, func(tx *lifecycleTransaction) error {
		// Match the controller's control-before-placement lock order.
		var worker pool.Worker
		err := tx.QueryRow(ctx, `SELECT body->'workers'->$1::text FROM openshell_test.control WHERE singleton FOR UPDATE`, a.workerID).Scan(&worker)
		if err != nil {
			return err
		}
		if worker.WorkerID != a.workerID || worker.Realm != a.realm || worker.Retired || worker.Draining {
			return pool.ErrStale
		}
		// A locking join can retain pre-wait allocation data even after the
		// holder disputes it and clears a check. Lock the placement alone,
		// then read the binding and intents in one fresh READ COMMITTED snapshot.
		tag, err := tx.Exec(ctx, "SELECT id FROM openshell_test.placements WHERE id=$1 FOR SHARE", id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return pool.ErrStale
		}
		const admissionBinding = lookupBinding + `
 AND NOT EXISTS(SELECT FROM openshell_test.lease_intents WHERE placement=$1)
 AND NOT EXISTS(SELECT FROM openshell_test.check_intents WHERE placement=$1)
 AND NOT EXISTS(SELECT FROM openshell_test.provider_writes WHERE placement=$1)`
		var closing bool
		p, closing, err = a.binding(tx.QueryRow(ctx, admissionBinding, id, a.workerID, a.realm), id, epoch)
		if err != nil {
			return err
		}
		if closing || p.Phase != "active" || !p.FencedAt.IsZero() || p.Receipt != nil || p.RemovalGeneration != 0 || p.Region != worker.Region {
			return pool.ErrStale
		}

		var now, floor time.Time
		var pending bool
		owner := fleetDigest(pool.Command{TenantID: p.TenantID, BuilderID: p.BuilderID, AgentID: p.AgentID}, "")
		sampled := time.Now()
		err = tx.QueryRow(ctx, `SELECT clock_timestamp(), GREATEST(`+clockFloor+`,`+usageFloor+`),
   CASE WHEN $2::boolean THEN NOT EXISTS(
     SELECT FROM openshell_test.fleet_claims WHERE workspace=$1 AND owner=$3 AND token IS NULL)
   ELSE EXISTS(SELECT FROM openshell_test.fleet_claims WHERE workspace=$1) END
   FROM openshell_test.control WHERE singleton`, p.WorkspaceName, p.FleetBinding != "", owner).Scan(&now, &floor, &pending)
		if err != nil {
			return err
		}
		if pending || now.Before(floor) || now.Before(p.ConfirmedAt) || time.Since(now).Abs() > 2*time.Second {
			return pool.ErrStale
		}
		deadline = sampled.Add(p.ExpiresAt.Sub(now))
		if !now.Before(p.ExpiresAt) {
			return observeClock(ctx, tx, now, pool.ErrStale)
		}
		return observeClock(ctx, tx, now, nil)
	})
	if err != nil {
		return pool.Placement{}, err
	}
	if err = ctx.Err(); err != nil {
		return pool.Placement{}, err
	}
	// Include query and commit latency even if either wall clock steps back.
	local := time.Now()
	if !local.Before(deadline) || local.UnixMilli() >= p.ExpiresAt.UnixMilli() || local.UnixMilli() < p.ConfirmedAt.UnixMilli() {
		return pool.Placement{}, pool.ErrStale
	}
	return p, nil
}

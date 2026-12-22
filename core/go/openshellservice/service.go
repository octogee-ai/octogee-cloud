// Package openshellservice is a TEST-only controller for empty Shared workspaces.
// It has no execution, credential issuance, pricing or settlement endpoint.
package openshellservice

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	worker "github.com/octogee-ai/octogee-cloud/core/go/openshellworker"
)

type backend interface {
	Check(context.Context, worker.Target) error
	Ensure(context.Context, worker.Target) (string, error)
	Remove(context.Context, worker.Target) error
}
type route struct {
	realm  string
	client backend
}
type Service struct {
	db       *pgxpool.Pool
	routes   map[string]route
	provider chan struct{}
}

const schema = `
CREATE SCHEMA IF NOT EXISTS openshell_test;
CREATE TABLE IF NOT EXISTS openshell_test.routes (
 worker text PRIMARY KEY, realm text UNIQUE NOT NULL, endpoint text UNIQUE NOT NULL,
 marker text NOT NULL, marker_id text NOT NULL
);
CREATE TABLE IF NOT EXISTS openshell_test.control (
 singleton boolean PRIMARY KEY CHECK(singleton), body jsonb NOT NULL
);
INSERT INTO openshell_test.control VALUES(true,'{}') ON CONFLICT DO NOTHING;
CREATE TABLE IF NOT EXISTS openshell_test.placements (
 id text PRIMARY KEY, body jsonb NOT NULL, removed_at timestamptz,
 retry_after timestamptz NOT NULL DEFAULT '-infinity'
);
CREATE INDEX IF NOT EXISTS os_workspace ON openshell_test.placements
 ((body->>'workspaceName'), ((body->>'epoch')::numeric) DESC);
CREATE INDEX IF NOT EXISTS os_pending ON openshell_test.placements(retry_after,id)
 WHERE body->>'phase' IN ('reserved','fenced') AND removed_at IS NULL;
CREATE INDEX IF NOT EXISTS os_leased ON openshell_test.placements ((body->>'phase'))
 WHERE body->>'phase' IN ('reserved','active');
`

func New(ctx context.Context, db *pgxpool.Pool, routes map[string]worker.Config) (*Service, error) {
	s := &Service{db: db, routes: make(map[string]route), provider: make(chan struct{}, 2)}
	realms, endpoints := map[string]bool{}, map[string]bool{}
	for id, c := range routes {
		if !pool.ValidWorkerID(id) || realms[c.Realm] || endpoints[c.Endpoint] {
			return nil, pool.ErrInvalid
		}
		client, err := worker.New(c)
		if err != nil {
			return nil, err
		}
		s.routes[id] = route{c.Realm, client}
		realms[c.Realm] = true
		endpoints[c.Endpoint] = true
	}
	err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(1627,1)"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, schema+usageSchema+`
 CREATE INDEX IF NOT EXISTS os_usage_placement_time ON openshell_test.usage_events
 ((body->>'placementId'), ((body->>'unixMs')::bigint));`); err != nil {
			return err
		}
		// Bind every realm to the same authority and pinned inventory marker
		// across restarts. A replacement is a new worker, never a route rewrite.
		for id, c := range routes {
			tag, err := tx.Exec(ctx, `INSERT INTO openshell_test.routes AS r VALUES($1,$2,$3,$4,$5)
 ON CONFLICT(worker) DO UPDATE SET worker=excluded.worker WHERE
 (r.realm,r.endpoint,r.marker,r.marker_id)=(excluded.realm,excluded.endpoint,excluded.marker,excluded.marker_id)`,
				id, c.Realm, c.Endpoint, c.SentinelName, c.SentinelID)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return pool.ErrConflict
			}
		}
		var state pool.State
		if err := tx.QueryRow(ctx, "SELECT body FROM openshell_test.control WHERE singleton FOR UPDATE").Scan(&state); err != nil {
			return err
		}
		for id, w := range state.Workers {
			if !w.Retired && s.routes[id].realm != w.Realm {
				return pool.ErrStale
			}
		}
		return nil
	})
	return s, err
}

func (s *Service) Command(ctx context.Context, c pool.Command) (pool.Result, error) {
	switch c.Op {
	case "register":
		r, ok := s.routes[c.WorkerID]
		if !ok || r.realm != c.Realm || c.Resources.Slots > 98 {
			return pool.Result{}, pool.ErrInvalid
		}
	case "renew":
		return s.reconcile(ctx, c.PlacementID, &c)
	case "configure", "drain", "retire", "release", "sweep", "reserve":
	default:
		return pool.Result{}, pool.ErrInvalid
	}
	return s.apply(ctx, c)
}

func (s *Service) Verify(ctx context.Context, r pool.Receipt) (pool.Result, error) {
	return s.apply(ctx, pool.Command{Op: "verify", PlacementID: r.PlacementID, Epoch: r.Epoch, WorkerID: r.WorkerID, Realm: r.Realm, Receipt: &r})
}

func (s *Service) apply(ctx context.Context, c pool.Command) (result pool.Result, err error) {
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var e error
		result, e = transition(ctx, tx, c)
		if e == nil && c.Op == "reserve" && result.Placement != nil &&
			s.routes[result.Placement.WorkerID].realm != result.Placement.Realm {
			return pool.ErrStale
		}
		return e
	})
	if err != nil {
		return pool.Result{}, err
	}
	return result, nil
}

// Serialize the small worker/tenant counters. Load only the placements
// affected by this command, keeping receipt history out of the hot row.
func transition(ctx context.Context, tx pgx.Tx, c pool.Command) (pool.Result, error) {
	var state pool.State
	var now time.Time
	var empty pool.Result
	if err := tx.QueryRow(ctx, "SELECT body FROM openshell_test.control WHERE singleton FOR UPDATE").Scan(&state); err != nil {
		return empty, err
	}
	// A collector or inventory check can hold a row lock. Sample the
	// renewal time only after obtaining the placement lock so no wait
	// during the final write can silently bridge an expired lease.
	if c.Op == "renew" {
		if _, err := tx.Exec(ctx, "SELECT id FROM openshell_test.placements WHERE id=$1 FOR UPDATE", c.PlacementID); err != nil {
			return empty, err
		}
	}
	if err := tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
		return empty, err
	}
	state.Placements = map[string]pool.Placement{}
	state.Latest = map[string]string{}
	state.Leased = map[string]bool{}
	query := "SELECT body FROM openshell_test.placements WHERE id=$1"
	args := []any{c.PlacementID}
	switch c.Op {
	case "reserve":
		name := pool.WorkspaceName(c.AgentID)
		query += ` OR id=(SELECT id FROM openshell_test.placements WHERE body->>'workspaceName'=$2 ORDER BY (body->>'epoch')::numeric DESC LIMIT 1)`
		args = append(args, name)
	case "drain", "sweep":
		query = `SELECT body FROM openshell_test.placements WHERE body->>'phase' IN ('reserved','active')`
		args = nil
		if c.Op == "drain" {
			query += " AND body->>'workerId'=$1"
			args = []any{c.WorkerID}
		} else {
			query += " AND (body->>'expiresAt')::timestamptz <= $1"
			args = []any{now}
		}
	case "verify":
		var removed *time.Time
		err := tx.QueryRow(ctx, "SELECT removed_at FROM openshell_test.placements WHERE id=$1 FOR UPDATE", c.PlacementID).Scan(&removed)
		if errors.Is(err, pgx.ErrNoRows) {
			return empty, pool.ErrStale
		}
		if err != nil {
			return empty, err
		}
		if removed == nil || c.Receipt.VerifiedAt.Before(*removed) {
			return empty, pool.ErrConflict
		}
		// Collection takes a shared row lock. Inspect committed events
		// after acquiring the exclusive lock to preserve replay validity.
		var later bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM openshell_test.usage_events
        WHERE body->>'placementId'=$1 AND (body->>'unixMs')::bigint>$2)`, c.PlacementID, c.Receipt.VerifiedAt.UnixMilli()).Scan(&later); err != nil {
			return empty, err
		}
		if later {
			return empty, pool.ErrConflict
		}
	}
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return empty, err
	}
	defer rows.Close()
	for rows.Next() {
		var p pool.Placement
		if err := rows.Scan(&p); err != nil {
			return empty, err
		}
		if last := state.Latest[p.WorkspaceName]; last == "" || state.Placements[last].Epoch < p.Epoch {
			state.Latest[p.WorkspaceName] = p.PlacementID
		}
		state.Placements[p.PlacementID] = p
		if p.Phase == "active" || p.Phase == "reserved" {
			state.Leased[p.PlacementID] = true
		}
	}
	if err := rows.Err(); err != nil {
		return empty, err
	}
	before := state.Revision
	r, err := state.Apply(c, now)
	if err != nil || before == state.Revision {
		return r, err
	}
	batch := new(pgx.Batch)
	// Match the collector's placement row lock order during a multi-row drain.
	for _, id := range slices.Sorted(maps.Keys(state.Placements)) {
		p := state.Placements[id]
		if r.Placement != nil && id != r.Placement.PlacementID {
			continue
		}
		batch.Queue(`INSERT INTO openshell_test.placements(id,body) VALUES($1,$2)
 ON CONFLICT(id) DO UPDATE SET body=excluded.body,retry_after='-infinity'`, id, p)
	}
	state.Placements = nil
	state.Latest = nil
	state.Leased = nil
	batch.Queue("UPDATE openshell_test.control SET body=$1 WHERE singleton", state)
	return r, tx.SendBatch(ctx, batch).Close()
}

// Status distinguishes provider removal from independent verification.
type Status struct {
	Placement pool.Placement `json:"placement"`
	RemovedAt *time.Time     `json:"removedAt,omitempty"`
}

func (s *Service) Inspect(ctx context.Context, id string) (Status, error) {
	var st Status
	err := s.db.QueryRow(ctx, "SELECT body,removed_at FROM openshell_test.placements WHERE id=$1", id).Scan(&st.Placement, &st.RemovedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		err = pool.ErrStale
	}
	return st, err
}

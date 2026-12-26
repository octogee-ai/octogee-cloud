// Package openshellservice is a TEST-only controller for empty Shared workspaces.
// It has no execution, credential issuance, pricing or settlement endpoint.
package openshellservice

import (
	"context"
	"errors"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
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
	meterAllocations bool
	foreground       sync.RWMutex
	stopped          bool
	releases         sync.Map // token -> completedWrite, only after provider return or failed admission
	db               *pgxpool.Pool
	routes           map[string]route
	provider         chan struct{}
	renewal          map[string]chan struct{}
}

const controlSchema = `
CREATE SCHEMA IF NOT EXISTS openshell_test;
CREATE TABLE IF NOT EXISTS openshell_test.routes (
 worker text PRIMARY KEY, realm text UNIQUE NOT NULL, endpoint text UNIQUE NOT NULL,
 marker text NOT NULL, marker_id text NOT NULL
);
-- Bind absolute DNS names exactly, but do not count a possible alias
-- as a separate worker, even when its former owner has been retired.
CREATE UNIQUE INDEX IF NOT EXISTS os_route_authority ON openshell_test.routes (replace(endpoint,'.:',':'));
CREATE TABLE IF NOT EXISTS openshell_test.control (
 singleton boolean PRIMARY KEY CHECK(singleton), body jsonb NOT NULL
);
INSERT INTO openshell_test.control VALUES(true,'{}') ON CONFLICT DO NOTHING;
`

const placementSchema = `
CREATE TABLE IF NOT EXISTS openshell_test.fleet_claims (
 workspace text PRIMARY KEY, owner text NOT NULL, token text, scope uuid NOT NULL DEFAULT gen_random_uuid()
);
CREATE TABLE IF NOT EXISTS openshell_test.placements (
 id text PRIMARY KEY, body jsonb NOT NULL, removed_at timestamptz,
 retry_after timestamptz NOT NULL DEFAULT '-infinity'
);
-- A deferred expiry rejection can lose its COMMIT response. Keep the
-- prior lease closed to retries until success, fencing or expiration.
CREATE TABLE IF NOT EXISTS openshell_test.lease_intents (
 placement text PRIMARY KEY REFERENCES openshell_test.placements(id), token uuid NOT NULL,
 blocked boolean NOT NULL DEFAULT true
);
-- Renewals retry until the observer records its outcome. A lost
-- transaction must not reopen a potentially expired lease.
CREATE TABLE IF NOT EXISTS openshell_test.check_intents (
 placement text PRIMARY KEY REFERENCES openshell_test.placements(id), token uuid NOT NULL,
 blocked boolean NOT NULL DEFAULT true
);
-- Existing intents from an interrupted older deployment are ambiguous.
DO $migration$
BEGIN
 IF NOT EXISTS (SELECT FROM pg_attribute WHERE attrelid='openshell_test.lease_intents'::regclass AND attname='blocked' AND NOT attisdropped) THEN
  ALTER TABLE openshell_test.lease_intents ADD COLUMN blocked boolean NOT NULL DEFAULT true;
 END IF;
 IF NOT EXISTS (SELECT FROM pg_attribute WHERE attrelid='openshell_test.check_intents'::regclass AND attname='blocked' AND NOT attisdropped) THEN
  ALTER TABLE openshell_test.check_intents ADD COLUMN blocked boolean NOT NULL DEFAULT true;
 END IF;
END $migration$;
-- A transaction-scoped lock disappears on database disconnect, even
-- while a provider is still running. Commit this guard independently.
CREATE TABLE IF NOT EXISTS openshell_test.provider_writes (
 placement text PRIMARY KEY, realm text NOT NULL, creating boolean NOT NULL,
 token uuid NOT NULL DEFAULT gen_random_uuid(), started_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE TABLE IF NOT EXISTS openshell_test.provider_identity (
 placement text PRIMARY KEY REFERENCES openshell_test.placements(id), workspace_id text NOT NULL
);
-- Client cancellation cannot retract a COMMIT already sent. Recheck
-- the previous lease when the server processes a confirmation or renewal.
CREATE OR REPLACE FUNCTION openshell_test.check_prior_lease() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog AS $$
BEGIN
 IF clock_timestamp() >= (OLD.body->>'expiresAt')::timestamptz THEN
  RAISE EXCEPTION 'OpenShell lease expired at commit' USING ERRCODE='OS001', DETAIL=OLD.body->>'expiresAt';
 END IF;
 RETURN NULL;
END $$;
DO $constraint$
BEGIN
 IF NOT EXISTS (SELECT FROM pg_trigger WHERE tgrelid='openshell_test.placements'::regclass AND tgname='os_lease_commit') THEN
 CREATE CONSTRAINT TRIGGER os_lease_commit AFTER UPDATE ON openshell_test.placements
 DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
 WHEN (NEW.body->>'phase'='active' AND (OLD.body->>'phase'='reserved' OR
  (OLD.body->>'phase'='active' AND (NEW.body->>'expiresAt')::timestamptz>(OLD.body->>'expiresAt')::timestamptz)))
 EXECUTE FUNCTION openshell_test.check_prior_lease();
 END IF;
END $constraint$;
CREATE INDEX IF NOT EXISTS os_workspace ON openshell_test.placements
 ((body->>'workspaceName'), ((body->>'epoch')::numeric) DESC);
CREATE INDEX IF NOT EXISTS os_pending ON openshell_test.placements(retry_after,id)
 WHERE body->>'phase' IN ('reserved','fenced') AND removed_at IS NULL;
-- A new name ensures that existing two-phase indexes cannot suppress
-- the upgrade. Keeping the old index avoids exclusive DDL on live rows.
CREATE INDEX IF NOT EXISTS os_leased_with_holds ON openshell_test.placements ((body->>'phase'))
 WHERE body->>'phase' IN ('held','reserved','active');
-- Match fenced removal's placement-before-guard write order.
-- Keep this SHARE lock before allocationSchema. Even when the index
-- exists it lets in-flight guard inserts finish their allocation trigger
-- before startup locks allocations (TestStartupDuringAllocationGuard).
CREATE UNIQUE INDEX IF NOT EXISTS os_one_create ON openshell_test.provider_writes(realm) WHERE creating;
`

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Use one authority for the CLI, capacity and persistent route ownership.
// DNS aliases still require operator validation when provisioning a realm.
func canonicalEndpoint(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || raw != "https://"+u.Host || strings.ContainsAny(u.Host, "\\%") {
		return "", pool.ErrInvalid
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil {
		return "", pool.ErrInvalid
	}
	number, err := strconv.ParseUint(port, 10, 16)
	if err != nil || number == 0 {
		return "", pool.ErrInvalid
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		host = addr.Unmap().String()
	} else {
		host = strings.ToLower(host)
		labelsHost := strings.TrimSuffix(host, ".")
		if len(labelsHost) > 253 || strings.Contains(u.Host, "[") {
			return "", pool.ErrInvalid
		}
		labels := strings.Split(labelsHost, ".")
		for _, label := range labels {
			if !dnsLabel.MatchString(label) {
				return "", pool.ErrInvalid
			}
		}
		// Avoid short or non-decimal IPv4 forms interpreted differently by URL clients.
		last := labels[len(labels)-1]
		if _, err := strconv.ParseUint(last, 0, 64); err == nil || strings.Trim(last, "0123456789") == "" {
			return "", pool.ErrInvalid
		}
	}
	return "https://" + net.JoinHostPort(host, strconv.FormatUint(number, 10)), nil
}

// Older installations stored raw URLs. Normalize retired authorities too.
// A unique constraint collision aborts startup and rolls back all changes.
func normalizeExistingRoutes(ctx context.Context, tx pgx.Tx) error {
	rows, err := tx.Query(ctx, "SELECT worker, endpoint FROM openshell_test.routes")
	if err != nil {
		return err
	}
	defer rows.Close()
	var updates pgx.Batch
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return err
		}
		endpoint, err := canonicalEndpoint(raw)
		if err != nil {
			return err
		}
		if endpoint != raw {
			updates.Queue("UPDATE openshell_test.routes SET endpoint=$1 WHERE worker=$2", endpoint, id)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if updates.Len() == 0 {
		return nil
	}
	return tx.SendBatch(ctx, &updates).Close()
}

func New(ctx context.Context, db *pgxpool.Pool, routes map[string]worker.Config) (*Service, error) {
	return NewWithAllocationMeter(ctx, db, routes, false)
}

// NewWithAllocationMeter chooses the allocation observer on new reservations.
// Disabling the option leaves prior observations and open intervals intact.
func NewWithAllocationMeter(ctx context.Context, db *pgxpool.Pool, routes map[string]worker.Config, enabled bool) (*Service, error) {
	s := &Service{db: db, meterAllocations: enabled, routes: make(map[string]route), provider: make(chan struct{}, 2), renewal: make(map[string]chan struct{})}
	// A long-running reconciliation holds one connection. Keep room
	// for one renewal per realm and at least one control operation even with
	// both regular provider slots occupied.
	if db == nil || int(db.Config().MaxConns) < cap(s.provider)+len(routes)+1 {
		return nil, pool.ErrInvalid
	}
	routes = maps.Clone(routes)
	realms, endpoints := map[string]bool{}, map[string]bool{}
	for id, c := range routes {
		endpoint, err := canonicalEndpoint(c.Endpoint)
		if err != nil {
			return nil, err
		}
		// The client uses exactly the authority pinned across replicas.
		c.Endpoint = endpoint
		routes[id] = c
		ownerKey := strings.Replace(endpoint, ".:", ":", 1)
		if !pool.ValidWorkerID(id) || realms[c.Realm] || endpoints[ownerKey] {
			return nil, pool.ErrInvalid
		}
		client, err := worker.New(c)
		if err != nil {
			return nil, err
		}
		s.routes[id] = route{c.Realm, client}
		s.renewal[id] = make(chan struct{}, 1)
		realms[c.Realm] = true
		endpoints[ownerKey] = true
	}
	err := pgx.BeginTxFunc(ctx, db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(1627,1)"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, controlSchema); err != nil {
			return err
		}
		// Follow transition's lock order. Even CREATE INDEX IF NOT EXISTS
		// takes a SHARE lock that can block a placement write.
		var state pool.State
		if err := tx.QueryRow(ctx, "SELECT body FROM openshell_test.control WHERE singleton FOR UPDATE").Scan(&state); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, placementSchema+usageSchema+allocationSchema+`
 CREATE INDEX IF NOT EXISTS os_usage_placement_time ON openshell_test.usage_events
 ((body->>'placementId'), ((body->>'unixMs')::bigint));`); err != nil {
			return err
		}
		if err := normalizeExistingRoutes(ctx, tx); err != nil {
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
	case "claim":
		return s.fleetClaim(ctx, c)
	case "register":
		r, ok := s.routes[c.WorkerID]
		if !ok || r.realm != c.Realm || c.Resources.Slots > 98 {
			return pool.Result{}, pool.ErrInvalid
		}
	case "renew":
		return s.reconcile(ctx, c.PlacementID, &c)
	case "configure", "drain", "retire", "release", "sweep", "reserve", "admit":
	default:
		return pool.Result{}, pool.ErrInvalid
	}
	return s.apply(ctx, c)
}

func (s *Service) Verify(ctx context.Context, r pool.Receipt) (pool.Result, error) {
	return s.apply(ctx, pool.Command{Op: "verify", PlacementID: r.PlacementID, Epoch: r.Epoch, WorkerID: r.WorkerID, Realm: r.Realm, Receipt: &r})
}

// A rejected command may need to commit a clock observation. Only this
// explicit result commits on rejection, never a failed write or a partially
// completed transition.
type clockRejection struct{ error }

type lifecycleTransaction struct {
	pgx.Tx
	commitCtx       context.Context
	uncertainCommit bool
}

func (s *Service) lifecycleTx(ctx context.Context, fn func(*lifecycleTransaction) error) error {
	raw, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer func() {
		rollback, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		_ = raw.Rollback(rollback)
	}()
	tx := &lifecycleTransaction{Tx: raw, commitCtx: ctx}
	err = fn(tx)
	var rejection error
	if observed, ok := err.(clockRejection); ok {
		rejection = observed.error
	} else if err != nil {
		return err
	}
	if err := tx.commitCtx.Err(); err != nil {
		return err
	}
	if err := raw.Commit(tx.commitCtx); err != nil {
		var dbErr *pgconn.PgError
		// Only a definitive server rollback allows retry. Connection
		// failures, statement_completion_unknown and deferred expiry
		// must keep the old lease closed, even on clock rollback.
		tx.uncertainCommit = !errors.Is(err, pgx.ErrTxCommitRollback)
		if errors.As(err, &dbErr) && dbErr.Severity == "ERROR" &&
			(strings.HasPrefix(dbErr.Code, "23") || dbErr.Code == "40001" || dbErr.Code == "40P01" || dbErr.Code == "P0001") {
			tx.uncertainCommit = false
		}
		if errors.As(err, &dbErr) && dbErr.Code == "OS001" {
			// The deferred rejection rolled back the observation too.
			expiry, parseErr := time.Parse(time.RFC3339Nano, dbErr.Detail)
			if parseErr != nil {
				return err
			}
			record, cancel := context.WithTimeout(context.WithoutCancel(ctx), queueTimeout)
			defer cancel()
			if e := observeClock(record, s.db, expiry, nil); e != nil {
				return e
			}
			return pool.ErrStale
		}
		return err
	}
	return rejection
}

const clockFloor = `GREATEST((body->>'updatedAt')::timestamptz, (body->>'observedAt')::timestamptz, '-infinity'::timestamptz)`

func observeClock(ctx context.Context, tx interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, now time.Time, rejection error) error {
	// Keep the maximum across concurrent observations, without taking
	// the control lock across a provider call or using another connection.
	_, err := tx.Exec(ctx, `UPDATE openshell_test.control
 SET body=jsonb_set(body,'{observedAt}',to_jsonb($1::timestamptz))
 WHERE singleton AND `+clockFloor+` < $1`, now)
	if err != nil || rejection == nil {
		return err
	}
	return clockRejection{rejection}
}

func (s *Service) apply(ctx context.Context, c pool.Command) (result pool.Result, err error) {
	err = s.lifecycleTx(ctx, func(tx *lifecycleTransaction) error {
		var e error
		result, e = s.transition(ctx, tx, c)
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
func (s *Service) transition(ctx context.Context, tx pgx.Tx, c pool.Command) (pool.Result, error) {
	return s.transitionAt(ctx, tx, c, nil)
}

func (s *Service) transitionAt(ctx context.Context, tx pgx.Tx, c pool.Command, observe func(time.Time)) (pool.Result, error) {
	var state pool.State
	var now time.Time
	var empty pool.Result
	if err := tx.QueryRow(ctx, "SELECT body FROM openshell_test.control WHERE singleton FOR UPDATE").Scan(&state); err != nil {
		return empty, err
	}
	// Claim rotation and every fleet mutation take this control lock.
	// Reject superseded decisions even when demand changed temporarily
	// without changing the assignment, workspace or lease expiry.
	if c.Op == "reserve" || c.FleetClaim != "" || c.FleetBinding != "" {
		if err := consumeFleetClaim(ctx, tx, c); err != nil {
			return empty, err
		}
	}
	state.Placements = map[string]pool.Placement{}
	state.Latest = map[string]string{}
	state.Leased = map[string]bool{}
	query := "SELECT body FROM openshell_test.placements WHERE id=$1"
	args := []any{c.PlacementID}
	switch c.Op {
	case "renew", "confirm", "release", "admit":
		query += " FOR UPDATE"
	case "reserve":
		name := pool.WorkspaceName(c.AgentID)
		query += ` OR id=(SELECT id FROM openshell_test.placements WHERE body->>'workspaceName'=$2 ORDER BY (body->>'epoch')::numeric DESC LIMIT 1)`
		args = append(args, name)
	case "drain", "sweep":
		query = `SELECT body FROM openshell_test.placements WHERE body->>'phase' IN ('held','reserved','active')`
		args = nil
		if c.Op == "drain" {
			query += " AND body->>'workerId'=$1"
			args = []any{c.WorkerID}
		} else {
			query += " AND (body->>'expiresAt')::timestamptz <= statement_timestamp()"
		}
		query += ` ORDER BY id COLLATE "C" FOR UPDATE`
	case "verify":
		var removed *time.Time
		var verified bool
		err := tx.QueryRow(ctx, "SELECT removed_at,body->>'phase'='verified' FROM openshell_test.placements WHERE id=$1 FOR UPDATE", c.PlacementID).Scan(&removed, &verified)
		if errors.Is(err, pgx.ErrNoRows) {
			return empty, pool.ErrStale
		}
		if err != nil {
			return empty, err
		}
		if removed == nil || c.Receipt.VerifiedAt.Before(*removed) {
			return empty, pool.ErrConflict
		}
		// A committed receipt is immutable. The state machine below requires
		// an exact replay. Quarantined later facts cannot revoke it.
		if verified {
			break
		}
		// Collect holds a shared placement lock. Read committed gives this
		// statement a fresh snapshot after the exclusive lock wait. Include
		// disputed observations that lost a sequence collision.
		var later bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (
        SELECT 1 FROM openshell_test.usage_events
        WHERE body->>'placementId'=$1 AND (body->>'unixMs')::bigint>$2
    ) OR EXISTS (
        SELECT 1 FROM openshell_test.usage_disputes
        WHERE body->>'placementId'=$1 AND (body->>'unixMs')::bigint>$2
    ) OR EXISTS (
        SELECT 1 FROM openshell_test.usage_sources
        CROSS JOIN LATERAL jsonb_array_elements(conflict) fact
        WHERE conflict IS NOT NULL AND conflict @> jsonb_build_array(
            jsonb_build_object('placementId',$1::text))
        AND fact->>'placementId'=$1 AND (fact->>'unixMs')::bigint>$2
    )`, c.PlacementID, c.Receipt.VerifiedAt.UnixMilli()).Scan(&later); err != nil {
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
		if p.Phase == "active" || p.Phase == "reserved" || p.Phase == "held" {
			state.Leased[p.PlacementID] = true
		}
	}
	if err := rows.Err(); err != nil {
		return empty, err
	}
	// Match the collector's lock order before sampling the transition
	// time. A slow collector must never commit a start after a backdated
	// fence. Expirations during this sweep wait for the next sweep.
	// A committed start cannot be fenced retroactively, even if the
	// database clock regresses after collection. Read a fresh snapshot
	// after the placement lock wait, without locking collector rows.
	var usageAt *time.Time
	if err := tx.QueryRow(ctx, "SELECT clock_timestamp(), "+usageFloor).Scan(&now, &usageAt); err != nil {
		return empty, err
	}
	// Preserve an observed expiry even if the clock write or commit fails.
	if observe != nil {
		observe(now)
	}
	if usageAt != nil && now.Before(*usageAt) {
		return empty, pool.ErrStale
	}
	before, observed := state.Revision, state.ObservedAt
	r, err := state.Apply(c, now)
	if err != nil || before == state.Revision {
		if state.ObservedAt.After(observed) {
			err = observeClock(ctx, tx, state.ObservedAt, err)
		}
		return r, err
	}
	batch := new(pgx.Batch)
	// Match the collector's placement row lock order during a multi-row drain.
	for _, id := range slices.Sorted(maps.Keys(state.Placements)) {
		p := state.Placements[id]
		if r.Placement != nil && id != r.Placement.PlacementID {
			continue
		}
		if p.Phase == "fenced" {
			// No lease operation can commit once the fence wins.
			batch.Queue("DELETE FROM openshell_test.lease_intents WHERE placement=$1", id)
			batch.Queue("DELETE FROM openshell_test.check_intents WHERE placement=$1", id)
		}
		batch.Queue(`INSERT INTO openshell_test.placements(id,body) VALUES($1,$2)
 ON CONFLICT(id) DO UPDATE SET body=excluded.body,retry_after='-infinity'`, id, p)
	}
	if c.Op == "reserve" && s.meterAllocations {
		// Only a new placement reaches this branch. Retries never change
		// who owns the allocation stream, even after a configuration change.
		p := r.Placement
		batch.Queue(`INSERT INTO openshell_test.allocations(placement,tenant,builder,worker,epoch)
		VALUES($1,$2,$3,$4,$5)`, p.PlacementID, p.TenantID, p.BuilderID, p.WorkerID, p.Epoch)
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

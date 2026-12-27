package openshellservice

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

// ErrReportLimit bounds worker history plus relevant controller evidence.
var ErrReportLimit = errors.New("OpenShell report exceeds the replay limit")

// Separate rows keep collection off the admission lock. A transition
// reads the maximum after acquiring placement locks, never FOR UPDATE.
const usageFloor = `(SELECT max(observed_at) FROM openshell_test.usage_clock)`

const usageSchema = `
CREATE TABLE IF NOT EXISTS openshell_test.usage_sources (
    worker text NOT NULL, boot text NOT NULL, anchor bigint NOT NULL,
    recorded bigint NOT NULL DEFAULT 0, highest bigint NOT NULL DEFAULT 0,
    conflict jsonb, PRIMARY KEY(worker,boot)
);
CREATE INDEX IF NOT EXISTS os_usage_disputed ON openshell_test.usage_sources
    USING gin (conflict jsonb_path_ops) WHERE conflict IS NOT NULL;
CREATE TABLE IF NOT EXISTS openshell_test.usage_events (
    worker text NOT NULL, boot text NOT NULL, seq bigint NOT NULL CHECK(seq>0),
    tenant text NOT NULL, builder text NOT NULL, elapsed bigint NOT NULL,
    body jsonb NOT NULL, received_at timestamptz NOT NULL DEFAULT statement_timestamp(),
    PRIMARY KEY(worker,boot,seq), FOREIGN KEY(worker,boot)
        REFERENCES openshell_test.usage_sources(worker,boot)
);

-- Absence preserves the original eligibility of pre-upgrade starts.
CREATE TABLE IF NOT EXISTS openshell_test.usage_late_starts (
    worker text NOT NULL, boot text NOT NULL, seq bigint NOT NULL,
    PRIMARY KEY(worker,boot,seq), FOREIGN KEY(worker,boot,seq)
        REFERENCES openshell_test.usage_events(worker,boot,seq)
);
-- Keep the primary key and clock for continuity, never project these facts.
CREATE TABLE IF NOT EXISTS openshell_test.usage_post_receipt (
    worker text NOT NULL, boot text NOT NULL, seq bigint NOT NULL,
    PRIMARY KEY(worker,boot,seq), FOREIGN KEY(worker,boot,seq)
        REFERENCES openshell_test.usage_events(worker,boot,seq)
);
-- Colliding payloads need individual decisions, including the boot's
-- initial dispute and subsequent deliveries after quarantine.
CREATE TABLE IF NOT EXISTS openshell_test.usage_post_receipt_facts (
    worker text NOT NULL, boot text NOT NULL, digest bytea NOT NULL,
    PRIMARY KEY(worker,boot,digest), FOREIGN KEY(worker,boot)
        REFERENCES openshell_test.usage_sources(worker,boot)
);
CREATE TABLE IF NOT EXISTS openshell_test.usage_disputes (
    worker text NOT NULL, boot text NOT NULL, digest bytea NOT NULL,
    body jsonb NOT NULL, received_at timestamptz NOT NULL DEFAULT statement_timestamp(),
    PRIMARY KEY(worker,boot,digest), FOREIGN KEY(worker,boot)
        REFERENCES openshell_test.usage_sources(worker,boot)
);
-- Migrate once under the schema lock. Excluded rows stay available for
-- idempotency and clock checks without occupying either owner index.
DO $scope$
BEGIN
 IF NOT EXISTS (SELECT FROM pg_attribute WHERE attrelid='openshell_test.usage_events'::regclass AND attname='excluded' AND NOT attisdropped) THEN
    ALTER TABLE openshell_test.usage_events ADD COLUMN excluded boolean NOT NULL DEFAULT false;
    ALTER TABLE openshell_test.usage_disputes ADD COLUMN excluded boolean NOT NULL DEFAULT false;
    UPDATE openshell_test.usage_events u SET excluded=true FROM openshell_test.usage_post_receipt r
       WHERE (u.worker,u.boot,u.seq)=(r.worker,r.boot,r.seq);
    UPDATE openshell_test.usage_disputes d SET excluded=true FROM openshell_test.usage_post_receipt_facts r
       WHERE (d.worker,d.boot,d.digest)=(r.worker,r.boot,r.digest);
    DROP INDEX IF EXISTS openshell_test.os_usage_scope;
    DROP INDEX IF EXISTS openshell_test.os_dispute_scope;
 END IF;
END $scope$;
CREATE INDEX IF NOT EXISTS os_usage_visible ON openshell_test.usage_events(tenant,builder) WHERE NOT excluded;
CREATE INDEX IF NOT EXISTS os_dispute_visible ON openshell_test.usage_disputes
    ((body->>'tenantId'),(body->>'builderId')) WHERE NOT excluded;
CREATE INDEX IF NOT EXISTS os_dispute_placement_time ON openshell_test.usage_disputes
    ((body->>'placementId'),((body->>'unixMs')::bigint));
-- Project the initial conflict through the same partial index as later
-- disputes. Keep the source array for quarantine and exact older retries.
CREATE OR REPLACE FUNCTION openshell_test.index_disputes(w text,b text,batch jsonb) RETURNS void
LANGUAGE sql SET search_path=pg_catalog AS $$
 INSERT INTO openshell_test.usage_disputes(worker,boot,digest,body,excluded)
 SELECT w,b,digest,fact,EXISTS (
     SELECT FROM openshell_test.usage_post_receipt_facts m
     WHERE (m.worker,m.boot,m.digest)=(w,b,f.digest)
 ) FROM (
     SELECT DISTINCT fact,sha256(convert_to(fact::text,'UTF8')) AS digest
     FROM jsonb_array_elements(batch) fact
 ) f WHERE fact IS DISTINCT FROM (
     SELECT body FROM openshell_test.usage_events
     WHERE worker=w AND boot=b AND seq=(fact->>'sequence')::bigint
 ) ON CONFLICT DO NOTHING
$$;
CREATE OR REPLACE FUNCTION openshell_test.index_conflict() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
 PERFORM openshell_test.index_disputes(NEW.worker,NEW.boot,NEW.conflict);
 RETURN NULL;
END $$;
DO $initial$
BEGIN
 IF NOT EXISTS (SELECT FROM pg_trigger WHERE tgrelid='openshell_test.usage_sources'::regclass AND tgname='index_conflict') THEN
    CREATE TRIGGER index_conflict AFTER INSERT OR UPDATE OF conflict ON openshell_test.usage_sources
    FOR EACH ROW WHEN (NEW.conflict IS NOT NULL) EXECUTE FUNCTION openshell_test.index_conflict();
    PERFORM openshell_test.index_disputes(worker,boot,conflict)
    FROM openshell_test.usage_sources WHERE conflict IS NOT NULL;
 END IF;
END $initial$;
-- Seed once under New's schema lock, including prior disputed batches.
DO $clock$
BEGIN
 IF to_regclass('openshell_test.usage_clock') IS NULL THEN
    CREATE TABLE openshell_test.usage_clock (
        worker text PRIMARY KEY, observed_at timestamptz NOT NULL
    );
    INSERT INTO openshell_test.usage_clock
    SELECT worker, timestamptz 'epoch' + max((body->>'unixMs')::bigint)*interval '1 millisecond'
    FROM (
        SELECT worker, body FROM openshell_test.usage_events
        UNION ALL SELECT worker, body FROM openshell_test.usage_disputes
        UNION ALL SELECT worker, fact FROM openshell_test.usage_sources
            CROSS JOIN LATERAL jsonb_array_elements(conflict) fact
    ) history GROUP BY worker;
    CREATE INDEX os_usage_clock ON openshell_test.usage_clock(observed_at);
 END IF;
END $clock$;
-- Older collectors may still finish a write during a rollout. A statement
-- trigger also advances the clock for their batches, including disputes.
CREATE OR REPLACE FUNCTION openshell_test.sync_usage_clock() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
 INSERT INTO openshell_test.usage_clock AS c(worker,observed_at)
 SELECT worker,timestamptz 'epoch'+max((body->>'unixMs')::bigint)*interval '1 millisecond'
 FROM new_facts GROUP BY worker ORDER BY worker
 ON CONFLICT(worker) DO UPDATE SET observed_at=excluded.observed_at
 WHERE c.observed_at<excluded.observed_at;
 RETURN NULL;
END $$;
CREATE OR REPLACE TRIGGER sync_usage_clock AFTER INSERT ON openshell_test.usage_events
 REFERENCING NEW TABLE AS new_facts FOR EACH STATEMENT EXECUTE FUNCTION openshell_test.sync_usage_clock();
CREATE OR REPLACE TRIGGER sync_usage_clock AFTER INSERT ON openshell_test.usage_disputes
 REFERENCING NEW TABLE AS new_facts FOR EACH STATEMENT EXECUTE FUNCTION openshell_test.sync_usage_clock();
CREATE OR REPLACE FUNCTION openshell_test.sync_conflict_clock() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
 INSERT INTO openshell_test.usage_clock AS c(worker,observed_at)
 SELECT NEW.worker,timestamptz 'epoch'+max((fact->>'unixMs')::bigint)*interval '1 millisecond'
 FROM jsonb_array_elements(NEW.conflict) fact HAVING count(*)>0
 ON CONFLICT(worker) DO UPDATE SET observed_at=excluded.observed_at
 WHERE c.observed_at<excluded.observed_at;
 RETURN NULL;
END $$;
CREATE OR REPLACE TRIGGER sync_conflict_clock AFTER INSERT OR UPDATE OF conflict ON openshell_test.usage_sources
 FOR EACH ROW WHEN (NEW.conflict IS NOT NULL) EXECUTE FUNCTION openshell_test.sync_conflict_clock();
`

// Keep admission, writes and commit on the caller's budget. Rollback
// alone gets its own bounded context so cancellation between statements
// does not cause pgx to discard an otherwise reusable connection.
func (s *Service) collectTx(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer rollbackUsage(ctx, tx)
	if err := fn(tx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func rollbackUsage(ctx context.Context, tx pgx.Tx) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	_ = tx.Rollback(cleanup)
}

// Collect appends authenticated TEST facts for one boot, numbered from one.
// The caller derives workerID from the verified client identity. A missing
// sequence holds the boot pending until late delivery. A contradictory
// sequence or clock commits a quarantine record before returning ErrConflict.
// Starts at or beyond the lease boundary remain sequenced but contribute
// no duration. They do not invalidate unrelated work in the same boot.
func (s *Service) Collect(ctx context.Context, workerID string, events []usage.Event) error {
	if len(events) == 0 || len(events) > 256 {
		return pool.ErrInvalid
	}
	first := events[0]
	placements := make([]string, 0, len(events))
	var high, latest int64
	for _, e := range events {
		if e.Environment != "test" || e.WorkerID != workerID || e.BootID != first.BootID ||
			usage.Validate(e) != nil || e.Sequence == math.MaxInt64 || e.MonotonicMS > e.UnixMS {
			return pool.ErrInvalid
		}
		placements = append(placements, e.PlacementID)
		high = max(high, e.Sequence)
		latest = max(latest, e.UnixMS)
	}
	batch, err := json.Marshal(events)
	if err != nil {
		return err
	}
	var conflict bool
	err = s.collectTx(ctx, func(tx pgx.Tx) error {
		markers, err := validateBindings(ctx, tx, placements, events)
		if err != nil {
			return err
		}
		// Legacy conflict triggers already hold the boot row before
		// updating the worker clock. All writers must follow that order.
		_, err = tx.Exec(ctx, `INSERT INTO openshell_test.usage_sources(worker,boot,anchor)
            VALUES($1,$2,$3) ON CONFLICT DO NOTHING`, workerID, first.BootID, first.UnixMS-first.MonotonicMS)
		if err != nil {
			return err
		}
		var anchor int64
		if err := tx.QueryRow(ctx, `SELECT anchor,conflict IS NOT NULL FROM openshell_test.usage_sources
            WHERE worker=$1 AND boot=$2 FOR UPDATE`, workerID, first.BootID).Scan(&anchor, &conflict); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO openshell_test.usage_clock AS c (worker, observed_at)
            VALUES ($1::text, $2::timestamptz)
            ON CONFLICT(worker) DO UPDATE SET observed_at=excluded.observed_at
            WHERE c.observed_at < excluded.observed_at`, workerID, time.UnixMilli(latest)); err != nil {
			return err
		}
		if len(markers.postReceipt) > 0 {
			if _, err = tx.Exec(ctx, `INSERT INTO openshell_test.usage_post_receipt_facts(worker,boot,digest)
            SELECT $1,$2,sha256(convert_to(fact::text,'UTF8'))
            FROM jsonb_array_elements($3::jsonb) fact ON CONFLICT DO NOTHING`, workerID, first.BootID, markers.postReceipt); err != nil {
				return err
			}
		}
		if conflict {
			// Keep the first dispute (including older installations) intact.
			// EXCEPT compares only two bounded batches. Exclude primary facts
			// by sequence and index later disputes by the full JSONB payload,
			// since several distinct observations may share one sequence.
			_, err = tx.Exec(ctx, `INSERT INTO openshell_test.usage_disputes(worker,boot,digest,body,excluded)
                SELECT $1,$2,sha256(convert_to(fact::text,'UTF8')),fact,
                    fact IN (SELECT jsonb_array_elements($4::jsonb)) FROM (
                    SELECT jsonb_array_elements($3::jsonb)
                    EXCEPT
                    SELECT jsonb_array_elements(conflict) FROM openshell_test.usage_sources
                    WHERE worker=$1 AND boot=$2
                ) additional(fact)
                WHERE fact IS DISTINCT FROM (
                    SELECT body FROM openshell_test.usage_events
                    WHERE worker=$1 AND boot=$2 AND seq=(fact->>'sequence')::bigint
                ) ON CONFLICT DO NOTHING`, workerID, first.BootID, batch, markers.postReceipt)
			// Commit the additional evidence before returning ErrConflict.
			return err
		}
		for _, e := range events {
			if e.UnixMS-e.MonotonicMS != anchor {
				conflict = true
			}
		}
		// Only newly recorded starts may acquire a quarantine marker. An
		// exact retry after a same-millisecond fence keeps its original status.
		var inserted int64
		err = tx.QueryRow(ctx, `WITH recorded AS (
            INSERT INTO openshell_test.usage_events(worker,boot,seq,tenant,builder,elapsed,body,excluded)
            SELECT $1,$2,(e->>'sequence')::bigint,e->>'tenantId',e->>'builderId',(e->>'monotonicMs')::bigint,e, e IN (SELECT jsonb_array_elements($5::jsonb))
            FROM jsonb_array_elements($3::jsonb) e ON CONFLICT DO NOTHING
            RETURNING worker,boot,seq,body
        ), held AS (
            INSERT INTO openshell_test.usage_late_starts(worker,boot,seq)
            SELECT worker,boot,seq FROM recorded WHERE body IN (SELECT jsonb_array_elements($4::jsonb))
        ), rejected AS (
            INSERT INTO openshell_test.usage_post_receipt(worker,boot,seq)
            SELECT worker,boot,seq FROM recorded WHERE body IN (SELECT jsonb_array_elements($5::jsonb))
        ) SELECT count(*) FROM recorded`, workerID, first.BootID, batch, markers.lateStarts, markers.postReceipt).Scan(&inserted)
		if err != nil {
			return err
		}
		if !conflict {
			// The boot lock makes all existing and newly inserted neighbors
			// visible here. Seek the nearest recorded neighbors via the
			// primary key even when intermediate sequences are missing.
			err = tx.QueryRow(ctx, `SELECT EXISTS (
                SELECT 1 FROM jsonb_array_elements($3::jsonb) incoming
                WHERE incoming IS DISTINCT FROM (
                    SELECT body FROM openshell_test.usage_events
                    WHERE worker=$1 AND boot=$2 AND seq=(incoming->>'sequence')::bigint)
                OR (incoming->>'monotonicMs')::bigint < (
                    SELECT elapsed FROM openshell_test.usage_events
                    WHERE worker=$1 AND boot=$2 AND seq<(incoming->>'sequence')::bigint
                    ORDER BY seq DESC LIMIT 1)
                OR (incoming->>'monotonicMs')::bigint > (
                    SELECT elapsed FROM openshell_test.usage_events
                    WHERE worker=$1 AND boot=$2 AND seq>(incoming->>'sequence')::bigint
                    ORDER BY seq LIMIT 1)
            )`, workerID, first.BootID, batch).Scan(&conflict)
			if err != nil {
				return err
			}
		}
		if !conflict && inserted == 0 {
			return nil
		}
		var dispute []usage.Event
		if conflict {
			dispute = events
		}
		_, err = tx.Exec(ctx, `UPDATE openshell_test.usage_sources SET recorded=recorded+$3,highest=greatest(highest,$4),
            conflict=$5 WHERE worker=$1 AND boot=$2`, workerID, first.BootID, inserted, high, dispute)
		return err
	})
	if err == nil && conflict {
		return pool.ErrConflict
	}
	return err
}

func leaseCutoffMS(expires, fenced time.Time) int64 {
	if !fenced.IsZero() && fenced.Before(expires) {
		return fenced.UnixMilli()
	}
	return expires.UnixMilli()
}

// Keep report precision consistent with admission. PostgreSQL can round
// submicrosecond RFC3339 fractions into the next millisecond.
func lateSessionStop(observed int64, expiry, fence string) bool {
	expires, ok := parseEvidenceTime(&expiry)
	if !ok || expires.IsZero() {
		return true
	}
	var fenced time.Time
	if fence != "" {
		fenced, ok = parseEvidenceTime(&fence)
		if !ok {
			return true
		}
	}
	return observed > leaseCutoffMS(expires, fenced)
}

type sequenceMarkers struct{ lateStarts, postReceipt []usage.Event }

// Historical leases remain authoritative after a move or retirement. Use
// the database clock and lock the relevant rows against concurrent fencing.
func validateBindings(ctx context.Context, tx pgx.Tx, ids []string, events []usage.Event) (*sequenceMarkers, error) {
	rows, err := tx.Query(ctx, `SELECT id,body,statement_timestamp() FROM openshell_test.placements
        WHERE id=ANY($1) ORDER BY id COLLATE "C" FOR SHARE`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	placements := make(map[string]pool.Placement)
	var now time.Time
	for rows.Next() {
		var id string
		var p pool.Placement
		if err := rows.Scan(&id, &p, &now); err != nil {
			return nil, err
		}
		placements[id] = p
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	markers := sequenceMarkers{lateStarts: []usage.Event{}, postReceipt: []usage.Event{}}
	var future []usage.Event
	for _, e := range events {
		p, ok := placements[e.PlacementID]
		if !ok || p.PlacementID != e.PlacementID || p.WorkerID != e.WorkerID || p.TenantID != e.TenantID ||
			p.BuilderID != e.BuilderID || p.Epoch != uint64(e.Epoch) || p.ReservedAt.IsZero() ||
			e.UnixMS < p.ReservedAt.UnixMilli() {
			return nil, pool.ErrStale
		}
		if e.Kind != usage.AllocationStart && e.Kind != usage.AllocationStop {
			if p.WorkspaceID == "" || p.ConfirmedAt.IsZero() || e.UnixMS < p.ConfirmedAt.UnixMilli() {
				return nil, pool.ErrStale
			}
		}
		// Preserve the boot sequence across owners. Starts at or after
		// the cutoff cannot contribute duration, even for retained resources.
		// Cleanup stops remain useful until verification.
		if p.Receipt != nil && e.UnixMS > p.Receipt.VerifiedAt.UnixMilli() {
			markers.postReceipt = append(markers.postReceipt, e)
		} else {
			switch e.Kind {
			case usage.AllocationStart, usage.SessionStart, usage.WorkloadStart:
				if e.UnixMS >= leaseCutoffMS(p.ExpiresAt, p.FencedAt) {
					markers.lateStarts = append(markers.lateStarts, e)
				}
			}
		}
		if e.UnixMS > now.UnixMilli() {
			future = append(future, e)
		}
	}
	// A clock rollback may put committed facts ahead of now. Permit
	// exact replays from any evidence store, never new future observations.
	if len(future) > 0 {
		var missing bool
		err := tx.QueryRow(ctx, `SELECT EXISTS (
            SELECT 1 FROM (
                SELECT jsonb_array_elements($1::jsonb)
                EXCEPT
                SELECT jsonb_array_elements(conflict) FROM openshell_test.usage_sources
                WHERE worker=$2 AND boot=$3
            ) remaining(incoming)
            WHERE incoming IS DISTINCT FROM (
                SELECT body FROM openshell_test.usage_events
                WHERE worker=$2 AND boot=$3 AND seq=(incoming->>'sequence')::bigint)
            AND incoming IS DISTINCT FROM (
                SELECT body FROM openshell_test.usage_disputes
                WHERE worker=$2 AND boot=$3 AND digest=sha256(convert_to(incoming::text,'UTF8')))
        )`, future, future[0].WorkerID, future[0].BootID).Scan(&missing)
		if err != nil {
			return nil, err
		}
		if missing {
			return nil, pool.ErrStale
		}
	}
	return &markers, nil
}

const liveReplay = 50000

func validLiveQuery(q usage.Query) bool {
	_, err := usage.Project(nil, q)
	return err == nil && q.Environment == "test" && q.ToMS-q.FromMS <= int64(31*24*time.Hour/time.Millisecond)
}

// Report reads one consistent snapshot of the owner-scoped journal. Late
// stops and clock disputes can change prior projections. Worker sequences
// require full replay. Controller allocations have independent bounds that
// can exclude a placement after checking its evidence in this snapshot.
func (s *Service) Report(ctx context.Context, q usage.Query) (usage.Report, error) {
	var empty usage.Report
	if !validLiveQuery(q) {
		return empty, pool.ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return empty, err
	}
	defer rollbackUsage(ctx, tx)
	data, err := readProjection(ctx, tx, q, liveReplay, false)
	if err != nil {
		return empty, err
	}
	// Release the connection and snapshot before sorting and projecting up
	// to 50,000 observations. The deferred rollback covers early returns.
	if err := tx.Commit(ctx); err != nil {
		return empty, err
	}
	return data.project(q)
}

// Both the interactive endpoint and offline revisions replay the same
// evidence. Only the latter can apply an independent time witness.
type projectionInput struct {
	events  []usage.Event
	pending usage.Quarantine
	owned   allocations
}

const projectionSQL = `WITH evidence AS NOT MATERIALIZED (
        SELECT worker,boot,body,coalesce((
            SELECT true FROM openshell_test.usage_late_starts l
            WHERE (l.worker,l.boot,l.seq)=(u.worker,u.boot,u.seq)
        ),false) AS late_start FROM openshell_test.usage_events u
        WHERE tenant=$1 AND builder=$2 AND NOT u.excluded AND NOT EXISTS (
            SELECT 1 FROM openshell_test.usage_post_receipt m
            WHERE (m.worker,m.boot,m.seq)=(u.worker,u.boot,u.seq))
        UNION ALL
        SELECT worker,boot,body,false FROM openshell_test.usage_disputes d
        WHERE body->>'tenantId'=$1 AND body->>'builderId'=$2 AND NOT d.excluded AND NOT EXISTS (
            SELECT 1 FROM openshell_test.usage_post_receipt_facts m
            WHERE (m.worker,m.boot,m.digest)=(d.worker,d.boot,d.digest))
    ), budget AS MATERIALIZED (
        SELECT count(*) AS n FROM (SELECT 1 FROM evidence LIMIT $3) bounded
    )
    SELECT n,'{}'::jsonb,false,false,false,'','',false FROM budget WHERE n=$3
    UNION ALL
    SELECT (SELECT n FROM budget),
        e.body, s.conflict IS NOT NULL, s.recorded<>s.highest,
        e.late_start,coalesce(p.body->>'expiresAt',''),coalesce(p.body->>'fencedAt',''),
        CASE WHEN e.body->>'kind' IN ('allocation_start','allocation_stop')
             THEN EXISTS (SELECT FROM openshell_test.allocations WHERE placement=e.body->>'placementId')
             ELSE false END
        FROM evidence e JOIN openshell_test.usage_sources s USING(worker,boot)
        LEFT JOIN openshell_test.placements p ON e.body->>'kind'='session_stop' AND p.id=e.body->>'placementId'
        WHERE (SELECT n FROM budget)<$3
        LIMIT $3`

func readProjection(ctx context.Context, tx pgx.Tx, q usage.Query, maxEvents int, offline bool) (projectionInput, error) {
	var empty projectionInput
	// Resolve stop eligibility against the placement in this snapshot,
	// including a concurrent fence which committed after ingestion.
	// Count on the same snapshot to reserve a single contiguous replay
	// buffer. Bound the index scan even when the history is over budget.
	// The losing owner of a sequence collision may have no primary event.
	// Ingestion deduplicates each disputed batch and excludes primary
	// copies. Both scans can stop at the visible replay budget.
	rows, err := tx.Query(ctx, projectionSQL, q.TenantID, q.BuilderID, maxEvents+1)
	if err != nil {
		return empty, err
	}
	defer rows.Close()
	var events []usage.Event
	var overlaps []string
	var blocked, gap, lateStart, duplicateSource bool
	var expiry, fence string
	var count int
	pending := usage.Quarantine{
		Sources: make(map[usage.Source]bool),
		Gaps:    make(map[usage.Source]bool),
		Starts:  make(map[string]bool),
		Stops:   make(map[string]bool),
	}
	for rows.Next() {
		events = append(events, usage.Event{})
		event := &events[len(events)-1]
		if err := rows.Scan(&count, event, &blocked, &gap, &lateStart, &expiry, &fence, &duplicateSource); err != nil {
			return empty, err
		}
		if count > maxEvents || len(events)+len(overlaps) > count {
			return empty, ErrReportLimit
		}
		// Conflicts stored before the exclusion triggers were installed
		// retain sequence and replay cost. Never sum the two clocks. The
		// controller marks the affected placement pending only once.
		if duplicateSource {
			overlaps = append(overlaps, event.PlacementID)
			events = events[:len(events)-1]
			continue
		}
		if len(events) == 1 && count-len(overlaps) > 1 {
			events = make([]usage.Event, 1, count-len(overlaps))
			events[0] = *event
		}
		if lateStart {
			pending.Starts[event.Key()] = true
		}
		if event.Kind == usage.SessionStop && lateSessionStop(event.UnixMS, expiry, fence) {
			pending.Stops[event.Key()] = true
		}
		source := usage.Source{WorkerID: event.WorkerID, BootID: event.BootID}
		if blocked {
			pending.Sources[source] = true
		} else if gap {
			pending.Gaps[source] = true
		}
	}
	if err := rows.Err(); err != nil {
		return empty, err
	}
	if len(events)+len(overlaps) != count {
		return empty, pool.ErrConflict
	}
	owned, err := readAllocations(ctx, tx, q, maxEvents-count, overlaps, offline)
	if err != nil {
		return empty, err
	}
	return projectionInput{events, pending, owned}, nil
}

func (d projectionInput) project(q usage.Query) (usage.Report, error) {
	events, pending, owned := d.events, d.pending, d.owned
	r, err := usage.ProjectWithQuarantine(events, q, pending)
	if err != nil {
		return usage.Report{}, err
	}
	// At most 100,000 spans clipped to 31 days each fit in int64.
	r.AllocatedMS += owned.allocatedMS
	r.Pending += owned.pending
	return r, nil
}

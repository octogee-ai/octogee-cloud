package migration

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func trustFixture(t *testing.T, native bool) (*erasureFixture, StoreHandoff, func(string, string)) {
	f := newErasureFixture(t)
	builder := f.role("builder", "trust")
	login := func(owner, seed string) string {
		name := syntheticRole("gateway", f.run+seed)
		_, err := f.pool.Exec(f.ctx, "CREATE ROLE "+name+" LOGIN; GRANT "+owner+" TO "+name)
		f.check(err)
		f.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), "DROP ROLE IF EXISTS "+name) })
		return name
	}
	const agent = "octogee-alice-coach"
	schema := f.store("trust", builder, agent, native)
	move := StoreHandoff{
		Source: OwnerBinding{Gateway: "builder-a", Login: login(builder, "a"), Owner: builder},
		Target: OwnerBinding{Gateway: "shared-a", Login: login(f.shared, "b"), Owner: f.shared},
		UID:    "alice", Slug: "alice", Database: f.pool.Config().ConnConfig.Database,
		Anchors: []SourceAnchor{{UID: "alice", Slug: "alice", AgentID: agent, StoreID: "11111111-2222-3333-4444-555555555555", Schema: schema}},
	}
	access := func(owner, former string) {
		t.Helper()
		var moved, open bool
		f.check(f.pool.QueryRow(f.ctx, `SELECT pg_get_userbyid(n.nspowner)=$2
			AND NOT EXISTS(SELECT FROM pg_class c WHERE c.relnamespace=n.oid AND pg_get_userbyid(c.relowner)<>$2)
			AND NOT EXISTS(SELECT FROM pg_proc p WHERE p.pronamespace=n.oid AND pg_get_userbyid(p.proowner)<>$2),
			has_schema_privilege($3::name,n.oid,'USAGE') OR EXISTS(SELECT FROM pg_class c WHERE c.relnamespace=n.oid AND c.relkind IN ('r','v') AND has_table_privilege($3::name,c.oid,'SELECT'))
			FROM pg_namespace n WHERE n.nspname=$1`, schema, owner, former).Scan(&moved, &open))
		if !moved || open {
			t.Fatalf("store belongs only to its new owner: %v, former owner still reads it: %v", moved, open)
		}
	}
	return f, move, access
}

func currentClaim() error { return nil }

func handoffAttempt(f *erasureFixture, move StoreHandoff) func(string) error {
	schema, source := move.Anchors[0].Schema, move.Source.Owner
	peer := f.role("shared", "peer")
	aux := "agent_" + f.run + "_aux"
	return func(setup string) error {
		tx, err := f.pool.Begin(f.ctx)
		f.check(err)
		defer tx.Rollback(f.ctx)
		_, err = tx.Exec(f.ctx, "CREATE SCHEMA "+aux+" AUTHORIZATION "+source+"; SET LOCAL ROLE "+source+"; SET LOCAL search_path="+schema)
		f.check(err)
		if _, err = tx.Exec(f.ctx, strings.NewReplacer("$AUX", aux, "$LOGIN", move.Source.Login, "$OWNER", source, "$PEER", peer, "$SCHEMA", schema).Replace(setup)); err != nil {
			f.Fatalf("setup %q: %v", setup, err)
		}
		_, err = tx.Exec(f.ctx, "RESET ROLE")
		f.check(err)
		return move.Transfer(f.ctx, tx, f.catalog, currentClaim)
	}
}

func wantRefusals(t *testing.T, attempt func(string) error, refused map[string]string) {
	t.Helper()
	for name, setup := range refused {
		if err := attempt(setup); err == nil {
			t.Errorf("%s: admitted", name)
		} else if state := platformstate.SQLState(err); state != "" {
			t.Errorf("%s: stopped by a database error instead of the check: %v", name, err)
		}
	}
}

func TestPostgresStoreHandoffRefusesPlantedObjects(t *testing.T) {
	f, move, access := trustFixture(t, false)
	attempt := handoffAttempt(f, move)
	const leak = "CREATE FUNCTION $AUX.leak(v text) RETURNS text IMMUTABLE LANGUAGE sql AS 'SELECT v'; "
	const trigger = "() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END'; CREATE TRIGGER planted AFTER UPDATE ON schema_meta FOR EACH ROW EXECUTE FUNCTION "
	wantRefusals(t, attempt, map[string]string{
		"definer function":        "CREATE FUNCTION steal() RETURNS int SECURITY DEFINER LANGUAGE sql AS 'SELECT 1'",
		"invoker function":        "CREATE FUNCTION steal() RETURNS int LANGUAGE sql AS 'SELECT 1'",
		"procedure":               "CREATE PROCEDURE steal() LANGUAGE sql AS 'SELECT 1'",
		"public schema grant":     "GRANT USAGE ON SCHEMA $SCHEMA TO PUBLIC",
		"login schema grant":      "GRANT USAGE ON SCHEMA $SCHEMA TO $LOGIN",
		"public table grant":      "GRANT SELECT ON schema_meta TO PUBLIC",
		"login table grant":       "GRANT SELECT ON schema_meta TO $LOGIN",
		"login column grant":      "GRANT SELECT (agent_id) ON schema_meta TO $LOGIN",
		"peer write grant":        "GRANT USAGE ON SCHEMA $SCHEMA TO $PEER; GRANT INSERT ON schema_meta TO $PEER",
		"default grants":          "ALTER DEFAULT PRIVILEGES IN SCHEMA $SCHEMA GRANT SELECT ON TABLES TO $LOGIN",
		"view":                    "CREATE VIEW planted AS SELECT 1",
		"materialized view":       "CREATE MATERIALIZED VIEW planted AS SELECT 1",
		"rewrite rule":            "CREATE RULE planted AS ON INSERT TO schema_meta DO ALSO SELECT 1",
		"row security":            "ALTER TABLE schema_meta ENABLE ROW LEVEL SECURITY",
		"trigger":                 "CREATE FUNCTION plant" + trigger + "plant()",
		"external trigger":        leak + "CREATE FUNCTION $AUX.plant" + trigger + "$AUX.plant()",
		"external default":        leak + "ALTER TABLE schema_meta ALTER role SET DEFAULT $AUX.leak('x')",
		"external generated":      leak + "ALTER TABLE schema_meta ADD planted text GENERATED ALWAYS AS ($AUX.leak(role)) STORED",
		"external check":          leak + "ALTER TABLE schema_meta ADD CHECK ($AUX.leak(role) IS NOT NULL)",
		"external index":          leak + "CREATE INDEX planted ON schema_meta ($AUX.leak(role))",
		"built-in default":        "ALTER TABLE schema_meta ADD planted boolean DEFAULT (pg_notify('leak','x') IS NULL)",
		"domain column":           "CREATE DOMAIN $AUX.planted AS text; ALTER TABLE schema_meta ADD planted $AUX.planted",
		"metadata type":           "ALTER TABLE openclaw_schema_meta ALTER store_id TYPE varchar",
		"external partition":      "CREATE TABLE planted (id int) PARTITION BY RANGE (id); CREATE TABLE $AUX.part PARTITION OF planted DEFAULT",
		"external child":          "CREATE TABLE $AUX.child () INHERITS (schema_meta)",
		"changed projection":      "DROP TABLE IF EXISTS memory_index_chunks_vec CASCADE; CREATE TABLE memory_index_chunks_vec (embedding public.vector(1536), embedding_bits bit(1536) GENERATED ALWAYS AS (CASE WHEN public.vector_norm(embedding) > 1 THEN public.binary_quantize(embedding)::bit(1536) ELSE NULL END) STORED)",
		"oversized projection":    "DROP TABLE IF EXISTS memory_index_chunks_vec CASCADE; CREATE TABLE memory_index_chunks_vec (embedding public.vector(16000), embedding_bits bit(16001) GENERATED ALWAYS AS (CASE WHEN public.vector_norm(embedding) > 0 THEN public.binary_quantize(embedding)::bit(16001) ELSE NULL END) STORED)",
		"changed index predicate": "DROP TABLE IF EXISTS cache_entries CASCADE; CREATE TABLE cache_entries (scope text, key text, expires_at bigint); CREATE INDEX idx_agent_cache_expiry ON cache_entries (scope, expires_at, key) WHERE expires_at IS NULL",
	})
	for name, setup := range map[string]string{
		"an unchanged store":     "",
		"lingering rebuild read": "GRANT USAGE ON SCHEMA $SCHEMA TO $PEER; GRANT SELECT ON ALL TABLES IN SCHEMA $SCHEMA TO $PEER",
		"a wider projection":     "DROP TABLE IF EXISTS memory_index_chunks_vec CASCADE; CREATE TABLE memory_index_chunks_vec (embedding public.vector(3072), embedding_bits bit(3072) GENERATED ALWAYS AS (CASE WHEN public.vector_norm(embedding) > 0 THEN public.binary_quantize(embedding)::bit(3072) ELSE NULL END) STORED)",
	} {
		if err := attempt(setup); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, leg := range []StoreHandoff{move, {Source: move.Target, Target: move.Source, UID: move.UID, Slug: move.Slug, Database: move.Database, Anchors: move.Anchors}} {
		f.check(pgx.BeginFunc(f.ctx, f.pool, func(tx pgx.Tx) error { return leg.Transfer(f.ctx, tx, f.catalog, currentClaim) }))
		access(leg.Target.Owner, leg.Source.Login)
	}
}

func TestPostgresStoreHandoffAdmitsPinnedNativeSchemas(t *testing.T) {
	f, move, _ := trustFixture(t, true)
	if f.native == "" {
		t.Skip("OCTOGEE_TEST_NATIVE_AGENT_DDL not set")
	}
	attempt := handoffAttempt(f, move)
	const body = " RETURNS trigger LANGUAGE plpgsql SET search_path FROM CURRENT AS 'BEGIN RETURN NEW; END'"
	wantRefusals(t, attempt, map[string]string{
		"changed native function":    "CREATE OR REPLACE FUNCTION openclaw_session_entry_snapshots_trigger()" + body,
		"changed native search path": "ALTER FUNCTION openclaw_session_entry_snapshots_trigger() SET search_path=public",
		"native function grant":      "GRANT EXECUTE ON FUNCTION openclaw_session_entry_snapshots_trigger() TO $LOGIN",
		"moved native trigger":       "CREATE TRIGGER session_entry_snapshots_after_insert AFTER INSERT ON schema_meta FOR EACH ROW EXECUTE FUNCTION openclaw_session_entry_snapshots_trigger()",
		"changed native view":        "CREATE OR REPLACE VIEW openclaw_search_case_map AS SELECT '{}'::jsonb AS substitutions, agent_id COLLATE \"default\" AS pattern FROM schema_meta",
		"native view options":        "ALTER VIEW openclaw_search_case_map SET (security_barrier=true)",
		"native view grant":          "GRANT SELECT ON openclaw_search_case_map TO PUBLIC",
	})
	for i, ddl := range f.agents {
		setup := "DROP SCHEMA $SCHEMA CASCADE; RESET ROLE; CREATE SCHEMA $SCHEMA AUTHORIZATION $OWNER; SET LOCAL ROLE $OWNER; " + strings.ReplaceAll(ddl, "__SCHEMA__", move.Anchors[0].Schema) +
			"; INSERT INTO schema_meta(meta_key,role,agent_id,schema_version,created_at,updated_at) VALUES ('primary','agent','octogee-alice-coach',1,1,1); INSERT INTO openclaw_schema_meta(store,version,store_id) VALUES ('agent',1,'11111111-2222-3333-4444-555555555555')"
		if err := attempt(setup); err != nil {
			t.Errorf("pinned native schema %d: %v", i, err)
		}
	}
}

type beforeTrust struct {
	pgx.Tx
	run func()
}

func (b beforeTrust) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if sql == unsafeObjectsSQL {
		b.run()
	}
	return b.Tx.QueryRow(ctx, sql, args...)
}

func TestPostgresStoreHandoffLocksOutTheFormerOwnerBeforeItsChecks(t *testing.T) {
	f, move, access := trustFixture(t, true)
	schema := move.Anchors[0].Schema
	f.check(pgx.BeginFunc(f.ctx, f.pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(f.ctx, "SET LOCAL ROLE "+move.Source.Owner+"; CREATE SEQUENCE "+schema+".counter")
		return err
	}))
	checked := false
	f.check(pgx.BeginFunc(f.ctx, f.pool, func(tx pgx.Tx) error {
		return move.Transfer(f.ctx, beforeTrust{tx, func() {
			checked = true
			changes := []string{
				"GRANT USAGE ON SCHEMA " + schema + " TO PUBLIC",
				"GRANT SELECT ON " + schema + ".schema_meta TO PUBLIC",
				"GRANT SELECT (agent_id) ON " + schema + ".schema_meta TO PUBLIC",
				"GRANT USAGE ON SEQUENCE " + schema + ".counter TO PUBLIC",
				"ALTER TABLE " + schema + ".schema_meta ENABLE ROW LEVEL SECURITY",
			}
			if f.native != "" {
				changes = append(changes, "ALTER FUNCTION "+schema+".openclaw_session_entry_snapshots_trigger() SECURITY DEFINER")
			}
			for _, change := range changes {
				err := pgx.BeginFunc(f.ctx, f.pool, func(racer pgx.Tx) error {
					_, err := racer.Exec(f.ctx, "SET LOCAL ROLE "+move.Source.Owner+"; SET LOCAL lock_timeout='100ms'; "+change)
					return err
				})
				if platformstate.SQLState(err) != "55P03" {
					t.Errorf("%s ran during the handoff: %v", change, err)
				}
			}
		}}, f.catalog, currentClaim)
	}))
	if !checked {
		t.Fatal("the handoff never checked the store")
	}
	access(move.Target.Owner, move.Source.Login)
}

func TestPostgresStoreHandoffQueuesBehindOtherWork(t *testing.T) {
	f, move, access := trustFixture(t, false)
	hold := func(sql string, args ...any) pgx.Tx {
		holder, err := f.pool.Begin(f.ctx)
		f.check(err)
		_, err = holder.Exec(f.ctx, sql, args...)
		f.check(err)
		return holder
	}
	rehearse := func(wait time.Duration, claim func() error) error {
		tx, err := f.pool.Begin(f.ctx)
		f.check(err)
		defer tx.Rollback(f.ctx)
		return move.Rehearse(f.ctx, tx, f.catalog, wait, claim)
	}
	const userLock = "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))"
	userKey := "octogee-agent-store-credentials:user:" + move.UID

	holder := hold(userLock, userKey)
	err := rehearse(100*time.Millisecond, func() error {
		t.Error("read the claim while other work held the user")
		return nil
	})
	var busy *storeLockWaitError
	if !errors.As(err, &busy) {
		t.Errorf("waiting for the user ended with %v", err)
	}
	f.check(holder.Rollback(f.ctx))

	holder = hold("SELECT FROM " + move.Anchors[0].Schema + ".schema_meta")
	if err := rehearse(time.Minute, currentClaim); errors.As(err, &busy) || platformstate.SQLState(err) != "55P03" {
		t.Errorf("a store in use ended the handoff with %v", err)
	}
	f.check(holder.Rollback(f.ctx))

	lost := errors.New("claim replaced")
	holder = hold(userLock, userKey)
	moved := make(chan error, 1)
	transfer := func(claim func() error) {
		moved <- pgx.BeginFunc(f.ctx, f.pool, func(tx pgx.Tx) error { return move.Transfer(f.ctx, tx, f.catalog, claim) })
	}
	queued := func() {
		t.Helper()
		for waiting := false; !waiting; time.Sleep(5 * time.Millisecond) {
			select {
			case err := <-moved:
				t.Fatalf("the handoff ended without waiting for the user: %v", err)
			default:
			}
			f.check(f.pool.QueryRow(f.ctx, `SELECT EXISTS(SELECT FROM pg_locks, hashtextextended($1, 0) AS key WHERE locktype='advisory' AND NOT granted
				AND database=(SELECT oid FROM pg_database WHERE datname=current_database())
				AND classid::bigint=(key>>32)&4294967295 AND objid::bigint=key&4294967295)`, userKey).Scan(&waiting))
		}
	}
	go transfer(func() error { return lost })
	queued()
	f.check(holder.Rollback(f.ctx))
	if err := <-moved; !errors.Is(err, lost) {
		t.Errorf("a claim lost in the queue ended with %v", err)
	}
	access(move.Source.Owner, move.Target.Login)

	holder = hold(userLock, userKey)
	go transfer(currentClaim)
	queued()
	f.check(holder.Rollback(f.ctx))
	f.check(<-moved)
	access(move.Target.Owner, move.Source.Login)
}

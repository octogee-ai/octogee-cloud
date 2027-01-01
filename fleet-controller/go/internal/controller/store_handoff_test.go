package controller

import (
	"errors"
	"fmt"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

func TestPostgresStoreHandoff(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	catalog, err := migration.LoadCatalog("../../catalogs/agent-store-routines.json")
	check(err)
	ctx := t.Context()
	db, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("test database unavailable")
	}
	defer db.Close(ctx)
	tx, err := db.Begin(ctx)
	check(err)
	defer tx.Rollback(ctx)
	sql := func(query string) { t.Helper(); _, err := tx.Exec(ctx, query); check(err) }
	scope := db.Config().Database
	suffix := fmt.Sprint(time.Now().UnixNano())
	a, b := gatewayStore{id: "from-" + suffix, scope: scope, owner: "shared"}, gatewayStore{id: "to-" + suffix, scope: scope, owner: "shared"}
	for _, s := range []gatewayStore{a, b} {
		check(s.issue(ctx, tx, "fixture", func() error { return nil }))
	}
	schema := "fixture_" + suffix
	slug := "alice-" + suffix
	anchor := migration.SourceAnchor{UID: "fixture-" + suffix, Slug: slug, Epoch: 2, AgentID: "octogee-" + slug + "-coach", StoreID: "11111111-2222-3333-4444-555555555555", Schema: schema}
	binding := func(s gatewayStore) migration.OwnerBinding {
		return migration.OwnerBinding{Gateway: s.id, Login: s.login(), Owner: storeRole("shared", scope+":"+s.id)}
	}
	move := migration.StoreHandoff{Source: binding(a), Target: binding(b), UID: anchor.UID, Slug: slug, Database: scope, Epoch: 2, Anchors: []migration.SourceAnchor{anchor}}
	sql("SET LOCAL ROLE " + move.Source.Owner)
	sql("CREATE SCHEMA " + schema)
	sql("CREATE TABLE " + schema + ".schema_meta (meta_key text,role text,agent_id text)")
	sql("INSERT INTO " + schema + ".schema_meta VALUES ('primary','agent','" + anchor.AgentID + "')")
	sql("CREATE TABLE " + schema + ".openclaw_schema_meta (store text,store_id text)")
	sql("INSERT INTO " + schema + ".openclaw_schema_meta VALUES ('agent','11111111-2222-3333-4444-555555555555')")
	sql("RESET ROLE")
	{
		sub, err := tx.Begin(ctx)
		check(err)
		sql("SET LOCAL ROLE " + move.Source.Owner)
		sql("CREATE TABLE " + schema + ".conversations(id int)")
		sql("CREATE TABLE " + schema + ".unrelated(id int)")
		sql("RESET ROLE")
		for _, allow := range []bool{true, true, false, false} {
			check(move.TranscriptRead(ctx, sub, allow, func() error { return nil }))
			var usage, read, write, other bool
			check(sub.QueryRow(ctx, `SELECT has_schema_privilege($1::name,$2,'USAGE'),has_table_privilege($1::name,$3,'SELECT'),has_table_privilege($1::name,$3,'INSERT'),has_table_privilege($1::name,$4,'SELECT')`, move.Target.Owner, schema, schema+".conversations", schema+".unrelated").Scan(&usage, &read, &write, &other))
			if usage != allow || read != allow || write || other {
				t.Fatal("invalid history read access")
			}
		}
		stale := errors.New("claim lost")
		if err := move.TranscriptRead(ctx, sub, true, func() error { return stale }); !errors.Is(err, stale) {
			t.Fatal(err)
		}
		check(sub.Rollback(ctx))
	}
	ownedBy := func(owner string) {
		var verified bool
		check(tx.QueryRow(ctx, "SELECT bool_and(n.nspowner=r.oid AND c.relowner=r.oid) FROM pg_namespace n JOIN pg_class c ON n.oid=c.relnamespace JOIN pg_roles r ON r.rolname=$1 WHERE n.nspname=$2", owner, schema).Scan(&verified))
		if !verified {
			t.Fatal("store changed owners outside the transaction")
		}
	}
	for _, tc := range []struct {
		name, setup string
		lose        bool
	}{
		{"stale-claim", "", true},
		{"wrong-metadata", "UPDATE " + schema + ".openclaw_schema_meta SET store_id='other'", false},
		{"foreign-grant", "GRANT SELECT ON " + schema + ".schema_meta TO PUBLIC", false},
		{"unrecognized-routine", "CREATE FUNCTION " + schema + ".unexpected() RETURNS int LANGUAGE SQL AS 'SELECT 1'", false},
		{"unrecognized-default", "ALTER TABLE " + schema + ".schema_meta ALTER COLUMN role SET DEFAULT 'agent'", false},
	} {
		sub, err := tx.Begin(ctx)
		check(err)
		if tc.setup != "" {
			sql("SET LOCAL ROLE " + move.Source.Owner)
			sql(tc.setup)
			sql("RESET ROLE")
		}
		calls := 0
		lost := errors.New("lease lost")
		err = move.Transfer(ctx, sub, catalog, func() error {
			calls++
			if tc.lose && calls == 2 {
				return lost
			}
			return nil
		})
		if err == nil || tc.lose && !errors.Is(err, lost) {
			t.Fatalf("%s: unexpected handoff outcome: %v", tc.name, err)
		}
		check(sub.Rollback(ctx))
		ownedBy(move.Source.Owner)
	}
	for range 2 {
		check(move.Transfer(ctx, tx, catalog, func() error { return nil }))
		ownedBy(move.Target.Owner)
	}
	move.Source, move.Target = move.Target, move.Source
	check(move.Transfer(ctx, tx, catalog, func() error { return nil }))
	ownedBy(move.Target.Owner)

	// Operator-issued pod homes return to Shared, retire, then move out
	// again under the same per-user owner with a new gateway login.
	t.Run("second-isolated-home", func(t *testing.T) {
		run := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		sub, err := tx.Begin(ctx)
		run(err)
		defer sub.Rollback(ctx)
		current := func() error { return nil }
		first := gatewayStore{id: "first-" + suffix, uid: anchor.UID, scope: scope, owner: "builder:" + anchor.UID}
		second := first
		second.id = "second-" + suffix
		run(first.issue(ctx, sub, "fixture", current))
		trip := move
		trip.Source, trip.Target = move.Target, first.binding()
		run(trip.Transfer(ctx, sub, catalog, current))
		trip.Source, trip.Target = trip.Target, trip.Source
		run(trip.Transfer(ctx, sub, catalog, current))
		run(second.issue(ctx, sub, "fixture", current))
		trip.Source, trip.Target = move.Target, second.binding()
		assertBlocked := func() {
			t.Helper()
			err := trip.Transfer(ctx, sub, catalog, current)
			if err == nil || err.Error() != "agent store owner is ambiguous" {
				t.Fatalf("extra builder login admitted: %v", err)
			}
		}
		assertBlocked()
		// A retired TypeScript gateway can still hold the role after NOLOGIN.
		// The historical proof alone cannot authorize an active or delegated login.
		legacy, err := sub.Begin(ctx)
		run(err)
		trip.Target.RetiredLogins = []string{first.login()}
		assertBlocked()
		exec := func(q string) { t.Helper(); _, err := legacy.Exec(ctx, q); run(err) }
		exec("ALTER ROLE " + first.login() + " NOLOGIN")
		trip.Target.RetiredLogins = nil
		assertBlocked()
		trip.Target.RetiredLogins = []string{first.login()}
		exec("GRANT " + first.login() + " TO " + move.Target.Login)
		assertBlocked()
		exec("REVOKE " + first.login() + " FROM " + move.Target.Login)
		run(trip.Transfer(ctx, legacy, catalog, current))
		run(trip.Transfer(ctx, legacy, catalog, current))
		var attached bool
		member := func() bool {
			t.Helper()
			run(sub.QueryRow(ctx, "SELECT pg_has_role($1::name, $2::name, 'MEMBER')", first.login(), trip.Target.Owner).Scan(&attached))
			return attached
		}
		if member() {
			t.Fatal("retired membership survived handoff")
		}
		run(legacy.Rollback(ctx))
		if !member() {
			t.Fatal("dry run consumed retirement")
		}
		trip.Target.RetiredLogins = nil
		assertBlocked()
		stale, err := sub.Begin(ctx)
		run(err)
		lost := errors.New("lost retirement claim")
		calls := 0
		if err := first.revoke(ctx, stale, func() error {
			calls++
			if calls > 1 {
				return lost
			}
			return nil
		}); !errors.Is(err, lost) {
			t.Fatalf("stale retirement succeeded: %v", err)
		}
		run(stale.Rollback(ctx))
		assertBlocked()
		run(first.revoke(ctx, sub, current))
		run(first.revoke(ctx, sub, current))
		var retired bool
		run(sub.QueryRow(ctx, `SELECT NOT rolcanlogin AND NOT pg_has_role(oid, $2::name, 'MEMBER')
			FROM pg_roles WHERE rolname=$1`, first.login(), second.binding().Owner).Scan(&retired))
		if !retired {
			t.Fatal("retired login retained access")
		}
		run(trip.Transfer(ctx, sub, catalog, current))
	})
	testRetargetCleanup(t, tx, catalog, move.Target, move.Source, anchor)
	var frozen []migration.ErasureTarget
	custody := migration.ErasureCustody{
		UID: anchor.UID, Slug: slug, Owner: storeRole("builder", scope+":"+anchor.UID),
		AssertCurrent: func() error { return nil },
		Bind: func(targets []migration.ErasureTarget) ([]migration.ErasureTarget, error) {
			if frozen == nil {
				frozen = targets
			}
			return frozen, nil
		},
		AssertStopped: func(targets []migration.ErasureTarget) ([]string, error) {
			if len(targets) != 1 || targets[0].Schema != schema || targets[0].StoreID != anchor.StoreID || targets[0].AgentID != anchor.AgentID || targets[0].Owner != move.Target.Owner {
				return nil, errors.New("unexpected erasure coverage")
			}
			return []string{move.Target.Login}, nil
		},
	}
	for _, tc := range []string{"external-dependency", "changed-oid", "lost-claim", "foreign-agent", "unsafe-function"} {
		sub, err := tx.Begin(ctx)
		check(err)
		claim := custody
		switch tc {
		case "external-dependency":
			sql("CREATE TEMP VIEW uses_fixture AS SELECT * FROM " + schema + ".schema_meta")
		case "changed-oid":
			claim.Bind = func(a []migration.ErasureTarget) ([]migration.ErasureTarget, error) {
				b := a[0]
				b.OID = "1"
				return []migration.ErasureTarget{b}, nil
			}
		case "lost-claim":
			calls := 0
			claim.AssertCurrent = func() error {
				calls++
				if calls >= 3 {
					return errors.New("lost claim")
				}
				return nil
			}
		case "foreign-agent":
			sql("UPDATE " + schema + ".schema_meta SET agent_id='octogee-" + slug + "-smith-coach'")
		case "unsafe-function":
			sql("CREATE FUNCTION " + schema + ".unreviewed() RETURNS int LANGUAGE SQL AS 'SELECT 1'")
		}
		err = catalog.EraseBoundSchemas(ctx, sub, claim)
		if err == nil {
			t.Errorf("erasure crossed %s", tc)
		}
		var kept bool
		check(sub.QueryRow(ctx, "SELECT to_regnamespace($1) IS NOT NULL", schema).Scan(&kept))
		if !kept && tc != "lost-claim" { // That claim is lost after the drop.
			t.Errorf("%s: refused erasure dropped the store", tc)
		}
		check(sub.Rollback(ctx))
		ownedBy(move.Target.Owner)
	}
	for range 2 {
		check(catalog.EraseBoundSchemas(ctx, tx, custody))
		var gone bool
		check(tx.QueryRow(ctx, "SELECT to_regnamespace($1) IS NULL", schema).Scan(&gone))
		if !gone {
			t.Fatal("bound schema remains")
		}
	}
}
func testRetargetCleanup(t *testing.T, tx pgx.Tx, catalog migration.TrustedCatalog, source, target migration.OwnerBinding, original migration.SourceAnchor) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	sub, err := tx.Begin(ctx)
	check(err)
	defer sub.Rollback(ctx)
	sql := func(query string) { t.Helper(); _, err := sub.Exec(ctx, query); check(err) }
	fresh := original.Schema + "_fresh"
	neighbor := original.Schema + "_peer"
	id := "44444444-2222-3333-4444-555555555555"
	sql("SET LOCAL ROLE " + target.Owner)
	for name, agent := range map[string]string{fresh: original.AgentID, neighbor: "octogee-" + original.Slug + "-smith-coach"} {
		sql("CREATE SCHEMA " + name)
		sql("CREATE TABLE " + name + ".schema_meta(meta_key text,role text,agent_id text)")
		sql("CREATE TABLE " + name + ".openclaw_schema_meta(store text,store_id text)")
		sql("INSERT INTO " + name + ".schema_meta VALUES('primary','agent','" + agent + "')")
		sql("INSERT INTO " + name + ".openclaw_schema_meta VALUES('agent','" + id + "')")
	}
	sql("RESET ROLE")
	sql("SET LOCAL ROLE " + source.Owner)
	sql("GRANT USAGE ON SCHEMA " + original.Schema + " TO " + target.Owner)
	sql("GRANT SELECT ON ALL TABLES IN SCHEMA " + original.Schema + " TO " + target.Owner)
	sql("RESET ROLE")
	scope := migration.UncommittedStores{UID: original.UID, Slug: original.Slug, Source: source, Target: target, Roster: []string{original.AgentID},
		Original: []platformstate.AgentStoreRecord{{Kind: "agent", GatewayID: &source.Gateway, AgentID: original.AgentID, Schema: original.Schema, StoreID: original.StoreID}},
		Bound:    []platformstate.AgentStoreRecord{{Kind: "agent", GatewayID: &target.Gateway, AgentID: original.AgentID, Schema: fresh, StoreID: id}}}
	for _, tc := range []string{"lost-claim", "source-overlap", "changed-binding", "reserved", "bound"} {
		child, e := sub.Begin(ctx)
		check(e)
		current := scope
		current.Bound = slices.Clone(scope.Bound)
		switch tc {
		case "source-overlap":
			current.Bound[0].Schema = original.Schema
		case "changed-binding":
			current.Bound[0].StoreID = "55555555-2222-3333-4444-555555555555"
		case "reserved":
			current.Bound = nil
		}
		n := 0
		out, e := catalog.CleanupUncommitted(ctx, child, current, func() error {
			n++
			if n == 3 && tc == "lost-claim" {
				return errors.New("lost authority")
			}
			return nil
		})
		if tc == "bound" || tc == "reserved" {
			check(e)
			if !slices.Equal(out["droppedSchemas"].([]string), []string{fresh}) || !slices.Equal(out["revokedSourceSchemas"].([]string), []string{original.Schema}) {
				t.Fatal("cleanup scope changed", out)
			}
			var ok bool
			check(child.QueryRow(ctx, "SELECT to_regnamespace($1) IS NOT NULL AND to_regnamespace($2) IS NOT NULL AND to_regnamespace($3) IS NULL AND NOT has_schema_privilege($4::name,$1,'USAGE')", original.Schema, neighbor, fresh, target.Owner).Scan(&ok))
			if !ok {
				t.Fatal("old target still holds access or adjacent schema lost")
			}
		} else if e == nil {
			t.Fatal("accepted", tc)
		}
		check(child.Rollback(ctx))
	}
}

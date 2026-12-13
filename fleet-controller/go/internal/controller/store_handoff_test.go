package controller

import (
	"errors"
	"fmt"
	"os"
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
	catalog, err := migration.LoadCatalog("../../../../core/src/agent-store-routines.json")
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
	slug := "alice"
	anchor := migration.SourceAnchor{UID: "fixture", Slug: slug, Epoch: 2, AgentID: "octogee-alice-coach", StoreID: "11111111-2222-3333-4444-555555555555", Schema: schema}
	binding := func(s gatewayStore) migration.OwnerBinding {
		return migration.OwnerBinding{Gateway: s.id, Login: s.login(), Owner: storeRole("shared", scope+":"+s.id)}
	}
	move := migration.StoreHandoff{Source: binding(a), Target: binding(b), UID: anchor.UID, Slug: slug, Database: scope, Epoch: 2, Anchors: []migration.SourceAnchor{anchor}}
	sql("SET LOCAL ROLE " + move.Source.Owner)
	sql("CREATE SCHEMA " + schema)
	sql("CREATE TABLE " + schema + ".schema_meta (meta_key text,role text,agent_id text)")
	sql("INSERT INTO " + schema + ".schema_meta VALUES ('primary','agent','octogee-alice-coach')")
	sql("CREATE TABLE " + schema + ".openclaw_schema_meta (store text,store_id text)")
	sql("INSERT INTO " + schema + ".openclaw_schema_meta VALUES ('agent','11111111-2222-3333-4444-555555555555')")
	sql("RESET ROLE")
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
			sql("UPDATE " + schema + ".schema_meta SET agent_id='octogee-alice-smith-coach'")
		case "unsafe-function":
			sql("CREATE FUNCTION " + schema + ".unreviewed() RETURNS int LANGUAGE SQL AS 'SELECT 1'")
		}
		err = catalog.EraseBoundSchemas(ctx, sub, claim)
		if err == nil && tc != "foreign-agent" {
			t.Fatalf("erasure crossed %s", tc)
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

package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

func TestPostgresBuilderStateErasure(t *testing.T) {
	t.Parallel()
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
	ctx := t.Context()
	catalog, err := migration.LoadCatalog("../../../../core/src/agent-store-routines.json")
	check(err)
	db, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("test database unavailable")
	}
	defer db.Close(ctx)
	tx, err := db.Begin(ctx)
	check(err)
	defer tx.Rollback(ctx)
	sql := func(query string) { t.Helper(); _, err := tx.Exec(ctx, query); check(err) }
	suffix := fmt.Sprint(time.Now().UnixNano())
	uid := "fixture-" + suffix
	schema := "state_" + suffix
	gateway := gatewayStore{id: "builder-" + suffix, uid: uid, scope: db.Config().Database, owner: "builder:" + uid}
	current := func() error { return nil }
	check(gateway.issue(ctx, tx, "fixture", current))
	owner := gateway.binding().Owner
	sql("SET LOCAL ROLE " + owner)
	sql("CREATE SCHEMA " + schema)
	sql("SET LOCAL search_path=" + schema)
	if path := os.Getenv("OCTOGEE_TEST_NATIVE_AGENT_DDL"); path != "" {
		raw, err := os.ReadFile(path)
		check(err)
		var ddl struct{ Metadata, State string }
		check(json.Unmarshal(raw, &ddl))
		sql(ddl.Metadata)
		sql(ddl.State)
		sql("INSERT INTO schema_meta(meta_key,role,schema_version,created_at,updated_at) VALUES ('primary','global',42,1,1)")
		sql("INSERT INTO openclaw_schema_meta(store,version,store_id) VALUES ('state',42,'11111111-2222-3333-4444-555555555555')")
	} else {
		sql("CREATE TABLE schema_meta (meta_key text,role text,agent_id text)")
		sql("INSERT INTO schema_meta VALUES ('primary','global',NULL)")
		sql("CREATE TABLE openclaw_schema_meta (store text,store_id text)")
		sql("INSERT INTO openclaw_schema_meta VALUES ('state','11111111-2222-3333-4444-555555555555')")
		// First state-only table in OpenClaw's generated state.postgres.sql.
		sql(`CREATE TABLE "acp_replay_events" (
        "session_id" text COLLATE "C" NOT NULL,
        "seq" bigint NOT NULL,
        "at" bigint NOT NULL,
        "session_key" text COLLATE "C" NOT NULL,
        "run_id" text COLLATE "C",
        "update_json" text COLLATE "C" NOT NULL,
        "estimated_bytes" bigint NOT NULL DEFAULT 0,
        PRIMARY KEY ("session_id", "seq")
    )`)
	}
	sql("RESET ROLE")
	check(gateway.revoke(ctx, tx, current))
	var bound []migration.ErasureTarget
	custody := migration.ErasureCustody{
		BuilderStateCatalogPath: "../../../../core/src/builder-state-routines.json",
		UID:                     uid, Slug: "alice", Owner: owner, AssertCurrent: current,
		AssertStopped: func(targets []migration.ErasureTarget) ([]string, error) {
			if len(targets) != 1 || targets[0].Schema != schema || targets[0].Owner != owner {
				return nil, errors.New("unexpected state scope")
			}
			return nil, nil
		},
		Bind: func(targets []migration.ErasureTarget) ([]migration.ErasureTarget, error) {
			if bound == nil {
				bound = targets
			}
			return bound, nil
		},
	}
	if _, err := migration.LoadCatalog(custody.BuilderStateCatalogPath); err == nil {
		t.Fatal("state catalog accepted as agent trust")
	}
	for _, name := range []string{"agent", "member-owned", "wrong-pin", "wrong-family", "unexpected-default", "retirement-lost"} {
		sub, err := tx.Begin(ctx)
		check(err)
		claim, agent := custody, catalog
		switch name {
		case "agent":
			sql("UPDATE " + schema + ".schema_meta SET role='agent',agent_id='octogee-alice-coach'")
			sql("UPDATE " + schema + ".openclaw_schema_meta SET store='agent'")
		case "member-owned":
			// Discovery includes legacy child roles. Membership alone cannot
			// substitute for the direct builder owner of a state database.
			child := gateway.login()
			sql("GRANT " + owner + " TO " + child)
			// The non-superuser CI role must be allowed to assign this
			// deliberately invalid owner inside the rolled-back savepoint.
			sql("GRANT " + child + " TO CURRENT_USER WITH SET TRUE")
			sql("ALTER SCHEMA " + schema + " OWNER TO " + child)
			claim.AssertStopped = func([]migration.ErasureTarget) ([]string, error) { return nil, nil }
		case "wrong-pin":
			agent.SourceSHA = "1234567890123456789012345678901234567890"
		case "wrong-family":
			claim.BuilderStateCatalogPath = "../../../../core/src/agent-store-routines.json"
		case "unexpected-default":
			sql("ALTER TABLE " + schema + ".acp_replay_events ALTER COLUMN estimated_bytes SET DEFAULT 999")
		case "retirement-lost":
			claim.AssertStopped = func([]migration.ErasureTarget) ([]string, error) { return nil, errors.New("retirement lost") }
		}
		err = agent.EraseBoundSchemas(ctx, sub, claim)
		if name == "member-owned" && (err == nil || err.Error() != "invalid builder state erasure owner") {
			t.Fatalf("member ownership check: %v", err)
		}
		if err == nil || (name == "agent" || name == "unexpected-default") && err.Error() != "unknown native schema expression" {
			t.Fatalf("%s: unexpected erasure result: %v", name, err)
		}
		check(sub.Rollback(ctx))
		bound = nil
	}
	for range 2 {
		check(catalog.EraseBoundSchemas(ctx, tx, custody))
		var gone bool
		check(tx.QueryRow(ctx, "SELECT to_regnamespace($1) IS NULL", schema).Scan(&gone))
		if !gone {
			t.Fatal("state schema remains")
		}
	}
}

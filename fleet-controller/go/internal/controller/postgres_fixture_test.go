package controller

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

// Building a schema runs every migration, so a finished test hands its schema to the next one.
var fixtureSchemas struct {
	sync.Mutex
	idle []fixtureSchema
}

type fixtureSchema struct{ name, definition string }

func TestMain(m *testing.M) {
	code := m.Run()
	if err := dropFixtureSchemas(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	os.Exit(code)
}

func dropFixtureSchemas() error {
	if len(fixtureSchemas.idle) == 0 {
		return nil
	}
	pool, err := openFixturePool(context.Background())
	if err != nil {
		return err
	}
	defer pool.Close()
	for _, schema := range fixtureSchemas.idle {
		if _, err := pool.Exec(context.Background(), "DROP SCHEMA "+schema.name+" CASCADE"); err != nil {
			return err
		}
	}
	return nil
}

func openFixturePool(ctx context.Context) (*pgxpool.Pool, error) {
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")})
	if err != nil {
		return nil, err
	}
	return platformstate.NewPool(ctx, settings, "go-fleet-test")
}

func testDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	return dsn
}

// testStore gives the test an empty migrated schema to itself.
func testStore(t *testing.T) *platformstate.Store {
	t.Helper()
	db, _, _ := testDatabase(t)
	return db
}

// testDatabase is testStore for a test that also runs its own SQL. The pool is closed before
// another test gets the schema, so nothing this test left running can write to it.
func testDatabase(t *testing.T) (*platformstate.Store, *pgxpool.Pool, string) {
	t.Helper()
	testDSN(t)
	pool, err := openFixturePool(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	schema, err := takeFixtureSchema(t.Context(), pool)
	t.Cleanup(func() {
		ctx := context.Background()
		definition, err := "", error(nil)
		if !t.Failed() {
			definition, err = fixtureSchemaDefinition(ctx, pool, schema.name)
		}
		reusable := definition != "" && definition == schema.definition
		if !reusable && err == nil {
			_, err = pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema.name+" CASCADE")
		}
		pool.Close()
		if err != nil {
			t.Error(err)
		}
		if reusable {
			fixtureSchemas.Lock()
			defer fixtureSchemas.Unlock()
			fixtureSchemas.idle = append(fixtureSchemas.idle, schema)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	return platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema.name}), pool, schema.name
}

func takeFixtureSchema(ctx context.Context, pool *pgxpool.Pool) (fixtureSchema, error) {
	fixtureSchemas.Lock()
	if last := len(fixtureSchemas.idle) - 1; last >= 0 {
		schema := fixtureSchemas.idle[last]
		fixtureSchemas.idle = fixtureSchemas.idle[:last]
		fixtureSchemas.Unlock()
		return schema, emptyFixtureSchema(ctx, pool, schema.name)
	}
	fixtureSchemas.Unlock()
	schema := fixtureSchema{name: "go_fleet_" + fixtureSuffix()}
	_, err := platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema.name, DeploymentTargetID: "fleet-fixture"})
	if err == nil {
		schema.definition, err = fixtureSchemaDefinition(ctx, pool, schema.name)
	}
	return schema, err
}

// emptyFixtureSchema restores what Migrate leaves behind: no rows outside its own two tables and unused sequences.
func emptyFixtureSchema(ctx context.Context, pool *pgxpool.Pool, schema string) error {
	var tables string
	if err := pool.QueryRow(ctx, `SELECT string_agg(format('%I.%I', schemaname, tablename), ', ') FROM pg_tables
		WHERE schemaname = $1 AND tablename NOT IN ('platform_state_migrations', 'platform_deployment_target')`, schema).Scan(&tables); err != nil {
		return err
	}
	if _, err := pool.Exec(ctx, "TRUNCATE "+tables); err != nil {
		return err
	}
	_, err := pool.Exec(ctx, `SELECT setval(format('%I.%I', schemaname, sequencename)::regclass, start_value, false) FROM pg_sequences WHERE schemaname = $1`, schema)
	return err
}

// fixtureSchemaDefinition changes when a test alters an object of the schema, its rights, or a row that emptying the schema keeps.
func fixtureSchemaDefinition(ctx context.Context, pool *pgxpool.Pool, schema string) (string, error) {
	var definition string
	err := pool.QueryRow(ctx, strings.ReplaceAll(`WITH relation AS (SELECT * FROM pg_class WHERE relnamespace = $1::regnamespace)
		SELECT md5(string_agg(part, E'\n' ORDER BY part)) FROM (
			SELECT concat_ws(' ', nspowner, nspacl) FROM pg_namespace WHERE oid = $1::regnamespace
			UNION ALL SELECT concat_ws(' ', relkind, relname, relowner, relacl, relrowsecurity, reloptions) FROM relation
			UNION ALL SELECT concat_ws(' ', relname, attnum, attname, atttypid, attnotnull, attacl, pg_get_expr(adbin, adrelid))
				FROM relation JOIN pg_attribute ON attrelid = relation.oid LEFT JOIN pg_attrdef ON adrelid = attrelid AND adnum = attnum WHERE attnum > 0
			UNION ALL SELECT concat_ws(' ', relname, conname, convalidated, pg_get_constraintdef(pg_constraint.oid)) FROM relation JOIN pg_constraint ON conrelid = relation.oid
			UNION ALL SELECT concat_ws(' ', relname, tgname, tgenabled) FROM relation JOIN pg_trigger ON tgrelid = relation.oid WHERE NOT tgisinternal
			UNION ALL SELECT concat_ws(' ', proname, prosrc) FROM pg_proc WHERE pronamespace = $1::regnamespace
			UNION ALL SELECT migration::text FROM SCHEMA.platform_state_migrations migration
			UNION ALL SELECT target::text FROM SCHEMA.platform_deployment_target target
		) parts(part)`, "SCHEMA", schema), schema).Scan(&definition)
	return definition, err
}

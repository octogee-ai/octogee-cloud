package internalroutes

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strconv"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
)

// The server allows 100 connections and is shared with other test packages. Tests
// hold a transaction while others wait for it and a further connection watches, so
// the pool allows five connections for every test that can run at once.
const (
	maxParallelFixtures   = 8
	maxFixtureConnections = 5 * maxParallelFixtures
)

// Building a schema runs every migration, so a finished test hands its schema to the next one.
var fixtureSchemas struct {
	sync.Mutex
	idle []fixtureSchema
}

type fixtureSchema struct{ name, definition string }

var openFixturePool = sync.OnceValues(func() (*pgxpool.Pool, error) {
	settings, err := platformstate.SettingsFromOS()
	if err != nil {
		return nil, err
	}
	settings.PoolMax = maxFixtureConnections
	return platformstate.NewPool(context.Background(), settings, "go-internalroutes-test")
})

func TestMain(m *testing.M) {
	flag.Parse()
	parallel := flag.Lookup("test.parallel").Value
	if n, err := strconv.Atoi(parallel.String()); err == nil && n > maxParallelFixtures {
		if err := parallel.Set(strconv.Itoa(maxParallelFixtures)); err != nil {
			panic(err)
		}
	}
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
	pool, err := openFixturePool()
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

// takeFixtureSchema returns an empty migrated schema that no running test uses.
func takeFixtureSchema(ctx context.Context, pool *pgxpool.Pool) (fixtureSchema, error) {
	fixtureSchemas.Lock()
	if last := len(fixtureSchemas.idle) - 1; last >= 0 {
		schema := fixtureSchemas.idle[last]
		fixtureSchemas.idle = fixtureSchemas.idle[:last]
		fixtureSchemas.Unlock()
		return schema, emptyFixtureSchema(ctx, pool, schema.name)
	}
	fixtureSchemas.Unlock()
	schema := fixtureSchema{name: randomPlatformID("internalroutes_test_")}
	_, err := platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema.name, DeploymentTargetID: "go-ci-target"})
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

// fixtureSchemaDefinition changes when a test alters a relation, column, constraint, trigger or function.
func fixtureSchemaDefinition(ctx context.Context, pool *pgxpool.Pool, schema string) (string, error) {
	var definition string
	err := pool.QueryRow(ctx, `WITH relation AS (SELECT c.oid, c.relname, c.relkind FROM pg_class c WHERE c.relnamespace = $1::regnamespace)
		SELECT md5(string_agg(part, E'\n' ORDER BY part)) FROM (
			SELECT concat_ws(' ', relkind, relname) FROM relation
			UNION ALL SELECT concat_ws(' ', relname, attnum, attname, atttypid, attnotnull, pg_get_expr(adbin, adrelid))
				FROM relation JOIN pg_attribute ON attrelid = relation.oid LEFT JOIN pg_attrdef ON adrelid = attrelid AND adnum = attnum WHERE attnum > 0
			UNION ALL SELECT concat_ws(' ', relname, conname, convalidated, pg_get_constraintdef(pg_constraint.oid)) FROM relation JOIN pg_constraint ON conrelid = relation.oid
			UNION ALL SELECT concat_ws(' ', relname, tgname, tgenabled) FROM relation JOIN pg_trigger ON tgrelid = relation.oid WHERE NOT tgisinternal
			UNION ALL SELECT concat_ws(' ', proname, prosrc) FROM pg_proc WHERE pronamespace = $1::regnamespace
		) parts(part)`, schema).Scan(&definition)
	return definition, err
}

// postgresStore gives the test an empty migrated schema to itself and marks the test parallel.
func postgresStore(t *testing.T) *platformstate.Store {
	t.Helper()
	requirePostgres(t)
	t.Parallel()
	return serialPostgresStore(t)
}

// withAndWithoutEncryptor runs exercise on a store that holds a key and on one that holds none.
func withAndWithoutEncryptor(t *testing.T, exercise func(*testing.T, *platformstate.Store)) {
	t.Run("encryptor", func(t *testing.T) { exercise(t, postgresStore(t)) })
	t.Run("no encryptor", func(t *testing.T) {
		db := postgresStore(t)
		exercise(t, platformstate.NewStore(platformstate.StoreOptions{Pool: db.Pool(), Schema: db.Schema()}))
	})
}

func requirePostgres(t *testing.T) {
	t.Helper()
	if os.Getenv("OCTOGEE_TEST_POSTGRES_DSN") == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
}

func fixtureEncryptor(t *testing.T) secretstore.Encryptor {
	t.Helper()
	encryptor, err := secretstore.NewRootKeyEncryptor("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=")
	if err != nil {
		t.Fatal(err)
	}
	return encryptor
}

// serialPostgresStore is postgresStore for a test that also changes the process, such as its environment.
func serialPostgresStore(t *testing.T) *platformstate.Store {
	t.Helper()
	requirePostgres(t)
	must := mustSucceed(t)
	pool, err := openFixturePool()
	must(err)
	schema, err := takeFixtureSchema(t.Context(), pool)
	t.Cleanup(func() {
		ctx := context.Background()
		if !t.Failed() {
			definition, err := fixtureSchemaDefinition(ctx, pool, schema.name)
			if err != nil {
				t.Error(err)
			} else if definition == schema.definition {
				fixtureSchemas.Lock()
				defer fixtureSchemas.Unlock()
				fixtureSchemas.idle = append(fixtureSchemas.idle, schema)
				return
			}
		}
		if _, err := pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema.name+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	must(err)
	return platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema.name, Encryptor: fixtureEncryptor(t)})
}

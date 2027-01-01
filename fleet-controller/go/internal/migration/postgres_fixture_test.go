package migration

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

// The tests of moves and cutovers run one at a time and change only rows, so they share one migrated schema.
var sharedFixtureSchema string

func TestMain(m *testing.M) {
	code := m.Run()
	if sharedFixtureSchema != "" {
		if err := dropSharedFixtureSchema(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			code = 1
		}
	}
	os.Exit(code)
}

func dropSharedFixtureSchema() error {
	pool, err := openFixturePool()
	if err != nil {
		return err
	}
	defer pool.Close()
	_, err = pool.Exec(context.Background(), "DROP SCHEMA "+sharedFixtureSchema+" CASCADE")
	return err
}

func openFixturePool() (*pgxpool.Pool, error) {
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")})
	if err != nil {
		return nil, err
	}
	return platformstate.NewPool(context.Background(), settings, "go-fleet-migration-test")
}

// fixtureDatabase gives the test an empty migrated schema.
func fixtureDatabase(t *testing.T) (*platformstate.Store, *pgxpool.Pool, string) {
	t.Helper()
	if os.Getenv("OCTOGEE_TEST_POSTGRES_DSN") == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	pool, err := openFixturePool()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	ctx := context.Background()
	if sharedFixtureSchema == "" {
		schema := fmt.Sprintf("go_migration_%d", time.Now().UnixNano())
		if _, err := platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"}); err != nil {
			t.Fatal(err)
		}
		sharedFixtureSchema = schema
	} else if err := emptyFixtureSchema(ctx, pool, sharedFixtureSchema); err != nil {
		t.Fatal(err)
	}
	return platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: sharedFixtureSchema}), pool, sharedFixtureSchema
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

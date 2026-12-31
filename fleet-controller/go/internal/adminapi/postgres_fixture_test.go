package adminapi

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

// The server allows 100 connections and is shared with other test packages. Tests
// that hold a transaction while they use a second connection must not starve each
// other, so the pool allows four connections for every test that can run at once.
const (
	maxParallelFixtures   = 8
	maxFixtureConnections = 4 * maxParallelFixtures
)

var fixtureSchemas atomic.Int64

var openFixturePool = sync.OnceValues(func() (*pgxpool.Pool, error) {
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")})
	if err != nil {
		return nil, err
	}
	settings.PoolMax = maxFixtureConnections
	return platformstate.NewPool(context.Background(), settings, "fleet-admin-contract")
})

func TestMain(m *testing.M) {
	flag.Parse()
	parallel := flag.Lookup("test.parallel").Value
	if n, err := strconv.Atoi(parallel.String()); err == nil && n > maxParallelFixtures {
		if err := parallel.Set(strconv.Itoa(maxParallelFixtures)); err != nil {
			panic(err)
		}
	}
	os.Exit(m.Run())
}

// postgresStore gives the test an empty migrated schema of its own and marks the test parallel.
func postgresStore(t *testing.T) *platformstate.Store {
	t.Helper()
	if os.Getenv("OCTOGEE_TEST_POSTGRES_DSN") == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	t.Parallel()
	pool, err := openFixturePool()
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("admin_contract_%d_%d", time.Now().UnixNano(), fixtureSchemas.Add(1))
	if _, err := platformstate.Migrate(t.Context(), pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "admin-fixture"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	return platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
}

// postgresAdminFixture is a postgresStore that already holds the platform administrator u1.
func postgresAdminFixture(t *testing.T) *platformstate.Store {
	t.Helper()
	db, ctx := postgresStore(t), t.Context()
	for _, err := range []error{
		db.Users.Admit(ctx, "u1", platformstate.AdmitUserInput{Slug: "alice", CreatedAt: 1000, ProvisioningStartedAt: 1000}),
		db.UserAccounts.Create(ctx, platformstate.UserAccountRecord{UID: "u1", Name: "alice", Email: "alice@example.test", CreatedAt: 1000}),
		db.Users.Patch(ctx, "u1", map[string]any{"role": "admin"}, nil),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	return db
}

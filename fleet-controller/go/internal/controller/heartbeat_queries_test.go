package controller

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/heartbeat"
)

type queryCounter struct{ n atomic.Int64 }

func (c *queryCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.n.Add(1)
	return ctx
}

func (c *queryCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestPostgresHeartbeatTickQueriesDoNotGrowWithGateways(t *testing.T) {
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
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	check(err)
	cfg, err := settings.PoolConfig("go-fleet-heartbeat-test")
	check(err)
	queries := &queryCounter{}
	cfg.ConnConfig.Tracer = queries
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	check(err)
	defer pool.Close()
	schema := fmt.Sprintf("go_fleet_hb_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})

	ids := []string{"shared-a", "shared-b", "shared-c", "shared-d"}
	assigned := map[string][]string{}
	for i, id := range ids {
		check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
		check(db.FleetRegistry.Create(ctx, initialRegistry(id, 1)))
		for j := range i + 1 {
			uid, slug := fmt.Sprintf("uid-%d-%d", i, j), fmt.Sprintf("user-%d-%d", i, j)
			check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
			check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "test.assign"}, func(tx *platformstate.Store) error {
				if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: id, UID: uid, Slug: slug, Source: "onboarding", State: "serving", Epoch: 1, CreatedAt: 1, UpdatedAt: 1}); err != nil {
					return err
				}
				return tx.Users.Patch(ctx, uid, map[string]any{"slug": slug, "gateway": map[string]any{"gatewayId": id}}, nil)
			}))
			assigned[id] = append(assigned[id], slug)
		}
	}

	d := deploymentReconciler{store: db, namespace: "fixture", now: time.Now}
	deps := d.heartbeatDeps(nil)
	deps.FetchFleetState = func(_ context.Context, id string) (*heartbeat.GatewayFleetState, error) {
		return &heartbeat.GatewayFleetState{Status: "ready", Users: append([]string{"stranger"}, assigned[id]...)}, nil
	}
	listAll := deps.ListGatewayIDs
	polled := len(ids)
	deps.ListGatewayIDs = func(ctx context.Context) ([]string, error) {
		all, err := listAll(ctx)
		if err != nil {
			return nil, err
		}
		slices.Sort(all)
		return all[:polled], nil
	}
	poller := heartbeat.NewPoller(deps)
	tickQueries := func(gateways int) int64 {
		polled = gateways
		check(poller.PollOnce(ctx))
		poller.WaitBackgroundEvictions()
		before := queries.n.Load()
		check(poller.PollOnce(ctx))
		poller.WaitBackgroundEvictions()
		return queries.n.Load() - before
	}

	one, all := tickQueries(1), tickQueries(len(ids))
	if one != all {
		t.Fatalf("an idle heartbeat tick issued %d queries for one gateway and %d for %d gateways", one, all, len(ids))
	}
	for _, id := range ids {
		rt, err := db.FleetRegistry.Get(ctx, id)
		check(err)
		var mounted []string
		for _, s := range rt.Heartbeat["mountedCustomers"].([]any) {
			mounted = append(mounted, s.(string))
		}
		if !slices.Equal(mounted, assigned[id]) {
			t.Fatalf("%s heartbeat mounted %v, want %v", id, mounted, assigned[id])
		}
	}
}

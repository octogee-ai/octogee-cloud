package controller

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

func TestPostgresStoreRightsChangesWaitForEachOther(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	catalog, err := migration.LoadCatalog("../../../../core/src/agent-store-routines.json")
	if err != nil {
		t.Fatal(err)
	}
	current := func() error { return nil }
	issue := func(ctx context.Context, tx pgx.Tx, s gatewayStore) error {
		return s.issue(ctx, tx, "fixture", current)
	}
	revoke := func(ctx context.Context, tx pgx.Tx, s gatewayStore) error { return s.revoke(ctx, tx, current) }
	erase := func(ctx context.Context, tx pgx.Tx, s gatewayStore) error {
		return catalog.EraseBoundSchemas(ctx, tx, migration.ErasureCustody{
			UID: s.uid, Slug: s.uid, Owner: s.binding().Owner, AssertCurrent: current,
			AssertStopped: func([]migration.ErasureTarget) ([]string, error) { return nil, errors.New("the account has no store") },
			Bind:          func(targets []migration.ErasureTarget) ([]migration.ErasureTarget, error) { return targets, nil },
		})
	}
	type change struct {
		shared bool
		before []func(context.Context, pgx.Tx, gatewayStore) error
		run    func(context.Context, pgx.Tx, gatewayStore) error
	}
	created := change{shared: true, run: issue}
	retired := change{shared: true, run: revoke}
	retired.before = append(retired.before, issue)
	erased := change{run: erase}
	erased.before = append(erased.before, issue, revoke)

	for name, tc := range map[string]struct{ first, second change }{
		"a gateway is created while another retires":             {retired, created},
		"a gateway retires while another is created":             {created, retired},
		"two gateways retire":                                    {retired, retired},
		"a gateway is created while an account is erased":        {erased, created},
		"an account is erased while a gateway is created":        {created, erased},
		"an account is erased while another account is erased":   {erased, erased},
		"a gateway retires while an unrelated account is erased": {erased, retired},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			connect := func() *pgx.Conn {
				conn, err := connectAgentStore(ctx, dsn)
				check(err)
				t.Cleanup(func() { _ = conn.Close(context.Background()) })
				return conn
			}
			watcher, one, two := connect(), connect(), connect()
			store := func(c change) gatewayStore {
				suffix := fixtureSuffix()
				s := gatewayStore{id: "rights-" + suffix, scope: watcher.Config().Database, owner: "shared"}
				if !c.shared {
					s.uid = "rights-" + suffix
					s.owner = "builder:" + s.uid
				}
				t.Cleanup(func() {
					ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
					defer cancel()
					if err := dropStoreRoles(ctx, watcher, s.login(), s.binding().Owner); err != nil {
						t.Error(err)
					}
				})
				for _, step := range c.before {
					check(pgx.BeginFunc(ctx, watcher, func(tx pgx.Tx) error { return step(ctx, tx, s) }))
				}
				return s
			}
			first, second := store(tc.first), store(tc.second)

			open, err := one.Begin(ctx)
			check(err)
			defer open.Rollback(context.Background())
			check(tc.first.run(ctx, open, first))
			done, finished := make(chan error, 1), make(chan struct{})
			defer func() { cancel(); <-finished }()
			go func() {
				defer close(finished)
				done <- pgx.BeginFunc(ctx, two, func(tx pgx.Tx) error { return tc.second.run(ctx, tx, second) })
			}()
			for waiting := false; !waiting; {
				select {
				case err := <-done:
					t.Fatalf("the second change did not overlap the first: %v", err)
				case <-time.After(10 * time.Millisecond):
				}
				check(watcher.QueryRow(ctx, "SELECT $2::int = ANY(pg_blocking_pids($1::int))", two.PgConn().PID(), one.PgConn().PID()).Scan(&waiting))
			}
			check(open.Commit(ctx))
			check(<-done)
		})
	}
}

func dropStoreRoles(ctx context.Context, db *pgx.Conn, roles ...string) error {
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if err := migration.LockSharedCatalog(ctx, tx); err != nil {
			return err
		}
		database := pgx.Identifier{db.Config().Database}.Sanitize()
		for _, name := range roles {
			var exists bool
			if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM pg_roles WHERE rolname=$1)", name).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				continue
			}
			role := pgx.Identifier{name}.Sanitize()
			if _, err := tx.Exec(ctx, "REVOKE ALL ON DATABASE "+database+" FROM "+role+"; DROP ROLE "+role); err != nil {
				return err
			}
		}
		return nil
	})
}

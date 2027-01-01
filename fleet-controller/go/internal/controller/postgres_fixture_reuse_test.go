package controller

import (
	"strings"
	"testing"
)

func TestPostgresFixtureDropsAChangedSchema(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		change            string
		reusable, unknown bool
	}{
		"rows only":          {change: "INSERT INTO fixtures.users (uid) VALUES ('fixture')", reusable: true},
		"enum type":          {change: "CREATE TYPE fixtures.fixture AS ENUM ('a')"},
		"policy":             {change: "CREATE POLICY fixture ON fixtures.users"},
		"no migration table": {change: "ALTER TABLE fixtures.platform_state_migrations RENAME TO moved", unknown: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			testDSN(t)
			pool, err := openFixturePool(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer pool.Close()
			schema, err := takeFixtureSchema(ctx, pool)
			defer func() {
				if _, err := pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema.name+" CASCADE"); err != nil {
					t.Error(err)
				}
			}()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, strings.ReplaceAll(c.change, "fixtures", schema.name)); err != nil {
				t.Fatal(err)
			}
			reusable, err := retireFixtureSchema(ctx, pool, schema, false)
			if reusable != c.reusable || (err != nil) != c.unknown {
				t.Errorf("reusable = %t, error %v", reusable, err)
			}
			var kept bool
			if err := pool.QueryRow(ctx, "SELECT to_regnamespace($1) IS NOT NULL", schema.name).Scan(&kept); err != nil {
				t.Fatal(err)
			}
			if kept != c.reusable {
				t.Errorf("schema kept = %t, want %t", kept, c.reusable)
			}
		})
	}
}

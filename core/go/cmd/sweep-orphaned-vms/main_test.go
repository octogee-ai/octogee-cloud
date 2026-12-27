package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/octogee-ai/octogee-cloud/core/go/internal/operator"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestScope(t *testing.T) {
	for _, args := range [][]string{nil, {"--env=staging"}, {"--env=test", "--env=prod"}, {"--env=test", "--force"}} {
		if _, _, err := parse(args); err == nil {
			t.Errorf("accepted %q", args)
		}
	}
	for _, raw := range []string{
		`{"name":"octogee-computer-test-a","zone":"zones/west","status":"TERMINATED"}`,
		`{"id":"1","name":"octogee-computer-prod-a","zone":"zones/west","status":"TERMINATED"}`,
		`{"id":"1","name":"octogee-computer-test-a","zone":"zones/west","status":"RUNNING"}`,
	} {
		if _, err := decode([]byte(raw), "octogee-computer-test-"); err == nil {
			t.Error("accepted invalid or out-of-scope VM", raw)
		}
	}
}

func TestPostgresSweep(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OCTOGEE_TEST_POSTGRES_DSN"))
	if dsn == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	must(err)
	pool, err := platformstate.NewPool(ctx, settings, "sweep-test")
	must(err)
	defer pool.Close()
	schema := "sweep_" + strings.ToLower(rand.Text())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fixture"})
	must(err)
	defer pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	for _, uid := range []string{"parked", "owner"} {
		must(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	}
	_, err = pool.Exec(ctx, `UPDATE `+schema+`.users SET computer='{"instanceId":"111"}' WHERE uid='parked'`)
	must(err)
	_, err = pool.Exec(ctx, `UPDATE `+schema+`.users SET computer='{"instanceId":"111"}' WHERE uid='owner'`)
	var duplicate *pgconn.PgError
	if !errors.As(err, &duplicate) || duplicate.Code != "23505" {
		t.Fatalf("expected unique computer claim, got %v", err)
	}
	_, err = pool.Exec(ctx, `INSERT INTO `+schema+`.fleet_registry(gateway_id,release,lifecycle,created_at,runtime,helm,heartbeat,last_error,vm)
 VALUES ('test-gateway',1,'serving',1,'gce-vm','{}','{"status":"ready","lastHeartbeatAt":1,"mountedCustomers":[]}','{}','{"instanceId":"222","status":"TERMINATED"}')`)
	must(err)

	dir := t.TempDir()
	script := `#!/bin/sh
set -eu
case "$3" in
 list) echo '[
 {"id":"111","name":"octogee-computer-test-a","zone":"zones/west","status":"TERMINATED"},
 {"id":"222","name":"octogee-computer-test-b","zone":"zones/west","status":"TERMINATED"},
 {"id":"333","name":"octogee-computer-test-c","zone":"zones/west","status":"TERMINATED","metadata":{"items":[{"key":"octogee-owner-uid","value":"owner"}]}},
 {"id":"444","name":"octogee-computer-test-d","zone":"zones/west","status":"TERMINATED","metadata":{"items":[{"key":"octogee-owner-uid","value":"gone"}]}}
 ]';;
 describe) echo "{\"id\":\"$CURRENT\",\"name\":\"$4\",\"zone\":\"zones/west\",\"status\":\"TERMINATED\",\"metadata\":{\"items\":[{\"key\":\"octogee-owner-uid\",\"value\":\"gone\"}]}}";;
 delete) echo "$*" >> "$DELETES";;
 *) exit 1;;
esac`
	must(os.WriteFile(filepath.Join(dir, "gcloud"), []byte(script), 0700))
	t.Setenv("PATH", dir)
	log := filepath.Join(dir, "deletes")
	t.Setenv("DELETES", log)
	target := operator.Deployment{ID: "fixture", Environment: "test", Project: "example"}
	var out bytes.Buffer
	must(sweep(ctx, db, target, false, &out))
	for _, reason := range []string{"parked", "gateway", "owner-active", "owner-gone"} {
		if !strings.Contains(out.String(), reason) {
			t.Fatal(out.String())
		}
	}
	t.Setenv("CURRENT", "555")
	if err := sweep(ctx, db, target, true, &out); err == nil {
		t.Fatal("ignored replaced VM")
	}
	if _, err = os.Stat(log); !os.IsNotExist(err) {
		t.Fatal("deleted during preview or replacement")
	}
	t.Setenv("CURRENT", "444")
	must(db.WithVMClaim(ctx, target.Project, "west", "octogee-computer-test-d", func(ctx context.Context, _ *platformstate.Store) error {
		if err := sweep(ctx, db, target, true, &out); !errors.Is(err, platformstate.ErrVMClaimed) {
			t.Errorf("sweep during replacement: %v", err)
		}
		return nil
	}))
	if _, err = os.Stat(log); !os.IsNotExist(err) {
		t.Fatal("deleted a claimed VM")
	}
	must(sweep(ctx, db, target, true, &out))
	raw, err := os.ReadFile(log)
	must(err)
	if string(raw) != "compute instances delete octogee-computer-test-d --zone=west --project=example --quiet\n" {
		t.Fatalf("wrong delete: %s", raw)
	}
}

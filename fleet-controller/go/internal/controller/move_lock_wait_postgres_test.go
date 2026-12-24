package controller

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

func TestPostgresMoveWaitsForAnotherMoveOnTheSameGateways(t *testing.T) {
	t.Parallel()
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	const lockWait = 200 * time.Millisecond
	target := isolatedPod("dst", "10.0.0.2")

	type fixture struct {
		*isolatedActivation
		d      *deploymentReconciler
		sm     migration.SharedMove
		other  *pgx.Conn
		schema string
	}
	setup := func(t *testing.T, n int) *fixture {
		db, closeStore := openWakeTestStore(t)
		t.Cleanup(closeStore)
		ctx := t.Context()
		check := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		suffix := fixtureSuffix()
		from, to := "shared-a"+suffix, "shared-b"+suffix
		artifact := map[string]any{"imageRepository": "registry/gateway", "imageTag": "build"}
		boot := deploymentReconciler{store: db, now: time.Now}
		for _, id := range []string{from, to} {
			check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 100, "createdBy": "fixture", "updatedAt": 100, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
			check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 100, CreatedBy: "fixture", Payload: artifact, PayloadHash: helm.CanonicalFingerprint(artifact)}))
			root, err := db.Gateways.GetRoot(ctx, id)
			check(err)
			replicas := 1
			opts := helm.UpsertInstanceOpts{GatewayID: id, ImageTag: "build", ImageRepository: "registry/gateway", Replicas: &replicas}
			check(boot.recordDeployment(ctx, *root, opts, false))
			check(boot.recordDeployment(ctx, *root, opts, true))
		}
		f := &fixture{isolatedActivation: newMoveBetween(t, db, n, from, to)}
		f.schema = "agent_wait_" + suffix
		storeID := fmt.Sprintf("12345678-1234-1234-1234-%012d", n)
		agent := "octogee-" + f.slug + "-coach"
		check(db.AgentStores.Put(ctx, f.uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: agent, GatewayID: &f.from, AssignmentEpoch: &f.epoch, StoreID: storeID, Schema: f.schema, RecordedAt: 100}))

		connect := func() *pgx.Conn {
			conn, err := connectAgentStore(ctx, dsn)
			check(err)
			t.Cleanup(func() { _ = conn.Close(context.Background()) })
			return conn
		}
		admin := connect()
		source := gatewayStore{id: from, scope: admin.Config().Database, owner: "shared"}
		destination := gatewayStore{id: to, scope: source.scope, owner: "shared"}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, err := admin.Exec(ctx, "DROP SCHEMA IF EXISTS "+f.schema+" CASCADE"); err != nil {
				t.Error(err)
			}
			for _, s := range []gatewayStore{source, destination} {
				if err := dropStoreRoles(ctx, admin, s.login(), s.binding().Owner); err != nil {
					t.Error(err)
				}
			}
		})
		check(pgx.BeginFunc(ctx, admin, func(tx pgx.Tx) error {
			for _, s := range []gatewayStore{source, destination} {
				if err := s.issue(ctx, tx, "fixture", func() error { return nil }); err != nil {
					return err
				}
			}
			_, err := tx.Exec(ctx, "SET LOCAL ROLE "+source.binding().Owner+
				"; CREATE SCHEMA "+f.schema+
				"; CREATE TABLE "+f.schema+".schema_meta (meta_key text,role text,agent_id text)"+
				"; INSERT INTO "+f.schema+".schema_meta VALUES ('primary','agent','"+agent+"')"+
				"; CREATE TABLE "+f.schema+".openclaw_schema_meta (store text,store_id text)"+
				"; INSERT INTO "+f.schema+".openclaw_schema_meta VALUES ('agent','"+storeID+"')")
			return err
		}))
		f.other = connect()
		f.d = &deploymentReconciler{store: db, now: f.now, routinesDir: "../../../../core/src", rehearsalLockWait: lockWait,
			env: map[string]string{"OPENCLAW_AGENT_STORE_ADMIN_DSN": dsn, "OPENCLAW_AGENT_STORE_DSN": dsn}}
		f.sm = f.move("fleet", target)
		f.sm.Worker.PrepareStores = f.d.prepareStores
		f.sm.Preflight = f.d.rehearseStores
		return f
	}
	hold := func(t *testing.T, f *fixture, sql string, args ...any) pgx.Tx {
		t.Helper()
		tx, err := f.other.Begin(t.Context())
		f.check(err)
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		_, err = tx.Exec(t.Context(), sql, args...)
		f.check(err)
		return tx
	}
	holdGateway := func(t *testing.T, f *fixture) pgx.Tx {
		return hold(t, f, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "octogee-agent-store-credentials:gateway:"+f.from)
	}
	step := func(op platformstate.OperationRecord) (string, string) {
		last := op.Steps[len(op.Steps)-1].(map[string]any)
		return textField(last, "name"), textField(last, "status")
	}

	finishesAfter := func(t *testing.T, f *fixture, holder pgx.Tx) {
		t.Helper()
		op := f.load()
		if name, status := step(op); op.Status != "running" || name != "remove-schedules" || status != "running" {
			t.Fatal("the wait ended the move", op.Status, name, status)
		}
		f.check(holder.Rollback(t.Context()))
		f.clock = f.clock.Add(time.Minute)
		f.check(f.tick(f.d, f.sm))
		if op := f.load(); op.Status != "succeeded" || f.sends["restore@10.0.0.1"] != 0 {
			t.Fatal("the move did not finish", op.Status, op.Steps, f.sends)
		}
		if gw, ok := f.served(); !ok || gw != f.to {
			t.Fatal("the user is not served by the target", gw)
		}
	}

	t.Run("a move that waited too long finishes once the other move is done", func(t *testing.T) {
		f := setup(t, 1)
		holder := holdGateway(t, f)
		if err := f.tick(f.d, f.sm); err == nil {
			t.Fatal("the move did not wait for the gateway lock")
		}
		finishesAfter(t, f, holder)
	})

	t.Run("a move whose wait was cancelled in the database finishes once the other move is done", func(t *testing.T) {
		f := setup(t, 4)
		f.d.rehearsalLockWait = 30 * time.Second
		holder := holdGateway(t, f)
		ctx, stop := context.WithTimeout(t.Context(), 20*time.Second)
		defer stop()
		cancelled := make(chan error, 1)
		go func() {
			for {
				var n int
				err := holder.QueryRow(ctx, "SELECT count(*) FILTER (WHERE pg_cancel_backend(pid)) FROM pg_locks WHERE NOT granted AND pg_backend_pid() = ANY(pg_blocking_pids(pid))").Scan(&n)
				if err != nil || n > 0 {
					cancelled <- err
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
		}()
		if err := f.tick(f.d, f.sm); err == nil {
			t.Fatal("the move did not wait for the gateway lock")
		}
		f.check(<-cancelled)
		finishesAfter(t, f, holder)
	})

	t.Run("a move that never gets the lock is parked", func(t *testing.T) {
		f := setup(t, 2)
		holdGateway(t, f)
		f.parkWithoutResume(t, f.d, f.sm)
		if name, status := step(f.load()); name != "remove-schedules" || status != "running" {
			t.Fatal("the parked move left its step", name, status)
		}
	})

	t.Run("a move whose store is in use rolls back", func(t *testing.T) {
		f := setup(t, 3)
		hold(t, f, "SET LOCAL ROLE "+gatewayStore{id: f.from, scope: f.other.Config().Database, owner: "shared"}.binding().Owner+"; LOCK TABLE "+f.schema+".schema_meta IN ACCESS SHARE MODE")
		_ = f.drive(t, f.d, f.sm, time.Hour)
		if op := f.load(); op.Status != "failed" || f.sends["restore@10.0.0.1"] != 1 {
			t.Fatal("the move did not return to its source", op.Status, f.sends)
		}
		if gw, ok := f.served(); !ok || gw != f.from {
			t.Fatal("the user is not served by the source", gw)
		}
	})
}

package controller

import (
	"context"
	"errors"
	"maps"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

func testRebuiltStoreReturn(t *testing.T, db *platformstate.Store, machine *candidateMachine, rebuild *platformstate.OperationRecord, op platformstate.OperationRecord) {
	t.Helper()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	start := *rebuild.CompletedAt + 200
	d := &deploymentReconciler{store: db, vm: machine, now: func() time.Time { return time.UnixMilli(start) }, routinesDir: "../../catalogs", env: map[string]string{"OPENCLAW_AGENT_STORE_ADMIN_DSN": dsn, "OPENCLAW_AGENT_STORE_CLIENT_DSN": dsn}}
	uid, slug, from, to := *op.InputUID, textField(op.Input, "userSlug"), textField(op.Input, "fromGatewayId"), *op.GatewayID
	mig := "mig-" + op.ID
	check(db.Journal.CreateOperation(ctx, map[string]any{"id": op.ID, "kind": op.Kind, "status": "running", "createdAt": start, "startedAt": start, "createdBy": "fixture", "origin": "automatic", "gatewayId": to, "inputUid": uid, "input": op.Input, "steps": []any{map[string]any{"name": "flush-source", "status": "running", "startedAt": start}}, "schedulerHandoff": map[string]any{"migrationId": mig}, "output": map[string]any{"sharedMoveVersion": "1", "returnInstance": machine.vmID}}))
	defer func() {
		check(db.Journal.PatchOperation(ctx, op.ID, map[string]any{"status": "failed", "completedAt": start + 1}, nil))
	}()
	check(db.Users.SetFence(ctx, uid, "migration", map[string]any{"operationId": op.ID, "state": "moving", "startedAt": start}, "absent"))
	check(db.Gateways.PatchAssignment(ctx, from, uid, map[string]any{"updatedByOperationId": op.ID, "state": "quiescing", "updatedAt": start}, nil))
	check(db.ScheduleTransfers.Create(ctx, platformstate.ScheduleTransfer{UID: uid, Slug: slug, SourceGatewayID: from, TargetGatewayID: to, MigrationID: mig, SnapshotAt: start, NativeExport: map[string]any{"operationId": mig}, Records: []any{}, Skipped: []any{}}))
	current, err := db.Journal.GetOperation(ctx, op.ID)
	check(err)
	move, err := migration.ReadMoveState(ctx, db, current, false)
	check(err)
	in := move.Request
	a := in.Anchors[0]
	admin, err := connectAgentStore(ctx, dsn)
	check(err)
	defer admin.Close(ctx)
	scope := admin.Config().Database
	old := gatewayStore{id: textField(rebuild.Input, "fromGatewayId"), uid: uid, scope: scope, owner: "builder:" + uid}
	source := old
	source.id = from
	target := gatewayStore{id: to, scope: scope, owner: "shared"}
	check(pgx.BeginFunc(ctx, admin, func(tx pgx.Tx) error {
		for _, s := range []gatewayStore{old, source, target} {
			if err := s.issue(ctx, tx, "fixture", func() error { return nil }); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, "SET LOCAL ROLE "+source.binding().Owner+
			"; CREATE SCHEMA "+a.Schema+
			"; CREATE TABLE "+a.Schema+".schema_meta (meta_key text,role text,agent_id text)"+
			"; INSERT INTO "+a.Schema+".schema_meta VALUES ('primary','agent','"+a.AgentID+"')"+
			"; CREATE TABLE "+a.Schema+".openclaw_schema_meta (store text,store_id text)"+
			"; INSERT INTO "+a.Schema+".openclaw_schema_meta VALUES ('agent','"+a.StoreID+"')")
		return err
	}))
	defer func() {
		if _, err := admin.Exec(ctx, "DROP SCHEMA "+a.Schema+" CASCADE"); err != nil {
			t.Error(err)
		}
		if err := dropStoreRoles(ctx, admin, old.login(), source.login(), target.login(), source.binding().Owner, target.binding().Owner); err != nil {
			t.Error(err)
		}
	}()
	claim := func(context.Context) error { return nil }
	expect := func(retained bool, schemaOwner string) {
		t.Helper()
		var enabled, member, current, owned bool
		check(admin.QueryRow(ctx, `SELECT rolcanlogin,pg_has_role(oid,$2::name,'MEMBER'),
			pg_has_role($3::name,$2::name,'MEMBER'),(SELECT nspowner=$4::name::regrole FROM pg_namespace WHERE nspname=$5)
			FROM pg_roles WHERE rolname=$1`, old.login(), source.binding().Owner, source.login(), schemaOwner, a.Schema).Scan(&enabled, &member, &current, &owned))
		if enabled != retained || member != retained || !current || !owned {
			t.Fatalf("old login=%t membership=%t current=%t schema=%t", enabled, member, current, owned)
		}
	}
	deny := func() {
		t.Helper()
		if _, err := d.prepareStores(ctx, in, claim); err == nil {
			t.Fatal("accepted unverified predecessor")
		}
		expect(true, source.binding().Owner)
	}
	previous, err := db.FleetRegistry.Get(ctx, old.id)
	check(err)
	check(db.Journal.PatchOperation(ctx, rebuild.ID, map[string]any{"schedulerHandoffReleased": false}, nil))
	deny()
	check(db.Journal.PatchOperation(ctx, rebuild.ID, map[string]any{"schedulerHandoffReleased": true}, nil))
	home := maps.Clone(previous.VMHome)
	marker := maps.Clone(nestedMap(home, "durableRebuildRetiredHome"))
	marker["home"] = machine.home
	home["durableRebuildRetiredHome"] = marker
	check(db.FleetRegistry.Patch(ctx, old.id, map[string]any{"vmHome": home}, nil))
	deny()
	check(db.FleetRegistry.Patch(ctx, old.id, map[string]any{"vmHome": previous.VMHome}, nil))
	machine.source.Status = "RUNNING"
	deny()
	machine.source.Status = "TERMINATED"
	// Lose the original guest after initial resolution, while acquiring locks.
	originalID := machine.source.ID
	claims := 0
	_, err = d.prepareStores(ctx, in, func(context.Context) error {
		claims++
		if claims == 2 {
			machine.source.ID = "999"
		}
		return nil
	})
	machine.source.ID = originalID
	if claims != 2 || err == nil {
		t.Fatalf("replaced guest under lock: %v", err)
	}
	expect(true, source.binding().Owner)
	_, err = admin.Exec(ctx, "GRANT "+old.login()+" TO "+target.login())
	check(err)
	deny()
	_, err = admin.Exec(ctx, "REVOKE "+old.login()+" FROM "+target.login())
	check(err)
	cfg := admin.Config().Copy()
	cfg.User, cfg.Password = old.login(), "fixture"
	cfg.ConnectTimeout = 3 * time.Second
	for _, openAt := range []int{1, 3} {
		var active *pgx.Conn
		calls := 0
		_, err = d.prepareStores(ctx, in, func(context.Context) error {
			calls++
			if calls == openAt {
				var e error
				active, e = pgx.ConnectConfig(ctx, cfg)
				return e
			}
			return nil
		})
		if active == nil || err == nil {
			t.Fatalf("expected active predecessor session to block transfer at %d: %v", openAt, err)
		}
		check(active.Ping(ctx))
		check(active.Close(ctx))
		expect(true, source.binding().Owner)
		for deadline := time.Now().Add(3 * time.Second); ; {
			var gone bool
			check(admin.QueryRow(ctx, "SELECT NOT EXISTS(SELECT FROM pg_stat_activity WHERE usename=$1)", old.login()).Scan(&gone))
			if gone {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("predecessor session still visible")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	lost := errors.New("claim lost")
	calls := 0
	_, err = d.prepareStores(ctx, in, func(context.Context) error {
		calls++
		if calls == 3 {
			return lost
		}
		return nil
	})
	if !errors.Is(err, lost) {
		t.Fatalf("lost claim: %v", err)
	}
	expect(true, source.binding().Owner)
	check(d.rehearseStores(ctx, in, claim))
	expect(true, source.binding().Owner)
	for range 2 {
		_, err = d.prepareStores(ctx, in, claim)
		check(err)
		expect(false, target.binding().Owner)
	}
	check(db.Journal.PatchOperation(ctx, op.ID, map[string]any{"steps": []any{map[string]any{"name": "rollback:unmount-target", "status": "running", "startedAt": start + 1}}}, nil))
	check(d.revertStores(ctx, in, claim))
	expect(false, source.binding().Owner)
}

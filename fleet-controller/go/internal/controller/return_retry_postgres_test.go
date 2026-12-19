package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

// Reproduce the failure after remove-schedules. Leave the original operation
// ready for the rest of the Starter test to prove the retry all the way through
// target verification, scheduler restoration and retirement.
func testRolledBackStarterRetry(t *testing.T, db *platformstate.Store, sm migration.SharedMove, load func() platformstate.OperationRecord) {
	ctx := t.Context()
	refused := errors.New("store preflight refused")
	sm.Preflight = func(context.Context, migration.HandoffRequest, func(context.Context) error) error { return refused }
	if err := sm.Run(ctx, load()); !errors.Is(err, refused) {
		t.Fatalf("preflight: %v", err)
	}
	if err := sm.Run(ctx, load()); err != nil {
		t.Fatal(err)
	}
	op := load()
	if op.Status != "failed" || op.RolledBack == nil || !*op.RolledBack {
		t.Fatal("expected rollback")
	}
	uid := *op.InputUID
	move := adminapi.PlacementMove{UID: uid, ID: op.ID, Slug: textField(op.Input, "userSlug"), From: textField(op.Input, "fromGatewayId"), To: *op.GatewayID, Source: "builder-activation-lease"}
	enqueue := func(dry bool) error {
		_, err := move.Enqueue(ctx, db, time.Now().UnixMilli(), dry)
		return err
	}
	if enqueue(true) == nil {
		t.Fatal("retried without operator request")
	}

	srv := adminapi.NewServer(adminapi.ServerDeps{Store: db, Now: time.Now,
		Identity: adminapi.IdentityProviderFunc{Fn: func(context.Context, string) (adminapi.VerifiedIdentity, error) {
			return adminapi.VerifiedIdentity{OwnerID: "fixture", Operator: true, OperatorOnly: true}, nil
		}}})
	defer srv.Shutdown(ctx)
	a := isolatedActivation{t: t, db: db}
	path := "/api/admin/users/" + uid + "/activation-lease/return/retry"
	body := map[string]any{"operationId": op.ID}
	a.call(t, srv, path+"?dryRun=true", body, 200)
	if load().Revision != op.Revision {
		t.Fatal("dry run wrote to the journal")
	}
	tr, err := db.ScheduleTransfers.Get(ctx, uid, "mig-"+op.ID)
	a.check(err)
	if tr == nil || tr.RestoredTo != move.From {
		t.Fatal("expected restored source schedules")
	}
	bad := *tr
	bad.RestoredTo = move.To
	a.check(db.ScheduleTransfers.Put(ctx, bad))
	a.call(t, srv, path+"?dryRun=true", body, 409)
	a.check(db.ScheduleTransfers.Put(ctx, *tr))
	a.call(t, srv, path, body, 202)

	// Request approval is not sufficient if custody changes before enqueue.
	a.check(db.ScheduleTransfers.Put(ctx, bad))
	if enqueue(false) == nil {
		t.Fatal("rearmed without source schedule custody")
	}
	a.check(db.ScheduleTransfers.Put(ctx, *tr))
	a.check(enqueue(true))
	if load().Status != "failed" {
		t.Fatal("placement dry run wrote to the journal")
	}
	a.check(enqueue(false))
	retry := load()
	if retry.Status != "pending" || retry.RetryRequestedAt != nil || retry.RetryRequestedBy != nil || len(retry.AttemptHistory) != 1 {
		t.Fatal("operator request not consumed")
	}
	archive := fmt.Sprintf("rollback-%s-%d", op.ID, *op.StartedAt)
	saved, err := db.ScheduleTransfers.Get(ctx, uid, archive)
	a.check(err)
	if saved == nil || saved.RestoredTo != move.From {
		t.Fatal("lost rollback receipt")
	}
	for _, mode := range []string{"keys", "pre"} {
		task, err := db.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(archive, mode))
		a.check(err)
		if task == nil || task.Status != "succeeded" {
			t.Fatal("missing archived transfer", mode)
		}
	}
}

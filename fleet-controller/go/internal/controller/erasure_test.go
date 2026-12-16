package controller

import (
	"errors"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestSuspendBeforeImmediateErasure(t *testing.T) {
	ops := []platformstate.OperationRecord{{ID: "a", Kind: "erase-user", Status: "pending", Input: map[string]any{"uid": "u", "deletionId": "d"}}, {ID: "b", Kind: "suspend-user", Status: "pending", Input: map[string]any{"uid": "u", "deletionId": "d"}}, {ID: "c", Kind: "erase-user", Status: "pending", Input: map[string]any{"uid": "v"}}}
	got := selectOperations(ops, 1)
	if len(got) != 1 || got[0].ID != "b" {
		t.Fatal(got)
	}
}

func testAccountErasure(t *testing.T, db *platformstate.Store) {
	t.Run("shared-eviction", func(t *testing.T) { testSharedEviction(t, db) })
	t.Run("delivered-guest", func(t *testing.T) { testSuspendHeldGuest(t, db, "delivered") })
	t.Run("checkpoint-hold", func(t *testing.T) { testSuspendHeldGuest(t, db, "held") })
	t.Run("cancelled-destination", func(t *testing.T) { testSuspendHeldGuest(t, db, "cancelled") })
	t.Run("rolled-back-destination", func(t *testing.T) { testSuspendHeldGuest(t, db, "rollback") })
	t.Run("first-boot", func(t *testing.T) { testSuspendFirstBoot(t, db) })
	ctx := t.Context()
	now := time.Now().Add(-time.Minute)
	d := deploymentReconciler{store: db, now: func() time.Time { return now }}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	uid := "fixtureDelete"
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	plan, err := db.ScheduleCustomerDeletion(ctx, platformstate.DeletionRequest{UID: uid, Actor: "fixture", Now: now.UnixMilli(), ProductContext: map[string]any{"fixture": "private"}})
	check(err)
	get := func(id string) platformstate.OperationRecord {
		t.Helper()
		v, err := db.Journal.GetOperation(ctx, id)
		check(err)
		if v == nil {
			t.Fatal("missing operation")
		}
		return *v
	}
	job := func() *platformstate.UserDeletionJob {
		t.Helper()
		v, err := db.Jobs.GetDeletion(ctx, plan.DeletionID)
		check(err)
		if v == nil {
			t.Fatal("missing job")
		}
		return v
	}
	suspend := get(plan.SuspensionOperationID)
	check(d.advanceOperation(ctx, suspend))
	if err := d.advanceOperation(ctx, suspend); !errors.Is(err, errDeletionChanged) {
		t.Fatalf("stale claim: %v", err)
	}
	check(d.advanceOperation(ctx, get(suspend.ID)))
	j := job()
	if j.CleanupContext["uid"] != uid || j.CleanupContext["slug"] != "" {
		t.Fatal("cleanup scope lost")
	}
	// A fixture supplies external service completion without any cloud calls.
	check(db.Jobs.PatchDeletion(ctx, j.DeletionID, map[string]any{"status": "hibernating", "suspendedAt": now.UnixMilli()}, deletionFence(j)))
	check(db.Journal.PatchOperation(ctx, suspend.ID, map[string]any{"status": "succeeded", "completedAt": now.UnixMilli()}, opFence(get(suspend.ID))))
	if err := d.advanceOperation(ctx, get(plan.ErasureOperationID)); !errors.Is(err, errDeletionChanged) {
		t.Fatalf("early erasure: %v", err)
	}
	_, err = db.ScheduleCustomerDeletion(ctx, platformstate.DeletionRequest{UID: uid, Actor: "fixture", Now: now.UnixMilli(), EraseNow: true})
	check(err)
	check(d.advanceOperation(ctx, get(plan.ErasureOperationID)))
	op := get(plan.ErasureOperationID)
	check(d.beginErasure(ctx, op))
	archived := job()
	check(d.beginErasure(ctx, op))
	if value(archived.ArchiveID) == "" || value(job().ArchiveID) != *archived.ArchiveID {
		t.Fatal("archive was not idempotent")
	}
	check(db.Jobs.PatchDeletion(ctx, j.DeletionID, map[string]any{"updatedAt": now.UnixMilli()}, deletionFence(archived)))
	if err := d.finishErasure(ctx, op, archived); !errors.Is(err, errDeletionChanged) {
		t.Fatalf("stale proof accepted: %v", err)
	}
	check(d.finishErasure(ctx, op, job()))
	receipt := job()
	if receipt.ReceiptFor(uid) != "verified" || receipt.ReceiptFor("other") != "" || receipt.UID != nil || receipt.ProductContext != nil || receipt.CleanupContext != nil || receipt.RequestedBy != nil {
		t.Fatal("unverified or identifying receipt")
	}
	if row, err := db.Users.Get(ctx, uid); err != nil || row != nil {
		t.Fatalf("account remains: %v", err)
	}
	if row, err := db.Journal.GetOperation(ctx, suspend.ID); err != nil || row != nil {
		t.Fatalf("suspension remains: %v", err)
	}
	done := get(op.ID)
	if done.Status != "succeeded" || len(done.Input) != 0 || done.InputUID != nil || done.CreatedBy != nil {
		t.Fatal("identifying journal")
	}
}

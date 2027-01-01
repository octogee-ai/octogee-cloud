package platformstate

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"
)

func TestPostgresErasureAdmission(t *testing.T) {
	t.Parallel()
	db, cleanup := openTestPool(t, fmt.Sprintf("deletion_test_%d", time.Now().UnixNano()))
	defer cleanup()
	ctx := t.Context()
	seedUser(t, db, "test-user")
	req := DeletionRequest{UID: "test-user", Actor: "operator", Now: 1000}
	plan, err := db.ScheduleCustomerDeletion(ctx, req)
	must(t, err)
	if plan.EraseAfter != 1000+90*86400000 || plan.DeletionID == "" {
		t.Fatalf("bad deadline %+v", plan)
	}
	if _, err = db.ScheduleCustomerDeletion(ctx, req); err == nil {
		t.Fatal("duplicate admitted")
	}
	req.Now = 2500
	req.EraseNow = true
	accelerated, err := db.ScheduleCustomerDeletion(ctx, req)
	must(t, err)
	if accelerated.EraseAfter != req.Now || accelerated.DeletionID != plan.DeletionID {
		t.Fatal("lost original job")
	}
	job, err := db.Jobs.GetDeletion(ctx, plan.DeletionID)
	must(t, err)
	u, err := db.Users.Get(ctx, req.UID)
	must(t, err)
	op, err := db.Journal.GetOperation(ctx, plan.ErasureOperationID)
	must(t, err)
	if job.Status != "suspension_pending" || job.EraseAfter != req.Now || *u.AccountLifecycle.EraseAfter != req.Now || *op.NextAttemptAt != req.Now {
		t.Fatalf("uncoordinated deadline: %+v", job)
	}
	if u.AccountLifecycle.DeletionID != job.DeletionID || *job.SuspensionOperationID != plan.SuspensionOperationID {
		t.Fatal("deletion scope changed")
	}
}

func TestPostgresErasureOfHeldAssignments(t *testing.T) {
	t.Parallel()
	db, cleanup := openTestPool(t, fmt.Sprintf("held_deletion_%d", time.Now().UnixNano()))
	defer cleanup()
	for _, id := range []string{"shared-a", "shared-b"} {
		seedGateway(t, db, id, map[string]any{"gatewayClass": "shared", "imageProfile": "standard"})
	}
	seedGateway(t, db, "isolated-a", map[string]any{"ownerUid": "isolated", "builderSlug": "isolated"})
	for _, tc := range []struct {
		uid, manager, gateway, state string
		allow                        bool
	}{
		{"shared", "operator", "shared-a", "serving", true},
		{"legacy", "operator", "shared-a", "serving", true},
		{"conflict", "operator", "shared-a", "serving", false},
		{"isolated", "operator", "isolated-a", "serving", true},
		{"other", "operator", "isolated-a", "serving", false},
		{"unheld", "cowboy", "shared-a", "serving", false},
		{"moving", "operator", "shared-a", "quiescing", false},
		{"ambiguous", "operator", "shared-a", "serving", false},
		{"mismatch", "operator", "shared-a", "serving", false},
	} {
		t.Run(tc.uid, func(t *testing.T) {
			ctx := t.Context()
			must(t, db.Users.Admit(ctx, tc.uid, AdmitUserInput{Slug: tc.uid, Persona: map[string]any{"name": tc.uid}, CreatedAt: 1, ProvisioningStartedAt: 2}))
			must(t, db.Users.Patch(ctx, tc.uid, map[string]any{"openclaw": map[string]any{"status": "complete", "managedBy": tc.manager}}, nil))
			a := GatewayAssignment{UID: tc.uid, Slug: tc.uid, GatewayID: tc.gateway, State: tc.state, Epoch: 9, Source: "migrate-user", CreatedAt: 3, UpdatedAt: 4}
			if tc.uid == "mismatch" {
				a.Slug = "wrong"
			}
			must(t, db.Gateways.CreateAssignment(ctx, a))
			if tc.uid == "ambiguous" {
				a.GatewayID = "shared-b"
				a.State = "migrating"
				must(t, db.Gateways.CreateAssignment(ctx, a))
			}
			if tc.uid == "legacy" || tc.uid == "conflict" {
				op := map[string]any{
					"id": tc.uid + "-move", "kind": "migrate-user", "status": "pending", "createdBy": "fixture", "createdAt": 5,
					"input": map[string]any{"uid": tc.uid, "fromGatewayId": tc.gateway, "toGatewayId": "shared-b"}, "steps": []any{},
				}
				if tc.uid == "conflict" {
					op["inputUid"] = "unrelated-indexed-owner"
				}
				must(t, db.Journal.CreateOperation(ctx, op))
			}
			before := readUser(t, db, tc.uid)
			prior, readErr := db.Gateways.ListAssignmentsForUID(ctx, tc.uid)
			must(t, readErr)
			plan, err := db.ScheduleCustomerDeletion(ctx, DeletionRequest{UID: tc.uid, Actor: "operator", Now: 10})
			rows, readErr := db.Gateways.ListAssignmentsForUID(ctx, tc.uid)
			must(t, readErr)
			if !tc.allow {
				if !errors.Is(err, ErrDeletionConflict) || readUser(t, db, tc.uid).Revision != before.Revision || !reflect.DeepEqual(rows, prior) {
					t.Fatalf("invalid hold changed: %+v %v %v", plan, rows, err)
				}
				return
			}
			must(t, err)
			if tc.uid == "legacy" {
				op, err := db.Journal.GetOperation(ctx, "legacy-move")
				must(t, err)
				if op.InputUID != nil || op.Status != "failed" || op.CancelledByDeletionID == nil || *op.CancelledByDeletionID != plan.DeletionID {
					t.Fatalf("held assignment removed without cancelling legacy move: %s", op.Status)
				}
			}
			job, err := db.Jobs.GetDeletion(ctx, plan.DeletionID)
			must(t, err)
			if len(rows) != 0 || job == nil || job.CurrentGatewayID == nil || *job.CurrentGatewayID != tc.gateway {
				t.Fatalf("lost prior placement or retained assignment: %+v %+v", job, rows)
			}
		})
	}
}

func TestDeletionReceipt(t *testing.T) {
	t.Parallel()
	uid, archive := "owner", "archive"
	done := int64(1000)
	j := UserDeletionJob{DeletionID: "job", UID: &uid, Status: "hibernating"}
	if j.ReceiptFor(uid) != "pending" || j.ReceiptFor("other") != "" {
		t.Fatal("incorrect pending receipt")
	}
	j.Status = "verified"
	j.UID = nil
	digest := VerificationOwnerDigest("job", uid)
	j.VerificationOwnerDigest = &digest
	j.ArchiveID = &archive
	j.VerifiedAt = &done
	if j.ReceiptFor(uid) != "" {
		t.Fatal("accepted incomplete verification")
	}
	j.CompletedAt = &done
	if j.ReceiptFor(uid) != "verified" || j.ReceiptFor("other") != "" {
		t.Fatal("incorrect terminal receipt")
	}
}

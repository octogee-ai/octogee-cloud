package platformstate

import (
	"fmt"
	"os"
	"testing"
	"time"
)

func TestPostgresErasureAdmission(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings, err := SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	check(err)
	pool, err := NewPool(ctx, settings, "deletion-fixture")
	check(err)
	defer pool.Close()
	schema := fmt.Sprintf("deletion_test_%d", time.Now().UnixNano())
	_, err = Migrate(ctx, pool, MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, e := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(e) }()
	db := NewStore(StoreOptions{Pool: pool, Schema: schema})
	check(db.Users.Create(ctx, NewUserRecord{UID: "test-user", CreatedAt: int64(1)}))
	req := DeletionRequest{UID: "test-user", Actor: "operator", Now: 1000}
	plan, err := db.ScheduleCustomerDeletion(ctx, req)
	check(err)
	if plan.EraseAfter != 1000+90*86400000 || plan.DeletionID == "" {
		t.Fatalf("bad deadline %+v", plan)
	}
	if _, err = db.ScheduleCustomerDeletion(ctx, req); err == nil {
		t.Fatal("duplicate admitted")
	}
	req.Now = 2500
	req.EraseNow = true
	accelerated, err := db.ScheduleCustomerDeletion(ctx, req)
	check(err)
	if accelerated.EraseAfter != req.Now || accelerated.DeletionID != plan.DeletionID {
		t.Fatal("lost original job")
	}
	job, err := db.Jobs.GetDeletion(ctx, plan.DeletionID)
	check(err)
	u, err := db.Users.Get(ctx, req.UID)
	check(err)
	op, err := db.Journal.GetOperation(ctx, plan.ErasureOperationID)
	check(err)
	if job.Status != "suspension_pending" || job.EraseAfter != req.Now || *u.AccountLifecycle.EraseAfter != req.Now || *op.NextAttemptAt != req.Now {
		t.Fatalf("uncoordinated deadline: %+v", job)
	}
	if u.AccountLifecycle.DeletionID != job.DeletionID || *job.SuspensionOperationID != plan.SuspensionOperationID {
		t.Fatal("deletion scope changed")
	}
}

func TestDeletionReceipt(t *testing.T) {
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

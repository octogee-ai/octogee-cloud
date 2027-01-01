package adminapi

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

const deletionPortNow = int64(5_000_000)

func deletionPortServer(t *testing.T, db *platformstate.Store, serve func(*testing.T, ServerDeps) adminSender) func(uid string) (int, map[string]any) {
	t.Helper()
	request := serve(t, ServerDeps{Store: db, Now: func() time.Time { return time.UnixMilli(deletionPortNow) }})
	return func(uid string) (int, map[string]any) {
		t.Helper()
		return request("POST", "/users/"+uid+"/delete", `{}`)
	}
}

func lifecycleOperations(t *testing.T, db *platformstate.Store, uid string) map[string]platformstate.OperationRecord {
	t.Helper()
	ops, err := db.Journal.ListOperationsForUID(t.Context(), uid, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]platformstate.OperationRecord{}
	for _, op := range ops {
		if op.Kind == "suspend-user" || op.Kind == "erase-user" {
			out[op.ID] = op
		}
	}
	return out
}

func TestPostgresUserDeletionRefusesAMissingUserOrALifecycleAlreadyUnderway(t *testing.T) {
	eachServerLifetime(t, checkUserDeletionRefusesAMissingUserOrALifecycleAlreadyUnderway)
}

func checkUserDeletionRefusesAMissingUserOrALifecycleAlreadyUnderway(t *testing.T, serve func(*testing.T, ServerDeps) adminSender) {
	db := postgresAdminFixture(t)
	ctx := t.Context()
	remove := deletionPortServer(t, db, serve)
	for _, tc := range []struct {
		name, uid, kind, status string
		want                    int
		body                    map[string]any
	}{
		{"missing user", "missing-uid", "", "", 404, map[string]any{"error": "user not found", "uid": "missing-uid"}},
		{"pending suspension", "uid-suspending", "suspend-user", "pending", 409, map[string]any{"error": "Cleanup already in progress", "operationId": "op-uid-suspending"}},
		{"running erasure", "uid-erasing", "erase-user", "running", 409, map[string]any{"error": "Cleanup already in progress", "operationId": "op-uid-erasing"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.kind != "" {
				if err := db.Users.Admit(ctx, tc.uid, platformstate.AdmitUserInput{Slug: strings.TrimPrefix(tc.uid, "uid-"), CreatedAt: 1000, ProvisioningStartedAt: 1000}); err != nil {
					t.Fatal(err)
				}
				if err := db.Journal.CreateOperation(ctx, map[string]any{"id": "op-" + tc.uid, "kind": tc.kind, "status": tc.status, "createdBy": "fixture", "createdAt": 1000, "input": map[string]any{"uid": tc.uid}, "inputUid": tc.uid, "steps": []any{}}); err != nil {
					t.Fatal(err)
				}
			}
			status, body := remove(tc.uid)
			if status != tc.want || !reflect.DeepEqual(body, tc.body) {
				t.Fatalf("got %d %v, want %d %v", status, body, tc.want, tc.body)
			}
			user, err := db.Users.Get(ctx, tc.uid)
			if err != nil {
				t.Fatal(err)
			}
			if user != nil && user.AccountLifecycle != nil {
				t.Fatalf("refused deletion changed the account lifecycle: %+v", user.AccountLifecycle)
			}
			ops := lifecycleOperations(t, db, tc.uid)
			delete(ops, "op-"+tc.uid)
			if len(ops) != 0 {
				t.Fatalf("refused deletion enqueued lifecycle operations: %v", ops)
			}
		})
	}
}

func TestPostgresUserDeletionSchedulesRetainedErasureAndKeepsTheUserRecord(t *testing.T) {
	eachServerLifetime(t, checkUserDeletionSchedulesRetainedErasureAndKeepsTheUserRecord)
}

func checkUserDeletionSchedulesRetainedErasureAndKeepsTheUserRecord(t *testing.T, serve func(*testing.T, ServerDeps) adminSender) {
	db := postgresAdminFixture(t)
	ctx := t.Context()
	remove := deletionPortServer(t, db, serve)
	slugged, unslugged := "uid-slugged", "uid-unslugged"
	if err := db.Users.Admit(ctx, slugged, platformstate.AdmitUserInput{Slug: "alice-via-onboarding", CreatedAt: 1000, ProvisioningStartedAt: 1000}); err != nil {
		t.Fatal(err)
	}
	if err := db.Users.Create(ctx, platformstate.NewUserRecord{UID: unslugged, CreatedAt: 1000}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		uid  string
		slug any
	}{{slugged, "alice-via-onboarding"}, {unslugged, nil}} {
		t.Run(tc.uid, func(t *testing.T) {
			status, body := remove(tc.uid)
			suspend, erase := asString(body["suspensionOperationId"]), asString(body["erasureOperationId"])
			if status != 202 || body["status"] != "deletion_scheduled" || body["slug"] != tc.slug || suspend == "" || erase == "" || asString(body["deletionId"]) == "" {
				t.Fatalf("got %d %v", status, body)
			}
			ops := lifecycleOperations(t, db, tc.uid)
			if len(ops) != 2 || ops[suspend].Kind != "suspend-user" || ops[erase].Kind != "erase-user" {
				t.Fatalf("lifecycle operations %v", ops)
			}
			for _, op := range ops {
				if op.Status != "pending" || op.Input["uid"] != tc.uid || op.Input["deletionId"] != body["deletionId"] {
					t.Fatalf("operation %s: %+v", op.Kind, op)
				}
			}
			if after := ops[erase].NextAttemptAt; after == nil || *after != deletionPortNow+90*86400000 {
				t.Fatalf("erasure is not retained: %v", after)
			}
			user, err := db.Users.Get(ctx, tc.uid)
			if err != nil {
				t.Fatal(err)
			}
			if user == nil || user.AccountLifecycle == nil || user.AccountLifecycle.Status != "deletion_scheduled" || user.AccountLifecycle.DeletionID != body["deletionId"] || AccountAllowsInteractiveAccess(user) {
				t.Fatalf("user record after scheduling: %+v", user)
			}
			job, err := db.Jobs.GetDeletion(ctx, asString(body["deletionId"]))
			if err != nil {
				t.Fatal(err)
			}
			if job == nil || job.Status != "suspension_pending" || job.ProductContext == nil || len(job.ProductContext) != 0 {
				t.Fatalf("deletion job %+v", job)
			}
		})
	}
}

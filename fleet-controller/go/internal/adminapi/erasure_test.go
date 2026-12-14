package adminapi

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestPostgresUserDeletionConflictBody(t *testing.T) {
	db := postgresAdminFixture(t)
	ctx := t.Context()
	type row = map[string]any
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	server := NewServer(ServerDeps{Store: db, Now: func() time.Time { return time.UnixMilli(2_000_000) },
		Identity: IdentityProviderFunc{Fn: func(context.Context, string) (VerifiedIdentity, error) {
			return VerifiedIdentity{OwnerID: "operator", Operator: true, OperatorOnly: true}, nil
		}},
	})
	defer server.Shutdown(ctx)
	user := func(uid string, lifecycle row) {
		t.Helper()
		check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: uid, CreatedAt: int64(1000), ProvisioningStartedAt: int64(1000)}))
		if lifecycle != nil {
			check(db.Users.Patch(ctx, uid, row{"accountLifecycle": lifecycle}, nil))
		}
	}
	remove := func(uid, body string) row {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/api/admin/users/"+uid+"/delete", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer operator")
		req.Header.Set("Content-Type", "application/json")
		server.Handler().ServeHTTP(w, req)
		if w.Code != 409 {
			t.Fatalf("%s: %d %s", uid, w.Code, w.Body.String())
		}
		var got row
		check(json.Unmarshal(w.Body.Bytes(), &got))
		return got
	}
	expect := func(got, want row) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	}

	user("stopped", row{"status": "erasing", "suspendedAt": 1000})
	expect(remove("stopped", `{}`), row{"error": "a cloud teardown of this user stopped part way and left it erasing; retry its deprovision-user operation to finish it", "deletionId": nil})
	expect(remove("stopped", `{"eraseNow":true}`), row{"error": "a cloud teardown of this user stopped part way and left it erasing; retry its deprovision-user operation to finish it", "deletionId": nil})

	user("erasing", row{"status": "erasing", "deletionId": "del-erasing", "suspendedAt": 1000})
	expect(remove("erasing", `{"eraseNow":true}`), row{"error": "Cleanup already in progress", "deletionId": "del-erasing"})

	user("scheduled", row{"status": "deletion_scheduled", "deletionId": "del-scheduled", "suspendedAt": 1000, "eraseAfter": 9_000_000})
	expect(remove("scheduled", `{}`), row{"error": "Cleanup already in progress", "deletionId": "del-scheduled"})
	expect(remove("scheduled", `{"eraseNow":true}`), row{"error": "Scheduled deletion is missing its durable erasure operation", "deletionId": "del-scheduled"})

	check(db.Journal.CreateOperation(ctx, row{"id": "erase-done", "kind": "erase-user", "status": "succeeded", "createdBy": "fixture", "createdAt": 1000, "input": row{"uid": "scheduled", "deletionId": "del-scheduled"}, "inputUid": "scheduled", "steps": []any{}}))
	check(db.Jobs.CreateDeletion(ctx, row{"deletionId": "del-scheduled", "version": 1, "uid": "scheduled", "slug": "scheduled", "status": "suspension_pending", "requestedBy": "operator", "requestedAt": 1000, "eraseAfter": 9_000_000, "currentGatewayId": nil, "suspensionOperationId": "suspend-done", "erasureOperationId": "erase-done", "productContext": row{}}))
	expect(remove("scheduled", `{"eraseNow":true}`), row{"error": "Scheduled erasure operation is not runnable", "deletionId": "del-scheduled", "erasureOperationId": "erase-done"})

	user("unnamed", row{"status": "deletion_scheduled", "suspendedAt": 1000, "eraseAfter": 9_000_000})
	expect(remove("unnamed", `{"eraseNow":true}`), row{"error": "Scheduled deletion is missing its deletion id"})

	user("busy", nil)
	check(db.Journal.CreateOperation(ctx, row{"id": "erase-busy", "kind": "erase-user", "status": "pending", "createdBy": "fixture", "createdAt": 1000, "input": row{"uid": "busy", "deletionId": "del-busy"}, "inputUid": "busy", "steps": []any{}}))
	expect(remove("busy", `{}`), row{"error": "Cleanup already in progress", "operationId": "erase-busy"})
}

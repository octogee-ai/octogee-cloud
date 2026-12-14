package adminapi

import (
	"context"
	"encoding/json"

	"net/http/httptest"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func testOperationHistory(t *testing.T, db *platformstate.Store) {
	ctx := t.Context()
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	auditID := func(status string) string { return auditDocumentID("history-" + status) }
	for i, status := range []string{"recorded", "in-progress", "completed", "failed"} {
		id := auditID(status)
		a := map[string]any{"id": id, "recordType": "audit", "schemaVersion": 1, "idempotencyKey": "history-" + status, "mutationFingerprint": "fixture", "mutation": map[string]any{"kind": "restart-gateway"}, "actor": "operator", "forced": false, "what": "restart", "why": "fixture", "target": map[string]any{}, "preActionStatus": map[string]any{}, "status": status, "lifecycleStage": "intent-recorded", "aliasPlan": []any{}, "createdAt": 10000 + i, "expireAt": 90000}
		if i > 0 {
			a["lifecycleStage"] = "action-started"
			a["actionRecoveryCount"] = 0
			a["actionClaimId"] = id
			a["actionStartedAt"] = 10005
		}
		if i > 1 {
			a["lifecycleStage"] = "action-" + status
			a["outcome"] = status
			a["completedAt"] = 10006
		}
		if status == "failed" {
			a["error"] = "deliberate"
		}
		check(db.Journal.CreateAudit(ctx, a))
	}
	get := func(query string) []map[string]any {
		t.Helper()
		w := httptest.NewRecorder()
		handleListOperations(&ServerDeps{Store: db, Now: time.Now})(w, httptest.NewRequest("GET", "/operations?"+query, nil))
		if w.Code != 200 {
			t.Fatalf("%s: %s", query, w.Body.String())
		}
		var response struct{ Operations []map[string]any }
		check(json.Unmarshal(w.Body.Bytes(), &response))
		return response.Operations
	}
	for _, s := range []string{"recorded", "in-progress", "completed", "failed"} {
		items := get("status=" + s + "&limit=1")
		if len(items) != 1 || items[0]["id"] != auditID(s) || items[0]["kind"] != "restart-gateway" || items[0]["createdBy"] != "operator" || items[0]["recordType"] != "audit" || items[0]["expireAt"] != nil {
			t.Fatalf("%s: %v", s, items)
		}
	}
	op := map[string]any{"id": "history-migration", "kind": "migrate-user", "status": "failed", "createdAt": 10010, "createdBy": "operator", "input": map[string]any{}, "steps": []any{}}
	check(db.Journal.CreateOperation(ctx, op))
	items := get("limit=2")
	if len(items) != 2 || items[0]["id"] != "history-migration" || items[1]["id"] != auditID("failed") {
		t.Fatal(items)
	}
	if len(get("status=unresolved")) != 0 {
		t.Fatal("unreferenced failure is resolved")
	}
	check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": "shared-history", "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	id := "history-migration"
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: "shared-history", UID: "u1", Slug: "alice", State: "serving", Epoch: 2, Source: "migrate-user", CreatedAt: 1, UpdatedAt: 1, UpdatedByOperationID: &id}))
	items = get("status=unresolved")
	if len(items) != 1 || items[0]["id"] != id {
		t.Fatal(items)
	}

	// A real mutation must produce a readable audit, including the claim count.
	_, _, err := recordMutation(ctx, &MutationAuditor{Store: db}, MutationInput{
		What: "restart", Why: "fixture", Mutation: map[string]any{"kind": "restart-gateway"},
	}, "operator", "history-mutation", func(context.Context, AuditClaim) (bool, MutationClassification, error) {
		return true, MutationClassification{Outcome: "completed"}, nil
	})
	check(err)
	items = get("status=completed&limit=1")
	if len(items) != 1 || items[0]["status"] != "completed" || items[0]["actionRecoveryCount"] != float64(0) {
		t.Fatal(items)
	}
}

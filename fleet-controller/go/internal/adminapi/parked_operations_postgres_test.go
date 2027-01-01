package adminapi

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestPostgresOnlyAParkedOperationIsResumedAndTheJournalSaysWhy(t *testing.T) {
	db := postgresAdminFixture(t)
	ctx := t.Context()
	const now = int64(2_000_000)
	handler := NewServer(ServerDeps{Store: db, Identity: stubIdentity(VerifiedIdentity{OwnerID: "operator:fixture", Operator: true, OperatorOnly: true}, nil), Now: func() time.Time { return time.UnixMilli(now) }}).Handler()
	call := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		r := httptest.NewRequest(method, "/api/admin"+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer fixture")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return w.Code, out
	}
	park := map[string]any{"parkedAt": int64(1_000_000), "reason": "repeated-failure", "repeatedError": "import failed", "auditId": "park"}
	resumed := maps.Clone(park)
	resumed["resumedAt"] = int64(1_500_000)
	seed := func(id string, change map[string]any) {
		t.Helper()
		row := map[string]any{
			"id": id, "kind": "restart-gateway", "status": "pending", "createdAt": 1, "createdBy": "fixture", "steps": []any{},
			"attempts": 3, "input": map[string]any{}, "waitingOn": "an operator",
		}
		maps.Copy(row, change)
		if err := db.Journal.CreateOperation(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	read := func(id string) *platformstate.OperationRecord {
		t.Helper()
		op, err := db.Journal.GetOperation(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return op
	}
	seed("parked", map[string]any{"stallPark": park})
	seed("retrying", nil)
	seed("resumed", map[string]any{"stallPark": resumed})
	seed("claimed-again", map[string]any{"stallPark": park, "status": "running", "startedAt": 5})
	seed("cancelled", map[string]any{"stallPark": park, "cancellationRequestedAt": 6})

	for _, tc := range []struct {
		name, id, body string
		status         int
	}{
		{"no reason", "parked", `{}`, 400},
		{"a blank reason", "parked", `{"reason":"  "}`, 400},
		{"a reason that is not text", "parked", `{"reason":7}`, 400},
		{"an operation that does not exist", "absent", `{"reason":"fixed"}`, 404},
		{"an operation that still retries", "retrying", `{"reason":"fixed"}`, 409},
		{"an operation already resumed", "resumed", `{"reason":"fixed"}`, 409},
		{"an operation claimed since it was parked", "claimed-again", `{"reason":"fixed"}`, 409},
		{"an operation being cancelled", "cancelled", `{"reason":"fixed"}`, 409},
		{"a dry run", "parked", `{"reason":"fixed"}`, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := "/operations/" + tc.id + "/resume-parked"
			if tc.status == 200 {
				path += "?dryRun=true"
			}
			before := read(tc.id)
			if status, out := call("POST", path, tc.body); status != tc.status {
				t.Fatalf("%d %v", status, out)
			}
			if after := read(tc.id); !reflect.DeepEqual(after, before) {
				t.Fatalf("changed from %+v to %+v", before, after)
			}
		})
	}
	status, history := call("GET", "/operations?limit=100", "")
	rows, _ := history["operations"].([]any)
	if status != 200 || len(rows) != 5 {
		t.Fatalf("refusals and dry runs changed the journal: %d %v", status, rows)
	}

	if status, out := call("POST", "/operations/parked/resume-parked", `{"reason":" target restarted "}`); status != 202 {
		t.Fatalf("%d %v", status, out)
	}
	op := read("parked")
	if op.Status != "pending" || op.WaitingOn != nil || op.NextAttemptAt == nil || *op.NextAttemptAt != now {
		t.Fatalf("not due again: %+v", op)
	}
	if op.StallPark["resumeReason"] != "target restarted" || op.StallPark["repeatedError"] != "import failed" || asString(op.StallPark["resumedBy"]) == "" {
		t.Fatalf("park = %v", op.StallPark)
	}
	audit, err := db.Journal.GetAudit(ctx, asString(op.StallPark["resumeAuditId"]))
	if err != nil || audit == nil {
		t.Fatal(audit, err)
	}
	if audit["status"] != "completed" || audit["why"] != "target restarted" || audit["actor"] != op.StallPark["resumedBy"] {
		t.Fatalf("audit = %v", audit)
	}
	if status, _ := call("POST", "/operations/parked/resume-parked", `{"reason":"once more"}`); status != 409 {
		t.Fatalf("a second resume answered %d", status)
	}
}

func TestPostgresOperationLookupNamesWhatItDidNotFindUpToItsBound(t *testing.T) {
	db := postgresAdminFixture(t)
	for _, id := range []string{"op-1", "op-3"} {
		if err := db.Journal.CreateOperation(t.Context(), map[string]any{"id": id, "kind": "restart-gateway", "status": "pending", "createdAt": 1, "createdBy": "fixture", "steps": []any{}, "input": map[string]any{}}); err != nil {
			t.Fatal(err)
		}
	}
	handler := NewServer(ServerDeps{Store: db, Identity: stubIdentity(VerifiedIdentity{OwnerID: "operator:fixture", Operator: true, OperatorOnly: true}, nil)}).Handler()
	lookup := func(ids string) (int, []string, []string) {
		t.Helper()
		r := httptest.NewRequest("GET", "/api/admin/operations/lookup?ids="+ids, nil)
		r.Header.Set("Authorization", "Bearer fixture")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		var out struct {
			Operations []struct{ ID string }
			Missing    []string
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		var found []string
		for _, op := range out.Operations {
			found = append(found, op.ID)
		}
		return w.Code, found, out.Missing
	}
	if status, found, missing := lookup("op-3,op-2,op-1"); status != 200 || !reflect.DeepEqual(found, []string{"op-3", "op-1"}) || !reflect.DeepEqual(missing, []string{"op-2"}) {
		t.Fatal(status, found, missing)
	}
	ids := make([]string, 101)
	for i := range ids {
		ids[i] = fmt.Sprintf("op-%d", i+10)
	}
	if status, _, missing := lookup(strings.Join(ids[:100], ",")); status != 200 || len(missing) != 100 {
		t.Fatal(status, len(missing))
	}
	for _, refused := range []string{"", ",", strings.Join(ids, ",")} {
		if status, _, _ := lookup(refused); status != 400 {
			t.Fatalf("%.20q answered %d", refused, status)
		}
	}
}

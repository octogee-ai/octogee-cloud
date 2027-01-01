package adminapi

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

func TestPostgresGatewayStatusChangeRefusedDuringMove(t *testing.T) {
	ctx := t.Context()
	db := postgresAdminFixture(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	handler := NewServer(ServerDeps{Store: db, Identity: stubIdentity(VerifiedIdentity{OwnerID: "operator:fixture", Operator: true, OperatorOnly: true}, nil), Now: func() time.Time { return time.UnixMilli(900000) }}).Handler()
	send := func(method, path, body string, want int) map[string]any {
		t.Helper()
		r := httptest.NewRequest(method, "/api/admin"+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer fixture")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s %s: status %d want %d: %s", method, path, body, w.Code, want, w.Body.String())
		}
		var out map[string]any
		check(json.Unmarshal(w.Body.Bytes(), &out))
		return out
	}
	status := func(id string) (string, int64) {
		t.Helper()
		root, err := db.Gateways.GetRoot(ctx, id)
		check(err)
		return root.DesiredStatus, root.UpdatedAt
	}
	sequence := "null"
	scale := func(id, decision string, want int) map[string]any {
		t.Helper()
		_, at := status(id)
		out := send("POST", "/shared-gateways/"+id+"/desired-status", fmt.Sprintf(`{"decision":%q,"expectedUpdatedAt":%d,"automationState":{"expectedSequence":%s}}`, decision, at, sequence), want)
		if want == 200 {
			sequence = fmt.Sprint(out["automationSequence"])
		}
		return out
	}
	refused := func(out map[string]any) {
		t.Helper()
		if out["code"] != "precondition-failed" || out["reasonCode"] != "migration-in-flight" {
			t.Fatalf("refusal shape: %+v", out)
		}
	}
	payload := map[string]any{"imageRepository": "reg/octogee-gateway", "imageTag": "build"}
	for _, id := range []string{"shared-a", "shared-b"} {
		check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
		check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}))
	}
	check(db.Journal.CreateOperation(ctx, map[string]any{"id": "move", "kind": "migrate-user", "status": "running", "origin": "operator", "createdBy": "fixture", "createdAt": 3, "startedAt": 3, "gatewayId": "shared-b", "inputUid": "u1", "input": map[string]any{"uid": "u1", "userSlug": "alice", "fromGatewayId": "shared-a", "toGatewayId": "shared-b"}, "steps": []any{}}))

	for _, tc := range []struct{ id, status string }{{"shared-a", "paused"}, {"shared-b", "paused"}, {"shared-b", "draining"}} {
		refused(send("PATCH", "/gateways/"+tc.id, fmt.Sprintf(`{"desiredStatus":%q}`, tc.status), 409))
		if s, _ := status(tc.id); s != "running" {
			t.Fatalf("%s set to %s during a move", tc.id, s)
		}
	}
	refused(scale("shared-b", "begin-drain", 409))
	if s, _ := status("shared-b"); s != "running" {
		t.Fatalf("scaler drained the move target: %s", s)
	}
	scale("shared-a", "begin-drain", 200)
	scale("shared-a", "cancel-drain", 200)
	scale("shared-a", "begin-drain", 200)
	scale("shared-a", "resume-member", 200)
	scale("shared-a", "resume-member", 409)
	scale("shared-a", "begin-drain", 200)
	scale("shared-a", "supersede-replacement", 200)
	scale("shared-a", "supersede-replacement", 200)
	scale("shared-a", "invalid-decision", 400)
	send("PATCH", "/gateways/shared-a", `{"desiredStatus":"draining"}`, 202)
	send("PATCH", "/gateways/shared-a", `{"desiredStatus":"running"}`, 202)

	check(db.Journal.PatchOperation(ctx, "move", map[string]any{"status": "succeeded", "completedAt": 4}, nil))
	send("PATCH", "/gateways/shared-a", `{"desiredStatus":"paused"}`, 202)
	send("PATCH", "/gateways/shared-b", `{"desiredStatus":"draining"}`, 202)
	send("PATCH", "/gateways/shared-b", `{"desiredStatus":"running"}`, 202)
	scale("shared-b", "begin-drain", 200)
	if a, _ := status("shared-a"); a != "paused" {
		t.Fatalf("source after the move: %s", a)
	}
	if b, _ := status("shared-b"); b != "draining" {
		t.Fatalf("target after the move: %s", b)
	}
}

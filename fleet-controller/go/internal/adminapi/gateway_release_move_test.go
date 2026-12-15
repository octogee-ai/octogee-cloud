package adminapi

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

func TestPostgresGatewayReleaseChangeRefusedDuringMove(t *testing.T) {
	ctx := t.Context()
	db := postgresAdminFixture(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	handler := NewServer(ServerDeps{Store: db, InternalServiceKey: "fixture", Now: func() time.Time { return time.UnixMilli(900000) }}).Handler()
	send := func(method, path, body string, want int) map[string]any {
		t.Helper()
		r := httptest.NewRequest(method, "/api/admin"+path, strings.NewReader(body))
		r.Header.Set("X-Internal-Service-Key", "fixture")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: status %d want %d: %s", method, path, w.Code, want, w.Body.String())
		}
		var out map[string]any
		check(json.Unmarshal(w.Body.Bytes(), &out))
		return out
	}
	payload := map[string]any{"imageRepository": "reg/octogee-gateway", "imageTag": "build"}
	for _, id := range []string{"shared-a", "shared-b"} {
		check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
		check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}))
		source := 1
		_, err := db.Gateways.AppendRelease(ctx, platformstate.AppendGatewayReleaseInput{GatewayID: id, ExpectedLatestRelease: 1, CreatedAt: 2, CreatedBy: "fixture", SourceRelease: &source, Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload), UpdatedBy: "fixture"})
		check(err)
	}
	check(db.Journal.CreateOperation(ctx, map[string]any{"id": "move", "kind": "migrate-user", "status": "running", "origin": "operator", "createdBy": "fixture", "createdAt": 3, "startedAt": 3, "gatewayId": "shared-b", "inputUid": "u1", "input": map[string]any{"uid": "u1", "userSlug": "alice", "fromGatewayId": "shared-a", "toGatewayId": "shared-b"}, "steps": []any{}}))
	unchanged := func(id string) {
		t.Helper()
		root, err := db.Gateways.GetRoot(ctx, id)
		check(err)
		if root.LatestRelease != 2 || root.DesiredRelease != 1 {
			t.Fatalf("%s release changed during a move: latest %d desired %d", id, root.LatestRelease, root.DesiredRelease)
		}
		ops, err := db.Journal.ListOperationsByStatus(ctx, []string{"pending"})
		check(err)
		if len(ops) != 0 {
			t.Fatalf("refused change queued work: %+v", ops)
		}
	}
	for _, id := range []string{"shared-a", "shared-b"} {
		refused := send("POST", "/gateways/"+id+"/releases/2/rollback", "{}", 409)
		if refused["code"] != "precondition-failed" || refused["reasonCode"] != "migration-in-flight" {
			t.Fatalf("rollback refusal shape: %+v", refused)
		}
		unchanged(id)
		refused = send("PATCH", "/gateways/"+id, `{"desiredRelease":2}`, 409)
		if refused["code"] != "precondition-failed" || refused["reasonCode"] != "migration-in-flight" {
			t.Fatalf("patch refusal shape: %+v", refused)
		}
		unchanged(id)
	}
	send("PATCH", "/gateways/shared-a", `{"desiredStatus":"draining"}`, 202)
	check(db.Journal.PatchOperation(ctx, "move", map[string]any{"status": "succeeded", "completedAt": 4}, nil))
	send("PATCH", "/gateways/shared-a", `{"desiredRelease":2}`, 202)
	rolled := send("POST", "/gateways/shared-b/releases/2/rollback", "{}", 202)
	a, err := db.Gateways.GetRoot(ctx, "shared-a")
	check(err)
	b, err := db.Gateways.GetRoot(ctx, "shared-b")
	check(err)
	if a.DesiredRelease != 2 || b.LatestRelease != 3 || b.DesiredRelease != 3 || rolled["release"] != float64(3) {
		t.Fatalf("release change after the move: a %d, b latest %d desired %d, %+v", a.DesiredRelease, b.LatestRelease, b.DesiredRelease, rolled)
	}
}

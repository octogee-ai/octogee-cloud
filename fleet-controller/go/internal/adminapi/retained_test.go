package adminapi

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestPostgresRetainedReleaseShowsTheParkedBuilder(t *testing.T) {
	f := &placementFixture{t: t, db: postgresAdminFixture(t), now: 50_000}
	f.root("shared-a", nil)
	f.user("u2", "bob", "shared-a", nil)
	f.isolated("bob-m", "u2", "bob", placementRow{"desiredStatus": "paused", "latestRelease": 15, "desiredRelease": 14, "liveRelease": 14,
		"allocation": placementRow{"kind": "disposable-builder", "leaseId": "lease-one", "generation": 2, "claimedByUid": "u2"}})
	f.isolated("bob-old", "u2", "bob", placementRow{"desiredStatus": "retired"})
	f.isolated("alice-m", "u1", "alice", nil)
	f.check(f.db.FleetRegistry.Create(t.Context(), placementRow{"gatewayId": "bob-m", "runtime": "gce-vm", "createdAt": 1, "release": 14, "lifecycle": "serving", "helm": placementRow{}, "lastError": placementRow{}, "heartbeat": placementRow{},
		"vm": placementRow{"instanceName": "bob-vm", "instanceId": "123", "status": "SUSPENDED", "startedAt": 1}}))
	f.lease("u2", placementRow{"leaseId": "lease-one", "generation": 2, "status": "parked", "targetGatewayId": "bob-m", "requestedAt": 10_000})

	server := NewServer(ServerDeps{Store: f.db, Identity: IdentityProviderFunc{Fn: func(context.Context, string) (VerifiedIdentity, error) {
		return VerifiedIdentity{OwnerID: "operator", Operator: true, OperatorOnly: true}, nil
	}}})
	defer server.Shutdown(context.Background())
	get := func(uid string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/api/admin/users/"+uid+"/retained-release", nil)
		r.Header.Set("Authorization", "Bearer operator")
		server.Handler().ServeHTTP(w, r)
		return w
	}

	w := get("u2")
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status %d, Cache-Control %q: %s", w.Code, w.Header().Get("Cache-Control"), w.Body)
	}
	var got, want any
	f.check(json.Unmarshal(w.Body.Bytes(), &got))
	f.check(json.Unmarshal([]byte(`{
		"user": {"uid": "u2", "gateway": {"gatewayId": "shared-a"},
			"activationLease": {"targetGatewayId": "bob-m", "leaseId": "lease-one", "generation": 2, "status": "parked"}},
		"gateways": [{"gatewayId": "bob-m", "gatewayClass": "isolated", "desiredStatus": "paused", "ownerUid": "u2", "liveRelease": 14, "assignmentCount": 0,
			"allocation": {"leaseId": "lease-one", "generation": 2, "claimedByUid": "u2"}}],
		"runtimes": [{"gatewayId": "bob-m", "vm": {"instanceName": "bob-vm", "status": "SUSPENDED"}}]
	}`), &want))
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %s", w.Body)
	}
	if w := get("missing"); w.Code != 404 {
		t.Fatalf("unknown user: %d %s", w.Code, w.Body)
	}
}

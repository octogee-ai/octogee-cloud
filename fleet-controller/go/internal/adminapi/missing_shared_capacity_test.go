package adminapi

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

func TestPostgresMissingSharedRecoveryRefusesAFullTargetAsAPreconditionFailure(t *testing.T) {
	const now = int64(10_000_000)
	for _, tc := range []struct {
		name, reasonCode string
		setup            func(*placementFixture)
	}{
		{"target holds more users than the caller saw", "gateway-load-changed", func(f *placementFixture) {
			f.user("uid-carol", "carol", "shared-dst", nil)
		}},
		{"a user arriving counts against the caller's view", "gateway-load-changed", func(f *placementFixture) {
			f.user("uid-carol", "carol", "", nil)
			f.operation("arriving", placementRow{"kind": "migrate-user", "status": "pending", "inputUid": "uid-carol", "createdAt": 1, "input": placementRow{"uid": "uid-carol", "fromGatewayId": "shared-x", "toGatewayId": "shared-dst"}})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &placementFixture{t: t, db: postgresAdminFixture(t), now: now}
			ctx := t.Context()
			f.root("shared-src", nil)
			f.check(f.db.FleetRegistry.Create(ctx, placementRow{"gatewayId": "shared-src", "runtime": "cluster", "createdAt": 1, "release": 1, "lifecycle": "serving", "helm": placementRow{}, "lastError": placementRow{},
				"heartbeat": placementRow{"status": "ready", "lastHeartbeatAt": now - 200_000, "mountedCustomers": []any{"bob"}}}))
			f.root("shared-dst", nil)
			f.check(f.db.FleetRegistry.Create(ctx, placementRow{"gatewayId": "shared-dst", "runtime": "cluster", "createdAt": 1, "release": 1, "lifecycle": "serving", "helm": placementRow{}, "lastError": placementRow{},
				"heartbeat": f.ready(), "kubernetes": placementRow{"status": "ready", "observedAt": now - 1000, "totalPods": 1, "readyPods": 1}}))
			f.user("uid-bob", "bob", "shared-src", nil)
			f.check(f.db.Config.PatchOrchestrator(ctx, placementRow{"placementAutomationOwner": "client", "placementAutomationYieldedAt": int64(1)}, ""))
			tc.setup(f)
			server := NewServer(ServerDeps{Store: f.db, Now: func() time.Time { return time.UnixMilli(now) },
				ObserveGatewayPods: func(context.Context, string) (kube.GatewayPodDiagnostics, error) {
					return kube.GatewayPodDiagnostics{Status: kube.PodStatusMissing}, nil
				},
				Identity: IdentityProviderFunc{Fn: func(context.Context, string) (VerifiedIdentity, error) {
					return VerifiedIdentity{OwnerID: "operator", Operator: true, OperatorOnly: true}, nil
				}},
			})
			defer server.Shutdown(context.Background())
			for _, query := range []string{"?dryRun=true", ""} {
				w := httptest.NewRecorder()
				req := httptest.NewRequest("POST", "/api/admin/shared-gateways/shared-src/users/uid-bob/recover"+query, strings.NewReader(`{"toGatewayId":"shared-dst","slug":"bob","expectedSourceEpoch":1,"expectedTargetUsersAtMost":0}`))
				req.Header.Set("Authorization", "Bearer operator")
				req.Header.Set("Content-Type", "application/json")
				server.Handler().ServeHTTP(w, req)
				var body map[string]any
				f.check(json.Unmarshal(w.Body.Bytes(), &body))
				if w.Code != 409 || body["code"] != "precondition-failed" || body["reasonCode"] != tc.reasonCode {
					t.Fatalf("%q: %d %v", query, w.Code, body)
				}
			}
			u, err := f.db.Users.Get(ctx, "uid-bob")
			f.check(err)
			moved, err := f.db.Gateways.GetAssignment(ctx, "shared-dst", "uid-bob")
			f.check(err)
			if u.Gateway == nil || u.Gateway.GatewayID != "shared-src" || moved != nil {
				t.Fatalf("refused recovery moved the user: %+v %+v", u.Gateway, moved)
			}
		})
	}
}

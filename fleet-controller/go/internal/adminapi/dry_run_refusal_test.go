package adminapi

import (
	"context"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestPostgresChangingRoutesWithoutAPlanRefuseADryRun(t *testing.T) {
	f := &placementFixture{t: t, db: postgresAdminFixture(t), now: 900_000}
	ctx := t.Context()
	f.root("shared-b", nil)
	f.isolated("gw-owned", "u1", "alice", nil)
	f.assignment("gw-owned", "u1", "alice", "serving", 1)
	f.mirror("u1", "gw-owned")
	f.check(f.db.FleetRegistry.Create(ctx, placementRow{"gatewayId": "shared-b", "runtime": "cluster", "createdAt": 1, "release": 1, "lifecycle": "serving", "helm": placementRow{}, "lastError": placementRow{}, "heartbeat": f.ready()}))
	f.check(f.db.FleetRegistry.Create(ctx, placementRow{"gatewayId": "gw-owned", "runtime": "gce-vm", "createdAt": 1, "release": 1, "lifecycle": "serving", "helm": placementRow{}, "lastError": placementRow{}, "heartbeat": f.ready(), "vmSpec": placementRow{"desktop": "omarchy"}}))
	server := NewServer(ServerDeps{
		Store: f.db, Now: func() time.Time { return time.UnixMilli(f.now) },
		ReviewBuilderOwnerOpenShell: func(context.Context, string) (bool, error) { return true, nil },
		Identity: IdentityProviderFunc{Fn: func(_ context.Context, token string) (VerifiedIdentity, error) {
			if token == "fixture" {
				return VerifiedIdentity{OwnerID: "operator:fixture", Operator: true, OperatorOnly: true}, nil
			}
			return VerifiedIdentity{OwnerID: token}, nil
		}},
	})
	t.Cleanup(func() { server.Shutdown(context.Background()) })
	snapshot := func() []any {
		user, err := f.db.Users.Get(ctx, "u1")
		f.check(err)
		account, err := f.db.UserAccounts.Get(ctx, "u1")
		f.check(err)
		assignments, err := f.db.Gateways.ListAssignmentsForUID(ctx, "u1")
		f.check(err)
		registry, err := f.db.FleetRegistry.Get(ctx, "gw-owned")
		f.check(err)
		return []any{user, account, assignments, registry}
	}
	const openshell = "/internal/builder-owner-openshell"
	for _, tc := range []struct{ method, path, body string }{
		{"PUT", "/api/admin/users/u1/account", `{"role":"user"}`},
		{"PUT", "/api/admin/users/u1/desired-placement", `{"desiredMode":"shared","generation":1}`},
		{"POST", "/api/admin/users/u1/revert-to-shared", `{"reason":"preview"}`},
		{"PUT", openshell + "/config", `{"enabled":true}`},
		{"POST", openshell + "/rules", `{}`},
		{"POST", openshell + "/agent-auto-apply", `{}`},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			before := snapshot()
			r := httptest.NewRequest(tc.method, tc.path+"?dryRun=true", strings.NewReader(tc.body))
			r.Header.Set("Content-Type", "application/json")
			if strings.HasPrefix(tc.path, openshell) {
				r.Header.Set("X-Octogee-Owner-OpenShell-Service", "service")
				r.Header.Set("Authorization", "Bearer u1")
			} else {
				r.Header.Set("Authorization", "Bearer fixture")
			}
			w := httptest.NewRecorder()
			server.Handler().ServeHTTP(w, r)
			if w.Code != 400 || !strings.Contains(w.Body.String(), "this route does not answer dry runs") {
				t.Errorf("%d %s", w.Code, w.Body.String())
			}
			if after := snapshot(); !reflect.DeepEqual(after, before) {
				t.Error("the dry run changed stored state")
			}
		})
	}
}

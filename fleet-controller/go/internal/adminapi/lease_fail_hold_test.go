package adminapi

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPostgresLeaseFailHoldsWhileTheActivationStillRecoversItsSource(t *testing.T) {
	const target = "builder-dana"
	f := &placementFixture{t: t, db: postgresAdminFixture(t), now: 50_000, sizing: func(context.Context, string) (string, error) { return "default", nil }}
	ctx := t.Context()
	f.root("shared-blue", nil)
	f.user("uid-dana", "dana", "shared-blue", nil)
	f.isolated(target, "uid-dana", "dana", placementRow{"allocation": placementRow{"leaseId": "lease-one", "generation": 1, "claimedByUid": "uid-dana"}})
	f.lease("uid-dana", placementRow{"leaseId": "lease-one", "generation": 1, "status": "activating", "cause": "run-start", "builderSlug": "dana", "sourceGatewayId": "shared-blue", "sourceAssignmentEpoch": 1,
		"entitlementTier": "default", "sizingTier": "s", "targetGatewayId": target, "requestedAt": 10_000, "activationOperationId": "builder-activate-" + target + "-g1"})
	f.check(f.db.Config.PatchOrchestrator(ctx, placementRow{"placementAutomationOwner": "client", "placementAutomationYieldedAt": int64(1), "sizingProfiles": placementRow{"default": placementRow{"isolation": "isolated", "sizingTier": "s"}}}, ""))
	f.operation("builder-activate-"+target+"-g1", placementRow{"kind": "migrate-user", "status": "failed", "inputUid": "uid-dana", "createdAt": 1, "startedAt": 2, "completedAt": 3,
		"input":                    placementRow{"uid": "uid-dana", "fromGatewayId": "shared-blue", "toGatewayId": target},
		"schedulerHandoff":         placementRow{"uid": "uid-dana", "slug": "dana", "fromGatewayId": "shared-blue", "toGatewayId": target, "migrationId": "mig-builder-activate-" + target + "-g1"},
		"schedulerHandoffReleased": false})
	server := NewServer(ServerDeps{Store: f.db, ReadSizingKey: f.sizing, Now: func() time.Time { return time.UnixMilli(f.now) },
		Identity: IdentityProviderFunc{Fn: func(context.Context, string) (VerifiedIdentity, error) {
			return VerifiedIdentity{OwnerID: "operator", Operator: true, OperatorOnly: true}, nil
		}},
	})
	defer server.Shutdown(context.Background())
	for _, query := range []string{"?dryRun=true", ""} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/api/admin/users/uid-dana/activation-lease/fail"+query, strings.NewReader(`{"leaseId":"lease-one","generation":1,"targetGatewayId":"`+target+`","message":"target prepare failed"}`))
		req.Header.Set("Authorization", "Bearer operator")
		req.Header.Set("Content-Type", "application/json")
		server.Handler().ServeHTTP(w, req)
		var body map[string]any
		f.check(json.Unmarshal(w.Body.Bytes(), &body))
		if w.Code != 409 || body["code"] != "precondition-failed" || body["reasonCode"] != "source-recovery-pending" {
			t.Fatalf("%q: %d %v", query, w.Code, body)
		}
	}
	u, err := f.db.Users.Get(ctx, "uid-dana")
	f.check(err)
	if u.ActivationLease["status"] != "activating" {
		t.Fatalf("refused failure wrote %v", u.ActivationLease)
	}
}

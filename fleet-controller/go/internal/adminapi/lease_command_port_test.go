package adminapi

import (
	"context"
	"encoding/json"
	"maps"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type leaseCommandPort struct {
	*placementFixture
}

const leaseTarget = "builder-alice"

func newLeaseCommandPort(t *testing.T, onShared bool, overrides placementRow) *leaseCommandPort {
	t.Helper()
	p := &leaseCommandPort{&placementFixture{t: t, db: postgresAdminFixture(t), now: 50_000, sizing: func(context.Context, string) (string, error) { return "default", nil }}}
	p.root("shared-blue", nil)
	p.user("u2", "bob", "", nil)
	p.isolated(leaseTarget, "u2", "bob", placementRow{"allocation": placementRow{"leaseId": "lease-one", "generation": 1, "claimedByUid": "u2"}})
	if onShared {
		p.assignment("shared-blue", "u2", "bob", "serving", 4)
		p.mirror("u2", "shared-blue")
	} else {
		p.assignment(leaseTarget, "u2", "bob", "serving", 1)
		p.mirror("u2", leaseTarget)
	}
	lease := placementRow{"leaseId": "lease-one", "generation": 1, "status": "activating", "cause": "run-start", "builderSlug": "bob", "sourceGatewayId": "shared-blue", "sourceAssignmentEpoch": 4,
		"entitlementTier": "default", "sizingTier": "s", "targetGatewayId": leaseTarget, "requestedAt": 10_000, "activationOperationId": "builder-activate-" + leaseTarget + "-g1"}
	maps.Copy(lease, overrides)
	p.lease("u2", lease)
	p.profile(placementRow{"isolation": "isolated", "sizingTier": "s"})
	return p
}

func (p *leaseCommandPort) profile(profile placementRow) {
	p.t.Helper()
	p.check(p.db.Config.PatchOrchestrator(p.t.Context(), placementRow{"sizingProfiles": placementRow{"default": profile}}, ""))
}

func (p *leaseCommandPort) call(verb, query string, body placementRow, headers ...string) (int, map[string]any) {
	p.t.Helper()
	server := NewServer(ServerDeps{Store: p.db, ReadSizingKey: p.sizing, Now: func() time.Time { return time.UnixMilli(p.now) },
		Identity: IdentityProviderFunc{Fn: func(context.Context, string) (VerifiedIdentity, error) {
			return VerifiedIdentity{OwnerID: "operator", Operator: true, OperatorOnly: true}, nil
		}},
	})
	defer server.Shutdown(context.Background())
	raw, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/admin/users/u2/activation-lease/"+verb+query, strings.NewReader(string(raw)))
	req.Header.Set("Authorization", "Bearer operator")
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	server.Handler().ServeHTTP(w, req)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func (p *leaseCommandPort) stored() placementRow {
	p.t.Helper()
	u, err := p.db.Users.Get(p.t.Context(), "u2")
	p.check(err)
	return placementRow(u.ActivationLease)
}

func (p *leaseCommandPort) receipts() int {
	p.t.Helper()
	rows, _, err := p.db.Users.ListPlacementReceipts(p.t.Context(), "u2", 100)
	p.check(err)
	return len(rows)
}

var advanceBody = placementRow{"leaseId": "lease-one", "generation": 1, "fromStatus": "activating", "toStatus": "active"}

func TestPostgresLeaseCommandsActWhateverPlacementOwnerIsStored(t *testing.T) {
	for _, tc := range []struct {
		name  string
		owner placementRow
	}{
		{"the fleet controller", placementRow{"placementAutomationOwner": "fleet-controller", "placementAutomationYieldedAt": nil}},
		{"the client before the yield", placementRow{"placementAutomationOwner": "client", "placementAutomationYieldedAt": nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newLeaseCommandPort(t, false, nil)
			p.check(p.db.Config.PatchOrchestrator(t.Context(), tc.owner, ""))
			for _, query := range []string{"?dryRun=true", ""} {
				if status, body := p.call("advance", query, advanceBody); status != 200 {
					t.Fatalf("%q: %d %v", query, status, body)
				}
			}
			if p.stored()["status"] != "active" {
				t.Fatalf("advance did not commit: %v", p.stored())
			}
		})
	}
}

func TestPostgresFleetStateReportsTheClientOwnsPlacement(t *testing.T) {
	p := newLeaseCommandPort(t, false, nil)
	p.check(p.db.Config.PatchOrchestrator(t.Context(), placementRow{"placementAutomationOwner": "fleet-controller", "placementAutomationYieldedAt": nil}, ""))
	server := NewServer(ServerDeps{Store: p.db, InternalServiceKey: "fixture", Now: func() time.Time { return time.UnixMilli(p.now) }})
	defer server.Shutdown(context.Background())
	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/admin/fleet/state?sections=placementAutomation", nil)
	req.Header.Set("X-Internal-Service-Key", "fixture")
	server.Handler().ServeHTTP(w, req)
	var out map[string]any
	p.check(json.Unmarshal(w.Body.Bytes(), &out))
	state, _ := out["placementAutomation"].(map[string]any)
	if w.Code != 200 || state["owner"] != "client" || state["phase"] != "client" {
		t.Fatalf("%d %v", w.Code, out)
	}
}

func TestPostgresLeaseAdvancePlansDryRunsAndRefusesReplays(t *testing.T) {
	p := newLeaseCommandPort(t, false, nil)
	stale := maps.Clone(advanceBody)
	stale["generation"] = 2
	if status, body := p.call("advance", "?dryRun=true", stale); status != 409 || body["code"] != "precondition-failed" {
		t.Fatalf("stale dry run: %d %v", status, body)
	}
	status, body := p.call("advance", "?dryRun=true", advanceBody)
	if plans, _ := body["plans"].([]any); status != 200 || body["dryRun"] != true || len(plans) != 1 {
		t.Fatalf("dry run: %d %v", status, body)
	}
	if p.stored()["status"] != "activating" || p.receipts() != 0 {
		t.Fatal("dry run wrote the lease")
	}
	if status, body := p.call("advance", "", advanceBody, "Idempotency-Key", "tick-7"); status != 200 || body["status"] != "active" {
		t.Fatalf("advance: %d %v", status, body)
	}
	if p.stored()["status"] != "active" || p.receipts() != 1 {
		t.Fatalf("advance stored %v with %d receipts", p.stored(), p.receipts())
	}
	if status, body := p.call("advance", "", advanceBody, "Idempotency-Key", "tick-7"); status != 409 || body["status"] != "completed" {
		t.Fatalf("replay: %d %v", status, body)
	}
	if p.receipts() != 1 {
		t.Fatal("replay wrote a second receipt")
	}
}

func TestPostgresLeaseCompleteWaitsUntilTheUserLeftTheIsolatedGateway(t *testing.T) {
	p := newLeaseCommandPort(t, false, placementRow{"status": "returning"})
	status, body := p.call("complete", "", placementRow{"leaseId": "lease-one", "generation": 1, "targetGatewayId": leaseTarget})
	if status != 409 || body["code"] != "precondition-failed" {
		t.Fatalf("%d %v", status, body)
	}
	if p.stored()["status"] != "returning" || p.receipts() != 0 {
		t.Fatalf("refused completion wrote %v", p.stored())
	}
}

func TestPostgresLeaseFailTakesOnlyAnUnfinishedActivation(t *testing.T) {
	failure := placementRow{"leaseId": "lease-one", "generation": 1, "targetGatewayId": leaseTarget, "message": "target prepare failed"}
	t.Run("refuses an active lease", func(t *testing.T) {
		p := newLeaseCommandPort(t, false, placementRow{"status": "active"})
		if status, body := p.call("fail", "", failure); status != 409 || body["code"] != "precondition-failed" {
			t.Fatalf("%d %v", status, body)
		}
		if p.stored()["status"] != "active" || p.receipts() != 0 {
			t.Fatalf("refused failure wrote %v", p.stored())
		}
	})
	activation := func(p *leaseCommandPort, released bool) {
		p.operation("builder-activate-"+leaseTarget+"-g1", placementRow{"kind": "migrate-user", "status": "failed", "inputUid": "u2", "createdAt": 1, "startedAt": 2, "completedAt": 3,
			"input":                    placementRow{"uid": "u2", "fromGatewayId": "shared-blue", "toGatewayId": leaseTarget},
			"schedulerHandoff":         placementRow{"uid": "u2", "slug": "bob", "fromGatewayId": "shared-blue", "toGatewayId": leaseTarget, "migrationId": "mig-builder-activate-" + leaseTarget + "-g1"},
			"schedulerHandoffReleased": released})
	}
	t.Run("refuses while the failed activation still recovers its source", func(t *testing.T) {
		p := newLeaseCommandPort(t, true, nil)
		activation(p, false)
		for _, query := range []string{"?dryRun=true", ""} {
			if status, body := p.call("fail", query, failure); status != 409 || body["code"] != "precondition-failed" || body["reasonCode"] != "source-recovery-pending" {
				t.Fatalf("%q: %d %v", query, status, body)
			}
		}
		if p.stored()["status"] != "activating" || p.receipts() != 0 {
			t.Fatalf("refused failure wrote %v", p.stored())
		}
	})
	t.Run("fails the lease once the source recovery is released", func(t *testing.T) {
		p := newLeaseCommandPort(t, true, nil)
		activation(p, true)
		if status, body := p.call("fail", "", failure); status != 200 || body["status"] != "failed" {
			t.Fatalf("%d %v", status, body)
		}
		if p.stored()["status"] != "failed" || p.receipts() != 1 {
			t.Fatalf("failure stored %v", p.stored())
		}
		if status, _ := p.call("fail", "", failure); status != 200 || p.receipts() != 1 {
			t.Fatalf("repeat: %d, %d receipts", status, p.receipts())
		}
	})
}

func TestPostgresSizingTransitionNeedsTheUsersIsolatedEntitlement(t *testing.T) {
	body := placementRow{"leaseId": "lease-one", "generation": 1, "targetGatewayId": leaseTarget, "sizingKey": "default"}
	t.Run("profile that is not isolated", func(t *testing.T) {
		p := newLeaseCommandPort(t, false, placementRow{"status": "active"})
		p.profile(placementRow{"isolation": "shared"})
		for _, query := range []string{"?dryRun=true", ""} {
			if status, out := p.call("sizing-transition", query, body); status != 409 || out["reason"] != "User tier requires an operator-selected VM policy" {
				t.Fatalf("%q: %d %v", query, status, out)
			}
		}
		if p.stored()["returnReason"] != nil {
			t.Fatalf("refused transition wrote %v", p.stored())
		}
	})
	t.Run("key the user is not entitled to", func(t *testing.T) {
		p := newLeaseCommandPort(t, false, placementRow{"status": "active"})
		pro := maps.Clone(body)
		pro["sizingKey"] = "pro"
		if status, out := p.call("sizing-transition", "", pro); status != 409 || out["reason"] != "User tier transition authority changed" {
			t.Fatalf("%d %v", status, out)
		}
		if p.stored()["returnReason"] != nil {
			t.Fatalf("refused transition wrote %v", p.stored())
		}
	})
	t.Run("entitled isolated key asks the active lease to return", func(t *testing.T) {
		p := newLeaseCommandPort(t, false, placementRow{"status": "active"})
		if status, out := p.call("sizing-transition", "", body); status != 200 || out["returnRequested"] != true {
			t.Fatalf("%d %v", status, out)
		}
		lease := p.stored()
		demand, _ := lease["pendingDemand"].(map[string]any)
		if lease["status"] != "active" || lease["returnReason"] != "tier-change" || demand["eventKey"] != "tier:lease-one:1:default" {
			t.Fatalf("transition stored %v", lease)
		}
	})
}

func TestPostgresLeaseCompleteKeepsOrParksWaitingDemand(t *testing.T) {
	demand := placementRow{"cause": "chat", "eventKey": "message-1", "observedAt": 45_000}
	for name, tc := range map[string]struct {
		demand  placementRow
		sizing  string
		profile placementRow
		code    string
	}{
		"plan still includes an isolated gateway": {demand: demand, sizing: "default"},
		"plan ended":                       {demand: demand, code: "pending-demand-not-entitled"},
		"plan without an isolated gateway": {demand: demand, sizing: "default", profile: placementRow{"isolation": "shared", "sizingTier": "s"}, code: "pending-demand-manual-size-required"},
		"plan with an operator's size":     {demand: demand, sizing: "default", profile: placementRow{"isolation": "isolated", "sizingTier": "xl"}, code: "pending-demand-manual-size-required"},
		"demand without its event":         {demand: placementRow{"cause": "chat", "observedAt": 45_000}, sizing: "default", code: "pending-demand-invalid"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newLeaseCommandPort(t, true, placementRow{"status": "returning", "pendingDemand": tc.demand})
			p.sizing = func(context.Context, string) (string, error) { return tc.sizing, nil }
			if tc.profile != nil {
				p.profile(tc.profile)
			}
			status, body := p.call("complete", "", placementRow{"leaseId": "lease-one", "generation": 1, "targetGatewayId": leaseTarget})
			lease := p.stored()
			if status != 200 || p.receipts() != 1 {
				t.Fatalf("%d %v, lease %v", status, body, lease)
			}
			if tc.code == "" {
				if lease["status"] != "requested" || lease["generation"] != 2.0 || lease["leaseId"] == "lease-one" || lease["eventKey"] != "message-1" || lease["cause"] != "chat" || lease["sourceGatewayId"] != "shared-blue" || lease["sourceAssignmentEpoch"] != 4.0 || lease["pendingDemand"] != nil {
					t.Fatalf("lease %v", lease)
				}
				return
			}
			last, _ := lease["lastError"].(map[string]any)
			if lease["status"] != "parked" || lease["leaseId"] != "lease-one" || last["code"] != tc.code || last["message"] == "" {
				t.Fatalf("lease %v", lease)
			}
		})
	}
}

func TestPostgresLeaseReturnReceiptTellsHowTheComputerEnded(t *testing.T) {
	const operation = "builder-return-" + leaseTarget + "-g1"
	for name, tc := range map[string]struct {
		body, lease, want placementRow
	}{
		"retired":                 {want: placementRow{"retirementOperationId": "placement-retire-u2-" + leaseTarget + "-g1", "operatorTerminated": false}},
		"left parked":             {body: placementRow{"parked": true}, want: placementRow{"retirementOperationId": nil, "operatorTerminated": false}},
		"stopped by the operator": {lease: placementRow{"operatorTerminateRequestedAt": 40_000}, want: placementRow{"operatorTerminated": true}},
	} {
		t.Run(name, func(t *testing.T) {
			lease := placementRow{"status": "returning", "activeAt": 30_000, "returnOperationId": operation}
			maps.Copy(lease, tc.lease)
			p := newLeaseCommandPort(t, true, lease)
			body := placementRow{"leaseId": "lease-one", "generation": 1, "targetGatewayId": leaseTarget}
			maps.Copy(body, tc.body)
			if status, out := p.call("complete", "", body); status != 200 {
				t.Fatalf("%d %v", status, out)
			}
			rows, _, err := p.db.Users.ListPlacementReceipts(t.Context(), "u2", 100)
			p.check(err)
			if len(rows) != 1 {
				t.Fatalf("receipts %v", rows)
			}
			raw, _ := json.Marshal(rows[0])
			var receipt map[string]any
			p.check(json.Unmarshal(raw, &receipt))
			want := placementRow{"kind": "returned", "at": 50_000.0, "activeDurationMs": 20_000.0, "gatewayId": leaseTarget, "sharedGatewayId": "shared-blue", "operationId": operation}
			maps.Copy(want, tc.want)
			for field, value := range want {
				if receipt[field] != value {
					t.Errorf("%s is %v, want %v", field, receipt[field], value)
				}
			}
		})
	}
}

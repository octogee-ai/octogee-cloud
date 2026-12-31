package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

type missingSharedPort struct {
	*placementFixture
	observed     kube.GatewayPodDiagnostics
	observeErr   error
	observations int
}

const missingSharedNow = int64(10_000_000)

func newMissingSharedPort(t *testing.T) *missingSharedPort {
	t.Helper()
	p := &missingSharedPort{placementFixture: &placementFixture{t: t, db: postgresAdminFixture(t), now: missingSharedNow}, observed: kube.GatewayPodDiagnostics{Status: kube.PodStatusMissing}}
	p.root("shared-src", nil)
	p.check(p.db.FleetRegistry.Create(t.Context(), placementRow{"gatewayId": "shared-src", "runtime": "cluster", "createdAt": 1, "release": 1, "lifecycle": "serving", "helm": placementRow{}, "lastError": placementRow{},
		"heartbeat": placementRow{"status": "ready", "lastHeartbeatAt": missingSharedNow - 200_000, "mountedCustomers": []any{"bob"}}}))
	p.root("shared-dst", nil)
	p.check(p.db.FleetRegistry.Create(t.Context(), placementRow{"gatewayId": "shared-dst", "runtime": "cluster", "createdAt": 1, "release": 1, "lifecycle": "serving", "helm": placementRow{}, "lastError": placementRow{},
		"heartbeat":  p.ready(),
		"kubernetes": placementRow{"status": "ready", "observedAt": missingSharedNow - 1000, "totalPods": 1, "readyPods": 1}}))
	p.user("u2", "bob", "shared-src", nil)
	return p
}

func (p *missingSharedPort) recover(query, body string, headers ...string) (int, map[string]any) {
	p.t.Helper()
	server := NewServer(ServerDeps{Store: p.db, Now: func() time.Time { return time.UnixMilli(p.now) },
		ObserveGatewayPods: func(_ context.Context, id string) (kube.GatewayPodDiagnostics, error) {
			p.observations++
			if id != "shared-src" {
				p.t.Errorf("observed %s", id)
			}
			return p.observed, p.observeErr
		},
		Identity: IdentityProviderFunc{Fn: func(context.Context, string) (VerifiedIdentity, error) {
			return VerifiedIdentity{OwnerID: "operator", Operator: true, OperatorOnly: true}, nil
		}},
	})
	defer server.Shutdown(context.Background())
	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/admin/shared-gateways/shared-src/users/u2/recover"+query, strings.NewReader(body))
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

func missingSharedBody(overrides placementRow) string {
	body := placementRow{"toGatewayId": "shared-dst", "slug": "bob", "expectedSourceEpoch": 1, "expectedTargetUsersAtMost": 5}
	maps.Copy(body, overrides)
	raw, _ := json.Marshal(body)
	return string(raw)
}

func (p *missingSharedPort) unmoved() {
	p.t.Helper()
	u, err := p.db.Users.Get(p.t.Context(), "u2")
	p.check(err)
	src, err := p.db.Gateways.GetAssignment(p.t.Context(), "shared-src", "u2")
	p.check(err)
	dst, err := p.db.Gateways.GetAssignment(p.t.Context(), "shared-dst", "u2")
	p.check(err)
	op, err := p.db.Journal.GetOperation(p.t.Context(), "recover-shared-u2-shared-src-1")
	p.check(err)
	if u.Gateway == nil || u.Gateway.GatewayID != "shared-src" || src == nil || src.Epoch != 1 || dst != nil || op != nil {
		p.t.Fatalf("refused recovery moved the user: mirror %+v source %+v target %+v op %+v", u.Gateway, src, dst, op)
	}
}

func TestPostgresMissingSharedRecoveryRefusesUnlessTheSourceIsProvenGone(t *testing.T) {
	for _, tc := range []struct {
		name, code, reasonCode string
		body                   placementRow
		setup                  func(*missingSharedPort)
	}{
		{"source still has pods", "precondition-failed", "source-not-proven-unavailable", nil, func(p *missingSharedPort) {
			p.observed = kube.GatewayPodDiagnostics{Status: kube.PodStatusNotReady, TotalPods: 1}
		}},
		{"source observed ready", "precondition-failed", "source-not-proven-unavailable", nil, func(p *missingSharedPort) {
			p.observed = kube.GatewayPodDiagnostics{Status: kube.PodStatusReady, TotalPods: 1, ReadyPods: 1}
		}},
		{"source observation unknown", "observation-unknown", "", nil, func(p *missingSharedPort) {
			p.observed = kube.GatewayPodDiagnostics{Status: kube.PodStatusUnknown}
		}},
		{"kubernetes read fails", "observation-unknown", "", nil, func(p *missingSharedPort) { p.observeErr = errors.New("kubernetes unavailable") }},
		{"source heartbeat still fresh", "precondition-failed", "source-not-proven-unavailable", nil, func(p *missingSharedPort) {
			p.check(p.db.FleetRegistry.Patch(p.t.Context(), "shared-src", placementRow{"heartbeat": placementRow{"status": "ready", "lastHeartbeatAt": missingSharedNow - 1000, "mountedCustomers": []any{"bob"}}}, nil))
		}},
		{"source changed within the caller's grace", "precondition-failed", "source-not-proven-unavailable", placementRow{"sourceUnchangedForAtLeastMs": missingSharedNow}, func(*missingSharedPort) {}},
		{"source epoch moved", "precondition-failed", "source-not-proven-unavailable", placementRow{"expectedSourceEpoch": 2}, func(*missingSharedPort) {}},
		{"target outside the shared pool", "precondition-failed", "target-not-shared", placementRow{"toGatewayId": "builder-bob"}, func(p *missingSharedPort) {
			p.isolated("builder-bob", "u2", "bob", nil)
		}},
		{"target holds more users than the caller saw", "precondition-failed", "gateway-load-changed", placementRow{"expectedTargetUsersAtMost": 0}, func(p *missingSharedPort) {
			p.user("uid-carol", "carol", "shared-dst", nil)
		}},
		{"a user arriving counts against the caller's view", "precondition-failed", "gateway-load-changed", placementRow{"expectedTargetUsersAtMost": 0}, func(p *missingSharedPort) {
			p.user("uid-carol", "carol", "", nil)
			p.operation("arriving", placementRow{"kind": "migrate-user", "status": "pending", "inputUid": "uid-carol", "createdAt": 1, "input": placementRow{"uid": "uid-carol", "fromGatewayId": "shared-x", "toGatewayId": "shared-dst"}})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newMissingSharedPort(t)
			tc.setup(p)
			for _, query := range []string{"?dryRun=true", ""} {
				status, body := p.recover(query, missingSharedBody(tc.body))
				if status != 409 || body["code"] != tc.code || asString(body["reasonCode"]) != tc.reasonCode {
					t.Fatalf("%q: %d %v", query, status, body)
				}
			}
			p.unmoved()
		})
	}
	t.Run("malformed request", func(t *testing.T) {
		p := newMissingSharedPort(t)
		for _, body := range []string{`[]`, missingSharedBody(placementRow{"slug": ""}), missingSharedBody(placementRow{"toGatewayId": "shared-src"}), missingSharedBody(placementRow{"expectedSourceEpoch": -1})} {
			if status, out := p.recover("", body); status != 400 {
				t.Fatalf("%s: %d %v", body, status, out)
			}
		}
		p.unmoved()
	})
}

func TestPostgresMissingSharedRecoveryMovesTheUserOnceUnderItsOperationID(t *testing.T) {
	p := newMissingSharedPort(t)
	status, body := p.recover("?dryRun=true", missingSharedBody(nil))
	plans, _ := body["plans"].([]any)
	if status != 200 || body["dryRun"] != true || len(plans) != 1 || plans[0].(map[string]any)["kind"] != "recover-shared-user" {
		t.Fatalf("dry run: %d %v", status, body)
	}
	p.unmoved()

	status, body = p.recover("", missingSharedBody(placementRow{"sourceUnchangedForAtLeastMs": missingSharedNow - 1}), "Idempotency-Key", "recover-bob")
	id := "recover-shared-u2-shared-src-1"
	if status != 200 || body["outcome"] != "committed" || body["operationId"] != id {
		t.Fatalf("recover: %d %v", status, body)
	}
	u, err := p.db.Users.Get(t.Context(), "u2")
	p.check(err)
	src, err := p.db.Gateways.GetAssignment(t.Context(), "shared-src", "u2")
	p.check(err)
	dst, err := p.db.Gateways.GetAssignment(t.Context(), "shared-dst", "u2")
	p.check(err)
	if u.Gateway == nil || u.Gateway.GatewayID != "shared-dst" || src != nil || dst == nil || dst.Epoch != 2 || dst.Source != "repair" || dst.State != "serving" || ptrStringValue(dst.UpdatedByOperationID) != id {
		t.Fatalf("recovery placement: mirror %+v source %+v target %+v", u.Gateway, src, dst)
	}
	op, err := p.db.Journal.GetOperation(t.Context(), id)
	p.check(err)
	if op == nil || op.Kind != "migrate-user" || op.Status != "succeeded" || ptrStringValue(op.GatewayID) != "shared-dst" || op.Input["fromGatewayId"] != "shared-src" {
		t.Fatalf("operation %+v", op)
	}
	rt, err := p.db.FleetRegistry.Get(t.Context(), "shared-src")
	p.check(err)
	if mounted, _ := rt.Heartbeat["mountedCustomers"].([]any); len(mounted) != 0 {
		t.Fatalf("source still reports %v mounted", mounted)
	}

	replay, replayBody := p.recover("", missingSharedBody(placementRow{"sourceUnchangedForAtLeastMs": missingSharedNow - 1}), "Idempotency-Key", "recover-bob")
	if replay != 409 || asString(replayBody["auditId"]) == "" {
		t.Fatalf("replay: %d %v", replay, replayBody)
	}
	p.observed = kube.GatewayPodDiagnostics{Status: kube.PodStatusReady, TotalPods: 1, ReadyPods: 1}
	p.user("u3", "carol", "shared-dst", nil)
	status, body = p.recover("", missingSharedBody(placementRow{"expectedTargetUsersAtMost": 0}))
	if status != 200 || body["outcome"] != "already-committed" || body["operationId"] != id {
		t.Fatalf("repeat after the source returned and the target filled: %d %v", status, body)
	}
	after, err := p.db.Gateways.GetAssignment(t.Context(), "shared-dst", "u2")
	p.check(err)
	if after.Revision != dst.Revision {
		t.Fatal("repeat rewrote the assignment")
	}
	ops, err := p.db.Journal.ListOperationsForUID(t.Context(), "u2", "migrate-user", nil)
	p.check(err)
	if len(ops) != 1 {
		t.Fatalf("recovery journaled %d operations", len(ops))
	}
}

package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type gatewayPortHarness struct {
	*placementFixture
	provisioned  []string
	provisionErr error
	account      string
}

func newGatewayPortHarness(t *testing.T) *gatewayPortHarness {
	t.Helper()
	return &gatewayPortHarness{placementFixture: &placementFixture{t: t, db: postgresAdminFixture(t), now: 9_000_000}, account: "gateway@example.test"}
}

func (h *gatewayPortHarness) call(method, path, body string) (int, map[string]any) {
	h.t.Helper()
	server := NewServer(ServerDeps{Store: h.db, Now: func() time.Time { return time.UnixMilli(h.now) },
		GatewayServiceAccount: h.account,
		PlatformArtifact:      map[string]any{"imageRepository": "registry.example/gateway", "imageTag": "platform-build"},
		ProvisionGatewayAuthSecret: func(_ context.Context, id, account string) error {
			h.provisioned = append(h.provisioned, id+"|"+account)
			return h.provisionErr
		},
		Identity: IdentityProviderFunc{Fn: func(context.Context, string) (VerifiedIdentity, error) {
			return VerifiedIdentity{OwnerID: "operator", Operator: true, OperatorOnly: true}, nil
		}},
	})
	defer server.Shutdown(context.Background())
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, "/api/admin"+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer operator")
	req.Header.Set("Content-Type", "application/json")
	server.Handler().ServeHTTP(w, req)
	var out map[string]any
	if w.Body.Len() > 0 {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			h.t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		}
	}
	return w.Code, out
}

func (h *gatewayPortHarness) gateway(id string) *platformstate.GatewayRoot {
	h.t.Helper()
	root, err := h.db.Gateways.GetRoot(h.t.Context(), id)
	h.check(err)
	return root
}

func (h *gatewayPortHarness) operation(id string) *platformstate.OperationRecord {
	h.t.Helper()
	op, err := h.db.Journal.GetOperation(h.t.Context(), id)
	h.check(err)
	return op
}

func TestPostgresGatewayCreationWritesTheRootItsFirstReleaseAndTheAddOperation(t *testing.T) {
	h := newGatewayPortHarness(t)
	status, body := h.call("POST", "/gateways", `{"gatewayId":"shared-canary"}`)
	if status != 202 || body["gatewayId"] != "shared-canary" || body["release"] != float64(1) || asString(body["operationId"]) == "" {
		t.Fatalf("create: %d %v", status, body)
	}
	root := h.gateway("shared-canary")
	if root == nil || root.DesiredStatus != "running" || root.LatestRelease != 1 || root.DesiredRelease != 1 || root.GatewayClass != "shared" || root.CreatedBy != "operator" {
		t.Fatalf("root %+v", root)
	}
	release, err := h.db.Gateways.GetRelease(t.Context(), "shared-canary", 1)
	h.check(err)
	if release == nil || release.Payload["imageTag"] != "platform-build" || release.SourceRelease != nil {
		t.Fatalf("release %+v", release)
	}
	op := h.operation(asString(body["operationId"]))
	if op == nil || op.Kind != "add-gateway" || op.Status != "pending" || ptrStringValue(op.CreatedBy) != "operator" || ptrStringValue(op.GatewayID) != "shared-canary" {
		t.Fatalf("operation %+v", op)
	}
	if len(h.provisioned) != 1 || h.provisioned[0] != "shared-canary|gateway@example.test" {
		t.Fatalf("auth secret provisioning %v", h.provisioned)
	}
}

func TestPostgresGatewayCreationRefusesBeforeAnySideEffect(t *testing.T) {
	h := newGatewayPortHarness(t)
	for _, tc := range []struct{ name, body string }{
		{"non-string id", `{"gatewayId":12345}`},
		{"upper case", `{"gatewayId":"Walter"}`},
		{"underscore", `{"gatewayId":"gw_test"}`},
		{"leading dash", `{"gatewayId":"-walter"}`},
		{"trailing dash", `{"gatewayId":"walter-"}`},
		{"too long", `{"gatewayId":"` + strings.Repeat("a", 33) + `"}`},
		{"outside the shared prefix", `{"gatewayId":"team-blue"}`},
		{"more than one word after the shared prefix", `{"gatewayId":"shared-team-green"}`},
		{"unknown class", `{"gatewayId":"shared-x","gatewayClass":"operator"}`},
		{"image profile of another class", `{"gatewayId":"shared-x","imageProfile":"isolated"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if status, body := h.call("POST", "/gateways", tc.body); status != 400 {
				t.Fatalf("%d %v", status, body)
			}
		})
	}
	ids, err := h.db.Gateways.ListRoots(t.Context(), platformstate.GatewayRootFilter{})
	h.check(err)
	if len(ids) != 0 || len(h.provisioned) != 0 {
		t.Fatalf("refused creation left %v roots and provisioned %v", ids, h.provisioned)
	}
}

func TestPostgresGatewayCreationWritesNothingWithoutItsAuthSecret(t *testing.T) {
	h := newGatewayPortHarness(t)
	h.account = ""
	if status, _ := h.call("POST", "/gateways", `{"gatewayId":"shared-noaccount"}`); status != 500 || len(h.provisioned) != 0 || h.gateway("shared-noaccount") != nil {
		t.Fatalf("missing service account: %d, provisioned %v", status, h.provisioned)
	}
	h.account = "gateway@example.test"
	h.provisionErr = errors.New("PERMISSION_DENIED on secretmanager.secrets.create")
	status, body := h.call("POST", "/gateways", `{"gatewayId":"shared-nosecret"}`)
	if status < 500 || h.gateway("shared-nosecret") != nil {
		t.Fatalf("failed secret provisioning: %d %v", status, body)
	}
	release, err := h.db.Gateways.GetRelease(t.Context(), "shared-nosecret", 1)
	h.check(err)
	if release != nil {
		t.Fatal("failed secret provisioning wrote a release")
	}
}

func TestPostgresGatewayPatchChangesOnlyDurableDesiredState(t *testing.T) {
	h := newGatewayPortHarness(t)
	h.root("shared-canary", nil)
	h.release("shared-canary", 1, "abc1234")
	h.user("uid-mounted", "mounted", "shared-canary", nil)
	for _, tc := range []struct{ name, body string }{
		{"no patch field", `{}`},
		{"unknown status", `{"desiredStatus":"burning"}`},
		{"retired status", `{"desiredStatus":"retired"}`},
		{"release beyond the latest", `{"desiredRelease":2}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if status, body := h.call("PATCH", "/gateways/shared-canary", tc.body); status != 400 {
				t.Fatalf("%d %v", status, body)
			}
			root := h.gateway("shared-canary")
			if root.DesiredStatus != "running" || root.LatestRelease != 1 || root.DesiredRelease != 1 || root.UpdatedBy != "fixture" {
				t.Fatalf("refused patch wrote %+v", root)
			}
		})
	}
	release, err := h.db.Gateways.GetRelease(t.Context(), "shared-canary", 1)
	h.check(err)
	if release.Payload["imageTag"] != "abc1234" {
		t.Fatalf("release payload changed: %v", release.Payload)
	}
	if status, _ := h.call("PATCH", "/gateways/shared-missing", `{"desiredStatus":"paused"}`); status != 404 {
		t.Fatalf("missing gateway: %d", status)
	}
	if status, body := h.call("PATCH", "/gateways/shared-canary", `{"desiredStatus":"paused"}`); status != 202 || h.gateway("shared-canary").DesiredStatus != "paused" {
		t.Fatalf("pause a mounted gateway: %d %v", status, body)
	}
}

func TestPostgresGatewayPatchWaitsOnlyForARuntimeRestartInFlight(t *testing.T) {
	for _, tc := range []struct {
		status string
		want   int
	}{{"pending", 409}, {"running", 409}, {"failed", 202}, {"succeeded", 202}} {
		t.Run(tc.status, func(t *testing.T) {
			h := newGatewayPortHarness(t)
			h.root("shared-canary", placementRow{"runtimeRestartFence": placementRow{"gatewayId": "shared-canary", "kind": "process", "attemptId": "restart-1", "phase": "dispatched"}})
			h.release("shared-canary", 1, "abc1234")
			h.check(h.db.Journal.CreateOperation(t.Context(), placementRow{"id": "restart-1", "kind": "restart-gateway", "status": tc.status, "createdBy": "fixture", "createdAt": 1, "gatewayId": "shared-canary", "input": placementRow{"gatewayId": "shared-canary"}, "steps": []any{}}))
			status, out := h.call("PATCH", "/gateways/shared-canary", `{"desiredStatus":"paused"}`)
			if status != tc.want {
				t.Fatalf("%d %v", status, out)
			}
			root := h.gateway("shared-canary")
			if tc.want == 409 && (out["code"] != "precondition-failed" || out["reasonCode"] != "runtime-restart-in-flight" || root.DesiredStatus != "running" || root.UpdatedBy != "fixture") {
				t.Fatalf("refused patch: %v, wrote %+v", out, root)
			}
			if tc.want == 202 && root.DesiredStatus != "paused" {
				t.Fatalf("patch after the restart settled left %s", root.DesiredStatus)
			}
		})
	}
}

func TestPostgresGatewayRetirementClaimsTheGatewayAndItsOperationTogether(t *testing.T) {
	h := newGatewayPortHarness(t)
	for _, tc := range []struct {
		id, query          string
		retainData, retain bool
	}{
		{"shared-full", "", false, false},
		{"shared-kept", "?retainData=true&retainServiceAccount=true", true, true},
	} {
		t.Run(tc.id, func(t *testing.T) {
			h.root(tc.id, nil)
			h.runtime(tc.id, h.ready(), nil)
			status, body := h.call("DELETE", "/gateways/"+tc.id+tc.query, "")
			opID := asString(body["operationId"])
			if status != 202 || opID == "" || body["retainData"] != tc.retainData || body["retainServiceAccount"] != tc.retain {
				t.Fatalf("%d %v", status, body)
			}
			root := h.gateway(tc.id)
			if root.DesiredStatus != "retired" || ptrIntValue(root.RetirementVersion) != 1 || root.RetirementClaim["operationId"] != opID || root.RetirementClaim["version"] != float64(1) {
				t.Fatalf("root %+v", root)
			}
			op := h.operation(opID)
			if op == nil || op.Kind != "retire-gateway" || ptrStringValue(op.CreatedBy) != "operator" || op.Input["gatewayId"] != tc.id || op.Input["retirementClaimVersion"] != float64(1) {
				t.Fatalf("operation %+v", op)
			}
			_, data := op.Input["retainData"]
			_, account := op.Input["retainServiceAccount"]
			if data != tc.retainData || account != tc.retain || tc.retainData && op.Input["retainData"] != true || tc.retain && op.Input["retainServiceAccount"] != true {
				t.Fatalf("retain options %v", op.Input)
			}
		})
	}
}

func TestPostgresGatewayRetirementRefusesWhileTheGatewayMayStillServe(t *testing.T) {
	h := newGatewayPortHarness(t)
	if status, _ := h.call("DELETE", "/gateways/shared-missing", ""); status != 404 {
		t.Fatalf("missing gateway: %d", status)
	}
	h.root("shared-assigned", nil)
	h.runtime("shared-assigned", h.ready(), nil)
	h.user("uid-carol", "carol", "shared-assigned", nil)
	h.root("shared-mounted", nil)
	h.runtime("shared-mounted", h.ready("alice", "bob"), nil)
	h.root("shared-dark", nil)
	h.root("shared-stale", nil)
	stale := h.ready()
	stale["lastHeartbeatAt"] = h.now - 200_000
	h.runtime("shared-stale", stale, nil)
	for _, id := range []string{"shared-assigned", "shared-mounted", "shared-dark", "shared-stale"} {
		t.Run(id, func(t *testing.T) {
			if status, body := h.call("DELETE", "/gateways/"+id, ""); status != 409 {
				t.Fatalf("%d %v", status, body)
			}
			if root := h.gateway(id); root.DesiredStatus != "running" || root.RetirementClaim != nil || root.RetirementVersion != nil {
				t.Fatalf("refused retirement claimed %+v", root)
			}
			ops, err := h.db.Journal.ListOperationsByStatus(t.Context(), []string{"pending", "running"})
			h.check(err)
			for _, op := range ops {
				if op.Kind == "retire-gateway" {
					t.Fatalf("refused retirement enqueued %s", op.ID)
				}
			}
		})
	}
}

package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

type gatewayPortHarness struct {
	*placementFixture
	provisioned  []string
	provisionErr error
	account      string
	builds       ReleaseAuthority
}

type onlyBuild ResolvedGatewayRelease

func (b *onlyBuild) ResolveBySourceSHA(_ context.Context, sha string) (*ResolvedGatewayRelease, error) {
	if sha != b.SourceSHA {
		return nil, errors.New("no build for " + sha)
	}
	return (*ResolvedGatewayRelease)(b), nil
}

func newGatewayPortHarness(t *testing.T) *gatewayPortHarness {
	t.Helper()
	return &gatewayPortHarness{placementFixture: &placementFixture{t: t, db: postgresAdminFixture(t), now: 9_000_000}, account: "gateway@example.test"}
}

func (h *gatewayPortHarness) call(method, path, body string) (int, map[string]any) {
	h.t.Helper()
	server := NewServer(ServerDeps{Store: h.db, Now: func() time.Time { return time.UnixMilli(h.now) },
		GatewayServiceAccount: h.account,
		ReleaseAuthority:      h.builds,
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
	const (
		malformed  = "valid gatewayId is required"
		notShared  = "invalid gateway ID for class"
		tooLong    = "shared-" + "abcdefghijklmnopqrstuvwxyz"
		allowedMax = "shared-" + "abcdefghijklmnopqrstuvwxy"
	)
	for _, tc := range []struct{ name, body, message string }{
		{"non-string id", `{"gatewayId":12345}`, malformed},
		{"upper case", `{"gatewayId":"shared-Walter"}`, malformed},
		{"underscore", `{"gatewayId":"shared-gw_test"}`, malformed},
		{"leading dash", `{"gatewayId":"-shared-walter"}`, malformed},
		{"trailing dash", `{"gatewayId":"shared-walter-"}`, malformed},
		{"33 characters", `{"gatewayId":"` + tooLong + `"}`, notShared},
		{"outside the shared prefix", `{"gatewayId":"team-blue"}`, notShared},
		{"more than one word after the shared prefix", `{"gatewayId":"shared-team-green"}`, notShared},
		{"unknown class", `{"gatewayId":"shared-x","gatewayClass":"operator"}`, `gatewayClass must be "shared": isolated gateways are created by activation`},
		{"image profile of another class", `{"gatewayId":"shared-x","imageProfile":"isolated"}`, "imageProfile does not match gatewayClass"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if status, body := h.call("POST", "/gateways", tc.body); status != 400 || body["message"] != tc.message {
				t.Fatalf("%d %v, want 400 %q", status, body, tc.message)
			}
		})
	}
	ids, err := h.db.Gateways.ListRoots(t.Context(), platformstate.GatewayRootFilter{})
	h.check(err)
	if len(ids) != 0 || len(h.provisioned) != 0 {
		t.Fatalf("refused creation left %v roots and provisioned %v", ids, h.provisioned)
	}
	if status, body := h.call("POST", "/gateways", `{"gatewayId":"`+allowedMax+`"}`); status != 202 || h.gateway(allowedMax) == nil {
		t.Fatalf("32 characters: %d %v", status, body)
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
	for _, id := range []string{"shared-source", "shared-target"} {
		h.root(id, nil)
		h.runtime(id, h.ready(), nil)
	}
	h.check(h.db.Journal.CreateOperation(t.Context(), placementRow{"id": "move-1", "kind": "migrate-user", "status": "running", "createdBy": "fixture", "createdAt": 1, "cutoverCommittedAt": 2, "inputUid": "uid-dave",
		"input": placementRow{"uid": "uid-dave", "fromGatewayId": "shared-source", "toGatewayId": "shared-target"}, "steps": []any{}}))
	for _, id := range []string{"shared-assigned", "shared-mounted", "shared-dark", "shared-stale", "shared-source", "shared-target"} {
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

func TestPostgresGatewayWritesRefuseFieldsTheyDoNotTake(t *testing.T) {
	h := newGatewayPortHarness(t)
	h.root("shared-canary", nil)
	h.release("shared-canary", 1, "abc1234")
	for _, field := range []string{
		`"imageRepository":"registry.example/other"`, `"imageTag":"latest"`, `"byosub":{"openai":{"secretName":"key"}}`,
		`"persistence":{"enabled":true}`, `"ownerUid":"uid-new"`, `"sizingTier":"m"`,
	} {
		if status, body := h.call("POST", "/gateways", `{"gatewayId":"shared-new",`+field+`}`); status != 400 || h.gateway("shared-new") != nil {
			t.Errorf("create with %s: %d %v", field, status, body)
		}
		status, body := h.call("PATCH", "/gateways/shared-canary", `{"desiredStatus":"paused",`+field+`}`)
		if root := h.gateway("shared-canary"); status != 400 || root.DesiredStatus != "running" || root.UpdatedBy != "fixture" {
			t.Errorf("patch with %s: %d %v, status %s", field, status, body, root.DesiredStatus)
		}
	}
	if status, body := h.call("POST", "/gateways", `{"gatewayId":"shared-canary"}`); status != 409 {
		t.Errorf("a taken gateway id: %d %v", status, body)
	}
	if len(h.provisioned) != 0 {
		t.Errorf("refused creation provisioned %v", h.provisioned)
	}
}

func TestPostgresANamedBuildIsLookedUpAndInstalled(t *testing.T) {
	h := newGatewayPortHarness(t)
	sha, other := strings.Repeat("a", 40), strings.Repeat("b", 40)
	if status, body := h.call("GET", "/gateway-releases/"+sha, ""); status != 503 {
		t.Errorf("lookup without a registry: %d %v", status, body)
	}
	image := map[string]any{"imageRepository": "registry.example/gateway", "imageTag": "named-build"}
	h.builds = &onlyBuild{SourceSHA: sha, ManifestDigest: "sha256:" + strings.Repeat("0", 64), OpenClawVersion: "2026.12.13", Payload: image, Artifact: image, PayloadHash: helm.CanonicalFingerprint(image)}
	if status, body := h.call("GET", "/gateway-releases/"+sha, ""); status != 200 || body["sourceSha"] != sha || body["openclawVersion"] != "2026.12.13" || body["payloadHash"] != helm.CanonicalFingerprint(image) || !reflect.DeepEqual(body["payload"], image) {
		t.Errorf("lookup: %d %v", status, body)
	}
	if status, body := h.call("GET", "/gateway-releases/"+other, ""); status != 404 {
		t.Errorf("unknown build: %d %v", status, body)
	}

	automatic := func(source string) string {
		return `{"gatewayId":"shared-cccccccccccc","reason":"minimum-replicas","sourceSha":"` + source + `","automationState":{"expectedSequence":null,"replacements":[]}}`
	}
	for body, path := range map[string]string{
		automatic("short"): "/shared-gateways", automatic(other): "/shared-gateways", `{"gatewayId":"shared-named","sourceSha":"` + other + `"}`: "/gateways",
	} {
		if status, out := h.call("POST", path, body); status < 400 {
			t.Errorf("%s: %d %v", body, status, out)
		}
	}
	for id, request := range map[string][2]string{
		"shared-cccccccccccc": {"/shared-gateways", automatic(sha)},
		"shared-named":        {"/gateways", `{"gatewayId":"shared-named","sourceSha":"` + sha + `"}`},
	} {
		if h.gateway(id) != nil {
			t.Fatalf("a refused build created %s", id)
		}
		if status, out := h.call("POST", request[0], request[1]); status != 202 {
			t.Fatalf("%s: %d %v", id, status, out)
		}
		release, err := h.db.Gateways.GetRelease(t.Context(), id, 1)
		h.check(err)
		if release == nil || !reflect.DeepEqual(release.Payload, image) || release.PayloadHash != helm.CanonicalFingerprint(image) {
			t.Errorf("%s installs %+v", id, release)
		}
	}
}

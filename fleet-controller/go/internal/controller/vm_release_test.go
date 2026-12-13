package controller

import (
	"context"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

type vmChartTransport struct{ mockKubeTransport }

func (m *vmChartTransport) Request(_ context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	if req.Method != "GET" {
		return nil, context.Canceled
	}
	if strings.Contains(req.Path, "/services/") {
		return &kube.HTTPResponse{Status: 200, Body: []byte(`{"status":{"loadBalancer":{"ingress":[{"ip":"10.0.0.1"}]}}}`)}, nil
	}
	if strings.Contains(req.Path, "/secrets/") {
		encoded := base64.StdEncoding.EncodeToString([]byte("fixture"))
		return &kube.HTTPResponse{Status: 200, Body: []byte(`{"data":{"token":"` + encoded + `","agent-store-dsn":"` + encoded + `","public-key":"` + encoded + `"}}`)}, nil
	}
	return nil, context.Canceled
}

func verifyPostgresVMRelease(t *testing.T, db *platformstate.Store) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("requires Helm")
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	dir := t.TempDir()
	ca, values := filepath.Join(dir, "ca"), filepath.Join(dir, "values.yaml")
	check(os.WriteFile(ca, []byte("fixture"), 0600))
	check(os.WriteFile(values, []byte("gatewayEdge:\n  enabled: true\n  publicAppOrigins: [https://app.example.com]\n"), 0600))
	id, uid, slug := "gw-alice", "u-alice", "alice"
	a := map[string]any{"leaseId": "lease", "generation": 3, "claimedByUid": uid}
	check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 2, "desiredRelease": 2, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "isolated", "profile": "isolated", "imageProfile": "isolated", "sizingTier": "s", "ownerUid": uid, "builderSlug": slug, "allocation": a}))
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: int64(1)}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "Alice"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "seed"}, func(tx *platformstate.Store) error {
		if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: id, UID: uid, Slug: slug, Source: "onboarding", State: "serving", Epoch: 1, CreatedAt: 1, UpdatedAt: 1}); err != nil {
			return err
		}
		return tx.Users.Patch(ctx, uid, map[string]any{"gateway": map[string]any{"gatewayId": id, "gatewayAssignedAt": 1}}, nil)
	}))
	check(db.Users.SetActivationLease(ctx, uid, map[string]any{"leaseId": "lease", "generation": 3, "targetGatewayId": id, "status": "active"}, platformstate.ActivationLeaseFence{HasLeaseID: true}))
	digest := "sha256:" + strings.Repeat("1", 64)
	tag := "aaaaaaa-oc2026.12.13@" + digest
	build := strings.Repeat("e", 40)
	image := func(name string) map[string]any {
		return map[string]any{"imageRepository": "registry/" + name, "imageTag": tag}
	}
	payload := image("octogee-gateway")
	payload["profileImages"] = map[string]any{"isolated": image("octogee-gateway-builder")}
	payload["gatewayEdgeImage"] = image("gateway-edge")
	payload["openclawSourceSha"] = build
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: id, Release: 2, CreatedAt: 1, CreatedBy: "fixture", Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}))
	check(db.Gateways.PutVMRuntime(ctx, id, map[string]any{"gatewayId": id, "builderIdentity": map[string]any{"ownerUid": uid, "builderSlug": slug, "leaseId": "lease", "generation": 3}}))
	vm := testVM{state: compute.VmDescription{ID: "123", Name: "name", Zone: "zone", InternalIP: "10.1.1.2", Status: "RUNNING", Metadata: map[string]string{"gateway-id": id, "octogee-owner-uid": uid}}}
	check(db.FleetRegistry.Create(ctx, map[string]any{"gatewayId": id, "runtime": "gce-vm", "createdAt": 1, "release": 1, "lifecycle": "serving", "helm": map[string]any{}, "lastError": map[string]any{}, "heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": 100}, "vm": map[string]any{"instanceName": "name", "zone": "zone", "instanceId": "123", "internalIp": "10.1.1.2", "status": "RUNNING", "startedAt": 10}, "vmInstance": map[string]any{"replicas": 1, "ownerUid": uid, "builderSlug": slug}}))
	d := deploymentReconciler{store: db, k8s: kube.NewClient("fixture", &vmChartTransport{}), vm: &vm, chart: "../../../../charts/octogee-gateway", chartFP: strings.Repeat("1", 64), namespace: "fixture", now: func() time.Time { return time.UnixMilli(200) }, env: map[string]string{"GATEWAY_VALUES_FILE": values, "GATEWAY_VM_KUBERNETES_CA_PATH": ca, "GATEWAY_VM_KUBERNETES_API_HOST": "10.0.0.2", "GATEWAY_COMPUTE_PROJECT_ID": "project", "GATEWAY_VM_SPEC_JSON": `{"desktop":"omarchy","serviceAccountEmail":"fixture"}`}}
	root, err := db.Gateways.GetRoot(ctx, id)
	check(err)
	check(d.convergeVMRelease(ctx, *root, &vm.state))
	bundle, revision, err := db.Gateways.GetVMRuntime(ctx, id)
	check(err)
	if bundle["imageTag"] != tag {
		t.Fatal("bundle not published")
	}
	if err := d.convergeVMRelease(ctx, *root, &vm.state); err == nil {
		t.Fatal("guest evidence missing")
	}
	_, again, err := db.Gateways.GetVMRuntime(ctx, id)
	check(err)
	if again != revision {
		t.Fatal("bundle repeatedly rewritten")
	}
	container := func(name, repo string) map[string]any {
		return map[string]any{"name": name, "running": true, "imageReference": "registry/" + repo + ":" + tag, "digests": []any{"registry/" + repo + "@" + digest}}
	}
	checks := []any{container("gateway", "octogee-gateway-builder"), container("gateway-edge", "gateway-edge")}
	check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vmImages": map[string]any{"instanceId": "123", "observedAt": 200, "containers": checks}, "openclawHealthyBuild": build}, nil))
	if err := d.convergeVMRelease(ctx, *root, &vm.state); err == nil {
		t.Fatal("stale heartbeat accepted")
	}
	check(db.FleetRegistry.Patch(ctx, id, map[string]any{"heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": 200}}, nil))
	check(d.convergeVMRelease(ctx, *root, &vm.state))
	after, err := db.Gateways.GetRoot(ctx, id)
	check(err)
	rt, err := db.FleetRegistry.Get(ctx, id)
	check(err)
	if after.LiveRelease == nil || *after.LiveRelease != 2 || rt.Release != 2 {
		t.Fatal("release did not advance")
	}
}

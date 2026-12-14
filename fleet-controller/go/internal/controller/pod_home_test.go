package controller

import (
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

type homeTransport struct {
	mockKubeTransport
	t       *testing.T
	claim   map[string]any
	creates int
}

func (h *homeTransport) Request(_ context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	const base = "/api/v1/namespaces/ns/persistentvolumeclaims"
	switch {
	case req.Method == "GET" && req.Path == base+"/octogee-gateway-gw-pod-data":
		if h.claim == nil {
			return &kube.HTTPResponse{Status: 404, Body: []byte("{}")}, nil
		}
		b, _ := json.Marshal(h.claim)
		return &kube.HTTPResponse{Status: 200, Body: b}, nil
	case req.Method == "DELETE" && req.Path == base+"/octogee-gateway-gw-pod-data":
		var obj map[string]any
		if json.Unmarshal(req.Body, &obj) != nil || nestedMap(obj, "preconditions")["uid"] != "pod-home" || nestedMap(obj, "preconditions")["resourceVersion"] != "11" {
			h.t.Fatal("unsafe pod home deletion")
		}
		h.claim = nil
		return &kube.HTTPResponse{Status: 200, Body: []byte("{}")}, nil
	case req.Method == "POST" && req.Path == base:
		h.creates++
		if err := json.Unmarshal(req.Body, &h.claim); err != nil {
			h.t.Fatal(err)
		}
		return &kube.HTTPResponse{Status: 201, Body: req.Body}, nil
	}
	h.t.Fatal(req.Method, req.Path)
	return nil, context.Canceled
}

func testPodHome(t *testing.T, db *platformstate.Store) {
	k := &homeTransport{t: t}
	runner := &captureHelm{}

	d := deploymentReconciler{store: db, k8s: kube.NewClient("ns", k), runner: runner, namespace: "ns", chart: "../../../../charts/octogee-gateway", chartFP: strings.Repeat("1", 64), beforeWrite: func(context.Context, platformstate.GatewayRoot) error { return nil }, record: func(context.Context, platformstate.GatewayRoot, helm.UpsertInstanceOpts, bool) error { return nil }}
	name := "small"
	root := platformstate.GatewayRoot{GatewayID: "gw-pod", GatewayClass: "isolated", ImageProfile: "isolated", SizingProfile: &name, DesiredStatus: "running", DesiredRelease: 1, LatestRelease: 1}
	tag := "aaaaaaa@sha256:" + strings.Repeat("a", 64)
	payload := map[string]any{"imageRepository": "reg/octogee-gateway", "imageTag": tag, "gatewayEdgeImage": map[string]any{"imageRepository": "reg/gateway-edge", "imageTag": tag}, "profileImages": map[string]any{"isolated": map[string]any{"imageRepository": "reg/octogee-gateway-builder", "imageTag": tag}}}
	rel := &platformstate.GatewayRelease{GatewayID: root.GatewayID, Release: 1, Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}
	run := func(wantErr bool, writes, claims int) {
		t.Helper()
		err := d.reconcilePod(t.Context(), root, rel, nil, nil, false)
		if (err != nil) != wantErr || len(runner.writes) != writes || k.creates != claims {
			t.Fatal(err, len(runner.writes), k.creates)
		}
	}

	run(true, 0, 0)
	if err := db.Gateways.CreateRoot(t.Context(), map[string]any{"gatewayId": root.GatewayID, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "isolated", "imageProfile": "isolated", "sizingTier": "s", "sizingProfile": "small"}); err != nil {
		t.Fatal(err)
	}
	current, err := db.Gateways.GetRoot(t.Context(), root.GatewayID)
	if err != nil || current == nil {
		t.Fatal(err)
	}
	root = *current
	d.apiEgress = func(context.Context) ([]string, error) { return nil, nil }
	run(true, 0, 0)
	root.BuilderAccess = map[string]any{"kubeApiServerEgressCidrs": []any{"10.0.0.12/32"}}
	fallback, _, err := d.releaseOptions(t.Context(), root, rel)
	if err != nil {
		t.Fatal(err)
	}
	d.apiEgress = func(context.Context) ([]string, error) { return []string{"10.0.0.10/32", "10.0.0.11/32"}, nil }
	run(false, 1, 1)
	if fallback.DeploymentIntentFingerprint == runner.writes[0].DeploymentIntentFingerprint || root.BuilderAccess["kubeApiServerEgressCidrs"].([]any)[0] != "10.0.0.12/32" {
		t.Fatal("runtime egress drift missed or mutated root")
	}

	if runner.writes[0].RollStrategy != "recreate" || nestedMap(nestedMap(nestedMap(k.claim, "spec"), "resources"), "requests")["storage"] != "2Gi" {
		t.Fatal(runner.writes[0], k.claim)
	}
	if _, err := exec.LookPath("helm"); err == nil {
		args, err := helm.BuildTemplateArgs(runner.writes[0], helm.ReleaseNameForGateway(root.GatewayID), "")
		if err != nil {
			t.Fatal(err)
		}
		args = append(args, "--set", "gatewayEdge.enabled=true", "--set-string", "gatewayEdge.publicAppOrigins[0]=https://app.example.com")
		out, err := exec.CommandContext(t.Context(), "helm", args...).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "claimName: octogee-gateway-gw-pod-data") || !strings.Contains(string(out), "type: Recreate") || !strings.Contains(string(out), "10.0.0.10/32") || !strings.Contains(string(out), "10.0.0.11/32") {
			t.Fatalf("pod chart %v %.400s", err, out)
		}
	}
	root.LiveRelease = &root.DesiredRelease
	run(false, 2, 1)
	nestedMap(k.claim, "spec")["accessModes"] = []any{"ReadWriteOnce"}
	run(true, 2, 1)
	meta := nestedMap(k.claim, "metadata")
	meta["uid"], meta["resourceVersion"] = "pod-home", "11"
	labels := nestedMap(meta, "labels")
	labels["octogee.ai/gateway-id"] = "other"
	if err := d.k8s.DeleteOwnedPodHome(t.Context(), d.namespace, root.GatewayID); err == nil || k.claim == nil {
		t.Fatal("unrelated home deleted")
	}
	labels["octogee.ai/gateway-id"] = root.GatewayID
	if err := d.k8s.DeleteOwnedPodHome(t.Context(), d.namespace, root.GatewayID); err != nil || k.claim != nil {
		t.Fatal("owned claim remained", err)
	}
	run(true, 2, 1)
	testPodBlockers(t, db)
}

package controller

import (
	"context"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/heartbeat"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"strings"
	"testing"
)

func TestHeartbeatTargetsVmAndCluster(t *testing.T) {
	vm := "gce-vm"
	rec := platformstate.FleetRegistryRecord{GatewayID: "a"}
	if got := fleetURL(rec, "test", "3003"); got != "http://octogee-gateway-a.test.svc.cluster.local:3003" {
		t.Fatal(got)
	}
	rec.Runtime = &vm
	rec.VM = map[string]any{"instanceName": "vm", "internalIp": "10.0.0.1"}
	if got := fleetURL(rec, "test", "3003"); got != "http://10.0.0.1:3003" {
		t.Fatal(got)
	}
	hb := heartbeatReport("a", "test", heartbeat.GatewayHeartbeatRecord{Status: "ready", Version: "build"})
	hb["lastHeartbeatAt"] = float64(1)
	if !sameHeartbeat(hb, heartbeatReport("a", "test", heartbeat.GatewayHeartbeatRecord{Status: "ready", Version: "build"}), 45000) {
		t.Fatal("unchanged report was rewritten")
	}
	if sameHeartbeat(hb, hb, 45001) {
		t.Fatal("stale report skipped")
	}
	if sameHeartbeat(hb, heartbeatReport("a", "test", heartbeat.GatewayHeartbeatRecord{Status: "ready", Version: "different"}), 2) {
		t.Fatal("changed report skipped")
	}
}

type captureHelm struct {
	helm.Runner
	writes []helm.UpsertInstanceOpts
}

func (r *captureHelm) UpsertInstance(_ context.Context, o helm.UpsertInstanceOpts) error {
	r.writes = append(r.writes, o)
	return nil
}
func TestReconcileUsesVerifiedImageAndGuardsInFlightCutover(t *testing.T) {
	runner := &captureHelm{}
	root := platformstate.GatewayRoot{GatewayID: "shared-a", GatewayClass: "shared", ImageProfile: "standard", DesiredStatus: "running", DesiredRelease: 2, LatestRelease: 2, Revision: "1"}
	tag := "aaaaaaa-oc2026.12.13@sha256:" + strings.Repeat("1", 64)
	payload := map[string]any{"imageRepository": "reg/octogee-gateway", "imageTag": tag, "gatewayEdgeImage": map[string]any{"imageRepository": "reg/gateway-edge", "imageTag": tag}}
	rel := &platformstate.GatewayRelease{GatewayID: root.GatewayID, Release: 2, Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}
	d := deploymentReconciler{runner: runner, namespace: "ns", chart: "/test", chartFP: "fingerprint", beforeWrite: func(context.Context, platformstate.GatewayRoot) error { return nil }, record: func(context.Context, platformstate.GatewayRoot, helm.UpsertInstanceOpts, bool) error { return nil }}
	if err := d.reconcilePod(context.Background(), root, rel, nil, nil, false); err != nil || len(runner.writes) != 1 {
		t.Fatalf("new gateway: %v", err)
	}
	o := runner.writes[0]
	if o.GatewayID != "shared-a" || o.ImageTag != tag || o.GatewayEdgeImageTag != tag || o.Namespace != "ns" || o.DeploymentIntentFingerprint == "" {
		t.Fatalf("incomplete upsert %+v", o)
	}
	root.RuntimeRestartFence = map[string]any{"operationId": "custodian"}
	if err := d.reconcilePod(context.Background(), root, rel, nil, nil, false); err != nil || len(runner.writes) != 1 {
		t.Fatalf("restart fence ignored: %v", err)
	}
	root.RuntimeRestartFence = nil
	rel.PayloadHash = "other"
	if err := d.reconcilePod(context.Background(), root, rel, nil, nil, false); err == nil || len(runner.writes) != 1 {
		t.Fatal("invalid release hash admitted")
	}
}

func TestReadinessChecksInstalledPair(t *testing.T) {
	tag := "release@sha256:" + strings.Repeat("1", 64)
	release := map[string]any{"imageRepository": "registry/gateway", "imageTag": tag, "gatewayEdgeImage": map[string]any{"imageRepository": "registry/gateway-edge", "imageTag": tag}}
	p := kube.K8sObject{Metadata: kube.ObjectMeta{UID: "uid", Name: "pod", Labels: map[string]string{"gateway-id": "g"}}, Status: map[string]any{"podIP": "10.0.0.1", "phase": "Running", "conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}}
	var spec, status []any
	for _, name := range []string{"gateway", "gateway-edge"} {
		spec = append(spec, map[string]any{"name": name, "image": "registry/" + name + ":" + tag})
		status = append(status, map[string]any{"name": name, "imageID": "registry/" + name + "@sha256:" + strings.Repeat("1", 64), "state": map[string]any{"running": map[string]any{}}})
	}
	p.Spec = map[string]any{"containers": spec}
	p.Status["containerStatuses"] = status
	if !podReady("g", p, release) || podReady("other", p, release) {
		t.Fatal("incorrect assignment")
	}
	for _, item := range status {
		c := item.(map[string]any)
		expected := c["imageID"]
		c["imageID"] = "registry/old@sha256:" + strings.Repeat("0", 64)
		if podReady("g", p, release) {
			t.Fatal("accepted stale installed image", c["name"])
		}
		c["imageID"] = expected
	}
}

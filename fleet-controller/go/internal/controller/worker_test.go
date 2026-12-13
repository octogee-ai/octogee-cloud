package controller

import (
	"context"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"strings"
	"testing"
	"time"
)

func TestReleaseOperationRequiresMatchingEvidence(t *testing.T) {
	const now = int64(1000000)
	live := 2
	tag := "a@sha256:" + strings.Repeat("a", 64)
	root := platformstate.GatewayRoot{GatewayID: "shared", GatewayClass: "shared", LiveRelease: &live, DesiredRelease: 2, DesiredStatus: "running"}
	op := platformstate.OperationRecord{ID: "op", Kind: "rollout", Input: map[string]any{"gatewayId": "shared", "targetRelease": float64(2), "imageTag": tag}}
	payload := map[string]any{"imageRepository": "registry/octogee-gateway", "imageTag": tag}
	rel := platformstate.GatewayRelease{GatewayID: "shared", Release: 2, Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}
	for _, tc := range []struct {
		version   string
		age       int64
		lifecycle string
		ready     bool
	}{
		{"a", 20, "serving", true}, {tag, 30, "serving", true}, {"old", 20, "serving", false}, {"a", 200000, "serving", false}, {"a", -1, "serving", false}, {"a", 20, "provisioning", false},
	} {
		rt := platformstate.FleetRegistryRecord{GatewayID: "shared", Release: 2, Lifecycle: tc.lifecycle, Heartbeat: map[string]any{"lastHeartbeatAt": float64(now - tc.age), "status": "ready", "version": tc.version}, Helm: map[string]any{"imageTag": tag, "imageRepository": payload["imageRepository"]}}
		result := evaluateRelease(op, &root, &rel, &rt, now)
		if result.done != tc.ready || result.failure != "" {
			t.Fatalf("%+v => %+v", tc, result)
		}
	}
	root.DesiredRelease++
	if r := evaluateRelease(op, &root, &rel, nil, now); r.failure == "" {
		t.Fatal("superseded rollout accepted")
	}
}
func TestOperationSelection(t *testing.T) {
	now := time.Unix(0, 0)
	later := int64(2)
	op := func(id, kind, gw, status string) platformstate.OperationRecord {
		return platformstate.OperationRecord{ID: id, Kind: kind, Status: status, Input: map[string]any{"gatewayId": gw}}
	}
	ops := []platformstate.OperationRecord{op("b", "rollout", "busy", "pending"), op("a", "unknown", "busy", "running"), op("c", "rollout", "idle", "pending"), op("d", "add-gateway", "idle", "pending"), op("e", "rollout", "later", "pending"), op("f", "unknown", "unknown", "pending")}
	ops[4].NextAttemptAt = &later
	out := selectOperations(ops, now.UnixMilli())
	if len(out) != 1 || out[0].ID != "c" {
		t.Fatalf("unexpected dispatch %+v", out)
	}
}

type testVM struct {
	compute.VmClient
	state  compute.VmDescription
	writes int
}

func (v *testVM) Get(context.Context, string, string) (*compute.VmDescription, error) {
	d := v.state
	return &d, nil
}
func (v *testVM) Start(context.Context, string, string) error {
	v.writes++
	v.state.Status = "RUNNING"
	return nil
}
func TestVMIdentityFence(t *testing.T) {
	uid := "owner"
	runtime := "gce-vm"
	root := platformstate.GatewayRoot{GatewayID: "gw", OwnerUID: &uid, GatewayClass: "isolated", DesiredStatus: "running"}
	rt := platformstate.FleetRegistryRecord{GatewayID: "gw", Runtime: &runtime, VM: map[string]any{"instanceName": "name", "instanceId": "123", "zone": "z"}}
	for _, tc := range []struct {
		owner, id string
		fail      bool
	}{{uid, "123", false}, {"other", "123", true}, {uid, "124", true}} {
		v := testVM{state: compute.VmDescription{Name: "name", Zone: "z", Status: "TERMINATED", ID: tc.id, Metadata: map[string]string{"octogee-owner-uid": tc.owner, "gateway-id": "gw"}}}
		obs, err := operateVM(context.Background(), &v, root, rt, "start", func(context.Context) error { return nil })
		if (err != nil) != tc.fail || tc.fail && v.writes > 0 || !tc.fail && (v.writes != 1 || obs.Status != "RUNNING") {
			t.Errorf("%+v: %+v %v", tc, obs, err)
		}
	}
}

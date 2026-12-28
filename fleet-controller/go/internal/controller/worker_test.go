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

func TestVMRouteAndPinnedBundle(t *testing.T) {
	kind := "gce-vm"
	rows := []platformstate.FleetRegistryRecord{
		{GatewayID: "running", Runtime: &kind, VM: map[string]any{"instanceId": "id", "status": "RUNNING", "internalIp": "10.0.0.1"}},
		{GatewayID: "parked", Runtime: &kind, VM: map[string]any{"instanceId": "other", "status": "SUSPENDED", "internalIp": "10.0.0.2"}},
		{GatewayID: "cluster", VM: map[string]any{"status": "RUNNING", "internalIp": "10.0.0.3"}},
	}
	routes, err := vmRoutes(rows)
	if err != nil || len(routes) != 1 || routes["running"] != "10.0.0.1" {
		t.Fatalf("%v %v", err, routes)
	}
	rows[0].VM["internalIp"] = "bad"
	if _, err := vmRoutes(rows); err == nil {
		t.Fatal("invalid address published")
	}
	digest := "@sha256:" + strings.Repeat("e", 64)
	part := func(name string) map[string]any {
		return map[string]any{"imageRepository": "reg/" + name, "imageTag": "pin" + digest}
	}
	payload := map[string]any{"profileImages": map[string]any{"isolated": part("gateway")}, "gatewayEdgeImage": part("edge")}
	uid, slug := "owner", "slug"
	root := platformstate.GatewayRoot{GatewayID: "running", OwnerUID: &uid, BuilderSlug: &slug, DesiredRelease: 1}
	bundle := map[string]any{"gatewayId": "running", "builderIdentity": map[string]any{"ownerUid": uid, "builderSlug": slug}, "hostAliases": map[string]any{"service": "10.0.0.4"}, "containers": []any{map[string]any{"name": "gateway", "image": "reg/gateway:pin" + digest}, map[string]any{"name": "gateway-edge", "image": "reg/edge:pin" + digest}}}
	rel := platformstate.GatewayRelease{GatewayID: "running", Release: 1, Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}
	if err := verifyPinnedBundle(root, bundle, &rel, "10.0.0.4"); err != nil {
		t.Fatal(err)
	}
	if err := verifyPinnedBundle(root, bundle, &rel, "10.0.0.5"); err == nil {
		t.Fatal("stale bridge permitted")
	}
	bundle["containers"].([]any)[0].(map[string]any)["image"] = "reg/gateway:mutable"
	if err := verifyPinnedBundle(root, bundle, &rel, "10.0.0.4"); err == nil {
		t.Fatal("stale image permitted")
	}
}

type exhaustedSpot struct {
	testVM
	events []string
}

func (v *exhaustedSpot) SetProvisioningModel(_ context.Context, _, _ string, model compute.ProvisioningModel) error {
	v.events = append(v.events, string(model))
	v.state.ProvisioningModel = model
	return nil
}
func (v *exhaustedSpot) Start(context.Context, string, string) error {
	v.events = append(v.events, "start")
	if v.state.ProvisioningModel == compute.ProvisioningSpot {
		return &compute.ComputeError{Reason: "ZONE_RESOURCE_POOL_EXHAUSTED"}
	}
	v.state.Status = "RUNNING"
	return nil
}

func TestVMPreemptionRetriesSpotAndChecksCustodyBeforeFallback(t *testing.T) {
	uid, runtime := "user", "gce-vm"
	root := platformstate.GatewayRoot{GatewayID: "gw", GatewayClass: "isolated", DesiredStatus: "running", OwnerUID: &uid}
	rt := platformstate.FleetRegistryRecord{GatewayID: "gw", Runtime: &runtime, VMSpec: map[string]any{"provisioningModel": "SPOT"}, VM: map[string]any{"instanceName": "vm", "instanceId": "1", "zone": "z", "stopReason": "preempted"}}
	for _, fail := range []bool{true, false} {
		v := &exhaustedSpot{}
		v.state = compute.VmDescription{ID: "1", Name: "vm", Zone: "z", Metadata: map[string]string{"gateway-id": "gw", "octogee-owner-uid": uid}, Status: "TERMINATED", ProvisioningModel: compute.ProvisioningStandard}
		_, err := operateVM(t.Context(), v, root, rt, "start", func(context.Context) error {
			if fail && len(v.events) == 2 {
				return context.Canceled
			}
			return nil
		})
		want := "SPOT,start,STANDARD,start"
		if fail {
			want = "SPOT,start"
		}
		if (err != nil) != fail || strings.Join(v.events, ",") != want {
			t.Fatalf("events %v err %v", v.events, err)
		}
	}
}

func TestReleaseConcurrency(t *testing.T) {
	vm, cluster := "builder-vm", "cluster"
	roll := func(id string, lane *string) platformstate.OperationRecord {
		return platformstate.OperationRecord{Kind: "rollout", ID: id, Status: "pending", RolloutLane: lane, Input: map[string]any{"gatewayId": id}}
	}
	for _, tc := range []struct {
		a, b  *string
		count int
	}{
		{&vm, &cluster, 2}, {&vm, &vm, 1}, {&cluster, &cluster, 1}, {nil, &cluster, 1}, {&vm, nil, 1},
	} {
		if got := selectOperations([]platformstate.OperationRecord{roll("first", tc.a), roll("second", tc.b)}, 0); len(got) != tc.count {
			t.Fatalf("bad lane count %d", len(got))
		}
	}
	prior := platformstate.OperationRecord{ID: "prior", Kind: "migrate-user", Status: "running", UserMigrationV2: map[string]any{"sourceGatewayId": "source", "targetGatewayId": "target"}}
	got := selectOperations([]platformstate.OperationRecord{prior, roll("source", &vm), roll("target", &cluster), roll("z", &cluster)}, 0)
	if len(got) != 1 || got[0].ID != "z" {
		t.Fatal(got)
	}
	cutover := int64(1)
	leaving := platformstate.OperationRecord{ID: "leaving", Kind: "migrate-user", Status: "running", CutoverCommittedAt: &cutover, Input: map[string]any{"fromGatewayId": "source", "toGatewayId": "target"}}
	got = selectOperations([]platformstate.OperationRecord{leaving, roll("source", &vm), roll("target", &cluster), roll("z", &cluster)}, 0)
	if len(got) != 1 || got[0].ID != "z" {
		t.Fatalf("a move past its cutover released a gateway before it finished: %+v", got)
	}
}

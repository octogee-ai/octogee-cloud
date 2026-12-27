package adminapi

import (
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

func TestRetainedLeaseReturnRequiresCurrentOwner(t *testing.T) {
	id := "vm-a"
	uid := "u"
	user := &platformstate.PlatformUserRecord{UID: uid, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: id}, ActivationLease: platformstate.UserActivationLease{"leaseId": "lease", "generation": float64(2), "status": "active", "targetGatewayId": id}}
	root := &platformstate.GatewayRoot{GatewayID: id, GatewayClass: "isolated", OwnerUID: &uid, Allocation: &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", ClaimedByUID: uid, LeaseID: "lease", Generation: 2}}
	assignment := &platformstate.GatewayAssignment{GatewayID: id, UID: uid, State: "serving"}
	valid := func() bool { return leaseOwned(user, root, assignment, "lease", 2) }
	if !valid() {
		t.Fatal("serving lease rejected")
	}
	if leaseOwned(user, root, assignment, "lease", 1) {
		t.Fatal("stale generation admitted")
	}
	assignment.State = "quiescing"
	if valid() {
		t.Fatal("draining lease admitted")
	}
	assignment.State = "serving"
	root.Allocation.ClaimedByUID = "other"
	if valid() {
		t.Fatal("other owner admitted")
	}
	root.Allocation.ClaimedByUID = uid
	root.RetirementClaim = map[string]any{}
	if valid() {
		t.Fatal("retiring gateway admitted")
	}
}
func TestRetainedGuestRequiresCurrentBootAndBothImageDigests(t *testing.T) {
	kind := "gce-vm"
	rel := 2
	tag := "aaaaaaa-oc2026.12.13@sha256:" + strings.Repeat("1", 64)
	sha := strings.Repeat("b", 40)
	base := "registry/project/repo/"
	image := func(name string) map[string]any {
		return map[string]any{"imageRepository": base + name, "imageTag": tag}
	}
	payload := image("octogee-gateway")
	payload["openclawSourceSha"] = sha
	payload["profileImages"] = map[string]any{"isolated": image("octogee-gateway-builder")}
	payload["gatewayEdgeImage"] = image("gateway-edge")
	container := func(name, repo string) map[string]any {
		return map[string]any{"name": name, "running": true, "imageReference": base + repo + ":" + tag, "digests": []any{base + repo + "@sha256:" + strings.Repeat("1", 64)}}
	}
	gateway, edge := container("gateway", "octogee-gateway-builder"), container("gateway-edge", "gateway-edge")
	root := platformstate.GatewayRoot{GatewayID: "g", GatewayClass: "isolated", DesiredStatus: "paused", LiveRelease: &rel, DesiredRelease: rel}
	rt := &platformstate.FleetRegistryRecord{Release: rel, Runtime: &kind, VM: map[string]any{"status": "SUSPENDED", "instanceId": "v", "startedAt": 11}, VMImages: map[string]any{"instanceId": "v", "observedAt": 12, "containers": []any{gateway, edge}}}
	valid := func() bool { return GuestInstalled(root, rt, payload, 100) }
	if !valid() {
		t.Fatal("retained guest not installed")
	}
	rt.VMImages["observedAt"] = 10
	if valid() {
		t.Fatal("old boot was accepted")
	}
	rt.VMImages["observedAt"] = 12
	edge["digests"] = []any{"registry/project/previous/gateway-edge@sha256:" + strings.Repeat("1", 64)}
	if !valid() {
		t.Fatal("identical image first pulled from another repository was rejected")
	}
	edge["digests"] = []any{base + "gateway-edge@sha256:" + strings.Repeat("2", 64)}
	if valid() {
		t.Fatal("different image digest was accepted")
	}
	edge["digests"] = []any{}
	if valid() {
		t.Fatal("missing digest was accepted")
	}
	rt.VMImages["containers"] = []any{gateway, gateway}
	if valid() {
		t.Fatal("missing edge was accepted")
	}
	rt.VMImages["containers"] = []any{gateway, container("gateway-edge", "gateway-edge")}
	root.DesiredStatus = "running"
	rt.VM["status"] = "RUNNING"
	if valid() {
		t.Fatal("no recent heartbeat")
	}
	rt.Lifecycle = "serving"
	rt.OpenClawHealthyBuild = sha
	rt.Heartbeat = map[string]any{"status": "ready", "lastHeartbeatAt": 99}
	if !valid() {
		t.Fatal("healthy active guest not recognized")
	}
}
func TestRetainedPrewarmLatestAttemptWins(t *testing.T) {
	gw := "g"
	op := platformstate.OperationRecord{Kind: "prewarm-gateway", GatewayID: &gw, Status: "succeeded", CreatedAt: 10, Input: map[string]any{"mode": "guest-release", "environmentRollout": true}, Output: map[string]any{"prewarmState": "parked", "release": 3}}
	if lastPrewarm([]platformstate.OperationRecord{op}, gw)["release"] != 3 {
		t.Fatal("missing prewarm")
	}
	next := op
	next.Status = "failed"
	next.CreatedAt++
	if lastPrewarm([]platformstate.OperationRecord{next, op}, gw) != nil {
		t.Fatal("stale prewarm")
	}
}

func TestRetainedCustomerOptionalManager(t *testing.T) {
	for _, manager := range []string{"", "cowboy", "operator", "unexpected"} {
		user := &platformstate.PlatformUserRecord{UID: "fixture"}
		user.OpenClaw.ManagedBy = manager
		for _, pinned := range []bool{true, false} {
			got := retainedCustomer(user, pinned)
			value, present := got["managedBy"]
			if present != (manager != "") || present && value != manager || got["durableSelection"] != pinned {
				t.Errorf("manager %q, pinned %t: got manager %v (present %t), pinned %v", manager, pinned, value, present, got["durableSelection"])
			}
		}
	}
}

func TestParkedOperatorAllocationAfterHoldRelease(t *testing.T) {
	const id, uid, slug, shared = "vm-a", "u", "alice", "shared-a"
	owner := platformstate.PlatformUserRecord{UID: uid, Slug: new(slug), Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: shared},
		ActivationLease: platformstate.UserActivationLease{"status": "parked", "leaseId": "customer", "generation": float64(2), "targetGatewayId": id}}
	owner.OpenClaw.ManagedBy = "cowboy"
	owner.Home.HomeDisk = map[string]any{"id": "123"}
	root := platformstate.GatewayRoot{GatewayID: id, GatewayClass: "isolated", DesiredStatus: "paused", OwnerUID: new(uid), BuilderSlug: new(slug), LiveRelease: new(1), DesiredRelease: 1, LatestRelease: 1,
		Allocation: &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", ClaimedByUID: uid, LeaseID: "operator-prior", Generation: 2}}
	tag := "v1@sha256:" + strings.Repeat("a", 64)
	payload := map[string]any{"imageRepository": "repo/gateway", "imageTag": tag, "gatewayEdgeImage": map[string]any{"imageRepository": "repo/edge", "imageTag": tag}, "openclawSourceSha": strings.Repeat("b", 40)}
	s := fleetSnapshot{
		fleetRequest: fleetRequest{target: &ResolvedGatewayRelease{Payload: payload}},
		users:        map[string]platformstate.PlatformUserRecord{uid: owner},
		runtimes:     map[string]*platformstate.FleetRegistryRecord{id: {Release: 1, Runtime: new("gce-vm"), VM: map[string]any{"instanceId": "321", "status": "SUSPENDED"}}},
		releases:     map[string]map[int]platformstate.GatewayRelease{id: {1: {GatewayID: id, Release: 1, Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}}},
	}
	work := releaseWork{shared: map[string]bool{shared: true}, serving: map[string][]platformstate.GatewayAssignment{uid: {{GatewayID: shared, UID: uid, Slug: slug, State: "serving"}}}}
	if d := s.assessment(root, work); d.State != "deferred" || d.Action != "none" {
		t.Fatalf("operator prewarm after hold release: %+v", d)
	}
	root.Allocation.LeaseID = "customer"
	if d := s.assessment(root, work); d.State != "pending" || d.Action != "prewarm" {
		t.Fatalf("customer prewarm suppressed: %+v", d)
	}
}

func TestUntouchedBackgroundPrewarmClassification(t *testing.T) {
	gw := "vm-a"
	base := platformstate.OperationRecord{
		Kind:      "prewarm-gateway",
		Status:    "pending",
		GatewayID: &gw,
		Input:     map[string]any{"mode": "guest-release", "environmentRollout": true},
	}
	if !UntouchedBackgroundPrewarm(base, gw) {
		t.Fatal("expected untouched environment prewarm to match")
	}
	manual := base
	manual.Input = map[string]any{"mode": "guest-release"}
	if !UntouchedBackgroundPrewarm(manual, gw) {
		t.Fatal("expected untouched manual guest-release prewarm to match")
	}
	if UntouchedBackgroundPrewarm(base, "vm-other") {
		t.Fatal("matched different gateway")
	}
	for _, mutate := range []func(*platformstate.OperationRecord){
		func(o *platformstate.OperationRecord) { o.Kind = "rollout" },
		func(o *platformstate.OperationRecord) { o.Status = "running" },
		func(o *platformstate.OperationRecord) { o.StartedAt = new(int64) },
		func(o *platformstate.OperationRecord) { o.FirstStartedAt = new(int64) },
		func(o *platformstate.OperationRecord) { o.Steps = []any{"booting"} },
		func(o *platformstate.OperationRecord) { o.Output = map[string]any{"prewarmState": "booting"} },
		func(o *platformstate.OperationRecord) { o.Input["operatorMove"] = "move-1" },
		func(o *platformstate.OperationRecord) { o.Input["leaseId"] = "operator-1" },
		func(o *platformstate.OperationRecord) { o.Input["operatorReturn"] = "ret-1" },
		func(o *platformstate.OperationRecord) { o.Input["mode"] = "other" },
	} {
		op := base
		op.Input = map[string]any{"mode": "guest-release", "environmentRollout": true}
		mutate(&op)
		if UntouchedBackgroundPrewarm(op, gw) {
			t.Fatalf("misclassified non-untouched prewarm: %+v", op)
		}
	}
}

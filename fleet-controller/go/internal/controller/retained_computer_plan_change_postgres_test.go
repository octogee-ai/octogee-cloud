package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

type planRow = map[string]any

type retainedPlan struct {
	tier     string
	computer planRow
}

// One plan without a home disk and three computer plans that differ the way
// sellable plans do: in home size, machine type and provisioning model.
func retainedPlans() map[string]retainedPlan {
	vm := func(machine, model string, home int) planRow {
		return planRow{"runtime": "gce-vm", "desktop": "omarchy", "machineType": machine, "provisioningModel": model, "homeSizeGiB": home, "bootDisk": planRow{"type": "pd-ssd", "sizeGb": 80}}
	}
	return map[string]retainedPlan{
		"small":  {"s", planRow{"runtime": "cluster", "homeStorage": "emptyDir", "homeSizeGiB": 4}},
		"medium": {"m", vm("e2-standard-2", "SPOT", 10)},
		"large":  {"m", vm("e2-standard-2", "STANDARD", 50)},
		"xlarge": {"l", vm("e2-standard-4", "STANDARD", 100)},
	}
}

type retainedFleet struct {
	db     *platformstate.Store
	source string
	now    func() time.Time
}

// An owner whose earlier gateway was retired while the computer and its home
// disk were kept.
type retainedOwner struct {
	*retainedFleet
	t                         *testing.T
	uid, slug, instance, disk string
	vm                        *detachedFixture
	controller                *deploymentReconciler
}

func (o *retainedOwner) check(err error) {
	o.t.Helper()
	if err != nil {
		o.t.Fatal(err)
	}
}

func newRetainedFleet(t *testing.T) *retainedFleet {
	t.Helper()
	db, cleanup := openWakeTestStore(t)
	t.Cleanup(cleanup)
	f := &retainedFleet{db: db, source: "shared-plans", now: func() time.Time { return time.UnixMilli(200) }}
	ctx, check := t.Context(), (&retainedOwner{t: t}).check
	profiles := planRow{}
	for name, plan := range retainedPlans() {
		profiles[name] = planRow{"isolation": "isolated", "sizingTier": plan.tier, "computer": plan.computer}
	}
	check(db.Config.PatchOrchestrator(ctx, planRow{"sizingProfiles": profiles}, ""))
	payload := rebindPayload()
	check(db.Gateways.CreateRoot(ctx, planRow{"gatewayId": f.source, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: f.source, Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}))
	return f
}

func (f *retainedFleet) owner(t *testing.T, slug, plan string, number int) *retainedOwner {
	t.Helper()
	ctx := t.Context()
	o := &retainedOwner{retainedFleet: f, t: t, uid: "u-" + slug, slug: slug, instance: "81" + string(rune('0'+number)) + "9", disk: "81" + string(rune('0'+number)) + "8"}
	prior, owned := "gw-old-"+slug, retainedPlans()[plan].computer
	home := planRow{"id": o.disk, "projectId": "project", "zone": "zone", "name": slug + "-home", "source": "projects/project/zones/zone/disks/" + slug + "-home", "sizeGb": owned["homeSizeGiB"]}
	kept := planRow{"gatewayId": prior, "instanceName": slug + "-vm", "instanceId": o.instance, "zone": "zone", "parkedAt": 1, "checkpoint": planRow{"outcome": "stale"}}
	o.check(f.db.Users.Create(ctx, platformstate.NewUserRecord{UID: o.uid, CreatedAt: 1}))
	o.check(f.db.Users.Admit(ctx, o.uid, platformstate.AdmitUserInput{Slug: slug, Persona: planRow{"name": "Plan"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	o.check(f.db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: f.source, UID: o.uid, Slug: slug, Source: "onboarding", State: "serving", Epoch: 1, CreatedAt: 1, UpdatedAt: 1}))
	o.check(f.db.Users.Patch(ctx, o.uid, planRow{"openclaw": planRow{"status": "complete"}, "gateway": planRow{"gatewayId": f.source, "gatewayAssignedAt": 1}, "home": planRow{"homeDisk": home, "computer": kept}}, nil))
	o.vm = &detachedFixture{firstVMFixture: &firstVMFixture{home: home, retained: true}}
	o.vm.state = compute.VmDescription{
		ID: o.instance, Name: slug + "-vm", Zone: "zone", Status: "SUSPENDED", InternalIP: "10.0.0.4", MetadataFingerprint: "finger",
		MachineType: owned["machineType"].(string), ProvisioningModel: compute.ProvisioningModel(owned["provisioningModel"].(string)),
		Labels:          map[string]string{"octogee-owner-uid": o.uid, "octogee-environment": "test", "purpose": "octogee-computer", "octogee-gateway-id": prior},
		Metadata:        map[string]string{"gateway-id": prior, "octogee-owner-uid": o.uid, "octogee-computer-desktop": "omarchy"},
		ServiceAccounts: []compute.ServiceAccount{{Email: "fixture", Scopes: []string{"https://www.googleapis.com/auth/cloud-platform", "https://www.googleapis.com/auth/userinfo.email"}}},
	}
	o.controller = &deploymentReconciler{store: f.db, vm: o.vm, releaseEnvironment: "test", now: f.now, env: map[string]string{
		"GATEWAY_VM_SPEC_JSON": `{"desktop":"omarchy","serviceAccountEmail":"fixture","zones":["zone"],"imageFamily":"family","subnetwork":"fixture"}`,
	}}
	return o
}

// The last return left the computer powered off, so its scheduler still has
// to be retired when it next starts.
func (o *retainedOwner) poweredOff() {
	o.t.Helper()
	o.vm.state.Status = "TERMINATED"
	home := o.vm.home
	o.check(o.db.Users.SetFence(o.t.Context(), o.uid, "pendingNativeSchedulerRetirement", planRow{
		"uid": o.uid, "slug": o.slug, "sourceGatewayId": "gw-old-" + o.slug, "sharedGatewayId": o.source, "returnOperationId": "past-return", "migrationId": "handoff",
		"homeDiskId": home["id"], "homeDiskSource": home["source"], "instanceId": o.instance, "instanceName": o.vm.state.Name, "zone": "zone", "cutoverCommittedAt": 100, "completedAt": 150,
	}, "absent"))
}

func (o *retainedOwner) request(plan string, generation int, from []string) {
	o.t.Helper()
	lease := planRow{"leaseId": "lease", "generation": generation, "builderSlug": o.slug, "sourceGatewayId": o.source, "sourceAssignmentEpoch": 1, "status": "requested", "entitlementTier": plan, "sizingTier": retainedPlans()[plan].tier}
	fence := platformstate.ActivationLeaseFence{HasLeaseID: true}
	if from != nil {
		fence = platformstate.ActivationLeaseFence{Statuses: from}
	}
	o.check(o.db.Users.SetActivationLease(o.t.Context(), o.uid, lease, fence))
}

func (o *retainedOwner) post(path, plan string, generation int) (int, map[string]any) {
	o.t.Helper()
	handler := adminapi.NewServer(adminapi.ServerDeps{
		Store: o.db, InternalServiceKey: "fixture", Now: o.now,
		ReadSizingKey: func(context.Context, string) (string, error) { return plan, nil },
		VerifyHome:    o.controller.verifyHome,
	}).Handler()
	body, _ := json.Marshal(planRow{"leaseId": "lease", "generation": generation, "sourceGatewayId": o.source, "sourceAssignmentEpoch": 1, "sizingKey": plan, "sizingTier": retainedPlans()[plan].tier})
	r := httptest.NewRequest(http.MethodPost, "/api/admin/users/"+o.uid+path, strings.NewReader(string(body)))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Internal-Service-Key", "fixture")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func (o *retainedOwner) record() *platformstate.PlatformUserRecord {
	o.t.Helper()
	u, err := o.db.Users.Get(o.t.Context(), o.uid)
	o.check(err)
	return u
}

func (o *retainedOwner) gateways() []platformstate.GatewayRoot {
	o.t.Helper()
	roots, err := o.db.Gateways.ListRoots(o.t.Context(), platformstate.GatewayRootFilter{GatewayClass: "isolated", OwnerUID: o.uid})
	o.check(err)
	return roots
}

func (o *retainedOwner) keptUntouched() {
	o.t.Helper()
	u := o.record()
	if u.Home.HomeDisk["id"] != o.disk || u.Home.Computer["instanceId"] != o.instance || o.vm.starts+o.vm.stops+o.vm.bindings+o.vm.writes != 0 || o.vm.state.ID != o.instance {
		o.t.Fatalf("the kept computer or its home disk changed: %v %v", u.Home.HomeDisk, u.Home.Computer)
	}
}

const allocatePath, preparePath = "/isolated-gateway/allocate", "/home/prepare"

func TestPostgresPlanChangeWithARetainedComputer(t *testing.T) {
	f := newRetainedFleet(t)
	for i, tc := range []struct {
		name, computer, plan string
		poweredOff           bool
		refusal              string
	}{
		{name: "same computer plan", computer: "medium", plan: "medium"},
		{name: "plan without a home disk", computer: "medium", plan: "small"},
		{name: "plan without a home disk after a larger computer", computer: "xlarge", plan: "small"},
		{name: "plan without a home disk while the computer is powered off", computer: "medium", plan: "small", poweredOff: true, refusal: "scheduler-retirement-pending"},
		{name: "larger home and another provisioning model", computer: "medium", plan: "large", refusal: "retained-computer-plan-mismatch"},
		{name: "larger home and another machine type", computer: "large", plan: "xlarge", refusal: "retained-computer-plan-mismatch"},
		{name: "smaller home", computer: "xlarge", plan: "large", refusal: "retained-computer-plan-mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := f.owner(t, "owner"+string(rune('a'+i)), tc.computer, i)
			if tc.poweredOff {
				o.poweredOff()
			}
			o.request(tc.plan, 2, nil)
			wanted := retainedPlans()[tc.plan].computer
			if wanted["runtime"] == "gce-vm" {
				status, out := o.post(preparePath, tc.plan, 2)
				if tc.refusal == "" && status != 200 || tc.refusal != "" && (status != 409 || out["reasonCode"] != tc.refusal) {
					t.Fatalf("home preparation: %d %v", status, out)
				}
			}
			status, out := o.post(allocatePath, tc.plan, 2)
			o.keptUntouched()
			roots, lease := o.gateways(), o.record().ActivationLease
			if tc.refusal != "" {
				if status != 409 || out["reasonCode"] != tc.refusal || len(roots) != 0 || lease["status"] != "requested" || lease["targetGatewayId"] != nil {
					t.Fatalf("expected a %s refusal that changes nothing: %d %v, lease %v, %d gateways", tc.refusal, status, out, lease, len(roots))
				}
				return
			}
			if status != 200 || out["outcome"] != "allocated" || len(roots) != 1 || roots[0].GatewayID != out["gatewayId"] || lease["status"] != "provisioning" || lease["targetGatewayId"] != out["gatewayId"] {
				t.Fatalf("no Builder for the %s plan: %d %v, lease %v", tc.plan, status, out, lease)
			}
			if ephemeral := roots[0].Allocation.EphemeralHomeGiB; (wanted["runtime"] == "cluster") != (ephemeral != nil && *ephemeral == 4) {
				t.Fatalf("Builder home does not follow the %s plan: %v", tc.plan, ephemeral)
			}
			if again, repeat := o.post(allocatePath, tc.plan, 2); again != 200 || repeat["gatewayId"] != out["gatewayId"] || len(o.gateways()) != 1 {
				t.Fatalf("repeated allocation: %d %v", again, repeat)
			}
		})
	}
}

// The owner leaves a computer plan for a plan without a home disk, uses a
// Builder there, and returns to the computer plan. The same computer and the
// same home disk must come back.
func TestPostgresRetainedComputerReturnsAfterAPlanWithoutAHomeDisk(t *testing.T) {
	f := newRetainedFleet(t)
	ctx := t.Context()
	o := f.owner(t, "roundtrip", "medium", 9)
	o.controller.k8s, o.controller.chart, o.controller.chartFP, o.controller.namespace = kube.NewClient("fixture", &vmChartTransport{}), "../../../../charts/octogee-gateway", strings.Repeat("1", 64), "fixture"
	o.controller.env = rebindEnv(t)
	o.controller.beforeWrite = o.controller.checkWrite

	o.request("small", 2, nil)
	status, out := o.post(allocatePath, "small", 2)
	o.keptUntouched()
	if status != 200 || out["outcome"] != "allocated" {
		t.Fatalf("no Builder on the plan without a home disk: %d %v", status, out)
	}
	cluster := out["gatewayId"].(string)

	// The Builder session ends: its gateway is retired and the owner asks
	// again after returning to the computer plan.
	retired := "retire-" + cluster
	o.check(f.db.Journal.CreateOperation(ctx, planRow{"id": retired, "kind": "retire-gateway", "status": "succeeded", "createdAt": 210, "createdBy": "fixture", "completedAt": 220, "gatewayId": cluster, "input": planRow{"gatewayId": cluster, "retirementClaimVersion": 1}, "output": planRow{"gatewayId": cluster, "ownerUid": o.uid}, "steps": []any{}}))
	o.check(f.db.Gateways.PatchRoot(ctx, cluster, planRow{"desiredStatus": "retired", "retirementVersion": 1, "retirementClaim": planRow{"version": 1, "claimedAt": 210, "phase": "claimed", "operationId": retired, "previousDesiredStatus": "running"}}, nil))
	o.request("medium", 3, []string{"provisioning"})
	o.keptUntouched()

	if status, out := o.post(preparePath, "medium", 3); status != 200 || out["state"] != "ready" {
		t.Fatalf("home preparation after the return: %d %v", status, out)
	}
	status, out = o.post(allocatePath, "medium", 3)
	if status != 200 || out["outcome"] != "allocated" {
		t.Fatalf("no computer after the return: %d %v", status, out)
	}
	id := out["gatewayId"].(string)
	o.check(f.db.FleetRegistry.Create(ctx, rebindRegistry(id)))
	root, err := f.db.Gateways.GetRoot(ctx, id)
	o.check(err)
	rt, err := f.db.FleetRegistry.Get(ctx, id)
	o.check(err)
	// The fake loses the first binding acknowledgement; the retry completes it.
	if err := o.controller.firstBoot(ctx, *root, rt); err == nil {
		t.Fatal("expected the interrupted binding to be reported")
	}
	o.check(o.controller.firstBoot(ctx, *root, rt))

	u := o.record()
	live, err := f.db.FleetRegistry.Get(ctx, id)
	o.check(err)
	if u.Home.Computer != nil || u.Home.HomeDisk["id"] != o.disk || live.VM["instanceId"] != o.instance || live.VM["status"] != "RUNNING" || o.vm.state.ID != o.instance || o.vm.writes != 0 || o.vm.bindings != 1 || o.vm.starts != 1 {
		t.Fatalf("another computer or home disk after the round trip: disk %v, vm %v, kept record %v", u.Home.HomeDisk, live.VM, u.Home.Computer)
	}
}

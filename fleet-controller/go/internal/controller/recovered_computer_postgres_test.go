package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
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
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

// recoveredFixture is an owner on Shared whose retained computer resumed for an
// activation, answered for a while and never sent a health report again.
type recoveredFixture struct {
	*closingFixture
	api       http.Handler
	requested int64
}

func newRecoveredFixture(t *testing.T) *recoveredFixture {
	f := &recoveredFixture{closingFixture: newClosingFixture(t)}
	f.requested = f.now
	ctx, resumed := t.Context(), f.now+int64(4*time.Minute/time.Millisecond)
	f.onShared()
	payload := rebindPayload()
	for _, id := range []string{f.id, f.shared} {
		f.check(f.db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}))
	}
	f.check(f.db.Config.PatchOrchestrator(ctx, rebindSizing(), ""))
	f.patchRoot(closingRow{"sizingTier": "m", "sizingProfile": "pro", "allocation": closingRow{"kind": "disposable-builder", "leaseId": "lease", "generation": 1, "claimedByUid": f.uid}})
	f.lease(1, "provisioning", closingRow{"targetGatewayId": f.id})

	f.vm.state.LastStartTimestamp = time.UnixMilli(resumed).UTC().Format(time.RFC3339Nano)
	rt := f.guest()
	rt.VM["startedAt"] = resumed
	maps.Copy(rt.Heartbeat, closingRow{"status": "ready", "mountedCustomers": []string{}, "lastHeartbeatAt": resumed + 60_000})
	f.patchGuest(closingRow{"vm": rt.VM, "heartbeat": rt.Heartbeat})
	f.now = resumed + int64(time.Hour/time.Millisecond)

	f.api = adminapi.NewServer(adminapi.ServerDeps{
		Store: f.db, Identity: fixtureAdminIdentity(), Now: func() time.Time { return time.UnixMilli(f.now) },
		ReadSizingKey: func(context.Context, string) (string, error) { return "pro", nil },
		VerifyHome: func(ctx context.Context, u platformstate.PlatformUserRecord, computer map[string]any) error {
			return f.d.verifyHome(ctx, u, computer)
		},
		ObserveGatewayPods: func(context.Context, string) (kube.GatewayPodDiagnostics, error) {
			return kube.GatewayPodDiagnostics{Status: kube.PodStatusMissing}, nil
		},
	}).Handler()
	return f
}

func (f *recoveredFixture) lease(generation int, status string, extra closingRow) {
	f.t.Helper()
	lease := closingRow{"leaseId": "lease", "generation": generation, "sourceGatewayId": f.shared, "sourceAssignmentEpoch": 2, "status": status, "requestedAt": f.requested, "entitlementTier": "pro", "sizingTier": "m", "builderSlug": f.slug}
	maps.Copy(lease, extra)
	f.check(f.db.Users.SetActivationLease(f.t.Context(), f.uid, lease, platformstate.ActivationLeaseFence{}))
}

func (f *recoveredFixture) post(path string, body closingRow) closingRow {
	f.t.Helper()
	return f.request("POST", path, body, http.StatusOK)
}

func (f *recoveredFixture) request(method, path string, body closingRow, want int) closingRow {
	f.t.Helper()
	raw, err := json.Marshal(body)
	f.check(err)
	r := httptest.NewRequest(method, "/api/admin"+path, strings.NewReader(string(raw)))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer fixture")
	w := httptest.NewRecorder()
	f.api.ServeHTTP(w, r)
	var out closingRow
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != want {
		f.t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
	}
	return out
}

// recover quarantines the silent computer and lets the controller stop it.
func (f *recoveredFixture) recover() {
	f.t.Helper()
	out := f.post("/isolated-gateways/"+f.id+"/recover-unreachable", closingRow{"ownerUid": f.uid, "leaseId": "lease", "generation": 1, "authoritativeGatewayId": f.shared})
	if out["state"] != "recovered" {
		f.t.Fatalf("recovery %v", out)
	}
	root, err := f.db.Gateways.GetRoot(f.t.Context(), f.id)
	f.check(err)
	if handled, err := f.d.parkUnassignedPausedVM(f.t.Context(), *root, f.guest(), &f.vm.state); err != nil || !handled || f.vm.state.Status != "TERMINATED" {
		f.t.Fatalf("computer %s, handled %v: %v", f.vm.state.Status, handled, err)
	}
}

// retire asks for the retirement and returns its operation.
func (f *recoveredFixture) retire(reason string) string {
	f.t.Helper()
	owner, err := f.db.Users.Get(f.t.Context(), f.uid)
	f.check(err)
	return textField(f.post("/isolated-gateways/"+f.id+"/retire-owned", closingRow{"ownerUid": f.uid, "leaseId": "lease", "generation": 1, "reason": reason,
		"authoritativeGatewayId": f.shared, "authoritativeLeaseStatus": owner.ActivationLease["status"], "zeroWorkloadRecoveryOperationId": fmt.Sprintf("builder-recover-%s-g1", f.id)}), "operationId")
}

func (f *recoveredFixture) settle(id string) platformstate.OperationRecord {
	f.t.Helper()
	for range 4 {
		if op := f.op(id); op.Status != "pending" && op.Status != "running" {
			return op
		}
		f.check(f.d.advanceOperation(f.t.Context(), f.op(id)))
	}
	return f.op(id)
}

func TestPostgresRecoveredComputerServesTheNextActivation(t *testing.T) {
	t.Parallel()
	f := newRecoveredFixture(t)
	ctx, env := t.Context(), rebindEnv(t)
	f.recover()

	home := f.vm.disks.Home
	f.vm.disks.Home = nil
	if op := f.settle(f.retire("provisioning-target-paused")); op.Status != "failed" || f.guest() == nil {
		t.Fatalf("retired without its home disk: %s", op.Status)
	}
	f.vm.disks.Home = home
	retried := f.request("DELETE", "/gateways/"+f.id, nil, http.StatusAccepted)
	if op := f.settle(textField(retried, "operationId")); op.Status != "succeeded" {
		t.Fatalf("retirement of the recovered computer %s: %v", op.Status, value(op.Error))
	}
	owner, err := f.db.Users.Get(ctx, f.uid)
	f.check(err)
	if f.guest() != nil || owner.Home.Computer["instanceId"] != f.vm.state.ID || owner.Home.HomeDisk["id"] != home["id"] {
		t.Fatalf("the owner lost the computer: %v %v", owner.Home.Computer, owner.Home.HomeDisk)
	}

	vm := &detachedFixture{firstVMFixture: &firstVMFixture{home: home, retained: true}}
	vm.state = f.vm.state
	vm.state.MachineType = "e2-standard-2"
	vm.state.Metadata["octogee-computer-desktop"] = "omarchy"
	vm.state.ServiceAccounts = []compute.ServiceAccount{{Email: "fixture", Scopes: []string{"https://www.googleapis.com/auth/cloud-platform", "https://www.googleapis.com/auth/userinfo.email"}}}
	maps.Copy(f.d.env, env)
	f.d.vm, f.d.k8s = vm, kube.NewClient("fixture", &vmChartTransport{})
	f.d.chart, f.d.chartFP = "../../../../charts/octogee-gateway", strings.Repeat("1", 64)
	f.d.beforeWrite = f.d.checkWrite

	f.lease(2, "requested", nil)
	demand := closingRow{"leaseId": "lease", "generation": 2, "sourceGatewayId": f.shared, "sourceAssignmentEpoch": 2, "sizingKey": "pro", "sizingTier": "m"}
	if out := f.post("/users/"+f.uid+"/home/prepare", demand); out["state"] != "ready" {
		t.Fatalf("home %v", out)
	}
	next := textField(f.post("/users/"+f.uid+"/isolated-gateway/allocate", demand), "gatewayId")
	if next == "" || next == f.id {
		t.Fatalf("allocated %q after %q", next, f.id)
	}
	f.check(f.db.FleetRegistry.Create(ctx, rebindRegistry(next)))
	root, err := f.db.Gateways.GetRoot(ctx, next)
	f.check(err)
	rt, err := f.db.FleetRegistry.Get(ctx, next)
	f.check(err)
	if err := f.d.firstBoot(ctx, *root, rt); err == nil || vm.bindings != 1 {
		t.Fatalf("expected the fixture to lose the first binding answer: %v", err)
	}
	f.check(f.d.firstBoot(ctx, *root, rt))
	rt, err = f.db.FleetRegistry.Get(ctx, next)
	f.check(err)
	owner, err = f.db.Users.Get(ctx, f.uid)
	f.check(err)
	if rt.VM["instanceId"] != f.vm.state.ID || rt.VM["status"] != "RUNNING" || owner.Home.HomeDisk["id"] != home["id"] || owner.Home.Computer != nil {
		t.Fatalf("activation did not reuse the computer: %v %v", rt.VM, owner.Home)
	}
	if rt.VMBootRecovery != nil {
		t.Fatalf("the health report of the previous gateway survived: %v", rt.VMBootRecovery)
	}
	root, err = f.db.Gateways.GetRoot(ctx, next)
	f.check(err)
	if err := f.d.admitFirstVM(ctx, *root, &vm.state); err == nil || err.Error() != "waiting for first guest boot proof" {
		t.Fatalf("a computer that has not reported since its start was admitted: %v", err)
	}
}

func TestPostgresRecoveredComputerRetiresOnlyIfItsOwnerNeverMovedIn(t *testing.T) {
	t.Parallel()
	const unreached = "provisioning-timeout"
	moved := func(id string, cutover any) func(*recoveredFixture) {
		return func(f *recoveredFixture) {
			f.check(f.db.Journal.CreateOperation(f.t.Context(), closingRow{"id": id, "inputUid": f.uid, "kind": "migrate-user", "status": "failed", "createdBy": "fixture", "createdAt": 1, "completedAt": f.now, "cutoverCommittedAt": cutover, "steps": []any{},
				"input": closingRow{"uid": f.uid, "userSlug": f.slug, "fromGatewayId": f.shared, "toGatewayId": f.id}}))
		}
	}
	mounted := func(slug string) func(*recoveredFixture) {
		return func(f *recoveredFixture) {
			hb := f.guest().Heartbeat
			if slug == "" {
				slug = f.slug
			}
			hb["mountedCustomers"] = []string{slug}
			f.patchGuest(closingRow{"heartbeat": hb})
		}
	}
	leased := func(generation int, status string, extra closingRow) func(*recoveredFixture) {
		return func(f *recoveredFixture) {
			lease := closingRow{"targetGatewayId": f.id}
			maps.Copy(lease, extra)
			f.lease(generation, status, lease)
		}
	}
	replaced := func(terminated bool, kinds ...string) func(*recoveredFixture) {
		return func(f *recoveredFixture) {
			for _, kind := range kinds {
				f.check(f.db.Users.CreatePlacementReceipt(f.t.Context(), f.uid, closingRow{"kind": kind, "leaseId": "lease", "generation": 1, "gatewayId": f.id, "builderSlug": f.slug, "requestedAt": f.requested, "at": f.now, "operatorTerminated": terminated}))
			}
			f.lease(2, "requested", nil)
		}
	}
	frozen := func(completed int64) func(*recoveredFixture) {
		return func(f *recoveredFixture) {
			rt := f.guest()
			boot, home := rt.VMBootRecovery, rt.VMHome
			at := number(boot["observedAt"]) - 1000
			boot["ready"], boot["bundleVersion"] = false, "unavailable"
			if home == nil {
				home = closingRow{}
			}
			maps.Copy(home, closingRow{"checkpointAcknowledgedAt": at, "lastCheckpoint": closingRow{"instanceId": f.vm.state.ID, "completedAt": at + completed}})
			f.patchGuest(closingRow{"vmBootRecovery": boot, "vmHome": home})
		}
	}
	sample := func(key string, v any) func(*recoveredFixture) {
		return func(f *recoveredFixture) {
			boot := f.guest().VMBootRecovery
			boot[key] = v
			f.patchGuest(closingRow{"vmBootRecovery": boot})
		}
	}
	receipt := func(change func(closingRow) closingRow) func(*recoveredFixture) {
		return func(f *recoveredFixture) {
			id := fmt.Sprintf("builder-recover-%s-g1", f.id)
			rec, err := f.db.Journal.GetRecoveryReceipt(f.t.Context(), id)
			f.check(err)
			f.check(f.db.Journal.PatchRecoveryReceipt(f.t.Context(), id, change(rec), fmt.Sprint(rec["revision"])))
		}
	}
	for name, tc := range map[string]struct {
		reason string
		change func(*recoveredFixture)
		want   string
	}{
		"the computer never served its owner":       {reason: unreached, want: "succeeded"},
		"its owner's access ended":                  {reason: "builder-authorization-ended", want: "succeeded"},
		"the lease failed":                          {reason: unreached, change: leased(1, "failed", nil), want: "succeeded"},
		"a later demand replaced the lease":         {reason: unreached, change: replaced(false, "activation-failed"), want: "succeeded"},
		"its last report is from a checkpoint":      {reason: unreached, change: frozen(500), want: "succeeded"},
		"an operator ended the request":             {reason: "operator-terminated", change: leased(1, "returning", closingRow{"operatorTerminateRequestedAt": 1}), want: "succeeded"},
		"a later demand followed the ended request": {reason: "operator-terminated", change: replaced(true, "returned"), want: "succeeded"},
		"a later demand followed a return":          {reason: "builder-returned", change: replaced(false, "returned"), want: "failed"},
		"an operator ended its use":                 {reason: "operator-terminated", change: leased(1, "returning", closingRow{"operatorTerminateRequestedAt": 1, "activeAt": 1}), want: "failed"},
		"its last report is of a failed start": {reason: unreached, want: "failed", change: func(f *recoveredFixture) {
			frozen(500)(f)
			boot := f.guest().VMBootRecovery
			boot["observedAt"] = number(f.guest().VM["startedAt"]) + 1
			f.patchGuest(closingRow{"vmBootRecovery": boot})
		}},
		"the move failed before its cutover":      {reason: "activation-failed", change: moved("move", nil), want: "succeeded"},
		"the owner used it for an earlier demand": {reason: unreached, change: moved("move", 1), want: "succeeded"},
		"the owner had moved to it":               {reason: unreached, change: func(f *recoveredFixture) { moved("move", f.requested+1)(f) }, want: "failed"},
		"the owner is returning from it":          {reason: unreached, change: leased(1, "returning", closingRow{"activeAt": 1}), want: "failed"},
		"the owner had been active on it":         {reason: unreached, change: leased(1, "failed", closingRow{"activeAt": 1}), want: "failed"},
		"the replaced lease had served its owner": {reason: unreached, change: replaced(true, "activated", "returned"), want: "failed"},
		"its last checkpoint did not complete":    {reason: unreached, change: frozen(-500), want: "failed"},
		"its last report was unhealthy":           {reason: unreached, change: sample("ready", false), want: "failed"},
		"its last report had no space":            {reason: unreached, change: sample("freeBytes", 1), want: "failed"},
		"its last report is of another machine":   {reason: unreached, change: sample("instanceId", "9"), want: "failed"},
		"someone else was still mounted":          {reason: unreached, change: mounted("other"), want: "failed"},
		"its owner was still mounted":             {reason: unreached, change: mounted(""), want: "failed"},
		"it runs again":                           {reason: unreached, want: "failed", change: func(f *recoveredFixture) { f.vm.state.Status = "RUNNING" }},
		"another home disk is there": {reason: unreached, want: "failed", change: func(f *recoveredFixture) {
			f.vm.disks.Home = closingRow{"id": "9123", "source": "projects/project/zones/zone/disks/other"}
		}},
		"the recovery did not finish": {reason: unreached, want: "failed", change: receipt(func(closingRow) closingRow { return closingRow{"status": "pending"} })},
		"the recovery was for another lease": {reason: unreached, want: "failed", change: receipt(func(rec closingRow) closingRow {
			in := rec["input"].(closingRow)
			in["leaseId"] = "earlier"
			return closingRow{"input": in}
		})},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRecoveredFixture(t)
			f.recover()
			// The request is accepted first: the retirement must check for itself.
			id := f.retire(tc.reason)
			if tc.change != nil {
				tc.change(f)
			}
			op := f.settle(id)
			owner, err := f.db.Users.Get(t.Context(), f.uid)
			f.check(err)
			if op.Status != tc.want || (f.guest() == nil) != (tc.want == "succeeded") || owner.Home.HomeDisk["id"] != "1240" {
				t.Fatalf("retirement %s (%s), home %v", op.Status, value(op.Error), owner.Home.HomeDisk)
			}
		})
	}
}

func TestPostgresRecoveredGatewayWithoutComputerRetires(t *testing.T) {
	t.Parallel()
	f := newRecoveredFixture(t)
	ctx := t.Context()

	// Simulate an isolated gce-vm gateway whose first boot failed before any
	// Compute Engine instance or home disk was created.
	f.patchRoot(closingRow{"liveRelease": nil, "desiredStatus": "running"})
	f.patchGuest(closingRow{"lifecycle": "provisioning", "release": 0, "vm": nil, "vmInstance": nil, "vmHome": nil, "vmBootRecovery": nil, "heartbeat": closingRow{}})
	f.check(f.db.Users.Patch(ctx, f.uid, closingRow{"home": closingRow{"computer": nil, "homeDisk": nil, "homeArchive": nil}}, nil))

	out := f.post("/isolated-gateways/"+f.id+"/recover-unreachable", closingRow{"ownerUid": f.uid, "leaseId": "lease", "generation": 1, "authoritativeGatewayId": f.shared})
	if out["state"] != "recovered" {
		t.Fatalf("recovery %v", out)
	}

	// Synchronously refuse DELETE when the owner's lease says they were already active.
	f.lease(1, "failed", closingRow{"targetGatewayId": f.id, "activeAt": f.requested + 1})
	f.request("DELETE", "/gateways/"+f.id, nil, http.StatusConflict)
	f.lease(1, "provisioning", closingRow{"targetGatewayId": f.id})

	// Refuse retirement while an unrecorded GCE VM still exists for this gateway.
	if op := f.settle(f.retire("provisioning-target-paused")); op.Status != "failed" || f.guest() == nil {
		t.Fatalf("expected retirement refusal with unrecorded VM, got %s (%v)", op.Status, value(op.Error))
	}

	// With no VM in Compute Engine, retirement succeeds cleanly.
	f.vm.state = compute.VmDescription{}
	retried := f.request("DELETE", "/gateways/"+f.id, nil, http.StatusAccepted)
	if op := f.settle(textField(retried, "operationId")); op.Status != "succeeded" {
		t.Fatalf("retirement of never-booted recovered gateway %s: %v", op.Status, value(op.Error))
	}
	if f.guest() != nil {
		t.Fatalf("expected fleet registry record deleted after retirement")
	}
}

func TestPostgresRecoveredFailedBootAfterReturn(t *testing.T) {
	for _, tc := range []struct {
		name string
		want string
	}{
		{"retained on Shared", "succeeded"},
		{"prior return missing", "failed"},
		{"wrong disk", "failed"},
		{"different VM", "failed"},
		{"no retained point", "failed"},
		{"heartbeat after start", "failed"},
		{"owner mounted", "failed"},
		{"low space", "failed"},
		{"activation started", "failed"},
		{"active receipt", "failed"},
		{"different assignment", "failed"},
		{"another start", "failed"},
		{"new workload checkpoint", "failed"},
		{"no failure receipt", "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newRecoveredFixture(t)
			ctx := t.Context()
			f.recover()
			id := f.retire("provisioning-target-paused")
			rt := f.guest()
			start := number(rt.VM["startedAt"])
			hb, boot := rt.Heartbeat, rt.VMBootRecovery
			hb["lastHeartbeatAt"] = f.requested - 1
			boot["ready"], boot["bundleVersion"], boot["observedAt"] = false, "unavailable", start+1000
			home := closingRow{"lastCheckpoint": closingRow{"instanceId": f.vm.state.ID, "completedAt": f.requested - 1, "coverage": "builder-home-v2"}}
			lease := closingRow{"targetGatewayId": f.id, "failedAt": f.now}
			disk := f.vm.disks.Home
			prior := closingRow{"uid": f.uid, "slug": f.slug, "sourceGatewayId": f.id, "sharedGatewayId": f.shared, "returnOperationId": "prior", "migrationId": "handoff", "instanceId": f.vm.state.ID, "instanceName": f.vm.state.Name, "zone": f.vm.state.Zone, "homeDiskId": disk["id"], "homeDiskSource": disk["source"], "cutoverCommittedAt": 2, "completedAt": 3}
			switch tc.name {
			case "wrong disk":
				prior["homeDiskId"] = "881"
			case "different VM":
				prior["instanceId"] = "999"
			case "no retained point":
				boot["retainedPoints"], boot["currentPointId"] = 0, nil
			case "heartbeat after start":
				hb["lastHeartbeatAt"] = start + 10
			case "owner mounted":
				hb["mountedCustomers"] = []string{f.slug}
			case "low space":
				boot["freeBytes"] = 1
			case "activation started":
				lease["activationOperationId"] = "move"
			case "different assignment":
				lease["sourceAssignmentEpoch"] = 1
			case "active receipt":
				f.check(f.db.Users.CreatePlacementReceipt(ctx, f.uid, closingRow{"kind": "activated", "leaseId": "lease", "generation": 1, "gatewayId": f.id, "builderSlug": f.slug, "operatorTerminated": false, "at": f.now - 1}))
			case "another start":
				boot["observedAt"] = start - 1
			case "new workload checkpoint":
				home["lastCheckpoint"].(closingRow)["completedAt"] = start + 1
			}
			f.patchGuest(closingRow{"vmBootRecovery": boot, "vmHome": home, "heartbeat": hb})
			f.lease(1, "failed", lease)
			if tc.name != "no failure receipt" {
				f.check(f.db.Users.CreatePlacementReceipt(ctx, f.uid, closingRow{"kind": "activation-failed", "leaseId": "lease", "generation": 1, "gatewayId": f.id, "builderSlug": f.slug, "operatorTerminated": false, "at": f.now}))
			}
			if tc.name != "prior return missing" {
				h := closingRow{"uid": f.uid, "slug": f.slug, "fromGatewayId": f.id, "toGatewayId": f.shared, "migrationId": "handoff"}
				f.check(f.db.Journal.CreateOperation(ctx, closingRow{"id": "prior", "kind": "migrate-user", "inputUid": f.uid, "status": "succeeded", "createdBy": "fixture", "createdAt": 1, "cutoverCommittedAt": 2, "completedAt": 3, "input": h, "schedulerHandoff": h, "steps": []any{}}))
			}
			f.check(f.db.Users.SetFence(ctx, f.uid, "pendingNativeSchedulerRetirement", prior, "absent"))
			op := f.settle(id)
			if op.Status != tc.want {
				t.Fatalf("retirement %s: %s, want %s", op.Status, value(op.Error), tc.want)
			}
			owner, err := f.db.Users.Get(ctx, f.uid)
			f.check(err)
			if owner.Fences.PendingNativeSchedulerRetirement == nil || owner.Home.HomeDisk["id"] != disk["id"] || owner.Gateway.GatewayID != f.shared || f.vm.state.Status != "TERMINATED" {
				t.Fatal("lost scheduler, home, VM or Shared placement")
			}
			assignment, err := f.db.Gateways.GetAssignment(ctx, f.shared, f.uid)
			f.check(err)
			drainable, err := migration.ConfirmedSupersededActivation(ctx, f.db, *owner, *assignment, f.now)
			f.check(err)
			if drainable != (tc.want == "succeeded") {
				t.Fatalf("Shared drain allowed=%v after retirement %s", drainable, op.Status)
			}
			if tc.want == "succeeded" {
				if f.guest() != nil || owner.Home.Computer["instanceId"] != f.vm.state.ID {
					t.Fatal("retirement did not retain the computer")
				}
			} else if f.guest() == nil || owner.Home.Computer != nil {
				t.Fatal("failed retirement changed custody")
			}
		})
	}
}

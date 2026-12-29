package controller

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

// failedUpdate leaves a computer that served its owner, returned them to
// Shared, and then failed to start for a background update.
func failedUpdate(t *testing.T, stopped bool, report func(*heldGuestFixture)) (*heldGuestFixture, platformstate.OperationRecord) {
	t.Helper()
	f := newHeldGuest(t)
	maps.Copy(f.guest.disks.Home, map[string]any{"name": "home", "projectId": "project", "zone": "zone", "diskType": "pd-balanced"})
	f.check(f.db.Users.Patch(t.Context(), f.uid, map[string]any{"home": map[string]any{"homeDisk": f.guest.disks.Home}}, nil))
	home := f.runtime().VMHome
	home["lastCheckpoint"] = map[string]any{"instanceId": "123", "completedAt": 165, "coverage": "builder-home-v2"}
	f.check(f.db.FleetRegistry.Patch(t.Context(), f.id, map[string]any{"vmHome": home, "vmSpec": map[string]any{"imageFamily": "family"},
		"heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": 170, "mountedCustomers": []string{}, "migratingIn": []string{}}}, nil))
	if stopped {
		f.stop()
	}
	var onRollback func()
	if report != nil {
		onRollback = func() { report(f) }
	}
	f.timeOut(2, onRollback)
	op := f.timeOut(3, onRollback)

	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	runner := &retiringGateway{gateway: f.id, attempts: 1}
	f.d.runner, f.d.k8s = runner, kube.NewClient("fixture", runner)
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	maps.Copy(f.d.env, cleanupTestEnv(srv.URL))
	maps.Copy(f.d.env, map[string]string{"OPENCLAW_AGENT_STORE_ADMIN_DSN": dsn, "OPENCLAW_AGENT_STORE_DSN": dsn, "GKE_WORKLOAD_IDENTITY_PROJECT": "none"})
	f.guest.state.Labels = map[string]string{"octogee-owner-uid": f.uid, "octogee-environment": "test", "purpose": "octogee-computer"}
	f.now += 60_000
	return f, op
}

// replacedGuest is a powered off computer whose boot disk can be replaced.
type replacedGuest struct {
	coldVM
	gone bool
}

func (v *replacedGuest) image() *compute.BootImageConfig {
	return &compute.BootImageConfig{ID: "78", Image: "next", Status: "READY", HomeAdmission: true}
}

func (v *replacedGuest) ReadFamilyImage(context.Context, string, string) (*compute.BootImageConfig, error) {
	return v.image(), nil
}

func (v *replacedGuest) ReadImage(context.Context, string, string) (*compute.BootImageConfig, error) {
	return v.image(), nil
}

func (v *replacedGuest) Get(ctx context.Context, zone, name string) (*compute.VmDescription, error) {
	if v.gone {
		return nil, nil
	}
	return v.coldVM.Get(ctx, zone, name)
}

func (v *replacedGuest) List(ctx context.Context, zone string, labels map[string]string) ([]compute.VmDescription, error) {
	if v.gone {
		return nil, nil
	}
	return v.coldVM.List(ctx, zone, labels)
}

func (v *replacedGuest) Delete(context.Context, string, string) error {
	v.gone = true
	return nil
}

func (v *replacedGuest) VerifyDetachedOwnerHome(_ context.Context, home map[string]any, _ string) error {
	if !v.gone || home["id"] != v.disks.Home["id"] {
		return errors.New("home is not detached")
	}
	return nil
}

func bootFailed(f *heldGuestFixture) {
	f.check(f.db.FleetRegistry.Patch(f.t.Context(), f.id, map[string]any{"vmBootRecovery": f.sample(f.now)}, nil))
}

func (f *heldGuestFixture) retire(query string) platformstate.OperationRecord {
	f.t.Helper()
	r := httptest.NewRequest("DELETE", "/api/admin/gateways/"+f.id+query, nil)
	r.Header.Set("X-Internal-Service-Key", "fixture")
	w := httptest.NewRecorder()
	f.admin.ServeHTTP(w, r)
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusAccepted {
		f.t.Fatalf("retire: %d %s", w.Code, w.Body.String())
	}
	id := textField(out, "operationId")
	f.check(f.d.advanceOperation(f.t.Context(), f.op(id)))
	return f.op(id)
}

func (f *heldGuestFixture) forceReplace() (int, string) {
	return f.post("users/"+f.uid+"/vm/replace", `{"force":true,"acceptBootDataLoss":true}`)
}

// replace runs an accepted forced replacement to its end.
func (f *heldGuestFixture) replace() (platformstate.OperationRecord, *replacedGuest) {
	f.t.Helper()
	code, body := f.forceReplace()
	var out map[string]any
	if err := json.Unmarshal([]byte(body), &out); err != nil || code != http.StatusAccepted {
		f.t.Fatalf("forced replacement: %d %s", code, body)
	}
	f.guest.disks.BootImageName = "previous"
	f.guest.state.Disks = []compute.AttachedGuestDisk{{Source: "projects/project/zones/zone/disks/boot", Boot: true, AutoDelete: true}, {Source: textField(f.guest.disks.Home, "source"), DeviceName: "octogee-home"}}
	vm := &replacedGuest{coldVM: coldVM{f.guest}}
	f.d.vm = vm
	id := textField(out, "operationId")
	for range 5 {
		if op := f.op(id); op.Status == "pending" || op.Status == "running" {
			f.check(f.d.advanceOperation(f.t.Context(), op))
		}
	}
	return f.op(id), vm
}

func (f *heldGuestFixture) expectReplaceable(parked string) {
	f.t.Helper()
	owner, err := f.db.Users.Get(f.t.Context(), f.uid)
	f.check(err)
	computer := owner.Home.Computer
	if f.runtime() != nil || computer["instanceId"] != "123" || computer["gatewayId"] != f.id || number(computer["parkedAt"]) == 0 ||
		owner.Home.HomeDisk["id"] != "33" || owner.Gateway.GatewayID != f.source || f.guest.state.Status != parked || len(f.guest.events) != 0 {
		f.t.Fatalf("the owner lost the computer: %v %v %v", computer, owner.Home.HomeDisk, f.guest.events)
	}
	op, vm := f.replace()
	owner, err = f.db.Users.Get(f.t.Context(), f.uid)
	f.check(err)
	if op.Status != "succeeded" || !vm.gone || owner.Home.Computer != nil || owner.Home.HomeDisk["id"] != "33" || owner.Fences.ComputerRecovery != nil {
		f.t.Fatalf("forced replacement %s: %s %v", op.Status, value(op.Error), owner.Home)
	}
}

func TestPostgresFailedUpdateLeavesARetirableComputer(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		stopped bool
		report  func(*heldGuestFixture)
	}{
		"its start was reported as failed":    {report: bootFailed},
		"its start was never reported":        {},
		"it was stopped instead of suspended": {stopped: true, report: bootFailed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, _ := failedUpdate(t, tc.stopped, tc.report)
			if op := f.retire("?retainData=true"); op.Status != "succeeded" {
				t.Fatalf("retirement %s: %s", op.Status, value(op.Error))
			}
			_, parked := f.power()
			f.expectReplaceable(parked)
		})
	}
}

func TestPostgresOwnerStartsAfterAFailedUpdateIsRebuilt(t *testing.T) {
	t.Parallel()
	f, _ := failedUpdate(t, false, bootFailed)
	f.expiredRebuild("gw-alice-older", true)
	f.demand()
	if code, body := f.wake("home/prepare"); code != http.StatusConflict {
		t.Fatalf("started on a computer whose update failed: %d %s", code, body)
	}
	op, vm := f.replace()
	owner, err := f.db.Users.Get(t.Context(), f.uid)
	f.check(err)
	retire := textField(op.Output, "retireOperationId")
	if op.Status != "succeeded" || !vm.gone || retire == "" || owner.Home.HomeDisk["id"] != "33" || owner.ActivationLease["status"] != "requested" {
		t.Fatalf("rebuild while the owner waits %s: %s %v", op.Status, value(op.Error), owner.Home)
	}
	f.check(f.d.advanceOperation(t.Context(), f.op(retire)))
	if retired := f.op(retire); retired.Status != "succeeded" || f.runtime() != nil {
		t.Fatalf("retirement %s: %s", retired.Status, value(retired.Error))
	}
	f.expectWake()
}

// expiredRebuild leaves the records of an unused background rebuild that
// expired before the controller removed registrations at the end.
func (f *heldGuestFixture) expiredRebuild(id string, finished bool) {
	f.t.Helper()
	type rec = map[string]any
	const created, claimed = 5, 10
	f.check(f.db.Gateways.CreateRoot(f.t.Context(), rec{
		"gatewayId": id, "gatewayClass": "isolated", "ownerUid": f.uid, "builderSlug": f.slug, "desiredStatus": "retired", "desiredRelease": 1, "latestRelease": 1, "liveRelease": 1,
		"imageProfile": "isolated", "configSchemaVersion": 1, "createdAt": created, "updatedAt": claimed, "createdBy": "fixture", "updatedBy": "fixture", "retirementVersion": 1,
		"retirementClaim": rec{"operationId": "expired-rebuild-preparation-" + id, "version": 1, "phase": "claimed", "claimedAt": claimed},
	}))
	fields := rec{
		"gatewayId": id, "runtime": "gce-vm", "release": 1, "lifecycle": "failed", "createdAt": created, "heartbeat": rec{"status": "booting"}, "helm": rec{}, "lastError": rec{},
		"vm": rec{"instanceId": "456", "instanceName": "candidate", "zone": "zone", "status": "TERMINATED"},
		"vmHome": rec{"durableRebuildCandidate": rec{"uid": f.uid, "phase": "preparing", "instanceId": "456", "home": rec{
			"id": "457", "name": "candidate-home", "projectId": "project", "zone": "zone", "source": "projects/project/zones/zone/disks/candidate-home", "sizeGb": 40, "diskType": "pd-balanced",
		}}},
	}
	if finished {
		fields["retiredAt"] = claimed + 1
	}
	f.check(f.db.FleetRegistry.Create(f.t.Context(), fields))
}

func TestPostgresWaitingOwnerWithASetAsideComputerIsRebuilt(t *testing.T) {
	t.Parallel()
	for name, finished := range map[string]bool{"after an expired rebuild": true, "while another gateway is retiring": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, _ := failedUpdate(t, false, bootFailed)
			if op := f.retire("?retainData=true"); op.Status != "succeeded" {
				t.Fatalf("retirement %s: %s", op.Status, value(op.Error))
			}
			f.expiredRebuild("gw-alice-older", finished)
			f.demand()
			if code, body := f.wake("isolated-gateway/allocate"); code != http.StatusConflict {
				t.Fatalf("started on a computer whose update failed: %d %s", code, body)
			}
			op, vm := f.replace()
			owner, err := f.db.Users.Get(t.Context(), f.uid)
			f.check(err)
			if op.Status != "succeeded" || !vm.gone || owner.Home.Computer != nil || owner.Home.HomeDisk["id"] != "33" || owner.Fences.ComputerRecovery != nil || owner.ActivationLease["status"] != "requested" {
				t.Fatalf("rebuild while the owner waits %s: %s %v", op.Status, value(op.Error), owner.Home)
			}
			if finished {
				f.expectWake()
				return
			}
			if code, body := f.wake("home/prepare"); code != 200 {
				t.Fatalf("home/prepare: %d %s", code, body)
			}
			if code, body := f.wake("isolated-gateway/allocate"); code != http.StatusConflict || !strings.Contains(body, "isolated-gateway-retiring") {
				t.Fatalf("started beside an unfinished retirement: %d %s", code, body)
			}
		})
	}
}

func TestPostgresRefusedRebuildLeavesTheOwnerUntouched(t *testing.T) {
	t.Parallel()
	f, _ := failedUpdate(t, false, bootFailed)
	ctx := t.Context()
	type rec = map[string]any
	user := func(patch rec) func() {
		return func() { t.Helper(); f.check(f.db.Users.Patch(ctx, f.uid, patch, nil)) }
	}
	disk := maps.Clone(f.guest.disks.Home)
	unnamed := maps.Clone(disk)
	delete(unnamed, "name")
	for _, tc := range []struct {
		name            string
		change, restore func()
	}{
		{"home restored from an archive", user(rec{"home": rec{"homeArchive": rec{"phase": "restored"}}}), user(rec{"home": rec{"homeArchive": platformstate.Clear}})},
		{"move left unfinished",
			func() {
				f.check(f.db.Users.SetFence(ctx, f.uid, "migration", rec{"operationId": "gone", "state": "moving"}, "absent"))
			},
			func() {
				f.check(f.db.Users.SetFence(ctx, f.uid, "migration", platformstate.Clear, rec{"operationId": "gone", "state": "moving"}))
			}},
		{"incomplete home disk record", user(rec{"home": rec{"homeDisk": unnamed}}), user(rec{"home": rec{"homeDisk": disk}})},
	} {
		tc.change()
		if code, body := f.forceReplace(); code != http.StatusConflict {
			t.Fatalf("%s: accepted a rebuild that cannot finish: %d %s", tc.name, code, body)
		}
		owner, err := f.db.Users.Get(ctx, f.uid)
		f.check(err)
		if owner.Fences.ComputerRecovery != nil {
			t.Fatalf("%s: refused rebuild holds the owner: %v", tc.name, owner.Fences.ComputerRecovery)
		}
		tc.restore()
	}
	if op, vm := f.replace(); op.Status != "succeeded" || !vm.gone {
		t.Fatalf("rebuild %s: %s", op.Status, value(op.Error))
	}
}

func TestPostgresPromotedComputerIsRebuilt(t *testing.T) {
	t.Parallel()
	f, _ := failedUpdate(t, false, bootFailed)
	record := f.runtime().VM
	name := rebuiltComputerName("test", f.uid, "gw-earlier")
	record["instanceName"] = name
	f.check(f.db.FleetRegistry.Patch(t.Context(), f.id, map[string]any{"vm": record}, nil))
	f.guest.state.Name, f.guest.state.Labels["purpose"] = name, "octogee-rebuild-candidate"
	if op, vm := f.replace(); op.Status != "succeeded" || !vm.gone {
		t.Fatalf("rebuild of a promoted computer %s: %s", op.Status, value(op.Error))
	}
}

func TestPostgresRebuildWaitsForAStartingComputer(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"PROVISIONING", "STAGING"} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			f, _ := failedUpdate(t, false, bootFailed)
			code, body := f.forceReplace()
			var out map[string]any
			if err := json.Unmarshal([]byte(body), &out); err != nil || code != http.StatusAccepted {
				t.Fatalf("forced replacement: %d %s", code, body)
			}
			id := textField(out, "operationId")
			f.guest.state.Status = status
			f.d.vm = &replacedGuest{coldVM: coldVM{f.guest}}
			f.check(f.d.advanceOperation(t.Context(), f.op(id)))
			if op := f.op(id); op.Status != "running" || len(f.guest.events) != 0 {
				t.Fatalf("rebuild of a starting computer %s: %s %v", op.Status, value(op.Error), f.guest.events)
			}
			f.guest.state.Status = "RUNNING"
			f.check(f.d.advanceOperation(t.Context(), f.op(id)))
			if op := f.op(id); op.Status != "running" || f.guest.state.Status != "TERMINATED" {
				t.Fatalf("started computer was not powered off: %s %s", op.Status, f.guest.state.Status)
			}
		})
	}
}

func TestPostgresRebuildFinishesAnExpiredRetirement(t *testing.T) {
	t.Parallel()
	f, _ := failedUpdate(t, false, bootFailed)
	parked := f.guest.state.Status
	f.guest.state.Status = "RUNNING"
	refused := f.retire("")
	f.guest.state.Status = parked
	if refused.Status != "failed" {
		t.Fatalf("retirement of a running computer: %s", refused.Status)
	}
	f.check(f.db.Journal.DeleteOperation(t.Context(), refused.ID))
	op, vm := f.replace()
	if op.Status != "succeeded" || !vm.gone {
		t.Fatalf("rebuild %s: %s", op.Status, value(op.Error))
	}
	retire, err := f.db.Journal.GetOperation(t.Context(), textField(op.Output, "retireOperationId"))
	f.check(err)
	if retire == nil {
		t.Fatal("the gateway stays claimed by a retirement that no longer exists")
	}
	f.check(f.d.advanceOperation(t.Context(), *retire))
	if done := f.op(retire.ID); done.Status != "succeeded" || f.runtime() != nil {
		t.Fatalf("retirement %s: %s", done.Status, value(done.Error))
	}
}

func TestPostgresForcedReplacementWaitsForTheRetirement(t *testing.T) {
	t.Parallel()
	f, _ := failedUpdate(t, false, bootFailed)
	retired := f.retire("")
	mark := func(status string) {
		t.Helper()
		f.check(f.db.Journal.PatchOperation(t.Context(), retired.ID, map[string]any{"status": status}, nil))
	}
	mark("failed")
	code, body := f.forceReplace()
	owner, err := f.db.Users.Get(t.Context(), f.uid)
	f.check(err)
	if code != http.StatusConflict || owner.Fences.ComputerRecovery != nil {
		t.Fatalf("accepted during an unfinished retirement: %d %s %v", code, body, owner.Fences.ComputerRecovery)
	}
	mark("succeeded")
	code, body = f.forceReplace()
	var out map[string]any
	if err := json.Unmarshal([]byte(body), &out); err != nil || code != http.StatusAccepted {
		t.Fatalf("forced replacement: %d %s", code, body)
	}
	mark("failed")
	vm := &replacedGuest{coldVM: coldVM{f.guest}}
	f.d.vm = vm
	id := textField(out, "operationId")
	f.check(f.d.advanceOperation(t.Context(), f.op(id)))
	if op := f.op(id); op.Status != "failed" || vm.gone || len(f.guest.events) != 0 {
		t.Fatalf("replaced during an unfinished retirement: %s %v", op.Status, f.guest.events)
	}
}

func TestPostgresFailedUpdateRetirementIsRefusedUntilProven(t *testing.T) {
	t.Parallel()
	f, update := failedUpdate(t, false, bootFailed)
	ctx := t.Context()
	type rec = map[string]any
	with := func(m rec, key string, v any) rec {
		out := maps.Clone(m)
		out[key] = v
		return out
	}
	rt := f.runtime()
	start := number(rt.VM["startedAt"])
	patchGuest := func(patch rec) { t.Helper(); f.check(f.db.FleetRegistry.Patch(ctx, f.id, patch, nil)) }
	patchUpdate := func(patch rec) { t.Helper(); f.check(f.db.Journal.PatchOperation(ctx, update.ID, patch, nil)) }
	guest := func(key string, m rec, field string, v any) (func(), func()) {
		return func() { patchGuest(rec{key: with(m, field, v)}) }, func() { patchGuest(rec{key: m}) }
	}
	updated := func(key string, m rec, field string, v any) (func(), func()) {
		return func() { patchUpdate(rec{key: with(m, field, v)}) }, func() { patchUpdate(rec{key: m}) }
	}
	checkpoint := func(field string, v any) (func(), func()) {
		return guest("vmHome", rt.VMHome, "lastCheckpoint", with(nestedMap(rt.VMHome, "lastCheckpoint"), field, v))
	}
	place := func(from, to string) {
		t.Helper()
		f.check(f.db.Transaction(ctx, platformstate.TransactionOptions{Label: "place-owner"}, func(tx *platformstate.Store) error {
			if err := tx.Gateways.DeleteAssignment(ctx, from, f.uid, nil); err != nil {
				return err
			}
			if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: to, UID: f.uid, Slug: f.slug, State: "serving", Epoch: f.epoch, Source: "migrate-user", CreatedAt: 150, UpdatedAt: 150}); err != nil {
				return err
			}
			return tx.Users.Patch(ctx, f.uid, rec{"gateway": rec{"gatewayId": to, "gatewayAssignedAt": 150}}, nil)
		}))
	}
	query, first := "?retainData=true", ""
	refused := func(name string, change, restore func()) {
		t.Helper()
		change()
		op := f.retire(query)
		if first == "" {
			query, first = "", op.ID
		}
		if op.ID != first || op.Status != "failed" || f.runtime() == nil {
			t.Fatalf("%s: retirement %s: %s", name, op.Status, value(op.Error))
		}
		owner, err := f.db.Users.Get(ctx, f.uid)
		f.check(err)
		if owner.Home.Computer != nil || owner.Home.HomeDisk["id"] != "33" {
			t.Fatalf("%s: custody changed: %v", name, owner.Home)
		}
		restore()
		f.now += 1000
	}

	change, restore := guest("heartbeat", rt.Heartbeat, "lastHeartbeatAt", start+1)
	refused("heartbeat after the start", change, restore)
	change, restore = guest("heartbeat", rt.Heartbeat, "mountedCustomers", []any{f.slug})
	refused("owner still mounted", change, restore)
	change, restore = guest("vmHome", rt.VMHome, "lastCheckpoint", nil)
	refused("no checkpoint", change, restore)
	change, restore = checkpoint("completedAt", start+1)
	refused("checkpoint after the start", change, restore)
	change, restore = checkpoint("instanceId", "999")
	refused("checkpoint of another instance", change, restore)
	change, restore = checkpoint("coverage", "partial")
	refused("checkpoint without the whole home", change, restore)
	change, restore = guest("vmHome", rt.VMHome, "parkRequestedAt", start)
	refused("park still requested", change, restore)
	change, restore = guest("vm", rt.VM, "startedAt", *update.CompletedAt+1)
	refused("started again since", change, restore)
	change, restore = guest("vm", rt.VM, "status", "RUNNING")
	refused("computer recorded as running", change, restore)
	refused("computer really running", func() { f.guest.state.Status = "RUNNING" }, func() { f.guest.state.Status = "SUSPENDED" })

	refused("update not rolled back", func() { patchUpdate(rec{"rolledBack": false}) }, func() { patchUpdate(rec{"rolledBack": true}) })
	change, restore = updated("output", update.Output, "instanceId", "999")
	refused("update of another instance", change, restore)
	change, restore = updated("output", update.Output, "guestDisks", with(nestedMap(update.Output, "guestDisks"), "homeDiskId", "44"))
	refused("update with another home disk", change, restore)
	change, restore = updated("input", update.Input, "generation", 2)
	refused("update of another generation", change, restore)
	home := f.guest.disks.Home
	refused("another home disk is attached", func() { f.guest.disks.Home = with(home, "id", "44") }, func() { f.guest.disks.Home = home })

	refused("owner on the isolated gateway", func() { place(f.source, f.id) }, func() { place(f.id, f.source) })
	refused("other work since", func() {
		f.check(f.db.Journal.CreateOperation(ctx, rec{"id": "computer-restart", "kind": "gateway-vm", "status": "failed", "createdBy": "fixture", "createdAt": *update.CompletedAt + 1, "startedAt": *update.CompletedAt + 2, "completedAt": *update.CompletedAt + 3,
			"gatewayId": f.id, "inputUid": f.uid, "input": rec{"gatewayId": f.id, "uid": f.uid}, "steps": []any{}}))
	}, func() {
		f.check(f.db.Journal.PatchOperation(ctx, "computer-restart", rec{"startedAt": platformstate.Clear}, nil))
	})

	op := f.retire("")
	if op.ID != first || op.Status != "succeeded" || op.Input["retainData"] != true {
		t.Fatalf("second retirement %s: %s %v", op.Status, value(op.Error), op.Input)
	}
	f.expectReplaceable("SUSPENDED")
}

func TestPostgresForcedReplacementAfterAFailedStartElsewhere(t *testing.T) {
	t.Parallel()
	type rec = map[string]any
	for name, tc := range map[string]struct {
		instance string
		carried  bool
		waiting  bool
		want     string
	}{
		"for an owner waiting to start":  {instance: "100", waiting: true, want: "succeeded"},
		"replaces the returned computer": {instance: "100", want: "succeeded"},
		"carries the return record":      {instance: "200", carried: true, want: "succeeded"},
		"proves neither":                 {instance: "200", want: "failed"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, _ := failedUpdate(t, true, bootFailed)
			ctx := t.Context()
			if op := f.retire("?retainData=true"); op.Status != "succeeded" {
				t.Fatalf("retirement %s: %s", op.Status, value(op.Error))
			}
			owner, err := f.db.Users.Get(ctx, f.uid)
			f.check(err)
			returned := maps.Clone(owner.Fences.PendingNativeSchedulerRetirement)
			returned["instanceId"], returned["sourceGatewayId"] = "100", "gw-returned"
			back := f.op(textField(returned, "returnOperationId"))
			back.Input["fromGatewayId"], back.SchedulerHandoff["fromGatewayId"] = "gw-returned", "gw-returned"
			f.check(f.db.Journal.PatchOperation(ctx, back.ID, rec{"input": back.Input, "schedulerHandoff": back.SchedulerHandoff}, nil))
			lease := rec{"leaseId": "failed-start", "generation": 4, "targetGatewayId": f.id, "status": "failed", "failedAt": 200}
			if tc.waiting {
				lease = rec{"leaseId": "next-start", "generation": 5, "status": "requested", "sourceGatewayId": f.source, "sourceAssignmentEpoch": 2}
			}
			f.check(f.db.Users.SetActivationLease(ctx, f.uid, lease, platformstate.ActivationLeaseFence{}))
			f.check(f.db.Users.SetFence(ctx, f.uid, "pendingNativeSchedulerRetirement", returned, owner.Fences.PendingNativeSchedulerRetirement))
			image := rec{"id": f.guest.disks.BootImageID, "name": "previous", "project": "project", "homeId": f.guest.disks.Home["id"], "homeAdmission": true, "operationId": "earlier-replacement",
				"sourceComputer": rec{"gatewayId": "gw-failed-start", "instanceId": tc.instance, "name": owner.Home.Computer["instanceName"], "zone": "zone"}}
			if tc.carried {
				image["nativeSchedulerRetirement"] = returned
			}
			f.guest.disks.Home["bootImage"] = image
			f.check(f.db.Users.Patch(ctx, f.uid, rec{"home": rec{"homeDisk": f.guest.disks.Home}}, nil))

			op, vm := f.replace()
			if op.Status != tc.want || vm.gone != (tc.want == "succeeded") {
				t.Fatalf("replacement %s, computer deleted %v: %s", op.Status, vm.gone, value(op.Error))
			}
			if !vm.gone {
				return
			}
			owner, err = f.db.Users.Get(ctx, f.uid)
			f.check(err)
			if pin := nestedMap(owner.Home.HomeDisk, "bootImage"); !reflect.DeepEqual(pin["nativeSchedulerRetirement"], any(owner.Fences.PendingNativeSchedulerRetirement)) {
				t.Fatalf("the new boot image lost the return record: %v", pin)
			}
		})
	}
}

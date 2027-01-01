package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

type closingRow = map[string]any

// closingVM powers off like the provider: a failed or slow stop leaves the
// computer in STOPPING until a later read.
type closingVM struct {
	warmVM
	stopErr  error
	stopping bool
	hidden   int
	observed func()
}

func (v *closingVM) List(_ context.Context, _ string, labels map[string]string) ([]compute.VmDescription, error) {
	if v.hidden > 0 {
		v.hidden--
		return nil, nil
	}
	for key, want := range labels {
		if v.state.Labels[key] != want {
			return nil, nil
		}
	}
	return []compute.VmDescription{v.state}, nil
}

func (v *closingVM) Get(ctx context.Context, zone, name string) (*compute.VmDescription, error) {
	if v.observed != nil {
		v.observed()
	}
	seen, err := v.warmVM.Get(ctx, zone, name)
	if v.stopping {
		v.stopping, v.state.Status = false, "TERMINATED"
	}
	return seen, err
}

func (v *closingVM) Stop(context.Context, string, string) error {
	v.events = append(v.events, "stop")
	if err := v.stopErr; err != nil {
		v.stopErr, v.stopping, v.state.Status = nil, true, "STOPPING"
		return err
	}
	v.state.Status = "TERMINATED"
	return nil
}

func (v *closingVM) Delete(context.Context, string, string) error {
	v.events = append(v.events, "delete")
	return errors.New("the owner's computer must outlive the suspension")
}

type closingFixture struct {
	t          *testing.T
	db         *platformstate.Store
	d          deploymentReconciler
	vm         *closingVM
	runner     *retiringGateway
	now        int64
	uid, slug  string
	id, shared string
	mute       bool
	plan       platformstate.DeletionPlan
}

func (f *closingFixture) check(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *closingFixture) op(id string) platformstate.OperationRecord {
	f.t.Helper()
	op, err := f.db.Journal.GetOperation(f.t.Context(), id)
	f.check(err)
	if op == nil {
		f.t.Fatalf("missing operation %s", id)
	}
	return *op
}

func (f *closingFixture) guest() *platformstate.FleetRegistryRecord {
	f.t.Helper()
	rt, err := f.db.FleetRegistry.Get(f.t.Context(), f.id)
	f.check(err)
	return rt
}

func (f *closingFixture) patchGuest(patch closingRow) {
	f.t.Helper()
	f.check(f.db.FleetRegistry.Patch(f.t.Context(), f.id, patch, nil))
}

func (f *closingFixture) patchRoot(patch closingRow) {
	f.t.Helper()
	f.check(f.db.Gateways.PatchRoot(f.t.Context(), f.id, patch, nil))
}

// newClosingFixture seeds an owner whose own computer serves them.
func newClosingFixture(t *testing.T) *closingFixture {
	return newClosingFixtureAt(t, time.Now())
}

func newClosingFixtureAt(t *testing.T, at time.Time) *closingFixture {
	db := testStore(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("versions") {
			_, _ = w.Write([]byte(`<ListVersionsResult><IsTruncated>false</IsTruncated></ListVersionsResult>`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	unique := fixtureSuffix()
	f := &closingFixture{t: t, db: db, now: at.UnixMilli(), uid: "ownerClosing" + unique, slug: "closing", id: "gw-closing-" + unique, shared: "shared-0123456789ab"}
	ctx, boot := t.Context(), f.now-int64(time.Hour/time.Millisecond)
	home := closingRow{"name": "home", "projectId": "project", "id": "1240", "sizeGb": 10, "zone": "zone", "source": "projects/project/zones/zone/disks/home"}
	f.vm = &closingVM{warmVM: warmVM{disks: compute.GuestDisks{Home: home, BootDiskID: "55", BootImageID: "77"}}}
	f.vm.state = compute.VmDescription{ID: "785480", Name: "closing", Zone: "zone", Status: "RUNNING", InternalIP: "10.1.1.4", ProvisioningModel: compute.ProvisioningSpot,
		Metadata: map[string]string{"gateway-id": f.id, "octogee-owner-uid": f.uid}, LastStartTimestamp: time.UnixMilli(boot).UTC().Format(time.RFC3339Nano),
		Labels: map[string]string{"octogee-owner-uid": strings.ToLower(f.uid), "octogee-gateway-id": f.id, "octogee-environment": "test", "purpose": "octogee-computer"}}
	f.runner = &retiringGateway{gateway: f.id, attempts: 1}
	env := cleanupTestEnv(srv.URL)
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	maps.Copy(env, map[string]string{"OPENCLAW_AGENT_STORE_ADMIN_DSN": dsn, "OPENCLAW_AGENT_STORE_DSN": dsn, "GKE_WORKLOAD_IDENTITY_PROJECT": "none"})
	f.d = deploymentReconciler{routinesDir: "../../catalogs", store: db, vm: f.vm, now: func() time.Time { return time.UnixMilli(f.now) }, namespace: "fixture", releaseEnvironment: "test", runner: f.runner, k8s: kube.NewClient("fixture", f.runner), env: env}

	f.check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: f.uid, CreatedAt: 1}))
	f.check(db.Users.Admit(ctx, f.uid, platformstate.AdmitUserInput{Slug: f.slug, Persona: closingRow{"name": "Echo"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	f.check(db.Gateways.CreateRoot(ctx, closingRow{"gatewayId": f.id, "createdAt": boot, "createdBy": "fixture", "updatedAt": boot, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running",
		"configSchemaVersion": 1, "gatewayClass": "isolated", "imageProfile": "isolated", "ownerUid": f.uid, "builderSlug": f.slug, "sizingTier": "s", "sizingProfile": "small", "allocation": closingRow{"leaseId": "lease", "generation": 1, "claimedByUid": f.uid}}))
	f.check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: f.id, UID: f.uid, Slug: f.slug, Source: "migrate-user", State: "serving", Epoch: 1, CreatedAt: 1, UpdatedAt: 1}))
	f.check(db.Users.Patch(ctx, f.uid, closingRow{"gateway": closingRow{"gatewayId": f.id, "gatewayAssignedAt": 1}, "home": closingRow{"homeDisk": home}}, nil))
	fields := initialRegistry(f.id, boot)
	maps.Copy(fields, closingRow{"runtime": "gce-vm", "release": 1, "lifecycle": "serving",
		"vmSpec":         closingRow{"provisioningModel": "SPOT"},
		"vm":             closingRow{"instanceId": f.vm.state.ID, "instanceName": f.vm.state.Name, "zone": "zone", "status": "RUNNING", "startedAt": boot, "updatedAt": boot, "provisioningModel": "SPOT", "internalIp": "10.1.1.4"},
		"vmInstance":     closingRow{"replicas": 1, "gatewayId": f.id, "ownerUid": f.uid, "builderSlug": f.slug},
		"vmBootRecovery": closingRow{"observedAt": f.now, "instanceId": f.vm.state.ID, "ready": true, "freeBytes": int64(3 << 30), "retainedPoints": 1, "currentPointId": "boot-" + strings.Repeat("a", 32), "bundleVersion": "v1"},
		"vmHome":         closingRow{},
		"heartbeat":      closingRow{"mountedCustomers": []string{f.slug}, "migratingIn": []string{}, "lastHeartbeatAt": f.now, "startedAt": boot, "version": "v1", "openclawVersion": "v1"},
	})
	f.check(db.FleetRegistry.Create(ctx, fields))
	return f
}

// onShared leaves the computer in place and serves its owner from Shared.
func (f *closingFixture) onShared() {
	ctx := f.t.Context()
	f.check(f.db.Gateways.CreateRoot(ctx, closingRow{"gatewayId": f.shared, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	f.check(f.db.Transaction(ctx, platformstate.TransactionOptions{Label: "still-on-shared"}, func(tx *platformstate.Store) error {
		f.check(tx.Gateways.DeleteAssignment(ctx, f.id, f.uid, nil))
		f.check(tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: f.shared, UID: f.uid, Slug: f.slug, Source: "onboarding", State: "serving", Epoch: 2, CreatedAt: 1, UpdatedAt: 1}))
		return tx.Users.Patch(ctx, f.uid, closingRow{"gateway": closingRow{"gatewayId": f.shared, "gatewayAssignedAt": 1}}, nil)
	}))
}

// neverLive replaces the serving computer with one whose first move was
// cancelled after it booted. The owner is still on Shared.
func (f *closingFixture) neverLive() {
	ctx := f.t.Context()
	f.onShared()
	f.check(f.db.Journal.CreateOperation(ctx, closingRow{"id": "first-move", "kind": "migrate-user", "status": "failed", "error": "cancelled by an operator", "createdBy": "fixture", "createdAt": 1, "completedAt": 2, "steps": []any{}, "gatewayId": f.id, "inputUid": f.uid,
		"input": closingRow{"uid": f.uid, "userSlug": f.slug, "fromGatewayId": f.shared, "toGatewayId": f.id, "source": "operator-isolated-gateway"}}))
	f.patchRoot(closingRow{"liveRelease": platformstate.Clear})
	boot := f.guest().VMBootRecovery
	boot["ready"], boot["bundleVersion"] = false, "unavailable"
	f.patchGuest(closingRow{"release": 0, "lifecycle": "provisioning", "vmBootRecovery": boot,
		"heartbeat": initialRegistry(f.id, 1)["heartbeat"]})
}

// closingPodCluster lists the owner's pod until its release is uninstalled.
type closingPodCluster struct {
	*retiringGateway
	pod *sharedCleanupPod
}

func (c *closingPodCluster) Request(ctx context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	if strings.Contains(req.Path, "/pods") && c.attempts == 1 {
		res, err := c.pod.Request(ctx, req)
		if err != nil {
			return nil, err
		}
		var list closingRow
		if err := json.Unmarshal(res.Body, &list); err != nil {
			return nil, err
		}
		list["metadata"] = closingRow{"resourceVersion": "11"}
		res.Body, err = json.Marshal(list)
		return res, err
	}
	return c.retiringGateway.Request(ctx, req)
}

// onPod serves the owner from an isolated pod. Its supervisor
// answers every call as it answers an unmount of a mounted owner, and asked
// counts those calls. The registry lists nobody mounted once the owner has no
// assignment, whatever the pod holds.
func (f *closingFixture) onPod(ephemeral bool) (asked *int) {
	asked = new(int)
	pod := &sharedCleanupPod{gatewayID: f.id, uid: "pod-" + f.id}
	f.d.k8s = kube.NewClient("fixture", &closingPodCluster{retiringGateway: f.runner, pod: pod})
	f.d.surge = &surge.SurgeRuntimeClient{PrivateKey: testFleetKey(f.t), Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		*asked++
		return &http.Response{StatusCode: http.StatusConflict, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"error":"migration import busy or held"}`))}, nil
	})}
	if ephemeral {
		f.patchRoot(closingRow{"allocation": closingRow{"leaseId": "lease", "generation": 1, "claimedByUid": f.uid, "ephemeralHomeGiB": 4},
			"ephemeralWriter": closingRow{"podUid": pod.uid, "podName": "cleanup"}})
	} else {
		f.patchRoot(closingRow{"sizingProfile": "hobby"})
	}
	h := f.guest().Heartbeat
	h["mountedCustomers"] = []string{}
	f.patchGuest(closingRow{"runtime": "cluster", "heartbeat": h, "vm": platformstate.Clear, "vmSpec": platformstate.Clear, "vmInstance": platformstate.Clear, "vmHome": platformstate.Clear, "vmBootRecovery": platformstate.Clear})
	f.check(f.db.Users.Patch(f.t.Context(), f.uid, closingRow{"home": closingRow{"homeDisk": platformstate.Clear}}, nil))
	f.vm.hidden = 1000
	return asked
}

func (f *closingFixture) unpublished() {
	f.neverLive()
	f.patchGuest(closingRow{"vm": platformstate.Clear, "vmInstance": platformstate.Clear, "vmHome": platformstate.Clear, "vmBootRecovery": platformstate.Clear})
	f.check(f.db.Users.Patch(f.t.Context(), f.uid, closingRow{"home": closingRow{"homeDisk": platformstate.Clear}}, nil))
}

func (f *closingFixture) failedRetirement(kept bool) {
	f.t.Helper()
	f.patchRoot(closingRow{"desiredStatus": "retired", "retirementVersion": 1, "retirementClaim": closingRow{"operationId": "by-hand", "claimedAt": f.now, "phase": "claimed", "version": 1, "previousDesiredStatus": "paused"}})
	if kept {
		f.check(f.db.Journal.CreateOperation(f.t.Context(), closingRow{"id": "by-hand", "kind": "retire-gateway", "status": "failed", "error": "retirement authority changed: guest", "origin": "operator", "createdBy": "fixture", "createdAt": f.now, "completedAt": f.now + 1, "gatewayId": f.id, "input": closingRow{"gatewayId": f.id, "retirementClaimVersion": 1}, "steps": []any{}}))
	}
}

func (f *closingFixture) off() {
	f.vm.state.Status = "TERMINATED"
	rt := f.guest()
	rt.VM["status"] = "TERMINATED"
	f.patchGuest(closingRow{"vm": rt.VM})
}

func (f *closingFixture) close() {
	f.t.Helper()
	plan, err := f.db.ScheduleCustomerDeletion(f.t.Context(), platformstate.DeletionRequest{UID: f.uid, Actor: "fixture", Now: f.now})
	f.check(err)
	f.plan = plan
}

func (f *closingFixture) rebuilding(phase string) {
	f.t.Helper()
	f.patchGuest(closingRow{"vmHome": closingRow{"durableRebuildCandidate": closingRow{"phase": phase, "uid": f.uid, "instanceId": f.vm.state.ID, "home": f.vm.disks.Home, "sourceGatewayId": f.shared}}})
}

// The Shared gateway of the owner retired, so it cannot answer an unmount.
func (f *closingFixture) retireShared() {
	f.t.Helper()
	f.check(f.db.Gateways.DeleteRoot(f.t.Context(), f.shared, nil))
	f.check(f.db.Journal.CreateOperation(f.t.Context(), closingRow{"id": "shared-pool-retire-" + f.shared, "kind": "retire-gateway", "status": "succeeded", "origin": "automatic", "createdAt": f.now, "completedAt": f.now + 1, "createdBy": "fixture", "gatewayId": f.shared, "input": closingRow{"gatewayId": f.shared, "retirementClaimVersion": 1}, "steps": []any{}}))
}

// answer is the guest agent: it acknowledges a requested checkpoint and then
// stops sending heartbeats.
func (f *closingFixture) answer() {
	rt := f.guest()
	if f.mute || rt == nil || f.vm.state.Status != "RUNNING" {
		return
	}
	requested := number(rt.VMHome["checkpointRequestedAt"])
	if requested == 0 {
		if rt.Heartbeat["lastHeartbeatAt"] != nil {
			rt.Heartbeat["lastHeartbeatAt"] = f.now
			f.patchGuest(closingRow{"heartbeat": rt.Heartbeat})
		}
		return
	}
	if number(rt.VMHome["checkpointAcknowledgedAt"]) != requested {
		f.vm.events = append(f.vm.events, "checkpoint")
		rt.VMHome["checkpointAcknowledgedAt"] = requested
		rt.VMHome["lastCheckpoint"] = closingRow{"completedAt": requested + 1, "instanceId": f.vm.state.ID}
		f.patchGuest(closingRow{"vmHome": rt.VMHome})
	}
}

// run lets the account and its retirements advance every 30 seconds.
func (f *closingFixture) run(limit time.Duration) (string, error) {
	f.t.Helper()
	var last error
	for end := f.now + limit.Milliseconds(); f.now < end; f.now += 30_000 {
		f.answer()
		suspension := f.op(f.plan.SuspensionOperationID)
		if suspension.Status == "succeeded" {
			return suspension.Status, nil
		}
		if suspension.NextAttemptAt == nil || *suspension.NextAttemptAt <= f.now {
			if err := f.d.runOperation(f.t.Context(), suspension); err != nil {
				last = err
			}
		}
		if held := f.op(f.plan.SuspensionOperationID); loops.ClassifyOrphanedOperation(held, f.now+1) != loops.OrphanActionSkipStr {
			f.t.Fatalf("a controller restart fails the suspension at %v", held.Steps)
		}
		root, err := f.db.Gateways.GetRoot(f.t.Context(), f.id)
		f.check(err)
		child, err := f.db.Journal.GetOperation(f.t.Context(), textField(root.RetirementClaim, "operationId"))
		f.check(err)
		if child != nil && (child.Status == "pending" || child.Status == "running") {
			f.check(f.d.advanceOperation(f.t.Context(), *child))
		}
	}
	return f.op(f.plan.SuspensionOperationID).Status, last
}

func (f *closingFixture) wantClosed(events string) {
	f.t.Helper()
	status, err := f.run(2 * time.Hour)
	if status != "succeeded" {
		f.t.Fatalf("suspension %s after two hours, computer %s, events %v: %v", status, f.vm.state.Status, f.vm.events, err)
	}
	if got := strings.Join(f.vm.events, ","); got != events {
		f.t.Fatalf("computer went through %q, want %q", got, events)
	}
	if writersOff := f.vm.state.Status == "TERMINATED" || f.vm.state.Status == "SUSPENDED"; !writersOff || f.guest() != nil {
		f.t.Fatalf("computer %s is still registered or running", f.vm.state.Status)
	}
	job, err := f.db.Jobs.GetDeletion(f.t.Context(), f.plan.DeletionID)
	f.check(err)
	owner, err := f.db.Users.Get(f.t.Context(), f.uid)
	f.check(err)
	if job.Status != "hibernating" || job.RetiredGatewayProofs[f.id]["runtime"] != "gce-vm" || owner.Home.HomeDisk["id"] != "1240" || owner.Home.Computer["instanceId"] != f.vm.state.ID {
		f.t.Fatalf("%s: the erasure cannot find the owner's computer and home: %v %v", job.Status, job.RetiredGatewayProofs, owner.Home)
	}
	if erase := f.op(f.plan.ErasureOperationID); erase.Status != "pending" || erase.NextAttemptAt == nil || *erase.NextAttemptAt != f.plan.EraseAfter {
		f.t.Fatalf("erasure no longer waits for its deadline: %s", erase.Status)
	}
}

func TestPostgresClosingAccountStopsItsComputer(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		before, after func(*closingFixture)
		events        string
	}{
		"running": {events: "checkpoint,stop"},
		"paused and resumed before": {events: "checkpoint,stop", before: func(f *closingFixture) {
			resumed := f.now - 600_000
			rt := f.guest()
			rt.VM["startedAt"] = resumed
			rt.Heartbeat["startedAt"] = resumed
			f.patchGuest(closingRow{"vm": rt.VM, "heartbeat": rt.Heartbeat, "vmHome": closingRow{"checkpointAcknowledgedAt": resumed - 60_000, "lastCheckpoint": closingRow{"completedAt": resumed - 59_000, "instanceId": f.vm.state.ID}}})
		}},
		"first move cancelled": {events: "stop", before: (*closingFixture).neverLive, after: (*closingFixture).retireShared},
		"park requested before closing": {events: "checkpoint,stop", before: func(f *closingFixture) {
			requested := f.now - 1000
			f.patchGuest(closingRow{"vmHome": closingRow{"checkpointRequestedAt": requested, "parkRequestedAt": requested}})
			f.patchRoot(closingRow{"desiredStatus": "paused"})
		}},
		"agent never answers": {events: "stop", before: func(f *closingFixture) { f.mute = true }},
		"agent lost its health sample": {events: "stop", before: func(f *closingFixture) {
			boot := f.guest().VMBootRecovery
			boot["ready"], boot["bundleVersion"] = false, "unavailable"
			f.patchGuest(closingRow{"vmBootRecovery": boot})
		}},
		"provider stop fails halfway": {events: "checkpoint,stop", before: func(f *closingFixture) { f.vm.stopErr = errors.New("provider timeout") }},
		"stopped by hand": {after: func(f *closingFixture) {
			f.vm.state.Status = "TERMINATED"
			f.patchRoot(closingRow{"desiredStatus": "paused"})
		}},
		"parked while serving": {before: func(f *closingFixture) {
			f.vm.state.Status = "SUSPENDED"
			rt := f.guest()
			rt.VM["status"], rt.VM["stopReason"], rt.VMInstance["replicas"] = "SUSPENDED", "idle", 0
			f.patchGuest(closingRow{"vm": rt.VM, "vmInstance": rt.VMInstance, "vmHome": closingRow{"checkpointAcknowledgedAt": f.now - 1000, "lastCheckpoint": closingRow{"completedAt": f.now - 999, "instanceId": f.vm.state.ID}}})
			f.patchRoot(closingRow{"desiredStatus": "paused"})
		}},
		"retirement fails once": {events: "checkpoint,stop", before: func(f *closingFixture) { f.runner.attempts = 0 }},
		"stopped by hand after a failed retirement": {before: (*closingFixture).neverLive, after: func(f *closingFixture) {
			f.retireShared()
			f.off()
			f.failedRetirement(true)
		}},
		"failed retirement with an outstanding park request": {after: func(f *closingFixture) {
			f.off()
			f.patchGuest(closingRow{"vmHome": closingRow{"checkpointRequestedAt": f.now, "parkRequestedAt": f.now}})
			f.failedRetirement(true)
		}},
		"failed retirement of a running computer": {events: "checkpoint,stop", after: func(f *closingFixture) { f.failedRetirement(true) }},
		"failed retirement whose record expired": {after: func(f *closingFixture) {
			f.off()
			f.failedRetirement(false)
		}},
		"computer that was rebuilt": {events: "checkpoint,stop", before: func(f *closingFixture) {
			f.vm.state.Labels["purpose"] = "octogee-rebuild-candidate"
			f.rebuilding("promoted")
		}},
		"computer without an instance record": {after: func(f *closingFixture) {
			f.vm.state.Status = "TERMINATED"
			f.patchGuest(closingRow{"vmInstance": platformstate.Clear})
		}},
		"computer that no record names": {events: "stop", before: (*closingFixture).unpublished, after: (*closingFixture).retireShared},
		"computer that appears during the retirement": {events: "stop", before: (*closingFixture).unpublished, after: func(f *closingFixture) {
			f.retireShared()
			f.vm.hidden = 2
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newClosingFixture(t)
			if tc.before != nil {
				tc.before(f)
			}
			f.close()
			if tc.after != nil {
				tc.after(f)
			}
			f.wantClosed(tc.events)
		})
	}
}

func TestPostgresClosingAccountLeavesAComputerItCannotProve(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*closingFixture){
		"the owner is assigned again": func(f *closingFixture) {
			f.check(f.db.Gateways.CreateAssignment(f.t.Context(), platformstate.GatewayAssignment{GatewayID: f.id, UID: f.uid, Slug: f.slug, Source: "migrate-user", State: "serving", Epoch: 2, CreatedAt: 1, UpdatedAt: 1}))
		},
		"another person is mounted": func(f *closingFixture) {
			hb := f.guest().Heartbeat
			hb["mountedCustomers"] = []string{f.slug, "other"}
			f.patchGuest(closingRow{"heartbeat": hb})
		},
		"another home disk is attached": func(f *closingFixture) {
			f.vm.disks.Home = closingRow{"id": "9123", "source": f.vm.disks.Home["source"]}
		},
		"no home disk is attached": func(f *closingFixture) { f.vm.disks.Home = nil },
		"another operation of the owner runs": func(f *closingFixture) {
			f.check(f.db.Journal.CreateOperation(f.t.Context(), closingRow{"id": "other", "kind": "deprovision-user", "status": "running", "createdBy": "fixture", "createdAt": f.now, "startedAt": f.now, "inputUid": f.uid, "input": closingRow{"uid": f.uid}, "steps": []any{}}))
		},
		"the computer has another owner": func(f *closingFixture) {
			f.vm.state.Labels = map[string]string{"octogee-owner-uid": "other"}
		},
		"a transfer still writes to it": func(f *closingFixture) {
			lease, expires, restart := "other", f.now+int64(24*time.Hour/time.Millisecond), 1
			f.check(f.db.MigrationTasks.Claim(f.t.Context(), platformstate.MigrationTransferTask{
				ID: platformstate.MigrationTransferTaskID("mig-other", "pre"), Kind: "gateway-rsync-transfer", MigrationID: "mig-other", Slug: f.slug, Mode: "pre",
				SourceGatewayID: f.shared, TargetGatewayID: f.id, Status: "running", Attempt: 1, AttemptID: "other-pre", CreatedAt: f.now, StartedAt: f.now, UpdatedAt: f.now,
				LeaseOwner: &lease, LeaseExpiresAt: &expires, LeasePod: &platformstate.MigrationTransferLeasePod{Name: "pod", UID: "id"}, LeaseRestartCount: &restart}, "", true))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newClosingFixture(t)
			f.close()
			change(f)
			if status, err := f.run(time.Hour); status == "succeeded" || err == nil || len(f.vm.events) > 0 {
				t.Fatalf("suspension %s, computer %s, %v: %v", status, f.vm.state.Status, f.vm.events, err)
			}
		})
	}
}

func TestPostgresClosingAccountWaitsForACheckpoint(t *testing.T) {
	t.Parallel()
	f := newClosingFixture(t)
	f.mute = true
	f.close()
	if _, err := f.run(14 * time.Minute); f.vm.state.Status != "RUNNING" {
		t.Fatalf("computer %s before its guest had time for a checkpoint: %v", f.vm.state.Status, err)
	}
	f.wantClosed("stop")
}

func TestPostgresClosingAccountIgnoresACheckpointFromBeforeARestart(t *testing.T) {
	t.Parallel()
	for name, restart := range map[string]func(*closingFixture){
		"recorded": func(f *closingFixture) {
			rt := f.guest()
			rt.VM["startedAt"] = f.now
			f.patchGuest(closingRow{"vm": rt.VM})
		},
		"seen by the provider only": func(f *closingFixture) {
			f.vm.state.LastStartTimestamp = time.UnixMilli(f.now).UTC().Format(time.RFC3339Nano)
		},
	} {
		for reads := 1; reads <= 3; reads++ {
			t.Run(fmt.Sprintf("%s, read %d", name, reads), func(t *testing.T) {
				t.Parallel()
				f, left := newClosingFixture(t), reads
				f.close()
				f.vm.observed = func() {
					root, err := f.db.Gateways.GetRoot(t.Context(), f.id)
					f.check(err)
					if f.guest().VMHome["checkpointAcknowledgedAt"] == nil || root.DesiredStatus != "paused" {
						return
					}
					if left--; left == 0 {
						f.vm.observed = nil
						restart(f)
					}
				}
				if _, err := f.run(14 * time.Minute); f.vm.observed != nil || f.vm.state.Status != "RUNNING" {
					t.Fatalf("restarted computer %s, %v: %v", f.vm.state.Status, f.vm.events, err)
				}
				f.wantClosed("checkpoint,stop")
			})
		}
	}
}

func TestPostgresClosingAccountLeavesAComputerThatARebuildTakes(t *testing.T) {
	t.Parallel()
	f := newClosingFixture(t)
	f.close()
	f.vm.observed = func() {
		f.vm.observed = nil
		f.rebuilding("preparing")
	}
	if status, err := f.run(time.Hour); status == "succeeded" || len(f.vm.events) > 0 {
		t.Fatalf("suspension %s, %v: %v", status, f.vm.events, err)
	}
}

func TestPostgresClosingAccountRetiresAGatewayWithoutAComputer(t *testing.T) {
	t.Parallel()
	for name, before := range map[string]func(*closingFixture){
		"the owner never had one": func(f *closingFixture) { f.vm.hidden = 1000 },
		"the owner keeps the one of an earlier gateway": func(f *closingFixture) {
			earlier := "gw-earlier"
			f.vm.state.Status = "TERMINATED"
			f.vm.state.Metadata["gateway-id"], f.vm.state.Labels["octogee-gateway-id"] = earlier, earlier
			f.check(f.db.Journal.CreateOperation(f.t.Context(), closingRow{"id": "retire-earlier", "kind": "retire-gateway", "status": "succeeded", "createdBy": "fixture", "createdAt": 1, "completedAt": 2, "gatewayId": earlier, "inputUid": f.uid,
				"input": closingRow{"gatewayId": earlier, "retirementClaimVersion": 1, "uid": f.uid, "userSlug": f.slug}, "steps": []any{}}))
			f.check(f.db.Users.Patch(f.t.Context(), f.uid, closingRow{"home": closingRow{"homeDisk": f.vm.disks.Home,
				"computer": closingRow{"gatewayId": earlier, "instanceId": f.vm.state.ID, "instanceName": f.vm.state.Name, "zone": "zone", "parkedAt": 1}}}, nil))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newClosingFixture(t)
			f.unpublished()
			before(f)
			f.close()
			f.retireShared()
			if status, err := f.run(2 * time.Hour); status != "succeeded" || f.guest() != nil || len(f.vm.events) > 0 {
				t.Fatalf("suspension %s, %v: %v", status, f.vm.events, err)
			}
		})
	}
}

func TestPostgresClosingAccountRetiresThePodThatServesItsOwner(t *testing.T) {
	t.Parallel()
	for _, home := range []string{"ephemeral", "persistent"} {
		t.Run(home, func(t *testing.T) {
			f := newClosingFixture(t)
			asked := f.onPod(home == "ephemeral")
			f.close()
			status, err := f.run(2 * time.Hour)
			job, e := f.db.Jobs.GetDeletion(t.Context(), f.plan.DeletionID)
			f.check(e)
			if status != "succeeded" || *asked != 0 || f.guest() != nil || job.Status != "hibernating" || job.RetiredGatewayProofs[f.id]["runtime"] != "cluster" {
				t.Fatalf("suspension %s, pod asked %d times, job %s %v: %v", status, *asked, job.Status, job.RetiredGatewayProofs, err)
			}
		})
	}
}

func TestPostgresClosingHobbyPodWaitsForGatewayOperation(t *testing.T) {
	t.Parallel()
	f := newClosingFixture(t)
	f.onPod(false)
	f.close()
	f.check(f.db.Journal.CreateOperation(t.Context(), closingRow{"id": "restart", "kind": "restart-gateway", "status": "running", "createdBy": "fixture", "createdAt": f.now, "startedAt": f.now, "gatewayId": f.id, "input": closingRow{"gatewayId": f.id}, "steps": []any{}}))
	status, err := f.run(time.Minute * 5)
	if status == "succeeded" || err == nil || !strings.Contains(err.Error(), "gateway operation in flight") || f.guest() == nil {
		t.Fatalf("suspension %s during a gateway restart: %v", status, err)
	}
}

func TestPostgresClosingAccountSpacesFailedRetirements(t *testing.T) {
	t.Parallel()
	f := newClosingFixture(t)
	f.close()
	f.runner.broken = true
	f.run(2 * time.Hour)
	if f.runner.attempts < 3 || f.runner.attempts > 20 {
		t.Fatalf("%d retirements of one gateway in two hours", f.runner.attempts)
	}
	f.runner.broken = false
	f.wantClosed("checkpoint,stop")
}

func TestPostgresClosingAccountLeavesAnUnrecordedComputerItCannotProve(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*closingFixture){
		"it serves another gateway": func(f *closingFixture) { f.vm.state.Metadata["gateway-id"] = "gw-other" },
		"it is no ordinary computer": func(f *closingFixture) {
			f.vm.state.Labels["purpose"] = "octogee-rebuild-candidate"
		},
		"the owner keeps another computer": func(f *closingFixture) {
			f.check(f.db.Users.Patch(f.t.Context(), f.uid, closingRow{"home": closingRow{"computer": closingRow{"gatewayId": "gw-earlier", "instanceId": "9"}}}, nil))
		},
		"the owner's home is another disk": func(f *closingFixture) {
			f.check(f.db.Users.Patch(f.t.Context(), f.uid, closingRow{"home": closingRow{"homeDisk": closingRow{"id": "9123", "source": "projects/project/zones/zone/disks/other"}}}, nil))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newClosingFixture(t)
			f.unpublished()
			change(f)
			f.close()
			f.retireShared()
			if status, err := f.run(time.Hour); status == "succeeded" || err == nil || len(f.vm.events) > 0 || f.guest().VM != nil {
				t.Fatalf("suspension %s, computer %v, %v: %v", status, f.guest().VM, f.vm.events, err)
			}
		})
	}
}

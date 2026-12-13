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
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

type warmVM struct {
	testVM
	disks  compute.GuestDisks
	events []string
}

func (v *warmVM) VerifiedGuestDisks(context.Context, compute.VmDescription, string, string) (compute.GuestDisks, error) {
	return v.disks, nil
}
func (v *warmVM) Resume(context.Context, string, string) error {
	v.events = append(v.events, "resume")
	v.state.Status = "RUNNING"
	return nil
}
func (v *warmVM) Suspend(context.Context, string, string) error {
	v.events = append(v.events, "suspend")
	v.state.Status = "SUSPENDED"
	return nil
}
func (v *warmVM) PublishGuestImage(_ context.Context, expected compute.VmDescription, gateway, owner, image string) error {
	if expected.ID != v.state.ID || gateway != "gw-alice" || owner != "u-alice" {
		return context.Canceled
	}
	v.events = append(v.events, "publish")
	v.state.Metadata["gateway-image"] = image
	return nil
}

type fixtureAuthority struct {
	release adminapi.ResolvedGatewayRelease
}

func (a fixtureAuthority) ResolveBySourceSHA(context.Context, string) (*adminapi.ResolvedGatewayRelease, error) {
	return &a.release, nil
}
func testRetainedGuest(t *testing.T, d *deploymentReconciler, old, rt map[string]any) {
	previousNow, previousVM, previousSurge := d.now, d.vm, d.surge
	t.Cleanup(func() { d.now, d.vm, d.surge = previousNow, previousVM, previousSurge })
	ctx, db := t.Context(), d.store
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	id, uid, source := "gw-alice", "u-alice", "shared-warm"
	check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": source, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	home := map[string]any{"id": "33", "source": "projects/project/zones/zone/disks/home"}
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "parked-fixture"}, func(tx *platformstate.Store) error {
		check(tx.Gateways.DeleteAssignment(ctx, id, uid, nil))
		check(tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: source, UID: uid, Slug: "alice", State: "serving", Epoch: 2, Source: "migrate-user", CreatedAt: 200, UpdatedAt: 200}))
		return tx.Users.Patch(ctx, uid, map[string]any{"gateway": map[string]any{"gatewayId": source, "gatewayAssignedAt": 200}, "home": map[string]any{"homeDisk": home}}, nil)
	}))
	check(db.Users.SetActivationLease(ctx, uid, map[string]any{"leaseId": "lease", "generation": 3, "targetGatewayId": id, "status": "parked"}, platformstate.ActivationLeaseFence{Statuses: []string{"active"}}))
	check(db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "paused"}, nil))
	rt["status"] = "SUSPENDED"
	check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vm": rt}, nil))
	guest := &warmVM{testVM: *d.vm.(*testVM), disks: compute.GuestDisks{Home: home, BootImageID: "77", BootDiskID: "55"}}
	guest.state.Status = "SUSPENDED"
	d.vm = guest
	d.surge = &surge.SurgeRuntimeClient{Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/surge-ready" {
			t.Fatal("unexpected VM call")
		}
		return httptest.NewRecorder().Result(), nil
	})}
	now := int64(300)
	d.now = func() time.Time { return time.UnixMilli(now) }
	data, _ := json.Marshal(old)
	digest := "sha256:" + strings.Repeat("2", 64)
	var payload map[string]any
	check(json.Unmarshal([]byte(strings.ReplaceAll(string(data), strings.Repeat("1", 64), strings.Repeat("2", 64))), &payload))
	sha := strings.Repeat("a", 40)
	release := adminapi.ResolvedGatewayRelease{Payload: payload, Artifact: payload, PayloadHash: helm.CanonicalFingerprint(payload), SourceSHA: sha, ManifestDigest: digest}
	handler := adminapi.NewServer(adminapi.ServerDeps{Store: db, ReleaseAuthority: fixtureAuthority{release}, InternalServiceKey: "fixture", Now: d.now}).Handler()
	enqueue := func(suffix string, want int) string {
		req := httptest.NewRequest("POST", "/api/admin/isolated-gateways/"+id+"/prewarm-guest-release"+suffix, strings.NewReader(`{"uid":"u-alice","environmentRollout":true,"sourceSha":"`+sha+`"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Internal-Service-Key", "fixture")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %d: %s", suffix, rec.Code, rec.Body.String())
		}
		var reply map[string]any
		check(json.Unmarshal(rec.Body.Bytes(), &reply))
		return textField(reply, "operationId")
	}
	enqueue("?dryRun=true", 200)
	ops, err := db.Journal.ListOperationsForUID(ctx, uid, "prewarm-gateway", nil)
	check(err)
	if len(ops) != 0 {
		t.Fatal("dry run wrote to journal")
	}
	operation := enqueue("", 202)
	if operation == "" || enqueue("", 202) != operation {
		t.Fatal("duplicate prewarm")
	}
	load := func() platformstate.OperationRecord {
		op, err := db.Journal.GetOperation(ctx, operation)
		check(err)
		return *op
	}
	check(d.operationTick(ctx))
	if load().Output["prewarmState"] != "booting" {
		t.Fatal("not claimed")
	}
	guest.disks.BootDiskID = "99"
	if err := d.operationTick(ctx); err == nil || len(guest.events) > 0 {
		t.Fatal("replaced disk woke")
	}
	guest.disks.BootDiskID = "55"
	for range 3 {
		check(d.operationTick(ctx))
	}
	if strings.Join(guest.events, ",") != "resume" {
		t.Fatal("published before new healthy evidence", guest.events)
	}
	now = 400
	container := func(name, repo string) map[string]any {
		return map[string]any{"name": name, "running": true, "imageReference": "registry/" + repo + "@" + digest, "digests": []any{"registry/" + repo + "@" + digest}}
	}
	check(db.FleetRegistry.Patch(ctx, id, map[string]any{"heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": now}, "vmImages": map[string]any{"instanceId": "123", "observedAt": now, "containers": []any{container("gateway", "octogee-gateway-builder"), container("gateway-edge", "gateway-edge")}}}, nil))
	for range 5 {
		check(d.operationTick(ctx))
	}
	op := load()
	if op.Status != "succeeded" || op.Output["prewarmState"] != "parked" || op.Output["homeDiskId"] != "33" || op.Output["bootDiskId"] != "55" || op.Output["instanceId"] != "123" || number(op.Output["guestVerifiedAt"]) != now || number(op.Output["release"]) != 3 || strings.Join(guest.events, ",") != "resume,publish,suspend" {
		t.Fatalf("incomplete proof %v %+v", guest.events, op)
	}
	if enqueue("", 200) != "" {
		t.Fatal("already-current requeued")
	}
}

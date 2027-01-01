package controller

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http/httptest"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
)

func TestPostgresWakePromotedBuilderWithRetainedSource(t *testing.T) {
	t.Parallel()
	f := automaticReturn(t)
	f.moveOwner("shared-replacement")
	f.demand()
	f.finish(f.enqueue(3), 3)
	ctx, db := t.Context(), f.db
	type row = map[string]any
	home := f.guest.disks.Home
	maps.Copy(home, row{"name": "home", "projectId": "project", "zone": "zone", "diskType": "pd-balanced"})
	f.check(db.Users.Patch(ctx, f.uid, row{"home": row{"homeDisk": home}}, nil))
	f.guest.state.Labels = map[string]string{"purpose": "octogee-rebuild-candidate",
		"octogee-environment": "test", "octogee-owner-uid": f.uid, "octogee-gateway-id": f.id}
	old := compute.VmDescription{ID: "122", Name: "old", Zone: "zone", Status: "TERMINATED", Metadata: map[string]string{"gateway-id": "former", "octogee-owner-uid": f.uid}}
	f.d.vm = &promotedGuestVM{warmVM: f.guest, prior: []compute.VmDescription{old}}
	current := f.runtime()
	current.VMHome["durableRebuildCandidate"] = row{
		"phase": "promoted", "uid": f.uid,
		"sourceGatewayId": "former", "sourceAssignmentEpoch": 182,
		"instanceId": f.guest.state.ID, "home": home,
		"targetRelease": row{"release": 1, "openclawSourceSha": f.release(1).SourceSHA, "payloadHash": f.release(1).PayloadHash}}
	f.check(db.FleetRegistry.Patch(ctx, f.id, row{"vmHome": current.VMHome}, nil))
	f.check(db.Gateways.CreateRoot(ctx, row{
		"gatewayId": "former", "createdAt": 1, "createdBy": "fixture", "updatedAt": 180, "updatedBy": "rebuild", "latestRelease": 1,
		"desiredRelease": 1, "liveRelease": 1, "desiredStatus": "paused", "configSchemaVersion": 1,
		"gatewayClass": "isolated", "profile": "isolated", "imageProfile": "isolated", "sizingTier": "s", "sizingProfile": "retained",
		"ownerUid": f.uid, "builderSlug": f.slug,
		"allocation": row{"kind": "disposable-builder", "schemaVersion": 1, "leaseId": "lease-g3", "generation": 3, "claimedByUid": f.uid}}))
	prior := maps.Clone(home)
	prior["name"], prior["source"], prior["id"] = "prior", "projects/project/zones/zone/disks/prior", "87"
	retired := row{"uid": f.uid, "instanceId": old.ID, "operationId": "rebuild", "home": prior}
	f.check(db.FleetRegistry.Create(ctx, row{
		"gatewayId": "former", "runtime": "gce-vm", "release": 1, "createdAt": 1,
		"lifecycle": "serving", "helm": row{}, "lastError": row{}, "heartbeat": row{"status": "unknown"},
		"vm":         row{"status": old.Status, "instanceId": old.ID, "instanceName": old.Name, "zone": old.Zone},
		"vmInstance": row{"ownerUid": f.uid, "builderSlug": f.slug},
		"vmHome":     row{"durableRebuildRetiredHome": retired}}))
	if code, body := f.wake("home/prepare"); code != 200 {
		t.Fatalf("prepare: %d %s", code, body)
	}
	setMarker := func(m row) {
		f.check(db.FleetRegistry.Patch(ctx, "former", row{"vmHome": row{"durableRebuildRetiredHome": m}}, nil))
	}
	for key, bad := range (row{"uid": "another", "instanceId": "777", "home": home, "operationId": "different"}) {
		changed := maps.Clone(retired)
		changed[key] = bad
		setMarker(changed)
		if code, body := f.wake("isolated-gateway/allocate"); code != 409 {
			t.Fatalf("accepted changed %s: %d %s", key, code, body)
		}
	}
	setMarker(retired)
	allocate := func(id string) (int, string) {
		return f.post("users/"+f.uid+"/isolated-gateway/allocate", fmt.Sprintf(`{
			"leaseId":"lease-g4","generation":4,"sourceGatewayId":%q,"sourceAssignmentEpoch":%d,
			"sizingKey":"retained","sizingTier":"s","parkedGateway":{"gatewayId":%q,"generation":3}
		}`, f.source, f.epoch, id))
	}
	if code, body := allocate("former"); code != 409 {
		t.Fatalf("accepted stale reference: %d %s", code, body)
	}
	f.check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{
		GatewayID: "former", UID: f.uid, Slug: f.slug, Source: "migrate-user", State: "serving", Epoch: 1, CreatedAt: 1, UpdatedAt: 1,
	}))
	if code, body := allocate(f.id); code != 409 {
		t.Fatalf("ignored occupied source: %d %s", code, body)
	}
	f.check(db.Gateways.DeleteAssignment(ctx, "former", f.uid, nil))
	req := httptest.NewRequest("GET", "/api/admin/fleet/state?sections=users,gateways,assignments,runtimes", nil)
	req.Header.Set("X-Internal-Service-Key", "fixture")
	w := httptest.NewRecorder()
	f.admin.ServeHTTP(w, req)
	var view struct {
		Gateways []struct {
			GatewayID             string
			RetainedRebuildSource bool
		}
	}
	f.check(json.Unmarshal(w.Body.Bytes(), &view))
	flags := map[string]bool{}
	for _, g := range view.Gateways {
		flags[g.GatewayID] = g.RetainedRebuildSource
	}
	if !flags["former"] || flags[f.id] {
		t.Errorf("unexpected retained sources: %v", flags)
	}
	if code, body := allocate(f.id); code != 200 {
		t.Fatalf("allocate: %d %s", code, body)
	}
	user, err := db.Users.Get(ctx, f.uid)
	f.check(err)
	former, err := db.Gateways.GetRoot(ctx, "former")
	f.check(err)
	if user.ActivationLease["targetGatewayId"] != f.id || former.DesiredStatus != "paused" || former.Allocation.Generation != 3 {
		t.Fatal("wake did not preserve the former gateway and select the promoted guest")
	}
}

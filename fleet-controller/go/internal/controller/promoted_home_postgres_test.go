package controller

import (
	"context"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
)

type promotedGuestVM struct {
	*warmVM
	prior []compute.VmDescription
}

func (vm promotedGuestVM) List(_ context.Context, _ string, labels map[string]string) ([]compute.VmDescription, error) {
	for k, v := range labels {
		if vm.state.Labels[k] != v {
			return vm.prior, nil
		}
	}
	return []compute.VmDescription{vm.state}, nil
}

func TestPostgresPromotedBuilderReturn(t *testing.T) {
	t.Parallel()
	c := newCommittedGuestMove(t, true)
	c.d.releaseEnvironment = "test"
	guest := &promotedGuestVM{warmVM: c.vm}
	c.d.vm = guest
	c.vm.state.Labels = map[string]string{"purpose": "octogee-rebuild-candidate", "octogee-environment": "test", "octogee-owner-uid": c.uid, "octogee-gateway-id": c.iso}
	home := c.vm.disks.Home
	maps.Copy(home, map[string]any{"projectId": "project", "zone": "zone", "name": "home", "sizeGb": 20, "diskType": "pd-balanced"})
	c.check(c.db.Users.Patch(c.ctx, c.uid, map[string]any{"home": map[string]any{"homeDisk": home}}, nil))
	marker := map[string]any{"phase": "promoted", "uid": c.uid, "sourceGatewayId": "former", "sourceAssignmentEpoch": 0, "instanceId": c.vm.state.ID, "home": home,
		"targetRelease": map[string]any{"release": 1, "openclawSourceSha": stoppedGuestBuild, "payloadHash": strings.Repeat("1", 64)}}
	c.check(c.db.FleetRegistry.Patch(c.ctx, c.iso, map[string]any{"vmHome": map[string]any{"durableRebuildCandidate": marker}}, nil))
	end := c.drive(c.move(), 20*time.Minute)
	if end.op.Status != "succeeded" || end.served != c.shared || c.vm.state.Status != "SUSPENDED" || c.sends["scheduler-retire@"+c.guestIP()] != 1 {
		t.Fatalf("return %s at %v, serving %q guest %s: %v", end.op.Status, lastStep(end.op), end.served, c.vm.state.Status, end.lastErr)
	}
	user, err := c.db.Users.Get(c.ctx, c.uid)
	c.check(err)
	prepare := func() error { return c.d.verifyHome(c.ctx, *user, map[string]any{"homeSizeGiB": 20}) }
	c.check(prepare())
	// A preceding rebuild can retain an older guest with ordinary labels.
	old := compute.VmDescription{ID: "122", Name: "old", Zone: "zone", Status: "TERMINATED", Metadata: map[string]string{"octogee-owner-uid": c.uid, "gateway-id": "former"}}
	guest.prior = []compute.VmDescription{old}
	if prepare() == nil {
		t.Fatal("accepted another guest without a retirement record")
	}
	disk := maps.Clone(home)
	disk["name"], disk["source"], disk["id"] = "prior", "projects/project/zones/zone/disks/prior", "87"
	retired := map[string]any{"uid": c.uid, "instanceId": old.ID, "operationId": "rebuild", "home": disk}
	c.check(c.db.FleetRegistry.Create(c.ctx, map[string]any{"gatewayId": "former", "runtime": "gce-vm", "release": 1, "createdAt": 1, "lifecycle": "serving", "helm": map[string]any{}, "lastError": map[string]any{}, "heartbeat": map[string]any{"status": "unknown"}, "vm": map[string]any{"status": old.Status, "instanceId": old.ID, "instanceName": old.Name, "zone": old.Zone}, "vmHome": map[string]any{"durableRebuildRetiredHome": retired}}))
	c.check(prepare())
	guest.prior[0].Status = "RUNNING"
	if prepare() == nil {
		t.Fatal("accepted a running previous guest")
	}
	guest.prior = nil
	for key, bad := range map[string]any{"uid": "wrong", "phase": "preparing", "instanceId": "456", "home": map[string]any{"id": "88"}, "sourceGatewayId": c.iso, "targetRelease": nil} {
		rt, err := c.db.FleetRegistry.Get(c.ctx, c.iso)
		c.check(err)
		changed := maps.Clone(marker)
		changed[key] = bad
		rt.VMHome["durableRebuildCandidate"] = changed
		c.check(c.db.FleetRegistry.Patch(c.ctx, c.iso, map[string]any{"vmHome": rt.VMHome}, nil))
		if prepare() == nil {
			t.Fatalf("accepted changed %s", key)
		}
		rt.VMHome["durableRebuildCandidate"] = marker
		c.check(c.db.FleetRegistry.Patch(c.ctx, c.iso, map[string]any{"vmHome": rt.VMHome}, nil))
	}
	c.vm.disks.Home = maps.Clone(home)
	c.vm.disks.Home["id"] = "89"
	if prepare() == nil {
		t.Fatal("accepted a different provider disk")
	}
}

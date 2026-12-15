package migration

import (
	"testing"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func TestWarmedOperatorGuest(t *testing.T) {
	in := HandoffRequest{UID: "u", To: "builder"}
	g := operatorGuest{instance: "123", name: "vm", zone: "z", boot: "100", image: "111", disk: "33", source: "disk"}
	vm := &proofVM{instance: compute.VmDescription{ID: g.instance, Name: g.name, Zone: g.zone, Status: "RUNNING", InternalIP: "10.0.0.1", Metadata: map[string]string{"gateway-id": in.To, "octogee-owner-uid": in.UID}}, disks: compute.GuestDisks{BootDiskID: g.boot, BootImageID: g.image, Home: map[string]any{"id": g.disk, "source": g.source}}}
	pod := surge.SurgePod{UID: compute.GatewayVMPodName(in.To, g.instance), PodIP: vm.instance.InternalIP}
	if err := g.verify(t.Context(), vm, in, pod); err != nil {
		t.Fatal(err)
	}
	for key, p := range map[string]*string{
		"zone": &vm.instance.Zone, "name": &vm.instance.Name, "instance": &vm.instance.ID, "pod": &pod.UID, "address": &pod.PodIP,
		"owner": &in.UID, "boot": &vm.disks.BootDiskID, "image": &vm.disks.BootImageID, "home": &g.disk, "source": &g.source,
	} {
		t.Run(key, func(t *testing.T) {
			original := *p
			*p = "changed"
			defer func() { *p = original }()
			if g.verify(t.Context(), vm, in, pod) == nil {
				t.Fatal("accepted changed guest")
			}
		})
	}
}

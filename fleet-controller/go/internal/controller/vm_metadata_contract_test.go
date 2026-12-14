package controller

import (
	"context"
	"os"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

type metadataCapture struct {
	compute.VmClient
	created *compute.VmCreateOpts
}

func (m *metadataCapture) List(context.Context, string, map[string]string) ([]compute.VmDescription, error) {
	return nil, nil
}

func (m *metadataCapture) PlaceAcrossZones(_ context.Context, zones []string, opts compute.VmCreateOpts, _ bool) (*compute.VmDescription, error) {
	m.created = &opts
	return &compute.VmDescription{
		ID: "456", Name: opts.Name, Zone: zones[0], InternalIP: "10.1.1.3", Status: "RUNNING",
		CreationTimestamp: time.UnixMilli(10).UTC().Format(time.RFC3339Nano),
		Labels:            opts.Labels, Metadata: opts.Metadata, MachineType: opts.MachineType, ProvisioningModel: opts.ProvisioningModel,
		ServiceAccounts: []compute.ServiceAccount{{Email: opts.ServiceAccount, Scopes: []string{"https://www.googleapis.com/auth/cloud-platform", "https://www.googleapis.com/auth/userinfo.email"}}},
	}, nil
}

func (m *metadataCapture) VerifiedGuestDisks(_ context.Context, vm compute.VmDescription, _, _ string) (compute.GuestDisks, error) {
	return compute.GuestDisks{Home: map[string]any{"name": vm.Name + "-home", "sizeGb": 30}, BootImageID: "101", BootDiskID: "102"}, nil
}

func TestFirstVMMetadataCoversGuestAgentAttributes(t *testing.T) {
	agent, err := os.ReadFile("../../../../desktop/image/rootfs/usr/local/bin/octo-gateway-agent")
	if err != nil {
		t.Fatal(err)
	}
	var read []string
	for _, m := range regexp.MustCompile(`\$\(attr ([a-z-]+)\)`).FindAllStringSubmatch(string(agent), -1) {
		if !slices.Contains(read, m[1]) {
			read = append(read, m[1])
		}
	}
	slices.Sort(read)
	if !slices.Equal(read, []string{"cluster-pod-cidr", "gateway-id", "gateway-image", "octogee-api-url"}) {
		t.Fatalf("octo-gateway-agent reads %v; set each new attribute when the controller creates the VM", read)
	}

	vm := &metadataCapture{}
	d := &deploymentReconciler{vm: vm, releaseEnvironment: "test", env: map[string]string{"GATEWAY_COMPUTE_PROJECT_ID": "project"}}
	uid := "UidA"
	root := platformstate.GatewayRoot{GatewayID: "b-x", OwnerUID: &uid}
	rt := &platformstate.FleetRegistryRecord{VMSpec: map[string]any{
		"zones": []any{"us-west1-b"}, "serviceAccountEmail": "gateway@project.iam.gserviceaccount.com", "subnetwork": "subnet",
		"desktop": "omarchy", "homeDiskSizeGb": float64(30), "bootDiskType": "pd-ssd", "diskSizeGb": float64(20),
		"machineType": "e2-standard-4", "provisioningModel": "SPOT",
	}}
	opts := helm.UpsertInstanceOpts{ImageRepository: "registry.example/gateway", ImageTag: "main.abc123"}
	image := &compute.BootImageConfig{Project: "project", Image: "sample", ID: "101"}
	if _, _, err := d.createFirstVM(context.Background(), root, rt, opts, "172.20.7.7", &platformstate.PlatformUserRecord{UID: uid}, image, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if vm.created == nil {
		t.Fatal("no VM created")
	}
	want := map[string]string{"gateway-id": "b-x", "gateway-image": "registry.example/gateway:main.abc123", "octogee-api-url": "http://172.20.7.7:3001"}
	for _, key := range read {
		if key == "cluster-pod-cidr" {
			continue
		}
		if got := vm.created.Metadata[key]; got == "" || got != want[key] {
			t.Fatalf("VM metadata %s = %q, want %q", key, got, want[key])
		}
	}
}

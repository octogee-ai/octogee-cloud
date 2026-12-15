package compute

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"strings"
)

// RebindParked changes labels before the boot metadata. Both writes use
// Compute fingerprints and repeat the caller's placement guard. A lost
// response after relabelling is safe to retry while the VM remains stopped.
func (c *GCEVmClient) RebindParked(ctx context.Context, expected VmDescription, updates map[string]string, check func() error) error {
	uid, from, target := updates["octogee-owner-uid"], expected.Metadata["gateway-id"], updates["gateway-id"]
	refusal := errors.New("parked computer binding changed")
	if check == nil || uid == "" || from == "" || target == "" || from == target || expected.ID == "" || expected.Status != "TERMINATED" || expected.MetadataFingerprint == "" || expected.LabelFingerprint == "" || expected.Metadata["octogee-owner-uid"] != uid || expected.Labels["octogee-owner-uid"] != strings.ToLower(uid) || expected.Labels["purpose"] != "octogee-computer" || updates["octogee-environment"] != expected.Labels["octogee-environment"] || updates["octogee-environment"] == "" {
		return refusal
	}
	name, zone := expected.Name, expected.Zone
	labels := maps.Clone(expected.Labels)
	observed := func() (*VmDescription, error) {
		if err := check(); err != nil {
			return nil, err
		}
		vm, err := c.Get(ctx, zone, name)
		if err != nil {
			return nil, err
		}
		if vm == nil || vm.ID != expected.ID || vm.Name != name || vm.Zone != zone || vm.Status != "TERMINATED" || vm.MetadataFingerprint != expected.MetadataFingerprint || vm.Metadata["gateway-id"] != from || vm.Metadata["octogee-owner-uid"] != uid || !maps.Equal(vm.Labels, labels) {
			return nil, refusal
		}
		return vm, nil
	}
	key := "octogee-gateway-id"
	if labels[key] != strings.ToLower(target) {
		if labels[key] != strings.ToLower(from) {
			return refusal
		}
		vm, err := observed()
		if err != nil {
			return err
		}
		if vm.LabelFingerprint != expected.LabelFingerprint {
			return refusal
		}
		labels[key] = strings.ToLower(target)
		var op ComputeOperation
		if err = c.HTTP.doJSON(ctx, false, http.MethodPost, c.instancePath(zone, name)+"/setLabels", map[string]any{"labels": labels, "labelFingerprint": vm.LabelFingerprint}, &op); err != nil {
			return err
		}
		if err = c.HTTP.WaitZoneOperation(ctx, false, zone, op.Name); err != nil {
			return err
		}
	}
	vm, err := observed()
	if err != nil {
		return err
	}
	return c.updateMetadata(ctx, zone, name, vm, updates)
}

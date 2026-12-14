package controller

import (
	"context"
	"errors"
	"net"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func validPrelaunch(r platformstate.GatewayRoot, pod surge.SurgePod, health *surge.SurgePodHealth, migration string) bool {
	a := r.Allocation
	if health == nil || r.GatewayClass != "isolated" || r.DesiredStatus != "running" || r.RuntimeRestartFence != nil || r.RetirementClaim != nil || a == nil || a.Kind != "disposable-builder" || a.ClaimedByUID == "" || a.ClaimedByUID != value(r.OwnerUID) || a.Generation < 1 || health.HeldGeneration != a.Generation || health.Status != "booting" || !health.AttemptFencing || health.TerminalTarget != nil || health.HeldMigrationID != "" && health.HeldMigrationID != migration {
		return false
	}
	tag, _, _ := strings.Cut(pod.Image, "@")
	tag = tag[strings.LastIndex(tag, ":")+1:]
	if tag == "" || (tag != health.Version && !strings.HasSuffix(pod.Image, ":"+health.Version)) {
		return false
	}
	if migration == "" {
		return health.PrelaunchState == "held" && len(health.MountedCustomers) == 0 && len(health.MigratingIn) == 0
	}
	if health.PrelaunchState != "held" && (health.PrelaunchState != "hydrated" || health.HeldMigrationID != migration) {
		return false
	}
	for _, slugs := range [][]string{health.MountedCustomers, health.MigratingIn} {
		if len(slugs) > 1 || len(slugs) == 1 && (health.HeldMigrationID != migration || slugs[0] != value(r.BuilderSlug)) {
			return false
		}
	}
	return true
}

func heldGuest(r platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, rel *platformstate.GatewayRelease, bundle map[string]any, now int64, migration string) bool {
	rendered := number(bundle["renderedAt"])
	return rendered > 0 && rel != nil && rt != nil && number(rt.VMImages["observedAt"]) >= rendered && number(rt.Heartbeat["lastHeartbeatAt"]) >= rendered && adminapi.PrelaunchGuest(r, rt, rel.Payload, now, migration)
}

// An isolated gateway cannot become ready until its owner has been transferred.
// Permit the migration to begin only on the independently observed, reserved target.
func (d *deploymentReconciler) admitHeldPod(ctx context.Context, r platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, rel *platformstate.GatewayRelease, opts helm.UpsertInstanceOpts) error {
	if r.Allocation == nil || r.DesiredStatus != "running" || d.surge == nil || rt == nil || value(rt.Runtime) != "cluster" || rt.Release != r.DesiredRelease {
		return nil
	}
	if r.LiveRelease != nil {
		if *r.LiveRelease != r.DesiredRelease || opts.EphemeralHomeGiB != nil || opts.HobbyCheckpoint != nil {
			return nil
		}
		return d.resumeOwnedPod(ctx, r, rel, opts)
	}
	pod, err := d.readMovePod(ctx, r.GatewayID, true)
	if err != nil {
		return err
	}
	if pod.Image != opts.ImageRepository+":"+opts.ImageTag || pod.EdgeImage != opts.GatewayEdgeImageRepository+":"+opts.GatewayEdgeImageTag || !net.ParseIP(pod.PodIP).IsPrivate() {
		return errors.New("prelaunch image changed")
	}
	h, err := d.surge.ReadPodHealth(ctx, pod, r.GatewayID)
	if err != nil {
		return err
	}
	if !validPrelaunch(r, pod, h, "") {
		return errors.New("waiting for claimed isolated prelaunch")
	}
	return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "gateway-runtime.claim-prelaunch"}, func(tx *platformstate.Store) error {
		root, err := tx.Gateways.GetRoot(ctx, r.GatewayID)
		if err != nil {
			return err
		}
		runtime, err := tx.FleetRegistry.Get(ctx, r.GatewayID)
		if err != nil {
			return err
		}
		release, err := tx.Gateways.GetRelease(ctx, r.GatewayID, r.DesiredRelease)
		if err != nil {
			return err
		}
		if root == nil || root.Revision != r.Revision || release == nil || release.PayloadHash != rel.PayloadHash || runtime == nil || value(runtime.Runtime) != "cluster" || runtime.Release != r.DesiredRelease || runtime.VM != nil || runtime.VMInstance != nil {
			return errors.New("isolated deployment changed")
		}
		assigned, err := tx.Gateways.ListAssignments(ctx, r.GatewayID, 0)
		if err != nil {
			return err
		}
		if len(assigned) != 0 {
			return errors.New("isolated prelaunch already assigned")
		}
		u, err := tx.Users.Get(ctx, value(r.OwnerUID))
		if err != nil {
			return err
		}
		if err := firstSource(ctx, tx, r, u); err != nil {
			return err
		}
		if err := tx.Gateways.PatchRoot(ctx, r.GatewayID, map[string]any{"liveRelease": r.DesiredRelease}, &platformstate.GatewayRootFence{Revision: r.Revision}); err != nil {
			return err
		}
		return tx.FleetRegistry.Patch(ctx, r.GatewayID, map[string]any{"lifecycle": "serving"}, &platformstate.FleetRegistryFence{Revision: runtime.Revision})
	})
}

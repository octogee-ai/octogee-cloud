package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

var errResumeChanged = errors.New("isolated pod resume authority changed")

// A resumed home already owns its serving assignment. Unlike first boot,
// no inbound migration will reserve and release this pod's process gate.
func (d *deploymentReconciler) resumeOwnedPod(ctx context.Context, root platformstate.GatewayRoot, rel *platformstate.GatewayRelease, opts helm.UpsertInstanceOpts) error {
	id, slug := root.GatewayID, value(root.BuilderSlug)
	if slug == "" || root.Allocation == nil || root.Allocation.Kind != "disposable-builder" || root.RetirementClaim != nil || root.RuntimeRestartFence != nil || root.EphemeralWriter != nil {
		return nil
	}
	pod, err := d.readMovePod(ctx, id, true)
	if err != nil {
		return err
	}
	if pod.Ready {
		return fmt.Errorf("%w: pod already ready", errResumeChanged)
	}
	if pod.Image != opts.ImageRepository+":"+opts.ImageTag || pod.EdgeImage != opts.GatewayEdgeImageRepository+":"+opts.GatewayEdgeImageTag {
		return fmt.Errorf("%w: pod image pair", errResumeChanged)
	}
	confirmPod := func() error {
		current, err := d.readMovePod(ctx, id, true)
		if err != nil {
			return err
		}
		if current != pod {
			return fmt.Errorf("%w: pod identity after observation", errResumeChanged)
		}
		return nil
	}
	confirmCluster := func(_ *platformstate.Store, rt *platformstate.FleetRegistryRecord, _ *platformstate.PlatformUserRecord) error {
		if value(rt.Runtime) != "cluster" || rt.VM != nil || rt.VMInstance != nil || rt.VMHome != nil || rt.VMBootRecovery != nil || rt.VMStopOnPark != nil {
			return errResumeChanged
		}
		return nil
	}
	return d.resumeOwnedEndpoint(ctx, root, rel, pod, opts.ImageTag, confirmPod, confirmCluster)
}

type resumeRegistryCheck func(*platformstate.Store, *platformstate.FleetRegistryRecord, *platformstate.PlatformUserRecord) error

func (d *deploymentReconciler) resumeOwnedEndpoint(ctx context.Context, root platformstate.GatewayRoot, rel *platformstate.GatewayRelease, pod surge.SurgePod, tag string, confirmEndpoint func() error, confirmRegistry resumeRegistryCheck) error {
	id, slug := root.GatewayID, value(root.BuilderSlug)
	mig := "surge-" + id + "-" + pod.UID
	at := surge.MoveEndpoint{Pod: pod, GatewayID: id, MigrationID: mig, Slug: slug}
	h, err := d.surge.ReadReleasedOwnerHealth(ctx, at, root.Allocation.Generation)
	if err != nil {
		return err
	}
	if h.Status != "booting" || (h.PrelaunchState != "held" && h.PrelaunchState != "hydrated") {
		return nil
	}
	version, _, _ := strings.Cut(tag, "@")
	if h.HeldMigrationID != "" && h.HeldMigrationID != mig {
		// Inbound activation and recovery own their own process gates.
		return nil
	}
	switch {
	case h.HeldGeneration != root.Allocation.Generation || h.HeldGeneration < 1:
		return fmt.Errorf("%w: claimed process generation", errResumeChanged)
	case h.Version != tag && h.Version != version:
		return fmt.Errorf("%w: process version", errResumeChanged)
	case h.PrelaunchState == "hydrated" && h.HeldMigrationID != mig || h.TerminalTarget != nil:
		return fmt.Errorf("%w: handoff state", errResumeChanged)
	case !h.OnlyOwnerImportPin(slug):
		return fmt.Errorf("%w: foreign or duplicate import pin", errResumeChanged)
	case len(h.MountedCustomers) > 1 || len(h.MountedCustomers) == 1 && h.MountedCustomers[0] != slug:
		return fmt.Errorf("%w: mounted roster", errResumeChanged)
	}
	var assignment *platformstate.GatewayAssignment
	verify := func() error {
		if err := confirmEndpoint(); err != nil {
			return err
		}
		return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "controller.confirm-owned-pod", ReadOnly: true}, func(tx *platformstate.Store) error {
			owner, e := ownedPodAssignment(ctx, tx, root, rel, confirmRegistry)
			if e != nil {
				return fmt.Errorf("verify serving owner: %w", e)
			}
			if assignment != nil && (assignment.Revision != owner.Revision || assignment.Epoch != owner.Epoch || assignment.UID != owner.UID) {
				return fmt.Errorf("%w: serving assignment changed after reservation", errResumeChanged)
			}
			assignment = owner
			return nil
		})
	}
	if err := verify(); err != nil {
		// Initial prelaunch has a live release before it has a serving
		// assignment. Its pending migration will drive activation.
		if errors.Is(err, errResumeChanged) {
			return nil
		}
		return err
	}
	return d.surge.ResumeOwnedPod(ctx, at, root.Allocation.Generation, verify)
}

func ownedPodAssignment(ctx context.Context, tx *platformstate.Store, observed platformstate.GatewayRoot, rel *platformstate.GatewayRelease, confirmRegistry resumeRegistryCheck) (*platformstate.GatewayAssignment, error) {
	id, uid := observed.GatewayID, value(observed.OwnerUID)
	root, err := tx.Gateways.GetRoot(ctx, id)
	if err != nil {
		return nil, err
	}
	if root == nil || root.Revision != observed.Revision || root.GatewayClass != "isolated" || root.DesiredStatus != "running" || root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease || root.RuntimeRestartFence != nil || root.RetirementClaim != nil {
		return nil, errResumeChanged
	}
	release, err := tx.Gateways.GetRelease(ctx, id, root.DesiredRelease)
	if err != nil {
		return nil, err
	}
	if release == nil || release.PayloadHash != rel.PayloadHash {
		return nil, errResumeChanged
	}
	rt, err := tx.FleetRegistry.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if rt == nil || rt.Release != root.DesiredRelease {
		return nil, errResumeChanged
	}
	rows, err := tx.Gateways.ListAssignments(ctx, id, 2)
	if err != nil {
		return nil, err
	}
	if len(rows) != 1 || rows[0].UID != uid || rows[0].Slug != value(root.BuilderSlug) || rows[0].State != "serving" || rows[0].Epoch < 1 || rows[0].SharedSurgeForwardRecovery != nil {
		return nil, errResumeChanged
	}
	assigned, err := tx.Gateways.ListAssignmentsForUID(ctx, uid)
	if err != nil {
		return nil, err
	}
	if len(assigned) != 1 || assigned[0].GatewayID != id || assigned[0].Revision != rows[0].Revision {
		return nil, errResumeChanged
	}
	user, err := tx.Users.Get(ctx, uid)
	if err != nil {
		return nil, err
	}
	if !leaseCurrent(*root, user) || !user.Admitted || user.OpenClaw.Status != "complete" || user.Fences.PendingNativeSchedulerRetirement != nil {
		return nil, errResumeChanged
	}
	if err := confirmRegistry(tx, rt, user); err != nil {
		return nil, err
	}
	if err := excludeCompetingTransfers(ctx, tx, rows[0], ""); err != nil {
		return nil, err
	}
	return &rows[0], nil
}

// A retained import marker may coexist with a committed assignment. Never
// interpret it as historical while another operation or copy owns the source.
func excludeCompetingTransfers(ctx context.Context, tx *platformstate.Store, a platformstate.GatewayAssignment, authorized string) error {
	id, uid := a.GatewayID, a.UID
	ops, err := tx.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
	if err != nil {
		return err
	}
	for _, op := range ops {
		if authorized != "" && op.ID == authorized {
			continue
		}
		if value(op.GatewayID) == id || value(op.InputUID) == uid || op.Input["gatewayId"] == id || op.Input["fromGatewayId"] == id || op.Input["toGatewayId"] == id || op.Input["uid"] == uid {
			return fmt.Errorf("%w: competing operation", errResumeChanged)
		}
	}
	tasks, err := tx.MigrationTasks.ListByStatus(ctx, []string{"pending", "running"})
	if err != nil {
		return err
	}
	for _, task := range tasks {
		if task.SourceGatewayID == id || task.TargetGatewayID == id || task.Slug == a.Slug {
			return fmt.Errorf("%w: outstanding transfer attempt", errResumeChanged)
		}
	}
	return nil
}

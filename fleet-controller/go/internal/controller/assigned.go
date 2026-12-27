package controller

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func (d *deploymentReconciler) freshObservedPods(ctx context.Context, id string, expected []surge.SurgePod) ([]kube.K8sObject, surge.SurgePodSnapshot, error) {
	var out surge.SurgePodSnapshot
	items, _, err := d.gatewayPodsAcrossNamespaces(ctx, id)
	if err != nil {
		return nil, out, err
	}
	observed, err := observeSurgePods(id, items)
	if err != nil || !reflect.DeepEqual(expected, observed) {
		return nil, out, errors.New("pod set changed during surge")
	}
	out.Pods = observed
	for _, p := range observed {
		out.ObservedPodUIDs = append(out.ObservedPodUIDs, p.UID)
	}
	return items, out, nil
}

func (d *deploymentReconciler) freshPods(ctx context.Context, id string, expected []surge.SurgePod) (surge.SurgePodSnapshot, error) {
	_, out, err := d.freshObservedPods(ctx, id, expected)
	return out, err
}

func (d *deploymentReconciler) verifySurgeBuild(ctx context.Context, root platformstate.GatewayRoot, payload map[string]any, source, target surge.SurgePod) error {
	if root.LiveRelease == nil {
		return errors.New("cannot prove source release")
	}
	rt, err := d.store.FleetRegistry.Get(ctx, root.GatewayID)
	if err != nil {
		return err
	}
	if rt == nil {
		return errors.New("surge runtime unavailable")
	}
	build, _ := rt.OpenClawHealthyBuild.(string)
	if build == "" || build != textField(payload, "openclawSourceSha") {
		return errors.New("native build has not been verified")
	}
	live, err := d.store.Gateways.GetRelease(ctx, root.GatewayID, *root.LiveRelease)
	if err != nil {
		return err
	}
	if live != nil && live.PayloadHash == helm.CanonicalFingerprint(live.Payload) && textField(live.Payload, "openclawSourceSha") == build {
		old := surge.ImmutableImage(textField(live.Payload, "imageRepository") + ":" + textField(live.Payload, "imageTag"))
		next := surge.ImmutableImage(textField(payload, "imageRepository") + ":" + textField(payload, "imageTag"))
		if old != "" && old == next && old == surge.ImmutableImage(source.ObservedGatewayImage) && next == surge.ImmutableImage(target.ObservedGatewayImage) {
			return nil
		}
	}
	ok, err := surge.VerifyRecoveredSurge(ctx, d.store, root, source, target, build)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("no verified same-build or recovered surge authority")
	}
	return nil
}

// Export detaches the source before the standby confirms activation.
// An owned pin permits resuming that publication, never skipping it.
func (s *sharedSession) surgeRoster(source, target *surge.SurgePodHealth) bool {
	pins := target.MigratingIn
	// Receipt-capable supervisors always return an object, even when
	// empty. A legacy standby cannot prove completion after detach.
	if target.FinishedImports == nil || len(source.MigratingIn) != 0 || len(target.MountedCustomers) != len(target.FinishedImports) {
		return false
	}
	if len(pins) == 0 {
		return len(target.MountedCustomers) == 0 && s.exactRoster(source.MountedCustomers)
	}
	if !source.BoundReady() || !target.BoundStandby() || !s.exactRoster(slices.Concat(source.MountedCustomers, pins)) {
		return false
	}
	// The map keys are unique. With equal lengths, checking every key
	// proves a one-to-one match even if the wire roster has duplicates.
	for slug := range target.FinishedImports {
		if !target.StandbyImport(slug, s.owner()) {
			return false
		}
	}
	for _, a := range s.rows {
		if slices.Contains(pins, a.Slug) && (!s.owns(a) || a.SharedSurgeForwardRecovery == nil) {
			return false
		}
	}
	return true
}

func (d *deploymentReconciler) assignedSurge(ctx context.Context, s *sharedSession, payload map[string]any, observed []surge.SurgePod, source, target surge.SurgePod) error {
	id := s.root.GatewayID
	if err := d.verifySurgeBuild(ctx, s.root, payload, source, target); err != nil {
		return err
	}
	// The standby opens store connections even before reporting healthy.
	if err := d.withSharedLogin(ctx, s.root, nil); err != nil {
		return err
	}
	sh, err := d.surge.ReadPodHealth(ctx, source, id)
	if err != nil {
		return err
	}
	th, err := d.surge.ReadPodHealth(ctx, target, id)
	if err != nil {
		return err
	}
	if th.HandoffReleased {
		return nil
	}
	if th.FinishedImports == nil {
		return errors.New("assigned surge requires standby import receipt support")
	}
	tag := textField(payload, "imageTag")
	ref, _, _ := strings.Cut(tag, "@")
	if th.Version != ref && th.Version != tag || !sh.HandoffReleased || sh.Status != "ready" || !s.surgeRoster(sh, th) {
		return errors.New("waiting for exact signed surge rosters")
	}
	if err := d.withSharedLogin(ctx, s.root, func(ctx context.Context) error {
		if _, err := d.freshPods(ctx, id, observed); err != nil {
			return err
		}
		return s.change(ctx, "reserve", "")
	}); err != nil {
		return err
	}
	check := func(ctx context.Context) error {
		if _, err := d.freshPods(ctx, id, observed); err != nil {
			return err
		}
		return s.check(ctx)
	}
	for _, a := range s.rows {
		if a.SharedSurgeForwardRecovery != nil {
			continue
		}
		if err := check(ctx); err != nil {
			return err
		}
		if err := d.surge.Quiesce(ctx, surge.SurgeUserTransferReq{GatewayID: id, Slug: a.Slug, SourcePod: source, TargetPod: target, MigrationID: s.owner()}); err != nil {
			return err
		}
	}
	// An interrupted transfer can finish while custody is unchanged.
	// Never combine a fresh standby roster with the original source read.
	readRosters := func(ctx context.Context, p surge.SurgePod, id string) (*surge.SurgePodHealth, error) {
		src, err := d.surge.ReadPodHealth(ctx, source, id)
		if err != nil {
			return nil, err
		}
		dst, err := d.surge.ReadPodHealth(ctx, p, id)
		if err != nil {
			return nil, err
		}
		if !src.HandoffReleased || src.Status != "ready" || dst.HandoffReleased || dst.Version != th.Version || !s.surgeRoster(src, dst) {
			return nil, errors.New("surge rosters changed during handoff")
		}
		return dst, nil
	}
	deps := surge.SurgeHandoffDeps{
		ReadAssignments: s.assignments,
		ListPods: func(ctx context.Context, id string) (surge.SurgePodSnapshot, error) {
			return d.freshPods(ctx, id, observed)
		},
		ReadPodHealth: readRosters,
		Scheduler: func(ctx context.Context, req surge.SchedulerMigrationReq) (*surge.SchedulerMigrationResult, error) {
			// A concurrent import can finish before export or between export
			// and stage. Reconcile its pin before sending either request.
			current, err := readRosters(ctx, target, id)
			if err != nil {
				return nil, err
			}
			if slices.Contains(current.MigratingIn, req.Slug) {
				return nil, errors.New("standby import appeared during scheduler transfer")
			}
			return d.surge.CallSchedulerMigration(ctx, req)
		},
		TransferUser: func(ctx context.Context, req surge.SurgeUserTransferReq) error {
			if err := check(ctx); err != nil {
				return err
			}
			current, err := readRosters(ctx, target, id)
			if err != nil {
				return err
			}
			if slices.Contains(current.MigratingIn, req.Slug) != req.ResumeFinal || current.StandbyImport(req.Slug, req.MigrationID) {
				return errors.New("standby import changed before transfer")
			}
			if err := s.change(ctx, "forward", req.Slug); err != nil {
				return err
			}
			return d.surge.TransferShared(ctx, req, check)
		},
		CompleteHandoff: func(ctx context.Context, id string, p surge.SurgePod, mig string) error {
			if err := check(ctx); err != nil {
				return err
			}
			for _, a := range s.rows {
				if !reflect.DeepEqual(a.SharedSurgeForwardRecovery, s.marker()) {
					return errors.New("missing durable transfer marker")
				}
			}
			if err := d.verifySurgeBuild(ctx, s.root, payload, source, target); err != nil {
				return err
			}
			// New transfers acquire pins after the initial roster check.
			// Verify the whole standby immediately before releasing it.
			current, err := readRosters(ctx, p, id)
			if err != nil {
				return err
			}
			if !s.exactRoster(current.MountedCustomers) ||
				!s.exactRoster(current.MigratingIn) || len(current.FinishedImports) != len(s.rows) {
				return errors.New("standby roster changed before release")
			}
			for _, a := range s.rows {
				if !current.StandbyImport(a.Slug, mig) {
					return errors.New("lost completed standby import")
				}
			}
			return d.surge.CompleteSurgeHandoff(ctx, p, id, mig)
		},
	}
	_, err = surge.OrchestrateSurgeHandoff(ctx, deps, id, target.Image)
	return err
}

// A released standby may retain import pins until its assignments serve.
// Only the matching pod's completed imports can cross this boundary.
func (s *sharedSession) completedPins(h *surge.SurgePodHealth) bool {
	if len(h.MigratingIn) != len(h.FinishedImports) {
		return false
	}
	if len(h.MigratingIn) == 0 {
		return true
	}
	if !h.BoundImportPins() {
		return false
	}
	seen := make(map[string]bool)
	for _, slug := range h.MigratingIn {
		if seen[slug] || h.FinishedImports[slug] != s.owner() || !slices.Contains(h.MountedCustomers, slug) {
			return false
		}
		seen[slug] = true
	}
	return true
}

func (d *deploymentReconciler) activateShared(ctx context.Context, root platformstate.GatewayRoot) error {
	id := root.GatewayID
	rows, err := d.store.Gateways.ListAssignments(ctx, id, 0)
	if err != nil {
		return err
	}
	pending := false
	for _, a := range rows {
		if a.SharedSurgeForwardRecovery != nil || a.State == "quiescing" && surge.IsSameGatewaySurgeOwner(id, a.UpdatedByOperationID) {
			pending = true
		}
	}
	if !pending {
		return nil
	}
	pods, err := observeSurgePods(id, d.cache.ListGatewayPods(id))
	if err != nil {
		return err
	}
	if len(pods) != 1 || !pods[0].Ready {
		return errors.New("waiting for source removal")
	}
	target := pods[0]
	s := sharedSession{db: d.store, root: root, rows: rows, target: target.UID, now: d.now}
	if err := s.check(ctx); err != nil {
		return err
	}
	health, err := d.surge.ReadPodHealth(ctx, target, id)
	if err != nil {
		return err
	}
	if !health.HandoffReleased || health.Status != "ready" || !s.exactRoster(health.MountedCustomers) || !s.completedPins(health) {
		return errors.New("waiting for assigned roster on released target")
	}
	for _, a := range s.rows {
		if !reflect.DeepEqual(a.SharedSurgeForwardRecovery, s.marker()) {
			return errors.New("cannot activate scheduler without target custody")
		}
		if _, err := d.freshPods(ctx, id, pods); err != nil {
			return err
		}
		if err := s.check(ctx); err != nil {
			return err
		}
		op := surge.SurgeSchedulerOperationID(id, surge.SurgeAssignment{UID: a.UID, Slug: a.Slug, Epoch: a.Epoch, UpdatedAt: a.UpdatedAt, SharedSurgeForwardRecovery: a.SharedSurgeForwardRecovery}, target.UID)
		if err := d.surge.ActivateScheduler(ctx, target, id, a.Slug, op); err != nil {
			return err
		}
	}
	if _, err := d.freshPods(ctx, id, pods); err != nil {
		return err
	}
	return s.change(ctx, "activate", "")
}

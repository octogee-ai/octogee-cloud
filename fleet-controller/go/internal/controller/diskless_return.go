package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/usersnapshot"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

var errDiskless = errors.New("diskless return custody changed")

// The original pod no longer exists. Do not run transfer, flush or rollback
// against a replacement pod. Every step resumes from the journal and repeats
// the same lease, assignment, excluded-writer and destination checks.
type disklessRun struct {
	adminapi.PlacementMove
	d          *deploymentReconciler
	op         *platformstate.OperationRecord
	mig, phase string
	claim      int64
	pod        surge.SurgePod
	src, dst   *platformstate.GatewayRoot
	u          *platformstate.PlatformUserRecord
	row        *platformstate.GatewayAssignment
	transfer   *platformstate.ScheduleTransfer
	pin        map[string]any
	config     map[string]any
	fresh      bool
	plan       *adminapi.RebuildPlan

	coachStore, coachSchema string
	allowRebind, rebind     bool
}

const maxDisklessReturnPhases = 12

func (d *deploymentReconciler) disklessReturn(ctx context.Context, op platformstate.OperationRecord) error {
	return runBoundedPhases(
		ctx,
		op,
		d.now,
		maxDisklessReturnPhases,
		d.disklessReturnStep,
		d.store.Journal.GetOperation,
		errDiskless,
		errors.New("diskless return step limit reached"),
		func(cur platformstate.OperationRecord) bool {
			return cur.CancellationRequestedAt != nil && cur.CutoverCommittedAt == nil
		},
		func(cur platformstate.OperationRecord, status string, durationMs int64) {
			d.recordMigrationPhase(cur, normalizeDisklessPhase(textField(cur.Output, "phase")), status, durationMs)
		},
	)
}

func (d *deploymentReconciler) disklessReturnStep(ctx context.Context, op platformstate.OperationRecord) error {
	i := op.Input
	m := adminapi.PlacementMove{UID: textField(i, "uid"), Slug: textField(i, "userSlug"), From: textField(i, "fromGatewayId"), To: textField(i, "toGatewayId"), ID: op.ID, Source: textField(i, "source"), DurableRecovery: true, Expected: 9007199254740991}
	if op.Kind != "migrate-user" || value(op.Origin) != "automatic" || value(op.CreatedBy) != "glm-controller-placement-policy" || value(op.InputUID) != m.UID || value(op.GatewayID) != m.To || i["durableRecovery"] != true || len(i) != 6 || m.Source != "builder-activation-lease" || m.UID == "" || m.Slug == "" || m.To == "" || m.From == "" {
		return errDiskless
	}
	r := &disklessRun{PlacementMove: m, d: d, op: &op, mig: "mig-" + op.ID, phase: textField(op.Output, "phase"), allowRebind: true}
	if op.StartedAt != nil {
		r.claim = *op.StartedAt
	}
	if err := r.tx(ctx, nil); err != nil {
		return err
	}
	if r.rebind {
		if err := r.rebindTarget(ctx); err != nil {
			return err
		}
		r.allowRebind = false
		if err := r.tx(ctx, nil); err != nil {
			return err
		}
	}
	r.allowRebind = false
	switch r.phase {
	case "":
		return r.tx(ctx, func(tx *platformstate.Store) error {
			now := d.now().UnixMilli()
			return r.advance(ctx, tx, "claimed", map[string]any{"status": "running", "startedAt": now, "firstStartedAt": now})
		})
	case "claimed":
		return r.commit(ctx)
	case "dispatched", "restored", "staged", "verified", "acknowledged", "resumed", "activated":
		return r.restore(ctx)
	default:
		return errDiskless
	}
}

func (r *disklessRun) tx(ctx context.Context, fn func(*platformstate.Store) error) error {
	pod, err := r.d.movePod(ctx, r.To)
	if err != nil {
		return err
	}
	if r.pod.UID != "" && (r.pod.UID != pod.UID || r.pod.PodIP != pod.PodIP || r.pod.GatewayContainerID != pod.GatewayContainerID || r.pod.EdgeContainerID != pod.EdgeContainerID) {
		return errDiskless
	}
	r.pod = pod
	return r.d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "diskless-return.verify", ReadOnly: fn == nil}, func(tx *platformstate.Store) error {
		if err := r.load(ctx, tx); err != nil {
			return err
		}
		if fn != nil {
			return fn(tx)
		}
		return nil
	})
}

// Match the artifact identity used by the broker, which omits release metadata.
func disklessArtifact(payload map[string]any) string {
	artifact := map[string]any{}
	for _, k := range []string{"imageRepository", "imageTag", "openclawSourceSha", "gatewayEdgeImage", "profileImages"} {
		if v, ok := payload[k]; ok {
			artifact[k] = v
		}
	}
	return helm.CanonicalFingerprint(artifact)
}

func (r *disklessRun) load(ctx context.Context, tx *platformstate.Store) error {
	r.rebind = false
	op, err := tx.Journal.GetOperation(ctx, r.ID)
	if err != nil {
		return err
	}
	if op == nil || !reflect.DeepEqual(op.Input, r.op.Input) || op.Kind != r.op.Kind || value(op.Origin) != value(r.op.Origin) || value(op.CreatedBy) != value(r.op.CreatedBy) || value(op.InputUID) != r.UID || value(op.GatewayID) != r.To || op.CompletedAt != nil || op.SupersededBy != nil || op.CancellationRequestedAt != nil && op.CutoverCommittedAt == nil || op.SourceTransferExecution != nil || op.UserMigrationV2 != nil || op.SchedulerHandoffLost != nil || op.SchedulerHandoffReleased != nil && *op.SchedulerHandoffReleased {
		return errDiskless
	}
	if r.phase == "" {
		if op.Status != "pending" || op.Revision != r.op.Revision || op.StartedAt != nil || op.FirstStartedAt != nil || len(op.Steps) > 0 || len(op.Output) > 0 {
			return errDiskless
		}
	} else if op.Status != "running" || op.StartedAt == nil || r.claim <= 0 || *op.StartedAt != r.claim || op.Output["disklessReturnVersion"] != "1" || op.Output["phase"] != r.phase {
		return errDiskless
	}
	r.op = op
	now := r.d.now().UnixMilli()
	r.src, err = tx.Gateways.GetRoot(ctx, r.From)
	if err != nil {
		return err
	}
	r.dst, err = tx.Gateways.GetRoot(ctx, r.To)
	if err != nil {
		return err
	}
	r.u, err = tx.Users.Get(ctx, r.UID)
	if err != nil {
		return err
	}
	if !r.DisklessOwner(r.u, r.src, now) || !strings.HasPrefix(r.To, "shared-") || r.dst == nil || r.dst.OwnerUID != nil || r.dst.Allocation != nil || r.dst.BuilderSlug != nil {
		return errDiskless
	}
	rt, err := tx.FleetRegistry.Get(ctx, r.To)
	if err != nil {
		return err
	}
	if !adminapi.ReadyForPlacement(r.dst, rt, now) || value(rt.Runtime) != "cluster" {
		return errDiskless
	}
	rel, err := tx.Gateways.GetRelease(ctx, r.To, rt.Release)
	if err != nil {
		return err
	}
	proof, err := observedSharedWriter(*r.dst, rt, rel, r.pod, now)
	if err != nil {
		return err
	}
	if proof.Release <= 0 || len(proof.Build) != 40 {
		return errDiskless
	}
	pin := map[string]any{"release": proof.Release, "openclawSourceSha": proof.Build, "payloadHash": disklessArtifact(rel.Payload)}
	if r.pin != nil && !reflect.DeepEqual(pin, r.pin) {
		return errDiskless
	}
	r.pin = pin
	if r.phase != "" {
		if !reflect.DeepEqual(op.Output["writer"], r.src.EphemeralWriter) {
			return errDiskless
		}
		oldPodUID, oldPodName := textField(op.Output, "targetPodUid"), textField(op.Output, "targetPodName")
		if oldPodUID == "" || oldPodName == "" {
			return errDiskless
		}
		releaseChanged := helm.CanonicalFingerprint(op.Output["targetRelease"]) != helm.CanonicalFingerprint(pin)
		podChanged := oldPodUID != r.pod.UID || oldPodName != r.pod.Name
		if releaseChanged && r.phase != "claimed" {
			return errDiskless
		}
		if podChanged || releaseChanged {
			if !r.allowRebind {
				return errDiskless
			}
			r.rebind = true
		}
	}
	r.transfer, err = tx.ScheduleTransfers.Get(ctx, r.UID, r.mig)
	if err != nil {
		return err
	}
	if r.phase == "" || r.phase == "claimed" {
		if op.CutoverCommittedAt != nil || op.RestoreAttempt != nil || op.SourceRuntimeRecovery != nil || op.SchedulerHandoff != nil || r.transfer != nil {
			return errDiskless
		}
		r.row, err = r.DisklessSource(ctx, tx, r.src, r.dst, r.u, now)
		if err != nil {
			return err
		}
		return r.checkpoints(ctx, tx, now)
	}
	return r.resumeState(ctx, tx)
}

// Isolated brokers record generation instead of an assignment epoch. A
// partially completed activation can still have the preceding Shared anchor.
func (r *disklessRun) sourceStore(a platformstate.AgentStoreRecord) bool {
	if a.Kind != "agent" || !migration.AgentForSlug(a.AgentID, r.Slug) || a.StoreID == "" || a.Schema == "" || a.GatewayID == nil {
		return false
	}
	if *a.GatewayID == r.From {
		if a.Generation != nil && *a.Generation != r.src.Allocation.Generation {
			return false
		}
		if a.AssignmentEpoch != nil {
			return *a.AssignmentEpoch == r.row.Epoch
		}
		return a.Generation != nil
	}
	l := r.u.ActivationLease
	if a.AssignmentEpoch == nil || *a.AssignmentEpoch < 0 || *a.GatewayID != l["sourceGatewayId"] || *a.AssignmentEpoch != r.row.Epoch-1 {
		return false
	}
	epoch := *a.AssignmentEpoch
	actual := l["sourceAssignmentEpoch"]
	return actual == epoch || actual == int64(epoch) || actual == float64(epoch)
}

func (r *disklessRun) checkpoints(ctx context.Context, tx *platformstate.Store, now int64) error {
	anchors, err := tx.AgentStores.List(ctx, r.UID)
	if err != nil {
		return err
	}
	coach := "octogee-" + r.Slug + "-coach"
	// Archived projects retain their stores but do not run scheduled jobs.
	projects, err := tx.Workspaces.ListProjects(ctx, r.Slug)
	if err != nil {
		return err
	}
	archived := map[string]bool{}
	for _, p := range projects {
		if p.OwnerUID == r.UID && p.Agent != nil && migration.ArchivedProject(p) {
			archived[projectCoachID(r.Slug, p.ProjectSlug)] = true
		}
	}
	var roster []any
	var coachRow platformstate.AgentStoreRecord
	for _, a := range anchors {
		if !r.sourceStore(a) || archived[a.AgentID] {
			continue
		}
		roster = append(roster, a.AgentID)
		if a.AgentID == coach {
			coachRow = a
		}
	}
	if coachRow.AgentID == "" {
		return errDiskless
	}
	if r.coachStore != "" && (r.coachStore != coachRow.StoreID || r.coachSchema != coachRow.Schema) {
		return errDiskless
	}
	r.coachStore, r.coachSchema = coachRow.StoreID, coachRow.Schema
	cross := true
	if r.src.LiveRelease != nil {
		rel, err := tx.Gateways.GetRelease(ctx, r.From, *r.src.LiveRelease)
		if err != nil {
			return err
		}
		if rel != nil && rel.PayloadHash == helm.CanonicalFingerprint(rel.Payload) && disklessArtifact(rel.Payload) == r.pin["payloadHash"] {
			cross = false
		}
	}
	var config map[string]any
	if cross {
		rt, err := tx.FleetRegistry.Get(ctx, r.From)
		if err != nil {
			return err
		}
		if rt == nil {
			return errDiskless
		}
		cp := nestedMap(nestedMap(rt.Heartbeat, "configStatus"), "acceptedCheckpoint")
		if cp["uid"] != r.UID || cp["podUid"] != r.src.EphemeralWriter["podUid"] || number(cp["assignmentEpoch"]) != int64(r.row.Epoch) || number(cp["observedAt"]) <= 0 || number(cp["observedAt"]) > now || len(textField(cp, "commit")) != 40 || !healthyBuildRE.MatchString(textField(cp, "commit")) {
			return errDiskless
		}
		config = map[string]any{"commit": cp["commit"], "observedAt": cp["observedAt"]}
	}
	if r.plan != nil && (cross != r.fresh || !reflect.DeepEqual(config, r.config)) {
		return errDiskless
	}
	r.fresh, r.config = cross, config
	plan, err := adminapi.ReadDisklessPlan(ctx, tx, r.u, r.From, r.row.Epoch, textField(config, "commit"))
	if err != nil {
		return err
	}
	if plan == nil || !sameAgentSet(plan.Snapshot["agentIds"], roster) || r.plan != nil && !reflect.DeepEqual(plan, r.plan) {
		return errDiskless
	}
	r.plan = plan
	return nil
}

func (r *disklessRun) rebindTarget(ctx context.Context) error {
	return r.tx(ctx, func(tx *platformstate.Store) error {
		if !r.rebind {
			return nil
		}
		patch := map[string]any{}
		if r.phase != "claimed" && r.fresh {
			attempt := maps.Clone(r.op.RestoreAttempt)
			preflight := maps.Clone(nestedMap(attempt, "freshPreflight"))
			preflight["targetPodUid"] = r.pod.UID
			attempt["freshPreflight"] = preflight
			if _, exists := attempt["freshRuntimeStoreReceipt"]; exists {
				receipt := maps.Clone(nestedMap(attempt, "freshRuntimeStoreReceipt"))
				receipt["podUid"] = r.pod.UID
				attempt["freshRuntimeStoreReceipt"] = receipt
			}
			patch["restoreAttempt"] = attempt
			if r.u.Fences.RestoreFence != nil {
				fence := maps.Clone(r.u.Fences.RestoreFence)
				fencePreflight := maps.Clone(nestedMap(fence, "freshPreflight"))
				fencePreflight["targetPodUid"] = r.pod.UID
				fence["freshPreflight"] = fencePreflight
				if err := tx.Users.SetFence(ctx, r.UID, "restoreFence", fence, r.u.Fences.RestoreFence); err != nil {
					return err
				}
			}
		}
		return r.advance(ctx, tx, r.phase, patch)
	})
}

func (r *disklessRun) advance(ctx context.Context, tx *platformstate.Store, next string, patch map[string]any, steps ...string) error {
	if patch == nil {
		patch = map[string]any{}
	}
	now := r.d.now().UnixMilli()
	out := maps.Clone(r.op.Output)
	if out == nil {
		out = map[string]any{}
	}
	out["disklessReturnVersion"], out["phase"], out["targetRelease"], out["writer"] = "1", next, r.pin, r.src.EphemeralWriter
	out["targetPodUid"], out["targetPodName"] = r.pod.UID, r.pod.Name
	patch["lastProgressAt"], patch["output"] = now, out
	if len(steps) > 0 {
		rows := slices.Clone(r.op.Steps)
		for _, name := range steps {
			rows = append(rows, map[string]any{"name": name, "status": "done", "startedAt": now, "completedAt": now})
		}
		patch["steps"] = rows
	}
	return tx.Journal.PatchOperation(ctx, r.ID, patch, opFence(*r.op))
}

func (r *disklessRun) commit(ctx context.Context) error {
	var fresh map[string]any
	if r.fresh {
		body := map[string]any{"migrationId": r.mig, "gatewayId": r.To, "uid": r.UID, "slug": r.Slug, "expectedSystemConfigCommit": r.config["commit"], "targetOpenClawSourceSha": r.pin["openclawSourceSha"], "disklessShared": map[string]any{"fromGatewayId": r.From, "claimStartedAt": r.claim, "targetRelease": r.pin}}
		report, err := r.d.surge.RebuildPreflight(ctx, r.pod.PodIP, r.To, body)
		if err != nil {
			return err
		}
		omissions, ok := adminapi.RebuildOmissions(report["skippedSettings"])
		if !ok || report["configRevision"] != r.config["commit"] {
			return rebuildAck("target preflight")
		}
		fresh = map[string]any{"configRevision": report["configRevision"], "targetPodUid": r.pod.UID, "configOmissions": omissions}
	}
	return r.tx(ctx, func(tx *platformstate.Store) error {
		now := r.d.now().UnixMilli()
		epoch := r.row.Epoch
		snap := maps.Clone(r.plan.Snapshot)
		snap["operationId"] = r.mig
		export := map[string]any{"agentIds": snap["agentIds"], "snapshot": snap}
		intent := map[string]any{"uid": r.UID, "slug": r.Slug, "gatewayId": r.To, "fromGatewayId": r.From, "assignmentEpoch": epoch + 1, "operationId": r.ID, "claimStartedAt": r.claim, "attemptId": fmt.Sprintf("%s-%d", r.ID, r.claim), "dispatchClaimStartedAt": r.claim, "phase": "dispatched", "dispatchedAt": now, "targetRelease": r.pin, "workspaceCommits": r.plan.Commits, "workspaceObservedAt": r.u.WorkspaceCheckpoint["observedAt"]}
		if fresh != nil {
			intent["freshPreflight"], intent["freshRuntimeStores"], intent["expectedSystemConfigCommit"], intent["sourceConfigCheckpoint"] = fresh, true, r.config["commit"], r.config
		}
		transfer := platformstate.ScheduleTransfer{UID: r.UID, MigrationID: r.mig, Slug: r.Slug, SourceGatewayID: r.From, TargetGatewayID: r.To, NativeExport: export, Records: []any{}, Skipped: []any{}, SnapshotAt: number(r.u.ScheduleCheckpoint["observedAt"])}
		if err := tx.ScheduleTransfers.Create(ctx, transfer); err != nil {
			return err
		}
		if err := tx.Gateways.PatchRoot(ctx, r.From, map[string]any{"desiredStatus": "paused", "updatedBy": r.ID, "updatedAt": now}, &platformstate.GatewayRootFence{Revision: r.src.Revision, DesiredStatuses: []string{"running"}}); err != nil {
			return err
		}
		if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: r.To, UID: r.UID, Slug: r.Slug, State: "serving", Source: "migrate-user", Epoch: epoch + 1, CreatedAt: now, UpdatedAt: now, UpdatedByOperationID: &r.ID}); err != nil {
			return err
		}
		if err := tx.Gateways.DeleteAssignment(ctx, r.From, r.UID, &platformstate.GatewayAssignmentFence{Revision: r.row.Revision, Epoch: &epoch, States: []string{"serving"}}); err != nil {
			return err
		}
		mirror := map[string]any{"gatewayId": r.To, "gatewayAssignedAt": now, "gatewayProfile": "standard", "controlUiEnabled": false}
		if err := tx.Users.SetGatewayMirror(ctx, r.UID, mirror, &platformstate.UserFence{Revision: r.u.Revision, HasGatewayID: true, GatewayID: &r.From}); err != nil {
			return err
		}
		if err := tx.Users.SetFence(ctx, r.UID, "restoreFence", intent, "absent"); err != nil {
			return err
		}
		// The placement client can advance the lease between enqueue and claim.
		// Bind any unclaimed return in the same transaction as the assignment.
		l := maps.Clone(r.u.ActivationLease)
		status := textField(l, "status")
		if status == "returning" && l["returnOperationId"] == r.ID {
			if at := number(l["returningAt"]); at <= 0 || at > now {
				return errDiskless
			}
		} else {
			if l["returnOperationId"] != nil || l["returningAt"] != nil || !slices.Contains([]string{"active", "activating", "returning"}, status) {
				return errDiskless
			}
			a := r.src.Allocation
			l["status"], l["returnOperationId"], l["returningAt"], l["returnReason"] = "returning", r.ID, now, "source-unavailable"
			if err := tx.Users.SetActivationLease(ctx, r.UID, l, platformstate.ActivationLeaseFence{HasLeaseID: true, LeaseID: &a.LeaseID, HasGeneration: true, Generation: &a.Generation, Statuses: []string{status}}); err != nil {
				return err
			}
		}
		handoff := map[string]any{"uid": r.UID, "slug": r.Slug, "migrationId": r.mig, "fromGatewayId": r.From, "toGatewayId": r.To, "stageAfterCutover": true}
		saved := map[string]any{"targetSchedulerMigrationId": r.mig + "-declarations", "snapshotHash": helm.CanonicalFingerprint(snap)}
		if fresh == nil {
			saved["coachStoreId"], saved["coachSchema"] = r.coachStore, r.coachSchema
		}
		return r.advance(ctx, tx, "dispatched", map[string]any{"cutoverCommittedAt": now, "restoreAttempt": intent, "schedulerHandoff": handoff, "schedulerHandoffReleased": false, "sourceRuntimeRecovery": saved}, "cutover-firestore", "exclude-old-writer")
	})
}

func (r *disklessRun) resumeState(ctx context.Context, tx *platformstate.Store) error {
	op, f := r.op, r.op.RestoreAttempt
	lease := r.u.ActivationLease
	if lease["status"] != "returning" || lease["returnOperationId"] != r.ID || number(lease["returningAt"]) <= 0 || op.CutoverCommittedAt == nil || number(lease["returningAt"]) > *op.CutoverCommittedAt {
		return errDiskless
	}
	h := op.SchedulerHandoff
	if r.src.DesiredStatus != "paused" || r.src.UpdatedBy != r.ID || r.u.Gateway.GatewayID != r.To || op.CutoverCommittedAt == nil || *op.CutoverCommittedAt <= 0 || h["migrationId"] != r.mig || h["uid"] != r.UID || h["slug"] != r.Slug || h["fromGatewayId"] != r.From || h["toGatewayId"] != r.To || h["stageAfterCutover"] != true || op.SourceRuntimeRecovery["targetSchedulerMigrationId"] != r.mig+"-declarations" {
		return errDiskless
	}
	rows, err := tx.Gateways.ListAssignmentsForUID(ctx, r.UID)
	if err != nil {
		return err
	}
	if len(rows) != 1 || rows[0].GatewayID != r.To || rows[0].Slug != r.Slug || rows[0].State != "serving" || value(rows[0].UpdatedByOperationID) != r.ID || rows[0].Epoch < 1 || rows[0].SharedSurgeForwardRecovery != nil {
		return errDiskless
	}
	r.row = &rows[0]
	if f["uid"] != r.UID || f["slug"] != r.Slug || f["gatewayId"] != r.To || f["fromGatewayId"] != r.From || f["operationId"] != r.ID || f["attemptId"] != fmt.Sprintf("%s-%d", r.ID, r.claim) || number(f["claimStartedAt"]) != r.claim || number(f["dispatchClaimStartedAt"]) != r.claim || number(f["dispatchedAt"]) != *op.CutoverCommittedAt || number(f["assignmentEpoch"]) != int64(r.row.Epoch) || !reflect.DeepEqual(f["targetRelease"], op.Output["targetRelease"]) {
		return errDiskless
	}
	restored := r.phase == "acknowledged" || r.phase == "resumed" || r.phase == "activated" && f["freshRuntimeStores"] == true
	if restored {
		if r.u.Fences.RestoreFence != nil || f["phase"] != "acknowledged" {
			return errDiskless
		}
	} else if f["phase"] != "dispatched" || !sameDispatch(f, r.u.Fences.RestoreFence) {
		return errDiskless
	}
	t := r.transfer
	if t == nil || t.SourceGatewayID != r.From || t.TargetGatewayID != r.To || t.Slug != r.Slug || t.RestoredAt != 0 {
		return errDiskless
	}
	snap := nestedMap(t.NativeExport, "snapshot")
	if snap["operationId"] != r.mig || helm.CanonicalFingerprint(snap) != op.SourceRuntimeRecovery["snapshotHash"] || !sameAgentSet(snap["agentIds"], t.NativeExport["agentIds"]) {
		return errDiskless
	}
	r.fresh = f["freshRuntimeStores"] == true
	expectedPod := r.pod.UID
	if r.rebind {
		expectedPod = textField(op.Output, "targetPodUid")
	}
	if r.fresh {
		preflight := nestedMap(f, "freshPreflight")
		if preflight["targetPodUid"] != expectedPod || preflight["configRevision"] != f["expectedSystemConfigCommit"] || preflight["configRevision"] != nestedMap(f, "sourceConfigCheckpoint")["commit"] {
			return errDiskless
		}
		if r.phase != "dispatched" {
			if err := r.freshStoresForPod(ctx, tx, expectedPod); err != nil {
				return err
			}
		} else if r.rebind {
			if raw, exists := f["freshRuntimeStoreReceipt"]; exists {
				receipt, ok := raw.(map[string]any)
				if !ok || receipt == nil {
					return errRebuildStores
				}
				if _, bound := receipt["anchors"]; bound {
					if err := r.freshStoresForPod(ctx, tx, expectedPod); err != nil {
						return err
					}
				} else if _, ok := receipt["sourceAnchors"].([]any); !ok || receipt["podUid"] != expectedPod || receipt["boundAt"] != nil || !sameAgentSet(receipt["roster"], r.transfer.NativeExport["agentIds"]) || number(receipt["reservedAt"]) < number(f["dispatchedAt"]) {
					return errRebuildStores
				}
			}
		}
	} else if f["freshPreflight"] != nil || f["freshRuntimeStoreReceipt"] != nil || f["expectedSystemConfigCommit"] != nil {
		return errDiskless
	}
	if !r.fresh && r.phase != "dispatched" {
		if err := r.verifyStoreRebind(ctx, tx); err != nil {
			return err
		}
	}
	user := *r.u
	user.WorkspaceCheckpoint = map[string]any{"gatewayId": r.From, "assignmentEpoch": r.row.Epoch - 1, "commits": f["workspaceCommits"]}
	user.ScheduleCheckpoint = map[string]any{"gatewayId": r.From, "assignmentEpoch": r.row.Epoch - 1, "snapshot": snap}
	r.plan, err = adminapi.ReadDisklessPlan(ctx, tx, &user, r.From, r.row.Epoch-1, textField(f, "expectedSystemConfigCommit"))
	if err != nil {
		return err
	}
	if r.plan == nil {
		return errDiskless
	}
	if r.phase != "dispatched" && r.phase != "restored" {
		saved := op.SourceRuntimeRecovery
		check := *r.plan
		check.Declarations = slices.Clone(check.Declarations)
		check.Retained = slices.Clone(check.Retained)
		if helm.CanonicalFingerprint(disklessSchedules(&check, r.mig, textField(saved, "requester"), r.fresh)) != saved["stageHash"] {
			return errDiskless
		}
	}
	return nil
}

// The service rebuilds its configured roster from the current projects. Do
// not release a scheduler checkpoint for a different set of restored agents.
func (r *disklessRun) verifyStoreRebind(ctx context.Context, tx *platformstate.Store) error {
	rows, err := tx.AgentStores.List(ctx, r.UID)
	if err != nil {
		return err
	}
	saved := r.op.SourceRuntimeRecovery
	var roster []any
	coachBound := false
	for _, a := range rows {
		if a.Kind != "agent" || value(a.GatewayID) != r.To || a.AssignmentEpoch == nil || *a.AssignmentEpoch != r.row.Epoch {
			continue
		}
		if a.StoreID == "" || a.Schema == "" {
			return errDiskless
		}
		roster = append(roster, a.AgentID)
		if a.AgentID == "octogee-"+r.Slug+"-coach" {
			coachBound = a.StoreID == saved["coachStoreId"] && a.Schema == saved["coachSchema"]
		}
	}
	if !coachBound || !sameAgentSet(roster, r.transfer.NativeExport["agentIds"]) {
		return errDiskless
	}
	return nil
}

func (r *disklessRun) freshStores(ctx context.Context, tx *platformstate.Store) error {
	return r.freshStoresForPod(ctx, tx, r.pod.UID)
}

func (r *disklessRun) freshStoresForPod(ctx context.Context, tx *platformstate.Store, podUID string) error {
	receipt := nestedMap(r.op.RestoreAttempt, "freshRuntimeStoreReceipt")
	if !sameAgentSet(receipt["roster"], r.transfer.NativeExport["agentIds"]) {
		return errRebuildStores
	}
	return checkFreshStores(ctx, tx, r.op, r.UID, r.Slug, r.To, r.row.Epoch, podUID, nil)
}

func (r *disklessRun) call(ctx context.Context, action string, body map[string]any) (map[string]any, error) {
	if err := r.tx(ctx, nil); err != nil {
		return nil, err
	}
	at := surge.MoveEndpoint{GatewayID: r.To, Slug: r.Slug, MigrationID: r.mig, Pod: r.pod}
	if action == "scheduler" && (body["phase"] == "stage" || body["phase"] == "activate") {
		at.MigrationID += "-declarations"
	}
	out, err := r.d.surge.RebuildRequest(ctx, at, action, body, 330*time.Second)
	if err != nil {
		return nil, err
	}
	if action == "scheduler" {
		if out["operationId"] != at.MigrationID || out["phase"] != body["phase"] || out["drained"] != true || body["phase"] != "stage-requester" && !sameAgentSet(r.plan.Snapshot["agentIds"], out["agentIds"]) {
			return nil, rebuildAck(fmt.Sprintf("scheduler %v reply", body["phase"]))
		}
	} else if out["migrationId"] != at.MigrationID || out["slug"] != r.Slug {
		return nil, rebuildAck(action + " reply belongs to another operation")
	}
	return out, nil
}

func (r *disklessRun) receive(ctx context.Context) error {
	var snapshot map[string]any
	err := r.tx(ctx, func(tx *platformstate.Store) error {
		var err error
		snapshot, err = usersnapshot.Load(ctx, tx, r.UID, r.To)
		if err != nil {
			return err
		}
		if snapshot["uid"] != r.UID || snapshot["slug"] != r.Slug || snapshot["gatewayId"] != r.To || snapshot["status"] != "complete" || snapshot["runtimeMutationFenced"] != true || snapshot["inactive"] == true || textField(snapshot, "contextTemplateKey") == "" {
			return errDiskless
		}
		return nil
	})
	if err != nil {
		return err
	}
	f := r.op.RestoreAttempt
	authority := map[string]any{"migrationId": r.mig}
	for _, k := range []string{"uid", "slug", "operationId", "attemptId", "gatewayId", "fromGatewayId", "phase", "freshRuntimeStores", "expectedSystemConfigCommit", "claimStartedAt", "assignmentEpoch", "dispatchedAt", "dispatchClaimStartedAt"} {
		if v, ok := f[k]; ok {
			authority[k] = v
		}
	}
	snapshot["restoreAuthority"] = authority
	body := map[string]any{"uid": r.UID, "snapshot": snapshot, "workspaceCommits": f["workspaceCommits"]}
	if r.fresh {
		body["freshRuntimeStores"], body["expectedSystemConfigCommit"] = true, f["expectedSystemConfigCommit"]
	}
	out, err := r.call(ctx, "resume-restore", body)
	if err != nil {
		return err
	}
	if out["restored"] != true {
		return rebuildAck("target restore")
	}
	if r.fresh {
		if out["configOmissions"] == nil {
			out["configOmissions"] = []any{}
		}
		actual, ok := adminapi.RebuildOmissions(out["configOmissions"])
		expected, valid := adminapi.RebuildOmissions(nestedMap(f, "freshPreflight")["configOmissions"])
		if !ok || !valid || !reflect.DeepEqual(actual, expected) {
			return rebuildAck("target skipped other settings than approved")
		}
	}
	return r.tx(ctx, func(tx *platformstate.Store) error {
		if r.fresh {
			if err := r.freshStores(ctx, tx); err != nil {
				return err
			}
		} else if err := r.verifyStoreRebind(ctx, tx); err != nil {
			return err
		}
		return r.advance(ctx, tx, "restored", nil, "restore-target")
	})
}

// Native jobs may follow only an identical release and requester. Across
// builds reauthorize declarations from the current owner, and retain all
// unsupported jobs for explicit reauthorization.
func disklessSchedules(p *adminapi.RebuildPlan, mig, requester string, fresh bool) map[string]any {
	native := map[string]bool{}
	jobs, scratch := []any{}, []any{}
	if !fresh {
		for _, item := range p.Snapshot["jobs"].([]any) {
			job := item.(map[string]any)
			src := nestedMap(nestedMap(job, "operatorSource"), "source")
			if src["kind"] != "gateway" || requester != "" && nestedMap(src, "snapshot")["profileId"] == requester {
				jobs = append(jobs, job)
				native[textField(job, "id")] = true
			}
		}
	}
	keepNative := func(row map[string]any) bool { return native[textField(row, "sourceJobId")] }
	p.Declarations = slices.DeleteFunc(p.Declarations, keepNative)
	p.Retained = slices.DeleteFunc(p.Retained, keepNative)
	staged := maps.Clone(native)
	for _, decl := range p.Declarations {
		row := maps.Clone(nestedMap(decl, "job"))
		row["id"], row["enabled"], row["state"], row["createdAtMs"], row["updatedAtMs"] = decl["sourceJobId"], false, map[string]any{}, 0, 0
		jobs = append(jobs, row)
		staged[textField(decl, "sourceJobId")] = true
	}
	for _, item := range p.Snapshot["scratch"].([]any) {
		if staged[textField(item.(map[string]any), "jobId")] {
			scratch = append(scratch, item)
		}
	}
	return map[string]any{"operationId": mig + "-declarations", "version": 1, "agentIds": p.Snapshot["agentIds"], "jobs": jobs, "scratch": scratch}
}

func (r *disklessRun) stage(ctx context.Context) error {
	ack, err := r.call(ctx, "scheduler", map[string]any{"phase": "stage-requester"})
	if err != nil {
		return err
	}
	raw, present := ack["stageRequesterProfileId"]
	ids, ok := ack["agentIds"].([]any)
	requester := textField(ack, "stageRequesterProfileId")
	if !ok || len(ids) != 0 || !present || raw != nil && (strings.TrimSpace(requester) == "" || len(requester) > 512) {
		return rebuildAck("target scheduler requester")
	}
	snap := disklessSchedules(r.plan, r.mig, requester, r.fresh)
	if _, err := r.call(ctx, "scheduler", map[string]any{"phase": "abort", "agentIds": snap["agentIds"]}); err != nil {
		return err
	}
	if _, err := r.call(ctx, "scheduler", map[string]any{"phase": "stage", "agentIds": snap["agentIds"], "snapshot": snap, "retainNonportable": true}); err != nil {
		return err
	}
	return r.tx(ctx, func(tx *platformstate.Store) error {
		if !reflect.DeepEqual(snap, disklessSchedules(r.plan, r.mig, requester, r.fresh)) {
			return errDiskless
		}
		saved := maps.Clone(r.op.SourceRuntimeRecovery)
		saved["requester"], saved["stageHash"] = requester, helm.CanonicalFingerprint(snap)
		return r.advance(ctx, tx, "staged", map[string]any{"sourceRuntimeRecovery": saved}, "stage-durable-scheduler")
	})
}

func (r *disklessRun) acknowledge(ctx context.Context, tx *platformstate.Store, patch map[string]any) error {
	if err := tx.Users.SetFence(ctx, r.UID, "restoreFence", platformstate.Clear, r.u.Fences.RestoreFence); err != nil {
		return err
	}
	f := maps.Clone(r.op.RestoreAttempt)
	f["phase"], f["acknowledgedAt"] = "acknowledged", r.d.now().UnixMilli()
	patch["restoreAttempt"] = f
	return nil
}

func (r *disklessRun) restore(ctx context.Context) error {
	switch r.phase {
	case "dispatched":
		return r.receive(ctx)
	case "restored":
		return r.stage(ctx)
	case "staged":
		ack, err := r.call(ctx, "verify", map[string]any{})
		if err != nil {
			return err
		}
		checks := nestedMap(ack, "checks")
		if ack["ready"] != true || ack["configTransferMode"] != nil || checks["customerDir"] != true || checks["mountMarked"] != true || checks["coachWired"] != true {
			return rebuildAck("target is not ready")
		}
		return r.tx(ctx, func(tx *platformstate.Store) error {
			if r.fresh {
				patch := map[string]any{}
				if err := r.acknowledge(ctx, tx, patch); err != nil {
					return err
				}
				return r.advance(ctx, tx, "acknowledged", patch, "verify-target")
			}
			return r.advance(ctx, tx, "verified", nil, "verify-target")
		})
	case "acknowledged":
		ack, err := r.call(ctx, "resume", map[string]any{"role": "target"})
		if err != nil {
			return err
		}
		if ack["resumed"] != true {
			return rebuildAck("target resume")
		}
		return r.tx(ctx, func(tx *platformstate.Store) error {
			return r.advance(ctx, tx, "resumed", nil, "release-target-ingress")
		})
	case "verified", "resumed":
		if _, err := r.call(ctx, "scheduler", map[string]any{"phase": "activate"}); err != nil {
			return err
		}
		return r.tx(ctx, func(tx *platformstate.Store) error { return r.advance(ctx, tx, "activated", nil, "activate-scheduler") })
	case "activated":
		return r.finish(ctx)
	}
	return errDiskless
}

func (r *disklessRun) finish(ctx context.Context) error {
	saved := r.op.SourceRuntimeRecovery
	plan := r.plan
	if helm.CanonicalFingerprint(disklessSchedules(plan, r.mig, textField(saved, "requester"), r.fresh)) != saved["stageHash"] {
		return errDiskless
	}
	if len(plan.Declarations) > 0 {
		ack, err := r.call(ctx, "schedules", map[string]any{"op": "restore", "records": plan.Declarations, "reconcileDeclarations": true})
		if err != nil {
			return err
		}
		failed, ok := ack["failed"].([]any)
		if !ok || ack["op"] != "restore" || len(failed) != 0 || number(ack["created"])+number(ack["existing"]) != int64(len(plan.Declarations)) {
			return rebuildAck("target schedule restore")
		}
	}
	return r.tx(ctx, func(tx *platformstate.Store) error {
		if helm.CanonicalFingerprint(disklessSchedules(r.plan, r.mig, textField(saved, "requester"), r.fresh)) != saved["stageHash"] || !reflect.DeepEqual(plan.Declarations, r.plan.Declarations) {
			return errDiskless
		}
		at := r.d.now().UnixMilli()
		if plan.Retained == nil {
			plan.Retained = []map[string]any{}
		}
		if err := tx.ScheduleTransfers.Patch(ctx, r.UID, r.mig, map[string]any{"restoreAttemptedTo": r.To, "restoreAttemptedAt": at, "restoredTo": r.To, "restoredAt": at, "restoreFailures": plan.Retained}, r.transfer.Revision); err != nil {
			return err
		}
		patch := map[string]any{"status": "succeeded", "completedAt": at, "schedulerHandoffReleased": true, "schedulerHandoffReleasedAt": at}
		if !r.fresh {
			if err := r.acknowledge(ctx, tx, patch); err != nil {
				return err
			}
		}
		return r.advance(ctx, tx, "complete", patch, "restore-durable-schedule-declarations")
	})
}

package controller

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

var errSharedSelection = errors.New("automatic Shared rebuild writer or policy changed")

type sharedReleaseProof struct {
	Release     int    `json:"release"`
	PayloadHash string `json:"payloadHash"`
	Build       string `json:"openclawSourceSha"`
}

func automaticSharedPolicy(s migration.MoveState) bool {
	op := s.Operation
	if op.Status != "pending" || op.Kind != "migrate-user" || value(op.Origin) != "automatic" || value(op.CreatedBy) != "glm-controller-placement-policy" || op.Input["source"] != "continuous-placement-policy" || op.Input["durableRecovery"] != nil || op.Input["durableRebuild"] != nil || len(op.Progress) != 0 || op.CompletedAt != nil {
		return false
	}
	expected := adminapi.SharedDrainMove(s.Assignment, s.Target.GatewayID, 0).ID
	if op.Input["sharedRebuildRetryOf"] != nil || op.Input["sharedRebuildRetryAuditId"] != nil {
		parent := textField(op.Input, "sharedRebuildRetryOf")
		if parent == "" || textField(op.Input, "sharedRebuildRetryAuditId") == "" {
			return false
		}
		expected = adminapi.SharedRetryID(parent)
	}
	return s.Source.GatewayClass == "shared" && s.Target.GatewayClass == "shared" && s.Assignment.State == "serving" && op.ID == expected && s.User.OpenClaw.ManagedBy != "operator" && (s.User.Fences.Migration == nil || s.QueuedRetry)
}

func operatorSharedMovePolicy(s migration.MoveState) bool {
	op := s.Operation
	if op.Status != "pending" || op.Kind != "migrate-user" || value(op.Origin) != "operator" ||
		value(op.CreatedBy) == "" || op.Input["source"] != nil ||
		op.Input["builderLease"] != nil || op.Input["returnLease"] != nil ||
		op.Input["durableRecovery"] != nil || op.Input["durableRebuild"] != nil ||
		op.Input["sharedRebuildRetryOf"] != nil || op.Input["sharedRebuildRetryAuditId"] != nil ||
		len(op.Progress) != 0 || op.CompletedAt != nil {
		return false
	}
	return s.Source.GatewayClass == "shared" && s.Target.GatewayClass == "shared" &&
		s.Assignment.State == "serving" && s.User.Fences.Migration == nil
}

func sharedRebuildPlanPolicy(s migration.MoveState) bool {
	return automaticSharedPolicy(s) || operatorSharedMovePolicy(s)
}

func sharedWriterProof(ctx context.Context, tx *platformstate.Store, root platformstate.GatewayRoot, pod surge.SurgePod, now int64) (sharedReleaseProof, error) {
	var out sharedReleaseProof
	rt, err := tx.FleetRegistry.Get(ctx, root.GatewayID)
	if err != nil {
		return out, err
	}
	if rt == nil || value(rt.Runtime) != "cluster" || rt.Release != root.DesiredRelease {
		return out, errSharedSelection
	}
	rel, err := tx.Gateways.GetRelease(ctx, root.GatewayID, rt.Release)
	if err != nil {
		return out, err
	}
	return observedSharedWriter(root, rt, rel, pod, now)
}

func observedSharedWriter(root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, rel *platformstate.GatewayRelease, pod surge.SurgePod, now int64) (sharedReleaseProof, error) {
	var out sharedReleaseProof
	if w := root.EphemeralWriter; w != nil && (w["exclusion"] != nil || w["podUid"] != pod.UID || w["podName"] != pod.Name) {
		return out, errSharedSelection
	}
	k := rt.Kubernetes
	at := number(k["observedAt"])
	pods, _ := k["pods"].([]any)
	if !pod.Ready || pod.Name == "" || pod.UID == "" || k["status"] != "ready" || number(k["totalPods"]) != 1 || number(k["readyPods"]) != 1 || len(pods) != 1 || at > now || now-at > int64(3*time.Minute/time.Millisecond) {
		return out, errSharedSelection
	}
	observed, _ := pods[0].(map[string]any)
	if observed["uid"] != pod.UID || observed["name"] != pod.Name {
		return out, errSharedSelection
	}
	if rel == nil || rel.PayloadHash != helm.CanonicalFingerprint(rel.Payload) {
		return out, errSharedSelection
	}
	sha := textField(rel.Payload, "openclawSourceSha")
	images, err := adminapi.RecoveryImages(rel.Payload)
	if err != nil || !healthyBuildRE.MatchString(sha) || rt.OpenClawHealthyBuild != sha || surge.ImmutableImage(textField(images, "gateway")) != surge.ImmutableImage(pod.ObservedGatewayImage) || surge.ImmutableImage(textField(images, "gateway-edge")) != surge.ImmutableImage(pod.ObservedEdgeImage) {
		return out, errSharedSelection
	}
	return sharedReleaseProof{rel.Release, rel.PayloadHash, sha}, nil
}

// Called both before probing the installed runtimes and atomically with
// the ordinary migration claim. The paired pods must match the observations
// used for that probe, including their immutable gateway and edge images.
func verifyRepairedRetry(ctx context.Context, tx *platformstate.Store, s migration.MoveState, src, dst surge.SurgePod, now int64) error {
	if !automaticSharedPolicy(s) || s.QueuedRetry || textField(s.Operation.Input, "sharedSourceRepairId") == "" || src.UID == dst.UID {
		return errSharedSelection
	}
	if err := adminapi.VerifySharedRetry(ctx, tx, s.Operation, now); err != nil {
		return err
	}
	left, err := sharedWriterProof(ctx, tx, s.Source, src, now)
	if err != nil {
		return err
	}
	right, err := sharedWriterProof(ctx, tx, s.Target, dst, now)
	if err != nil {
		return err
	}
	if left.PayloadHash != right.PayloadHash || left.Build != right.Build {
		return errSharedSelection
	}
	return nil
}

func sharedPlanProof(ctx context.Context, tx *platformstate.Store, s migration.MoveState, src, dst surge.SurgePod, now int64) ([2]sharedReleaseProof, error) {
	var pair [2]sharedReleaseProof
	current, err := migration.ReadMove(ctx, tx, s.Operation)
	if err != nil {
		return pair, err
	}
	if !sharedRebuildPlanPolicy(current) || current.Operation.Input["sharedSourceRepairId"] != nil || src.UID == dst.UID || !reflect.DeepEqual(current.Request, s.Request) || current.Assignment.Revision != s.Assignment.Revision || !migration.SameGateway(current.Source, s.Source) || !migration.SameGateway(current.Target, s.Target) {
		return pair, errSharedSelection
	}
	if current.Operation.Input["sharedRebuildRetryOf"] != nil {
		if e := adminapi.VerifySharedRetry(ctx, tx, current.Operation, now); e != nil {
			return pair, e
		}
	}
	ok, err := adminapi.ConfirmedSchedulerRetirement(ctx, tx, current.User)
	if err != nil {
		return pair, err
	}
	if !ok {
		return pair, errSharedSelection
	}
	pair[0], err = sharedWriterProof(ctx, tx, current.Source, src, now)
	if err != nil {
		return pair, err
	}
	pair[1], err = sharedWriterProof(ctx, tx, current.Target, dst, now)
	if err != nil {
		return pair, err
	}
	if pair[0].PayloadHash == pair[1].PayloadHash {
		return pair, errSharedSelection
	}
	return pair, nil
}

func (d *deploymentReconciler) armSharedPlan(ctx context.Context, s migration.MoveState, src, dst surge.SurgePod, recheck func() error) error {
	var pair [2]sharedReleaseProof
	err := d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "automatic-shared-rebuild.select", ReadOnly: true}, func(tx *platformstate.Store) error {
		var e error
		pair, e = sharedPlanProof(ctx, tx, s, src, dst, d.now().UnixMilli())
		return e
	})
	if err != nil {
		return err
	}
	q := s.Request
	request := func(gw string) map[string]any {
		return map[string]any{"uid": q.UID, "slug": q.Slug, "migrationId": q.MigrationID, "gatewayId": gw}
	}
	source := request(q.From)
	source["sharedSource"] = map[string]any{"sourcePodUid": src.UID, "sourceOpenClawSourceSha": pair[0].Build}
	reply, err := d.surge.RebuildPreflight(ctx, src.PodIP, q.From, source)
	if err != nil {
		return err
	}
	if reply["durableExclusionReceipts"] != true || reply["sourcePodUid"] != src.UID || reply["sourceOpenClawSourceSha"] != pair[0].Build {
		return errors.New("Shared source did not confirm durable exclusion support")
	}
	target := request(q.To)
	target["targetOpenClawSourceSha"] = pair[1].Build
	target["sharedEligibility"] = map[string]any{"targetPodUid": dst.UID}
	reply, err = d.surge.RebuildPreflight(ctx, dst.PodIP, q.To, target)
	if err != nil {
		return err
	}
	if reply["eligible"] != true || reply["targetPodUid"] != dst.UID || reply["targetOpenClawSourceSha"] != pair[1].Build {
		return errors.New("Shared target did not confirm fresh runtime eligibility")
	}
	if err = recheck(); err != nil {
		return err
	}
	return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "automatic-shared-rebuild.arm"}, func(tx *platformstate.Store) error {
		now := d.now().UnixMilli()
		current, e := sharedPlanProof(ctx, tx, s, src, dst, now)
		if e != nil {
			return e
		}
		if current != pair {
			return errSharedSelection
		}
		op, a := s.Operation, s.Assignment
		if e = tx.Users.SetFence(ctx, q.UID, "migration", map[string]any{"operationId": op.ID, "startedAt": now, "state": "preparing"}, s.ExpectedPreparation()); e != nil {
			return e
		}
		if e = tx.Gateways.PatchAssignment(ctx, q.From, q.UID, map[string]any{"state": "quiescing", "updatedByOperationId": op.ID, "updatedAt": now}, &platformstate.GatewayAssignmentFence{Revision: a.Revision, Epoch: &a.Epoch, States: []string{"serving"}}); e != nil {
			return e
		}
		input := maps.Clone(op.Input)
		input["durableRebuild"], input["expectedSourceEpoch"] = true, a.Epoch
		input["sourcePodUid"], input["sourcePodName"] = src.UID, src.Name
		input["sourceRelease"], input["targetRelease"] = pair[0], pair[1]
		input["plannedSharedRestore"] = map[string]any{"targetPodUid": dst.UID, "targetPodName": dst.Name}
		patch := map[string]any{"input": input, "status": "running", "startedAt": now, "firstStartedAt": now, "lastProgressAt": now, "output": map[string]any{"sharedRebuildVersion": "1", "phase": "quiescing"}, "steps": []any{map[string]any{"name": rebuildStepName("quiescing", true), "status": "running", "startedAt": now}}}
		if s.QueuedRetry {
			if op.FirstStartedAt != nil {
				delete(patch, "firstStartedAt")
			}
			for _, key := range []string{"schedulerHandoff", "schedulerHandoffReleased", "schedulerHandoffReleasedAt", "error", "nextAttemptAt"} {
				patch[key] = platformstate.Clear
			}
		}
		return tx.Journal.PatchOperation(ctx, op.ID, patch, opFence(op))
	})
}

package controller

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
)

type operationResult struct {
	done    bool
	failure string
	output  map[string]any
}

func failed(msg string) operationResult { return operationResult{done: true, failure: msg} }
func number(v any) int64 {
	switch n := v.(type) {
	case float64:
		if n == float64(int64(n)) {
			return int64(n)
		}
	case int:
		return int64(n)
	case int64:
		return n
	}
	return 0
}
func evaluateRelease(op platformstate.OperationRecord, root *platformstate.GatewayRoot, rel *platformstate.GatewayRelease, rt *platformstate.FleetRegistryRecord, now int64) operationResult {
	id := textField(op.Input, "gatewayId")
	target := int(number(op.Input["targetRelease"]))
	if op.Kind == "add-gateway" {
		target = 1
	}
	if id == "" || target < 1 || root == nil || root.GatewayID != id || root.DesiredStatus == "retired" || root.RetirementClaim != nil || root.DesiredRelease != target {
		return failed("release superseded or gateway no longer active")
	}
	if rel == nil || rel.Release != target || rel.GatewayID != id || rel.PayloadHash != helm.CanonicalFingerprint(rel.Payload) {
		return failed("missing or invalid gateway release")
	}
	image := rel.Payload
	if root.GatewayClass == "isolated" {
		profiles, _ := rel.Payload["profileImages"].(map[string]any)
		image, _ = profiles["isolated"].(map[string]any)
		if image == nil {
			image, _ = profiles["builder"].(map[string]any)
		}
	}
	tag := textField(image, "imageTag")
	repo := textField(image, "imageRepository")
	if tag == "" || repo == "" {
		return failed("gateway image unavailable")
	}
	if requested := textField(op.Input, "imageTag"); requested != "" && requested != tag && requested != textField(rel.Payload, "imageTag") {
		return failed("release does not match requested image tag")
	}
	if requested := textField(op.Input, "imageRepository"); requested != "" && requested != repo && requested != textField(rel.Payload, "imageRepository") {
		return failed("release does not match requested image repository")
	}
	if op.StartedAt != nil && now-*op.StartedAt >= 2700000 {
		return failed(fmt.Sprintf("roll of %s to %s did not converge within 2700000ms", id, tag))
	}
	waiting := operationResult{}
	if root.RuntimeRestartFence != nil || root.LiveRelease == nil || *root.LiveRelease != target || rt == nil || rt.Release != target || rt.GatewayID != id {
		return waiting
	}
	if value(rt.Runtime) == "gce-vm" {
		if !adminapi.GuestInstalled(*root, rt, rel.Payload, now) {
			return waiting
		}
	} else {
		if rt.Helm["imageTag"] != tag || rt.Helm["imageRepository"] != repo {
			return waiting
		}
		if root.DesiredStatus != "paused" {
			at := number(rt.Heartbeat["lastHeartbeatAt"])
			version := textField(rt.Heartbeat, "version")
			ref, _, _ := strings.Cut(tag, "@")
			if rt.Lifecycle != "serving" || rt.Heartbeat["status"] != "ready" || version != tag && version != ref || at <= 0 || at > now || now-at > 180000 {
				return waiting
			}
		}
	}
	return operationResult{done: true, output: map[string]any{"gatewayId": id, "release": target, "imageTag": tag}}
}

func resources(op platformstate.OperationRecord) []string {
	var keys []string
	for _, name := range []string{"gatewayId", "fromGatewayId", "toGatewayId", "sourceGatewayId", "targetGatewayId"} {
		if v := textField(op.Input, name); v != "" {
			keys = append(keys, "g:"+v)
		}
	}
	for _, name := range []string{"sourceGatewayId", "targetGatewayId"} {
		if v := textField(op.UserMigrationV2, name); v != "" {
			keys = append(keys, "g:"+v)
		}
	}
	if op.Kind == "rollout" {
		switch value(op.RolloutLane) {
		case "cluster", "builder-vm":
			keys = append(keys, "lane:"+*op.RolloutLane)
		default:
			keys = append(keys, "lane:cluster", "lane:builder-vm")
		}
	}
	if op.GatewayID != nil {
		keys = append(keys, "g:"+*op.GatewayID)
	}
	for _, name := range []string{"uid", "ownerUid"} {
		if v := textField(op.Input, name); v != "" {
			keys = append(keys, "u:"+v)
		}
	}
	return keys
}
func (d *deploymentReconciler) assignRolloutLanes(ctx context.Context, ops []platformstate.OperationRecord) error {
	var ids []string
	for _, op := range ops {
		if id := textField(op.Input, "gatewayId"); op.Kind == "rollout" && id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	roots, err := d.store.Gateways.GetRoots(ctx, ids)
	if err != nil {
		return err
	}
	runtimes, err := d.store.FleetRegistry.GetMany(ctx, ids)
	if err != nil {
		return err
	}
	for i := range ops {
		ops[i].RolloutLane = nil
		if ops[i].Kind != "rollout" {
			continue
		}
		id := textField(ops[i].Input, "gatewayId")
		root, ok := roots[id]
		runtime, present := runtimes[id]
		if !ok || !present || root.GatewayClass != "shared" && root.GatewayClass != "isolated" {
			continue
		}
		var lane string
		switch {
		case value(runtime.Runtime) == "cluster":
			lane = "cluster"
		case root.GatewayClass == "isolated" && value(runtime.Runtime) == "gce-vm":
			lane = "builder-vm"
		default:
			continue
		}
		ops[i].RolloutLane = &lane
	}
	return nil
}

func (d *deploymentReconciler) runnableOperations(ctx context.Context, ops []platformstate.OperationRecord) ([]platformstate.OperationRecord, error) {
	if err := d.assignRolloutLanes(ctx, ops); err != nil {
		return nil, err
	}
	var targets []string
	for _, op := range ops {
		if untouchedOperatorMove(op) && op.NextAttemptAt == nil && op.Input["fromGatewayId"] != op.Input["toGatewayId"] {
			targets = append(targets, *op.GatewayID)
		}
	}
	roots, err := d.store.Gateways.GetRoots(ctx, targets)
	if err != nil {
		return nil, err
	}
	return selectWithTargets(ops, d.now().UnixMilli(), roots), nil
}

func selectOperations(ops []platformstate.OperationRecord, now int64) []platformstate.OperationRecord {
	return selectWithTargets(ops, now, nil)
}

func selectWithTargets(ops []platformstate.OperationRecord, now int64, targets map[string]platformstate.GatewayRoot) []platformstate.OperationRecord {
	sort.Slice(ops, func(i, j int) bool {
		a, b := ops[i], ops[j]
		if a.Status != b.Status {
			return a.Status == "running"
		}
		if a.Status == "pending" && (a.Kind == "restart-gateway") != (b.Kind == "restart-gateway") {
			return a.Kind == "restart-gateway"
		}
		if a.CreatedAt != b.CreatedAt {
			return a.CreatedAt < b.CreatedAt
		}
		if (a.Kind == "suspend-user") != (b.Kind == "suspend-user") {
			return a.Kind == "suspend-user"
		}
		return a.ID < b.ID
	})
	// Suspension atomically cancels an untouched inbound move after deletion
	// has detached its source. Do not let the older move starve that claim.
	suspensions := make(map[string]platformstate.OperationRecord)
	parkedKeys := map[string]bool{}
	for _, op := range ops {
		if len(targets) > 0 && op.StallPark != nil && op.StallPark["resumedAt"] == nil {
			for _, k := range resources(op) {
				parkedKeys[k] = true
			}
		}
		uid := value(op.InputUID)
		if op.Kind == "suspend-user" && op.Status == "pending" && op.CancellationRequestedAt == nil && op.StallPark == nil &&
			(op.NextAttemptAt == nil || *op.NextAttemptAt <= now) && uid != "" && op.Input["uid"] == uid && textField(op.Input, "deletionId") != "" && len(resources(op)) == 1 {
			suspensions[uid] = op
		}
	}
	busy := map[string]bool{}
	var selected []platformstate.OperationRecord
	for _, op := range ops {
		keys := resources(op)
		blocked := false
		for _, k := range keys {
			blocked = blocked || busy[k]
		}
		parked := op.StallPark != nil && op.StallPark["resumedAt"] == nil
		if op.Status == "running" || parked {
			for _, k := range keys {
				busy[k] = true
			}
		}
		if parked || blocked || op.CancellationRequestedAt != nil || op.Status != "running" && op.Status != "pending" {
			continue
		}
		if op.NextAttemptAt != nil && *op.NextAttemptAt > now {
			if !legacyReadinessDue(op, now) {
				continue
			}
			op.NextAttemptAt = &now
		}
		switch op.Kind {
		case "suspend-user", "erase-user":
			if textField(op.Input, "uid") == "" || textField(op.Input, "deletionId") == "" {
				continue
			}
		case "restart-gateway":
			if op.Input["sourceRecovery"] != nil && op.Input["restoreRecovery"] != nil {
				continue
			}
		case "add-gateway", "rollout", "retire-gateway":
		case "prewarm-gateway":
			if op.Input["mode"] != "guest-release" || op.Input["sourceSha"] == nil && textField(op.Input, "operatorMove") == "" || op.Status == "running" && op.Output["retainedVersion"] != retainedPrewarmVersion {
				continue
			}
		case "migrate-user":
			if suspension, ok := suspensions[value(op.InputUID)]; ok && suspension.CreatedAt >= op.CreatedAt && untouchedOperatorMove(op) {
				// Reserve the same resources until the transaction commits.
				op = suspension
				break
			}
			// Fleet cannot claim an untouched operator move until the first
			// release goes live. Reserve the owner and destination, but let
			// another move use Shared. Never dispatch a skipped move later
			// in this tick, even if the VM finishes booting in the meantime.
			if root, ok := targets[value(op.GatewayID)]; ok && op.NextAttemptAt == nil && root.DesiredStatus == "running" && root.GatewayID != op.Input["fromGatewayId"] && originalMoveTarget(&root, op) {
				source := "g:" + textField(op.Input, "fromGatewayId")
				for _, key := range keys {
					if key != source || parkedKeys[key] {
						busy[key] = true
					}
				}
				continue
			}
			if op.Input["durableRecovery"] == true {
				if op.Status == "running" && op.Output["disklessReturnVersion"] != "1" {
					continue
				}
				break
			}
			// Older controllers retain their own forward-recovery state after cutover.
			if op.SchedulerHandoff["forwardRecovery"] != nil && op.Output["sharedMoveVersion"] != "1" {
				continue
			}
			if op.Input["durableRebuild"] == true {
				if op.SourceRuntimeRecovery["parkedRollback"] != nil || op.Status == "running" && op.Output["sharedRebuildVersion"] == "1" && op.Input["plannedSharedRestore"] != nil {
					break
				}
				if (op.Input["sourceInstanceId"] == nil) == (textField(op.Input, "sourcePodUid") == "") || op.Status == "running" && op.Output["rebuildVersion"] != "1" {
					continue
				}
				break
			}
			sharedSource := strings.HasPrefix(textField(op.Input, "fromGatewayId"), "shared-")
			sharedTarget := strings.HasPrefix(textField(op.Input, "toGatewayId"), "shared-")
			activation := value(op.Origin) == "operator" && op.Input["source"] == nil || op.Input["source"] == "builder-activation-lease" || op.Input["source"] == "operator-isolated-gateway"
			if (!sharedSource || !sharedTarget) && !activation || op.Status == "running" && op.Output["sharedMoveVersion"] != "1" {
				continue
			}
		case "gateway-vm":
			switch op.Input["action"] {
			case "start", "stop", "replace", "archive", "release-home-backup":
			default:
				continue
			}
		default:
			continue
		}
		if op.Kind != "suspend-user" && op.Kind != "erase-user" && op.Kind != "migrate-user" && textField(op.Input, "gatewayId") == "" && !(op.Kind == "gateway-vm" && value(op.GatewayID) != "" && textField(op.Input, "ownerUid") != "") {
			continue
		}
		for _, k := range keys {
			busy[k] = true
		}
		selected = append(selected, op)
	}
	return selected
}

const livenessIntervalMs = int64(60_000)

func livenessDue(op platformstate.OperationRecord, now int64) bool {
	if !loops.StallBoundApplies(op) {
		return false
	}
	last := int64(0)
	for _, at := range []*int64{op.StartedAt, op.LastProgressAt} {
		if at != nil {
			last = max(last, *at)
		}
	}
	return now-last >= livenessIntervalMs
}

func opFence(op platformstate.OperationRecord) *platformstate.OperationFence {
	return &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{op.Status}, HasStartedAt: true, StartedAt: op.StartedAt}
}

var errGatewayMutationBusy = errors.New("gateway convergence in progress")

func (d *deploymentReconciler) operationTick(ctx context.Context) error {
	d.operationsMu.Lock()
	defer d.operationsMu.Unlock()
	ops, err := d.store.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
	if err != nil {
		return err
	}
	selected, err := d.runnableOperations(ctx, ops)
	if err != nil {
		return err
	}
	var errs []error
	for _, op := range selected {
		if err := ctx.Err(); err != nil {
			return err
		}
		started := d.now().UnixMilli()
		if err := d.advanceOperation(ctx, op); err != nil {
			if errors.Is(err, errGatewayMutationBusy) {
				// Contention is neither progress nor a failed attempt.
				continue
			}
			if op.Input["durableRebuild"] == true && op.SourceRuntimeRecovery["parkedRollback"] == nil {
				if op.Output["sharedRebuildVersion"] == "1" && op.Output["phase"] != "holding" && !errors.Is(err, errRebuildDrain) {
					if rollbackErr := d.compensateAutomatic(ctx, op); rollbackErr != nil {
						err = errors.Join(err, rollbackErr)
					}
				} else if stallErr := d.trackRebuildStall(ctx, op, err); stallErr != nil {
					err = errors.Join(err, stallErr)
				}
			} else if retrying, retryErr := d.recordFailure(ctx, op, started, err); retryErr != nil {
				err = errors.Join(err, retryErr)
			} else if retrying {
				err = loops.Retrying(err)
			}
			errs = append(errs, fmt.Errorf("operation %s: %w", op.ID, err))
		} else if endsStreak, alive := op.NextAttemptAt != nil && repeatedFailures(op).streak > 0, livenessDue(op, d.now().UnixMilli()); endsStreak || alive {
			// A successful poll can still be waiting for external convergence.
			// End the failure streak only if no new step or wait was committed.
			patch := map[string]any{"lastProgressAt": d.now().UnixMilli()}
			if endsStreak {
				patch["nextAttemptAt"] = platformstate.Clear
			}
			err := d.store.Journal.PatchOperation(ctx, op.ID, patch, opFence(op))
			var stale *platformstate.FenceMismatchError
			if err != nil && !errors.As(err, &stale) {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}
func (d *deploymentReconciler) advanceOperation(ctx context.Context, op platformstate.OperationRecord) error {
	if op.Kind == "suspend-user" || op.Kind == "erase-user" {
		return d.userErasure(ctx, op)
	}
	if op.Kind == "prewarm-gateway" {
		return d.prewarmGuest(ctx, op)
	}
	if op.Kind == "migrate-user" {
		if op.Input["durableRecovery"] == true {
			return d.disklessReturn(ctx, op)
		}
		if op.Input["durableRebuild"] == true {
			if op.SourceRuntimeRecovery["parkedRollback"] != nil {
				return d.rollbackRebuild(ctx, op)
			}
			if op.Status == "pending" && op.StallPark != nil {
				return d.resumeRebuild(ctx, op)
			}
			return d.durableRebuild(ctx, op)
		}
		if warmID := textField(op.Input, "awaitGuestRelease"); warmID != "" && op.Status == "pending" {
			warm, err := d.store.Journal.GetOperation(ctx, warmID)
			if err != nil {
				return err
			}
			if warm == nil || warm.Kind != "prewarm-gateway" || warm.Input["operatorMove"] != op.ID || warm.Input["gatewayId"] != op.Input["toGatewayId"] || warm.Input["uid"] != op.Input["uid"] {
				return errors.New("invalid retained activation")
			}
			if warm.Status == "pending" || warm.Status == "running" {
				return nil
			}
			if warm.Status != "succeeded" || warm.Output["prewarmState"] != "activation-ready" {
				return d.store.Journal.PatchOperation(ctx, op.ID, map[string]any{"status": "failed", "completedAt": d.now().UnixMilli(), "error": "retained guest activation failed"}, opFence(op))
			}
		}
		if op.Status == "pending" && (op.Input["source"] == "operator-isolated-gateway" || op.Input["source"] == "builder-activation-lease") {
			root, err := d.store.Gateways.GetRoot(ctx, textField(op.Input, "toGatewayId"))
			if err != nil {
				return err
			}
			if root != nil && root.DesiredStatus == "paused" && originalMoveTarget(root, op) {
				return nil
			}
			if root != nil && root.GatewayClass == "isolated" && root.DesiredStatus == "running" && root.RetirementClaim == nil && (root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease) {
				return nil
			}
		}
		return d.sharedMove(ctx, op)
	}
	id := textField(op.Input, "gatewayId")
	if op.Kind == "gateway-vm" && id == "" && textField(op.Input, "ownerUid") != "" {
		id = value(op.GatewayID)
	}
	if op.GatewayID != nil && *op.GatewayID != id {
		return errGatewayConflict
	}
	if op.Kind == "retire-gateway" {
		// Leave the operation unclaimed while convergence is writing.
		releaseMutation := d.tryGatewayMutation(id)
		if releaseMutation == nil {
			return errGatewayMutationBusy
		}
		defer releaseMutation()
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if op.Status == "pending" {
		now := d.now().UnixMilli()
		fields := map[string]any{"status": "running", "startedAt": now, "lastProgressAt": now, "nextAttemptAt": platformstate.Clear, "waitingOn": platformstate.Clear}
		if op.FirstStartedAt == nil {
			fields["firstStartedAt"] = now
		}
		if err := d.store.Journal.PatchOperation(ctx, op.ID, fields, opFence(op)); err != nil {
			return err
		}
		claimed, err := d.store.Journal.GetOperation(ctx, op.ID)
		if err != nil {
			return err
		}
		if claimed == nil || claimed.Status != "running" || claimed.StartedAt == nil || *claimed.StartedAt != now || claimed.CancellationRequestedAt != nil {
			return errors.New("operation claim lost")
		}
		op = *claimed
	}
	if op.StartedAt == nil {
		return errors.New("running operation has no start time")
	}
	if op.Kind == "restart-gateway" && op.Input["restoreRecovery"] != nil && op.Input["sourceRecovery"] != nil {
		return errors.New("conflicting restart protocols")
	}
	if op.Kind == "restart-gateway" && op.Input["restoreRecovery"] != nil {
		return d.recoverSharedRestore(ctx, op)
	}
	if op.Kind == "restart-gateway" && op.Input["sourceRecovery"] != nil {
		return d.recoverSharedSource(ctx, op)
	}
	if op.Kind == "restart-gateway" {
		return d.restartProcess(ctx, op)
	}
	if op.Kind == "retire-gateway" {
		return d.retireGateway(ctx, op)
	}
	step := "release-roll"
	if op.Kind == "add-gateway" {
		step = "gateway-heartbeat"
	}
	var vmResult operationResult
	if op.Kind == "gateway-vm" {
		step = "vm-" + textField(op.Input, "action")
		switch op.Input["action"] {
		case "release-home-backup":
			vmResult = d.releaseBackup(ctx, op)
		case "replace", "archive":
			vmResult = d.changeComputer(ctx, op)
			// Computer success is recorded atomically with the owner and runtime changes.
			if vmResult.done && vmResult.failure == "" {
				return nil
			}
		default:
			vmResult = d.handleVMOperation(ctx, op)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "controller.operation-progress"}, func(tx *platformstate.Store) error {
		current, err := tx.Journal.GetOperation(ctx, op.ID)
		if err != nil {
			return err
		}
		if current == nil || current.Revision != op.Revision || current.Status != "running" || current.CancellationRequestedAt != nil {
			return errors.New("operation claim changed")
		}
		now := d.now().UnixMilli()
		result := vmResult
		if op.Kind != "gateway-vm" {
			root, err := tx.Gateways.GetRoot(ctx, id)
			if err != nil {
				return err
			}
			var rel *platformstate.GatewayRelease
			if root != nil {
				rel, err = tx.Gateways.GetRelease(ctx, id, root.DesiredRelease)
				if err != nil {
					return err
				}
			}
			rt, err := tx.FleetRegistry.Get(ctx, id)
			if err != nil {
				return err
			}
			result = evaluateRelease(op, root, rel, rt, now)
			if op.Kind == "rollout" && root != nil && root.LatestRelease > root.DesiredRelease {
				staged, err := adminapi.StagedSharedRecovery(ctx, tx, root)
				if err != nil {
					return err
				}
				if staged != nil {
					switch {
					case staged.ID == op.ID && staged.Revision == current.Revision:
						return tx.Gateways.PatchRoot(ctx, id, map[string]any{"desiredRelease": root.LatestRelease, "updatedAt": now, "updatedBy": op.ID}, &platformstate.GatewayRootFence{Revision: root.Revision})
					case number(op.Input["targetRelease"]) == int64(root.DesiredRelease):
						result = failed("release superseded by " + staged.ID)
					}
				}
			}
		}
		if !result.done {
			if value(op.WaitingOn) == "gateway-convergence" {
				return nil
			}
			return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"waitingOn": "gateway-convergence"}, opFence(op))
		}
		s := map[string]any{"name": step, "status": "done", "startedAt": *op.StartedAt, "completedAt": now}
		change := map[string]any{"status": "succeeded", "completedAt": now, "lastProgressAt": now, "waitingOn": platformstate.Clear, "steps": append(op.Steps, s)}
		if result.failure != "" {
			s["status"] = "failed"
			s["error"] = result.failure
			change["status"] = "failed"
			change["error"] = result.failure
		} else {
			change["output"] = result.output
		}
		return tx.Journal.PatchOperation(ctx, op.ID, change, opFence(op))
	})
}

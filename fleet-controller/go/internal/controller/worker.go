package controller

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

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

const (
	maxConcurrentOperations      = 8
	maxConcurrentMovesPerGateway = 4
)

func isSharedPairMove(op platformstate.OperationRecord) bool {
	if op.Kind != "migrate-user" || op.UserMigrationV2 != nil {
		return false
	}
	from := textField(op.Input, "fromGatewayId")
	to := textField(op.Input, "toGatewayId")
	return strings.HasPrefix(from, "shared-") && strings.HasPrefix(to, "shared-")
}

func isParked(op platformstate.OperationRecord) bool {
	return op.StallPark != nil && op.StallPark["resumedAt"] == nil
}

func hasClaimStallPark(op platformstate.OperationRecord) bool {
	if op.StallPark == nil || op.StartedAt == nil || *op.StartedAt <= 0 {
		return false
	}
	claimAt := number(op.StallPark["claimStartedAt"])
	parkedAt := number(op.StallPark["parkedAt"])
	if claimAt != *op.StartedAt || parkedAt < claimAt {
		return false
	}
	if op.StallPark["resumedAt"] == nil {
		return true
	}
	return number(op.StallPark["resumedAt"]) >= parkedAt
}

func parkedIsolatedTargetMove(op platformstate.OperationRecord) string {
	if !hasClaimStallPark(op) || op.Kind != "migrate-user" || op.Status != "running" ||
		op.CancellationRequestedAt != nil || op.SupersededBy != nil || op.CutoverCommittedAt != nil {
		return ""
	}
	from, to := textField(op.Input, "fromGatewayId"), textField(op.Input, "toGatewayId")
	if from == "" || to == "" || from == to || strings.HasPrefix(to, "shared-") || (op.GatewayID != nil && *op.GatewayID != to) {
		return ""
	}
	return "g:" + to
}

// A stall-parked migrate-user that was never claimed holds no transfer,
// scheduler handoff, runtime recovery, or gateway/user fences on Shared.
// Keep its owner and any isolated gateway reserved, and block retiring its
// Shared gateway, without head-of-line blocking other customers on Shared.
func parkedUnstartedSharedMove(op platformstate.OperationRecord) bool {
	if !isParked(op) || op.Kind != "migrate-user" || op.Status != "pending" {
		return false
	}
	if op.StartedAt != nil || op.FirstStartedAt != nil || op.LastResumedAt != nil ||
		op.CompletedAt != nil || op.RolledBack != nil ||
		(op.ResumeCount != nil && *op.ResumeCount != 0) ||
		len(op.Steps) > 0 || len(op.Output) > 0 || len(op.Progress) > 0 ||
		op.UserMigrationV2 != nil || op.SourceTransferExecution != nil ||
		op.SchedulerHandoff != nil || op.SchedulerHandoffReleased != nil ||
		op.SchedulerHandoffReleasedAt != nil || op.SchedulerHandoffLost != nil ||
		op.CutoverCommittedAt != nil || op.RestoreAttempt != nil ||
		op.RestoreRuntimeRecovery != nil || op.SourceRuntimeRecovery != nil ||
		op.SourceRecoverySupersededBy != nil || op.SourceRecoveryRequestedAt != nil ||
		op.SourceRecoveryRequestedBy != nil || len(op.NativeReturnSourceRecoveryReceipts) > 0 ||
		op.ForceDrainRequest != nil || op.StallPark["claimStartedAt"] != nil ||
		op.Input["durableRebuild"] != nil || op.Input["durableRecovery"] != nil ||
		op.Input["gatewayId"] != nil || op.Input["sourceGatewayId"] != nil || op.Input["targetGatewayId"] != nil {
		return false
	}
	uid := textField(op.Input, "uid")
	from, to := textField(op.Input, "fromGatewayId"), textField(op.Input, "toGatewayId")
	return uid != "" && (op.InputUID == nil || *op.InputUID == uid) &&
		from != "" && to != "" && from != to &&
		(op.GatewayID == nil || *op.GatewayID == to)
}

// A never-claimed activation has no migration fence. Only the automatic
// lease operation may yield its isolated reservation to a target rollout.
// The VM reconciler separately verifies the live lease and roster.
func unclaimedActivationTarget(op platformstate.OperationRecord) string {
	to := value(op.GatewayID)
	if !parkedUnstartedSharedMove(op) || op.CancellationRequestedAt != nil || op.SupersededBy != nil ||
		number(op.StallPark["parkedAt"]) <= 0 || textField(op.StallPark, "auditId") == "" ||
		value(op.Origin) != "automatic" || value(op.CreatedBy) != "glm-controller-placement-policy" ||
		op.Input["source"] != "builder-activation-lease" || value(op.InputUID) == "" ||
		!strings.HasPrefix(textField(op.Input, "fromGatewayId"), "shared-") ||
		to == "" || strings.HasPrefix(to, "shared-") || !strings.HasPrefix(op.ID, "builder-activate-"+to+"-g") {
		return ""
	}
	return "g:" + to
}

func resources(op platformstate.OperationRecord) []string {
	var keys []string
	seen := map[string]bool{}
	add := func(k string) {
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	for _, name := range []string{"gatewayId", "fromGatewayId", "toGatewayId", "sourceGatewayId", "targetGatewayId"} {
		if v := textField(op.Input, name); v != "" {
			add("g:" + v)
		}
	}
	for _, name := range []string{"sourceGatewayId", "targetGatewayId"} {
		if v := textField(op.UserMigrationV2, name); v != "" {
			add("g:" + v)
		}
	}
	if op.Kind == "rollout" {
		switch value(op.RolloutLane) {
		case "cluster", "builder-vm":
			add("lane:" + *op.RolloutLane)
		default:
			add("lane:cluster")
			add("lane:builder-vm")
		}
	}
	if op.GatewayID != nil {
		add("g:" + *op.GatewayID)
	}
	for _, name := range []string{"uid", "ownerUid"} {
		if v := textField(op.Input, name); v != "" {
			add("u:" + v)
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
		if a.Status == "pending" && isParked(a) != isParked(b) {
			return isParked(a)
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
	for _, op := range ops {
		uid := value(op.InputUID)
		if op.Kind == "suspend-user" && op.Status == "pending" && op.CancellationRequestedAt == nil && op.StallPark == nil &&
			(op.NextAttemptAt == nil || *op.NextAttemptAt <= now) && uid != "" && op.Input["uid"] == uid && textField(op.Input, "deletionId") != "" && len(resources(op)) == 1 {
			suspensions[uid] = op
		}
	}
	activeIsolatedRollouts := make(map[string]bool)
	for _, op := range ops {
		gw := textField(op.Input, "gatewayId")
		if op.Kind == "rollout" && (op.Status == "pending" || op.Status == "running") &&
			op.CancellationRequestedAt == nil && gw != "" && !strings.HasPrefix(gw, "shared-") &&
			(op.GatewayID == nil || *op.GatewayID == gw) {
			activeIsolatedRollouts["g:"+gw] = true
		}
	}
	exclusiveBusy := map[string]bool{}
	exclusiveHolders := map[string]int{}
	parkedTargetHolders := map[string]int{}
	parkedShared := map[string]bool{}
	sharedMoveCount := map[string]int{}
	markExclusive := func(k string) {
		exclusiveBusy[k] = true
		exclusiveHolders[k]++
	}
	isBlocked := func(op platformstate.OperationRecord, keys []string) bool {
		sharedMove := isSharedPairMove(op)
		for _, k := range keys {
			if exclusiveBusy[k] {
				if op.Kind == "rollout" && !strings.HasPrefix(k, "g:shared-") &&
					k == "g:"+textField(op.Input, "gatewayId") && (op.GatewayID == nil || "g:"+*op.GatewayID == k) &&
					exclusiveHolders[k] == 1 && parkedTargetHolders[k] == 1 {
					// Permit a target-only rollout when the sole holder of the isolated
					// gateway is a stall-parked inbound migration.
				} else {
					return true
				}
			}
			if op.Kind == "retire-gateway" && parkedShared[k] {
				return true
			}
			if sharedMove && strings.HasPrefix(k, "g:shared-") {
				if sharedMoveCount[k] >= maxConcurrentMovesPerGateway {
					return true
				}
			} else if sharedMoveCount[k] > 0 {
				return true
			}
		}
		return false
	}
	reserve := func(op platformstate.OperationRecord, keys []string, exclusive bool) {
		if exclusive && parkedUnstartedSharedMove(op) {
			target := unclaimedActivationTarget(op)
			for _, k := range keys {
				if strings.HasPrefix(k, "g:shared-") {
					parkedShared[k] = true
				} else {
					markExclusive(k)
					if k == target {
						parkedTargetHolders[k]++
					}
				}
			}
			return
		}
		parkedTarget := ""
		if exclusive {
			parkedTarget = parkedIsolatedTargetMove(op)
		}
		sharedMove := !exclusive && isSharedPairMove(op)
		for _, k := range keys {
			if sharedMove && strings.HasPrefix(k, "g:shared-") {
				sharedMoveCount[k]++
			} else {
				markExclusive(k)
				if parkedTarget != "" && k == parkedTarget {
					parkedTargetHolders[k]++
				}
			}
		}
	}
	var selected []platformstate.OperationRecord
	for _, op := range ops {
		keys := resources(op)
		blocked := isBlocked(op, keys)
		parked := isParked(op)
		stalledTarget := parkedIsolatedTargetMove(op)
		yieldToRollout := !parked && stalledTarget != "" && activeIsolatedRollouts[stalledTarget]
		reserved := false
		if op.Status == "running" || parked {
			reserve(op, keys, parked || yieldToRollout)
			reserved = true
		}
		if parked || yieldToRollout || blocked || op.CancellationRequestedAt != nil || op.Status != "running" && op.Status != "pending" {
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
					if key != source {
						markExclusive(key)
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
		if !reserved {
			reserve(op, keys, false)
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

func (d *deploymentReconciler) claimInFlight(ops []platformstate.OperationRecord) []platformstate.OperationRecord {
	d.operationsMu.Lock()
	defer d.operationsMu.Unlock()
	if d.inFlightOps == nil {
		d.inFlightOps = map[string]struct{}{}
	}
	batch := make([]platformstate.OperationRecord, 0, len(ops))
	for _, op := range ops {
		if _, busy := d.inFlightOps[op.ID]; busy {
			continue
		}
		d.inFlightOps[op.ID] = struct{}{}
		batch = append(batch, op)
	}
	return batch
}

func (d *deploymentReconciler) releaseInFlight(id string) {
	d.operationsMu.Lock()
	delete(d.inFlightOps, id)
	d.operationsMu.Unlock()
}

func (d *deploymentReconciler) isOperationInFlight(id string) bool {
	d.operationsMu.Lock()
	_, busy := d.inFlightOps[id]
	d.operationsMu.Unlock()
	return busy
}

func executeOperations(
	ctx context.Context,
	batch []platformstate.OperationRecord,
	limit int,
	fn func(context.Context, platformstate.OperationRecord) error,
) error {
	if len(batch) == 0 {
		return nil
	}
	if limit <= 0 {
		limit = 1
	}
	if len(batch) == 1 {
		if err := ctx.Err(); err != nil {
			return err
		}
		return fn(ctx, batch[0])
	}
	workers := min(limit, len(batch))
	jobs := make(chan platformstate.OperationRecord, len(batch))
	for _, op := range batch {
		jobs <- op
	}
	close(jobs)
	var (
		wg     sync.WaitGroup
		errsMu sync.Mutex
		errs   []error
	)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for op := range jobs {
				if err := ctx.Err(); err != nil {
					errsMu.Lock()
					errs = append(errs, err)
					errsMu.Unlock()
					return
				}
				if err := fn(ctx, op); err != nil {
					errsMu.Lock()
					errs = append(errs, err)
					errsMu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (d *deploymentReconciler) runOperation(ctx context.Context, op platformstate.OperationRecord) error {
	started := d.now().UnixMilli()
	wasTerminal := isTerminalOperationStatus(op.Status)
	err := d.advanceOperation(ctx, op)
	// A cross-runtime Shared move commits its claim with the source already
	// quiescing. Keep its worker slot instead of waiting for the slowest peer
	// to finish this batch. Use the committed record for rebuild recovery too.
	if err == nil && op.Status == "pending" && isSharedPairMove(op) && op.Input["durableRebuild"] == nil {
		claimed, readErr := d.store.Journal.GetOperation(ctx, op.ID)
		if readErr != nil {
			return fmt.Errorf("reload Shared move %s: %w", op.ID, readErr)
		}
		if claimed != nil && claimed.Status == "running" && claimed.Input["durableRebuild"] == true &&
			claimed.Output["sharedRebuildVersion"] == "1" && claimed.Output["phase"] == "quiescing" &&
			claimed.CancellationRequestedAt == nil && !isParked(*claimed) && claimed.SupersededBy == nil {
			op = *claimed
			err = d.durableRebuild(ctx, op)
		}
	}
	if err != nil {
		if errors.Is(err, errGatewayMutationBusy) {
			d.observeMigrationAttempt(ctx, op, wasTerminal, "busy")
			return nil
		}
		if op.Input["durableRebuild"] == true && op.SourceRuntimeRecovery["parkedRollback"] == nil {
			target := op
			if latest, getErr := d.store.Journal.GetOperation(ctx, op.ID); getErr == nil && latest != nil && latest.Status == "running" && latest.StartedAt != nil && (op.StartedAt == nil || *latest.StartedAt == *op.StartedAt) {
				target = *latest
			}
			if target.Status == "running" && !(errors.Is(err, context.Canceled) && ctx.Err() != nil) {
				if target.Output["sharedRebuildVersion"] == "1" && target.Output["phase"] == "saved" && isTransientPreflightError(err) {
					retried, retryErr := d.retryAutomaticPreflight(ctx, target, err)
					if retryErr != nil {
						err = errors.Join(err, retryErr)
					} else if retried {
						err = loops.Retrying(err)
						d.observeMigrationAttempt(ctx, op, wasTerminal, "error")
						return fmt.Errorf("operation %s: %w", op.ID, err)
					}
				}
				compensated := false
				if target.Output["sharedRebuildVersion"] == "1" && target.Output["phase"] != "holding" && !errors.Is(err, errRebuildDrain) && d.canCompensateAutomatic(target) {
					if rollbackErr := d.compensateAutomatic(ctx, target); rollbackErr != nil {
						err = errors.Join(err, rollbackErr)
					} else {
						compensated = true
					}
				}
				if !compensated {
					if stallErr := d.trackRebuildStall(ctx, target, err); stallErr != nil {
						err = errors.Join(err, stallErr)
					}
				}
			}
		} else if retrying, retryErr := d.recordFailure(ctx, op, started, err); retryErr != nil {
			err = errors.Join(err, retryErr)
		} else if retrying {
			err = loops.Retrying(err)
		}
		d.observeMigrationAttempt(ctx, op, wasTerminal, "error")
		return fmt.Errorf("operation %s: %w", op.ID, err)
	}
	d.observeMigrationAttempt(ctx, op, wasTerminal, "ok")
	if endsStreak, alive := op.NextAttemptAt != nil && repeatedFailures(op).streak > 0, livenessDue(op, d.now().UnixMilli()); endsStreak || alive {
		patch := map[string]any{"lastProgressAt": d.now().UnixMilli()}
		if endsStreak {
			patch["nextAttemptAt"] = platformstate.Clear
		}
		err := d.store.Journal.PatchOperation(ctx, op.ID, patch, opFence(op))
		var stale *platformstate.FenceMismatchError
		if err != nil && !errors.As(err, &stale) {
			return err
		}
	}
	return nil
}

func (d *deploymentReconciler) operationTick(ctx context.Context) error {
	return d.dispatchOperations(ctx, d.runOperation)
}

func (d *deploymentReconciler) dispatchOperations(ctx context.Context, run func(context.Context, platformstate.OperationRecord) error) error {
	ops, err := d.store.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
	if err != nil {
		return err
	}
	selected, err := d.runnableOperations(ctx, ops)
	if err != nil {
		return err
	}
	batch := d.claimInFlight(selected)
	// Bound a tick to its original backlog. Never repeat an operation or
	// let a steady stream of arrivals starve other journal work.
	waiting := make(map[string]string)
	for _, op := range ops {
		if op.Status == "pending" && refillableDrain(op) {
			waiting[op.ID] = op.Revision
		}
	}
	for _, op := range selected {
		delete(waiting, op.ID)
	}
	defer func() {
		for _, op := range batch {
			d.releaseInFlight(op.ID)
		}
	}()
	// Serialize selectors, but never make a returning peer wait for a
	// database read. A completion invalidates any outstanding selection.
	var selectMu, admissionMu sync.Mutex
	var completed uint64
	next := func(done platformstate.OperationRecord) (*platformstate.OperationRecord, error) {
		selectMu.Lock()
		defer selectMu.Unlock()
		if len(waiting) == 0 || len(batch) > maxConcurrentOperations || ctx.Err() != nil {
			return nil, nil
		}
		// A nil run error can also mean busy or deferred. Only a committed
		// success can transfer its slot, and only to the same ordered pair.
		current, err := d.store.Journal.GetOperation(ctx, done.ID)
		if err != nil || current == nil || current.Status != "succeeded" {
			return nil, err
		}
		for ctx.Err() == nil {
			admissionMu.Lock()
			version := completed
			admissionMu.Unlock()
			fresh, err := d.store.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
			if err != nil {
				return nil, err
			}
			// A peer may have returned with a user still paused, even after
			// cutover. Let the journal retry it before extending this pass.
			for _, peer := range fresh {
				if peer.Kind == "migrate-user" && peer.Status == "running" && !isParked(peer) && !d.isOperationInFlight(peer.ID) {
					return nil, nil
				}
			}
			eligible, err := d.runnableOperations(ctx, fresh)
			if err != nil {
				return nil, err
			}
			admissionMu.Lock()
			if version != completed {
				admissionMu.Unlock()
				continue
			}
			defer admissionMu.Unlock()
			for _, candidate := range eligible {
				// Leave higher-priority work to the next full journal pass.
				if !refillableDrain(candidate) && !d.isOperationInFlight(candidate.ID) {
					return nil, nil
				}
				rev, ok := waiting[candidate.ID]
				if !ok || rev != candidate.Revision ||
					textField(candidate.Input, "fromGatewayId") != textField(done.Input, "fromGatewayId") ||
					textField(candidate.Input, "toGatewayId") != textField(done.Input, "toGatewayId") {
					continue
				}
				delete(waiting, candidate.ID)
				if len(d.claimInFlight([]platformstate.OperationRecord{candidate})) == 1 {
					return &candidate, nil
				}
			}
			return nil, nil
		}
		return nil, ctx.Err()
	}
	return executeOperations(ctx, batch, maxConcurrentOperations, func(ctx context.Context, op platformstate.OperationRecord) error {
		for {
			err := run(ctx, op)
			admissionMu.Lock()
			completed++
			d.releaseInFlight(op.ID)
			admissionMu.Unlock()
			if err != nil || !refillableDrain(op) {
				return err
			}
			replacement, err := next(op)
			if err != nil || replacement == nil {
				return err
			}
			op = *replacement
		}
	})
}

func refillableDrain(op platformstate.OperationRecord) bool {
	return isSharedPairMove(op) && value(op.Origin) == "automatic" &&
		value(op.CreatedBy) == "glm-controller-placement-policy" &&
		op.Input["source"] == "continuous-placement-policy" && op.Input["durableRecovery"] == nil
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
		if (op.Status == "pending" || hasClaimStallPark(op)) && (op.Input["source"] == "operator-isolated-gateway" || op.Input["source"] == "builder-activation-lease") {
			root, err := d.store.Gateways.GetRoot(ctx, textField(op.Input, "toGatewayId"))
			if err != nil {
				return err
			}
			if op.Status == "pending" && root != nil && root.DesiredStatus == "paused" && originalMoveTarget(root, op) {
				return nil
			}
			if op.CutoverCommittedAt == nil && root != nil && root.GatewayClass == "isolated" && root.DesiredStatus == "running" && root.RetirementClaim == nil && (root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease) {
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
		var pausedRollbackRoot *platformstate.GatewayRoot
		var pausedRollbackRT *platformstate.FleetRegistryRecord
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
			if !result.done && result.failure == "" && op.Kind == "rollout" && root != nil && rel != nil && rt != nil &&
				root.GatewayClass == "isolated" && root.DesiredStatus == "paused" && root.RetirementClaim == nil &&
				root.RuntimeRestartFence == nil && root.LiveRelease != nil && *root.LiveRelease < root.DesiredRelease &&
				value(rt.Runtime) == "gce-vm" && rt.GatewayID == id && rt.Release == *root.LiveRelease &&
				rt.VM["status"] == "SUSPENDED" && rel.SourceRelease != nil && *rel.SourceRelease == *root.LiveRelease {
				liveRel, err := tx.Gateways.GetRelease(ctx, id, *root.LiveRelease)
				if err != nil {
					return err
				}
				if liveRel != nil && liveRel.PayloadHash == rel.PayloadHash && liveRel.PayloadHash == helm.CanonicalFingerprint(liveRel.Payload) {
					pausedRollbackRoot = root
					pausedRollbackRT = rt
					result = operationResult{done: true, output: map[string]any{"gatewayId": id, "release": root.DesiredRelease, "imageTag": textField(isolatedReleaseImage(rel.Payload), "imageTag")}}
				}
			}
			if !result.done && result.failure == "" && op.Kind == "rollout" && root != nil && rel != nil && rt != nil &&
				value(rt.Runtime) == "gce-vm" && root.RuntimeRestartFence == nil && root.LiveRelease != nil &&
				*root.LiveRelease == root.DesiredRelease && rt.Release == root.DesiredRelease && rt.GatewayID == id &&
				value(root.OwnerUID) != "" {
				owner, err := tx.Users.Get(ctx, *root.OwnerUID)
				if err != nil {
					return err
				}
				migID, ok, err := parkedActivationTarget(ctx, tx, *root, owner)
				if err != nil {
					return err
				}
				if ok {
					bundle, _, err := tx.Gateways.GetVMRuntime(ctx, id)
					if err != nil {
						return err
					}
					if heldGuest(*root, rt, rel, bundle, now, migID) {
						result = operationResult{done: true, output: map[string]any{"gatewayId": id, "release": root.DesiredRelease, "imageTag": textField(isolatedReleaseImage(rel.Payload), "imageTag")}}
					}
				}
			}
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
			if op.Kind == "rollout" {
				root, err := tx.Gateways.GetRoot(ctx, id)
				if err != nil {
					return err
				}
				if root != nil && root.GatewayClass == "isolated" && value(root.OwnerUID) != "" {
					owner, err := tx.Users.Get(ctx, *root.OwnerUID)
					if err != nil {
						return err
					}
					migID, ok, err := parkedActivationTarget(ctx, tx, *root, owner)
					if err != nil {
						return err
					}
					if ok {
						moveOp, err := tx.Journal.GetOperation(ctx, strings.TrimPrefix(migID, "mig-"))
						if err != nil {
							return err
						}
						if moveOp != nil && !isParked(*moveOp) && hasClaimStallPark(*moveOp) && moveOp.NextAttemptAt != nil && *moveOp.NextAttemptAt > now {
							if err := tx.Journal.PatchOperation(ctx, moveOp.ID, map[string]any{"nextAttemptAt": now}, opFence(*moveOp)); err != nil {
								return err
							}
						}
					}
				}
			}
		}
		if result.failure == "" && pausedRollbackRoot != nil && pausedRollbackRT != nil {
			if err := tx.Gateways.PatchRoot(ctx, id, map[string]any{"liveRelease": pausedRollbackRoot.DesiredRelease, "updatedAt": now, "updatedBy": op.ID}, &platformstate.GatewayRootFence{Revision: pausedRollbackRoot.Revision}); err != nil {
				return err
			}
			if err := tx.FleetRegistry.Patch(ctx, id, map[string]any{"release": pausedRollbackRoot.DesiredRelease}, &platformstate.FleetRegistryFence{Revision: pausedRollbackRT.Revision}); err != nil {
				return err
			}
		}
		return tx.Journal.PatchOperation(ctx, op.ID, change, opFence(op))
	})
}

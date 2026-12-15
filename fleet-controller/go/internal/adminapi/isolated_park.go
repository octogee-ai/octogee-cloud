package adminapi

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

var (
	positiveIdentity = regexp.MustCompile(`^[1-9][0-9]*$`)
	homeArchiveName  = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z\.tar\.gz$`)
	homeArchiveHash  = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

func validParkedHome(home platformstate.UserHomeState, vm map[string]any) bool {
	c, d, computer := home.HomeCheckpoint, home.HomeDisk, home.Computer
	if computer != nil && (computer["instanceId"] != vm["instanceId"] || computer["instanceName"] != vm["instanceName"] ||
		computer["zone"] != vm["zone"]) {
		return false
	}
	zone, project, name := asString(vm["zone"]), asString(d["projectId"]), asString(d["name"])
	if project == "" || name == "" || zone == "" || d["zone"] != zone || !positiveIdentity.MatchString(asString(d["id"])) ||
		d["source"] != "projects/"+project+"/zones/"+zone+"/disks/"+name {
		return false
	}
	size, protocol := rollbackNumber(c["size"]), rollbackNumber(c["writerProtocol"])
	return positiveIdentity.MatchString(asString(vm["instanceId"])) && c["instanceId"] == vm["instanceId"] &&
		positiveIdentity.MatchString(asString(c["generation"])) && homeArchiveName.MatchString(asString(c["name"])) &&
		homeArchiveHash.MatchString(asString(c["sha256"])) && size > 0 && size <= 4<<30 && rollbackNumber(c["completedAt"]) >= 0 &&
		(c["coverage"] == nil || c["coverage"] == "builder-home-v2") && (c["writerProtocol"] == nil || protocol == 2 || protocol == 3)
}

func (q isolatedRepair) noCompetingWork(ctx context.Context, tx *platformstate.Store) (bool, error) {
	empty, err := tx.Gateways.IsEmpty(ctx, q.target)
	if err != nil || !empty {
		return false, err
	}
	ops, err := tx.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
	if err != nil {
		return false, err
	}
	for _, op := range ops {
		i := op.Input
		if ptrStringValue(op.InputUID) == q.uid || i["uid"] == q.uid || ptrStringValue(op.GatewayID) == q.target || i["gatewayId"] == q.target ||
			i["fromGatewayId"] == q.target || i["toGatewayId"] == q.target {
			return false, nil
		}
	}
	return true, nil
}

func (q isolatedRepair) repark(ctx context.Context, tx *platformstate.Store, u *platformstate.PlatformUserRecord, root *platformstate.GatewayRoot, key string, now int64) (bool, error) {
	lease := u.ActivationLease
	if !ParkedCandidate(root, u, q.uid) || ptrStringValue(root.BuilderSlug) != q.slug || ptrStringValue(u.Slug) != q.slug ||
		lease["builderSlug"] != q.slug ||
		root.DesiredStatus != "running" && root.DesiredStatus != "paused" || root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease ||
		u.Gateway == nil || u.Gateway.GatewayID == q.target || u.AccountLifecycle != nil && u.AccountLifecycle.Status != "active" ||
		u.Fences.SourceTransferFence != nil || u.Fences.RestoreFence != nil {
		return false, nil
	}
	profile, err := tx.Config.GetSizingProfile(ctx, key)
	if err != nil {
		return false, err
	}
	computer, _ := profile["computer"].(map[string]any)
	tier := ptrStringValue(root.SizingTier)
	if profile["isolation"] != "isolated" || computer["runtime"] != "gce-vm" || tier == "" || profile["sizingTier"] != tier ||
		lease["sizingTier"] != tier || ptrStringValue(root.SizingProfile) != key || lease["entitlementTier"] != key {
		return false, nil
	}
	rt, err := tx.FleetRegistry.Get(ctx, q.target)
	if err != nil || rt == nil || ptrStringValue(rt.Runtime) != "gce-vm" || !validParkedHome(u.Home, rt.VM) {
		return false, err
	}
	mounted, ok := rt.Heartbeat["mountedCustomers"].([]any)
	at := rollbackNumber(rt.Heartbeat["lastHeartbeatAt"])
	if !ok || len(mounted) != 0 || root.DesiredStatus == "running" && (rt.VM["status"] != "RUNNING" || rt.Heartbeat["status"] != "ready" ||
		at < 0 || at > now || now-at > 180000) {
		return false, nil
	}
	sourceID := u.Gateway.GatewayID
	source, err := tx.Gateways.GetRoot(ctx, sourceID)
	if err != nil || source == nil || source.GatewayClass != "shared" || source.DesiredStatus != "running" && source.DesiredStatus != "draining" {
		return false, err
	}
	a, err := tx.Gateways.GetAssignment(ctx, sourceID, q.uid)
	if err != nil || a == nil || a.State != "serving" || a.Slug != q.slug {
		return false, err
	}
	ok, err = q.hasParkedLease(ctx, tx, lease, root.Allocation.LeaseID, sourceID, a)
	if err != nil || !ok {
		return false, err
	}
	holders, err := tx.Users.ListGatewayFenceHolders(ctx, q.target)
	if err != nil || len(holders.ComputerRecovery)+len(holders.SourceTransferSource)+len(holders.SourceTransferTarget) > 0 {
		return false, err
	}
	for _, other := range holders.Assigned {
		if other.Fences.SourceTransferFence != nil || other.Fences.RestoreFence != nil {
			return false, nil
		}
	}
	return q.noCompetingWork(ctx, tx)
}

func handoffEvidence(op *platformstate.OperationRecord) []any {
	h := op.SchedulerHandoff
	id := asString(h["migrationId"])
	if !strings.HasPrefix(id, "mig-"+op.ID+":scheduler:") {
		return nil
	}
	if recovery, ok := h["sourceRecovery"].(map[string]any); ok {
		if recovery["migrationId"] != id {
			return nil
		}
		steps, _ := recovery["steps"].([]any)
		return steps
	}
	for _, raw := range slices.Backward(op.AttemptHistory) {
		a, _ := raw.(map[string]any)
		attempt, start := rollbackNumber(a["attempt"]), rollbackNumber(a["startedAt"])
		if start > 0 && attempt > 0 && id == fmt.Sprintf("mig-%s:scheduler:%d:claim:%d", op.ID, attempt, start) {
			steps, _ := a["steps"].([]any)
			return steps
		}
	}
	if op.Attempts != nil && op.StartedAt != nil && id == fmt.Sprintf("mig-%s:scheduler:%d:claim:%d", op.ID, *op.Attempts, *op.StartedAt) {
		return op.Steps
	}
	return nil
}

func activationRecoveryPending(op *platformstate.OperationRecord) bool {
	h := op.SchedulerHandoff
	if !slices.Contains([]string{"pending", "running", "failed"}, op.Status) {
		return false
	}
	if op.SchedulerHandoffReleased != nil && !*op.SchedulerHandoffReleased && asString(h["migrationId"]) != "" && asString(h["fromGatewayId"]) != "" && asString(h["toGatewayId"]) != "" && asString(h["uid"]) != "" && asString(h["slug"]) != "" {
		return true
	}
	if op.Kind != "migrate-user" || op.Input["source"] != "builder-activation-lease" ||
		!strings.HasPrefix(op.ID, "builder-activate-"+asString(op.Input["toGatewayId"])+"-g") ||
		!strings.HasPrefix(asString(op.Input["fromGatewayId"]), "shared-") || h["stageAfterCutover"] != true || op.UserMigrationV2 != nil ||
		op.CutoverCommittedAt != nil || op.RolledBack != nil && *op.RolledBack {
		return false
	}
	if op.Status != "failed" || op.Input["recoverSourceOnly"] == true || h["forwardRecovery"] != nil {
		return true
	}
	steps := handoffEvidence(op)
	return steps == nil || slices.ContainsFunc(steps, func(v any) bool { s, _ := v.(map[string]any); return s["name"] == "quiesce-source" })
}

// A rollback is authoritative only for the attempt that acquired the scheduler.
// Duplicate steps cannot prove the relative order of unmount and ingress resume.
func rollbackUnmount(op *platformstate.OperationRecord) int64 {
	if op == nil || op.Kind != "migrate-user" || op.Status != "failed" || op.StartedAt == nil || op.Attempts == nil || *op.Attempts <= 0 ||
		op.CompletedAt == nil || op.CutoverCommittedAt != nil || op.UserMigrationV2 != nil || op.CancellationRequestedAt != nil ||
		op.SourceTransferExecution != nil || op.Input["recoverSourceOnly"] == true || op.SchedulerHandoffReleased == nil ||
		!*op.SchedulerHandoffReleased || op.SchedulerHandoffReleasedAt == nil || op.SchedulerHandoffLost != nil || activationRecoveryPending(op) {
		return 0
	}
	h, i := op.SchedulerHandoff, op.Input
	if h["migrationId"] != fmt.Sprintf("mig-%s:scheduler:%d:claim:%d", op.ID, *op.Attempts, *op.StartedAt) || h["uid"] != i["uid"] ||
		h["slug"] != i["userSlug"] || h["fromGatewayId"] != i["fromGatewayId"] || h["toGatewayId"] != i["toGatewayId"] ||
		h["forwardRecovery"] != nil || h["sourceRecovery"] != nil || h["stageAfterCutover"] != true {
		return 0
	}
	step := func(name, status string) int64 {
		var at int64
		seen := false
		for _, v := range op.Steps {
			s, _ := v.(map[string]any)
			if s["name"] == name {
				if seen || s["status"] != status {
					return 0
				}
				seen = true
				at = rollbackNumber(s["completedAt"])
			}
		}
		return at
	}
	failure := step("final-sync-state", "failed")
	if failure <= 0 {
		failure = step("verify-target", "failed")
	}
	at := step("rollback:unmount-target", "done")
	times := []int64{*op.StartedAt, step("quiesce-source", "done"), failure, at, step("rollback:resume-ingress", "done"), *op.SchedulerHandoffReleasedAt, *op.CompletedAt}
	if times[0] <= 0 || !slices.IsSorted(times) {
		return 0
	}
	return at
}

func rollbackFencesMatch(u *platformstate.PlatformUserRecord) bool {
	f := u.Fences
	if f.Migration != nil || f.ComputerRecovery != nil || f.RuntimeResetPending() || f.RestoreFence != nil || f.SourceTransferFence != nil {
		return false
	}
	d, disk := f.PendingNativeSchedulerRetirement, u.Home.HomeDisk
	return d == nil || d["uid"] == u.UID && d["slug"] == ptrStringValue(u.Slug) && positiveIdentity.MatchString(asString(disk["id"])) && asString(disk["source"]) != "" && d["homeDiskId"] == disk["id"] && d["homeDiskSource"] == disk["source"]
}

func (q isolatedRepair) rollback(ctx context.Context, tx *platformstate.Store, u *platformstate.PlatformUserRecord, root *platformstate.GatewayRoot, now int64, dry bool) (bool, error) {
	l := u.ActivationLease
	if l["leaseId"] != q.id || rollbackNumber(l["generation"]) != int64(q.generation) || l["targetGatewayId"] != q.target ||
		root.Allocation.LeaseID != q.id {
		return false, nil
	}
	if l["status"] == "failed" {
		receipt, err := tx.Users.GetPlacementReceipt(ctx, q.uid, q.id, q.generation, "activation-failed")
		return root.DesiredStatus == "paused" && receipt["gatewayId"] == q.target && receipt["operationId"] == q.operation && receipt["retirementOperationId"] == nil, err
	}
	slug, source, epoch := ptrStringValue(u.Slug), asString(l["sourceGatewayId"]), rollbackNumber(l["sourceAssignmentEpoch"])
	if u.AccountLifecycle != nil && u.AccountLifecycle.Status != "active" || !rollbackFencesMatch(u) || l["status"] != "activating" ||
		l["activationOperationId"] != q.operation || q.operation != q.canonical("activate") || source == "" || u.Gateway == nil ||
		u.Gateway.GatewayID != source || slug == "" || epoch < 0 {
		return false, nil
	}
	if root.GatewayClass != "isolated" || ptrStringValue(root.BuilderSlug) != slug || root.DesiredStatus != "running" ||
		root.LiveRelease == nil || root.DesiredRelease != *root.LiveRelease || root.RuntimeRestartFence != nil || root.RetirementClaim != nil ||
		!q.matchAllocation(root) {
		return false, nil
	}
	src, err := tx.Gateways.GetRoot(ctx, source)
	if err != nil || src == nil || src.GatewayClass != "shared" {
		return false, err
	}
	rows, err := tx.Gateways.ListAssignmentsForUID(ctx, q.uid)
	if err != nil || len(rows) != 1 {
		return false, err
	}
	a := rows[0]
	if a.Slug != slug || a.GatewayID != source || a.State != "serving" || int64(a.Epoch) != epoch ||
		ptrStringValue(a.UpdatedByOperationID) != q.operation {
		return false, nil
	}
	op, err := tx.Journal.GetOperation(ctx, q.operation)
	if err != nil || op == nil || op.Input["source"] != "builder-activation-lease" || op.Input["uid"] != q.uid || op.Input["userSlug"] != slug ||
		op.Input["fromGatewayId"] != source || op.Input["toGatewayId"] != q.target {
		return false, err
	}
	unmounted := rollbackUnmount(op)
	if unmounted <= 0 {
		return false, nil
	}
	rt, err := tx.FleetRegistry.Get(ctx, q.target)
	if err != nil || rt == nil || ptrStringValue(rt.Runtime) != "gce-vm" || rt.Release != *root.LiveRelease || rt.Lifecycle != "serving" ||
		rt.VM["status"] != "RUNNING" || !positiveIdentity.MatchString(asString(rt.VM["instanceId"])) {
		return false, err
	}
	started, observed := rollbackNumber(rt.VM["startedAt"]), rollbackNumber(rt.Heartbeat["lastHeartbeatAt"])
	if started < 0 || started > unmounted || rt.Heartbeat["status"] != "ready" || observed < unmounted || observed > now || now-observed > 180000 {
		return false, nil
	}
	for _, key := range []string{"mountedCustomers", "migratingIn"} {
		if rows, ok := rt.Heartbeat[key].([]any); !ok || len(rows) != 0 {
			return false, nil
		}
	}
	clear, err := q.noCompetingWork(ctx, tx)
	if err != nil || !clear || dry {
		return clear, err
	}
	receipt := q.receipt(leaseSnapshot(u), "", now)
	receipt["retirementOperationId"] = nil
	if err := tx.Users.CreatePlacementReceipt(ctx, q.uid, receipt); err != nil {
		return false, err
	}
	next := maps.Clone(l)
	next["status"], next["failedAt"], next["lastError"] = "failed", now, map[string]any{"at": now, "code": "activation-migration-failed", "message": q.message, "operationId": q.operation}
	err = tx.Users.SetActivationLease(ctx, q.uid, next, platformstate.ActivationLeaseFence{HasLeaseID: true, LeaseID: &q.id, HasGeneration: true, Generation: &q.generation, Statuses: []string{"activating"}})
	return err == nil, err
}

func (q isolatedRepair) hasParkedLease(ctx context.Context, tx *platformstate.Store, lease platformstate.UserActivationLease, old, sourceID string, a *platformstate.GatewayAssignment) (bool, error) {

	generation := rollbackNumber(lease["generation"])
	if lease["status"] != "parked" || lease["leaseId"] != old || generation != int64(q.generation) || lease["targetGatewayId"] != q.target {
		if lease["status"] != "requested" || generation != int64(q.generation)+1 || lease["leaseId"] == old || lease["targetGatewayId"] != nil ||
			lease["sourceGatewayId"] != sourceID || a != nil && rollbackNumber(lease["sourceAssignmentEpoch"]) != int64(a.Epoch) {
			return false, nil
		}
		id := q.canonical("return")
		receipt, err := tx.Users.GetPlacementReceipt(ctx, q.uid, old, q.generation, "returned")
		if err != nil || receipt["gatewayId"] != q.target || receipt["builderSlug"] != q.slug || receipt["sharedGatewayId"] != sourceID ||
			receipt["operationId"] != id || receipt["retirementOperationId"] != nil || receipt["operatorTerminated"] != false {
			return false, err
		}
		op, err := tx.Journal.GetOperation(ctx, id)
		if err != nil || op == nil || op.Kind != "migrate-user" || op.Status != "succeeded" || op.Input["uid"] != q.uid ||
			op.Input["userSlug"] != q.slug || op.Input["fromGatewayId"] != q.target || op.Input["toGatewayId"] != sourceID {
			return false, err
		}
	}
	return true, nil
}

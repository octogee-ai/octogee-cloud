package adminapi

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

const DisklessActivationExcluded = "diskless activation destination writer was permanently excluded"

// A lost heartbeat or a missing pod is not evidence that its writer stopped.
func DisklessWriterExcluded(root *platformstate.GatewayRoot, now int64) bool {
	if root == nil {
		return false
	}
	w := root.EphemeralWriter
	e := rebuildMap(w["exclusion"])
	at, ok := parseJSONNumberInt64(e["at"])
	if !ok || at <= 0 || at < root.CreatedAt || at > now || asString(w["podUid"]) == "" || asString(w["podName"]) == "" {
		return false
	}
	node := rebuildMap(w["node"])
	return e["method"] == "terminal-pod" || e["method"] == "compute-instance-gone" && asString(node["providerId"]) != "" && asString(node["instanceId"]) != ""
}

func (m PlacementMove) DisklessOwner(u *platformstate.PlatformUserRecord, src *platformstate.GatewayRoot, now int64) bool {
	if u == nil || src == nil || src.GatewayID != m.From || src.GatewayClass != "isolated" || src.RetirementClaim != nil || src.RuntimeRestartFence != nil || !DisklessWriterExcluded(src, now) || src.Allocation == nil || src.Allocation.Kind != "disposable-builder" || ptrIntValue(src.Allocation.EphemeralHomeGiB) < 1 || u.UID != m.UID || ptrStringValue(u.Slug) != m.Slug || ptrStringValue(src.OwnerUID) != m.UID || ptrStringValue(src.BuilderSlug) != m.Slug || !AccountAllowsInteractiveAccess(u) || !u.Admitted || u.OpenClaw.Status != "complete" || u.OpenClaw.ManagedBy == "operator" || u.Gateway == nil || u.Fences.Migration != nil || u.Fences.ComputerRecovery != nil || u.Fences.PendingNativeSchedulerRetirement != nil || u.Fences.RuntimeResetPending() {
		return false
	}
	l, a := u.ActivationLease, src.Allocation
	return a.Generation > 0 && a.LeaseID != "" && a.ClaimedByUID == m.UID && l["targetGatewayId"] == m.From && l["leaseId"] == a.LeaseID && rollbackNumber(l["generation"]) == int64(a.Generation) &&
		slices.Contains([]string{"activating", "active", "returning"}, asString(l["status"])) && (l["returnOperationId"] == nil || l["returnOperationId"] == m.ID) &&
		m.Source == leaseSource && m.ID == fmt.Sprintf("builder-return-%s-g%d", m.From, a.Generation) && m.From != m.To && strings.HasPrefix(m.To, "shared-") && !m.Drain
}

// DisklessSource repeats admission at cutover. A committed activation interrupted
// before verification needs the specific terminal receipt from that operation.
func (m PlacementMove) DisklessSource(ctx context.Context, tx *platformstate.Store, src, dst *platformstate.GatewayRoot, u *platformstate.PlatformUserRecord, now int64) (*platformstate.GatewayAssignment, error) {
	p := placementRequest{uid: m.UID, slug: m.Slug, id: m.To, expected: m.Expected}
	deny := p.refuse("assignment-changed", "diskless return requires an excluded writer and same-epoch checkpoints")
	if !m.DisklessOwner(u, src, now) || src.DesiredStatus != "running" || dst == nil || dst.GatewayID != m.To || dst.GatewayClass != "shared" || u.Gateway.GatewayID != m.From || p.eligible(u) != nil || effectiveShard(src.AgentStoreShardID) != effectiveShard(u.AgentStoreShardID) || effectiveShard(dst.AgentStoreShardID) != effectiveShard(u.AgentStoreShardID) {
		return nil, deny
	}
	rows, err := tx.Gateways.ListAssignmentsForUID(ctx, m.UID)
	if err != nil {
		return nil, err
	}
	if len(rows) != 1 || rows[0].GatewayID != m.From || rows[0].Slug != m.Slug || rows[0].State != "serving" || rows[0].SharedSurgeForwardRecovery != nil || rows[0].Epoch < 0 || rows[0].Epoch >= 9007199254740991 {
		return nil, deny
	}
	row := rows[0]
	for _, cp := range []map[string]any{u.WorkspaceCheckpoint, u.ScheduleCheckpoint} {
		epoch, ok := parseJSONNumberInt64(cp["assignmentEpoch"])
		at, dated := parseJSONNumberInt64(cp["observedAt"])
		if cp["gatewayId"] != m.From || !ok || epoch != int64(row.Epoch) || !dated || at <= 0 || at > now {
			return nil, deny
		}
	}
	if !validWorkspace(rebuildMap(u.WorkspaceCheckpoint["commits"])) || rebuildMap(u.ScheduleCheckpoint["snapshot"]) == nil {
		return nil, deny
	}
	if l := u.ActivationLease; l["status"] == "activating" {
		id := fmt.Sprintf("builder-activate-%s-g%d", m.From, src.Allocation.Generation)
		op, err := tx.Journal.GetOperation(ctx, id)
		if err != nil {
			return nil, err
		}
		epoch, ok := parseJSONNumberInt64(l["sourceAssignmentEpoch"])
		if !ok || epoch < 0 || epoch+1 != int64(row.Epoch) || l["activationOperationId"] != id || asString(l["sourceGatewayId"]) == "" || op == nil || op.Kind != "migrate-user" || ptrStringValue(op.CreatedBy) != placementActor || ptrStringValue(op.GatewayID) != m.From || ptrStringValue(op.InputUID) != m.UID || ptrStringValue(op.Origin) != "automatic" || op.Status != "failed" || ptrStringValue(op.Error) != DisklessActivationExcluded || op.CutoverCommittedAt == nil || op.Input["source"] != leaseSource || op.Input["uid"] != m.UID || op.Input["userSlug"] != m.Slug || op.Input["fromGatewayId"] != l["sourceGatewayId"] || op.Input["toGatewayId"] != m.From {
			return nil, deny
		}
	}
	active, err := tx.Journal.ListOperationsForUID(ctx, m.UID, "", []string{"pending", "running"})
	if err != nil {
		return nil, err
	}
	for _, op := range active {
		if op.ID != m.ID {
			return nil, deny
		}
	}
	if err := p.checkLoadExcluding(ctx, tx, dst, now, m.UID); err != nil {
		return nil, err
	}
	return &row, nil
}

func (m PlacementMove) rolledBackLiveReturnForDiskless(prior *platformstate.OperationRecord) bool {
	if prior == nil || prior.Status != "failed" || prior.RolledBack == nil || !*prior.RolledBack || !rearmableReturn(prior, m.UID, m.From) {
		return false
	}
	priorTo := asString(prior.Input["toGatewayId"])
	expected := map[string]any{"uid": m.UID, "userSlug": m.Slug, "fromGatewayId": m.From, "toGatewayId": priorTo, "source": leaseSource}
	return priorTo != "" && priorTo != m.From && ptrStringValue(prior.GatewayID) == priorTo && reflect.DeepEqual(expected, prior.Input)
}

func (m PlacementMove) rearmFailedLiveReturnPatch(prior *platformstate.OperationRecord, durable map[string]any, rolledBack bool, archive string) map[string]any {
	patch := map[string]any{
		"status":         "pending",
		"gatewayId":      m.To,
		"input":          durable,
		"steps":          []any{},
		"completedAt":    platformstate.Clear,
		"lastProgressAt": platformstate.Clear,
		"nextAttemptAt":  platformstate.Clear,
		"queuedAt":       platformstate.Clear,
		"waitingOn":      platformstate.Clear,
		"attempts":       platformstate.Clear,
		"resumeCount":    platformstate.Clear,
		"error":          platformstate.Clear,
		"rolledBack":     platformstate.Clear,
		"attemptHistory": platformstate.Clear,
		"output":         platformstate.Clear,
		"progress":       platformstate.Clear,
		"stallPark":      platformstate.Clear,
		"expireAt":       platformstate.Clear,
	}
	if rolledBack {
		entry := map[string]any{
			"attempt": 1, "startedAt": *prior.StartedAt, "completedAt": *prior.CompletedAt,
			"steps": prior.Steps, "error": ptrStringValue(prior.Error), "classification": "rolled-back",
			"archivedMigrationId": archive, "targetGatewayId": ptrStringValue(prior.GatewayID),
		}
		if prior.RetryRequestedAt != nil && ptrStringValue(prior.RetryRequestedBy) != "" {
			entry["retryRequestedAt"], entry["retryRequestedBy"] = *prior.RetryRequestedAt, *prior.RetryRequestedBy
		}
		patch["attemptHistory"] = []any{entry}
		patch["attempts"] = 1
		for _, field := range []string{"startedAt", "firstStartedAt", "lastResumedAt", "schedulerHandoff", "schedulerHandoffReleased", "schedulerHandoffReleasedAt", "retryRequestedAt", "retryRequestedBy"} {
			patch[field] = platformstate.Clear
		}
	}
	return patch
}

func (m PlacementMove) enqueueDiskless(ctx context.Context, tx *platformstate.Store, src, dst *platformstate.GatewayRoot, u *platformstate.PlatformUserRecord, prior *platformstate.OperationRecord, input map[string]any, now int64, dry bool) (string, error) {
	durable := maps.Clone(input)
	durable["durableRecovery"] = true
	preStartFailed := false
	rolledBackFailed := false
	if prior != nil {
		deny := leaseConflict("existing return cannot switch recovery authority")
		if prior.Kind != "migrate-user" || ptrStringValue(prior.CreatedBy) != placementActor || ptrStringValue(prior.Origin) != "automatic" || ptrStringValue(prior.InputUID) != m.UID || prior.CancellationRequestedAt != nil || prior.SupersededBy != nil {
			return "", deny
		}
		if ptrStringValue(prior.GatewayID) == m.To && reflect.DeepEqual(prior.Input, durable) {
			return "already-enqueued", nil
		}
		preStartFailed = reusablePreStartLiveReturn(prior, m, src, dst)
		rolledBackFailed = !preStartFailed && m.rolledBackLiveReturnForDiskless(prior)
		if !preStartFailed && !rolledBackFailed {
			if ptrStringValue(prior.GatewayID) != m.To || !reflect.DeepEqual(prior.Input, input) || prior.Status != "pending" || prior.StartedAt != nil || prior.FirstStartedAt != nil || prior.LastResumedAt != nil || prior.LastProgressAt != nil || prior.CompletedAt != nil || prior.Error != nil || prior.StallPark != nil || prior.Attempts != nil && *prior.Attempts != 0 || len(prior.AttemptHistory)+len(prior.Progress)+len(prior.Steps)+len(prior.Output) > 0 || prior.SchedulerHandoff != nil || prior.CutoverCommittedAt != nil || prior.RestoreAttempt != nil || prior.UserMigrationV2 != nil || prior.SourceTransferExecution != nil || prior.SourceRuntimeRecovery != nil || prior.RetryRequestedAt != nil {
				return "", deny
			}
		}
	}
	if _, err := m.DisklessSource(ctx, tx, src, dst, u, now); err != nil {
		return "", err
	}
	if rolledBackFailed {
		if err := migration.VerifyExcludedDisklessReturnRollback(ctx, tx, *src, prior, m.UID, m.Slug); err != nil {
			return "", leaseConflict("existing return cannot switch recovery authority")
		}
	}
	if prior != nil {
		if dry {
			return "rearmed", nil
		}
		if preStartFailed || rolledBackFailed {
			archive := ""
			if rolledBackFailed {
				archive = fmt.Sprintf("rollback-%s-%d", m.ID, *prior.StartedAt)
				if err := tx.MigrationTasks.ArchiveRolledBackReturn(ctx, m.UID, "mig-"+m.ID, archive, m.From); err != nil {
					return "", err
				}
			}
			return "rearmed", tx.Journal.PatchOperation(ctx, m.ID, m.rearmFailedLiveReturnPatch(prior, durable, rolledBackFailed, archive), &platformstate.OperationFence{Revision: prior.Revision, Statuses: []string{"failed"}, HasStartedAt: true, StartedAt: prior.StartedAt})
		}
		return "rearmed", tx.Journal.PatchOperation(ctx, m.ID, map[string]any{"input": durable}, &platformstate.OperationFence{Revision: prior.Revision, Statuses: []string{"pending"}, HasStartedAt: true})
	}
	if dry {
		return "created", nil
	}
	return "created", tx.Journal.CreateOperation(ctx, map[string]any{"id": m.ID, "kind": "migrate-user", "status": "pending", "origin": "automatic", "createdBy": placementActor, "createdAt": now, "input": durable, "steps": []any{}, "gatewayId": m.To, "inputUid": m.UID})
}

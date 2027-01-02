package adminapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

const (
	placementSource = "continuous-placement-policy"
	leaseSource     = "builder-activation-lease"
	placementActor  = "glm-controller-placement-policy"
)

type PlacementMove struct {
	UID, Slug, From, To, ID, Source string
	Expected                        int64
	Drain, DurableRecovery          bool
	Pair                            string
}

func attemptHistoryNeverRanSteps(history []any) bool {
	for _, raw := range history {
		entry, ok := raw.(map[string]any)
		if !ok {
			return false
		}
		if rawSteps, present := entry["steps"]; present && rawSteps != nil {
			steps, ok := rawSteps.([]any)
			if !ok || len(steps) != 0 {
				return false
			}
		}
	}
	return true
}

func reusablePreStartLiveReturn(prior *platformstate.OperationRecord, m PlacementMove, source, target *platformstate.GatewayRoot) bool {
	if prior == nil || m.Source != leaseSource || m.Drain || source == nil || target == nil || source.GatewayClass != "isolated" || target.GatewayClass != "shared" {
		return false
	}
	priorTo := asString(prior.Input["toGatewayId"])
	expectedPriorInput := map[string]any{"uid": m.UID, "userSlug": m.Slug, "fromGatewayId": m.From, "toGatewayId": priorTo, "source": leaseSource}
	if prior.Kind != "migrate-user" || prior.Status != "failed" ||
		ptrStringValue(prior.CreatedBy) != placementActor || ptrStringValue(prior.Origin) != "automatic" || ptrStringValue(prior.InputUID) != m.UID ||
		priorTo == "" || priorTo == m.From || ptrStringValue(prior.GatewayID) != priorTo ||
		!reflect.DeepEqual(expectedPriorInput, prior.Input) {
		return false
	}
	rolledBackPreStartCancel := prior.RolledBack != nil && *prior.RolledBack && ptrStringValue(prior.Error) == migration.CancelledBeforeStart
	if prior.StartedAt != nil || prior.FirstStartedAt != nil || prior.LastResumedAt != nil ||
		len(prior.Steps) != 0 || len(prior.Progress) != 0 || len(prior.Output) != 0 ||
		(prior.RolledBack != nil && *prior.RolledBack && !rolledBackPreStartCancel) ||
		!attemptHistoryNeverRanSteps(prior.AttemptHistory) {
		return false
	}
	return prior.UserMigrationV2 == nil && prior.SourceTransferExecution == nil &&
		prior.SchedulerHandoff == nil && prior.SchedulerHandoffReleased == nil && prior.SchedulerHandoffReleasedAt == nil && prior.SchedulerHandoffLost == nil &&
		prior.CutoverCommittedAt == nil &&
		prior.CancellationRequestedAt == nil && prior.CancelledByDeletionID == nil &&
		prior.RetryRequestedAt == nil && prior.RetryRequestedBy == nil &&
		prior.SupersededBy == nil &&
		prior.RestoreAttempt == nil && prior.RestoreRuntimeRecovery == nil && prior.SourceRuntimeRecovery == nil &&
		prior.SourceRecoverySupersededBy == nil && prior.SourceRecoveryRequestedAt == nil && prior.SourceRecoveryRequestedBy == nil &&
		len(prior.NativeReturnSourceRecoveryReceipts) == 0 &&
		prior.ForceDrainRequest == nil
}

func reusablePreStartFailedReturn(prior *platformstate.OperationRecord, m PlacementMove, source, target *platformstate.GatewayRoot) bool {
	return !m.DurableRecovery && reusablePreStartLiveReturn(prior, m, source, target)
}

func SharedDrainMove(a platformstate.GatewayAssignment, to string, limit int64) PlacementMove {
	id := "placement-" + helm.CanonicalFingerprint([]any{a.UID, a.Slug, a.GatewayID, to, a.Epoch})[:32]
	return PlacementMove{UID: a.UID, Slug: a.Slug, From: a.GatewayID, To: to, ID: id, Source: placementSource, Expected: limit, Drain: true, Pair: to}
}

// owns reports whether prior is this automatic move. The controller adds its
// rebuild plan to the input of a started move, so only the enqueued fields count.
func (m PlacementMove) owns(prior *platformstate.OperationRecord, input map[string]any) bool {
	for key, want := range input {
		if prior.Input[key] != want {
			return false
		}
	}
	return prior.Kind == "migrate-user" && ptrStringValue(prior.CreatedBy) == placementActor && ptrStringValue(prior.Origin) == "automatic" &&
		ptrStringValue(prior.GatewayID) == m.To && ptrStringValue(prior.InputUID) == m.UID
}

func (m PlacementMove) apply(ctx context.Context, tx *platformstate.Store, now int64, dry bool) (string, error) {
	p := placementRequest{uid: m.UID, slug: m.Slug, id: m.To, first: true, expected: m.Expected}
	refuse := func(msg string) (string, error) { return "", p.refuse("assignment-changed", msg) }
	// The placement client skips a user on user-held or migration-terminal and
	// ends its pass on any other code.
	hold := func(msg string) (string, error) {
		if m.Source != placementSource {
			return refuse(msg)
		}
		return "", p.refuse("user-held", msg)
	}
	u, err := tx.Users.Get(ctx, m.UID)
	if err != nil {
		return "", err
	}
	if u == nil || ptrStringValue(u.Slug) != m.Slug || u.OpenClaw.ManagedBy == "operator" {
		return hold("placement owner or slug changed")
	}
	source, err := tx.Gateways.GetRoot(ctx, m.From)
	if err != nil {
		return "", err
	}
	target, err := tx.Gateways.GetRoot(ctx, m.To)
	if err != nil {
		return "", err
	}
	if m.Drain {
		superseded := func(msg string) (string, error) { return "", p.refuse("shared-drain-superseded", msg) }
		if source == nil || source.DesiredStatus != "draining" || source.RuntimeRestartFence != nil || target == nil || target.DesiredStatus != "running" {
			return superseded("shared drain gateways changed")
		}
		scaler, err := tx.ControllerState.GetSharedPoolScaler(ctx)
		if err != nil {
			return "", err
		}
		paired := ""
		if scaler != nil {
			for _, r := range scaler.Replacements {
				if r["sourceGatewayId"] == m.From {
					if paired != "" || asString(r["targetGatewayId"]) == "" {
						return superseded("invalid drain pairing")
					}
					paired = asString(r["targetGatewayId"])
				}
			}
		}
		if paired != m.Pair || paired != "" && paired != m.To {
			return superseded("shared drain replacement changed")
		}
	}
	if source == nil || target == nil || source.RetirementClaim != nil || target.RetirementClaim != nil || source.RuntimeRestartFence != nil || target.RuntimeRestartFence != nil || effectiveShard(source.AgentStoreShardID) != effectiveShard(target.AgentStoreShardID) {
		return refuse("migration gateway or store cell changed")
	}
	if effectiveShard(source.AgentStoreShardID) != effectiveShard(u.AgentStoreShardID) {
		return hold("user belongs to another store cell")
	}
	input := map[string]any{"uid": m.UID, "userSlug": m.Slug, "fromGatewayId": m.From, "toGatewayId": m.To, "source": m.Source}
	prior, err := tx.Journal.GetOperation(ctx, m.ID)
	if err != nil {
		return "", err
	}
	if m.DurableRecovery {
		return m.enqueueDiskless(ctx, tx, source, target, u, prior, input, now, dry)
	}
	rearm := reusablePreStartFailedReturn(prior, m, source, target)
	// A started return is never automatically reusable. Consume an operator
	// retry only after rechecking the rollback and normal placement admission.
	retryDiskless := prior != nil && m.Source == leaseSource && !m.Drain && !m.DurableRecovery &&
		source.Allocation != nil && source.Allocation.EphemeralHomeGiB != nil &&
		source.GatewayClass == "isolated" && target.GatewayClass == "shared" &&
		prior.RetryRequestedAt != nil && ptrStringValue(prior.RetryRequestedBy) != "" &&
		prior.CompletedAt != nil && *prior.RetryRequestedAt >= *prior.CompletedAt && *prior.RetryRequestedAt <= now &&
		rearmableReturn(prior, m.UID, m.From) && u.ActivationLease["status"] == "returning" && u.ActivationLease["returnOperationId"] == m.ID
	if prior != nil && !rearm && !retryDiskless {
		if !m.owns(prior, input) {
			return refuse("existing migration requires recovery")
		}
		if !slices.Contains([]string{"pending", "running", "succeeded"}, prior.Status) {
			if m.Source == placementSource {
				return "", p.refuse("migration-terminal", "existing migration requires recovery")
			}
			return refuse("existing migration requires recovery")
		}
		if !reflect.DeepEqual(input, prior.Input) || prior.CancellationRequestedAt != nil || prior.SupersededBy != nil {
			return hold("existing migration requires recovery")
		}
		return "already-enqueued", nil
	}
	if err := p.eligible(u); err != nil {
		var refusal *HTTPRefusalError
		if m.Drain && errors.As(err, &refusal) {
			return hold(asString(refusal.Body["reason"]))
		}
		return "", err
	}
	settled := u.Gateway != nil && u.Gateway.GatewayID == m.From && u.OpenClaw.Status == "complete"
	if !settled && m.Source == placementSource {
		return hold("user is not settled on the source gateway")
	}
	if !settled || source.LiveRelease == nil || *source.LiveRelease != source.DesiredRelease || target.LiveRelease == nil || *target.LiveRelease != target.DesiredRelease || target.DesiredStatus != "running" {
		return refuse("migration endpoints not settled")
	}
	if u.Fences.PendingNativeSchedulerRetirement != nil && m.Source == leaseSource && source.GatewayClass == "shared" && target.GatewayClass == "isolated" {
		if _, e := migration.ReadSchedulerRetirement(ctx, tx, *u, m.To, now); e != nil {
			return refuse("scheduler retirement custody unavailable")
		}
	} else if u.Fences.PendingNativeSchedulerRetirement != nil {
		if m.Source != placementSource || source.GatewayClass != "shared" || target.GatewayClass != "shared" {
			return refuse("scheduler retirement pending")
		}
		confirmed, err := ConfirmedSchedulerRetirement(ctx, tx, *u)
		if err != nil {
			return "", err
		}
		if !confirmed {
			return hold("scheduler retirement unconfirmed")
		}
	}
	rows, err := tx.Gateways.ListAssignmentsForUID(ctx, m.UID)
	if err != nil {
		return "", err
	}
	if len(rows) != 1 || rows[0].GatewayID != m.From || rows[0].Slug != m.Slug || rows[0].State != "serving" || rows[0].Epoch < 0 {
		return hold("source assignment changed")
	}
	ops, err := tx.Journal.ListOperationsForUID(ctx, m.UID, "", []string{"pending", "running"})
	if err != nil {
		return "", err
	}
	var supersededPrewarms []platformstate.OperationRecord
	parkedID := asString(u.ActivationLease["targetGatewayId"])
	drainSupersede := m.Source == placementSource && source.GatewayClass == "shared" && target.GatewayClass == "shared" && source.DesiredStatus == "draining"
	for _, op := range ops {
		canSupersede := drainSupersede && parkedID != "" && UntouchedBackgroundPrewarm(op, parkedID)
		if drainSupersede && m.Drain && parkedID == "" && len(ops) == 1 {
			canSupersede, err = staleDrainPrewarm(ctx, tx, u, op, rows[0], m.Pair != "")
			if err != nil {
				return "", err
			}
		}
		if canSupersede {
			supersededPrewarms = append(supersededPrewarms, op)
			continue
		}
		return refuse("another owner operation is active")
	}
	l := u.ActivationLease
	switch m.Source {
	case placementSource:
		if source.GatewayClass != "shared" || target.GatewayClass != "shared" || !slices.Contains([]string{"running", "draining"}, source.DesiredStatus) || m.ID != SharedDrainMove(rows[0], m.To, 0).ID {
			return refuse("continuous placement requires the current shared assignment")
		}
		if len(l) > 0 && (l["status"] != "parked" || l["pendingDemand"] != nil) {
			if m.Drain && source.DesiredStatus == "draining" && migration.SharedLeaseAllowsSharedMove(l, rows[0].GatewayID, rows[0].Epoch) {
				// Keep the pending Builder wake request intact while draining off the old Shared release.
			} else if l["status"] != "failed" {
				return hold("continuous placement requires an idle Shared lease")
			} else {
				// Keep an unresolved owner blocked without starving the rest of
				// the placement pass. Only automatic drains may use this proof.
				if !m.Drain {
					return "", p.refuse("user-held", "failed activation requires a verified Shared drain")
				}
				ok, e := migration.ConfirmedSupersededActivation(ctx, tx, *u, rows[0], now)
				if e != nil {
					return "", e
				}
				if !ok {
					return "", p.refuse("user-held", "failed activation is not proven superseded")
				}
			}
		}
	case leaseSource:
		gen, ok := parseJSONNumberInt64(l["generation"])
		if !ok || gen < 1 || asString(l["leaseId"]) == "" {
			return refuse("lease identity unavailable")
		}
		isolated := target
		if source.GatewayClass == "isolated" && target.GatewayClass == "shared" {
			isolated = source
			if m.ID != fmt.Sprintf("builder-return-%s-g%d", m.From, gen) {
				return refuse("lease return changed")
			}
		} else if source.GatewayClass == "shared" && target.GatewayClass == "isolated" {
			epoch, ok := parseJSONNumberInt64(l["sourceAssignmentEpoch"])
			if !ok || epoch != int64(rows[0].Epoch) || l["sourceGatewayId"] != m.From || !slices.Contains([]string{"provisioning", "activating"}, asString(l["status"])) || m.ID != fmt.Sprintf("builder-activate-%s-g%d", m.To, gen) || l["activationOperationId"] != nil && l["activationOperationId"] != m.ID {
				return refuse("lease activation changed")
			}
			occupants, err := tx.Gateways.ListAssignments(ctx, m.To, 0)
			if err != nil {
				return "", err
			}
			if len(occupants) > 0 {
				return refuse("isolated gateway is occupied")
			}
			// The guest can heartbeat before wakeRetained commits the provider
			// observation. Enqueuing a move would block that commit and leave
			// the target at zero replicas. Use placement's retryable refusal.
			rt, err := tx.FleetRegistry.Get(ctx, m.To)
			if err != nil {
				return "", err
			}
			if rt != nil && ptrStringValue(rt.Runtime) == "gce-vm" {
				if replicas, ok := parseJSONNumberInt64(rt.VMInstance["replicas"]); !ok || replicas != 1 {
					return refuse("migration endpoints not settled")
				}
			}
		} else {
			return refuse("lease migration must transfer shared and isolated")
		}
		if err := migration.CheckDisklessWriter(ctx, tx, *isolated); err != nil {
			return refuse("diskless writer unavailable")
		}
		a := isolated.Allocation
		if l["targetGatewayId"] != isolated.GatewayID || ptrStringValue(isolated.OwnerUID) != m.UID || ptrStringValue(isolated.BuilderSlug) != m.Slug || a == nil || int64(a.Generation) != gen || a.LeaseID != l["leaseId"] {
			return refuse("isolated owner changed")
		}
	default:
		return refuse("unknown placement source")
	}
	if target.GatewayClass == "shared" {
		if err := p.checkLoad(ctx, tx, target, now); err != nil {
			return "", err
		}
		if m.Source == leaseSource {
			from, err := tx.Gateways.GetRelease(ctx, m.From, source.DesiredRelease)
			if err != nil {
				return "", err
			}
			to, err := tx.Gateways.GetRelease(ctx, m.To, target.DesiredRelease)
			if err != nil {
				return "", err
			}
			if from == nil || to == nil || !ReturnReleasesCompatible(*source, *target, from.Payload, to.Payload) {
				return refuse("migration endpoints not settled")
			}
			// Resume the serving guest before transferring its lease. A
			// returning lease cannot authorize a normal same-owner VM wake.
			rt, err := tx.FleetRegistry.Get(ctx, m.From)
			if err != nil {
				return "", err
			}
			if rt != nil && rt.VMHome["idleSleep"] != nil {
				if err := m.bindReturn(ctx, tx, u, source, rows[0], now, true); err != nil {
					return "", err
				}
				if err := requestReturnWake(ctx, tx, rt, now, dry); err != nil {
					return "", err
				}
				return "awaiting-vm-wake", nil
			}
			if err := m.bindReturn(ctx, tx, u, source, rows[0], now, dry); err != nil {
				return "", err
			}
		}
	}
	if retryDiskless && !verifiedReturnRollback(ctx, tx, source, u, &rows[0], prior) {
		return refuse("diskless return rollback changed")
	}
	if rearm || retryDiskless {
		if !dry {
			patch := map[string]any{
				"status":         "pending",
				"gatewayId":      m.To,
				"input":          input,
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
			if retryDiskless {
				archive := fmt.Sprintf("rollback-%s-%d", m.ID, *prior.StartedAt)
				if err := tx.MigrationTasks.ArchiveRolledBackReturn(ctx, m.UID, "mig-"+m.ID, archive, m.From); err != nil {
					return "", err
				}
				patch["attemptHistory"] = []any{map[string]any{
					"attempt": 1, "startedAt": *prior.StartedAt, "completedAt": *prior.CompletedAt,
					"steps": prior.Steps, "error": ptrStringValue(prior.Error), "classification": "rolled-back",
					"archivedMigrationId": archive, "targetGatewayId": ptrStringValue(prior.GatewayID),
					"retryRequestedAt": *prior.RetryRequestedAt, "retryRequestedBy": *prior.RetryRequestedBy,
				}}
				patch["attempts"] = 1
				for _, field := range []string{"startedAt", "firstStartedAt", "schedulerHandoff", "schedulerHandoffReleased", "schedulerHandoffReleasedAt", "retryRequestedAt", "retryRequestedBy"} {
					patch[field] = platformstate.Clear
				}
			}
			if err := tx.Journal.PatchOperation(ctx, m.ID, patch, &platformstate.OperationFence{Revision: prior.Revision, Statuses: []string{"failed"}, HasStartedAt: true, StartedAt: prior.StartedAt}); err != nil {
				return "", err
			}
		}
		return "rearmed", nil
	}
	if !dry {
		for _, prewarm := range supersededPrewarms {
			if err := tx.Journal.PatchOperation(ctx, prewarm.ID, map[string]any{
				"status": "failed", "error": "draining Shared source supersedes background prewarm",
				"completedAt": now, "lastProgressAt": now,
				"output": map[string]any{"prewarmState": "superseded"}, "nextAttemptAt": platformstate.Clear,
			}, &platformstate.OperationFence{Revision: prewarm.Revision, Statuses: []string{"pending"}}); err != nil {
				return "", err
			}
		}
		if err := tx.Journal.CreateOperation(ctx, map[string]any{"id": m.ID, "kind": "migrate-user", "status": "pending", "origin": "automatic", "createdBy": placementActor, "createdAt": now, "input": input, "steps": []any{}, "gatewayId": m.To, "inputUid": m.UID}); err != nil {
			return "", err
		}
	}
	return "created", nil
}
func (m PlacementMove) Enqueue(ctx context.Context, db *platformstate.Store, now int64, dry bool) (map[string]any, error) {
	var outcome string
	err := db.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.placement.enqueue-migration", ReadOnly: dry}, func(tx *platformstate.Store) error {
		var err error
		outcome, err = m.apply(ctx, tx, now, dry)
		return err
	})
	// Signal the same retryable placement hold for previews and committed wakes without
	// creating a migration or consuming the serving assignment.
	if err == nil && outcome == "awaiting-vm-wake" {
		return nil, (placementRequest{first: true}).refuse("assignment-changed", "migration endpoints not settled")
	}
	return map[string]any{"operationId": m.ID, "outcome": outcome}, err
}
func handlePlacementMove(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := decodeJSONObjectBody(r)
		expected, ok := parseJSONNumberInt64(body["expectedTargetUsersAtMost"])
		m := PlacementMove{UID: r.PathValue("uid"), Slug: asString(body["slug"]), From: asString(body["fromGatewayId"]), To: asString(body["toGatewayId"]), Source: asString(body["source"]), ID: asString(body["operationId"]), Expected: expected}
		if err != nil || !ok || expected < 0 || expected > 9007199254740991 || !slices.Contains([]string{placementSource, leaseSource}, m.Source) || !isValidGatewayID(m.From) || !isValidGatewayID(m.To) || m.From == m.To || !isValidSlug(m.Slug) || !isValidAddressableID(m.ID) {
			writeJSON(w, 400, map[string]any{"error": "invalid placement migration request"})
			return
		}
		change := map[string]any{"kind": "enqueue-placement-migration", "uid": m.UID, "builderSlug": m.Slug, "fromGatewayId": m.From, "toGatewayId": m.To, "operationId": m.ID, "source": m.Source, "expectedTargetUsersAtMost": expected}
		if durable, present := body["durableRecovery"]; present {
			if durable != true || m.Source != leaseSource {
				writeJSON(w, 400, map[string]any{"error": "durableRecovery requires a diskless Builder return"})
				return
			}
			m.DurableRecovery, change["durableRecovery"] = true, true
		}
		if raw, ok := body["sharedDrain"]; ok {
			drain, _ := raw.(map[string]any)
			pair, present := drain["pairedTargetGatewayId"]
			if m.Source != placementSource || !present || pair != nil && !isValidGatewayID(asString(pair)) {
				writeJSON(w, 400, map[string]any{"error": "invalid drain pairing"})
				return
			}
			m.Drain, m.Pair = true, asString(pair)
			change["sharedDrain"] = drain
		}
		input := MutationInput{Req: r, What: "enqueue placement migration", Why: "placement automation (" + m.Source + ")", Target: map[string]any{"gatewayId": m.To, "uid": m.UID}, PreActionStatus: map[string]any{"fromGatewayId": m.From, "expectedTargetUsersAtMost": expected}, Mutation: change}
		respondMutationOutcome(w, r, deps.Auditor, input, 200, func() (bool, int, any, error) {
			_, err := m.Enqueue(r.Context(), deps.Store, deps.Now().UnixMilli(), true)
			return false, 0, nil, err
		}, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			out, err := m.Enqueue(r.Context(), deps.Store, deps.Now().UnixMilli(), false)
			return out, MutationClassification{}, err
		})
	}
}

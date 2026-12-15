package adminapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const exclusionKind = "native-return-target-exclusion"

var heldID = regexp.MustCompile("^builder-return-[a-z0-9-]+-g[1-9][0-9]*$")
var heldGateway = regexp.MustCompile("^[a-z0-9][a-z0-9-]{1,62}$")
var heldShared = regexp.MustCompile("^shared-[a-z0-9-]{1,56}$")
var heldAttempt = regexp.MustCompile("^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$")

type heldScope struct {
	id, from, to, mig string
	epoch             int64
}

func parseHeld(id string, b map[string]any) (heldScope, bool) {
	s := heldScope{id, asString(b["sourceGatewayId"]), asString(b["targetGatewayId"]), asString(b["schedulerMigrationId"]), rollbackNumber(b["sourceEpoch"])}
	return s, len(b) == 4 && heldID.MatchString(s.id) && heldGateway.MatchString(s.from) && !strings.HasPrefix(s.from, "shared-") && heldShared.MatchString(s.to) && s.epoch > 0 && strings.HasPrefix(s.mig, "mig-"+id+":scheduler:")
}
func (s heldScope) selection() map[string]any {
	return map[string]any{"operationId": s.id, "sourceGatewayId": s.from, "targetGatewayId": s.to, "sourceEpoch": s.epoch, "schedulerMigrationId": s.mig}
}
func (s heldScope) request(offline bool) string {
	id := rebuildDigest([]any{s.id, s.from, s.to, s.epoch, s.mig})
	if offline {
		return fmt.Sprintf("%x", sha256.Sum256([]byte("held-native-offline:"+id)))
	}
	return id
}
func (s heldScope) matches(op *platformstate.OperationRecord) bool {
	if op == nil || op.ID != s.id || op.Kind != "migrate-user" || ptrStringValue(op.Origin) != "automatic" || ptrStringValue(op.CreatedBy) != placementActor || op.Input["source"] != leaseSource || op.Input["fromGatewayId"] != s.from || op.Input["toGatewayId"] != s.to || op.Input["uid"] != ptrStringValue(op.InputUID) || ptrStringValue(op.GatewayID) != s.to || op.CutoverCommittedAt != nil || op.CancellationRequestedAt != nil || op.SourceTransferExecution != nil || op.UserMigrationV2 != nil || op.RestoreAttempt != nil || op.SchedulerHandoffReleased == nil || *op.SchedulerHandoffReleased || op.SchedulerHandoffLost != nil {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(s.mig, "mig-"+s.id+":scheduler:"), ":")
	if len(parts) != 3 || parts[1] != "claim" {
		return false
	}
	for _, part := range []string{parts[0], parts[2]} {
		n, e := strconv.ParseInt(part, 10, 64)
		if e != nil || n <= 0 || n > 9007199254740991 || strconv.FormatInt(n, 10) != part {
			return false
		}
	}
	h := op.SchedulerHandoff
	f := rebuildMap(h["forwardRecovery"])
	return asString(h["uid"]) != "" && h["uid"] == op.Input["uid"] && asString(h["slug"]) != "" && h["slug"] == op.Input["userSlug"] && h["fromGatewayId"] == s.from && h["toGatewayId"] == s.to && h["migrationId"] == s.mig && h["sourceRecovery"] == nil && h["stageAfterCutover"] == nil && h["stagedAt"] == nil && rollbackNumber(f["schemaVersion"]) == 1 && f["phase"] == "source-flushed" && rollbackNumber(f["sourceEpoch"]) == s.epoch && f["targetReleased"] == nil
}
func (s heldScope) missingFingerprint(op *platformstate.OperationRecord) bool {
	if len(op.AttemptHistory) == 0 || op.Attempts == nil || op.Status != "pending" || op.StartedAt != nil || op.CompletedAt != nil || rebuildMap(op.SchedulerHandoff["forwardRecovery"])["sourceSystemConfigCommit"] != nil {
		return false
	}
	last := rebuildMap(op.AttemptHistory[len(op.AttemptHistory)-1])
	steps, _ := last["steps"].([]any)
	if rollbackNumber(last["attempt"]) != int64(*op.Attempts) || last["classification"] != "transient" || len(steps) != 2 {
		return false
	}
	keys, transfer := rebuildMap(steps[0]), rebuildMap(steps[1])
	raw, ok := strings.CutPrefix(asString(last["error"]), "migration forward recovery pending: status 503: /push-rsync-state/"+s.from+": 500 ")
	var failure struct{ Error, Message string }
	return ok && json.Unmarshal([]byte(raw), &failure) == nil && keys["name"] == "keys-sync-state" && keys["status"] == "done" && transfer["name"] == "transfer-agent-store" && transfer["status"] == "failed" && failure.Error == "push-rsync-state failed" && failure.Message == "[migration-activation:"+asString(op.Input["userSlug"])+"] source has no applied fingerprint; converge it before migration"
}
func (s heldScope) custody(ctx context.Context, tx *platformstate.Store, op *platformstate.OperationRecord, offline bool) (*platformstate.GatewayRoot, error) {
	uid, slug := asString(op.Input["uid"]), asString(op.Input["userSlug"])
	invalid := rebuildConflict("Held Native return source or target custody changed")
	if !s.missingFingerprint(op) {
		return nil, rebuildConflict("Missing exact unclaimed source fingerprint failure")
	}
	u, err := tx.Users.Get(ctx, uid)
	if err != nil {
		return nil, err
	}
	if u == nil || u.Gateway == nil || u.Gateway.GatewayID != s.from || ptrStringValue(u.Slug) != slug || u.Fences.RuntimeResetPending() || u.Fences.ComputerRecovery != nil || u.Fences.SourceTransferFence != nil || u.Fences.RestoreFence != nil || u.Fences.PendingNativeSchedulerRetirement != nil {
		return nil, invalid
	}
	marker, lease := u.Fences.Migration, u.ActivationLease
	gen := rollbackNumber(lease["generation"])
	if marker["operationId"] != op.ID || marker["state"] != "moving" || marker["phase"] != "transferring" || lease["status"] != "returning" || lease["targetGatewayId"] != s.from || lease["returnOperationId"] != op.ID || fmt.Sprintf("builder-return-%s-g%d", s.from, gen) != op.ID {
		return nil, invalid
	}
	rows, err := tx.Gateways.ListAssignmentsForUID(ctx, uid)
	if err != nil {
		return nil, err
	}
	if len(rows) != 1 || rows[0].GatewayID != s.from || rows[0].Slug != slug || int64(rows[0].Epoch) != s.epoch || rows[0].State != "quiescing" || ptrStringValue(rows[0].UpdatedByOperationID) != op.ID {
		return nil, invalid
	}
	active, err := tx.Journal.ListOperationsForUID(ctx, uid, "", []string{"pending", "running"})
	if err != nil {
		return nil, err
	}
	if len(active) != 1 || active[0].ID != op.ID {
		return nil, invalid
	}
	var old *platformstate.GatewayRoot
	for _, id := range []string{s.from, s.to} {
		g, err := tx.Gateways.GetRoot(ctx, id)
		if err != nil {
			return nil, err
		}
		rt, err := tx.FleetRegistry.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		if g == nil || rt == nil || g.LiveRelease == nil || *g.LiveRelease != g.DesiredRelease || g.DesiredStatus != "running" || g.RetirementClaim != nil || g.RuntimeRestartFence != nil {
			return nil, invalid
		}
		if id == s.to {
			if g.GatewayClass != "shared" || rt.Heartbeat["status"] != "ready" || !sharedEmpty(rt, slug) {
				return nil, invalid
			}
			old = g
		} else {
			a := g.Allocation
			if g.GatewayClass != "isolated" || ptrStringValue(g.OwnerUID) != uid || ptrStringValue(g.BuilderSlug) != slug || a == nil || a.Kind != "disposable-builder" || a.LeaseID != lease["leaseId"] || int64(a.Generation) != gen || ptrStringValue(rt.Runtime) != "gce-vm" || rt.VM["status"] != "RUNNING" || offline && !numericDiskID.MatchString(asString(rt.VM["instanceId"])) {
				return nil, invalid
			}
		}
	}
	return old, nil
}

func heldMaintenance(id, action string, b map[string]any) map[string]any {
	attempt := asString(b["attemptId"])
	if !heldID.MatchString(id) || !heldAttempt.MatchString(attempt) {
		return nil
	}
	delete(b, "attemptId")
	if action == "acquire" {
		if s, ok := parseHeld(id, b); ok {
			return map[string]any{"action": action, "attemptId": attempt, "selection": s.selection()}
		}
	} else if slices.Contains([]string{"status", "hold-migration-policy", "dispatch", "stage", "apply", "rollback", "withdraw", "complete"}, action) && len(b) == 1 && heldShared.MatchString(asString(b["gatewayId"])) {
		return map[string]any{"action": action, "operationId": id, "attemptId": attempt, "gatewayId": b["gatewayId"]}
	}
	return nil
}

func handleOperationAction(deps *ServerDeps, kind string, testOnly bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		reply := func(status int, msg string) { writeJSON(w, status, map[string]any{"error": msg}) }
		phase, id := r.PathValue("phase"), r.PathValue("id")
		offline, drain := kind == "held-native-offline", kind == "hold-native-return-for-shared-drain"
		if !testOnly || deps.ReleaseEnvironment != "test" || offline && !slices.Contains([]string{"reserve", "stopped-original", "original-restored"}, phase) {
			reply(404, "Held return maintenance unavailable")
			return
		}
		actor, ok := ActorFromRequest(r)
		if !ok || actor.UID == "" {
			reply(403, "Operator identity required")
			return
		}
		b, err := decodeJSONObjectBody(r)
		if err != nil {
			reply(400, "Invalid request")
			return
		}
		dry := IsDryRunRequest(r)
		if kind == "maintain-held-shared" {
			command := heldMaintenance(id, r.PathValue("action"), b)
			if command == nil {
				reply(400, "Exact Shared maintenance scope required")
				return
			}
			if !dry {
				reply(503, "Held Shared maintenance backend is unavailable")
				return
			}
			writeJSON(w, 200, map[string]any{"dryRun": true, "plans": []any{map[string]any{"what": "Run a retained Shared maintenance step", "forced": false, "mutation": command}}})
			return
		}
		var obs map[string]any
		if drain {
			obs = map[string]any{}
			for _, k := range []string{"replacementGatewayId", "oldPodUid", "replacementPodUid", "ownerCount"} {
				obs[k] = b[k]
				delete(b, k)
			}
			if !heldShared.MatchString(asString(obs["replacementGatewayId"])) || asString(obs["oldPodUid"]) == "" || asString(obs["replacementPodUid"]) == "" || rollbackNumber(obs["ownerCount"]) < 1 {
				reply(400, "Exact Shared workload observation required")
				return
			}
		}
		s, ok := parseHeld(id, b)
		if !ok {
			reply(400, "Exact Native return scope required")
			return
		}
		if !drain && (!dry || offline && phase != "reserve") {
			reply(503, "Held Native source backend is unavailable")
			return
		}
		if deps.Store == nil {
			reply(503, "Store unavailable")
			return
		}
		ctx := r.Context()
		var out map[string]any
		err = deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "held-native-return." + kind, ReadOnly: dry}, func(tx *platformstate.Store) error {
			op, err := tx.Journal.GetOperation(ctx, id)
			if err != nil {
				return err
			}
			if !s.matches(op) {
				return rebuildConflict("Held Native return journal changed")
			}
			uid := asString(op.Input["uid"])
			audit, err := tx.Journal.GetAudit(ctx, auditDocumentID(exclusionKind+":"+uid))
			if err != nil {
				return err
			}
			if drain {
				out, err = s.reserve(ctx, tx, actor.UID, op, obs, audit, dry, deps.Now().UnixMilli())
				return err
			}
			if audit != nil {
				return rebuildConflict("Held Native return already reserved for Shared drain")
			}
			f := rebuildMap(op.SchedulerHandoff["forwardRecovery"])
			prior, other := "sourceReconcile", "offlineSourceRecovery"
			what := "Reconcile the held Native return source"
			if offline {
				prior, other = other, prior
				what = "Reserve offline Native source recovery"
			}
			request := s.request(offline)
			if f[other] != nil || !offline && f["sharedTargetImportHold"] != nil {
				return rebuildConflict("Conflicting source maintenance")
			}
			if f[prior] != nil {
				if rebuildMap(f[prior])["requestId"] != request {
					return rebuildConflict("Maintenance request changed")
				}
			} else if _, err = s.custody(ctx, tx, op, offline); err != nil {
				return err
			}
			m := maps.Clone(s.selection())
			m["requestId"] = request
			out = map[string]any{"operationId": s.id, "requestId": request, "plans": []any{map[string]any{"what": what, "forced": false, "kind": "migrate-user", "target": s.selection(), "mutation": m}}}
			if offline {
				out["phase"] = phase
			}
			return nil
		})
		if err != nil {
			if !RespondAuditOrRefusalError(w, err) {
				reply(500, "Held return request failed")
			}
			return
		}
		out["dryRun"] = dry
		if dry {
			if drain {
				out["plans"] = []any{map[string]any{"what": "Allow ordinary Shared departures while holding the Native return", "forced": false, "mutation": maps.Clone(out)}}
			}
			writeJSON(w, 200, out)
		} else {
			writeJSON(w, 202, out)
		}
	}
}

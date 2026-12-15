package adminapi

import (
	"context"
	"errors"
	"fmt"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"net/http"
	"strings"
)

type placementRequest struct {
	uid, slug, id string
	first         bool
	expected      int64
}
type placementPlan struct {
	status  int
	current any
	outcome string
}

func (p placementRequest) refuse(code, msg string) error {
	status := 409
	if code == "gateway-not-found" || code == "user-not-found" {
		status = 404
	}
	if p.first {
		category := "precondition-failed"
		if status == 404 {
			category = "not-found"
		}
		return &HTTPRefusalError{Status: status, Body: map[string]any{"code": category, "reasonCode": code, "reason": msg}}
	}
	if code == "gateway-not-found" {
		return &HTTPRefusalError{Status: 404, Body: map[string]any{"error": errGwNotFound, "gatewayId": p.id}}
	}
	if code == "user-not-found" {
		return &HTTPRefusalError{Status: 404, Body: map[string]any{"error": errUserNotFound, "uid": p.uid}}
	}
	if code == "gateway-not-shared" {
		status = 400
	}
	return &HTTPRefusalError{Status: status, Body: map[string]any{"error": msg, "reason": code, "uid": p.uid, "gatewayId": p.id}}
}

func (p placementRequest) eligible(u *platformstate.PlatformUserRecord) error {
	f := u.Fences
	switch {
	case f.RestoreFence != nil:
		return p.refuse("restore-in-progress", "restore in progress for this user")
	case f.SourceTransferFence != nil || f.ComputerRecovery != nil:
		return p.refuse("source-transfer-in-progress", "source transfer in progress for this user")
	case f.RuntimeResetPending():
		return p.refuse("runtime-reset-pending", "the gateway has not acknowledged this user's runtime reset")
	case f.Migration != nil:
		return p.refuse("migration-in-progress", "migration "+asString(f.Migration["operationId"])+" is in progress for this user")
	case !u.Admitted:
		return p.refuse("user-not-admitted", "user is not admitted")
	case u.AccountLifecycle != nil && u.AccountLifecycle.Status != "active":
		return p.refuse("account-not-interactive", "account is not interactive")
	case u.Provisioning.Status != "in_progress" && u.Provisioning.Status != "complete":
		return p.refuse("user-provisioning-not-started", "user provisioning has not started")
	case strings.TrimSpace(ptrStringValue(u.Slug)) == "":
		return p.refuse("user-slug-missing", "user has no slug")
	}
	return nil
}
func effectiveShard(id *string) string {
	if id == nil {
		return "agent_store_01"
	}
	return *id
}

func ReadyForPlacement(root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, now int64) bool {
	if root == nil || root.GatewayClass != "shared" || root.DesiredStatus != "running" || root.RetirementClaim != nil || root.RuntimeRestartFence != nil || root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease || rt == nil || rt.GatewayID != root.GatewayID || rt.Release != root.DesiredRelease || rt.Lifecycle != "serving" || rt.Heartbeat["status"] != "ready" || rt.Kubernetes["status"] != "ready" {
		return false
	}
	config, _ := rt.Heartbeat["configStatus"].(map[string]any)
	if config["runtimeReady"] == false {
		return false
	}
	for _, v := range []any{rt.Heartbeat["lastHeartbeatAt"], rt.Kubernetes["observedAt"]} {
		at, ok := parseJSONNumberInt64(v)
		if !ok || at > now || now-at > 180000 {
			return false
		}
	}
	for _, k := range []string{"totalPods", "readyPods"} {
		if n, ok := parseJSONNumberInt64(rt.Kubernetes[k]); !ok || n < 1 {
			return false
		}
	}
	return true
}
func (p placementRequest) checkSignup(ctx context.Context, tx *platformstate.Store, u *platformstate.PlatformUserRecord, rows []platformstate.GatewayAssignment) (bool, error) {
	lease := u.ActivationLease
	parked := len(lease) == 0 || lease["status"] == "parked" && lease["targetGatewayId"] == nil && lease["sourceGatewayId"] == nil && lease["sourceAssignmentEpoch"] == nil
	refusal := p.refuse("initial-placement-blocked", "user is not eligible for first placement")
	if p.eligible(u) != nil || !parked || ptrStringValue(u.Slug) != p.slug || u.OpenClaw.ManagedBy == "operator" || u.Fences.PendingNativeSchedulerRetirement != nil {
		return false, refusal
	}
	ops, err := tx.Journal.ListOperationsForUID(ctx, p.uid, "", []string{"pending", "running"})
	if err != nil {
		return false, err
	}
	if len(ops) > 0 {
		return false, refusal
	}
	roots, err := tx.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{OwnerUID: p.uid})
	if err != nil {
		return false, err
	}
	for _, root := range roots {
		if root.DesiredStatus != "retired" {
			return false, refusal
		}
	}
	if len(rows) == 1 && u.Gateway != nil && u.Gateway.GatewayID == p.id {
		a := rows[0]
		if a.GatewayID == p.id && a.Slug == p.slug && a.Epoch == 0 && a.State == "serving" && a.Source == "onboarding" && a.UpdatedByOperationID == nil {
			return true, nil
		}
	}
	if len(rows) != 0 || u.Gateway != nil && u.Gateway.GatewayID != "" {
		return false, p.refuse("assigned-elsewhere", "user already has placement authority")
	}
	if u.Provisioning.Status != "in_progress" {
		return false, p.refuse("initial-placement-blocked", "user is not pending provisioning")
	}
	return false, nil
}
func (p placementRequest) checkLoad(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, now int64) error {
	return p.checkLoadExcluding(ctx, tx, root, now, "")
}

func (p placementRequest) checkLoadExcluding(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, now int64, exclude string) error {
	rt, err := tx.FleetRegistry.Get(ctx, p.id)
	if err != nil {
		return err
	}
	if !ReadyForPlacement(root, rt, now) {
		return p.refuse("gateway-not-ready", "gateway "+p.id+" is not accepting first placements")
	}
	rows, err := tx.Gateways.ListAssignments(ctx, p.id, 0)
	if err != nil {
		return err
	}
	active, err := tx.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
	if err != nil {
		return err
	}
	cfg, err := tx.Config.GetOrchestrator(ctx)
	if err != nil {
		return err
	}
	limit := 10
	if cfg != nil {
		if cfg.SharedGatewayAutoscaling == nil || cfg.SharedGatewayAutoscaling.BuildersPerGateway < 1 {
			return errors.New("invalid shared gateway capacity")
		}
		limit = cfg.SharedGatewayAutoscaling.BuildersPerGateway
	}
	users := map[string]bool{}
	for _, a := range rows {
		users[a.UID] = true
	}
	for _, op := range active {
		if op.Kind == "migrate-user" && op.Input["toGatewayId"] == p.id {
			key := asString(op.Input["uid"])
			if key == "" {
				key = op.ID
			}
			users[key] = true
		}
	}
	if exclude != "" {
		delete(users, exclude)
	}
	if len(users) >= limit {
		return p.refuse("gateway-at-capacity", "gateway "+p.id+" reached its assignment limit")
	}
	if int64(len(users)) > p.expected {
		return p.refuse("gateway-load-changed", "gateway "+p.id+" load increased after selection")
	}
	return nil
}
func (p placementRequest) apply(ctx context.Context, db *platformstate.Store, dry bool, now int64) (placementPlan, error) {
	var plan placementPlan
	err := db.Transaction(ctx, platformstate.TransactionOptions{Label: "operator-placement.assign", ReadOnly: dry}, func(tx *platformstate.Store) error {
		plan = placementPlan{status: 202, outcome: "assigned"}
		u, err := tx.Users.Get(ctx, p.uid)
		if err != nil {
			return err
		}
		if u == nil {
			return p.refuse("user-not-found", "user "+p.uid+" does not exist")
		}
		rows, err := tx.Gateways.ListAssignmentsForUID(ctx, p.uid)
		if err != nil {
			return err
		}
		if p.first {
			replay, err := p.checkSignup(ctx, tx, u, rows)
			if err != nil {
				return err
			}
			if replay {
				plan.status = 200
				plan.outcome = "already-assigned"
				return nil
			}
		}
		root, err := tx.Gateways.GetRoot(ctx, p.id)
		if err != nil {
			return err
		}
		if root == nil {
			return p.refuse("gateway-not-found", "gateway "+p.id+" does not exist")
		}
		if p.first {
			if err := p.checkLoad(ctx, tx, root, now); err != nil {
				return err
			}
		} else {
			if root.DesiredStatus == "retired" {
				return p.refuse("gateway-retired", "gateway "+p.id+" is retired")
			}
			if root.GatewayClass != "shared" {
				return p.refuse("gateway-not-shared", "gateway "+p.id+" is isolated; only shared gateways take an assignment")
			}
			if root.OwnerUID != nil || root.Allocation != nil || root.BuilderSlug != nil || root.ConfigSchemaVersion != 1 || root.RetirementClaim != nil {
				return p.refuse("gateway-root-invalid", "gateway "+p.id+" has an invalid root")
			}
			if root.DesiredStatus != "running" {
				return p.refuse("gateway-not-running", "gateway "+p.id+" is "+root.DesiredStatus+", not running")
			}
			if err := p.eligible(u); err != nil {
				return err
			}
			for _, a := range rows {
				if a.GatewayID != p.id {
					return p.refuse("assigned-elsewhere", "user is assigned to "+a.GatewayID+"; move them with migrate-customer")
				}
				if a.Slug != ptrStringValue(u.Slug) || a.State != "serving" {
					return p.refuse("migration-in-progress", "assignment is not available for repair")
				}
			}
		}
		if (!p.first || u.AgentStoreShardID != nil) && effectiveShard(u.AgentStoreShardID) != effectiveShard(root.AgentStoreShardID) {
			return p.refuse("agent-store-cell-mismatch", fmt.Sprintf("user %s is pinned to %s but gateway %s is in %s", p.uid, effectiveShard(u.AgentStoreShardID), p.id, effectiveShard(root.AgentStoreShardID)))
		}
		if u.Gateway != nil && u.Gateway.GatewayID != "" {
			plan.current = u.Gateway.GatewayID
			if plan.current == p.id {
				plan.status = 200
				if len(rows) > 0 && u.Gateway.GatewayProfile == "standard" && (u.Gateway.ControlUIEnabled == nil || !*u.Gateway.ControlUIEnabled) {
					return nil
				}
			}
		}
		if dry {
			return nil
		}
		patch := map[string]any{"gateway": map[string]any{"gatewayId": p.id, "gatewayAssignedAt": now, "gatewayProfile": "standard", "controlUiEnabled": false}}
		if p.first && u.AgentStoreShardID == nil && root.AgentStoreShardID != nil {
			patch["agentStoreShardId"] = *root.AgentStoreShardID
		}
		if err := tx.Users.Patch(ctx, p.uid, patch, &platformstate.UserFence{Revision: u.Revision}); err != nil {
			return err
		}
		if len(rows) > 0 {
			return nil
		}
		source := "repair"
		if p.first {
			source = "onboarding"
		}
		return tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{UID: p.uid, Slug: ptrStringValue(u.Slug), GatewayID: p.id, State: "serving", Source: source, Epoch: 0, CreatedAt: now, UpdatedAt: now})
	})
	return plan, err
}

func handlePlacementWrite(deps *ServerDeps, first bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := decodeJSONObjectBody(r)
		if err != nil {
			writeClientError(w, 400, errInvalidRequest, err.Error())
			return
		}
		n, ok := parseJSONNumberInt64(body["expectedTargetUsersAtMost"])
		p := placementRequest{uid: r.PathValue("uid"), id: asString(body["gatewayId"]), slug: asString(body["slug"]), first: first, expected: n}
		if first && (!ok || n < 0 || n > 9007199254740991 || p.slug == "" || p.id == "") {
			writeJSON(w, 400, map[string]any{"error": "gatewayId, slug, and a nonnegative expectedTargetUsersAtMost are required"})
			return
		}
		if p.id == "" {
			writeJSON(w, 400, map[string]any{"error": "missing gatewayId in body"})
			return
		}
		fail := func(err error) {
			if !RespondAuditOrRefusalError(w, err) {
				writeClientError(w, 500, errInternalError, err.Error())
			}
		}
		var plan placementPlan
		if !first || IsDryRunRequest(r) {
			plan, err = p.apply(r.Context(), deps.Store, true, deps.Now().UnixMilli())
		}
		if err != nil {
			fail(err)
			return
		}
		input := MutationInput{Req: r, What: "assign user to gateway", Why: adminFleetRequestReason, Target: map[string]any{"uid": p.uid, "gatewayId": p.id}, PreActionStatus: map[string]any{"gatewayId": plan.current}}
		if first {
			input.What = "place a user on their first gateway"
			input.Mutation = map[string]any{"kind": "first-placement", "uid": p.uid, "slug": p.slug, "gatewayId": p.id, "expectedTargetUsersAtMost": n}
		} else {
			write := "upsert"
			if plan.current == p.id {
				write = "create-if-missing"
			}
			input.Mutation = map[string]any{"kind": "assign-user", "uid": p.uid, "gatewayId": p.id, "assignmentWrite": write}
		}
		var status int
		dry, result, err := RunAuditedMutation(r.Context(), deps.Auditor, input, nil, func(ctx context.Context, claim AuditClaim) (map[string]any, MutationClassification, error) {
			committed, err := p.apply(ctx, deps.Store, false, deps.Now().UnixMilli())
			if err != nil {
				return nil, MutationClassification{Outcome: "failed", Error: err.Error()}, err
			}
			status = committed.status
			out := map[string]any{"uid": p.uid, "gatewayId": p.id}
			if first {
				out["outcome"] = committed.outcome
			} else {
				out["gatewayProfile"] = "standard"
				out["operationId"] = claim.AuditID
				if status == 200 {
					out["repaired"] = true
				}
			}
			return out, MutationClassification{Outcome: "completed"}, nil
		})
		if err != nil {
			fail(err)
			return
		}
		if dry {
			WriteDryRunResponse(w, BuildDryRunPlan(input))
			return
		}
		writeJSON(w, status, result)
	}
}

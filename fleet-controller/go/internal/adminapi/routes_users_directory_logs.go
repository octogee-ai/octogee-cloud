package adminapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/usageledger"
)

type UserProvisioningClient interface {
	GetProvisioning(ctx context.Context, uid string) (map[string]any, error)
	GetProvisioningEvents(ctx context.Context, uid string) ([]any, error)
	RetryProvisioning(ctx context.Context, uid string, expectedAttempts *int, idempotencyKey string) (map[string]any, error)
	ListProvisionings(ctx context.Context, query map[string]string) (map[string]any, error)
}

type LogEntriesSource interface {
	List(ctx context.Context, filter, orderBy string, pageSize int, pageToken string) (entries []any, nextToken string, err error)
}

func handleGetUserDetail(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		uid := r.PathValue("uid")
		if uid == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "uid required"})
			return
		}
		user, err := deps.Store.Users.Get(ctx, uid)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if user == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "User not found"})
			return
		}
		now := deps.Now().UnixMilli()
		summaries, err := directorySummaries(ctx, deps, []platformstate.PlatformUserRecord{*user}, now)
		if err != nil {
			directoryFailure(w, err)
			return
		}
		summary := summaries[0]
		cred, err := deps.Store.Secrets.GetModelCredential(ctx, uid)
		if err != nil {
			directoryFailure(w, err)
			return
		}
		workspaces, err := deps.Store.Workspaces.ListByOwner(ctx, uid)
		if err != nil {
			directoryFailure(w, err)
			return
		}
		history, models, err := directoryHistory(ctx, deps.Store, uid, now)
		if err != nil {
			directoryFailure(w, err)
			return
		}
		var channelID *string
		if user.Slug != nil {
			channel, e := deps.Store.Workspaces.GetChannel(ctx, platformstate.WorkspaceChannelScope{WorkspaceSlug: *user.Slug}, "coach-dm")
			if e != nil {
				directoryFailure(w, e)
				return
			}
			if channel != nil {
				channelID = channel.MattermostChannelID
			}
		}
		var profile *string
		if user.Gateway != nil {
			profile = directoryString(user.Gateway.GatewayProfile)
		}
		managedBy := user.OpenClaw.ManagedBy
		if managedBy == "" {
			managedBy = "cowboy"
		}
		lifecycle := user.AccountLifecycle
		if lifecycle == nil {
			lifecycle = &platformstate.AccountLifecycle{Status: "active"}
		}
		status := ptrStringValue(summary.ProvisioningStatus)
		if status == "" {
			status = "unknown"
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"summary":          summary,
			"accountLifecycle": lifecycle,
			"usage": map[string]any{
				"brokerTotalTokens": summary.BrokerTotalTokens, "requestCount": summary.RequestCount,
				"costUsd": summary.CostUSD, "lastActive": summary.LastActive,
				"selfReportedTokens": nil, "selfReportedInteractions": nil,
			},
			"modelCredential": directoryCredential(cred),
			"byot":            map[string]any{"active": summary.ByotActive},
			"provisioning": map[string]any{
				"status": status, "slug": summary.Slug,
				"activatedAgents": user.Agents.ActivatedAgents, "provisionedAt": directoryISO(user.OpenClaw.ProvisionedAt),
			},
			"placement":  map[string]any{"managedBy": managedBy, "gatewayId": summary.GatewayID, "gatewayProfile": profile},
			"computer":   user.Home.Computer,
			"mattermost": map[string]any{"connected": summary.MattermostConnected, "userId": user.MattermostUserID, "username": summary.MattermostUsername, "channelId": channelID},
			"workspaces": workspaces, "usageLogs": history, "modelCosts": models, "createdAt": summary.CreatedAt,
		})
	}
}

func handleGetUserUsage(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		uid := r.PathValue("uid")
		days := parseIntQuery(r, "days", 30, 1, 365)
		user, err := deps.Store.Users.Get(ctx, uid)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if user == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "User not found"})
			return
		}
		slug := ptrStringValue(user.Slug)
		var totalTokens, totalCalls int64
		var totalCost float64
		if deps.UsageLedger != nil {
			sinceMs := deps.Now().AddDate(0, 0, -days).UnixMilli()
			if sum, sErr := deps.UsageLedger.ReadOwnerUsageSummary(ctx, uid, deps.Now().UnixMilli()); sErr == nil {
				totalTokens = sum.Lifetime.TotalTokens
				totalCalls = sum.Lifetime.RequestCount
				totalCost = sum.Lifetime.CostUsd
			}
			_ = sinceMs
		}
		workspaces := []map[string]any{}
		diagnostic := map[string]any{"kind": "no-slug", "message": "User has no workspace slug."}
		if slug != "" {
			workspaces = append(workspaces, map[string]any{
				"workspaceId": slug,
				"displayName": slug,
				"summary": map[string]any{
					"totalTokens":       totalTokens,
					"totalCostUsd":      totalCost,
					"totalInteractions": totalCalls,
					"lastUpdated":       nil,
					"modelCosts":        map[string]any{},
				},
				"sessions": []any{},
				"models":   []any{},
			})
			if totalTokens == 0 {
				diagnostic = map[string]any{"kind": "no-data", "message": "Workspace exists but no sessions logged yet."}
			} else {
				diagnostic = map[string]any{"kind": "ok", "message": nil}
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"uid":         uid,
			"workspaces":  workspaces,
			"diagnostic":  diagnostic,
			"generatedAt": deps.Now().UTC().Format(time.RFC3339Nano),
		})
	}
}

func handleGetUserPlacements(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		uid := r.PathValue("uid")
		user, err := deps.Store.Users.Get(ctx, uid)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if user == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "User not found"})
			return
		}
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit == 0 {
			limit = 50
		}
		receipts, more, err := deps.Store.Users.ListPlacementReceipts(ctx, uid, max(1, min(limit, 200)))
		if err != nil {
			writeClientError(w, 500, errInternalError, err.Error())
			return
		}
		for _, row := range receipts {
			row["id"], row["userSlug"] = row["receiptId"], row["builderSlug"]
			for _, k := range []string{"receiptId", "builderSlug", "schemaVersion", "entitlementTier", "requestedAt"} {
				delete(row, k)
			}
		}
		var lease map[string]any
		retry := false
		if l := user.ActivationLease; l != nil {
			lease = map[string]any{}
			for _, k := range []string{"leaseId", "generation", "status", "cause", "sizingTier", "targetGatewayId"} {
				lease[k] = l[k]
			}
			last, _ := l["lastError"].(map[string]any)
			lease["error"] = last["message"]
			if l["status"] == "failed" {
				target := asString(l["targetGatewayId"])
				retry = target == ""
				if !retry {
					root, err := deps.Store.Gateways.GetRoot(ctx, target)
					if err != nil {
						writeClientError(w, 500, errInternalError, err.Error())
						return
					}
					retry = root == nil
				}
			}
		}
		writeJSON(w, 200, map[string]any{"items": receipts, "hasMore": more, "lease": lease, "retryAvailable": retry, "generatedAt": deps.Now().UTC().Format(time.RFC3339Nano)})
	}
}

func handleGetUserAudit(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		uid := r.PathValue("uid")
		ops, err := deps.Store.Journal.ListOperationsForUID(r.Context(), uid, "", nil)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if ops == nil {
			ops = []platformstate.OperationRecord{}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"items":       ops,
			"generatedAt": deps.Now().UTC().Format(time.RFC3339Nano),
		})
	}
}

// Spend periods retain only the current bucket. Rebuild the last twelve from
// counted events independently of the requested day range. Aggregate all
// matching calls by UTC day and model, limiting only the recent-call sample.
func handleGetUserBrokerDiagnostics(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		days := parseIntQuery(r, "days", 14, 1, 30)
		now := deps.Now().UnixMilli()
		since := now - (time.Duration(days) * 24 * time.Hour).Milliseconds()
		const window = usageledger.ModelBrokerUsageWindowMs
		first := usageledger.UsageWindowStartMs(now) - 11*window
		table := pgx.Identifier{deps.Store.Schema(), "model_broker_usage_events"}.Sanitize()
		var result json.RawMessage
		err := deps.Store.Pool().QueryRow(r.Context(), `WITH windows AS (
 SELECT created_at / $5::bigint * $5 AS "windowStartMs", count(*) AS "requestCount",
        coalesce(sum((event->>'totalTokens')::bigint),0) AS "totalTokens",
        coalesce(sum((event->>'costUsd')::numeric),0) AS "costUsd"
 FROM `+table+`
 WHERE owner_key=$1 AND created_at BETWEEN $4 AND $2
   AND event->'countsTowardSpendWindow' IS DISTINCT FROM 'false'::jsonb
 GROUP BY 1
), events AS NOT MATERIALIZED (
 SELECT created_at, seq, coalesce(event->>'model','unknown') AS model,
        coalesce((event->>'totalTokens')::bigint,0) AS tokens,
        coalesce((event->>'costUsd')::numeric,0) AS cost,
        event->'costBreakdown' AS breakdown, event->'usage' AS usage,
        event->'degraded' = 'true'::jsonb AS degraded,
        CASE WHEN jsonb_typeof(event->'brokerTokenSecretName')='string'
             THEN event->>'brokerTokenSecretName' END AS "brokerTokenSecretName"
 FROM `+table+`
 WHERE owner_key=$1 AND created_at BETWEEN $3 AND $2
), days AS (
 SELECT to_char(to_timestamp(created_at/1000.0) AT TIME ZONE 'UTC','YYYY-MM-DD') AS date,
        model, count(*) AS requests, sum(tokens) AS tokens, sum(cost) AS cost,
        sum((breakdown->>'input')::numeric) AS input_cost,
        sum((breakdown->>'output')::numeric) AS output_cost,
        sum((breakdown->>'cacheRead')::numeric) AS read_cost,
        coalesce(sum((breakdown->>'cacheWrite')::numeric),0) AS write_cost
 FROM events GROUP BY 1,2
), recent AS (
 SELECT created_at AS at, seq, model, cost AS "costUsd", coalesce(degraded,false) AS degraded,
        "brokerTokenSecretName",
        coalesce((usage->>'inputTokens')::bigint,0) AS "inputTokens",
        coalesce((usage->>'outputTokens')::bigint,0) AS "outputTokens",
        coalesce((usage->>'cacheCreationInputTokens')::bigint,0) AS "cacheWriteTokens",
        coalesce((usage->>'cacheReadInputTokens')::bigint,0) AS "cacheReadTokens"
 FROM events ORDER BY created_at DESC,seq DESC LIMIT 25
)
SELECT json_build_object(
 'windows', coalesce((SELECT json_agg(w ORDER BY "windowStartMs" DESC) FROM windows w),'[]'),
 'days', coalesce(json_agg(json_build_object(
    'date', date, 'model', model, 'requestCount', requests,
    'totalTokens', tokens, 'costUsd', cost, 'cacheWriteUsd', write_cost) ORDER BY date,model),'[]'),
 'decomposition', json_build_object(
    'input', coalesce(sum(input_cost),0), 'output', coalesce(sum(output_cost),0),
    'cacheRead', coalesce(sum(read_cost),0), 'cacheWrite', coalesce(sum(write_cost),0)),
 'recentCalls', coalesce((SELECT json_agg(to_jsonb(c) - 'seq' ORDER BY c.at DESC,c.seq DESC) FROM recent c),'[]'))
FROM days`, r.PathValue("uid"), now, since, first, window).Scan(&result)
		if err != nil {
			directoryFailure(w, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	}
}

func handleUserBySlug(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := r.PathValue("slug")
		user, err := deps.Store.Users.FindBySlug(r.Context(), slug)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if user == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "user not found", "slug": slug})
			return
		}
		var gwID any
		if user.Gateway != nil && user.Gateway.GatewayID != "" {
			gwID = user.Gateway.GatewayID
		}
		writeJSON(w, http.StatusOK, map[string]any{"uid": user.UID, "currentGatewayId": gwID})
	}
}

func handleMigrateUser(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		uid := r.PathValue("uid")
		body, err := decodeJSONObjectBody(r)
		if err != nil {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		if _, ok := body["sourceTransfer"]; ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "sourceTransfer is not supported; no move was queued"})
			return
		}
		toGw, _ := body["to"].(string)
		if toGw == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing target gateway", "required": []string{"to"}})
			return
		}
		inFlightOps, _ := deps.Store.Journal.ListOperationsForUID(ctx, uid, "migrate-user", []string{"pending", "running"})
		if len(inFlightOps) > 0 {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":       "a migration for this user is already pending or running",
				"operationId": inFlightOps[0].ID,
				"uid":         uid,
			})
			return
		}
		root, err := deps.Store.Gateways.GetRoot(ctx, toGw)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if root == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "target gateway not registered", "gatewayId": toGw})
			return
		}
		rt, _ := deps.Store.FleetRegistry.Get(ctx, toGw)
		hbSt := "unknown"
		if rt != nil {
			if s := asString(rt.Heartbeat["status"]); s != "" {
				hbSt = s
			}
		}
		if hbSt != "ready" {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "target gateway not ready", "gatewayId": toGw, "status": hbSt})
			return
		}
		user, _ := deps.Store.Users.Get(ctx, uid)
		var fromGw string
		var slug string
		if user != nil {
			if user.Gateway != nil {
				fromGw = user.Gateway.GatewayID
			}
			slug = ptrStringValue(user.Slug)
		}
		if fromGw == toGw {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "user is already mounted on the target gateway", "uid": uid, "gatewayId": toGw})
			return
		}
		actorUID := "unknown"
		if actor, ok := ActorFromRequest(r); ok && actor.UID != "" {
			actorUID = actor.UID
		}
		mut := map[string]any{"kind": "migrate-user", "uid": uid, "toGatewayId": toGw}
		if fromGw != "" {
			mut["fromGatewayId"] = fromGw
		}
		// The prepared operation ID changes on a successful retry. Record it
		// as observed state, not as part of the caller's mutation fingerprint.
		before := map[string]any{"gatewayId": fromGw}
		if user != nil && user.Fences.PendingNativeSchedulerRetirement != nil && root.GatewayClass == "isolated" {
			before["managedBy"] = user.OpenClaw.ManagedBy
			before["retryOf"] = asString(rebuildMap(user.Home.HomeMigration["preparedFor"])["operatorMoveId"])
		}
		input := MutationInput{
			Req:             r,
			What:            "migrate user",
			Why:             adminFleetRequestReason,
			Target:          map[string]any{"uid": uid, "gatewayId": toGw},
			PreActionStatus: before,
			Mutation:        mut,
		}
		enqueue := func(dry bool) (string, error) {
			var opID string
			err := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.migrate-user", ReadOnly: dry}, func(tx *platformstate.Store) error {
				owner, err := tx.Users.Get(ctx, uid)
				if err != nil {
					return err
				}
				if migrationOwnerChanged(user, owner) || fromGw == "" || slug == "" || owner.OpenClaw.Status != "complete" {
					return leaseConflict("migration owner changed")
				}
				if err := (placementRequest{uid: uid, slug: slug}).eligible(owner); err != nil {
					return err
				}
				source, err := tx.Gateways.GetRoot(ctx, fromGw)
				if err != nil {
					return err
				}
				target, err := tx.Gateways.GetRoot(ctx, toGw)
				if err != nil {
					return err
				}
				if source == nil || target == nil || migrationTargetChanged(root, target) || target.DesiredStatus != "running" || source.DesiredStatus != "running" && source.DesiredStatus != "draining" {
					return leaseConflict("migration endpoints changed")
				}
				for _, r := range []*platformstate.GatewayRoot{source, target} {
					if r.RuntimeRestartFence != nil || r.RetirementClaim != nil || r.LiveRelease == nil || *r.LiveRelease != r.DesiredRelease || effectiveShard(r.AgentStoreShardID) != effectiveShard(owner.AgentStoreShardID) {
						return leaseConflict("migration release or store cell changed")
					}
					if r.GatewayClass == "isolated" {
						if ptrStringValue(r.OwnerUID) != uid || r.Allocation == nil || r.Allocation.ClaimedByUID != uid || ptrStringValue(r.BuilderSlug) != slug {
							return &HTTPRefusalError{Status: 400, Body: map[string]any{"code": "migration-target-not-own-isolated-gateway", "gatewayId": r.GatewayID, "error": "manual migration target must be a shared gateway or the user's own isolated gateway"}}
						}
						if r.Allocation.EphemeralHomeGiB != nil {
							return leaseConflict("diskless home requires a placement migration")
						}
						// Shared can release the original operator hold after rollback.
						// Only the verified rebind path below can reacquire it.
						rebind := r == target && owner.Fences.PendingNativeSchedulerRetirement != nil && owner.OpenClaw.ManagedBy == "cowboy"
						if (owner.OpenClaw.ManagedBy != "operator" && !rebind) || !strings.HasPrefix(r.Allocation.LeaseID, "operator-") || len(owner.ActivationLease) > 0 && (owner.ActivationLease["status"] != "parked" || owner.ActivationLease["pendingDemand"] != nil) {
							return leaseConflict("active lease requires a placement migration")
						}
					}
				}
				if target.GatewayClass == "isolated" && source.GatewayClass != "shared" {
					return leaseConflict("isolated target requires a shared source")
				}
				if target.GatewayClass == "shared" {
					if err := (placementRequest{uid: uid, slug: slug, id: toGw, expected: 9007199254740991}).checkLoad(ctx, tx, target, deps.Now().UnixMilli()); err != nil {
						return err
					}
				}
				rows, err := tx.Gateways.ListAssignmentsForUID(ctx, uid)
				if err != nil {
					return err
				}
				if len(rows) != 1 || rows[0].GatewayID != fromGw || rows[0].State != "serving" || rows[0].Slug != slug || rows[0].SharedSurgeForwardRecovery != nil {
					return leaseConflict("migration source assignment changed")
				}
				ops, err := tx.Journal.ListOperationsForUID(ctx, uid, "migrate-user", []string{"pending", "running"})
				if err != nil {
					return err
				}
				if len(ops) > 0 {
					return leaseConflict("customer already has an active migration")
				}
				if owner.Fences.PendingNativeSchedulerRetirement != nil && target.GatewayClass == "isolated" {
					opID, err = retryOperatorRebind(ctx, tx, *owner, *source, *target, rows[0].Epoch, actorUID, deps.Now().UnixMilli(), dry)
					return err
				}
				if dry {
					return nil
				}
				opInput := map[string]any{"uid": uid, "userSlug": slug, "fromGatewayId": fromGw, "toGatewayId": toGw}
				opID, err = tx.Journal.EnqueueOperation(ctx, map[string]any{"kind": "migrate-user", "status": "pending", "origin": "operator", "createdBy": actorUID, "createdAt": deps.Now().UnixMilli(), "inputUid": uid, "gatewayId": toGw, "input": opInput, "steps": []any{}})
				return err
			})
			return opID, err
		}
		respondMutationOutcome(w, r, deps.Auditor, input, http.StatusAccepted, func() (bool, int, any, error) { _, err := enqueue(true); return false, 0, nil, err }, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			id, err := enqueue(false)
			return map[string]any{"operationId": id}, MutationClassification{}, err
		})
	}
}

func migrationOwnerChanged(before, current *platformstate.PlatformUserRecord) bool {
	if before == nil || current == nil || before.Gateway == nil || current.Gateway == nil {
		return true
	}
	return before.Gateway.GatewayID != current.Gateway.GatewayID ||
		ptrStringValue(before.Slug) != ptrStringValue(current.Slug) ||
		before.Admitted != current.Admitted ||
		before.Provisioning.Status != current.Provisioning.Status ||
		before.OpenClaw.Status != current.OpenClaw.Status ||
		before.OpenClaw.ManagedBy != current.OpenClaw.ManagedBy ||
		effectiveShard(before.AgentStoreShardID) != effectiveShard(current.AgentStoreShardID) ||
		!reflect.DeepEqual(before.AccountLifecycle, current.AccountLifecycle) ||
		!reflect.DeepEqual(before.Fences, current.Fences) ||
		!reflect.DeepEqual(before.Home.HomeMigration, current.Home.HomeMigration)
}

func migrationTargetChanged(before, current *platformstate.GatewayRoot) bool {
	if before == nil || current == nil {
		return true
	}
	return before.GatewayClass != current.GatewayClass ||
		before.DesiredStatus != current.DesiredStatus ||
		before.DesiredRelease != current.DesiredRelease ||
		!reflect.DeepEqual(before.LiveRelease, current.LiveRelease) ||
		effectiveShard(before.AgentStoreShardID) != effectiveShard(current.AgentStoreShardID) ||
		ptrStringValue(before.OwnerUID) != ptrStringValue(current.OwnerUID) ||
		ptrStringValue(before.BuilderSlug) != ptrStringValue(current.BuilderSlug) ||
		!reflect.DeepEqual(before.RuntimeRestartFence, current.RuntimeRestartFence) ||
		!reflect.DeepEqual(before.RetirementClaim, current.RetirementClaim) ||
		!reflect.DeepEqual(before.Allocation, current.Allocation)
}

func handleUnassignUser(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		uid := r.PathValue("uid")
		userBefore, err := deps.Store.Users.Get(ctx, uid)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		var preGw any
		if userBefore != nil && userBefore.Gateway != nil {
			preGw = userBefore.Gateway.GatewayID
		}
		input := MutationInput{
			Req:             r,
			What:            "unassign user from gateway",
			Why:             adminFleetRequestReason,
			Target:          map[string]any{"uid": uid},
			PreActionStatus: map[string]any{"gatewayId": preGw},
			Mutation:        map[string]any{"kind": "unassign-user", "uid": uid},
		}
		respondMutationOutcome(w, r, deps.Auditor, input, http.StatusOK, nil, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			var unassignedFrom string
			txErr := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.fleet.unassignCustomer"}, func(tx *platformstate.Store) error {
				u, gErr := tx.Users.Get(ctx, uid)
				if gErr != nil {
					return gErr
				}
				if u == nil {
					return &HTTPRefusalError{Status: http.StatusNotFound, Body: map[string]any{"error": errUserNotFound, "uid": uid}}
				}
				if u.Gateway == nil || u.Gateway.GatewayID == "" {
					return &HTTPRefusalError{Status: http.StatusConflict, Body: map[string]any{"error": "user is already unassigned", "uid": uid}}
				}
				inFlight, _ := tx.Journal.ListOperationsForUID(ctx, uid, "migrate-user", []string{"pending", "running"})
				if len(inFlight) > 0 {
					return &HTTPRefusalError{Status: http.StatusConflict, Body: map[string]any{
						"error":       "a migration for this user is pending or running — let it finish or fail before unassigning",
						"operationId": inFlight[0].ID, "uid": uid,
					}}
				}
				if err := unsettledRestoreRefusal(u); err != nil {
					return err
				}
				curGw := u.Gateway.GatewayID
				assign, _ := tx.Gateways.GetAssignment(ctx, curGw, uid)
				if assign != nil && assign.State != "serving" {
					return &HTTPRefusalError{Status: http.StatusConflict, Body: map[string]any{
						"error": fmt.Sprintf("user is mid-migration (roster state %s) — cannot unassign until the migration settles", assign.State),
						"uid":   uid, "state": assign.State,
					}}
				}
				_ = tx.Gateways.DeleteAssignment(ctx, curGw, uid, nil)
				if err := tx.Users.SetGatewayMirror(ctx, uid, platformstate.Clear, nil); err != nil {
					return err
				}
				unassignedFrom = curGw
				return nil
			})
			if txErr != nil {
				return nil, MutationClassification{Outcome: "failed", Error: txErr.Error()}, txErr
			}
			return map[string]any{"uid": uid, "unassignedFrom": unassignedFrom}, MutationClassification{Outcome: "completed"}, nil
		})
	}
}

func handlePatchUserPlacement(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		uid := r.PathValue("uid")
		body, err := decodeJSONObjectBody(r)
		if err != nil {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		managedBy, _ := body["managedBy"].(string)
		gwRaw, hasGw := body["gatewayId"]
		park := managedBy == "operator" && hasGw && gwRaw == nil
		release := managedBy == "cowboy" && !hasGw
		if !park && !release {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "choose operator with gatewayId=null to park, or cowboy to release"})
			return
		}
		expectedRaw, hasExpected := body["expectedGatewayId"]
		expected, _ := expectedRaw.(string)
		if hasExpected && (!release || expected == "") {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "expectedGatewayId names the shared gateway a user is released on, and only with cowboy"})
			return
		}
		what := "release user to the fleet controller"
		kind := "place-user"
		if park {
			what = "park user"
			kind = "park-user"
		}
		input := MutationInput{
			Req:             r,
			What:            what,
			Why:             adminFleetRequestReason,
			Target:          map[string]any{"uid": uid},
			PreActionStatus: map[string]any{},
			Mutation:        map[string]any{"kind": kind, "uid": uid},
		}
		respondMutationOutcome(w, r, deps.Auditor, input, http.StatusOK, nil, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			txErr := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.fleet.customerPlacement"}, func(tx *platformstate.Store) error {
				u, gErr := tx.Users.Get(ctx, uid)
				if gErr != nil {
					return gErr
				}
				if u == nil {
					return &HTTPRefusalError{Status: http.StatusNotFound, Body: map[string]any{"error": errUserNotFound, "uid": uid}}
				}
				if release {
					if hasExpected {
						if err := holdReleaseBlocker(ctx, tx, u, expected); err != nil {
							return err
						}
					}
					return tx.Users.Patch(ctx, uid, map[string]any{"openclaw": map[string]any{"managedBy": "cowboy"}}, nil)
				}
				moving, err := tx.Journal.ListOperationsForUID(ctx, uid, "migrate-user", []string{"pending", "running"})
				if err != nil {
					return err
				}
				if len(moving) > 0 {
					return sharedRefusal("migration-in-flight", "migration "+moving[0].ID+" is "+moving[0].Status+" for this user")
				}
				if err := unsettledRestoreRefusal(u); err != nil {
					return err
				}
				if err := tx.Users.Patch(ctx, uid, map[string]any{"openclaw": map[string]any{"managedBy": "operator"}}, nil); err != nil {
					return err
				}
				return tx.Users.SetGatewayMirror(ctx, uid, platformstate.Clear, nil)
			})
			if txErr != nil {
				return nil, MutationClassification{Outcome: "failed", Error: txErr.Error()}, txErr
			}
			if park {
				return map[string]any{"uid": uid, "parked": true, "managedBy": "operator"}, MutationClassification{Outcome: "completed"}, nil
			}
			return map[string]any{"uid": uid, "managedBy": "cowboy"}, MutationClassification{Outcome: "completed"}, nil
		})
	}
}

func unsettledRestoreRefusal(u *platformstate.PlatformUserRecord) error {
	if u.Fences.RestoreFence == nil {
		return nil
	}
	return sharedRefusal("restore-in-progress", "a restore for this user has not settled, so their gateway cannot be cleared. Let it finish, or if a schedule restore retry left the fence, confirm its result and call schedule-restore/release")
}

func holdReleaseBlocker(ctx context.Context, tx *platformstate.Store, u *platformstate.PlatformUserRecord, expected string) error {
	current := "no gateway"
	if u.Gateway != nil && u.Gateway.GatewayID != "" {
		current = u.Gateway.GatewayID
	}
	if current != expected {
		return sharedRefusal("assignment-changed", "user is on "+current+", not "+expected)
	}
	root, err := tx.Gateways.GetRoot(ctx, expected)
	if err != nil {
		return err
	}
	if root == nil || root.GatewayClass != "shared" {
		return sharedRefusal("assignment-changed", "not on a shared gateway")
	}
	assignment, err := tx.Gateways.GetAssignment(ctx, expected, u.UID)
	if err != nil {
		return err
	}
	if assignment == nil || assignment.State != "serving" {
		state := "missing"
		if assignment != nil {
			state = assignment.State
		}
		return sharedRefusal("assignment-changed", "assignment is "+state)
	}
	active, err := tx.Journal.ListOperationsForUID(ctx, u.UID, "", []string{"pending", "running"})
	if err != nil {
		return err
	}
	if len(active) > 0 {
		return sharedRefusal("assignment-changed", "operation "+active[0].ID+" is "+active[0].Status)
	}
	return nil
}

// CheckNewAccountName is also called inside the admission transaction, since
// another operator may reserve the workspace after the CLI preview.
func CheckNewAccountName(ctx context.Context, store *platformstate.Store, name string) error {
	ws, err := store.Workspaces.Get(ctx, name)
	if err != nil {
		return err
	}
	user, err := store.Users.FindBySlug(ctx, name)
	if err != nil {
		return err
	}
	if ws != nil || user != nil {
		return &HTTPRefusalError{Status: http.StatusConflict, Body: map[string]any{"error": "the name " + name + " is already taken"}}
	}
	return nil
}

func handleCreateUserAccount(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := decodeJSONObjectBody(r)
		if err != nil {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		name, _ := body["name"].(string)
		email, _ := body["email"].(string)
		email = strings.ToLower(strings.TrimSpace(email))
		if !platformstate.ValidUsername(name) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid name"})
			return
		}
		if !isValidEmailAddress(email) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid email address"})
			return
		}
		if deps.CreateUserAccount == nil {
			writeJSON(w, http.StatusNotImplemented, map[string]any{"error": "this platform has no user account backend configured"})
			return
		}
		if err := CheckNewAccountName(r.Context(), deps.Store, name); err != nil {
			if !RespondAuditOrRefusalError(w, err) {
				writeJSON(w, 500, map[string]any{"error": errInternalError})
			}
			return
		}
		input := MutationInput{
			Req:             r,
			What:            "add user",
			Why:             "operator added a user",
			Target:          map[string]any{"name": name},
			PreActionStatus: map[string]any{},
			Mutation:        map[string]any{"kind": "add-user", "name": name},
		}
		respondMutationOutcome(w, r, deps.Auditor, input, http.StatusCreated, nil, func(claim AuditClaim) (map[string]any, MutationClassification, error) {
			uid := randomBytesHex(14)
			err := deps.CreateUserAccount(r.Context(), uid, name, email)
			if err != nil {
				return nil, MutationClassification{Outcome: "failed", Error: err.Error()}, err
			}
			return map[string]any{"userId": uid, "operationId": claim.AuditID}, MutationClassification{Outcome: "completed"}, nil
		})
	}
}

func handleDeleteUser(deps *ServerDeps) http.HandlerFunc {
	return scheduleUserDeletion(deps)
}

func handleProvisioningGetUser(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if deps.ProvisioningClient == nil {
			writeJSON(w, http.StatusNotImplemented, map[string]any{"code": "unavailable", "error": "this fleet controller has no provisioning service configured"})
			return
		}
		uid := r.PathValue("uid")
		if !isValidAddressableID(uid) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"code": "invalid-request", "error": "an empty or dot-segment uid cannot name a URL path segment"})
			return
		}
		prov, err := deps.ProvisioningClient.GetProvisioning(r.Context(), uid)
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"code": "unavailable", "error": err.Error()})
			return
		}
		if prov == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"code": "not-found", "error": "the provisioning service does not manage this user", "uid": uid})
			return
		}
		events, _ := deps.ProvisioningClient.GetProvisioningEvents(r.Context(), uid)
		if events == nil {
			events = []any{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"provisioning": prov, "events": events})
	}
}

func handleProvisioningRetryUser(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if deps.ProvisioningClient == nil {
			writeJSON(w, http.StatusNotImplemented, map[string]any{"code": "unavailable", "error": "this fleet controller has no provisioning service configured"})
			return
		}
		uid := r.PathValue("uid")
		if !isValidAddressableID(uid) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"code": "invalid-request", "error": "an empty or dot-segment uid cannot name a URL path segment"})
			return
		}
		body, _ := decodeJSONObjectBody(r)
		var expectedAttempts *int
		if raw, exists := body["expectedAttempts"]; exists {
			n, ok := parseJSONNumberInt64(raw)
			if !ok || n < 0 {
				writeJSON(w, http.StatusBadRequest, map[string]any{"code": "invalid-request", "error": "expectedAttempts must be a non-negative integer"})
				return
			}
			v := int(n)
			expectedAttempts = &v
		}
		input := MutationInput{
			Req:             r,
			What:            "retry user provisioning",
			Why:             "operator asked the provisioning service to retry now",
			Target:          map[string]any{"uid": uid},
			PreActionStatus: map[string]any{},
			Mutation:        map[string]any{"kind": "retry-user-provisioning", "uid": uid},
		}
		respondMutationOutcome(w, r, deps.Auditor, input, http.StatusAccepted, nil, func(claim AuditClaim) (map[string]any, MutationClassification, error) {
			res, err := deps.ProvisioningClient.RetryProvisioning(r.Context(), uid, expectedAttempts, claim.ExternalIdempotencyKey)
			if err != nil {
				return nil, MutationClassification{Outcome: "failed", Error: err.Error()}, err
			}
			return res, MutationClassification{Outcome: "completed"}, nil
		})
	}
}

func handleProvisioningList(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if deps.ProvisioningClient == nil {
			writeJSON(w, http.StatusNotImplemented, map[string]any{"code": "unavailable", "error": "this fleet controller has no provisioning service configured"})
			return
		}
		q := map[string]string{}
		for _, k := range []string{"ready", "reason", "workState", "limit", "pageToken"} {
			if v := r.URL.Query().Get(k); v != "" {
				q[k] = v
			}
		}
		listed, err := deps.ProvisioningClient.ListProvisionings(r.Context(), q)
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"code": "unavailable", "error": err.Error()})
			return
		}
		if listed == nil {
			listed = map[string]any{}
		}
		if listed["specWriteFailures"] == nil {
			listed["specWriteFailures"] = []any{}
		}
		if listed["mirrorRefusals"] == nil {
			listed["mirrorRefusals"] = []any{}
		}
		writeJSON(w, http.StatusOK, listed)
	}
}

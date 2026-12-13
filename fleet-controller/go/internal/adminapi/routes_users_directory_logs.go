package adminapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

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

func summarizeUser(u platformstate.PlatformUserRecord, acc *platformstate.UserAccountRecord, summary *usageledger.OwnerUsageSummary) map[string]any {
	slug := ptrStringValue(u.Slug)
	var email string
	if acc != nil {
		email = acc.Email
	}
	var gatewayID any
	if u.Gateway != nil && u.Gateway.GatewayID != "" {
		gatewayID = u.Gateway.GatewayID
	}
	provStatus := u.OpenClaw.Status
	if provStatus == "" {
		provStatus = u.Provisioning.Status
	}
	if provStatus == "" {
		provStatus = "unknown"
	}
	var totalTokens int64
	var reqCount int64
	var costUSD float64
	if summary != nil {
		totalTokens = summary.Lifetime.TotalTokens
		reqCount = summary.Lifetime.RequestCount
		costUSD = summary.Lifetime.CostUsd
	}
	return map[string]any{
		"uid":                 u.UID,
		"slug":                slug,
		"email":               email,
		"role":                u.Role,
		"admitted":            u.Admitted,
		"gatewayId":           gatewayID,
		"provisioningStatus":  provStatus,
		"mattermostConnected": u.MattermostUserID != nil && *u.MattermostUserID != "",
		"brokerTotalTokens":   totalTokens,
		"requestCount":        reqCount,
		"costUsd":             costUSD,
		"createdAt":           u.CreatedAt,
		"spend":               map[string]any{"needsAttention": false},
	}
}

func handleListUsers(deps *ServerDeps) http.HandlerFunc {
	validThrottle := map[string]bool{"all": true, "throttled": true, "ok": true, "warning": true}
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		pageSize := parseIntQuery(r, "pageSize", 25, 1, 100)
		cursor := r.URL.Query().Get("cursor")
		throttle := r.URL.Query().Get("throttle")
		if throttle == "" {
			throttle = "all"
		}
		if !validThrottle[throttle] {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Unknown throttle filter"})
			return
		}
		search := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("search")))

		users, err := deps.Store.Users.ListAll(ctx)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		accs, err := deps.Store.UserAccounts.ListAll(ctx)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		accMap := make(map[string]platformstate.UserAccountRecord, len(accs))
		for _, a := range accs {
			accMap[a.UID] = a
		}

		sort.Slice(users, func(i, j int) bool { return users[i].UID < users[j].UID })
		var items []map[string]any
		pastCursor := cursor == ""
		for _, u := range users {
			if !pastCursor {
				if u.UID == cursor {
					pastCursor = true
				}
				continue
			}
			var accPtr *platformstate.UserAccountRecord
			if a, ok := accMap[u.UID]; ok {
				cp := a
				accPtr = &cp
			}
			var sum *usageledger.OwnerUsageSummary
			if deps.UsageLedger != nil {
				if s, sErr := deps.UsageLedger.ReadOwnerUsageSummary(ctx, u.UID, deps.Now().UnixMilli()); sErr == nil {
					sum = &s
				}
			}
			summary := summarizeUser(u, accPtr, sum)
			if search != "" {
				hay := strings.ToLower(u.UID + " " + ptrStringValue(u.Slug) + " " + asString(summary["email"]))
				if !strings.Contains(hay, search) {
					continue
				}
			}
			items = append(items, summary)
			if len(items) > pageSize {
				break
			}
		}
		if !pastCursor && cursor != "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Unknown cursor"})
			return
		}
		hasMore := len(items) > pageSize
		if hasMore {
			items = items[:pageSize]
		}
		var nextCursor any
		if hasMore && len(items) > 0 {
			nextCursor = items[len(items)-1]["uid"]
		}
		if items == nil {
			items = []map[string]any{}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"items":       items,
			"nextCursor":  nextCursor,
			"hasMore":     hasMore,
			"total":       len(users),
			"generatedAt": deps.Now().UTC().Format(time.RFC3339Nano),
		})
	}
}

func handleUsersStats(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		users, err := deps.Store.Users.ListAll(ctx)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		incomplete := 0
		var totalCost float64
		for _, u := range users {
			st := u.OpenClaw.Status
			if st == "" {
				st = u.Provisioning.Status
			}
			if st != "complete" {
				incomplete++
			}
			if deps.UsageLedger != nil {
				if s, sErr := deps.UsageLedger.ReadOwnerUsageSummary(ctx, u.UID, deps.Now().UnixMilli()); sErr == nil {
					totalCost += s.Lifetime.CostUsd
				}
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"totalUsers":             len(users),
			"incompleteProvisioning": incomplete,
			"totalCostUsd":           float64(int64(totalCost*100+0.5)) / 100.0,
			"needsAttention":         0,
			"generatedAt":            deps.Now().UTC().Format(time.RFC3339Nano),
		})
	}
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
		acc, _ := deps.Store.UserAccounts.Get(ctx, uid)
		var sum *usageledger.OwnerUsageSummary
		if deps.UsageLedger != nil {
			if s, sErr := deps.UsageLedger.ReadOwnerUsageSummary(ctx, uid, deps.Now().UnixMilli()); sErr == nil {
				sum = &s
			}
		}
		cred, _ := deps.Store.Secrets.GetModelCredential(ctx, uid)
		credActive := cred != nil && cred.Active
		workspaces, _ := deps.Store.Workspaces.ListByOwner(ctx, uid)
		summary := summarizeUser(*user, acc, sum)

		var gatewayOut any
		if user.Gateway != nil {
			gatewayOut = user.Gateway
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"summary":          summary,
			"accountLifecycle": user.AccountLifecycle,
			"usage": map[string]any{
				"brokerTotalTokens":        summary["brokerTotalTokens"],
				"requestCount":             summary["requestCount"],
				"costUsd":                  summary["costUsd"],
				"lastActive":               nil,
				"selfReportedTokens":       0,
				"selfReportedInteractions": 0,
			},
			"modelCredential": cred,
			"byot":            map[string]any{"active": credActive},
			"provisioning": map[string]any{
				"status":          summary["provisioningStatus"],
				"slug":            ptrStringValue(user.Slug),
				"activatedAgents": user.Agents.ActivatedAgents,
				"provisionedAt":   user.OpenClaw.ProvisionedAt,
			},
			"placement": map[string]any{
				"gateway":         gatewayOut,
				"activationLease": user.ActivationLease,
			},
			"computer":   user.Home.Computer,
			"mattermost": map[string]any{"connected": user.MattermostUserID != nil, "userId": user.MattermostUserID},
			"workspaces": workspaces,
			"usageLogs":  []any{},
			"modelCosts": map[string]any{},
			"createdAt":  user.CreatedAt,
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
		writeJSON(w, http.StatusOK, map[string]any{
			"items":          []any{},
			"hasMore":        false,
			"lease":          user.ActivationLease,
			"retryAvailable": false,
			"generatedAt":    deps.Now().UTC().Format(time.RFC3339Nano),
		})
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

func handleGetUserBrokerDiagnostics(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		uid := r.PathValue("uid")
		days := parseIntQuery(r, "days", 14, 1, 30)
		windows := []any{}
		if deps.UsageLedger != nil {
			sinceMs := deps.Now().AddDate(0, 0, -days).UnixMilli()
			if sum, err := deps.UsageLedger.ReadOwnerUsageSummary(r.Context(), uid, sinceMs); err == nil {
				windows = append(windows, sum)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"windows": windows})
	}
}

func handleListUserArchives(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"archives":    []any{},
			"summary":     map[string]any{"archiveCount": 0, "totalCostUsd": 0, "totalTokens": 0, "requestCount": 0},
			"generatedAt": deps.Now().UTC().Format(time.RFC3339Nano),
		})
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

func handleFirstPlacement(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		uid := r.PathValue("uid")
		body, err := decodeJSONObjectBody(r)
		if err != nil {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		gwID, _ := body["gatewayId"].(string)
		slug, _ := body["slug"].(string)
		capVal, okCap := parseJSONNumberInt64(body["expectedTargetUsersAtMost"])
		if gwID == "" || slug == "" || !okCap || capVal < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "gatewayId, slug, and a nonnegative expectedTargetUsersAtMost are required"})
			return
		}
		input := MutationInput{
			Req:             r,
			What:            "place a user on their first gateway",
			Why:             adminFleetRequestReason,
			Target:          map[string]any{"uid": uid, "gatewayId": gwID},
			PreActionStatus: map[string]any{"gatewayId": nil},
			Mutation:        map[string]any{"kind": "first-placement", "uid": uid, "slug": slug, "gatewayId": gwID, "expectedTargetUsersAtMost": capVal},
		}
		respondMutationOutcome(w, r, deps.Auditor, input, http.StatusAccepted, nil, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			atMs := deps.Now().UnixMilli()
			var outcome string
			txErr := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.fleet.firstPlacement"}, func(tx *platformstate.Store) error {
				u, gErr := tx.Users.Get(ctx, uid)
				if gErr != nil {
					return gErr
				}
				if u == nil {
					return &HTTPRefusalError{Status: http.StatusNotFound, Body: map[string]any{"code": "not-found", "reasonCode": "user-not-found", "reason": errUserNotFound}}
				}
				root, rErr := tx.Gateways.GetRoot(ctx, gwID)
				if rErr != nil {
					return rErr
				}
				if root == nil {
					return &HTTPRefusalError{Status: http.StatusNotFound, Body: map[string]any{"code": "not-found", "reasonCode": "gateway-not-found", "reason": errGwNotFound}}
				}
				if u.Gateway != nil && u.Gateway.GatewayID != "" {
					if u.Gateway.GatewayID == gwID {
						outcome = "already-assigned"
						return nil
					}
					return &HTTPRefusalError{Status: http.StatusConflict, Body: map[string]any{"code": "precondition-failed", "reasonCode": "already-placed", "reason": "user already assigned"}}
				}
				assigned, _ := tx.Gateways.ListAssignments(ctx, gwID, int(capVal)+2)
				if int64(len(assigned)) > capVal {
					return &HTTPRefusalError{Status: http.StatusConflict, Body: map[string]any{"code": "precondition-failed", "reasonCode": "capacity-exceeded", "reason": "gateway above cap"}}
				}
				if err := tx.Gateways.PutAssignment(ctx, platformstate.GatewayAssignment{
					GatewayID: gwID, UID: uid, Slug: slug, Source: "first-placement", State: "serving", Epoch: 1, CreatedAt: atMs, UpdatedAt: atMs,
				}); err != nil {
					return err
				}
				if err := tx.Users.SetGatewayMirror(ctx, uid, map[string]any{
					"gatewayId": gwID, "gatewayAssignedAt": atMs, "gatewayProfile": "shared", "controlUiEnabled": false,
				}, nil); err != nil {
					return err
				}
				outcome = "assigned"
				return nil
			})
			if txErr != nil {
				return nil, MutationClassification{Outcome: "failed", Error: txErr.Error()}, txErr
			}
			return map[string]any{"uid": uid, "gatewayId": gwID, "outcome": outcome}, MutationClassification{Outcome: "completed"}, nil
		})
	}
}

func handleAssignUser(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		uid := r.PathValue("uid")
		body, err := decodeJSONObjectBody(r)
		if err != nil {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		targetGwID, _ := body["gatewayId"].(string)
		if targetGwID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing gatewayId in body"})
			return
		}
		user, err := deps.Store.Users.Get(ctx, uid)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if user == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": errUserNotFound, "uid": uid})
			return
		}
		root, err := deps.Store.Gateways.GetRoot(ctx, targetGwID)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if root == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": errGwNotFound, "gatewayId": targetGwID})
			return
		}
		var curGw any
		repair := false
		if user.Gateway != nil && user.Gateway.GatewayID != "" {
			curGw = user.Gateway.GatewayID
			if user.Gateway.GatewayID == targetGwID {
				repair = true
			}
		}
		statusCode := http.StatusAccepted
		if repair {
			statusCode = http.StatusOK
		}
		input := MutationInput{
			Req:             r,
			What:            "assign user to gateway",
			Why:             adminFleetRequestReason,
			Target:          map[string]any{"uid": uid, "gatewayId": targetGwID},
			PreActionStatus: map[string]any{"gatewayId": curGw},
			Mutation:        map[string]any{"kind": "assign-user", "uid": uid, "gatewayId": targetGwID},
		}
		respondMutationOutcome(w, r, deps.Auditor, input, statusCode, nil, func(claim AuditClaim) (map[string]any, MutationClassification, error) {
			atMs := deps.Now().UnixMilli()
			txErr := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.fleet.assign"}, func(tx *platformstate.Store) error {
				if err := tx.Gateways.PutAssignment(ctx, platformstate.GatewayAssignment{
					GatewayID: targetGwID, UID: uid, Slug: ptrStringValue(user.Slug), Source: "repair", State: "serving", Epoch: 1, CreatedAt: atMs, UpdatedAt: atMs,
				}); err != nil {
					return err
				}
				return tx.Users.SetGatewayMirror(ctx, uid, map[string]any{
					"gatewayId": targetGwID, "gatewayAssignedAt": atMs, "gatewayProfile": "shared", "controlUiEnabled": false,
				}, nil)
			})
			if txErr != nil {
				return nil, MutationClassification{Outcome: "failed", Error: txErr.Error()}, txErr
			}
			resp := map[string]any{"uid": uid, "gatewayId": targetGwID, "gatewayProfile": "shared", "operationId": claim.AuditID}
			if repair {
				resp["repaired"] = true
			}
			return resp, MutationClassification{Outcome: "completed"}, nil
		})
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
		input := MutationInput{
			Req:             r,
			What:            "migrate user",
			Why:             adminFleetRequestReason,
			Target:          map[string]any{"uid": uid, "gatewayId": toGw},
			PreActionStatus: map[string]any{"gatewayId": fromGw},
			Mutation:        mut,
		}
		respondMutationOutcome(w, r, deps.Auditor, input, http.StatusAccepted, nil, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			opInput := map[string]any{"uid": uid, "toGatewayId": toGw}
			if slug != "" {
				opInput["userSlug"] = slug
			}
			if fromGw != "" {
				opInput["fromGatewayId"] = fromGw
			}
			opID, err := deps.Store.Journal.EnqueueOperation(ctx, map[string]any{
				"kind": "migrate-user", "status": "pending", "createdBy": actorUID, "createdAt": deps.Now().UnixMilli(),
				"inputUid": uid, "gatewayId": toGw, "input": opInput, "steps": []any{},
			})
			if err != nil {
				return nil, MutationClassification{Outcome: "failed", Error: err.Error()}, err
			}
			return map[string]any{"operationId": opID}, MutationClassification{Outcome: "completed"}, nil
		})
	}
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
					return tx.Users.Patch(ctx, uid, map[string]any{"openclaw": map[string]any{"managedBy": "cowboy"}}, nil)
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
		if !isValidSlug(name) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid name"})
			return
		}
		if !isValidEmailAddress(email) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid email address"})
			return
		}
		if deps.CreateUserAccount == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "this platform has no user account backend configured"})
			return
		}
		input := MutationInput{
			Req:             r,
			What:            "create user account",
			Why:             adminFleetRequestReason,
			Target:          map[string]any{"name": name},
			PreActionStatus: map[string]any{},
			Mutation:        map[string]any{"kind": "create-user-account", "name": name, "email": email},
		}
		respondMutationOutcome(w, r, deps.Auditor, input, http.StatusCreated, nil, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			uid := randomBytesHex(14)
			err := deps.CreateUserAccount(r.Context(), uid, name, email)
			if err != nil {
				return nil, MutationClassification{Outcome: "failed", Error: err.Error()}, err
			}
			return map[string]any{"userId": uid, "name": name, "email": email}, MutationClassification{Outcome: "completed"}, nil
		})
	}
}

func handleDeleteUser(deps *ServerDeps) http.HandlerFunc {
	return handleEnqueueUserAction(deps, "deprovision-user", http.StatusAccepted)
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
		listed["specWriteFailures"] = []any{}
		listed["mirrorRefusals"] = []any{}
		writeJSON(w, http.StatusOK, listed)
	}
}

func handleAdminLogs(deps *ServerDeps) http.HandlerFunc {
	validParams := map[string]bool{
		"level": true, "service": true, "user": true, "migration": true,
		"gateway": true, "since": true, "follow": true,
	}
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		for k := range q {
			if !validParams[k] {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("unknown log parameter: %s", k)})
				return
			}
		}
		if deps.LogsSource == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "logs are not configured for this environment"})
			return
		}
		ns := deps.Namespace
		if ns == "" {
			ns = "default"
		}
		filter := fmt.Sprintf(`resource.type="k8s_container" AND resource.labels.namespace_name=%q`, ns)
		if gwID := q.Get("gateway"); gwID != "" {
			filter += fmt.Sprintf(` AND jsonPayload.gatewayId=%q`, gwID)
		}
		entries, _, err := deps.LogsSource.List(r.Context(), filter, "timestamp asc", 200, "")
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": errInternalError, "message": err.Error()})
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusOK)
		flusher, hasFlusher := w.(http.Flusher)
		for _, entry := range entries {
			raw, mErr := json.Marshal(entry)
			if mErr != nil {
				continue
			}
			_, _ = w.Write(append(raw, '\n'))
		}
		if hasFlusher {
			flusher.Flush()
		}
	}
}

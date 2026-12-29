package adminapi

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/convergence"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

func handleGetPlacement(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		snapshot, err := readPlacementSnapshot(r.Context(), deps)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		view, err := snapshot.view()
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if r.URL.Query().Get("includeAutoscaling") == "true" {
			cfg, err := deps.Store.Config.GetOrchestrator(r.Context())
			if err != nil {
				writeJSON(w, 500, map[string]any{"error": errInternalError})
				return
			}
			auto := currentAutoscaling(cfg)
			view["config"].(map[string]any)["sharedGatewayAutoscaling"] = map[string]any{"enabled": auto.Enabled, "usersPerGateway": auto.BuildersPerGateway}
		}
		writeJSON(w, 200, view)
	}
}

func handleGetUserDistribution(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		roots, err := deps.Store.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{})
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		runtimes, _ := deps.Store.FleetRegistry.List(ctx, "")
		users, err := deps.Store.Users.ListAll(ctx)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}

		rtMap := map[string]platformstate.FleetRegistryRecord{}
		for _, rt := range runtimes {
			rtMap[rt.GatewayID] = rt
		}
		gwMounted := map[string]map[string]bool{}
		gwStatus := map[string]string{}
		for _, root := range roots {
			if root.DesiredStatus == "retired" {
				continue
			}
			st := "unknown"
			mounted := map[string]bool{}
			if rt, ok := rtMap[root.GatewayID]; ok {
				if s := asString(rt.Heartbeat["status"]); s != "" {
					st = s
				}
				if mc, ok := rt.Heartbeat["mountedCustomers"].([]any); ok {
					for _, m := range mc {
						if slug, ok := m.(string); ok {
							mounted[slug] = true
						}
					}
				}
			}
			gwStatus[root.GatewayID] = st
			gwMounted[root.GatewayID] = mounted
		}

		assignedByGw := map[string]int{}
		mountedByGw := map[string]int{}
		totalUsers, assigned, unassigned, mounted := 0, 0, 0, 0
		pendingPlacements := []any{}
		for _, u := range users {
			slug := ptrStringValue(u.Slug)
			if slug == "" {
				continue
			}
			totalUsers++
			if u.Gateway == nil || u.Gateway.GatewayID == "" {
				unassigned++
				if u.OpenClaw.ManagedBy == "cowboy" && u.Admitted {
					pendingPlacements = append(pendingPlacements, map[string]any{"uid": u.UID, "slug": slug})
				}
				continue
			}
			gid := u.Gateway.GatewayID
			if mSet, active := gwMounted[gid]; active {
				assigned++
				assignedByGw[gid]++
				if mSet[slug] {
					mounted++
					mountedByGw[gid]++
				}
			}
		}
		gwIDs := make([]string, 0, len(gwStatus))
		for gid := range gwStatus {
			gwIDs = append(gwIDs, gid)
		}
		sort.Strings(gwIDs)
		perGw := make([]map[string]any, 0, len(gwIDs))
		for _, gid := range gwIDs {
			perGw = append(perGw, map[string]any{
				"gatewayId":     gid,
				"status":        gwStatus[gid],
				"assignedCount": assignedByGw[gid],
				"mountedCount":  mountedByGw[gid],
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"stats": map[string]any{
				"totalUsers":         totalUsers,
				"assigned":           assigned,
				"unassigned":         unassigned,
				"mounted":            mounted,
				"assignedNotMounted": assigned - mounted,
			},
			"perGateway":        perGw,
			"pendingPlacements": pendingPlacements,
			"generatedAt":       deps.Now().UTC().Format(time.RFC3339Nano),
		})
	}
}

func handleSharedPoolAdd(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		body, err := decodeJSONObjectBody(r)
		if err != nil {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		reason, _ := body["reason"].(string)
		if reason != "minimum-replicas" && reason != "scale-out" && reason != "platform-replacement" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "reason must be minimum-replicas, scale-out or platform-replacement"})
			return
		}
		replaces, _ := body["replacesGatewayId"].(string)
		if (reason == "platform-replacement") != (replaces != "") {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "replacesGatewayId is required for, and only for, a platform replacement"})
			return
		}
		gwID, _ := body["gatewayId"].(string)
		if gwID == "" {
			gwID = "shared-" + randomBytesHex(6)
		}
		if !sharedGwPattern.MatchString(gwID) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "gatewayId must be shared- followed by 12 lowercase hex digits"})
			return
		}
		state, err := parseScalerWrite(body["automationState"])
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		expSeq, nextSeq := state.expected, state.next()
		actor := scalerCreator
		requestedShard, _ := body["agentStoreShardId"].(string)
		if _, requested := body["agentStoreShardId"]; requested && !platformstate.IsValidAgentStoreShardID(requestedShard) {
			writeJSON(w, 400, map[string]any{"error": "agentStoreShardId must match agent_store_NN"})
			return
		}
		if body["replaceOldPair"] != nil {
			writeJSON(w, 409, map[string]any{"error": "old Shared drain pair needs a move proof"})
			return
		}
		payload := deps.PlatformArtifact
		request := map[string]any{"gatewayId": gwID, "gatewayClass": "shared", "source": scalerSource, "reason": reason}
		if replaces != "" {
			request["replacesGatewayId"] = replaces
		}
		if sha, pinned := body["sourceSha"]; pinned {
			ref, _ := sha.(string)
			if !sourceSHAPattern.MatchString(ref) {
				writeJSON(w, 400, map[string]any{"error": "expected immutable source SHA"})
				return
			}
			if deps.ReleaseAuthority == nil {
				writeJSON(w, 503, map[string]any{"error": "release authority unavailable"})
				return
			}
			build, err := deps.ReleaseAuthority.ResolveBySourceSHA(ctx, ref)
			if err != nil || build == nil || build.SourceSHA != ref || build.Artifact == nil || build.PayloadHash != helm.CanonicalFingerprint(build.Artifact) || !digestPattern.MatchString(build.ManifestDigest) {
				writeJSON(w, 502, map[string]any{"error": "immutable build manifest unavailable"})
				return
			}
			payload = build.Artifact
			request["sourceSha"], request["manifestDigest"] = ref, build.ManifestDigest
		}
		request["imageTag"] = payload["imageTag"]
		atMs := deps.Now().UnixMilli()

		input := MutationInput{
			Req:             r,
			What:            "add shared gateway for automation",
			Why:             "shared gateway automation: " + reason,
			Target:          map[string]any{"gatewayId": gwID},
			PreActionStatus: map[string]any{"exists": false, "automationSequence": expSeq},
			Mutation:        map[string]any{"kind": "add-gateway", "gatewayId": gwID, "gatewayClass": "shared", "reason": reason},
		}
		respondMutationOutcome(w, r, deps.Auditor, input, http.StatusAccepted, nil, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			var opID string
			txErr := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.shared-pool.add"}, func(tx *platformstate.Store) error {
				if payload == nil {
					return &HTTPRefusalError{Status: http.StatusServiceUnavailable, Body: map[string]any{"error": "immutable platform release unavailable"}}
				}
				shard, err := state.add(ctx, tx, gwID, replaces, requestedShard, atMs)
				if err != nil {
					return err
				}
				root := map[string]any{
					"gatewayId":           gwID,
					"createdAt":           atMs,
					"createdBy":           actor,
					"updatedAt":           atMs,
					"updatedBy":           actor,
					"latestRelease":       1,
					"desiredRelease":      1,
					"desiredStatus":       "running",
					"configSchemaVersion": 1,
					"gatewayClass":        "shared",
					"imageProfile":        "standard",
				}
				if shard != "" {
					root["agentStoreShardId"] = shard
				}
				if err := tx.Gateways.CreateRoot(ctx, root); err != nil {
					return err
				}
				if err := tx.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
					GatewayID: gwID, Release: 1, CreatedAt: atMs, CreatedBy: actor, PayloadHash: helm.CanonicalFingerprint(payload), Payload: payload,
				}); err != nil {
					return err
				}
				enq, err := tx.Journal.EnqueueOperation(ctx, map[string]any{
					"kind": "add-gateway", "status": "pending", "origin": "automatic", "createdBy": actor, "createdAt": atMs, "gatewayId": gwID,
					"input": request,
					"steps": []any{},
				})
				if err != nil {
					return err
				}
				opID = enq
				return nil
			})
			if txErr != nil {
				return nil, MutationClassification{Outcome: "failed", Error: txErr.Error()}, txErr
			}
			return map[string]any{"gatewayId": gwID, "operationId": opID, "automationSequence": nextSeq}, MutationClassification{Outcome: "completed"}, nil
		})
	}
}

func handleSharedPoolDesiredStatus(deps *ServerDeps) http.HandlerFunc {
	type statusTransition struct {
		from []string
		to   string
	}
	transitions := map[string]statusTransition{
		"begin-drain":           {from: []string{"running"}, to: "draining"},
		"resume-member":         {from: []string{"draining"}, to: "running"},
		"supersede-replacement": {from: []string{"running", "draining"}, to: "running"},
		"cancel-drain":          {from: []string{"draining"}, to: "running"},
	}
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		gwID := r.PathValue("id")
		body, err := decodeJSONObjectBody(r)
		if err != nil {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		decision, _ := body["decision"].(string)
		transition, ok := transitions[decision]
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "decision must be one of begin-drain, resume-member, supersede-replacement"})
			return
		}
		toStatus := transition.to
		expUpdatedAt, okExp := parseJSONNumberInt64(body["expectedUpdatedAt"])
		if !okExp {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "expectedUpdatedAt is required"})
			return
		}
		state, err := parseScalerWrite(body["automationState"])
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		expSeq, nextSeq := state.expected, state.next()
		opID := fmt.Sprintf("shared-pool-scale-%08d", nextSeq)
		atMs := deps.Now().UnixMilli()

		input := MutationInput{
			Req:             r,
			What:            "change shared gateway desired status for automation",
			Why:             "shared gateway automation: " + decision,
			Target:          map[string]any{"gatewayId": gwID},
			PreActionStatus: map[string]any{"updatedAt": expUpdatedAt, "automationSequence": expSeq},
			Mutation:        map[string]any{"kind": "scale-shared-member", "gatewayId": gwID, "decision": decision, "toDesiredStatus": toStatus},
		}
		respondMutationOutcome(w, r, deps.Auditor, input, http.StatusOK, nil, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			var fromStatus string
			txErr := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.shared-pool.desired-status"}, func(tx *platformstate.Store) error {
				root, gErr := tx.Gateways.GetRoot(ctx, gwID)
				if gErr != nil {
					return gErr
				}
				if !sharedMember(root) {
					return &HTTPRefusalError{Status: http.StatusConflict, Body: map[string]any{"error": "shared gateway not found"}}
				}
				if root.UpdatedAt != expUpdatedAt {
					return &HTTPRefusalError{Status: http.StatusConflict, Body: map[string]any{"error": fmt.Sprintf("gateway %s changed since it was read", gwID)}}
				}
				fromStatus = root.DesiredStatus
				if !slices.Contains(transition.from, fromStatus) {
					return &HTTPRefusalError{Status: http.StatusConflict, Body: map[string]any{"error": fmt.Sprintf("gateway %s is %s; %s needs %s", gwID, fromStatus, decision, strings.Join(transition.from, " or "))}}
				}
				if err := checkAssignmentCount(ctx, tx, gwID, body); err != nil {
					return err
				}
				if err := refuseStatusDuringMove(ctx, tx, gwID, toStatus); err != nil {
					return err
				}
				if decision != "begin-drain" {
					if err := protectNativeReturn(ctx, tx, gwID, "sourceGatewayId"); err != nil {
						return err
					}
				}
				if err := state.put(ctx, tx, atMs, map[string]any{"operationId": opID, "gatewayId": gwID, "fromDesiredStatus": fromStatus, "toDesiredStatus": toStatus, "decision": decision}); err != nil {
					return err
				}
				if err := tx.Gateways.PatchRoot(ctx, gwID, map[string]any{
					"desiredStatus": toStatus,
					"updatedAt":     atMs,
					"updatedBy":     scalerCreator,
				}, &platformstate.GatewayRootFence{UpdatedAt: &root.UpdatedAt}); err != nil {
					return err
				}
				if err := tx.Journal.CreateOperation(ctx, map[string]any{
					"id": opID, "kind": "scale-shared-member", "status": "succeeded", "origin": "automatic",
					"createdBy": scalerCreator, "createdAt": atMs, "startedAt": atMs, "completedAt": atMs, "lastProgressAt": atMs, "gatewayId": gwID,
					"input":  map[string]any{"source": scalerSource, "gatewayId": gwID, "fromDesiredStatus": fromStatus, "toDesiredStatus": toStatus, "decision": decision},
					"output": map[string]any{"desiredStatus": toStatus},
					"steps":  []any{},
				}); err != nil {
					return err
				}
				return nil
			})
			if txErr != nil {
				return nil, MutationClassification{Outcome: "failed", Error: txErr.Error()}, txErr
			}
			return map[string]any{
				"gatewayId":          gwID,
				"fromDesiredStatus":  fromStatus,
				"toDesiredStatus":    toStatus,
				"operationId":        opID,
				"automationSequence": nextSeq,
			}, MutationClassification{Outcome: "completed"}, nil
		})
	}
}

func handleSharedPoolRetire(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		gwID := r.PathValue("id")
		body, err := decodeJSONObjectBody(r)
		if err != nil {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		expUpdatedAt, okExp := parseJSONNumberInt64(body["expectedUpdatedAt"])
		if !okExp {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "expectedUpdatedAt is required"})
			return
		}
		seq, provided := body["expectedAutomationSequence"]
		state, err := parseScalerWrite(map[string]any{"expectedSequence": seq})
		if !provided || err != nil {
			writeJSON(w, 400, map[string]any{"error": "expectedAutomationSequence must be null or a non-negative integer"})
			return
		}
		opID := "shared-pool-retire-" + gwID
		atMs := deps.Now().UnixMilli()
		input := MutationInput{
			Req:             r,
			What:            "retire shared gateway for automation",
			Why:             "shared gateway automation: retire-member",
			Target:          map[string]any{"gatewayId": gwID},
			PreActionStatus: map[string]any{"updatedAt": expUpdatedAt},
			Mutation:        map[string]any{"kind": "retire-gateway", "gatewayId": gwID, "addedBy": "automation"},
		}
		respondMutationOutcome(w, r, deps.Auditor, input, http.StatusAccepted, nil, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			var fromStatus string
			txErr := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.shared-pool.retire"}, func(tx *platformstate.Store) error {
				root, gErr := tx.Gateways.GetRoot(ctx, gwID)
				if gErr != nil {
					return gErr
				}
				if root == nil {
					return &HTTPRefusalError{Status: http.StatusNotFound, Body: map[string]any{"error": errGwNotFound}}
				}
				if root.UpdatedAt != expUpdatedAt {
					return &HTTPRefusalError{Status: http.StatusConflict, Body: map[string]any{"error": fmt.Sprintf("gateway %s changed since it was read", gwID)}}
				}
				fromStatus = root.DesiredStatus
				if _, err := state.check(ctx, tx); err != nil {
					return err
				}
				if err := checkAssignmentCount(ctx, tx, gwID, body); err != nil {
					return err
				}
				if !sharedMember(root) {
					return scalerConflict("not a shared gateway")
				}
				if err := protectNativeReturn(ctx, tx, gwID, "targetGatewayId"); err != nil {
					return err
				}
				if err := ClaimRetirement(ctx, tx, root, opID, scalerCreator, atMs, map[string]any{"source": scalerSource}); err != nil {
					return &HTTPRefusalError{Status: 409, Body: map[string]any{"error": err.Error()}}
				}
				return nil
			})
			if txErr != nil {
				return nil, MutationClassification{Outcome: "failed", Error: txErr.Error()}, txErr
			}
			return map[string]any{
				"gatewayId":         gwID,
				"fromDesiredStatus": fromStatus,
				"toDesiredStatus":   "retired",
				"operationId":       opID,
			}, MutationClassification{Outcome: "completed"}, nil
		})
	}
}

func handleListOperations(deps *ServerDeps) http.HandlerFunc {
	validFilters := map[string]bool{
		"pending": true, "running": true, "succeeded": true, "failed": true, "rolled-back": true, "unresolved": true, "recorded": true, "in-progress": true, "completed": true,
	}
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		limit := parseIntQuery(r, "limit", 25, 1, 100)
		status := r.URL.Query().Get("status")
		if status != "" && !validFilters[status] {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": `status must be omitted, "unresolved", or one of: pending, running, succeeded, failed, rolled-back, recorded, in-progress, completed`,
				"got":   status,
			})
			return
		}
		ops, err := listOperationHistory(ctx, deps.Store.Journal, status, limit)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"operations":  ops,
			"generatedAt": deps.Now().UTC().Format(time.RFC3339Nano),
		})
	}
}

// A native worker can park between polls without losing the original
// claim that binds its scheduler tasks and runtime receipts.
func resumablePark(op platformstate.OperationRecord) bool {
	if op.StallPark == nil || op.StallPark["resumedAt"] != nil || op.SupersededBy != nil || op.CancellationRequestedAt != nil || op.CompletedAt != nil {
		return false
	}
	if op.Status == "pending" {
		return op.StartedAt == nil
	}
	started, ok := parseJSONNumberInt64(op.StallPark["claimStartedAt"])
	return op.Status == "running" && ok && started > 0 && op.StartedAt != nil && *op.StartedAt == started
}

func handleListParkedOperations(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		active, err := deps.Store.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		now := deps.Now().UTC()
		writeJSON(w, http.StatusOK, map[string]any{
			"operations":  parkedOperationViews(active, now.UnixMilli()),
			"generatedAt": now.Format(time.RFC3339Nano),
		})
	}
}

type queuedBehindView struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	WaitingOn string `json:"waitingOn"`
}

type parkedOperationView struct {
	OperationID   string             `json:"operationId"`
	Kind          string             `json:"kind"`
	UID           *string            `json:"uid"`
	FromGatewayID *string            `json:"fromGatewayId"`
	ToGatewayID   *string            `json:"toGatewayId"`
	GatewayID     *string            `json:"gatewayId"`
	Park          map[string]any     `json:"park"`
	ParkedForMs   int64              `json:"parkedForMs"`
	QueuedBehind  []queuedBehindView `json:"queuedBehind"`
}

func parkedOperationViews(active []platformstate.OperationRecord, nowMs int64) []parkedOperationView {
	pending := make(map[string]platformstate.OperationRecord, len(active))
	for _, op := range active {
		if op.Status == "pending" {
			pending[op.ID] = op
		}
	}
	input := func(op platformstate.OperationRecord, key string) *string {
		if v := asString(op.Input[key]); v != "" {
			return &v
		}
		return nil
	}
	views := []parkedOperationView{}
	for _, op := range active {
		if !resumablePark(op) {
			continue
		}
		parkedAt, _ := parseJSONNumberInt64(op.StallPark["parkedAt"])
		queued := []queuedBehindView{}
		// The controller recorded who waited on this operation when it parked.
		// Report the ones still waiting; a later arrival shows after the next park.
		ids, _ := op.StallPark["queuedBehind"].([]any)
		for _, raw := range ids {
			other, ok := pending[asString(raw)]
			if !ok || other.ID == op.ID {
				continue
			}
			queued = append(queued, queuedBehindView{ID: other.ID, Kind: other.Kind, WaitingOn: ptrStringValue(other.WaitingOn)})
		}
		views = append(views, parkedOperationView{
			OperationID: op.ID, Kind: op.Kind, UID: input(op, "uid"),
			FromGatewayID: input(op, "fromGatewayId"), ToGatewayID: input(op, "toGatewayId"), GatewayID: input(op, "gatewayId"),
			Park: op.StallPark, ParkedForMs: nowMs - parkedAt, QueuedBehind: queued,
		})
	}
	return views
}

func handleLookupOperations(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		rawIDs := strings.TrimSpace(r.URL.Query().Get("ids"))
		if rawIDs == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "ids query parameter is required"})
			return
		}
		var ids []string
		for _, part := range strings.Split(rawIDs, ",") {
			if tr := strings.TrimSpace(part); tr != "" {
				ids = append(ids, tr)
			}
		}
		if len(ids) == 0 || len(ids) > 100 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "ids must contain between 1 and 100 operation IDs"})
			return
		}
		found, err := deps.Store.Journal.GetOperations(ctx, ids)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		var present []platformstate.OperationRecord
		var missing []string
		for _, id := range ids {
			if op, ok := found[id]; ok {
				present = append(present, op)
			} else {
				missing = append(missing, id)
			}
		}
		if missing == nil {
			missing = []string{}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"operations":  viewOperations(present),
			"missing":     missing,
			"generatedAt": deps.Now().UTC().Format(time.RFC3339Nano),
		})
	}
}

func handleGetOperation(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		op, err := deps.Store.Journal.GetOperation(r.Context(), id)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if op == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "operation not found", "operationId": id})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"operation": viewOperation(*op)})
	}
}

func checkParkedMoveTargetSettled(ctx context.Context, tx *platformstate.Store, op platformstate.OperationRecord) error {
	if op.Kind != "migrate-user" {
		return nil
	}
	to := asString(op.Input["toGatewayId"])
	if to == "" || strings.HasPrefix(to, "shared-") {
		return nil
	}
	target, err := tx.Gateways.GetRoot(ctx, to)
	if err != nil || target == nil || target.GatewayClass != "isolated" {
		return err
	}
	refuse := &HTTPRefusalError{
		Status: http.StatusConflict,
		Body:   map[string]any{"error": "target gateway rollout is still in progress", "gatewayId": to},
	}
	if target.LiveRelease == nil || *target.LiveRelease != target.DesiredRelease {
		return refuse
	}
	rollouts, err := tx.Journal.ListOperationsByKind(ctx, "rollout", "pending", "running")
	if err != nil {
		return err
	}
	for _, r := range rollouts {
		if ptrStringValue(r.GatewayID) == to || asString(r.Input["gatewayId"]) == to {
			return refuse
		}
	}
	return nil
}

func handleResumeParkedOperation(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		id := r.PathValue("id")
		body, err := decodeJSONObjectBody(r)
		if err != nil {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		reason, _ := body["reason"].(string)
		reason = strings.TrimSpace(reason)
		if reason == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "a reason is required to resume a parked operation"})
			return
		}
		op, err := deps.Store.Journal.GetOperation(ctx, id)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if op == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "operation does not exist"})
			return
		}
		if !resumablePark(*op) {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "operation is not parked"})
			return
		}
		actorUID := "unknown"
		if actor, ok := ActorFromRequest(r); ok && actor.UID != "" {
			actorUID = actor.UID
			var to string
			err := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.fleet.resume-parked.replacement-target", ReadOnly: true}, func(tx *platformstate.Store) error {
				var e error
				to, e = replacementSharedTarget(ctx, tx, op, deps.Now().UnixMilli())
				return e
			})
			if err != nil {
				writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
				return
			}
			if to != "" {
				retargetSharedRebuild(w, r, deps, actorUID, id, to, reason)
				return
			}
		}
		if err := checkParkedMoveTargetSettled(ctx, deps.Store, *op); err != nil {
			if !RespondAuditOrRefusalError(w, err) {
				writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			}
			return
		}
		parkedAt, _ := parseJSONNumberInt64(op.StallPark["parkedAt"])
		input := MutationInput{
			Req:              r,
			What:             "resume a parked operation",
			Why:              reason,
			Target:           map[string]any{"operationId": id},
			PreActionStatus:  map[string]any{"park": op.StallPark},
			Mutation:         map[string]any{"kind": "resume-parked-operation", "operationId": id, "parkedAt": parkedAt},
			IdempotencyScope: fmt.Sprintf("resume-parked-operation:%s:%d", id, parkedAt),
		}
		respondMutationOutcome(w, r, deps.Auditor, input, http.StatusAccepted, nil, func(claim AuditClaim) (map[string]any, MutationClassification, error) {
			atMs := deps.Now().UnixMilli()
			nextPark := maps.Clone(op.StallPark)
			nextPark["resumedAt"], nextPark["resumedBy"], nextPark["resumeReason"], nextPark["resumeAuditId"] = atMs, actorUID, reason, claim.AuditID
			txErr := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.fleet.resume-parked"}, func(tx *platformstate.Store) error {
				if err := checkParkedMoveTargetSettled(ctx, tx, *op); err != nil {
					return err
				}
				return tx.Journal.PatchOperation(ctx, id, map[string]any{
					"stallPark": nextPark, "waitingOn": platformstate.Clear,
					"nextAttemptAt":  atMs,
					"lastProgressAt": atMs,
				}, &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{op.Status}, HasStartedAt: true, StartedAt: op.StartedAt})
			})
			if txErr != nil {
				return nil, MutationClassification{Outcome: "failed", Error: txErr.Error()}, txErr
			}
			return map[string]any{"operationId": id, "park": nextPark}, MutationClassification{Outcome: "completed"}, nil
		})
	}
}

func handleEnqueueUserAction(deps *ServerDeps, kind string, successStatus int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		uid := r.PathValue("uid")
		if uid == "" {
			if actor, ok := ActorFromRequest(r); ok {
				uid = actor.UID
			}
		}
		if !isValidAddressableID(uid) {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, "uid is required")
			return
		}
		if deps.Store == nil {
			writeClientError(w, http.StatusServiceUnavailable, "unavailable", "store is not configured")
			return
		}
		body, err := decodeJSONObjectBody(r)
		if err != nil {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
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
		actorUID := "unknown"
		if actor, ok := ActorFromRequest(r); ok && actor.UID != "" {
			actorUID = actor.UID
		}
		input := MutationInput{
			Req:             r,
			What:            kind,
			Why:             adminFleetRequestReason,
			Target:          map[string]any{"uid": uid},
			PreActionStatus: map[string]any{},
			Mutation:        map[string]any{"kind": kind, "uid": uid, "body": body},
		}
		respondMutationOutcome(w, r, deps.Auditor, input, successStatus, nil, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			opInput := map[string]any{"uid": uid}
			for k, v := range body {
				opInput[k] = v
			}
			opID, err := deps.Store.Journal.EnqueueOperation(ctx, map[string]any{
				"kind":      kind,
				"status":    "pending",
				"createdBy": actorUID,
				"createdAt": deps.Now().UnixMilli(),
				"inputUid":  uid,
				"input":     opInput,
				"steps":     []any{},
			})
			if err != nil {
				return nil, MutationClassification{Outcome: "failed", Error: err.Error()}, err
			}
			return map[string]any{"uid": uid, "operationId": opID, "kind": kind}, MutationClassification{Outcome: "completed"}, nil
		})
	}
}

func handleEnqueueGatewayAction(deps *ServerDeps, kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		gwID := r.PathValue("id")
		body, err := decodeJSONObjectBody(r)
		if err != nil {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		root, err := deps.Store.Gateways.GetRoot(r.Context(), gwID)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if root == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": errGwNotFound, "gatewayId": gwID})
			return
		}
		_ = convergence.DesiredReplicas(*root)
		actorUID := "unknown"
		if actor, ok := ActorFromRequest(r); ok && actor.UID != "" {
			actorUID = actor.UID
		}
		input := MutationInput{
			Req:             r,
			What:            kind,
			Why:             adminFleetRequestReason,
			Target:          map[string]any{"gatewayId": gwID},
			PreActionStatus: map[string]any{"desiredStatus": root.DesiredStatus},
			Mutation:        map[string]any{"kind": kind, "gatewayId": gwID, "body": body},
		}
		respondMutationOutcome(w, r, deps.Auditor, input, http.StatusAccepted, nil, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			opInput := map[string]any{"gatewayId": gwID}
			for k, v := range body {
				opInput[k] = v
			}
			opID, err := deps.Store.Journal.EnqueueOperation(r.Context(), map[string]any{
				"kind":      kind,
				"status":    "pending",
				"createdBy": actorUID,
				"createdAt": deps.Now().UnixMilli(),
				"gatewayId": gwID,
				"input":     opInput,
				"steps":     []any{},
			})
			if err != nil {
				return nil, MutationClassification{Outcome: "failed", Error: err.Error()}, err
			}
			return map[string]any{"gatewayId": gwID, "operationId": opID, "kind": kind}, MutationClassification{Outcome: "completed"}, nil
		})
	}
}

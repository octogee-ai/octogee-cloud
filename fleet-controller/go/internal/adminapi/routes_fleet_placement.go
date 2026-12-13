package adminapi

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/convergence"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

func handleGetFleetState(deps *ServerDeps) http.HandlerFunc {
	validSections := map[string]bool{
		"users": true, "gateways": true, "releases": true, "operations": true,
		"assignments": true, "automation": true, "shards": true,
	}
	validOpStatuses := map[string]bool{
		"pending": true, "running": true, "succeeded": true, "failed": true, "rolled-back": true,
	}
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		q := r.URL.Query()
		opStatuses := []string{"pending", "running"}
		if q.Has("operationStatus") {
			raw := strings.TrimSpace(q.Get("operationStatus"))
			if raw == "" {
				opStatuses = nil
			} else {
				opStatuses = nil
				for _, part := range strings.Split(raw, ",") {
					st := strings.TrimSpace(part)
					if !validOpStatuses[st] {
						writeJSON(w, http.StatusBadRequest, map[string]any{
							"error": "operationStatus must be a comma-separated list of pending, running, succeeded, failed, rolled-back",
						})
						return
					}
					opStatuses = append(opStatuses, st)
				}
			}
		}

		var sections []string
		hasSections := q.Has("sections") || q.Has("targetSourceSha")
		if hasSections {
			rawSec := strings.TrimSpace(q.Get("sections"))
			if rawSec == "" {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "sections query parameter cannot be empty"})
				return
			}
			secSet := map[string]bool{}
			for _, part := range strings.Split(rawSec, ",") {
				s := strings.TrimSpace(part)
				if !validSections[s] {
					writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unsupported fleet state section: " + s})
					return
				}
				if !secSet[s] {
					secSet[s] = true
					sections = append(sections, s)
				}
			}
			if q.Has("targetSourceSha") && !secSet["releases"] {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "targetSourceSha requires the releases section"})
				return
			}
		}

		wantSec := func(name string) bool {
			if !hasSections {
				return true
			}
			for _, s := range sections {
				if s == name {
					return true
				}
			}
			return false
		}

		resp := map[string]any{
			"now":                 deps.Now().UnixMilli(),
			"controllerStartedAt": deps.ControllerStartedAt,
		}
		if wantSec("users") {
			users, err := deps.Store.Users.ListAll(ctx)
			if err != nil {
				writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
				return
			}
			resp["users"] = users
		}
		if wantSec("gateways") {
			roots, err := deps.Store.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{})
			if err != nil {
				writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
				return
			}
			runtimes, _ := deps.Store.FleetRegistry.List(ctx, "")
			resp["gateways"] = roots
			resp["runtimes"] = runtimes
		}
		if wantSec("assignments") {
			assignments, err := deps.Store.Gateways.ListAllAssignments(ctx)
			if err != nil {
				writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
				return
			}
			resp["assignments"] = assignments
		}
		if wantSec("operations") && len(opStatuses) > 0 {
			ops, err := deps.Store.Journal.ListOperationsByStatus(ctx, opStatuses)
			if err != nil {
				writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
				return
			}
			resp["operations"] = ops
		} else if wantSec("operations") {
			resp["operations"] = []any{}
		}
		if wantSec("automation") {
			cfg, _ := deps.Store.Config.GetOrchestrator(ctx)
			scaler, _ := deps.Store.ControllerState.GetSharedPoolScaler(ctx)
			resp["orchestratorConfig"] = cfg
			resp["sharedPoolScaler"] = scaler
		}
		if wantSec("releases") {
			if targetSHA := q.Get("targetSourceSha"); targetSHA != "" {
				if deps.ReleaseAuthority == nil {
					writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "immutable build manifests are unavailable"})
					return
				}
				resolved, rErr := deps.ReleaseAuthority.ResolveBySourceSHA(ctx, targetSHA)
				if rErr != nil {
					writeJSON(w, http.StatusBadRequest, map[string]any{"error": rErr.Error()})
					return
				}
				w.Header().Set("Cache-Control", "no-store")
				resp["targetRelease"] = resolved
			}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleGetPlacement(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		roots, err := deps.Store.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{})
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		users, err := deps.Store.Users.ListAll(ctx)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		assignments, err := deps.Store.Gateways.ListAllAssignments(ctx)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		runtimes, err := deps.Store.FleetRegistry.List(ctx, "")
		if err != nil {
			writeClientError(w, 500, errInternalError, err.Error())
			return
		}
		accounts, err := deps.Store.UserAccounts.ListAll(ctx)
		if err != nil {
			writeClientError(w, 500, errInternalError, err.Error())
			return
		}
		ops, err := deps.Store.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
		if err != nil {
			writeClientError(w, 500, errInternalError, err.Error())
			return
		}
		cfg, err := deps.Store.Config.GetOrchestrator(ctx)
		if err != nil {
			writeClientError(w, 500, errInternalError, err.Error())
			return
		}
		writeJSON(w, 200, placementView(roots, runtimes, users, assignments, accounts, ops, cfg, deps.Now()))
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

func placementOwnership(cfg *platformstate.OrchestratorConfig) map[string]any {
	owner := "fleet-controller"
	var yielded *int64
	if cfg != nil {
		if cfg.PlacementAutomationOwner != "" {
			owner = cfg.PlacementAutomationOwner
		}
		yielded = cfg.PlacementAutomationYieldedAt
	}
	phase := owner
	if owner == "client" && yielded == nil {
		phase = "handoff-pending"
	}
	return map[string]any{"owner": owner, "phase": phase, "yieldedAt": yielded}
}
func handleGetPlacementAutomation(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cfg, err := deps.Store.Config.GetOrchestrator(r.Context())
		if err != nil {
			writeClientError(w, 500, errInternalError, err.Error())
			return
		}
		writeJSON(w, 200, placementOwnership(cfg))
	}
}
func handleSetPlacementAutomationOwner(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		body, err := decodeJSONObjectBody(r)
		owner := asString(body["owner"])
		if err != nil || owner != "client" && owner != "fleet-controller" {
			writeJSON(w, 400, map[string]any{"error": "owner must be fleet-controller or client"})
			return
		}
		prior, err := deps.Store.Config.GetOrchestrator(ctx)
		if err != nil {
			writeClientError(w, 500, errInternalError, err.Error())
			return
		}
		why := "hand placement automation to the client"
		if owner == "fleet-controller" {
			why = "hand placement automation back to the fleet controller"
		}
		input := MutationInput{Req: r, What: "set placement automation owner", Why: why, Target: map[string]any{"setting": "placementAutomationOwner"}, PreActionStatus: placementOwnership(prior), Mutation: map[string]any{"kind": "set-placement-automation-owner", "owner": owner}}
		respondMutationOutcome(w, r, deps.Auditor, input, 200, nil, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			var result map[string]any
			err := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.placement-automation.set-owner"}, func(tx *platformstate.Store) error {
				cfg, err := tx.Config.GetOrchestrator(ctx)
				if err != nil {
					return err
				}
				result = placementOwnership(cfg)
				if result["owner"] == owner {
					return nil
				}
				revision := ""
				if cfg != nil {
					revision = cfg.Revision
				}
				result = placementOwnership(&platformstate.OrchestratorConfig{PlacementAutomationOwner: owner})
				return tx.Config.PatchOrchestrator(ctx, map[string]any{"placementAutomationOwner": owner, "placementAutomationYieldedAt": platformstate.Clear}, revision)
			})
			return result, MutationClassification{}, err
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
		if _, requested := body["agentStoreShardId"]; requested && !shardPattern.MatchString(requestedShard) {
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
	transitions := map[string]string{"begin-drain": "draining", "cancel-drain": "running"}
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		gwID := r.PathValue("id")
		body, err := decodeJSONObjectBody(r)
		if err != nil {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		decision, _ := body["decision"].(string)
		toStatus, ok := transitions[decision]
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "decision must be one of begin-drain, cancel-drain"})
			return
		}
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
				if !(fromStatus == "running" && toStatus == "draining" || fromStatus == "draining" && toStatus == "running") {
					return &HTTPRefusalError{Status: http.StatusConflict, Body: map[string]any{"error": "gateway status changed"}}
				}
				if err := checkAssignmentCount(ctx, tx, gwID, body); err != nil {
					return err
				}
				if decision == "cancel-drain" {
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
					"createdBy": scalerCreator, "createdAt": atMs, "startedAt": atMs, "completedAt": atMs, "gatewayId": gwID,
					"input": map[string]any{"source": scalerSource, "gatewayId": gwID, "fromDesiredStatus": fromStatus, "toDesiredStatus": toStatus, "decision": decision},
					"steps": []any{},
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

func handleListRetiredIsolatedGateways(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		roots, err := deps.Store.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{GatewayClass: "isolated"})
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		var retired []map[string]any
		for _, root := range roots {
			if root.DesiredStatus != "retired" {
				continue
			}
			var claimOpID any
			if root.RetirementClaim != nil {
				claimOpID = root.RetirementClaim["operationId"]
			}
			retired = append(retired, map[string]any{
				"gatewayId":        root.GatewayID,
				"ownerUid":         root.OwnerUID,
				"allocation":       root.Allocation,
				"claimOperationId": claimOpID,
			})
		}
		if retired == nil {
			retired = []map[string]any{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"gateways": retired})
	}
}

func handleIsolatedRetirementAction(deps *ServerDeps, actionKind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		gwID := r.PathValue("id")
		root, err := deps.Store.Gateways.GetRoot(ctx, gwID)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if root == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": errGwNotFound, "gatewayId": gwID})
			return
		}
		input := MutationInput{
			Req:             r,
			What:            actionKind + " isolated gateway",
			Why:             adminFleetRequestReason,
			Target:          map[string]any{"gatewayId": gwID},
			PreActionStatus: map[string]any{"desiredStatus": root.DesiredStatus},
			Mutation:        map[string]any{"kind": actionKind, "gatewayId": gwID},
		}
		respondMutationOutcome(w, r, deps.Auditor, input, http.StatusOK, nil, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			if actionKind == "delete-retired-gateway" {
				if root.DesiredStatus != "retired" {
					return nil, MutationClassification{Outcome: "failed", Error: "gateway is not retired"}, &HTTPRefusalError{
						Status: http.StatusConflict, Body: map[string]any{"error": "gateway is not retired"},
					}
				}
				if dErr := deps.Store.Gateways.DeleteRoot(ctx, gwID, nil); dErr != nil {
					return nil, MutationClassification{Outcome: "failed", Error: dErr.Error()}, dErr
				}
				return map[string]any{"gatewayId": gwID, "deleted": true}, MutationClassification{Outcome: "completed"}, nil
			}
			if root.RetirementClaim != nil {
				if opID, ok := root.RetirementClaim["operationId"].(string); ok && opID != "" {
					_ = deps.Store.Journal.PatchOperation(ctx, opID, map[string]any{
						"status":      "pending",
						"completedAt": platformstate.Clear,
						"error":       platformstate.Clear,
					}, nil)
				}
			}
			return map[string]any{"gatewayId": gwID, "rearmed": true}, MutationClassification{Outcome: "completed"}, nil
		})
	}
}

func handleListOperations(deps *ServerDeps) http.HandlerFunc {
	validFilters := map[string]bool{
		"pending": true, "running": true, "succeeded": true, "failed": true, "rolled-back": true, "unresolved": true,
	}
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		limit := parseIntQuery(r, "limit", 25, 1, 100)
		status := r.URL.Query().Get("status")
		if status != "" && !validFilters[status] {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": `status must be omitted, "unresolved", or one of: pending, running, succeeded, failed, rolled-back`,
				"got":   status,
			})
			return
		}
		var statuses []string
		switch status {
		case "":
			statuses = []string{"pending", "running", "succeeded", "failed", "rolled-back"}
		case "unresolved":
			statuses = []string{"pending", "running"}
		default:
			statuses = []string{status}
		}
		ops, err := deps.Store.Journal.ListOperationsByStatus(ctx, statuses)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		sort.Slice(ops, func(i, j int) bool { return ops[i].CreatedAt > ops[j].CreatedAt })
		if len(ops) > limit {
			ops = ops[:limit]
		}
		if ops == nil {
			ops = []platformstate.OperationRecord{}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"operations":  ops,
			"generatedAt": deps.Now().UTC().Format(time.RFC3339Nano),
		})
	}
}

func handleListParkedOperations(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		active, err := deps.Store.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		var parked []platformstate.OperationRecord
		for _, op := range active {
			if op.StallPark != nil {
				parked = append(parked, op)
			}
		}
		if parked == nil {
			parked = []platformstate.OperationRecord{}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"operations":  parked,
			"generatedAt": deps.Now().UTC().Format(time.RFC3339Nano),
		})
	}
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
		if present == nil {
			present = []platformstate.OperationRecord{}
		}
		if missing == nil {
			missing = []string{}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"operations":  present,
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
		writeJSON(w, http.StatusOK, map[string]any{"operation": op})
	}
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
		if op.StallPark == nil {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "operation is not parked"})
			return
		}
		parkedAt, _ := parseJSONNumberInt64(op.StallPark["parkedAt"])
		actorUID := "unknown"
		if actor, ok := ActorFromRequest(r); ok && actor.UID != "" {
			actorUID = actor.UID
		}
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
			nextPark := map[string]any{
				"parkedAt":  parkedAt,
				"resumedAt": atMs,
				"resumedBy": actorUID,
				"reason":    reason,
				"auditId":   claim.AuditID,
			}
			if pErr := deps.Store.Journal.PatchOperation(ctx, id, map[string]any{
				"stallPark":      nextPark,
				"nextAttemptAt":  atMs,
				"lastProgressAt": atMs,
			}, &platformstate.OperationFence{Revision: op.Revision}); pErr != nil {
				return nil, MutationClassification{Outcome: "failed", Error: pErr.Error()}, pErr
			}
			return map[string]any{"operationId": id, "park": nextPark}, MutationClassification{Outcome: "completed"}, nil
		})
	}
}

func handleOperationAction(deps *ServerDeps, kind string, testOnly bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if testOnly && deps.ReleaseEnvironment != "test" {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "available only in TEST"})
			return
		}
		id := r.PathValue("id")
		body, err := decodeJSONObjectBody(r)
		if err != nil {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		op, err := deps.Store.Journal.GetOperation(r.Context(), id)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if op == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "operation not found", "operationId": id})
			return
		}
		input := MutationInput{
			Req:             r,
			What:            kind,
			Why:             adminFleetRequestReason,
			Target:          map[string]any{"operationId": id},
			PreActionStatus: map[string]any{"status": op.Status},
			Mutation:        map[string]any{"kind": kind, "operationId": id, "body": body},
		}
		respondMutationOutcome(w, r, deps.Auditor, input, http.StatusAccepted, nil, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			atMs := deps.Now().UnixMilli()
			patch := map[string]any{"retryRequestedAt": atMs}
			for k, v := range body {
				patch[k] = v
			}
			if err := deps.Store.Journal.PatchOperation(r.Context(), id, patch, nil); err != nil {
				return nil, MutationClassification{Outcome: "failed", Error: err.Error()}, err
			}
			return map[string]any{"operationId": id, "kind": kind}, MutationClassification{Outcome: "completed"}, nil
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

func handleScheduleRestore(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		uid := r.PathValue("uid")
		if uid == "" {
			if actor, ok := ActorFromRequest(r); ok {
				uid = actor.UID
			}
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
		writeJSON(w, http.StatusOK, map[string]any{
			"uid":                uid,
			"scheduleCheckpoint": user.ScheduleCheckpoint,
			"fences":             user.Fences,
		})
	}
}

func handleDurableRebuildOperationGet(deps *ServerDeps, owner bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		uid := r.PathValue("uid")
		if owner {
			if actor, ok := ActorFromRequest(r); ok {
				uid = actor.UID
			}
		}
		if !previewIDPattern.MatchString(id) || uid == "" {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Rebuild operation not found"})
			return
		}
		op, err := deps.Store.Journal.GetOperation(r.Context(), id)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if op == nil || ptrStringValue(op.InputUID) != uid {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Rebuild operation not found"})
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{
			"operationId":           op.ID,
			"sourceAssignmentEpoch": op.Input["expectedSourceEpoch"],
			"sourceSha":             op.Input["sourceSha"],
			"manifestDigest":        op.Input["manifestDigest"],
			"toGatewayId":           op.Input["toGatewayId"],
			"openclawVersion":       op.Input["openclawVersion"],
			"targetRelease":         op.Input["targetRelease"],
			"status":                op.Status,
			"acceptedAt":            op.CreatedAt,
			"acceptedBy":            op.CreatedBy,
			"completedAt":           op.CompletedAt,
			"steps":                 op.Steps,
			"result":                op.Output,
		})
	}
}

func handleOwnerRebuildSource(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		actor, ok := ActorFromRequest(r)
		if !ok || actor.UID == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthenticated"})
			return
		}
		user, err := deps.Store.Users.Get(r.Context(), actor.UID)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if user == nil || user.Gateway == nil || user.Gateway.GatewayID == "" {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "An active owned Builder is required"})
			return
		}
		assignments, _ := deps.Store.Gateways.ListAssignmentsForUID(r.Context(), actor.UID)
		var epoch int
		for _, a := range assignments {
			if a.GatewayID == user.Gateway.GatewayID && a.State == "serving" {
				epoch = a.Epoch
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{
			"sourceGatewayId":       user.Gateway.GatewayID,
			"sourceAssignmentEpoch": epoch,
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

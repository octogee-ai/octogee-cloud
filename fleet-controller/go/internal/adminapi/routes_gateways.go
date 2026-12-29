package adminapi

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

type GatewayBuildSummary struct {
	Tag      string `json:"tag"`
	PushedAt string `json:"pushedAt"`
	Digest   string `json:"digest"`
}

type ReleaseAuthority interface {
	ResolveBySourceSHA(ctx context.Context, sourceSHA string) (*ResolvedGatewayRelease, error)
}

type ResolvedGatewayRelease struct {
	OpenClawVersion     string         `json:"openclawVersion"`
	OpenClawSourceSHA   string         `json:"openclawSourceSha,omitempty"`
	OpenClawUpstreamRef string         `json:"openclawUpstreamRef,omitempty"`
	SourceSHA           string         `json:"sourceSha"`
	ManifestDigest      string         `json:"manifestDigest"`
	PayloadHash         string         `json:"payloadHash"`
	Artifact            map[string]any `json:"artifact"`
	Payload             map[string]any `json:"payload"`
}

var allowedBuildServices = map[string]bool{
	"octogee-gateway":         true,
	"octogee-gateway-builder": true,
	"gateway-edge":            true,
}

func handleListGateways(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		includeRetired := isTruthyQuery(r, "all")
		roots, err := deps.Store.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{})
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		runtimes, err := deps.Store.FleetRegistry.List(ctx, "")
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
		sleepByGw := map[string]*platformstate.GatewaySleepState{}
		if deps.Store.SleepState != nil {
			sleepRows, sErr := deps.Store.SleepState.List(ctx)
			if sErr != nil {
				writeClientError(w, http.StatusInternalServerError, errInternalError, sErr.Error())
				return
			}
			for i := range sleepRows {
				sleepByGw[sleepRows[i].GatewayID] = &sleepRows[i]
			}
		}
		rtMap := make(map[string]platformstate.FleetRegistryRecord, len(runtimes))
		for _, rt := range runtimes {
			rtMap[rt.GatewayID] = rt
		}
		assignByGw := map[string][]platformstate.GatewayAssignment{}
		for _, a := range assignments {
			assignByGw[a.GatewayID] = append(assignByGw[a.GatewayID], a)
		}

		var diagByGw map[string]kube.GatewayPodDiagnostics
		if deps.ReadGatewayPodDiagnosticsBatch != nil {
			ids := make([]string, 0, len(roots))
			for _, root := range roots {
				ids = append(ids, root.GatewayID)
			}
			diagByGw, _ = deps.ReadGatewayPodDiagnosticsBatch(ctx, ids)
		}

		now := deps.Now()
		gateways := make([]map[string]any, 0, len(roots))
		for _, root := range roots {
			rt, hasRT := rtMap[root.GatewayID]
			gwAssign := assignByGw[root.GatewayID]
			entry := map[string]any{
				"desiredRelease":    root.DesiredRelease,
				"liveRelease":       root.LiveRelease,
				"latestRelease":     root.LatestRelease,
				"ownerUid":          root.OwnerUID,
				"builderSlug":       root.BuilderSlug,
				"sizingProfile":     root.SizingProfile,
				"agentStoreShardId": root.AgentStoreShardID,
				"assignedCount":     len(gwAssign),
				"retirementClaim":   root.RetirementClaim,
				"hasFleetRegistry":  hasRT,
				"sharedPoolMember": root.GatewayClass == "shared" && isValidGatewayID(root.GatewayID) &&
					(root.DesiredStatus == "running" || root.DesiredStatus == "draining" || root.DesiredStatus == "paused"),
			}
			if hasRT && rt.VM != nil {
				entry["vm"] = rt.VM
			}
			if hasRT && rt.Kubernetes != nil {
				entry["kubernetes"] = rt.Kubernetes
			}
			if d, ok := diagByGw[root.GatewayID]; ok {
				entry["podDiagnostics"] = d
			}
			enrichGatewaySummary(entry, root, rt, users, gwAssign, now.UnixMilli(), sleepByGw[root.GatewayID])
			gateways = append(gateways, entry)
		}
		// Retirement receipts decide which targets still need operator
		// attention. Project all roots before filtering the public list.
		rows, err := deps.Store.Journal.GetOperations(ctx, disposableOperationIDs(gateways, users))
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		operations := slices.Collect(maps.Values(rows))
		views, capacity := disposableFleetView(gateways, users, operations, now.UnixMilli())
		if !includeRetired {
			visible := disposableVisibleRetired(gateways, views, operations)
			gateways = slices.DeleteFunc(gateways, func(g map[string]any) bool {
				return g["desiredStatus"] == "retired" && !visible[asString(g["gatewayId"])]
			})
			capacity["disposableInstances"], capacity["byTier"] = disposableTiers(gateways)
		}
		for _, g := range gateways {
			delete(g, "retirementClaim")
			delete(g, "hasFleetRegistry")
			delete(g, "sharedPoolMember")
		}
		sort.Slice(gateways, func(i, j int) bool {
			return asString(gateways[i]["gatewayId"]) < asString(gateways[j]["gatewayId"])
		})

		writeJSON(w, http.StatusOK, map[string]any{
			"gateways":           gateways,
			"isolatedRuntimes":   views,
			"disposableCapacity": capacity,
			"stats":              rollupFleetStats(gateways),
			"namespace":          deps.Namespace,
			"generatedAt":        now.UTC().Format(time.RFC3339Nano),
		})
	}
}

func handleGetGatewayDetails(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		id := r.PathValue("id")
		root, err := deps.Store.Gateways.GetRoot(ctx, id)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if root == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": errGwNotFound, "gatewayId": id})
			return
		}
		rt, _ := deps.Store.FleetRegistry.Get(ctx, id)
		users, _ := deps.Store.Users.ListAll(ctx)
		ops, _ := deps.Store.Journal.ListOperationsByGateway(ctx, id, 50)

		mountedSet := map[string]bool{}
		if rt != nil {
			if mc, ok := rt.Heartbeat["mountedCustomers"].([]any); ok {
				for _, m := range mc {
					if s, ok := m.(string); ok {
						mountedSet[s] = true
					}
				}
			}
		}
		var mountedUsers []map[string]any
		for _, u := range users {
			slug := ptrStringValue(u.Slug)
			if slug == "" || !mountedSet[slug] {
				continue
			}
			mountedUsers = append(mountedUsers, map[string]any{
				"uid":       u.UID,
				"slug":      slug,
				"gatewayId": id,
			})
		}
		sort.Slice(mountedUsers, func(i, j int) bool {
			return asString(mountedUsers[i]["slug"]) < asString(mountedUsers[j]["slug"])
		})
		if mountedUsers == nil {
			mountedUsers = []map[string]any{}
		}
		sort.Slice(ops, func(i, j int) bool { return ops[i].CreatedAt > ops[j].CreatedAt })
		if len(ops) > 20 {
			ops = ops[:20]
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"mountedUsers":     mountedUsers,
			"recentOperations": ops,
			"control": map[string]any{
				"gatewayId":      root.GatewayID,
				"gatewayClass":   root.GatewayClass,
				"imageProfile":   root.ImageProfile,
				"desiredStatus":  root.DesiredStatus,
				"latestRelease":  root.LatestRelease,
				"desiredRelease": root.DesiredRelease,
				"liveRelease":    root.LiveRelease,
				"runtime":        rt,
			},
			"generatedAt": deps.Now().UTC().Format(time.RFC3339Nano),
		})
	}
}

func handleCreateGateway(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		body, err := decodeJSONObjectBody(r)
		if err != nil {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		gwID, _ := body["gatewayId"].(string)
		if !isValidGatewayID(gwID) {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, "valid gatewayId is required")
			return
		}
		if err := onlyFields(body, "gatewayId", "sourceSha", "gatewayClass", "imageProfile"); err != nil {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		gwClass, _ := body["gatewayClass"].(string)
		if gwClass == "" {
			gwClass = "shared"
		}
		if gwClass != "shared" {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, `gatewayClass must be "shared": isolated gateways are created by activation`)
			return
		}
		if len(gwID) > 32 || !strings.HasPrefix(gwID, "shared-") || strings.Contains(strings.TrimPrefix(gwID, "shared-"), "-") {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, "invalid gateway ID for class")
			return
		}
		imageProfile, _ := body["imageProfile"].(string)
		if imageProfile == "" {
			imageProfile = "standard"
		}
		if imageProfile != "standard" {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, "imageProfile does not match gatewayClass")
			return
		}
		gwSA := deps.GatewayServiceAccount
		if gwSA == "" {
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"error": "GATEWAY_SERVICE_ACCOUNT not configured — admin cannot provision gateway auth-token secret",
			})
			return
		}
		var artifact map[string]any
		sourceSHA, _ := body["sourceSha"].(string)
		if sourceSHA != "" {
			if deps.ReleaseAuthority == nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "immutable build manifests are unavailable"})
				return
			}
			resolved, rErr := deps.ReleaseAuthority.ResolveBySourceSHA(ctx, sourceSHA)
			if rErr != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": rErr.Error()})
				return
			}
			artifact = resolved.Artifact
		} else {
			artifact = deps.PlatformArtifact
		}
		if artifact == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "immutable platform release unavailable"})
			return
		}
		actorUID := "unknown"
		if actor, ok := ActorFromRequest(r); ok && actor.UID != "" {
			actorUID = actor.UID
		}
		atMs := deps.Now().UnixMilli()
		imageTag := asString(artifact["imageTag"])

		input := MutationInput{
			Req:             r,
			What:            "add gateway",
			Why:             adminFleetRequestReason,
			Target:          map[string]any{"gatewayId": gwID},
			PreActionStatus: map[string]any{"exists": false},
			Mutation: map[string]any{
				"kind":          "add-gateway",
				"gatewayId":     gwID,
				"gatewayClass":  gwClass,
				"imageProfile":  imageProfile,
				"desiredStatus": "running",
				"imageTag":      imageTag,
			},
		}
		var outResp map[string]any
		checkAvailable := func() (bool, int, any, error) {
			existing, err := deps.Store.Gateways.GetRoot(ctx, gwID)
			if err != nil {
				return false, 0, nil, err
			}
			if existing != nil {
				return true, http.StatusConflict, map[string]any{"error": "gateway already exists", "gatewayId": gwID}, nil
			}
			return false, 0, nil, nil
		}
		if respondMutationOutcome(w, r, deps.Auditor, input, http.StatusAccepted, checkAvailable, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			if conflict, status, body, err := checkAvailable(); err != nil {
				return nil, MutationClassification{Outcome: "failed", Error: err.Error()}, err
			} else if conflict {
				return nil, MutationClassification{Outcome: "failed", Error: "gateway already exists"}, &HTTPRefusalError{Status: status, Body: body.(map[string]any)}
			}
			if deps.ProvisionGatewayAuthSecret != nil {
				if pErr := deps.ProvisionGatewayAuthSecret(ctx, gwID, gwSA); pErr != nil {
					return nil, MutationClassification{Outcome: "failed", Error: pErr.Error()}, pErr
				}
			}
			var opID string
			txErr := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.fleet.addGateway"}, func(tx *platformstate.Store) error {
				payload := artifact
				payloadHash := helm.CanonicalFingerprint(payload)
				if err := tx.Gateways.CreateRoot(ctx, map[string]any{
					"gatewayId":           gwID,
					"createdAt":           atMs,
					"createdBy":           actorUID,
					"updatedAt":           atMs,
					"updatedBy":           actorUID,
					"latestRelease":       1,
					"desiredRelease":      1,
					"desiredStatus":       "running",
					"configSchemaVersion": 1,
					"gatewayClass":        gwClass,
					"imageProfile":        imageProfile,
				}); err != nil {
					return err
				}
				if err := tx.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
					GatewayID:   gwID,
					Release:     1,
					CreatedAt:   atMs,
					CreatedBy:   actorUID,
					PayloadHash: payloadHash,
					Payload:     payload,
				}); err != nil {
					return err
				}
				enqueued, err := tx.Journal.EnqueueOperation(ctx, map[string]any{
					"kind":      "add-gateway",
					"status":    "pending",
					"createdBy": actorUID,
					"createdAt": atMs,
					"gatewayId": gwID,
					"input": map[string]any{
						"gatewayId":    gwID,
						"gatewayClass": gwClass,
						"imageTag":     imageTag,
					},
					"steps": []any{},
				})
				if err != nil {
					return err
				}
				opID = enqueued
				return nil
			})
			if txErr != nil {
				if st, ok := mapPlatformErrorStatus(txErr); ok {
					return nil, MutationClassification{Outcome: "failed", Error: txErr.Error()}, &HTTPRefusalError{
						Status: st,
						Body:   map[string]any{"error": txErr.Error(), "gatewayId": gwID},
					}
				}
				return nil, MutationClassification{Outcome: "failed", Error: txErr.Error()}, txErr
			}
			outResp = map[string]any{
				"gatewayId":   gwID,
				"sourceSha":   sourceSHA,
				"release":     1,
				"imageTag":    imageTag,
				"operationId": opID,
			}
			return outResp, MutationClassification{Outcome: "completed"}, nil
		}) {
			return
		}
		_ = outResp
	}
}

func handlePatchGateway(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		id := r.PathValue("id")
		body, err := decodeJSONObjectBody(r)
		if err != nil {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		root, err := deps.Store.Gateways.GetRoot(ctx, id)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if root == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": errGwNotFound, "gatewayId": id})
			return
		}
		if asString(body["desiredStatus"]) == "paused" && root.Allocation != nil && root.Allocation.EphemeralHomeGiB != nil {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":     "return this builder to a shared gateway before pausing its ephemeral home",
				"gatewayId": id,
			})
			return
		}
		if err := onlyFields(body, "desiredStatus", "desiredRelease"); err != nil {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		patch := map[string]any{}
		if rawStatus, ok := body["desiredStatus"]; ok {
			s, isStr := rawStatus.(string)
			if !isStr || (s != "running" && s != "draining" && s != "paused") {
				writeClientError(w, http.StatusBadRequest, errInvalidRequest, `desiredStatus must be "running", "draining", or "paused"`)
				return
			}
			patch["desiredStatus"] = s
		}
		if rawRel, ok := body["desiredRelease"]; ok {
			n, isNum := parseJSONNumberInt64(rawRel)
			if !isNum || n < 1 || int(n) > root.LatestRelease {
				writeClientError(w, http.StatusBadRequest, errInvalidRequest, "desiredRelease out of range")
				return
			}
			patch["desiredRelease"] = int(n)
		}
		if len(patch) == 0 {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, "no patch fields provided")
			return
		}
		actorUID := "unknown"
		if actor, ok := ActorFromRequest(r); ok && actor.UID != "" {
			actorUID = actor.UID
		}
		updatedFields := make([]string, 0, len(patch))
		for k := range patch {
			updatedFields = append(updatedFields, k)
		}
		sort.Strings(updatedFields)

		input := MutationInput{
			Req:             r,
			What:            "update gateway desired configuration",
			Why:             adminFleetRequestReason,
			Target:          map[string]any{"gatewayId": id},
			PreActionStatus: map[string]any{"desiredStatus": root.DesiredStatus, "desiredRelease": root.DesiredRelease},
			Mutation:        map[string]any{"kind": "patch-gateway", "gatewayId": id, "patch": patch},
		}
		respondMutationOutcome(w, r, deps.Auditor, input, http.StatusAccepted, func() (bool, int, any, error) {
			cur, gErr := deps.Store.Gateways.GetRoot(ctx, id)
			if gErr != nil {
				return false, 0, nil, gErr
			}
			if cur == nil || cur.DesiredStatus == "retired" {
				return true, http.StatusConflict, map[string]any{"error": "gateway is retired or missing", "gatewayId": id}, nil
			}
			return false, 0, nil, nil
		}, func(claim AuditClaim) (map[string]any, MutationClassification, error) {
			patchCopy := map[string]any{
				"updatedAt": deps.Now().UnixMilli(),
				"updatedBy": actorUID,
			}
			for k, v := range patch {
				patchCopy[k] = v
			}
			pErr := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.fleet.patch-gateway"}, func(tx *platformstate.Store) error {
				if err := refuseDuringRuntimeRestart(ctx, tx, root); err != nil {
					return err
				}
				var sleepState *platformstate.GatewaySleepState
				if newDesired, ok := patch["desiredRelease"].(int); ok {
					if err := refuseSharedReleaseDuringMove(ctx, tx, root); err != nil {
						return err
					}
					if root.LiveRelease != nil && newDesired != *root.LiveRelease {
						effectiveRoot := *root
						if status, ok := patch["desiredStatus"].(string); ok {
							effectiveRoot.DesiredStatus = status
						}
						if err := refuseReleaseForStoppedComputer(ctx, tx, &effectiveRoot, newDesired); err != nil {
							return err
						}
					}
					var err error
					sleepState, err = readSleepStateForReleaseChange(ctx, tx, id)
					if err != nil {
						return err
					}
				}
				if status, ok := patch["desiredStatus"].(string); ok {
					if err := refuseStatusDuringMove(ctx, tx, id, status); err != nil {
						return err
					}
				}
				if err := tx.Gateways.PatchRoot(ctx, id, patchCopy, &platformstate.GatewayRootFence{
					Revision:        root.Revision,
					DesiredStatuses: []string{"running", "draining", "paused"},
				}); err != nil {
					return err
				}
				if newDesired, ok := patch["desiredRelease"].(int); ok {
					return invalidateSnapshotOnReleaseChange(ctx, tx, id, sleepState, newDesired, deps.Now().UnixMilli())
				}
				return nil
			})
			if pErr != nil {
				var refusal *HTTPRefusalError
				if errors.As(pErr, &refusal) {
					return nil, MutationClassification{Outcome: "failed", Error: pErr.Error()}, pErr
				}
				if st, ok := mapPlatformErrorStatus(pErr); ok {
					return nil, MutationClassification{Outcome: "failed", Error: pErr.Error()}, &HTTPRefusalError{
						Status: st,
						Body:   map[string]any{"error": pErr.Error(), "gatewayId": id},
					}
				}
				return nil, MutationClassification{Outcome: "failed", Error: pErr.Error()}, pErr
			}
			return map[string]any{
				"gatewayId":   id,
				"updated":     updatedFields,
				"operationId": claim.AuditID,
			}, MutationClassification{Outcome: "completed"}, nil
		})
	}
}

func handleDeleteGateway(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		id := r.PathValue("id")
		retainData := isTruthyQuery(r, "retainData")
		retainSA := isTruthyQuery(r, "retainServiceAccount")
		force := isTruthyQuery(r, "force")
		deleteHome := isTruthyQuery(r, "deleteHome")

		root, err := deps.Store.Gateways.GetRoot(ctx, id)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if root == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": errGwNotFound, "gatewayId": id})
			return
		}
		if root.DesiredStatus == "retired" {
			var claimOpID string
			if root.RetirementClaim != nil {
				claimOpID, _ = root.RetirementClaim["operationId"].(string)
			}
			if claimOpID != "" {
				op, _ := deps.Store.Journal.GetOperation(ctx, claimOpID)
				if op != nil && op.Kind == "retire-gateway" && op.Input["gatewayId"] == id && op.Status == "failed" {
					if retainData || retainSA || force || deleteHome {
						writeJSON(w, http.StatusConflict, map[string]any{
							"code":        "retire-retry-takes-no-options",
							"error":       "a failed retire is driven again as it was first requested; send the request without options",
							"gatewayId":   id,
							"operationId": claimOpID,
						})
						return
					}
					input := MutationInput{
						Req:             r,
						What:            "retry gateway retirement",
						Why:             adminFleetRequestReason,
						Target:          map[string]any{"gatewayId": id},
						PreActionStatus: map[string]any{"desiredStatus": root.DesiredStatus},
						Mutation:        map[string]any{"kind": "retire-gateway", "gatewayId": id, "retryOperationId": claimOpID},
					}
					respondMutationOutcome(w, r, deps.Auditor, input, http.StatusAccepted, nil, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
						if pErr := deps.Store.Journal.PatchOperation(ctx, claimOpID, map[string]any{
							"status":      "pending",
							"completedAt": platformstate.Clear,
							"error":       platformstate.Clear,
						}, &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{"failed"}}); pErr != nil {
							return nil, MutationClassification{Outcome: "failed", Error: pErr.Error()}, pErr
						}
						return map[string]any{"gatewayId": id, "operationId": claimOpID, "retried": true}, MutationClassification{Outcome: "completed"}, nil
					})
					return
				}
			}
			writeJSON(w, http.StatusConflict, map[string]any{"error": "gateway already retired", "operationId": claimOpID, "gatewayId": id})
			return
		}

		empty, err := deps.Store.Gateways.IsEmpty(ctx, id)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if !empty && !force {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":     fmt.Sprintf("gateway %s still has assigned users", id),
				"gatewayId": id,
			})
			return
		}
		actorUID := "unknown"
		if actor, ok := ActorFromRequest(r); ok && actor.UID != "" {
			actorUID = actor.UID
		}
		opID := newUUIDLike()
		atMs := deps.Now().UnixMilli()
		mut := map[string]any{"kind": "retire-gateway", "gatewayId": id}
		if retainData {
			mut["retainData"] = true
		}
		if retainSA {
			mut["retainServiceAccount"] = true
		}
		input := MutationInput{
			Req:             r,
			What:            "retire gateway",
			Why:             adminFleetRequestReason,
			Target:          map[string]any{"gatewayId": id},
			PreActionStatus: map[string]any{"desiredStatus": root.DesiredStatus, "desiredRelease": root.DesiredRelease},
			Mutation:        mut,
		}
		respondMutationOutcome(w, r, deps.Auditor, input, http.StatusAccepted, nil, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			txErr := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.fleet.retireGateway"}, func(tx *platformstate.Store) error {
				if isEmpty, eErr := tx.Gateways.IsEmpty(ctx, id); eErr != nil {
					return eErr
				} else if !isEmpty {
					return fmt.Errorf("gateway %s still has assigned users", id)
				}
				opInput := map[string]any{"gatewayId": id}
				if retainData {
					opInput["retainData"] = true
				}
				if retainSA {
					opInput["retainServiceAccount"] = true
				}
				return ClaimRetirement(ctx, tx, root, opID, actorUID, atMs, opInput)
			})
			if txErr != nil {
				return nil, MutationClassification{Outcome: "failed", Error: txErr.Error()}, &HTTPRefusalError{
					Status: http.StatusConflict,
					Body:   map[string]any{"error": txErr.Error(), "gatewayId": id},
				}
			}
			return map[string]any{
				"gatewayId":            id,
				"operationId":          opID,
				"retainData":           retainData,
				"retainServiceAccount": retainSA,
			}, MutationClassification{Outcome: "completed"}, nil
		})
	}
}

func handleRestartGateway(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		id := r.PathValue("id")
		root, err := deps.Store.Gateways.GetRoot(ctx, id)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if root == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": errGwNotFound, "gatewayId": id})
			return
		}
		if root.DesiredStatus == "retired" {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "cannot restart a retired gateway", "gatewayId": id})
			return
		}
		if root.Allocation != nil && root.Allocation.EphemeralHomeGiB != nil {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "return this builder to a shared gateway before restarting its ephemeral home", "gatewayId": id})
			return
		}
		rt, err := deps.Store.FleetRegistry.Get(ctx, id)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, "gateway runtime unavailable")
			return
		}
		if rt != nil && ptrStringValue(rt.Runtime) == "gce-vm" {
			writeJSON(w, http.StatusConflict, map[string]any{
				"code":      "gateway-restart-unsupported-runtime",
				"error":     fmt.Sprintf("gateway restart works on a pod gateway only; %s runs on a VM, which has no restart path", id),
				"gatewayId": id,
				"runtime":   "gce-vm",
			})
			return
		}
		actorUID := "unknown"
		if actor, ok := ActorFromRequest(r); ok && actor.UID != "" {
			actorUID = actor.UID
		}
		input := MutationInput{
			Req:             r,
			What:            "restart gateway",
			Why:             adminFleetRequestReason,
			Target:          map[string]any{"gatewayId": id},
			PreActionStatus: map[string]any{"desiredStatus": root.DesiredStatus, "desiredRelease": root.DesiredRelease},
			Mutation:        map[string]any{"kind": "restart-gateway", "gatewayId": id},
		}
		respondMutationOutcome(w, r, deps.Auditor, input, http.StatusAccepted, nil, func(claim AuditClaim) (map[string]any, MutationClassification, error) {
			opID, err := deps.Store.Journal.EnqueueOperation(ctx, map[string]any{
				"kind":      "restart-gateway",
				"status":    "pending",
				"createdBy": actorUID,
				"createdAt": deps.Now().UnixMilli(),
				"gatewayId": id,
				"input":     map[string]any{"gatewayId": id, "auditId": claim.AuditID, "release": root.DesiredRelease},
				"steps":     []any{},
			})
			if err != nil {
				return nil, MutationClassification{Outcome: "failed", Error: err.Error()}, err
			}
			return map[string]any{"gatewayId": id, "operationId": opID}, MutationClassification{Outcome: "completed"}, nil
		})
	}
}

// Keep the root locked from the ownership check through AppendRelease.
// Neither a restart nor retirement changes latestRelease.
func checkGatewayReleaseAppend(ctx context.Context, tx *platformstate.Store, id string, sourceRelease int) error {
	root, err := tx.Gateways.GetRootForUpdate(ctx, id)
	if err != nil {
		return err
	}
	if root == nil || root.DesiredStatus == "retired" || root.RetirementClaim != nil {
		return sharedRefusal("gateway-retired", "gateway is retired or missing")
	}
	if root.Allocation != nil && root.Allocation.EphemeralHomeGiB != nil {
		return sharedRefusal("ephemeral-home-in-place-deploy", "return this builder to a shared gateway before deploying to its ephemeral home")
	}
	if err := refuseDuringRuntimeRestart(ctx, tx, root); err != nil {
		return err
	}
	if err := refuseSharedReleaseDuringMove(ctx, tx, root); err != nil {
		return err
	}
	if root.DesiredStatus != "paused" {
		sourceRelease = 0
	}
	return refuseReleaseForStoppedComputer(ctx, tx, root, sourceRelease)
}

func refuseReleaseForStoppedComputer(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, release int) error {
	if root.GatewayClass != "isolated" || root.LiveRelease == nil {
		return nil
	}
	rt, err := tx.FleetRegistry.Get(ctx, root.GatewayID)
	if err != nil {
		return err
	}
	if rt == nil || ptrStringValue(rt.Runtime) != "gce-vm" {
		return nil
	}
	paused := root.DesiredStatus == "paused"
	running := rt.VM["status"] == "RUNNING"
	if rt.ParkUnsettled() || paused && running {
		// An assigned computer's park cannot settle while a new release is waiting.
		return sharedRefusal("computer-park-unsettled", "the gateway's computer is still settling a park and cannot take a new release; retry in a few seconds; if it stays this way, set desiredRelease back to the installed release or check the controller's error for this gateway")
	}
	if running || paused && release == *root.LiveRelease {
		return nil
	}
	return sharedRefusal("computer-not-running", "the gateway's computer is not running and cannot install a release; wake it and deploy once it runs, use prewarm-guest-release while it is parked, or set desiredRelease back to the installed release if the wake is stuck")
}

var deployOwnerPattern = regexp.MustCompile(`^[^/\s]{1,128}$`)

func parseDeploy(body map[string]any) (sourceSHA, owner string, err error) {
	sourceSHA, fields := asString(body["sourceSha"]), 1
	if !sourceSHAPattern.MatchString(sourceSHA) {
		return "", "", errors.New("sourceSha must be a 40-char commit SHA")
	}
	if value, set := body["environmentBuilderOwnerUid"]; set {
		if owner = asString(value); !deployOwnerPattern.MatchString(owner) {
			return "", "", errors.New("environmentBuilderOwnerUid must name one owner")
		}
		fields++
	}
	if len(body) != fields {
		return "", "", errors.New("deploy accepts only sourceSha and environmentBuilderOwnerUid")
	}
	return sourceSHA, owner, nil
}

func refuseAutomaticDeploy(ctx context.Context, tx *platformstate.Store, id, owner string, target map[string]any, now int64) error {
	root, err := tx.Gateways.GetRoot(ctx, id)
	if err != nil {
		return err
	}
	if root.GatewayClass != "isolated" || ptrStringValue(root.OwnerUID) != owner {
		return rebuildConflict("Builder rollout owner has changed")
	}
	durable, err := HasDurableSelection(ctx, tx, owner)
	if err != nil {
		return err
	}
	if durable {
		return rebuildConflict("Builder has an accepted durable release selection")
	}
	if err := refuseWhilePreparingRebuild(ctx, tx, owner, "", now); err != nil {
		return err
	}
	if root.LiveRelease == nil {
		return nil
	}
	live, err := tx.Gateways.GetRelease(ctx, id, *root.LiveRelease)
	if err != nil {
		return err
	}
	if live == nil || live.PayloadHash != helm.CanonicalFingerprint(live.Payload) {
		return rebuildConflict("The Builder's live release cannot be verified")
	}
	current, next := asString(live.Payload["openclawSourceSha"]), asString(target["openclawSourceSha"])
	if current != "" && next != "" && current != next {
		return rebuildConflict("Changing the OpenClaw build on an existing Builder requires durable rebuild")
	}
	return nil
}

func handleDeployGateway(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		id := r.PathValue("id")
		body, err := decodeJSONObjectBody(r)
		if err != nil {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		sourceSHA, owner, err := parseDeploy(body)
		if err != nil {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		root, err := deps.Store.Gateways.GetRoot(ctx, id)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if root == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": errGwNotFound, "gatewayId": id})
			return
		}
		if root.DesiredStatus == "retired" {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "cannot deploy to a retired gateway", "gatewayId": id})
			return
		}
		if root.Allocation != nil && root.Allocation.EphemeralHomeGiB != nil {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":     "return this builder to a shared gateway before deploying to its ephemeral home",
				"gatewayId": id,
			})
			return
		}
		if deps.ReleaseAuthority == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "immutable build manifests are unavailable"})
			return
		}
		resolved, rErr := deps.ReleaseAuthority.ResolveBySourceSHA(ctx, sourceSHA)
		if rErr != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": rErr.Error()})
			return
		}
		actorUID := "unknown"
		if actor, ok := ActorFromRequest(r); ok && actor.UID != "" {
			actorUID = actor.UID
		}
		origin := "operator"
		mutation := map[string]any{"kind": "deploy-gateway-build", "gatewayId": id, "sourceSha": sourceSHA, "manifestDigest": resolved.ManifestDigest}
		rollout := map[string]any{"gatewayId": id, "sourceSha": sourceSHA}
		operation := map[string]any{"kind": "rollout", "status": "pending", "createdBy": actorUID, "gatewayId": id, "input": rollout, "steps": []any{}}
		if owner != "" {
			origin = "automatic"
			mutation["environmentBuilderOwnerUid"] = owner
			rollout["uid"], rollout["environmentRollout"] = owner, true
			operation["inputUid"] = owner
		}
		operation["origin"] = origin
		input := MutationInput{
			Req:             r,
			What:            "deploy build to gateway",
			Why:             adminFleetRequestReason,
			Target:          map[string]any{"gatewayId": id},
			PreActionStatus: map[string]any{"desiredStatus": root.DesiredStatus, "desiredRelease": root.DesiredRelease, "latestRelease": root.LatestRelease},
			Mutation:        mutation,
		}
		respondMutationOutcome(w, r, deps.Auditor, input, http.StatusAccepted, nil, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			atMs := deps.Now().UnixMilli()
			srcRel := root.LatestRelease
			note := origin + " deployment of " + sourceSHA
			var rel int
			var opID string
			txErr := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.fleet.deploy"}, func(tx *platformstate.Store) error {
				if err := checkGatewayReleaseAppend(ctx, tx, id, 0); err != nil {
					return err
				}
				if owner != "" {
					if err := refuseAutomaticDeploy(ctx, tx, id, owner, resolved.Payload, atMs); err != nil {
						return err
					}
				}
				sleepState, err := readSleepStateForReleaseChange(ctx, tx, id)
				if err != nil {
					return err
				}
				newRel, err := tx.Gateways.AppendRelease(ctx, platformstate.AppendGatewayReleaseInput{
					GatewayID:             id,
					ExpectedLatestRelease: root.LatestRelease,
					CreatedAt:             atMs,
					CreatedBy:             actorUID,
					SourceRelease:         &srcRel,
					Note:                  &note,
					Payload:               resolved.Payload,
					PayloadHash:           resolved.PayloadHash,
					Activate:              true,
					UpdatedBy:             actorUID,
				})
				if err != nil {
					return err
				}
				rel = newRel
				if err := invalidateSnapshotOnReleaseChange(ctx, tx, id, sleepState, newRel, atMs); err != nil {
					return err
				}
				operation["createdAt"], rollout["targetRelease"] = atMs, newRel
				enq, err := tx.Journal.EnqueueOperation(ctx, operation)
				if err != nil {
					return err
				}
				opID = enq
				return nil
			})
			if txErr != nil {
				return nil, MutationClassification{Outcome: "failed", Error: txErr.Error()}, txErr
			}
			return map[string]any{
				"gatewayId":   id,
				"sourceSha":   sourceSHA,
				"release":     rel,
				"operationId": opID,
			}, MutationClassification{Outcome: "completed"}, nil
		})
	}
}

func handleListGatewayReleases(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		id := r.PathValue("id")
		root, err := deps.Store.Gateways.GetRoot(ctx, id)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if root == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": errGwNotFound, "gatewayId": id})
			return
		}
		releases, err := deps.Store.Gateways.ListReleases(ctx, id, false, 100)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if releases == nil {
			releases = []platformstate.GatewayRelease{}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"gatewayId":      id,
			"latestRelease":  root.LatestRelease,
			"desiredRelease": root.DesiredRelease,
			"liveRelease":    root.LiveRelease,
			"releases":       releases,
		})
	}
}

func handleRollbackGatewayRelease(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		id := r.PathValue("id")
		relStr := r.PathValue("n")
		relNum, err := strconv.Atoi(relStr)
		if err != nil || relNum < 1 {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, "release number must be a positive integer")
			return
		}
		body, _ := decodeJSONObjectBody(r)
		note := fmt.Sprintf("rollback to release %d", relNum)
		if n, ok := body["note"].(string); ok && strings.TrimSpace(n) != "" {
			note = strings.TrimSpace(n)
		}
		root, err := deps.Store.Gateways.GetRoot(ctx, id)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if root == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": errGwNotFound, "gatewayId": id})
			return
		}
		if root.Allocation != nil && root.Allocation.EphemeralHomeGiB != nil {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":     "return this builder to a shared gateway before deploying to its ephemeral home",
				"gatewayId": id,
			})
			return
		}
		targetRel, err := deps.Store.Gateways.GetRelease(ctx, id, relNum)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if targetRel == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "release not found", "gatewayId": id, "release": relNum})
			return
		}
		actorUID := "unknown"
		if actor, ok := ActorFromRequest(r); ok && actor.UID != "" {
			actorUID = actor.UID
		}
		input := MutationInput{
			Req:             r,
			What:            "roll back gateway release",
			Why:             adminFleetRequestReason,
			Target:          map[string]any{"gatewayId": id, "release": relNum},
			PreActionStatus: map[string]any{"latestRelease": root.LatestRelease, "desiredRelease": root.DesiredRelease},
			Mutation:        map[string]any{"kind": "rollback-gateway-release", "gatewayId": id, "sourceRelease": relNum, "note": note},
		}
		respondMutationOutcome(w, r, deps.Auditor, input, http.StatusAccepted, nil, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			atMs := deps.Now().UnixMilli()
			var appended int
			var opID string
			txErr := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.fleet.rollback"}, func(tx *platformstate.Store) error {
				if err := checkGatewayReleaseAppend(ctx, tx, id, relNum); err != nil {
					return err
				}
				sleepState, err := readSleepStateForReleaseChange(ctx, tx, id)
				if err != nil {
					return err
				}
				newRel, err := tx.Gateways.AppendRelease(ctx, platformstate.AppendGatewayReleaseInput{
					GatewayID:             id,
					ExpectedLatestRelease: root.LatestRelease,
					CreatedAt:             atMs,
					CreatedBy:             actorUID,
					SourceRelease:         &relNum,
					Note:                  &note,
					Payload:               targetRel.Payload,
					PayloadHash:           targetRel.PayloadHash,
					Activate:              true,
					UpdatedBy:             actorUID,
				})
				if err != nil {
					return err
				}
				appended = newRel
				if err := invalidateSnapshotOnReleaseChange(ctx, tx, id, sleepState, newRel, atMs); err != nil {
					return err
				}
				enq, err := tx.Journal.EnqueueOperation(ctx, map[string]any{
					"kind":      "rollout",
					"status":    "pending",
					"createdBy": actorUID,
					"createdAt": atMs,
					"gatewayId": id,
					"input":     map[string]any{"gatewayId": id, "targetRelease": newRel},
					"steps":     []any{},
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
			return map[string]any{
				"gatewayId":      id,
				"release":        appended,
				"operationId":    opID,
				"rolledBackFrom": relNum,
			}, MutationClassification{Outcome: "completed"}, nil
		})
	}
}

func handleListBuilds(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		service := r.URL.Query().Get("service")
		if service == "" {
			service = "octogee-gateway"
		}
		if !allowedBuildServices[service] {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":   "service must be one of the canonical Octogee gateway-pod images",
				"allowed": []string{"octogee-gateway", "octogee-gateway-builder", "gateway-edge"},
				"got":     service,
			})
			return
		}
		limit := parseIntQuery(r, "limit", 30, 1, 100)
		if deps.ListGatewayBuilds == nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"service":     service,
				"builds":      []any{},
				"generatedAt": deps.Now().UTC().Format(time.RFC3339Nano),
			})
			return
		}
		builds, err := deps.ListGatewayBuilds(r.Context(), service, limit)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{
				"error":   err.Error(),
				"service": service,
			})
			return
		}
		if builds == nil {
			builds = []GatewayBuildSummary{}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"service":     service,
			"builds":      builds,
			"generatedAt": deps.Now().UTC().Format(time.RFC3339Nano),
		})
	}
}

func handleGetGatewayReleaseBySHA(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sha := r.PathValue("sourceSha")
		if !sourceSHAPattern.MatchString(sha) {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, "sourceSha must be a 40-char commit SHA")
			return
		}
		if deps.ReleaseAuthority == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "immutable build manifests are unavailable"})
			return
		}
		resolved, err := deps.ReleaseAuthority.ResolveBySourceSHA(r.Context(), sha)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, resolved)
	}
}

// readSleepStateForReleaseChange reads gateway_sleep_state before any write in
// a platformstate transaction so post-write snapshot invalidation never trips
// TxSession's read-after-write guard.
func readSleepStateForReleaseChange(ctx context.Context, tx *platformstate.Store, gatewayID string) (*platformstate.GatewaySleepState, error) {
	if tx == nil || tx.SleepState == nil {
		return nil, nil
	}
	return tx.SleepState.Get(ctx, gatewayID)
}

func shouldInvalidateSnapshotOnReleaseChange(ss *platformstate.GatewaySleepState, newDesiredRelease int) bool {
	if ss == nil {
		return false
	}
	if ss.SnapshotRelease != nil && int64(newDesiredRelease) == *ss.SnapshotRelease {
		return false
	}
	if ss.SnapshotRef == nil && ss.SnapshotRelease == nil && ss.SleepState == platformstate.SleepStateAwake {
		return false
	}
	return true
}

func invalidateSnapshotOnReleaseChange(ctx context.Context, tx *platformstate.Store, gatewayID string, ss *platformstate.GatewaySleepState, newDesiredRelease int, nowMs int64) error {
	if tx == nil || tx.SleepState == nil || !shouldInvalidateSnapshotOnReleaseChange(ss, newDesiredRelease) {
		return nil
	}
	if err := tx.SleepState.InvalidateSnapshot(ctx, gatewayID, platformstate.WakeModeColdUpgrade, nowMs); err != nil {
		var missing *platformstate.MissingRecordError
		if errors.As(err, &missing) {
			return nil
		}
		return err
	}
	return nil
}

func refuseDuringRuntimeRestart(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot) error {
	if root.RuntimeRestartFence == nil {
		return nil
	}
	op, err := tx.Journal.GetOperation(ctx, asString(root.RuntimeRestartFence["attemptId"]))
	if err != nil || op == nil || op.Status != "pending" && op.Status != "running" {
		return err
	}
	return sharedRefusal("runtime-restart-in-flight", "runtime restart "+op.ID+" of the gateway is "+op.Status)
}

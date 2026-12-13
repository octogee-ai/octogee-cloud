package fleetbroker

import (
	"crypto/md5"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var (
	runtimeStateFileRe  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	openClawDoctorVerRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	vmInstanceIDRe      = regexp.MustCompile(`^\d+$`)
)

func registerRuntimeAndAnchorRoutes(mux *http.ServeMux, deps FleetDeps) {
	mux.HandleFunc("POST /system-config-status", func(w http.ResponseWriter, r *http.Request) {
		handleSystemConfigStatus(w, r, deps)
	})
	mux.HandleFunc("POST /prestop-flush", func(w http.ResponseWriter, r *http.Request) {
		handlePrestopFlush(w, r, deps)
	})
	mux.HandleFunc("POST /usage-event", func(w http.ResponseWriter, r *http.Request) {
		handleUsageEvent(w, r, deps)
	})
	mux.HandleFunc("POST /builder-runtime-state/download-url", func(w http.ResponseWriter, r *http.Request) {
		handleBuilderRuntimeStateDownloadURL(w, r, deps)
	})
	mux.HandleFunc("POST /builder-runtime-state/snapshot-urls", func(w http.ResponseWriter, r *http.Request) {
		handleBuilderRuntimeStateSnapshotURLs(w, r, deps)
	})
	mux.HandleFunc("POST /builder-runtime-state/prune", func(w http.ResponseWriter, r *http.Request) {
		handleBuilderRuntimeStatePrune(w, r, deps)
	})
	mux.HandleFunc("POST /computer-home/checkpoint-url", func(w http.ResponseWriter, r *http.Request) {
		handleComputerHomeCheckpointURL(w, r, deps)
	})
	mux.HandleFunc("POST /computer-home/commit", func(w http.ResponseWriter, r *http.Request) {
		handleComputerHomeCommit(w, r, deps)
	})
	mux.HandleFunc("POST /computer-home/download-url", func(w http.ResponseWriter, r *http.Request) {
		handleComputerHomeDownloadURL(w, r, deps)
	})
	mux.HandleFunc("POST /computer-home/prune", func(w http.ResponseWriter, r *http.Request) {
		handleComputerHomePrune(w, r, deps)
	})
	mux.HandleFunc("POST /openclaw-boot/claim", func(w http.ResponseWriter, r *http.Request) {
		handleOpenClawBootClaim(w, r, deps)
	})
	mux.HandleFunc("POST /openclaw-boot/doctor-current", func(w http.ResponseWriter, r *http.Request) {
		handleOpenClawBootDoctorCurrent(w, r, deps)
	})
	mux.HandleFunc("POST /openclaw-boot/doctor-complete", func(w http.ResponseWriter, r *http.Request) {
		handleOpenClawBootDoctorComplete(w, r, deps)
	})
	mux.HandleFunc("POST /openclaw-boot/healthy", func(w http.ResponseWriter, r *http.Request) {
		handleOpenClawBootHealthy(w, r, deps)
	})
	mux.HandleFunc("POST /ephemeral-writer/claim", func(w http.ResponseWriter, r *http.Request) {
		handleEphemeralWriterClaim(w, r, deps)
	})
	mux.HandleFunc("POST /schedule-checkpoint", func(w http.ResponseWriter, r *http.Request) {
		handleUserCheckpoint(w, r, deps, "scheduleCheckpoint")
	})
	mux.HandleFunc("POST /workspace-checkpoint", func(w http.ResponseWriter, r *http.Request) {
		handleUserCheckpoint(w, r, deps, "workspaceCheckpoint")
	})
	mux.HandleFunc("POST /vm-runtime", func(w http.ResponseWriter, r *http.Request) {
		handleVmRuntime(w, r, deps)
	})
	mux.HandleFunc("POST /computer-egress", func(w http.ResponseWriter, r *http.Request) {
		handleComputerEgress(w, r, deps)
	})
	mux.HandleFunc("POST /agent-anchors/report", func(w http.ResponseWriter, r *http.Request) {
		handleAgentAnchorsReport(w, r, deps)
	})
	mux.HandleFunc("POST /agent-anchors/read", func(w http.ResponseWriter, r *http.Request) {
		handleAgentAnchorsRead(w, r, deps)
	})
	mux.HandleFunc("POST /agent/chat-search", func(w http.ResponseWriter, r *http.Request) {
		handleAgentToolChatSearch(w, r, deps)
	})
	mux.HandleFunc("POST /agent/chat-history", func(w http.ResponseWriter, r *http.Request) {
		handleAgentToolChatHistory(w, r, deps)
	})
	mux.HandleFunc("POST /agent/web-search", func(w http.ResponseWriter, r *http.Request) {
		handleAgentToolWebSearch(w, r, deps)
	})
	mux.HandleFunc("POST /agent/web-extract", func(w http.ResponseWriter, r *http.Request) {
		handleAgentToolWebExtract(w, r, deps)
	})
	mux.HandleFunc("POST /agent/set-coach-identity", func(w http.ResponseWriter, r *http.Request) {
		handleAgentSetCoachIdentity(w, r, deps)
	})
}

func handleSystemConfigStatus(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	statusMap, _ := body["status"].(map[string]any)
	if statusMap == nil {
		server.WriteError(w, http.StatusBadRequest, "status object required")
		return
	}
	revisionID := stringField(body, "revisionId")
	if revisionID == "" {
		revisionID = bound.GatewayID
	}
	nowMs := time.Now().UnixMilli()
	if deps.Now != nil {
		nowMs = deps.Now().UnixMilli()
	}
	updated, err := RecordRevisionSystemConfigStatus(r.Context(), deps.Store, bound.GatewayID, revisionID, statusMap, bound.PodUID, bound.PodName, bound.OwnerUID, nowMs)
	if err != nil {
		server.WriteError(w, http.StatusConflict, "system_config_status_conflict")
		return
	}
	if !updated {
		server.WriteError(w, http.StatusNotFound, "not_found")
		return
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func handlePrestopFlush(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	root, err := deps.Store.GetGatewayRoot(r.Context(), bound.GatewayID)
	if err != nil || root == nil {
		server.WriteError(w, http.StatusNotFound, "gateway_not_found")
		return
	}
	nowMs := time.Now().UnixMilli()
	if deps.Now != nil {
		nowMs = deps.Now().UnixMilli()
	}
	flush := map[string]any{
		"podName":   bound.PodName,
		"podUid":    bound.PodUID,
		"flushedAt": nowMs,
		"status":    body["status"],
	}
	if err := deps.Store.PatchGatewayRoot(r.Context(), bound.GatewayID, map[string]any{"lastPreStopFlush": flush}, &platformstate.GatewayRootFence{Revision: root.Revision}); err != nil {
		server.WriteError(w, http.StatusConflict, "patch_conflict")
		return
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func handleUsageEvent(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	uid := stringField(body, "uid")
	if _, code, errCode := requireOwnedGatewayUser(r.Context(), deps, bound, uid); code != http.StatusOK {
		server.WriteError(w, code, errCode)
		return
	}
	if deps.UsageEventFn != nil {
		body["gatewayId"] = bound.GatewayID
		if err := deps.UsageEventFn(r.Context(), body); err != nil {
			server.WriteError(w, http.StatusInternalServerError, "usage_event_failed")
			return
		}
	}
	server.WriteJSON(w, http.StatusAccepted, map[string]any{"accepted": true})
}

func handleBuilderRuntimeStateDownloadURL(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	slug := stringField(body, "slug")
	objectPath := stringField(body, "gcsPath")
	if !isValidSlug(slug) {
		server.WriteError(w, http.StatusBadRequest, "valid slug required")
		return
	}
	user, err := deps.Store.FindUserBySlug(r.Context(), slug)
	if err != nil || user == nil || user.Gateway == nil || user.Gateway.GatewayID != bound.GatewayID {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return
	}
	if objectPath == "" {
		objectPath = "customers/" + slug + "/runtime-state/latest.tar.gz"
	}
	if !strings.HasPrefix(objectPath, "customers/"+slug+"/runtime-state/") || strings.Contains(objectPath, "..") {
		server.WriteError(w, http.StatusBadRequest, "invalid_runtime_state_path")
		return
	}
	if deps.Blobs == nil {
		server.WriteError(w, http.StatusServiceUnavailable, "blob_store_unavailable")
		return
	}
	now := time.Now()
	if deps.Now != nil {
		now = deps.Now()
	}
	signed, err := deps.Blobs.SignedURL(r.Context(), BlobSignedURLInput{
		Action:  "read",
		GCSPath: objectPath,
	}, now.Add(5*time.Minute))
	if err != nil {
		server.WriteError(w, http.StatusServiceUnavailable, "signed_url_failed")
		return
	}
	server.WriteJSON(w, http.StatusOK, signed)
}

func handleBuilderRuntimeStateSnapshotURLs(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	slug := stringField(body, "slug")
	if !isValidSlug(slug) {
		server.WriteError(w, http.StatusBadRequest, "valid slug required")
		return
	}
	user, err := deps.Store.FindUserBySlug(r.Context(), slug)
	if err != nil || user == nil || user.Gateway == nil || user.Gateway.GatewayID != bound.GatewayID {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return
	}
	if deps.Blobs == nil {
		server.WriteError(w, http.StatusServiceUnavailable, "blob_store_unavailable")
		return
	}
	now := time.Now()
	if deps.Now != nil {
		now = deps.Now()
	}
	livePath := "customers/" + slug + "/runtime-state/latest.tar.gz"
	live, err := deps.Blobs.SignedURL(r.Context(), BlobSignedURLInput{
		Action:      "write",
		GCSPath:     livePath,
		ContentType: "application/gzip",
	}, now.Add(5*time.Minute))
	if err != nil {
		server.WriteError(w, http.StatusServiceUnavailable, "signed_url_failed")
		return
	}
	var recovery []*BlobSignedURL
	for _, tier := range []string{"minute", "hour", "day"} {
		rp := "customers/" + slug + "/runtime-state/recovery/" + tier + ".tar.gz"
		u, err := deps.Blobs.SignedURL(r.Context(), BlobSignedURLInput{
			Action:      "write",
			GCSPath:     rp,
			ContentType: "application/gzip",
		}, now.Add(5*time.Minute))
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "signed_url_failed")
			return
		}
		recovery = append(recovery, u)
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{
		"live":     live,
		"recovery": recovery,
	})
}

func handleBuilderRuntimeStatePrune(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	slug := stringField(body, "slug")
	if !isValidSlug(slug) {
		server.WriteError(w, http.StatusBadRequest, "valid slug required")
		return
	}
	user, err := deps.Store.FindUserBySlug(r.Context(), slug)
	if err != nil || user == nil || user.Gateway == nil || user.Gateway.GatewayID != bound.GatewayID {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return
	}
	if deps.Blobs == nil {
		server.WriteError(w, http.StatusServiceUnavailable, "blob_store_unavailable")
		return
	}
	prefix := "customers/" + slug + "/runtime-state/recovery/"
	paths, err := deps.Blobs.ListPrefix(r.Context(), prefix)
	if err != nil {
		server.WriteError(w, http.StatusServiceUnavailable, "prune_list_failed")
		return
	}
	sort.Strings(paths)
	keep := 5
	deleted := 0
	if len(paths) > keep {
		for _, p := range paths[:len(paths)-keep] {
			if err := deps.Blobs.Delete(r.Context(), p, ""); err == nil {
				deleted++
			}
		}
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{"deleted": deleted})
}

func handleComputerHomeCheckpointURL(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	slug := stringField(body, "slug")
	name, validName := ValidVmHomeCheckpointName(body["name"])
	if !isValidSlug(slug) || !validName {
		server.WriteError(w, http.StatusBadRequest, "valid slug and checkpoint name required")
		return
	}
	if bound.OwnerUID == "" {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return
	}
	user, err := deps.Store.GetUser(r.Context(), bound.OwnerUID)
	if err != nil || user == nil || user.Slug == nil || *user.Slug != slug || user.Gateway == nil || user.Gateway.GatewayID != bound.GatewayID {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return
	}
	if deps.Blobs == nil {
		server.WriteError(w, http.StatusServiceUnavailable, "blob_store_unavailable")
		return
	}
	now := time.Now()
	if deps.Now != nil {
		now = deps.Now()
	}
	signed, err := deps.Blobs.SignedURL(r.Context(), BlobSignedURLInput{
		Action:            "write",
		GCSPath:           VmHomeCheckpointPath(slug, name),
		ContentType:       "application/gzip",
		IfGenerationMatch: "0",
	}, now.Add(15*time.Minute))
	if err != nil {
		server.WriteError(w, http.StatusServiceUnavailable, "signed_url_failed")
		return
	}
	server.WriteJSON(w, http.StatusOK, signed)
}

func handleComputerHomeCommit(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	slug := stringField(body, "slug")
	name, validName := ValidVmHomeCheckpointName(body["name"])
	shaHex, validSha := ValidSha256(body["sha256"])
	if !isValidSlug(slug) || !validName || !validSha || !vmInstanceIDRe.MatchString(bound.PodUID) {
		server.WriteError(w, http.StatusBadRequest, "invalid_checkpoint_commit")
		return
	}
	var sizeVal int64
	switch v := body["size"].(type) {
	case json.Number:
		sizeVal, _ = v.Int64()
	case float64:
		sizeVal = int64(v)
	}
	if sizeVal <= 0 {
		server.WriteError(w, http.StatusBadRequest, "invalid_checkpoint_size")
		return
	}
	if deps.VmHome == nil {
		server.WriteError(w, http.StatusServiceUnavailable, "vm_home_unavailable")
		return
	}
	nowMs := time.Now().UnixMilli()
	if deps.Now != nil {
		nowMs = deps.Now().UnixMilli()
	}
	cp, err := deps.VmHome.Commit(r.Context(), VmHomeCheckpointPath(slug, name), VmHomeCurrentPath(slug), VmHomeCheckpoint{
		Name:       name,
		Size:       sizeVal,
		Sha256:     shaHex,
		InstanceID: bound.PodUID,
		CreatedAt:  nowMs,
	})
	if err != nil {
		var vmErr *VmHomeCheckpointError
		if errors.As(err, &vmErr) {
			server.WriteError(w, http.StatusConflict, vmErr.Code, vmErr.Message)
			return
		}
		server.WriteError(w, http.StatusServiceUnavailable, "checkpoint_commit_failed")
		return
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{"checkpoint": cp})
}

func handleComputerHomeDownloadURL(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	slug := stringField(body, "slug")
	if !isValidSlug(slug) || bound.OwnerUID == "" {
		server.WriteError(w, http.StatusBadRequest, "valid slug required")
		return
	}
	user, err := deps.Store.GetUser(r.Context(), bound.OwnerUID)
	if err != nil || user == nil || user.Slug == nil || *user.Slug != slug || user.Gateway == nil || user.Gateway.GatewayID != bound.GatewayID {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return
	}
	if deps.VmHome == nil || deps.Blobs == nil {
		server.WriteError(w, http.StatusServiceUnavailable, "vm_home_unavailable")
		return
	}
	cur, err := deps.VmHome.ReadCurrent(r.Context(), VmHomeCurrentPath(slug))
	if err != nil {
		server.WriteError(w, http.StatusServiceUnavailable, "read_current_failed")
		return
	}
	if cur == nil {
		server.WriteError(w, http.StatusNotFound, "not_found")
		return
	}
	now := time.Now()
	if deps.Now != nil {
		now = deps.Now()
	}
	signed, err := deps.Blobs.SignedURL(r.Context(), BlobSignedURLInput{
		Action:     "read",
		GCSPath:    VmHomeCheckpointPath(slug, cur.Name),
		Generation: cur.Generation,
	}, now.Add(15*time.Minute))
	if err != nil {
		server.WriteError(w, http.StatusServiceUnavailable, "signed_url_failed")
		return
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{
		"checkpoint": cur,
		"download":   signed,
	})
}

func handleComputerHomePrune(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	slug := stringField(body, "slug")
	if !isValidSlug(slug) || deps.VmHome == nil {
		server.WriteError(w, http.StatusBadRequest, "valid slug required")
		return
	}
	_ = bound
	cur, err := deps.VmHome.ReadCurrent(r.Context(), VmHomeCurrentPath(slug))
	if err != nil {
		server.WriteError(w, http.StatusServiceUnavailable, "read_current_failed")
		return
	}
	curName := ""
	if cur != nil {
		curName = cur.Name
	}
	deleted, err := deps.VmHome.Prune(r.Context(), VmHomeCheckpointsPrefix(slug), curName, 5)
	if err != nil {
		server.WriteError(w, http.StatusServiceUnavailable, "prune_failed")
		return
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{"deleted": deleted})
}

func handleOpenClawBootClaim(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	root, err := deps.Store.GetGatewayRoot(r.Context(), bound.GatewayID)
	if err != nil || root == nil {
		server.WriteError(w, http.StatusNotFound, "gateway_not_found")
		return
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{
		"admitted":       true,
		"gatewayId":      bound.GatewayID,
		"desiredRelease": root.DesiredRelease,
		"liveRelease":    root.LiveRelease,
	})
}

func handleOpenClawBootDoctorCurrent(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	runtime, err := deps.Store.GetFleetRegistry(r.Context(), bound.GatewayID)
	if err != nil || runtime == nil {
		server.WriteError(w, http.StatusNotFound, "not_found")
		return
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{
		"gatewayId": bound.GatewayID,
		"build":     runtime.OpenClawHealthyBuild,
	})
}

func handleOpenClawBootDoctorComplete(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	version := stringField(body, "version")
	if version != "" && !openClawDoctorVerRe.MatchString(version) {
		server.WriteError(w, http.StatusBadRequest, "invalid_version")
		return
	}
	runtime, err := deps.Store.GetFleetRegistry(r.Context(), bound.GatewayID)
	if err != nil || runtime == nil {
		server.WriteError(w, http.StatusNotFound, "not_found")
		return
	}
	nowMs := time.Now().UnixMilli()
	if deps.Now != nil {
		nowMs = deps.Now().UnixMilli()
	}
	if err := deps.Store.PatchFleetRegistry(r.Context(), bound.GatewayID, map[string]any{
		"openclawHealthyBuild": map[string]any{
			"version":     version,
			"completedAt": nowMs,
			"podName":     bound.PodName,
		},
	}, runtime.Revision); err != nil {
		server.WriteError(w, http.StatusConflict, "patch_conflict")
		return
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func handleOpenClawBootHealthy(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	runtime, err := deps.Store.GetFleetRegistry(r.Context(), bound.GatewayID)
	if err != nil || runtime == nil {
		server.WriteError(w, http.StatusNotFound, "not_found")
		return
	}
	nowMs := time.Now().UnixMilli()
	if deps.Now != nil {
		nowMs = deps.Now().UnixMilli()
	}
	hb := make(map[string]any, len(runtime.Heartbeat)+1)
	for k, v := range runtime.Heartbeat {
		hb[k] = v
	}
	hb["openclawHealthyAt"] = nowMs
	if err := deps.Store.PatchFleetRegistry(r.Context(), bound.GatewayID, map[string]any{"heartbeat": hb}, runtime.Revision); err != nil {
		server.WriteError(w, http.StatusConflict, "patch_conflict")
		return
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func handleEphemeralWriterClaim(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	root, err := deps.Store.GetGatewayRoot(r.Context(), bound.GatewayID)
	if err != nil || root == nil {
		server.WriteError(w, http.StatusNotFound, "not_found")
		return
	}
	nowMs := time.Now().UnixMilli()
	if deps.Now != nil {
		nowMs = deps.Now().UnixMilli()
	}
	claim := map[string]any{
		"podName":   bound.PodName,
		"podUid":    bound.PodUID,
		"claimedAt": nowMs,
		"leaseId":   randomHexID(12),
	}
	if err := deps.Store.PatchGatewayRoot(r.Context(), bound.GatewayID, map[string]any{"ephemeralWriter": claim}, &platformstate.GatewayRootFence{Revision: root.Revision}); err != nil {
		server.WriteError(w, http.StatusConflict, "claim_conflict")
		return
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{"claim": claim})
}

func handleUserCheckpoint(w http.ResponseWriter, r *http.Request, deps FleetDeps, field string) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	uid := stringField(body, "uid")
	user, code, errCode := requireOwnedGatewayUser(r.Context(), deps, bound, uid)
	if code != http.StatusOK {
		server.WriteError(w, code, errCode)
		return
	}
	cp, _ := body["checkpoint"].(map[string]any)
	if cp == nil {
		server.WriteError(w, http.StatusBadRequest, "checkpoint object required")
		return
	}
	if err := deps.Store.PatchUser(r.Context(), uid, map[string]any{field: cp}, &platformstate.UserFence{Revision: user.Revision}); err != nil {
		server.WriteError(w, http.StatusConflict, "patch_conflict")
		return
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func handleVmRuntime(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	runtime, err := deps.Store.GetFleetRegistry(r.Context(), bound.GatewayID)
	if err != nil || runtime == nil {
		server.WriteError(w, http.StatusNotFound, "not_found")
		return
	}
	var reqAt any
	var compAt any
	if runtime.VMHome != nil {
		if rAt, ok := runtime.VMHome["checkpointRequestedAt"].(float64); ok {
			reqAt = rAt
			if lastCP, _ := runtime.VMHome["lastCheckpoint"].(map[string]any); lastCP != nil {
				if cAt, ok := lastCP["completedAt"].(float64); ok && cAt >= rAt {
					compAt = cAt
				}
			}
		}
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{
		"gatewayId": bound.GatewayID,
		"lifecycle": runtime.Lifecycle,
		"vm":        runtime.VM,
		"homeCheckpoint": map[string]any{
			"requestedAt": reqAt,
			"completedAt": compAt,
		},
		"cursor": VmCheckpointCursor(runtime, bound.PodUID),
	})
}

func handleComputerEgress(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	egress, _ := body["egress"].(map[string]any)
	if egress == nil {
		runtime, err := deps.Store.GetFleetRegistry(r.Context(), bound.GatewayID)
		if err != nil || runtime == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"vmEgress": runtime.VMEgress})
		return
	}
	runtime, err := deps.Store.GetFleetRegistry(r.Context(), bound.GatewayID)
	if err != nil || runtime == nil {
		server.WriteError(w, http.StatusNotFound, "not_found")
		return
	}
	if err := deps.Store.PatchFleetRegistry(r.Context(), bound.GatewayID, map[string]any{"vmEgress": egress}, runtime.Revision); err != nil {
		server.WriteError(w, http.StatusConflict, "patch_conflict")
		return
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func handleAgentAnchorsReport(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	slug := stringField(body, "slug")
	anchors, _ := body["anchors"].(map[string]any)
	if !isValidSlug(slug) || anchors == nil {
		server.WriteError(w, http.StatusBadRequest, "valid slug and anchors required")
		return
	}
	user, err := deps.Store.FindUserBySlug(r.Context(), slug)
	if err != nil || user == nil || user.Gateway == nil || user.Gateway.GatewayID != bound.GatewayID {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return
	}
	if deps.Blobs == nil {
		server.WriteError(w, http.StatusServiceUnavailable, "blob_store_unavailable")
		return
	}
	raw, _ := json.Marshal(anchors)
	key := "customers/" + slug + "/agent-anchors/" + bound.GatewayID + ".json"
	if err := deps.Blobs.Save(r.Context(), key, raw, "application/json", ""); err != nil {
		server.WriteError(w, http.StatusServiceUnavailable, "anchors_save_failed")
		return
	}
	sum := md5.Sum(raw)
	server.WriteJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"md5Hash": base64.StdEncoding.EncodeToString(sum[:]),
	})
}

func handleAgentAnchorsRead(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	slug := stringField(body, "slug")
	if !isValidSlug(slug) {
		server.WriteError(w, http.StatusBadRequest, "valid slug required")
		return
	}
	user, err := deps.Store.FindUserBySlug(r.Context(), slug)
	if err != nil || user == nil || user.Gateway == nil || user.Gateway.GatewayID != bound.GatewayID {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return
	}
	if deps.Blobs == nil {
		server.WriteError(w, http.StatusServiceUnavailable, "blob_store_unavailable")
		return
	}
	key := "customers/" + slug + "/agent-anchors/" + bound.GatewayID + ".json"
	obj, err := deps.Blobs.Download(r.Context(), key)
	if err != nil {
		server.WriteError(w, http.StatusServiceUnavailable, "anchors_read_failed")
		return
	}
	if obj == nil {
		server.WriteError(w, http.StatusNotFound, "not_found")
		return
	}
	var anchors map[string]any
	if err := json.Unmarshal(obj.Bytes, &anchors); err != nil {
		server.WriteError(w, http.StatusInternalServerError, "anchors_corrupt")
		return
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{"anchors": anchors})
}

func authorizeAgentToolCaller(w http.ResponseWriter, r *http.Request, deps FleetDeps, body map[string]any) (string, string, bool) {
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return "", "", false
	}
	uid := stringField(body, "uid")
	if uid == "" {
		uid = bound.OwnerUID
	}
	user, code, errCode := requireOwnedGatewayUser(r.Context(), deps, bound, uid)
	if code != http.StatusOK {
		server.WriteError(w, code, errCode)
		return "", "", false
	}
	slug := ""
	if user.Slug != nil {
		slug = *user.Slug
	}
	return uid, slug, true
}

func handleAgentToolChatSearch(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	uid, slug, ok := authorizeAgentToolCaller(w, r, deps, body)
	if !ok {
		return
	}
	if deps.AgentTools == nil {
		server.WriteError(w, http.StatusServiceUnavailable, "agent_tools_unavailable")
		return
	}
	res, err := deps.AgentTools.ChatSearch(r.Context(), uid, slug, stringField(body, "query"))
	if err != nil {
		server.WriteError(w, http.StatusBadGateway, "chat_search_failed")
		return
	}
	server.WriteJSON(w, http.StatusOK, res)
}

func handleAgentToolChatHistory(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	uid, slug, ok := authorizeAgentToolCaller(w, r, deps, body)
	if !ok {
		return
	}
	if deps.AgentTools == nil {
		server.WriteError(w, http.StatusServiceUnavailable, "agent_tools_unavailable")
		return
	}
	limit := 50
	if num, ok := body["limit"].(json.Number); ok {
		if n, err := num.Int64(); err == nil && n > 0 && n <= 200 {
			limit = int(n)
		}
	}
	res, err := deps.AgentTools.ChatHistory(r.Context(), uid, slug, stringField(body, "channelId"), limit)
	if err != nil {
		server.WriteError(w, http.StatusBadGateway, "chat_history_failed")
		return
	}
	server.WriteJSON(w, http.StatusOK, res)
}

func handleAgentToolWebSearch(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if _, _, ok := authorizeAgentToolCaller(w, r, deps, body); !ok {
		return
	}
	if deps.AgentTools == nil {
		server.WriteError(w, http.StatusServiceUnavailable, "agent_tools_unavailable")
		return
	}
	count := 5
	if num, ok := body["count"].(json.Number); ok {
		if n, err := num.Int64(); err == nil && n > 0 && n <= 20 {
			count = int(n)
		}
	}
	res, err := deps.AgentTools.WebSearch(r.Context(), stringField(body, "query"), count)
	if err != nil {
		server.WriteError(w, http.StatusBadGateway, "web_search_failed")
		return
	}
	server.WriteJSON(w, http.StatusOK, res)
}

func handleAgentToolWebExtract(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if _, _, ok := authorizeAgentToolCaller(w, r, deps, body); !ok {
		return
	}
	if deps.AgentTools == nil {
		server.WriteError(w, http.StatusServiceUnavailable, "agent_tools_unavailable")
		return
	}
	rawURLs, _ := body["urls"].([]any)
	var urls []string
	for _, raw := range rawURLs {
		if s, ok := raw.(string); ok && strings.TrimSpace(s) != "" {
			urls = append(urls, strings.TrimSpace(s))
		}
	}
	res, err := deps.AgentTools.WebExtract(r.Context(), urls)
	if err != nil {
		server.WriteError(w, http.StatusBadGateway, "web_extract_failed")
		return
	}
	server.WriteJSON(w, http.StatusOK, res)
}

func handleAgentSetCoachIdentity(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	uid := stringField(body, "uid")
	if uid == "" {
		uid = bound.OwnerUID
	}
	user, code, errCode := requireOwnedGatewayUser(r.Context(), deps, bound, uid)
	if code != http.StatusOK {
		server.WriteError(w, code, errCode)
		return
	}
	persona := make(map[string]any, len(user.Persona)+3)
	for k, v := range user.Persona {
		persona[k] = v
	}
	for _, k := range []string{"name", "persona", "emoji"} {
		if v := stringField(body, k); v != "" {
			persona[k] = v
		}
	}
	if err := deps.Store.PatchUser(r.Context(), uid, map[string]any{"persona": persona}, &platformstate.UserFence{Revision: user.Revision}); err != nil {
		server.WriteError(w, http.StatusConflict, "patch_conflict")
		return
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "persona": persona})
}

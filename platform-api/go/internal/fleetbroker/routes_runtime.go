package fleetbroker

import (
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var (
	runtimeStateFileRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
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
	for _, action := range []string{"claim", "doctor-current", "doctor-complete", "healthy"} {
		mux.HandleFunc("POST /openclaw-boot/"+action, func(w http.ResponseWriter, r *http.Request) {
			handleOpenClawBoot(w, r, deps, action)
		})
	}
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
		handleAgentAnchors(w, r, deps, true)
	})
	mux.HandleFunc("POST /agent-anchors/read", func(w http.ResponseWriter, r *http.Request) {
		handleAgentAnchors(w, r, deps, false)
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
	if observedConfig(statusMap) == nil {
		server.WriteError(w, 400, "invalid_system_config_status")
		return
	}
	revisionID := stringField(body, "revisionId")
	if !gatewayPod(bound) || revisionID != bound.GatewayID {
		server.WriteError(w, 403, "forbidden")
		return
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
		server.WriteError(w, 409, "revision_not_serving_gateway")
		return
	}
	w.WriteHeader(204)
}

func preStopEvent(body recoveryObject) recoveryObject {
	class := stringField(body, "gatewayClass")
	if class == "" || body["reason"] != "prestop" {
		return nil
	}
	event := recoveryObject{"phase": body["phase"], "reason": "prestop", "gatewayClass": class}
	if body["phase"] == "started" {
		return event
	}
	result := asObject(body["result"])
	ok, valid := result["ok"].(bool)
	elapsed, numeric := integer(result["durationMs"])
	steps, array := result["steps"].([]any)
	if body["phase"] != "completed" || !valid || !numeric || elapsed < 0 || !array {
		return nil
	}
	entries := []recoveryObject{}
	for _, raw := range steps {
		step := asObject(raw)
		if step == nil {
			continue
		}
		status := stringField(step, "status")
		if status != "done" && status != "skipped" {
			status = "failed"
		}
		duration, _ := integer(step["durationMs"])
		name := stringField(step, "name")
		if name == "" {
			name = "unknown"
		}
		entry := recoveryObject{"name": name, "status": status, "durationMs": max(0, duration)}
		if detail, ok := step["error"].(string); ok {
			msg := []rune(detail)
			entry["error"] = string(msg[:min(1000, len(msg))])
		}
		entries = append(entries, entry)
	}
	event["result"] = recoveryObject{"ok": ok, "durationMs": elapsed, "steps": entries}
	return event
}
func handlePrestopFlush(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, b, ok := readFleetCall(w, r)
	if !ok {
		return
	}
	event := preStopEvent(body)
	if event == nil {
		server.WriteError(w, 400, "invalid_prestop_flush_event")
		return
	}
	now := time.Now
	if deps.Now != nil {
		now = deps.Now
	}
	event["at"] = now().UnixMilli()
	accepted := false
	ctx := r.Context()
	err := deps.Store.Transaction(ctx, "fleet-broker.prestop-flush", func(tx FleetBrokerStore) error {
		accepted = false
		root, err := tx.GetGatewayRoot(ctx, b.GatewayID)
		if err != nil || root == nil || root.GatewayID != b.GatewayID || root.DesiredStatus == "" {
			return err
		}
		delete(event, "podUid")
		delete(event, "podName")
		if root.Allocation != nil && root.Allocation.EphemeralHomeGiB != nil {
			if b.PodUID == "" || b.PodName == "" || !sameWriter(root.EphemeralWriter, b) {
				return nil
			}
			event["podName"] = b.PodName
			event["podUid"] = b.PodUID
		}
		accepted = true
		return tx.PatchGatewayRoot(ctx, b.GatewayID, recoveryObject{"lastPreStopFlush": event}, &platformstate.GatewayRootFence{Revision: root.Revision})
	})
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return
	}
	if !accepted {
		server.WriteJSON(w, 409, recoveryObject{"error": "gateway_config_missing", "gatewayId": b.GatewayID})
		return
	}
	w.WriteHeader(204)
}

var validUsageAgent = regexp.MustCompile("^[A-Za-z0-9._:-]{1,160}$")

func usageData(in recoveryObject) recoveryObject {
	model := stringField(in, "model")
	if model == "" || len(model) > 200 {
		return nil
	}
	fields := []string{"input", "output", "cacheRead", "cacheWrite", "totalTokens", "costUsd"}
	clean := recoveryObject{"model": model}
	for i, data := range []recoveryObject{in, asObject(in["costBreakdown"])} {
		out := clean
		if i == 1 {
			out = recoveryObject{}
			clean["costBreakdown"] = out
			fields = fields[:4]
		}
		for _, field := range fields {
			n, ok := data[field].(json.Number)
			if !ok {
				return nil
			}
			value, err := n.Float64()
			if err != nil || value < 0 {
				return nil
			}
			out[field] = value
		}
	}
	return clean
}
func handleUsageEvent(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, b, ok := readFleetCall(w, r)
	if !ok {
		return
	}
	id := stringField(body, "agentId")
	if !validUsageAgent.MatchString(id) {
		server.WriteError(w, 400, "invalid_agent_id")
		return
	}
	usage := usageData(asObject(body["usage"]))
	if usage == nil {
		server.WriteError(w, 400, "invalid_usage")
		return
	}
	users, err := deps.Store.ListUsersByGateway(r.Context(), b.GatewayID)
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return
	}
	for _, u := range users {
		if u.OpenClaw.AgentID != id && !slices.Contains(u.Agents.AgentIDs, id) {
			continue
		}
		if claimed := stringField(body, "uid"); claimed != "" && claimed != u.UID {
			break
		}
		if deps.UsageEventFn == nil {
			server.WriteError(w, 503, "usage_recorder_unavailable")
			return
		}
		event := recoveryObject{"uid": u.UID, "agentId": id, "gatewayId": b.GatewayID, "workspaceSlug": str(u.Slug), "usage": usage}
		if err := deps.UsageEventFn(r.Context(), event); err != nil {
			server.WriteError(w, 502, "usage_event_failed")
			return
		}
		w.WriteHeader(204)
		return
	}
	server.WriteError(w, 403, "forbidden")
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

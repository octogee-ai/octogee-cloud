package fleetbroker

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

func registerProvisioningRoutes(mux *http.ServeMux, deps FleetDeps) {
	mux.HandleFunc("POST /set-provisioning-status", func(w http.ResponseWriter, r *http.Request) {
		handleSetProvisioningStatus(w, r, deps)
	})
	mux.HandleFunc("POST /set-repo-url", func(w http.ResponseWriter, r *http.Request) {
		handleSetRepoURL(w, r, deps)
	})
	mux.HandleFunc("POST /provision-mattermost", func(w http.ResponseWriter, r *http.Request) {
		handleProvisionMattermost(w, r, deps)
	})
	mux.HandleFunc("POST /set-mattermost-fields", func(w http.ResponseWriter, r *http.Request) {
		handleSetMattermostFields(w, r, deps)
	})
	mux.HandleFunc("POST /set-agent-ids", func(w http.ResponseWriter, r *http.Request) {
		handleSetAgentIDs(w, r, deps)
	})
	mux.HandleFunc("POST /set-toolchain-status", func(w http.ResponseWriter, r *http.Request) {
		handleSetToolchainStatus(w, r, deps)
	})
	mux.HandleFunc("POST /runtime-reset-ack", func(w http.ResponseWriter, r *http.Request) {
		handleRuntimeResetAck(w, r, deps)
	})
	mux.HandleFunc("POST /project-agent-readiness", func(w http.ResponseWriter, r *http.Request) {
		handleProjectAgentReadiness(w, r, deps)
	})
	mux.HandleFunc("POST /mounted", func(w http.ResponseWriter, r *http.Request) {
		handleMounted(w, r, deps)
	})
	mux.HandleFunc("POST /reconcile-error", func(w http.ResponseWriter, r *http.Request) {
		handleReconcileError(w, r, deps)
	})
	mux.HandleFunc("POST /clear-reconcile-error", func(w http.ResponseWriter, r *http.Request) {
		handleClearReconcileError(w, r, deps)
	})
	mux.HandleFunc("POST /provisioned", func(w http.ResponseWriter, r *http.Request) {
		handleProvisioned(w, r, deps)
	})
	mux.HandleFunc("POST /provisioning-readiness", func(w http.ResponseWriter, r *http.Request) {
		handleProvisioningReadiness(w, r, deps)
	})
	mux.HandleFunc("POST /git-key", func(w http.ResponseWriter, r *http.Request) {
		handleGitKey(w, r, deps, false)
	})
	mux.HandleFunc("POST /git-key/release", func(w http.ResponseWriter, r *http.Request) {
		handleGitKey(w, r, deps, true)
	})
}

func requireOwnedGatewayUser(ctx context.Context, deps FleetDeps, bound middleware.BoundTenant, uid string) (*platformstate.PlatformUserRecord, int, string) {
	if !isSafeDocID(uid) {
		return nil, http.StatusBadRequest, "valid uid required"
	}
	user, err := deps.Store.GetUser(ctx, uid)
	if err != nil {
		return nil, http.StatusServiceUnavailable, "store_unavailable"
	}
	if user == nil || user.Gateway == nil || user.Gateway.GatewayID != bound.GatewayID {
		return nil, http.StatusForbidden, "forbidden"
	}
	return user, http.StatusOK, ""
}

func handleSetProvisioningStatus(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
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
	status := stringField(body, "status")
	if status == "" {
		server.WriteError(w, http.StatusBadRequest, "status required")
		return
	}
	user, code, errCode := requireOwnedGatewayUser(r.Context(), deps, bound, uid)
	if code != http.StatusOK {
		server.WriteError(w, code, errCode)
		return
	}
	patch := map[string]any{
		"provisioning.status": status,
	}
	if err := deps.Store.PatchUser(r.Context(), uid, patch, &platformstate.UserFence{Revision: user.Revision}); err != nil {
		server.WriteError(w, http.StatusConflict, "patch_conflict")
		return
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func handleSetRepoURL(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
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
	repoURL := stringField(body, "gitRepoUrl")
	if repoURL == "" {
		repoURL = stringField(body, "repoUrl")
	}
	if repoURL == "" {
		server.WriteError(w, http.StatusBadRequest, "gitRepoUrl required")
		return
	}
	user, code, errCode := requireOwnedGatewayUser(r.Context(), deps, bound, uid)
	if code != http.StatusOK {
		server.WriteError(w, code, errCode)
		return
	}
	nowMs := time.Now().UnixMilli()
	if deps.Now != nil {
		nowMs = deps.Now().UnixMilli()
	}
	patch := map[string]any{
		"provisioning.gitRepoUrl":   repoURL,
		"provisioning.gitCreatedAt": nowMs,
	}
	if err := deps.Store.PatchUser(r.Context(), uid, patch, &platformstate.UserFence{Revision: user.Revision}); err != nil {
		server.WriteError(w, http.StatusConflict, "patch_conflict")
		return
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func handleProvisionMattermost(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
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
	if deps.ProvisioningFn != nil {
		if err := deps.ProvisioningFn(r.Context(), bound.GatewayID, uid, body); err != nil {
			server.WriteError(w, http.StatusBadGateway, "mattermost_provision_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	if deps.ChatHost == nil || user.Slug == nil {
		server.WriteError(w, http.StatusServiceUnavailable, "mattermost_unavailable")
		return
	}
	slug := *user.Slug
	email, _ := hosts.PlaceholderEmail("user-" + uid)
	mmUser, err := deps.ChatHost.EnsureUser(r.Context(), hosts.ChannelUserSpec{
		Username: slug,
		Email:    email,
	})
	if err != nil {
		server.WriteError(w, http.StatusBadGateway, "mattermost_user_failed")
		return
	}
	mmUserID, _ := mmUser["id"].(string)
	team, err := deps.ChatHost.EnsureTeam(r.Context(), hosts.ChannelTeamSpec{
		Name:        slug,
		DisplayName: slug,
		InviteOnly:  true,
	})
	if err != nil {
		server.WriteError(w, http.StatusBadGateway, "mattermost_team_failed")
		return
	}
	teamID, _ := team["id"].(string)
	if err := deps.ChatHost.AddTeamMember(r.Context(), teamID, mmUserID, ""); err != nil {
		server.WriteError(w, http.StatusBadGateway, "mattermost_team_member_failed")
		return
	}
	bot, err := deps.ChatHost.EnsureBot(r.Context(), hosts.ChannelBotSpec{
		Username:    "coach-" + slug,
		DisplayName: "Coach",
	})
	if err != nil {
		server.WriteError(w, http.StatusBadGateway, "mattermost_bot_failed")
		return
	}
	botUserID, _ := bot["user_id"].(string)
	botToken, err := deps.ChatHost.IssueToken(r.Context(), botUserID, "octogee-coach-"+uid)
	if err != nil {
		server.WriteError(w, http.StatusBadGateway, "mattermost_bot_token_failed")
		return
	}
	if err := deps.Store.PutUserSecret(r.Context(), uid, platformstate.UserSecret{
		SecretID:         "coachMattermost",
		Kind:             "coach-mattermost",
		PersonalToken:    botToken,
		MattermostUserID: &botUserID,
	}); err != nil {
		server.WriteError(w, http.StatusServiceUnavailable, "secret_store_failed")
		return
	}
	if err := deps.Store.PutWorkspace(r.Context(), map[string]any{
		"slug":             slug,
		"ownerUid":         uid,
		"mattermostTeamId": teamID,
	}); err != nil {
		server.WriteError(w, http.StatusServiceUnavailable, "workspace_store_failed")
		return
	}
	if err := deps.Store.PatchUser(r.Context(), uid, map[string]any{
		"mattermostUserId": mmUserID,
	}, &platformstate.UserFence{Revision: user.Revision}); err != nil {
		server.WriteError(w, http.StatusConflict, "user_patch_conflict")
		return
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"mattermostUserId": mmUserID,
		"teamId":           teamID,
		"botUserId":        botUserID,
	})
}

func handleSetMattermostFields(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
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
	patch := map[string]any{}
	if v := stringField(body, "mattermostUserId"); v != "" {
		patch["mattermostUserId"] = v
	}
	if len(patch) == 0 {
		server.WriteError(w, http.StatusBadRequest, "no fields provided")
		return
	}
	if err := deps.Store.PatchUser(r.Context(), uid, patch, &platformstate.UserFence{Revision: user.Revision}); err != nil {
		server.WriteError(w, http.StatusConflict, "patch_conflict")
		return
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func handleSetAgentIDs(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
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
	rawIDs, _ := body["agentIds"].([]any)
	var ids []string
	for _, raw := range rawIDs {
		if s, ok := raw.(string); ok && strings.TrimSpace(s) != "" {
			ids = append(ids, strings.TrimSpace(s))
		}
	}
	if err := deps.Store.PatchUser(r.Context(), uid, map[string]any{"agents.agentIds": ids}, &platformstate.UserFence{Revision: user.Revision}); err != nil {
		server.WriteError(w, http.StatusConflict, "patch_conflict")
		return
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "agentIds": ids})
}

func handleSetToolchainStatus(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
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
	tc, _ := body["toolchain"].(map[string]any)
	if tc == nil {
		server.WriteError(w, http.StatusBadRequest, "toolchain object required")
		return
	}
	if err := deps.Store.PatchUser(r.Context(), uid, map[string]any{"openclaw.toolchain": tc}, &platformstate.UserFence{Revision: user.Revision}); err != nil {
		server.WriteError(w, http.StatusConflict, "patch_conflict")
		return
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func handleRuntimeResetAck(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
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
	if err := deps.Store.PatchUser(r.Context(), uid, map[string]any{"fences.runtimeReset": nil}, &platformstate.UserFence{Revision: user.Revision}); err != nil {
		server.WriteError(w, http.StatusConflict, "patch_conflict")
		return
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func handleProjectAgentReadiness(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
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
	projectSlug := stringField(body, "projectSlug")
	if !isValidSlug(slug) || !validProjectRe.MatchString(projectSlug) {
		server.WriteError(w, http.StatusBadRequest, "valid slug and projectSlug required")
		return
	}
	user, err := deps.Store.FindUserBySlug(r.Context(), slug)
	if err != nil || user == nil || user.Gateway == nil || user.Gateway.GatewayID != bound.GatewayID {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return
	}
	proj, err := deps.Store.GetWorkspaceProject(r.Context(), slug, projectSlug)
	if err != nil || proj == nil {
		server.WriteError(w, http.StatusNotFound, "not_found")
		return
	}
	agentPatch := map[string]any{
		"agent": body["agent"],
	}
	if err := deps.Store.PatchWorkspaceProject(r.Context(), slug, projectSlug, agentPatch, proj.Revision); err != nil {
		server.WriteError(w, http.StatusConflict, "patch_conflict")
		return
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func handleMounted(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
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
	mounted, _ := body["mounted"].(bool)
	user, code, errCode := requireOwnedGatewayUser(r.Context(), deps, bound, uid)
	if code != http.StatusOK {
		server.WriteError(w, code, errCode)
		return
	}
	if err := deps.Store.PatchUser(r.Context(), uid, map[string]any{"openclaw.mounted": mounted}, &platformstate.UserFence{Revision: user.Revision}); err != nil {
		server.WriteError(w, http.StatusConflict, "patch_conflict")
		return
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func handleReconcileError(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	msg := stringField(body, "message")
	if msg == "" {
		msg = "reconcile error"
	}
	slug := stringField(body, "slug")
	root, err := deps.Store.GetGatewayRoot(r.Context(), bound.GatewayID)
	if err != nil || root == nil {
		server.WriteError(w, http.StatusNotFound, "gateway_not_found")
		return
	}
	nowMs := time.Now().UnixMilli()
	if deps.Now != nil {
		nowMs = deps.Now().UnixMilli()
	}
	var slugPtr *string
	if slug != "" {
		slugPtr = &slug
	}
	if err := deps.Store.PatchGatewayRoot(r.Context(), bound.GatewayID, map[string]any{
		"lastError": map[string]any{
			"slug":    slugPtr,
			"message": msg,
			"at":      nowMs,
		},
	}, &platformstate.GatewayRootFence{Revision: root.Revision}); err != nil {
		server.WriteError(w, http.StatusConflict, "patch_conflict")
		return
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func handleClearReconcileError(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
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
	if err := deps.Store.PatchGatewayRoot(r.Context(), bound.GatewayID, map[string]any{
		"lastError": nil,
	}, &platformstate.GatewayRootFence{Revision: root.Revision}); err != nil {
		server.WriteError(w, http.StatusConflict, "patch_conflict")
		return
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func handleProvisioned(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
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
	nowMs := time.Now().UnixMilli()
	if deps.Now != nil {
		nowMs = deps.Now().UnixMilli()
	}
	patch := map[string]any{
		"provisioning.status":    "complete",
		"openclaw.status":        "complete",
		"openclaw.provisionedAt": nowMs,
		"openclaw.mounted":       true,
	}
	if v := stringField(body, "version"); v != "" {
		patch["openclaw.version"] = v
	}
	if v := stringField(body, "agentId"); v != "" {
		patch["openclaw.agentId"] = v
	}
	if err := deps.Store.PatchUser(r.Context(), uid, patch, &platformstate.UserFence{Revision: user.Revision}); err != nil {
		server.WriteError(w, http.StatusConflict, "patch_conflict")
		return
	}
	if deps.OnUserProvisioned != nil {
		if err := deps.OnUserProvisioned(r.Context(), uid); err != nil {
			server.WriteError(w, http.StatusInternalServerError, "post_provision_hook_failed")
			return
		}
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func handleProvisioningReadiness(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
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
	coachSecret, _ := deps.Store.GetUserSecret(r.Context(), uid, "coachMattermost")
	var mmToken string
	if deps.Secrets != nil && user.MattermostUserID != nil {
		tok, err := deps.Secrets.ReadSecret(r.Context(), "mm-user-token-"+uid, "latest")
		if err == nil {
			mmToken = tok
		}
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{
		"uid":               user.UID,
		"slug":              user.Slug,
		"mattermostUserId":  user.MattermostUserID,
		"hasMattermostAuth": mmToken != "",
		"hasCoachSecret":    coachSecret != nil && coachSecret.PersonalToken != "",
	})
}

func handleGitKey(w http.ResponseWriter, r *http.Request, deps FleetDeps, release bool) {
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
	pubKey := stringField(body, "publicKey")
	if !isValidSlug(slug) || pubKey == "" {
		server.WriteError(w, http.StatusBadRequest, "valid slug and publicKey required")
		return
	}
	if deps.GitHost == nil {
		server.WriteError(w, http.StatusServiceUnavailable, "gitea_unavailable")
		return
	}
	keyOwnerID := hosts.GatewayKeyOwnerID(bound.GatewayID, bound.PodName)
	if release {
		if err := deps.GitHost.ReleaseKey(r.Context(), slug, pubKey, keyOwnerID); err != nil {
			server.WriteError(w, http.StatusBadGateway, fmt.Sprintf("gitea_release_key_failed: %v", err))
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "released": true})
		return
	}
	takeHeld, _ := body["takesHeldKey"].(bool)
	if err := deps.GitHost.RegisterKey(r.Context(), slug, pubKey, keyOwnerID, takeHeld); err != nil {
		server.WriteError(w, http.StatusBadGateway, fmt.Sprintf("gitea_register_key_failed: %v", err))
		return
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "registered": true})
}

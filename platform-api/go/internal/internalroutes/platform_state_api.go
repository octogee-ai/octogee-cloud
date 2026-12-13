package internalroutes

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

func NewPlatformStateAPIHandler(deps PlatformStateAPIDeps) http.Handler {
	mux := http.NewServeMux()
	registerPlatformUserRoutes(mux, deps)
	registerPlatformGatewayAndConfigRoutes(mux, deps)
	registerPlatformWorkspaceAndProjectRoutes(mux, deps)
	registerPlatformHostAndLedgerRoutes(mux, deps)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !requireProductAPIActor(w, r) {
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func registerPlatformUserRoutes(mux *http.ServeMux, deps PlatformStateAPIDeps) {
	mux.HandleFunc("PUT /users/{uid}/account", func(w http.ResponseWriter, r *http.Request) {
		uid := r.PathValue("uid")
		if !isSafeUID(uid) {
			server.WriteError(w, http.StatusBadRequest, "invalid_uid")
			return
		}
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		name, _ := body["name"].(string)
		email, _ := body["email"].(string)
		nowMs := time.Now().UnixMilli()
		if deps.Now != nil {
			nowMs = deps.Now().UnixMilli()
		}
		if err := deps.Store.PutUserAccount(r.Context(), platformstate.UserAccountRecord{
			UID:       uid,
			Name:      name,
			Email:     email,
			CreatedAt: nowMs,
		}, true); err != nil {
			server.WriteError(w, http.StatusConflict, "account_put_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("PATCH /users/{uid}/account", func(w http.ResponseWriter, r *http.Request) {
		uid := r.PathValue("uid")
		if !isSafeUID(uid) {
			server.WriteError(w, http.StatusBadRequest, "invalid_uid")
			return
		}
		acc, err := deps.Store.GetUserAccount(r.Context(), uid)
		if err != nil || acc == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		server.WriteJSON(w, http.StatusOK, acc)
	})

	batchHandler := func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		rawUIDs, _ := body["uids"].([]any)
		var uids []string
		for _, v := range rawUIDs {
			if s, ok := v.(string); ok && isSafeUID(s) {
				uids = append(uids, s)
			}
		}
		res, err := deps.Store.GetManyUsers(r.Context(), uids)
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "store_unavailable")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"users": res})
	}
	mux.HandleFunc("POST /users/batch-get", batchHandler)
	mux.HandleFunc("POST /users:batchGet", batchHandler)

	mux.HandleFunc("GET /users/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/users/")
		parts := strings.Split(strings.Trim(rest, "/"), "/")
		if len(parts) == 0 || parts[0] == "" {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		if parts[0] == "by-mattermost" && len(parts) == 2 {
			u, err := deps.Store.FindUserByMattermostUserID(r.Context(), parts[1])
			if err != nil || u == nil {
				server.WriteError(w, http.StatusNotFound, "not_found")
				return
			}
			server.WriteJSON(w, http.StatusOK, map[string]any{"user": u})
			return
		}
		if parts[0] == "by-agent" && len(parts) == 3 {
			m := coachAgentIDRe.FindStringSubmatch(parts[2])
			if m == nil {
				server.WriteError(w, http.StatusNotFound, "not_found")
				return
			}
			u, err := deps.Store.FindUserBySlug(r.Context(), m[1])
			if err != nil || u == nil || u.Gateway == nil || u.Gateway.GatewayID != parts[1] {
				server.WriteError(w, http.StatusNotFound, "not_found")
				return
			}
			server.WriteJSON(w, http.StatusOK, map[string]any{"user": u})
			return
		}
		if parts[0] == "by-agent" && len(parts) == 2 {
			m := coachAgentIDRe.FindStringSubmatch(parts[1])
			if m == nil {
				server.WriteError(w, http.StatusNotFound, "not_found")
				return
			}
			u, err := deps.Store.FindUserBySlug(r.Context(), m[1])
			if err != nil || u == nil {
				server.WriteError(w, http.StatusNotFound, "not_found")
				return
			}
			server.WriteJSON(w, http.StatusOK, map[string]any{"user": u})
			return
		}
		uid := parts[0]
		if !isSafeUID(uid) {
			server.WriteError(w, http.StatusBadRequest, "invalid_uid")
			return
		}
		switch {
		case len(parts) == 1:
			u, err := deps.Store.GetUser(r.Context(), uid)
			if err != nil || u == nil {
				server.WriteError(w, http.StatusNotFound, "not_found")
				return
			}
			server.WriteJSON(w, http.StatusOK, map[string]any{"user": u})
		case len(parts) == 3 && parts[1] == "secrets":
			sec, err := deps.Store.GetUserSecret(r.Context(), uid, parts[2])
			if err != nil || sec == nil {
				server.WriteError(w, http.StatusNotFound, "not_found")
				return
			}
			server.WriteJSON(w, http.StatusOK, map[string]any{"secret": sec})
		case len(parts) == 2 && parts[1] == "agent-identity":
			if deps.External == nil {
				server.WriteJSON(w, http.StatusOK, map[string]any{"name": nil, "persona": nil, "emoji": nil})
				return
			}
			id, err := deps.External.ReadAgentIdentity(r.Context(), uid)
			if err != nil {
				server.WriteError(w, http.StatusServiceUnavailable, "agent_identity_unavailable")
				return
			}
			server.WriteJSON(w, http.StatusOK, id)
		case len(parts) == 2 && parts[1] == "model-credentials":
			cred, err := deps.Store.GetModelCredential(r.Context(), uid)
			if err != nil || cred == nil {
				server.WriteJSON(w, http.StatusOK, map[string]any{"credentials": nil})
				return
			}
			server.WriteJSON(w, http.StatusOK, map[string]any{"credentials": cred})
		case len(parts) == 2 && parts[1] == "connectors":
			items, err := deps.Store.ListUserConnectors(r.Context(), uid)
			if err != nil {
				server.WriteError(w, http.StatusServiceUnavailable, "store_unavailable")
				return
			}
			server.WriteJSON(w, http.StatusOK, map[string]any{"connectors": items})
		case len(parts) == 3 && parts[1] == "connectors":
			sec, err := deps.Store.GetUserSecret(r.Context(), uid, parts[2])
			if err != nil || sec == nil {
				server.WriteError(w, http.StatusNotFound, "not_found")
				return
			}
			server.WriteJSON(w, http.StatusOK, map[string]any{"connector": sec})
		case len(parts) == 2 && parts[1] == "github-repos":
			if deps.External == nil {
				server.WriteError(w, http.StatusServiceUnavailable, "github_unavailable")
				return
			}
			tok, err := deps.External.RefreshConnectorToken(r.Context(), uid, "github")
			if err != nil || tok == "" {
				server.WriteError(w, http.StatusUnprocessableEntity, "github_not_connected")
				return
			}
			repos, err := deps.External.ListUserGithubRepos(r.Context(), uid, tok)
			if err != nil {
				server.WriteError(w, http.StatusBadGateway, "github_list_failed")
				return
			}
			server.WriteJSON(w, http.StatusOK, repos)
		default:
			server.WriteError(w, http.StatusNotFound, "not_found")
		}
	})

	mux.HandleFunc("GET /agents/{agentId}", func(w http.ResponseWriter, r *http.Request) {
		ag := r.PathValue("agentId")
		m := coachAgentIDRe.FindStringSubmatch(ag)
		if m == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		u, err := deps.Store.FindUserBySlug(r.Context(), m[1])
		if err != nil || u == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"agentId": ag, "uid": u.UID, "slug": u.Slug})
	})

	mux.HandleFunc("PUT /users/{uid}/secrets/{secretId}", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		kind, _ := body["kind"].(string)
		token, _ := body["personalToken"].(string)
		if err := deps.Store.PutUserSecret(r.Context(), r.PathValue("uid"), platformstate.UserSecret{
			SecretID:      r.PathValue("secretId"),
			Kind:          kind,
			PersonalToken: token,
		}); err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "secret_put_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("DELETE /users/{uid}/secrets/{secretId}", func(w http.ResponseWriter, r *http.Request) {
		if err := deps.Store.DeleteUserSecret(r.Context(), r.PathValue("uid"), r.PathValue("secretId")); err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "secret_delete_failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("PUT /users/{uid}/agent-identity", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		if deps.External != nil {
			if err := deps.External.WriteAgentIdentity(r.Context(), r.PathValue("uid"), body); err != nil {
				server.WriteError(w, http.StatusServiceUnavailable, "agent_identity_write_failed")
				return
			}
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("POST /users/{uid}/self-deletion", func(w http.ResponseWriter, r *http.Request) {
		uid := r.PathValue("uid")
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		nowMs := time.Now().UnixMilli()
		if deps.Now != nil {
			nowMs = deps.Now().UnixMilli()
		}
		job := map[string]any{
			"deletionId":  randomPlatformID("del-"),
			"version":     1,
			"uid":         uid,
			"status":      "pending",
			"requestedAt": nowMs,
			"eraseAfter":  nowMs + 30*24*3600*1000,
			"requestedBy": uid,
		}
		for k, v := range body {
			job[k] = v
		}
		if err := deps.Store.CreateDeletionJob(r.Context(), job); err != nil {
			server.WriteError(w, http.StatusConflict, "deletion_create_failed")
			return
		}
		server.WriteJSON(w, http.StatusCreated, map[string]any{"deletion": job})
	})

	mux.HandleFunc("POST /users/{uid}/activation-lease", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		if err := deps.Store.SetActivationLease(r.Context(), r.PathValue("uid"), body["lease"]); err != nil {
			server.WriteError(w, http.StatusConflict, "activation_lease_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("POST /users/{uid}/runtime-activity", func(w http.ResponseWriter, r *http.Request) {
		uid := r.PathValue("uid")
		u, err := deps.Store.GetUser(r.Context(), uid)
		if err != nil || u == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		nowMs := time.Now().UnixMilli()
		if deps.Now != nil {
			nowMs = deps.Now().UnixMilli()
		}
		if err := deps.Store.PatchUser(r.Context(), uid, map[string]any{"updatedAt": nowMs}, &platformstate.UserFence{Revision: u.Revision}); err != nil {
			server.WriteError(w, http.StatusConflict, "patch_conflict")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("POST /users/{uid}/byot-sync", func(w http.ResponseWriter, r *http.Request) {
		uid := r.PathValue("uid")
		u, err := deps.Store.GetUser(r.Context(), uid)
		if err != nil || u == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid})
	})

	mux.HandleFunc("PUT /users/{uid}/connectors/{connectorId}", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		encTok, _ := body["encryptedAccessToken"].(string)
		if err := deps.Store.PutUserSecret(r.Context(), r.PathValue("uid"), platformstate.UserSecret{
			SecretID:             r.PathValue("connectorId"),
			Kind:                 "connector",
			EncryptedAccessToken: &encTok,
		}); err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "connector_put_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("DELETE /users/{uid}/connectors/{connectorId}", func(w http.ResponseWriter, r *http.Request) {
		if err := deps.Store.DeleteUserSecret(r.Context(), r.PathValue("uid"), r.PathValue("connectorId")); err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "connector_delete_failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("POST /users/{uid}/connectors/{connectorId}/fresh-token", func(w http.ResponseWriter, r *http.Request) {
		if deps.External == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "connector_refresh_unavailable")
			return
		}
		tok, err := deps.External.RefreshConnectorToken(r.Context(), r.PathValue("uid"), r.PathValue("connectorId"))
		if err != nil {
			server.WriteError(w, http.StatusBadGateway, "connector_refresh_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"accessToken": tok})
	})

	mux.HandleFunc("POST /users/{uid}/connect-flows", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		flowID, _ := body["flowId"].(string)
		if flowID == "" {
			flowID = randomPlatformID("flow-")
			body["flowId"] = flowID
		}
		body["uid"] = r.PathValue("uid")
		if err := deps.Store.CreateConnectFlow(r.Context(), body); err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "connect_flow_create_failed")
			return
		}
		server.WriteJSON(w, http.StatusCreated, body)
	})

	mux.HandleFunc("GET /connect-flows/{flowId}", func(w http.ResponseWriter, r *http.Request) {
		flow, err := deps.Store.GetConnectFlow(r.Context(), r.PathValue("flowId"))
		if err != nil || flow == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		server.WriteJSON(w, http.StatusOK, flow)
	})

	mux.HandleFunc("PATCH /connect-flows/{flowId}", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		if err := deps.Store.PatchConnectFlow(r.Context(), r.PathValue("flowId"), body); err != nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
}

func registerPlatformGatewayAndConfigRoutes(mux *http.ServeMux, deps PlatformStateAPIDeps) {
	mux.HandleFunc("GET /gateways/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
		root, err := deps.Store.GetGatewayRoot(r.Context(), r.PathValue("gatewayId"))
		if err != nil || root == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		server.WriteJSON(w, http.StatusOK, root)
	})

	mux.HandleFunc("POST /control-sessions", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		var cs platformstate.ControlSession
		raw, _ := json.Marshal(body)
		if err := json.Unmarshal(raw, &cs); err != nil || cs.SessionHash == "" {
			server.WriteError(w, http.StatusBadRequest, "invalid_control_session")
			return
		}
		if err := deps.Store.PutControlSession(r.Context(), cs); err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "control_session_put_failed")
			return
		}
		server.WriteJSON(w, http.StatusCreated, map[string]any{"ok": true})
	})

	mux.HandleFunc("DELETE /control-sessions/by-attachment/{attachmentId}", func(w http.ResponseWriter, r *http.Request) {
		deleted, err := deps.Store.DeleteControlSessionsByAttachment(r.Context(), r.PathValue("attachmentId"))
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "control_session_delete_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"deleted": deleted})
	})

	mux.HandleFunc("DELETE /control-sessions/{sessionHash}", func(w http.ResponseWriter, r *http.Request) {
		if err := deps.Store.DeleteControlSession(r.Context(), r.PathValue("sessionHash")); err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "control_session_delete_failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	getConfig := func(w http.ResponseWriter, r *http.Request) {
		entry, err := deps.Store.GetPlatformConfig(r.Context(), r.PathValue("key"))
		if err != nil || entry == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		server.WriteJSON(w, http.StatusOK, entry)
	}
	putConfig := func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		nowMs := time.Now().UnixMilli()
		if deps.Now != nil {
			nowMs = deps.Now().UnixMilli()
		}
		val, _ := body["value"].(map[string]any)
		if val == nil {
			val = body
		}
		if err := deps.Store.PutPlatformConfig(r.Context(), r.PathValue("key"), val, "product-api", nowMs); err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "config_put_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
	getSizing := func(w http.ResponseWriter, r *http.Request) {
		prof, err := deps.Store.GetSizingProfile(r.Context(), r.PathValue("key"))
		if err != nil || prof == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		server.WriteJSON(w, http.StatusOK, prof)
	}
	mux.HandleFunc("GET /config/platform/{key}", getConfig)
	mux.HandleFunc("PUT /config/platform/{key}", putConfig)
	mux.HandleFunc("GET /config/sizing-profiles/{key}", getSizing)
	mux.HandleFunc("GET /config/{key}", getConfig)
	mux.HandleFunc("PUT /config/{key}", putConfig)
	mux.HandleFunc("GET /sizing-profiles/{key}", getSizing)
}

func registerPlatformWorkspaceAndProjectRoutes(mux *http.ServeMux, deps PlatformStateAPIDeps) {
	mux.HandleFunc("POST /workspaces", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		if err := deps.Store.PutWorkspace(r.Context(), body); err != nil {
			server.WriteError(w, http.StatusConflict, "workspace_put_failed")
			return
		}
		server.WriteJSON(w, http.StatusCreated, map[string]any{"ok": true})
	})

	mux.HandleFunc("DELETE /workspaces/{slug}", func(w http.ResponseWriter, r *http.Request) {
		if err := deps.Store.DeleteWorkspace(r.Context(), r.PathValue("slug")); err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "workspace_delete_failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("GET /workspaces/{slug}", func(w http.ResponseWriter, r *http.Request) {
		ws, err := deps.Store.GetWorkspace(r.Context(), r.PathValue("slug"))
		if err != nil || ws == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		server.WriteJSON(w, http.StatusOK, ws)
	})

	mux.HandleFunc("GET /workspaces/{slug}/members", func(w http.ResponseWriter, r *http.Request) {
		members, err := deps.Store.ListWorkspaceMembers(r.Context(), r.PathValue("slug"))
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "store_unavailable")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"members": members})
	})

	mux.HandleFunc("GET /workspaces/{slug}/members/{uid}", func(w http.ResponseWriter, r *http.Request) {
		members, err := deps.Store.ListWorkspaceMembers(r.Context(), r.PathValue("slug"))
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "store_unavailable")
			return
		}
		targetUID := r.PathValue("uid")
		for _, m := range members {
			if m.UID == targetUID {
				server.WriteJSON(w, http.StatusOK, m)
				return
			}
		}
		server.WriteError(w, http.StatusNotFound, "not_found")
	})

	mux.HandleFunc("PUT /workspaces/{slug}/members/{uid}", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		body["workspaceSlug"] = r.PathValue("slug")
		body["uid"] = r.PathValue("uid")
		if err := deps.Store.PutWorkspaceMember(r.Context(), body); err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "member_put_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("DELETE /workspaces/{slug}/members/{uid}", func(w http.ResponseWriter, r *http.Request) {
		if err := deps.Store.DeleteWorkspaceMember(r.Context(), r.PathValue("slug"), r.PathValue("uid")); err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "member_delete_failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("GET /workspaces/{slug}/channels", func(w http.ResponseWriter, r *http.Request) {
		chans, err := deps.Store.ListWorkspaceChannels(r.Context(), platformstate.WorkspaceChannelScope{
			WorkspaceSlug: r.PathValue("slug"),
		})
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "store_unavailable")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"channels": chans})
	})

	mux.HandleFunc("GET /workspaces/{slug}/channels/{channelId}", func(w http.ResponseWriter, r *http.Request) {
		ch, err := deps.Store.GetWorkspaceChannel(r.Context(), platformstate.WorkspaceChannelScope{
			WorkspaceSlug: r.PathValue("slug"),
		}, r.PathValue("channelId"))
		if err != nil || ch == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		server.WriteJSON(w, http.StatusOK, ch)
	})

	mux.HandleFunc("PATCH /workspaces/{slug}/channels/{channelId}", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		body["channelId"] = r.PathValue("channelId")
		if err := deps.Store.PutWorkspaceChannel(r.Context(), platformstate.WorkspaceChannelScope{
			WorkspaceSlug: r.PathValue("slug"),
		}, body); err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "channel_patch_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("GET /workspaces/{slug}/projects", func(w http.ResponseWriter, r *http.Request) {
		projs, err := deps.Store.ListWorkspaceProjects(r.Context(), r.PathValue("slug"))
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "store_unavailable")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"projects": projs})
	})

	mux.HandleFunc("POST /workspaces/{slug}/projects", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		body["workspaceSlug"] = r.PathValue("slug")
		if err := deps.Store.PutWorkspaceProject(r.Context(), body); err != nil {
			server.WriteError(w, http.StatusConflict, "project_put_failed")
			return
		}
		server.WriteJSON(w, http.StatusCreated, map[string]any{"ok": true})
	})

	mux.HandleFunc("GET /workspaces/{slug}/projects/{pid}", func(w http.ResponseWriter, r *http.Request) {
		proj, err := deps.Store.GetWorkspaceProject(r.Context(), r.PathValue("slug"), r.PathValue("pid"))
		if err != nil || proj == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		server.WriteJSON(w, http.StatusOK, proj)
	})

	mux.HandleFunc("PATCH /workspaces/{slug}/projects/{pid}", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		proj, err := deps.Store.GetWorkspaceProject(r.Context(), r.PathValue("slug"), r.PathValue("pid"))
		if err != nil || proj == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		if err := deps.Store.PatchWorkspaceProject(r.Context(), r.PathValue("slug"), r.PathValue("pid"), body, proj.Revision); err != nil {
			server.WriteError(w, http.StatusConflict, "project_patch_conflict")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("DELETE /workspaces/{slug}/projects/{pid}", func(w http.ResponseWriter, r *http.Request) {
		if err := deps.Store.DeleteWorkspaceProject(r.Context(), r.PathValue("slug"), r.PathValue("pid")); err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "project_delete_failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("GET /projects", func(w http.ResponseWriter, r *http.Request) {
		ownerUID := strings.TrimSpace(r.URL.Query().Get("ownerUid"))
		projs, err := deps.Store.ListAllProjectsByOwner(r.Context(), ownerUID)
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "store_unavailable")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"projects": projs})
	})

	mux.HandleFunc("PUT /workspaces/{slug}/projects/{pid}/members/{uid}", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		body["workspaceSlug"] = r.PathValue("slug")
		body["projectSlug"] = r.PathValue("pid")
		body["uid"] = r.PathValue("uid")
		if err := deps.Store.PutProjectMember(r.Context(), body); err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "project_member_put_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("DELETE /workspaces/{slug}/projects/{pid}/members/{uid}", func(w http.ResponseWriter, r *http.Request) {
		if err := deps.Store.DeleteProjectMember(r.Context(), r.PathValue("slug"), r.PathValue("pid"), r.PathValue("uid")); err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "project_member_delete_failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("POST /workspaces/{slug}/projects/{pid}/archive", func(w http.ResponseWriter, r *http.Request) {
		proj, err := deps.Store.GetWorkspaceProject(r.Context(), r.PathValue("slug"), r.PathValue("pid"))
		if err != nil || proj == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		nowMs := time.Now().UnixMilli()
		if deps.Now != nil {
			nowMs = deps.Now().UnixMilli()
		}
		if err := deps.Store.PatchWorkspaceProject(r.Context(), r.PathValue("slug"), r.PathValue("pid"), map[string]any{
			"archivedAt": nowMs,
		}, proj.Revision); err != nil {
			server.WriteError(w, http.StatusConflict, "archive_conflict")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("POST /workspaces/{slug}/projects/{pid}/restore", func(w http.ResponseWriter, r *http.Request) {
		proj, err := deps.Store.GetWorkspaceProject(r.Context(), r.PathValue("slug"), r.PathValue("pid"))
		if err != nil || proj == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		if err := deps.Store.PatchWorkspaceProject(r.Context(), r.PathValue("slug"), r.PathValue("pid"), map[string]any{
			"archivedAt": nil,
		}, proj.Revision); err != nil {
			server.WriteError(w, http.StatusConflict, "restore_conflict")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("GET /workspaces/{slug}/projects/{pid}/repository-access", func(w http.ResponseWriter, r *http.Request) {
		proj, err := deps.Store.GetWorkspaceProject(r.Context(), r.PathValue("slug"), r.PathValue("pid"))
		if err != nil || proj == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"repoSource":      proj.RepoSource,
			"checkoutEnabled": proj.CheckoutEnabled,
		})
	})

	mux.HandleFunc("GET /workspaces/{slug}/projects/{pid}/files", func(w http.ResponseWriter, r *http.Request) {
		if deps.External == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "project_repo_unavailable")
			return
		}
		res, err := deps.External.GetProjectFiles(r.Context(), r.PathValue("slug"), r.PathValue("pid"), r.URL.Query().Get("path"))
		if err != nil {
			server.WriteError(w, http.StatusBadGateway, "project_files_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, res)
	})

	mux.HandleFunc("PUT /workspaces/{slug}/projects/{pid}/files", func(w http.ResponseWriter, r *http.Request) {
		if deps.External == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "project_repo_unavailable")
			return
		}
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		res, err := deps.External.PutProjectFiles(r.Context(), r.PathValue("slug"), r.PathValue("pid"), body)
		if err != nil {
			server.WriteError(w, http.StatusBadGateway, "project_files_write_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, res)
	})

	mux.HandleFunc("GET /workspaces/{slug}/projects/{pid}/archive", func(w http.ResponseWriter, r *http.Request) {
		if deps.External == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "project_repo_unavailable")
			return
		}
		data, ct, err := deps.External.GetProjectArchive(r.Context(), r.PathValue("slug"), r.PathValue("pid"))
		if err != nil {
			server.WriteError(w, http.StatusBadGateway, "project_archive_failed")
			return
		}
		if ct == "" {
			ct = "application/gzip"
		}
		w.Header().Set("Content-Type", ct)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	})

	mux.HandleFunc("GET /workspaces/{slug}/projects/{pid}/commits", func(w http.ResponseWriter, r *http.Request) {
		if deps.External == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "project_repo_unavailable")
			return
		}
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		res, err := deps.External.GetProjectCommits(r.Context(), r.PathValue("slug"), r.PathValue("pid"), limit)
		if err != nil {
			server.WriteError(w, http.StatusBadGateway, "project_commits_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, res)
	})

	mux.HandleFunc("GET /workspaces/{slug}/projects/{pid}/issues", func(w http.ResponseWriter, r *http.Request) {
		if deps.External == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "project_repo_unavailable")
			return
		}
		issues, err := deps.External.ListProjectIssues(r.Context(), r.PathValue("slug"), r.PathValue("pid"))
		if err != nil {
			server.WriteError(w, http.StatusBadGateway, "issues_list_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"issues": issues})
	})

	mux.HandleFunc("GET /workspaces/{slug}/projects/{pid}/issues/{number}", func(w http.ResponseWriter, r *http.Request) {
		if deps.External == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "project_repo_unavailable")
			return
		}
		num, err := strconv.Atoi(r.PathValue("number"))
		if err != nil || num < 1 {
			server.WriteError(w, http.StatusBadRequest, "invalid_issue_number")
			return
		}
		issue, err := deps.External.GetProjectIssue(r.Context(), r.PathValue("slug"), r.PathValue("pid"), num)
		if err != nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"issue": issue})
	})

	mux.HandleFunc("POST /workspaces/{slug}/projects/{pid}/issues", func(w http.ResponseWriter, r *http.Request) {
		if deps.External == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "project_repo_unavailable")
			return
		}
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		issue, err := deps.External.CreateProjectIssue(r.Context(), r.PathValue("slug"), r.PathValue("pid"), body)
		if err != nil {
			server.WriteError(w, http.StatusBadGateway, "issue_create_failed")
			return
		}
		server.WriteJSON(w, http.StatusCreated, map[string]any{"issue": issue})
	})

	mux.HandleFunc("PATCH /workspaces/{slug}/projects/{pid}/issues/{number}", func(w http.ResponseWriter, r *http.Request) {
		if deps.External == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "project_repo_unavailable")
			return
		}
		num, err := strconv.Atoi(r.PathValue("number"))
		if err != nil || num < 1 {
			server.WriteError(w, http.StatusBadRequest, "invalid_issue_number")
			return
		}
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		issue, err := deps.External.PatchProjectIssue(r.Context(), r.PathValue("slug"), r.PathValue("pid"), num, body)
		if err != nil {
			server.WriteError(w, http.StatusBadGateway, "issue_patch_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"issue": issue})
	})

	mux.HandleFunc("POST /workspaces/{slug}/projects/{pid}/issues/{number}/comments", func(w http.ResponseWriter, r *http.Request) {
		if deps.External == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "project_repo_unavailable")
			return
		}
		num, err := strconv.Atoi(r.PathValue("number"))
		if err != nil || num < 1 {
			server.WriteError(w, http.StatusBadRequest, "invalid_issue_number")
			return
		}
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		text, _ := body["body"].(string)
		comment, err := deps.External.AddIssueComment(r.Context(), r.PathValue("slug"), r.PathValue("pid"), num, text)
		if err != nil {
			server.WriteError(w, http.StatusBadGateway, "comment_create_failed")
			return
		}
		server.WriteJSON(w, http.StatusCreated, map[string]any{"comment": comment})
	})

	mux.HandleFunc("POST /workspaces/{slug}/projects/{pid}/github-export", func(w http.ResponseWriter, r *http.Request) {
		if deps.External == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "project_repo_unavailable")
			return
		}
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		res, err := deps.External.PublishGithubExport(r.Context(), r.PathValue("slug"), r.PathValue("pid"), body)
		if err != nil {
			server.WriteError(w, http.StatusBadGateway, "github_export_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, res)
	})
}

func registerPlatformHostAndLedgerRoutes(mux *http.ServeMux, deps PlatformStateAPIDeps) {
	mux.HandleFunc("PUT /gitea/{org}/{repo}/collaborators/{username}", func(w http.ResponseWriter, r *http.Request) {
		if deps.External == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "gitea_unavailable")
			return
		}
		body, _ := server.ReadJSONMap(r)
		perm, _ := body["permission"].(string)
		if perm == "" {
			perm = "write"
		}
		if err := deps.External.AddGiteaCollaborator(r.Context(), r.PathValue("org"), r.PathValue("repo"), r.PathValue("username"), perm); err != nil {
			server.WriteError(w, http.StatusBadGateway, "gitea_collaborator_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("DELETE /gitea/{org}/{repo}/collaborators/{username}", func(w http.ResponseWriter, r *http.Request) {
		if deps.External == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "gitea_unavailable")
			return
		}
		if err := deps.External.RemoveGiteaCollaborator(r.Context(), r.PathValue("org"), r.PathValue("repo"), r.PathValue("username")); err != nil {
			server.WriteError(w, http.StatusBadGateway, "gitea_collaborator_failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("POST /mattermost/teams/{teamId}/members", func(w http.ResponseWriter, r *http.Request) {
		if deps.ChatHost == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "mattermost_unavailable")
			return
		}
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		mmUserID, _ := body["user_id"].(string)
		roles, _ := body["roles"].(string)
		if err := deps.ChatHost.AddTeamMember(r.Context(), r.PathValue("teamId"), mmUserID, roles); err != nil {
			server.WriteError(w, http.StatusBadGateway, "mattermost_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("POST /mattermost/channels/{channelId}/members", func(w http.ResponseWriter, r *http.Request) {
		if deps.ChatHost == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "mattermost_unavailable")
			return
		}
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		mmUserID, _ := body["user_id"].(string)
		if err := deps.ChatHost.AddChannelMember(r.Context(), r.PathValue("channelId"), mmUserID); err != nil {
			server.WriteError(w, http.StatusBadGateway, "mattermost_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("DELETE /mattermost/channels/{channelId}/members/{mmUserId}", func(w http.ResponseWriter, r *http.Request) {
		if deps.ChatHost == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "mattermost_unavailable")
			return
		}
		if err := deps.ChatHost.RemoveChannelMember(r.Context(), r.PathValue("channelId"), r.PathValue("mmUserId")); err != nil {
			server.WriteError(w, http.StatusBadGateway, "mattermost_failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	for _, col := range []string{"teams", "users", "bots", "channels", "commands"} {
		collection := col
		mux.HandleFunc("POST /mattermost/"+collection+"/ensure", func(w http.ResponseWriter, r *http.Request) {
			if deps.ChatHost == nil {
				server.WriteError(w, http.StatusServiceUnavailable, "mattermost_unavailable")
				return
			}
			body, err := server.ReadJSONMap(r)
			if err != nil {
				server.WriteError(w, http.StatusBadRequest, "invalid_request")
				return
			}
			switch collection {
			case "teams":
				name, _ := body["name"].(string)
				display, _ := body["displayName"].(string)
				typ, _ := body["type"].(string)
				out, err := deps.ChatHost.EnsureTeam(r.Context(), hosts.ChannelTeamSpec{Name: name, DisplayName: display, InviteOnly: typ != "O"})
				if err != nil {
					server.WriteError(w, http.StatusBadGateway, "mattermost_failed")
					return
				}
				server.WriteJSON(w, http.StatusOK, out)
			case "channels":
				teamID, _ := body["teamId"].(string)
				name, _ := body["name"].(string)
				display, _ := body["displayName"].(string)
				typ, _ := body["type"].(string)
				out, err := deps.ChatHost.EnsureChannel(r.Context(), hosts.ChannelSpec{TeamID: teamID, Name: name, DisplayName: display, Private: typ == "P"})
				if err != nil {
					server.WriteError(w, http.StatusBadGateway, "mattermost_failed")
					return
				}
				server.WriteJSON(w, http.StatusOK, out)
			default:
				server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
			}
		})
	}

	mux.HandleFunc("POST /conversations/authorize", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		uid, _ := body["uid"].(string)
		slug, _ := body["workspaceSlug"].(string)
		if !isSafeUID(uid) || !validUsernameRe.MatchString(slug) {
			server.WriteError(w, http.StatusBadRequest, "invalid_conversation_request")
			return
		}
		ws, err := deps.Store.GetWorkspace(r.Context(), slug)
		if err != nil || ws == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		authorized := ws.OwnerUID == uid
		if !authorized {
			members, _ := deps.Store.ListWorkspaceMembers(r.Context(), slug)
			for _, m := range members {
				if m.UID == uid {
					authorized = true
					break
				}
			}
		}
		if !authorized {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"authorized": true, "workspaceSlug": slug})
	})

	mux.HandleFunc("POST /schedules/register", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		if err := deps.Store.RegisterSchedule(r.Context(), body); err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "schedule_register_failed")
			return
		}
		server.WriteJSON(w, http.StatusCreated, map[string]any{"ok": true})
	})

	mux.HandleFunc("DELETE /schedules/{gatewayId}/{agentId}/{jobId}", func(w http.ResponseWriter, r *http.Request) {
		if err := deps.Store.DeleteSchedule(r.Context(), r.PathValue("gatewayId"), r.PathValue("agentId"), r.PathValue("jobId")); err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "schedule_delete_failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("POST /schedules/verify", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		ok, err := deps.Store.VerifySchedule(r.Context(), body)
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "schedule_verify_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"valid": ok})
	})

	mux.HandleFunc("POST /approvals/vm", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		if err := deps.Store.RecordVmApproval(r.Context(), body); err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "approval_record_failed")
			return
		}
		server.WriteJSON(w, http.StatusCreated, map[string]any{"ok": true})
	})

	mux.HandleFunc("POST /approvals/verify-vm-reviewer", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		ok, err := deps.Store.VerifyVmReviewer(r.Context(), body)
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "reviewer_verify_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"authorized": ok})
	})
}

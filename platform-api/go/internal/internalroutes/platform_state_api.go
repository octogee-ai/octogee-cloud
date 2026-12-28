package internalroutes

import (
	"encoding/json"
	"errors"
	"maps"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

const (
	maxSafeBuilderSudoGeneration = int64(9007199254740991)
	maxBuilderSudoPatchAttempts  = 4
)

func parseBuilderSudoGeneration(raw any) (int64, bool) {
	switch v := raw.(type) {
	case json.Number:
		s := strings.TrimSpace(v.String())
		if s == "" || strings.ContainsAny(s, ".eE") {
			return 0, false
		}
		n, err := v.Int64()
		if err != nil || n < 1 || n > maxSafeBuilderSudoGeneration {
			return 0, false
		}
		return n, true
	case int64:
		if v < 1 || v > maxSafeBuilderSudoGeneration {
			return 0, false
		}
		return v, true
	case int:
		n := int64(v)
		if n < 1 || n > maxSafeBuilderSudoGeneration {
			return 0, false
		}
		return n, true
	case int32:
		n := int64(v)
		if n < 1 || n > maxSafeBuilderSudoGeneration {
			return 0, false
		}
		return n, true
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v || v < 1 || v > float64(maxSafeBuilderSudoGeneration) {
			return 0, false
		}
		return int64(v), true
	default:
		return 0, false
	}
}

func readBuilderSudoGeneration(access map[string]any) int64 {
	if access == nil {
		return 0
	}
	raw, exists := access["verifiedAt"]
	if !exists || raw == nil {
		return 0
	}
	if gen, ok := parseBuilderSudoGeneration(raw); ok {
		return gen
	}
	if n, ok := raw.(json.Number); ok {
		if f, err := n.Float64(); err == nil {
			if gen, ok := parseBuilderSudoGeneration(f); ok {
				return gen
			}
		}
	}
	return 0
}

func NewPlatformStateAPIHandler(deps PlatformStateAPIDeps) http.Handler {
	mux := newPlatformRoutes(deps)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !requireProductAPIActor(w, r) {
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func registerPlatformUserRoutes(mux *http.ServeMux, deps PlatformStateAPIDeps) {
	registerProductAccount(mux, deps)
	batchHandler := func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		rawUIDs, ok := body["uids"].([]any)
		if !ok || len(rawUIDs) > 500 {
			server.WriteError(w, 400, "invalid_uids")
			return
		}
		var uids []string
		for _, v := range rawUIDs {
			if s, ok := v.(string); ok && isSafeUID(s) {
				uids = append(uids, s)
			} else {
				server.WriteError(w, 400, "invalid_uids")
				return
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
			server.WriteJSON(w, http.StatusOK, u)
			return
		}
		if parts[0] == "by-agent" && (len(parts) == 2 || len(parts) == 3) {
			gw := ""
			if len(parts) == 3 {
				gw = parts[1]
			}
			u, err := deps.Store.FindByAgent(r.Context(), parts[len(parts)-1], gw)
			if err != nil {
				server.WriteError(w, 503, "store_unavailable")
				return
			}
			if u == nil {
				server.WriteError(w, 404, "not_found")
				return
			}
			server.WriteJSON(w, 200, u)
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
			server.WriteJSON(w, http.StatusOK, u)
		case len(parts) == 3 && parts[1] == "secrets":
			sec, err := deps.Store.GetUserSecret(r.Context(), uid, parts[2])
			if err != nil || sec == nil {
				server.WriteError(w, http.StatusNotFound, "not_found")
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			server.WriteJSON(w, 200, secretRecord(sec))
		case len(parts) == 2 && parts[1] == "agent-identity":
			id, err := deps.Store.GetAgentIdentity(r.Context(), uid)
			if err != nil {
				server.WriteError(w, 503, "agent_identity_unavailable")
				return
			}
			if id == nil {
				server.WriteError(w, 404, "not_found")
				return
			}
			server.WriteJSON(w, http.StatusOK, id)
		case len(parts) == 2 && parts[1] == "model-credentials":
			cred, err := deps.Store.GetModelCredential(r.Context(), uid)
			if err != nil {
				server.WriteError(w, 503, "store_unavailable")
				return
			}
			links, err := deps.Store.SubscriptionSummaries(r.Context(), uid)
			if err != nil {
				server.WriteError(w, 503, "store_unavailable")
				return
			}
			server.WriteJSON(w, 200, publicCredential(uid, cred, links))
		case (len(parts) == 2 || len(parts) == 3) && parts[1] == "connectors":
			id := ""
			if len(parts) == 3 {
				id = parts[2]
			}
			writeConnectors(w, r, deps, uid, id)
		case len(parts) == 2 && parts[1] == "github-repos":
			writeGithubRepos(w, r, deps, uid)
		default:
			server.WriteError(w, http.StatusNotFound, "not_found")
		}
	})

	mux.HandleFunc("GET /agents/{agentId}", func(w http.ResponseWriter, r *http.Request) {
		writeAgentIdentity(w, r, deps)
	})

	registerProductConnectors(mux, deps)
	mux.HandleFunc("DELETE /users/{uid}/secrets/{secretId}", func(w http.ResponseWriter, r *http.Request) {
		if err := deps.Store.DeleteUserSecret(r.Context(), r.PathValue("uid"), r.PathValue("secretId")); writeOwnerRefusal(w, err) {
			return
		} else if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "secret_delete_failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("POST /users/{uid}/self-deletion", deps.scheduleSelfDeletion)
	registerUserLeaseRoutes(mux, deps)
	mux.HandleFunc("POST /users/{uid}/byot-sync", deps.syncModelCredential)
}

func registerPlatformGatewayAndConfigRoutes(mux *http.ServeMux, deps PlatformStateAPIDeps) {
	mux.HandleFunc("GET /gateways/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		gatewayID := r.PathValue("gatewayId")
		uid := ""
		if vals := r.URL.Query()["uid"]; len(vals) == 1 {
			uid = strings.TrimSpace(vals[0])
		}
		root, err := loadGatewayRootWithTurnKey(ctx, gatewayID, deps.Store.GetGatewayRoot, deps.Store.GetGatewayTurnCapabilityKey)
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "store_unavailable")
			return
		}
		fleetRegistry, err := deps.Store.GetFleetRegistry(ctx, gatewayID)
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "store_unavailable")
			return
		}
		var assignment *platformstate.GatewayAssignment
		if uid != "" {
			assignment, err = deps.Store.GetAssignment(ctx, gatewayID, uid)
			if err != nil {
				server.WriteError(w, http.StatusServiceUnavailable, "store_unavailable")
				return
			}
		}
		if root == nil && fleetRegistry == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		out := struct {
			*platformstate.GatewayRoot
			GatewayID     string                             `json:"gatewayId"`
			Root          *platformstate.GatewayRoot         `json:"root"`
			FleetRegistry *platformstate.FleetRegistryRecord `json:"fleetRegistry"`
			Assignment    **platformstate.GatewayAssignment  `json:"assignment,omitempty"`
		}{
			GatewayRoot:   root,
			GatewayID:     gatewayID,
			Root:          root,
			FleetRegistry: fleetRegistry,
		}
		if uid != "" {
			out.Assignment = &assignment
		}
		server.WriteJSON(w, http.StatusOK, out)
	})

	mux.HandleFunc("PATCH /gateways/{gatewayId}/builder-sudo", func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		gatewayID := strings.TrimSpace(r.PathValue("gatewayId"))
		if !validGatewayID(gatewayID) {
			server.WriteError(w, http.StatusBadRequest, "invalid_gateway_id")
			return
		}
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		ownerUID := strings.TrimSpace(bodyString(body, "ownerUid"))
		allow, hasAllow := body["allowPasswordlessSudo"].(bool)
		if !isSafeUID(ownerUID) || !hasAllow {
			server.WriteError(w, http.StatusBadRequest, "invalid_builder_sudo_input")
			return
		}
		var reqGen int64
		if rawGen, hasGen := body["generation"]; hasGen {
			gen, ok := parseBuilderSudoGeneration(rawGen)
			if !ok {
				server.WriteError(w, http.StatusBadRequest, "invalid_builder_sudo_input")
				return
			}
			reqGen = gen
		} else if allow {
			server.WriteError(w, http.StatusBadRequest, "builder_sudo_generation_required")
			return
		}

		for attempt := 0; attempt < maxBuilderSudoPatchAttempts; attempt++ {
			root, err := deps.Store.GetGatewayRoot(ctx, gatewayID)
			if err != nil {
				server.WriteError(w, http.StatusServiceUnavailable, "store_unavailable")
				return
			}
			if root == nil {
				server.WriteError(w, http.StatusNotFound, "not_found")
				return
			}
			if root.OwnerUID == nil || *root.OwnerUID != ownerUID {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
			if strings.TrimSpace(root.Revision) == "" {
				server.WriteError(w, http.StatusConflict, "revision_required")
				return
			}

			curGen := readBuilderSudoGeneration(root.BuilderAccess)
			var curAllow bool
			var hasCurAllow bool
			if root.BuilderAccess != nil {
				curAllow, hasCurAllow = root.BuilderAccess["allowPasswordlessSudo"].(bool)
			}

			nextAccess := maps.Clone(root.BuilderAccess)
			if nextAccess == nil {
				nextAccess = map[string]any{}
			}
			var writtenGen int64
			if reqGen > 0 {
				if reqGen < curGen {
					server.WriteError(w, http.StatusConflict, "stale_builder_sudo_generation")
					return
				}
				if reqGen == curGen {
					if hasCurAllow && curAllow == allow {
						server.WriteJSON(w, http.StatusOK, map[string]any{
							"ok":                    true,
							"allowPasswordlessSudo": allow,
							"generation":            curGen,
						})
						return
					}
					server.WriteError(w, http.StatusConflict, "stale_builder_sudo_generation")
					return
				}
				writtenGen = reqGen
			} else {
				if curGen > 0 {
					server.WriteError(w, http.StatusConflict, "stale_builder_sudo_generation")
					return
				}
				writtenGen = min(max(int64(1), deps.millis()), maxSafeBuilderSudoGeneration)
			}
			nextAccess["allowPasswordlessSudo"] = allow
			nextAccess["verifiedAt"] = writtenGen
			nextAccess["verifiedBy"] = ownerUID

			fence := &platformstate.GatewayRootFence{Revision: root.Revision}
			err = deps.Store.PatchGatewayRoot(ctx, gatewayID, map[string]any{
				"builderAccess": nextAccess,
				"updatedAt":     deps.millis(),
				"updatedBy":     ownerUID,
			}, fence)
			if err == nil {
				server.WriteJSON(w, http.StatusOK, map[string]any{
					"ok":                    true,
					"allowPasswordlessSudo": allow,
					"generation":            writtenGen,
				})
				return
			}
			var conflict *platformstate.FenceMismatchError
			var missing *platformstate.MissingRecordError
			switch {
			case errors.As(err, &conflict):
				if attempt+1 < maxBuilderSudoPatchAttempts {
					continue
				}
				server.WriteError(w, http.StatusConflict, "conflict")
			case errors.As(err, &missing):
				server.WriteError(w, http.StatusNotFound, "not_found")
			default:
				server.WriteError(w, http.StatusServiceUnavailable, "store_unavailable")
			}
			return
		}
	})

	mux.HandleFunc("POST /control-sessions", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		var cs platformstate.ControlSession
		raw, _ := json.Marshal(body)
		if err := json.Unmarshal(raw, &cs); err != nil || strings.TrimSpace(cs.SessionHash) == "" || strings.TrimSpace(cs.UID) == "" || strings.TrimSpace(cs.GatewayID) == "" || body["expiresAt"] == nil || cs.Grant == nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_control_session")
			return
		}
		if cs.CreatedAt == nil {
			now := deps.millis()
			cs.CreatedAt = &now
		}
		if err := deps.Store.PutControlSession(r.Context(), cs); err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "control_session_put_failed")
			return
		}
		server.WriteJSON(w, http.StatusCreated, cs)
	})
	mux.HandleFunc("DELETE /control-sessions/by-attachment/{attachmentId}", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.PathValue("attachmentId"))
		if id == "" {
			server.WriteError(w, 400, "invalid_control_session")
			return
		}
		if _, err := deps.Store.DeleteControlSessionsByAttachment(r.Context(), id); err != nil {
			server.WriteError(w, 503, "control_session_delete_failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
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
		slug, _ := body["slug"].(string)
		owner, _ := body["ownerUid"].(string)
		slug, owner = strings.TrimSpace(slug), strings.TrimSpace(owner)
		if err != nil || slug == "" || owner == "" {
			server.WriteError(w, http.StatusBadRequest, "invalid_workspace_input")
			return
		}
		id, _ := body["id"].(string)
		if id = strings.TrimSpace(id); id == "" {
			id = slug
		}
		fields := map[string]any{"slug": slug, "id": id, "ownerUid": owner, "ownerActive": true,
			"createdAt": platformstate.ServerNowMarker, "updatedAt": platformstate.ServerNowMarker}
		if active, present := body["ownerActive"]; present {
			if _, ok := active.(bool); ok || active == nil {
				fields["ownerActive"] = active
			}
		}
		for _, key := range []string{"mattermostTeamId", "giteaOrgName", "giteaRepoName"} {
			if value, ok := body[key].(string); ok {
				fields[key] = value
			}
		}
		if err := deps.Store.ReserveWorkspace(r.Context(), fields); err != nil {
			var exists *platformstate.AlreadyExistsError
			var duplicate *platformstate.DuplicateRecordError
			if errors.As(err, &exists) || errors.As(err, &duplicate) {
				server.WriteError(w, http.StatusConflict, "workspace_taken")
			} else {
				server.WriteError(w, http.StatusServiceUnavailable, "workspace_put_failed")
			}
			return
		}
		ws, err := deps.Store.GetWorkspace(r.Context(), slug)
		if err != nil || ws == nil || ws.OwnerUID != owner {
			server.WriteError(w, http.StatusServiceUnavailable, "workspace_read_failed")
			return
		}
		server.WriteJSON(w, http.StatusCreated, ws)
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
		writeWorkspaceIncludes(w, r, deps, ws)
	})

	mux.HandleFunc("GET /workspaces/{slug}/members", func(w http.ResponseWriter, r *http.Request) {
		members, err := deps.Store.ListWorkspaceMembers(r.Context(), r.PathValue("slug"))
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "store_unavailable")
			return
		}
		server.WriteJSON(w, http.StatusOK, productItems(members))
	})

	mux.HandleFunc("GET /workspaces/{slug}/members/{uid}", func(w http.ResponseWriter, r *http.Request) {
		writeWorkspaceMember(w, r, deps)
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
		writeWorkspaceMember(w, r, deps)
	})

	mux.HandleFunc("DELETE /workspaces/{slug}/members/{uid}", func(w http.ResponseWriter, r *http.Request) {
		if err := deps.Store.DeleteWorkspaceMember(r.Context(), r.PathValue("slug"), r.PathValue("uid")); err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "member_delete_failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("GET /workspaces/{slug}/channels", func(w http.ResponseWriter, r *http.Request) {
		chans, err := deps.Store.ListWorkspaceChannels(r.Context(), productChannelScope(r))
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "store_unavailable")
			return
		}
		server.WriteJSON(w, http.StatusOK, productItems(chans))
	})

	mux.HandleFunc("GET /workspaces/{slug}/channels/{channelId}", func(w http.ResponseWriter, r *http.Request) {
		ch, err := deps.Store.GetWorkspaceChannel(r.Context(), productChannelScope(r), r.PathValue("channelId"))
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
		if err := deps.Store.PutWorkspaceChannel(r.Context(), productChannelScope(r), body); err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "channel_patch_failed")
			return
		}
		channel, err := deps.Store.GetWorkspaceChannel(r.Context(), productChannelScope(r), r.PathValue("channelId"))
		if err != nil || channel == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "channel_read_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, channel)
	})

	mux.HandleFunc("GET /workspaces/{slug}/projects", func(w http.ResponseWriter, r *http.Request) {
		projs, err := deps.Store.ListWorkspaceProjects(r.Context(), r.PathValue("slug"))
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "store_unavailable")
			return
		}
		server.WriteJSON(w, http.StatusOK, productItems(projs))
	})

	mux.HandleFunc("POST /workspaces/{slug}/projects", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		body["workspaceSlug"] = r.PathValue("slug")
		if err := deps.Store.PutWorkspaceProject(r.Context(), body); writeOwnerRefusal(w, err) {
			return
		} else if err != nil {
			server.WriteError(w, http.StatusConflict, "project_put_failed")
			return
		}
		pid, _ := body["projectSlug"].(string)
		writeProductProject(w, r, deps, pid, 201)
	})

	mux.HandleFunc("GET /workspaces/{slug}/projects/{pid}", func(w http.ResponseWriter, r *http.Request) {
		proj, err := deps.Store.GetWorkspaceProject(r.Context(), r.PathValue("slug"), r.PathValue("pid"))
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "store_unavailable")
			return
		}
		if proj == nil {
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
		if err := deps.Store.PatchWorkspaceProject(r.Context(), r.PathValue("slug"), r.PathValue("pid"), body, proj.Revision); writeOwnerRefusal(w, err) {
			return
		} else if err != nil {
			server.WriteError(w, http.StatusConflict, "project_patch_conflict")
			return
		}
		writeProductProject(w, r, deps, r.PathValue("pid"), 200)
	})

	mux.HandleFunc("DELETE /workspaces/{slug}/projects/{pid}", func(w http.ResponseWriter, r *http.Request) { removeProductProject(w, r, deps) })
	mux.HandleFunc("GET /projects", func(w http.ResponseWriter, r *http.Request) {
		ownerUID := strings.TrimSpace(r.URL.Query().Get("ownerUid"))
		projs, err := deps.Store.ListAllProjectsByOwner(r.Context(), ownerUID)
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "store_unavailable")
			return
		}
		server.WriteJSON(w, http.StatusOK, productItems(projs))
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
		writeProjectMembers(w, r, deps)
	})

	mux.HandleFunc("DELETE /workspaces/{slug}/projects/{pid}/members/{uid}", func(w http.ResponseWriter, r *http.Request) { removeProductProjectMember(w, r, deps) })

	for _, action := range []string{"archive", "restore"} {
		mux.HandleFunc("POST /workspaces/{slug}/projects/{pid}/"+action, func(w http.ResponseWriter, r *http.Request) { archiveProductProject(w, r, deps, action == "archive") })
	}
	registerProjectFiles(mux, deps)
	registerProjectReads(mux, deps)
	registerProjectIssues(mux, deps)
	mux.HandleFunc("POST /workspaces/{slug}/projects/{pid}/github-export", func(w http.ResponseWriter, r *http.Request) {
		publishGithubExport(w, r, deps)
	})
	mux.HandleFunc("POST /workspaces/{slug}/projects/{pid}/github-sync", func(w http.ResponseWriter, r *http.Request) {
		syncGithubProject(w, r, deps)
	})
}

func registerPlatformHostAndLedgerRoutes(mux *http.ServeMux, deps PlatformStateAPIDeps) {
	registerProductHostRoutes(mux, deps)
	registerRepositoryWebhook(mux, deps)
	registerMattermostEnsure(mux, deps)
	mux.HandleFunc("POST /conversations/authorize", func(w http.ResponseWriter, r *http.Request) { authorizeConversation(w, r, deps) })
	registerProductLedger(mux, deps)
}

func newPlatformRoutes(deps PlatformStateAPIDeps) *http.ServeMux {
	mux := http.NewServeMux()
	registerPlatformUserRoutes(mux, deps)
	registerPlatformGatewayAndConfigRoutes(mux, deps)
	registerPlatformWorkspaceAndProjectRoutes(mux, deps)
	registerPlatformHostAndLedgerRoutes(mux, deps)
	registerProductQueries(mux, deps)
	registerProductLifecycle(mux, deps)
	return mux
}

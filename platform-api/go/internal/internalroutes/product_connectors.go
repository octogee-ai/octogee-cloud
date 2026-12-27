package internalroutes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/connectors"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/projects"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

func connectorTime(v any, now int64) (*int64, bool) {
	if v == nil {
		return nil, true
	}
	if agentObject(v)["serverNow"] == true {
		return &now, true
	}
	n, ok := v.(json.Number)
	if !ok {
		return nil, false
	}
	t, err := n.Int64()
	return &t, err == nil
}
func validStrings(b map[string]any, keys ...string) bool {
	for _, k := range keys {
		if b[k] != nil {
			if _, ok := b[k].(string); !ok {
				return false
			}
		}
	}
	return true
}
func scopesList(raw any) ([]string, bool) {
	if raw == nil {
		return []string{}, true
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, false
	}
	scopes := make([]string, len(items))
	for i, item := range items {
		scopes[i], ok = item.(string)
		if !ok {
			return nil, false
		}
	}
	return scopes, true
}
func secretRecord(sec *platformstate.UserSecret) map[string]any {
	out := map[string]any{"kind": sec.Kind, "secretId": sec.SecretID}
	if sec.Kind == "connector" {
		out["encryptedAccessToken"], out["encryptedRefreshToken"], out["detail"] = sec.EncryptedAccessToken, sec.EncryptedRefreshToken, agentObject(sec.Detail)
	} else {
		out["projectId"], out["personalToken"], out["mattermostUserId"], out["createdAt"], out["rotatedAt"] = sec.ProjectID, sec.PersonalToken, sec.MattermostUserID, sec.CreatedAt, sec.RotatedAt
	}
	return out
}
func parseSecret(b map[string]any, id string, now int64) (platformstate.UserSecret, bool) {
	s := platformstate.UserSecret{SecretID: id, Kind: bodyString(b, "kind")}
	if s.Kind != platformstate.SecretKindOf(id) {
		return s, false
	}
	if s.Kind == "connector" {
		if !validStrings(b, "encryptedAccessToken", "encryptedRefreshToken") {
			return s, false
		}
		if value, ok := b["encryptedAccessToken"].(string); ok {
			s.EncryptedAccessToken = &value
		}
		if value, ok := b["encryptedRefreshToken"].(string); ok {
			s.EncryptedRefreshToken = &value
		}
		if b["detail"] != nil {
			if _, ok := b["detail"].(map[string]any); !ok {
				return s, false
			}
		}
		s.Detail = agentObject(b["detail"])
		return s, true
	}
	s.PersonalToken = bodyString(b, "personalToken")
	if strings.TrimSpace(s.PersonalToken) == "" || !validStrings(b, "mattermostUserId", "projectId") {
		return s, false
	}
	if value, ok := b["mattermostUserId"].(string); ok {
		s.MattermostUserID = &value
	}
	if value, ok := b["projectId"].(string); ok {
		s.ProjectID = &value
	}
	var ok bool
	s.CreatedAt = &now
	if v, exists := b["createdAt"]; exists {
		s.CreatedAt, ok = connectorTime(v, now)
		if !ok {
			return s, false
		}
	}
	s.RotatedAt, ok = connectorTime(b["rotatedAt"], now)
	return s, ok
}
func writeConnectors(w http.ResponseWriter, r *http.Request, d PlatformStateAPIDeps, uid, id string) {
	rows, err := d.Store.ListUserConnectors(r.Context(), uid, id)
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return
	}
	if id == "" {
		server.WriteJSON(w, 200, productItems(rows))
		return
	}
	if len(rows) == 0 {
		server.WriteError(w, 404, "not_found")
		return
	}
	server.WriteJSON(w, 200, rows[0])
}
func connectorInput(b map[string]any, uid, id string, now int64) map[string]any {
	status := bodyString(b, "status")
	if !slices.Contains([]string{"connected", "disconnected", "error", "pending"}, status) || !validStrings(b, "accountLabel", "error") {
		return nil
	}
	if b["captureMethod"] != nil && !slices.Contains([]string{"oauth-web", "device", "pat", "fields", "local-pairing"}, bodyString(b, "captureMethod")) {
		return nil
	}
	scopes, ok := scopesList(b["scopes"])
	if !ok {
		return nil
	}
	if b["detail"] != nil {
		if _, ok := b["detail"].(map[string]any); !ok {
			return nil
		}
	}
	connected, ok := connectorTime(b["connectedAt"], now)
	if !ok {
		return nil
	}
	if _, exists := b["connectedAt"]; !exists && status == "connected" {
		connected = &now
	}
	verified, ok := connectorTime(b["verifiedAt"], now)
	if !ok {
		return nil
	}
	return map[string]any{"uid": uid, "connectorId": id, "status": status, "accountLabel": b["accountLabel"], "scopes": scopes, "detail": agentObject(b["detail"]), "captureMethod": b["captureMethod"], "error": b["error"], "connectedAt": connected, "verifiedAt": verified, "updatedAt": now}
}
func registerProductConnectors(mux *http.ServeMux, d PlatformStateAPIDeps) {
	mux.HandleFunc("POST /users/{uid}/connectors/{connectorId}/fresh-token", func(w http.ResponseWriter, r *http.Request) {
		uid, id := r.PathValue("uid"), r.PathValue("connectorId")
		if !connectors.Implemented(id) {
			server.WriteError(w, 404, "unknown_connector")
			return
		}
		if d.ReadFreshToken == nil {
			server.WriteError(w, 503, "connector_refresh_unavailable")
			return
		}
		value, reason, err := d.ReadFreshToken(r.Context(), uid, id)
		if err != nil {
			server.WriteError(w, 502, "connector_refresh_failed")
			return
		}
		if value == "" {
			if reason == "reauth_required" {
				server.WriteError(w, 409, reason)
			} else {
				server.WriteError(w, 404, "not_connected")
			}
			return
		}
		rows, err := d.Store.ListUserConnectors(r.Context(), uid, id)
		if err != nil {
			server.WriteError(w, 503, "store_unavailable")
			return
		}
		secret, err := d.Store.GetUserSecret(r.Context(), uid, id)
		if err != nil {
			server.WriteError(w, 503, "store_unavailable")
			return
		}
		var scopes any = []string{}
		if len(rows) > 0 && rows[0]["scopes"] != nil {
			scopes = rows[0]["scopes"]
		}
		var expiresAt any
		if secret != nil && secret.Kind == "connector" {
			switch v := secret.Detail["expiresAt"].(type) {
			case int64, float64, int, json.Number:
				expiresAt = v
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		server.WriteJSON(w, 200, map[string]any{"accessToken": value, "expiresAt": expiresAt, "scopes": scopes})
	})
	mux.HandleFunc("PUT /users/{uid}/secrets/{secretId}", func(w http.ResponseWriter, r *http.Request) {
		b, err := server.ReadJSONMap(r)
		s, ok := parseSecret(b, r.PathValue("secretId"), d.millis())
		if err != nil || !ok {
			server.WriteError(w, 400, "invalid_secret_payload")
			return
		}
		if err := d.Store.PutUserSecret(r.Context(), r.PathValue("uid"), s); writeOwnerRefusal(w, err) {
			return
		} else if err != nil {
			server.WriteError(w, 503, "secret_put_failed")
			return
		}
		server.WriteJSON(w, 200, map[string]bool{"ok": true})
	})
	for _, method := range []string{"PUT", "DELETE"} {
		mux.HandleFunc(method+" /users/{uid}/connectors/{connectorId}", func(w http.ResponseWriter, r *http.Request) {
			uid, id := r.PathValue("uid"), r.PathValue("connectorId")
			if platformstate.SecretKindOf(id) != "connector" {
				server.WriteError(w, 400, "invalid_connector_input")
				return
			}
			var missing *platformstate.MissingRecordError
			var b map[string]any
			if method == "DELETE" {
				if err := d.Store.DeleteUserSecret(r.Context(), uid, id); err != nil && !errors.As(err, &missing) {
					server.WriteError(w, 503, "connector_delete_failed")
					return
				}
				b = map[string]any{"status": "disconnected"}
			} else {
				var err error
				b, err = server.ReadJSONMap(r)
				if err != nil {
					server.WriteError(w, 400, "invalid_connector_input")
					return
				}
			}
			record := connectorInput(b, uid, id, d.millis())
			if record == nil {
				server.WriteError(w, 400, "invalid_connector_input")
				return
			}
			if err := d.Store.PutConnector(r.Context(), record); err != nil {
				server.WriteError(w, 503, "connector_put_failed")
				return
			}
			if method == "DELETE" {
				w.WriteHeader(204)
				return
			}
			writeConnectors(w, r, d, uid, id)
		})
	}
	mux.HandleFunc("POST /users/{uid}/connect-flows", func(w http.ResponseWriter, r *http.Request) {
		b, err := server.ReadJSONMap(r)
		id := strings.TrimSpace(bodyString(b, "flowId"))
		if id == "" {
			id = leaseUUID()
		}
		connector := strings.TrimSpace(bodyString(b, "connectorId"))
		kind := bodyString(b, "kind")
		scopes, ok := scopesList(b["requestedScopes"])
		expire, valid := connectorTime(b["expireAt"], 0)
		if err != nil || connector == "" || !slices.Contains([]string{"oauth-web", "device", "local-pairing"}, kind) || !ok || !valid || expire == nil || !validStrings(b, "codeVerifier", "encryptedDeviceCode") {
			server.WriteError(w, 400, "invalid_connect_flow")
			return
		}
		created := d.millis()
		if value, valid := connectorTime(b["createdAt"], created); valid && value != nil {
			created = *value
		}
		flow := map[string]any{"flowId": id, "uid": r.PathValue("uid"), "connectorId": connector, "kind": kind, "requestedScopes": scopes, "codeVerifier": b["codeVerifier"], "encryptedDeviceCode": b["encryptedDeviceCode"], "createdAt": created, "expireAt": *expire, "consumedAt": nil, "outcome": nil}
		if err := d.Store.CreateConnectFlow(r.Context(), flow); err != nil {
			server.WriteError(w, 409, "connect_flow_create_failed")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		server.WriteJSON(w, 201, flow)
	})
	for _, method := range []string{"GET", "PATCH"} {
		mux.HandleFunc(method+" /connect-flows/{flowId}", func(w http.ResponseWriter, r *http.Request) {
			id := r.PathValue("flowId")
			if method == "PATCH" {
				b, err := server.ReadJSONMap(r)
				patch := map[string]any{}
				if raw, ok := b["consumedAt"]; ok {
					v, valid := connectorTime(raw, d.millis())
					if !valid {
						server.WriteError(w, 400, "invalid_connect_flow_patch")
						return
					}
					patch["consumedAt"] = v
				}
				if raw, ok := b["outcome"]; ok {
					if raw != nil && !slices.Contains([]string{"connected", "cancelled", "failed"}, bodyString(b, "outcome")) {
						server.WriteError(w, 400, "invalid_connect_flow_patch")
						return
					}
					patch["outcome"] = raw
				}
				if err != nil || len(patch) == 0 {
					server.WriteError(w, 400, "invalid_connect_flow_patch")
					return
				}
				var missing *platformstate.MissingRecordError
				err = d.Store.PatchConnectFlow(r.Context(), id, patch)
				if errors.As(err, &missing) {
					server.WriteError(w, 404, "not_found")
					return
				}
				if err != nil {
					server.WriteError(w, 503, "connect_flow_patch_failed")
					return
				}
			}
			flow, err := d.Store.GetConnectFlow(r.Context(), id)
			if err != nil {
				server.WriteError(w, 503, "store_unavailable")
				return
			}
			if flow == nil {
				server.WriteError(w, 404, "not_found")
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			server.WriteJSON(w, 200, flow)
		})
	}
}

func writeGithubRepos(w http.ResponseWriter, r *http.Request, d PlatformStateAPIDeps, uid string) {
	user, err := d.Store.GetUser(r.Context(), uid)
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return
	}
	if user == nil || user.Slug == nil || !platformstate.ValidUsername(*user.Slug) || user.AccountLifecycle != nil && user.AccountLifecycle.Status != "active" {
		server.WriteError(w, 404, "not_found")
		return
	}
	if d.ReadFreshToken == nil {
		server.WriteError(w, 503, "github_unavailable")
		return
	}
	value, reason, err := d.ReadFreshToken(r.Context(), uid, "github")
	if err != nil {
		server.WriteError(w, 502, "github_list_failed")
		return
	}
	if value == "" {
		if reason == "reauth_required" {
			server.WriteError(w, 422, "github_reauth_required")
		} else {
			server.WriteError(w, 422, "github_not_connected")
		}
		return
	}
	result, err := d.ListGithubSources(r.Context(), value)
	if err != nil {
		server.WriteError(w, 502, "github_list_failed")
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	server.WriteJSON(w, 200, result)
}

func (d PlatformStateAPIDeps) ListGithubSources(ctx context.Context, value string) (any, error) {
	gh := d.Github
	if gh == nil {
		gh = projects.NewGithubClient(nil)
	}
	repos, truncated, err := gh.ListRepos(ctx, value)
	if err != nil {
		return nil, err
	}
	summaries := make([]map[string]any, 0, len(repos))
	for _, row := range repos {
		summaries = append(summaries, map[string]any{
			"owner": agentObject(row["owner"])["login"], "repo": row["name"], "fullName": row["full_name"], "private": row["private"], "description": row["description"], "updatedAt": row["updated_at"], "defaultBranch": row["default_branch"], "sizeKiB": row["size"],
		})
	}
	return map[string]any{"repos": summaries, "truncated": truncated}, nil
}

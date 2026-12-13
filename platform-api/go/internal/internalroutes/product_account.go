package internalroutes

import (
	"encoding/base64"
	"errors"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

func appearancePatch(b map[string]any) (map[string]any, bool) {
	out := map[string]any{}
	for _, key := range []string{"displayName", "avatarObjectPath"} {
		v, ok := b[key]
		if !ok {
			continue
		}
		if v == nil || agentObject(v)["clear"] == true {
			out[key] = nil
			continue
		}
		s, ok := v.(string)
		if !ok {
			return nil, false
		}
		s = strings.TrimSpace(s)
		if key == "avatarObjectPath" && (s == "" || strings.HasPrefix(s, "/") || slices.Contains(strings.Split(s, "/"), "..")) {
			return nil, false
		}
		out[key] = s
	}
	return out, true
}
func registerProductAccount(mux *http.ServeMux, d PlatformStateAPIDeps) {
	for _, method := range []string{"PUT", "PATCH"} {
		mux.HandleFunc(method+" /users/{uid}/account", func(w http.ResponseWriter, r *http.Request) {
			uid := r.PathValue("uid")
			ctx := r.Context()
			b, err := server.ReadJSONMap(r)
			patch, ok := appearancePatch(b)
			name, email := strings.TrimSpace(bodyString(b, "name")), strings.TrimSpace(bodyString(b, "email"))
			if !isSafeUID(uid) || err != nil || !ok || method == "PATCH" && len(patch) == 0 || method == "PUT" && (name == "" || email == "") {
				server.WriteError(w, 400, "invalid_account_input")
				return
			}
			account, err := d.Store.GetUserAccount(ctx, uid)
			if err != nil {
				server.WriteError(w, 503, "store_unavailable")
				return
			}
			status := 200
			if account == nil && method == "PUT" {
				err := d.Store.PutUserAccount(ctx, platformstate.UserAccountRecord{UID: uid, Name: name, Email: email, CreatedAt: d.millis()}, true)
				var exists *platformstate.AlreadyExistsError
				if err != nil && !errors.As(err, &exists) {
					server.WriteError(w, 503, "account_create_failed")
					return
				}
				account, err = d.Store.GetUserAccount(ctx, uid)
				if err != nil || account == nil {
					server.WriteError(w, 503, "account_create_failed")
					return
				}
				status = 201
			}
			if len(patch) == 0 {
				server.WriteJSON(w, status, account)
				return
			}
			err = d.Store.PatchUser(ctx, uid, patch, nil)
			var missing *platformstate.MissingRecordError
			if errors.As(err, &missing) {
				server.WriteError(w, 404, "not_found")
				return
			}
			if err != nil {
				server.WriteError(w, 503, "store_unavailable")
				return
			}
			user, err := d.Store.GetUser(ctx, uid)
			if err != nil {
				server.WriteError(w, 503, "store_unavailable")
				return
			}
			if user == nil {
				server.WriteError(w, 404, "not_found")
				return
			}
			out := map[string]any{"uid": uid, "displayName": user.DisplayName, "avatarObjectPath": user.AvatarObjectPath}
			if account != nil {
				out["name"], out["email"], out["createdAt"] = account.Name, account.Email, account.CreatedAt
			}
			server.WriteJSON(w, status, out)
		})
	}
	mux.HandleFunc("PUT /users/{uid}/agent-identity", func(w http.ResponseWriter, r *http.Request) {
		uid := r.PathValue("uid")
		ctx := r.Context()
		b, err := server.ReadJSONMap(r)
		if !isSafeUID(uid) || err != nil {
			server.WriteError(w, 400, "invalid_agent_identity")
			return
		}
		for key, limit := range map[string]int{"name": 80, "emoji": 32, "persona": 2000} {
			if b[key] != nil {
				v, ok := b[key].(string)
				if !ok || utf8.RuneCountInString(v) > limit {
					server.WriteError(w, 400, "invalid_agent_identity")
					return
				}
			}
		}
		if b["look"] != nil {
			if _, ok := b["look"].(map[string]any); !ok {
				server.WriteError(w, 400, "invalid_agent_identity")
				return
			}
		}
		if v, ok := b["syncMattermost"]; ok && v != true && v != false {
			server.WriteError(w, 400, "invalid_agent_identity")
			return
		}
		var avatar []byte
		if b["avatarBase64"] != nil {
			avatar, err = base64.StdEncoding.DecodeString(bodyString(b, "avatarBase64"))
			if err != nil || len(avatar) == 0 || len(avatar) > 5<<20 {
				server.WriteError(w, 400, "invalid_avatar_payload")
				return
			}
		}
		old, err := d.Store.GetAgentIdentity(ctx, uid)
		if err != nil {
			server.WriteError(w, 503, "store_unavailable")
			return
		}
		id := bodyString(old, "mattermostUserId")
		if raw, exists := b["mattermostUserId"]; exists {
			id = bodyString(b, "mattermostUserId")
			if raw != nil && !mmID.MatchString(id) {
				server.WriteError(w, 400, "invalid_agent_identity")
				return
			}
		}
		if err := d.Store.PutAgentIdentity(ctx, uid, id, d.millis()); err != nil {
			server.WriteError(w, 503, "agent_identity_write_failed")
			return
		}
		name := bodyString(b, "name")
		sync := id != "" && b["syncMattermost"] != false
		if sync && (name != "" || avatar != nil) {
			if d.ChatHost == nil {
				server.WriteError(w, 503, "mattermost_unavailable")
				return
			}
			if name != "" && chatFailed(w, d.ChatHost.RenameBot(ctx, id, name)) {
				return
			}
			if avatar != nil && chatFailed(w, d.ChatHost.UploadAvatar(ctx, id, avatar)) {
				return
			}
		}
		out, err := d.Store.GetAgentIdentity(ctx, uid)
		if err != nil || out == nil {
			server.WriteError(w, 503, "store_unavailable")
			return
		}
		for _, key := range []string{"name", "emoji", "persona", "look"} {
			if value, ok := b[key]; ok {
				out[key] = value
			}
		}
		out["mattermostDisplayNameSynced"], out["mattermostAvatarSynced"] = sync && name != "", sync && avatar != nil
		server.WriteJSON(w, 200, out)
	})
}

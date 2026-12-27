package internalroutes

import (
	"context"
	"encoding/base64"
	"errors"
	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

var (
	mmID       = regexp.MustCompile("^[a-z0-9]{26}$")
	mmUsername = regexp.MustCompile("^[a-z0-9][a-z0-9._-]{0,63}$")
	mmChannel  = regexp.MustCompile("^[a-z0-9][a-z0-9_-]{0,63}$")
)

type collaboratorStore interface {
	AddGiteaCollaborator(context.Context, string, string, string, string) error
	RemoveGiteaCollaborator(context.Context, string, string, string) error
}

func registerProductHostRoutes(mux *http.ServeMux, d PlatformStateAPIDeps) {
	var git collaboratorStore
	if d.External != nil {
		git = d.External
	} else if d.GitHost != nil {
		git = d.GitHost
	}
	for _, method := range []string{"PUT", "DELETE"} {
		mux.HandleFunc(method+" /gitea/{org}/{repo}/collaborators/{username}", func(w http.ResponseWriter, r *http.Request) {
			if git == nil {
				server.WriteError(w, 503, "gitea_unavailable")
				return
			}
			org, repo, user := r.PathValue("org"), r.PathValue("repo"), r.PathValue("username")
			if r.Method == "DELETE" {
				remove := func() error { return git.RemoveGiteaCollaborator(r.Context(), org, repo, user) }
				if expected := r.URL.Query().Get("repositoryId"); expected != "" {
					id, err := strconv.ParseInt(expected, 10, 64)
					if err != nil || id < 1 {
						server.WriteError(w, 400, "invalid_repository_id")
						return
					}
					if d.GitHost == nil {
						server.WriteError(w, 503, "gitea_unavailable")
						return
					}
					remove = func() error { return d.GitHost.RemoveRepositoryCollaborator(r.Context(), org, repo, user, id) }
				}
				if err := remove(); errors.Is(err, hosts.ErrRepoChanged) {
					server.WriteError(w, 409, "repository_changed")
					return
				} else if err != nil {
					server.WriteError(w, 502, "gitea_collaborator_failed")
					return
				}
				w.WriteHeader(204)
				return
			}
			body, err := server.ReadJSONMap(r)
			perm, _ := body["permission"].(string)
			if _, ok := body["permission"]; !ok {
				perm = "write"
			}
			if err != nil || (perm != "read" && perm != "write" && perm != "admin") {
				server.WriteError(w, 400, "invalid_permission")
				return
			}
			if err := git.AddGiteaCollaborator(r.Context(), org, repo, user, perm); err != nil {
				server.WriteError(w, 502, "gitea_collaborator_failed")
				return
			}
			server.WriteJSON(w, 200, map[string]any{"ok": true, "org": org, "repo": repo, "username": user, "permission": perm})
		})
	}
	register := func(pattern string, fn func(http.ResponseWriter, *http.Request, map[string]any)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if d.ChatHost == nil {
				server.WriteError(w, 503, "mattermost_unavailable")
				return
			}
			for _, key := range []string{"channelId", "teamId", "mmUserId"} {
				if value := r.PathValue(key); value != "" && !mmID.MatchString(value) {
					server.WriteError(w, 400, "invalid_mattermost_id")
					return
				}
			}
			var b map[string]any
			if r.Method == "POST" || r.Method == "PATCH" {
				var err error
				b, err = server.ReadJSONMap(r)
				if err != nil {
					server.WriteError(w, 400, "invalid_request")
					return
				}
			}
			fn(w, r, b)
		})
	}
	c := d.ChatHost
	for _, key := range []string{"channelId", "teamId"} {
		collection := "channels"
		if key == "teamId" {
			collection = "teams"
		}
		register("POST /mattermost/"+collection+"/{"+key+"}/members", func(w http.ResponseWriter, r *http.Request, b map[string]any) {
			id, user := r.PathValue(key), bodyString(b, "mmUserId", "userId", "user_id")
			if !mmID.MatchString(user) {
				server.WriteError(w, 400, "invalid_member")
				return
			}
			m, already, err := c.Join(r.Context(), key == "teamId", id, user)
			if chatFailed(w, err) {
				return
			}
			out := map[string]any{"ok": true, key: id, "mmUserId": user, "alreadyMember": already}
			if m != nil {
				out["member"] = m
			}
			server.WriteJSON(w, 200, out)
		})
	}
	register("DELETE /mattermost/channels/{channelId}/members/{mmUserId}", func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		if chatFailed(w, c.LeaveChannel(r.Context(), r.PathValue("channelId"), r.PathValue("mmUserId"))) {
			return
		}
		w.WriteHeader(204)
	})
	register("GET /mattermost/channels/{channelId}/members", func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		page, n := queryNumber(r, "page", 0, 0, 10000), queryNumber(r, "perPage", 200, 1, 200)
		if page < 0 || n < 0 {
			server.WriteError(w, 400, "invalid_pagination")
			return
		}
		members, err := c.ListChannelMembers(r.Context(), r.PathValue("channelId"), page, n)
		if !chatFailed(w, err) {
			server.WriteJSON(w, 200, productItems(members))
		}
	})
	register("GET /mattermost/channels/{channelId}/posts", func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		n, before := queryNumber(r, "perPage", 100, 1, 200), r.URL.Query().Get("before")
		if n < 0 || before != "" && !mmID.MatchString(before) {
			server.WriteError(w, 400, "invalid_pagination")
			return
		}
		raw, err := c.ChannelPosts(r.Context(), r.PathValue("channelId"), before, n)
		if chatFailed(w, err) {
			return
		}
		out := normalizedPosts(raw)
		if out == nil {
			server.WriteError(w, 502, "invalid_mattermost_response")
			return
		}
		server.WriteJSON(w, 200, out)
	})
	register("PATCH /mattermost/teams/{teamId}", func(w http.ResponseWriter, r *http.Request, b map[string]any) {
		id, name := r.PathValue("teamId"), strings.TrimSpace(bodyString(b, "displayName"))
		if name == "" || utf8.RuneCountInString(name) > 64 {
			server.WriteError(w, 400, "invalid_team_patch_input")
			return
		}
		if !chatFailed(w, c.RenameTeam(r.Context(), id, name)) {
			server.WriteJSON(w, 200, map[string]any{"ok": true, "teamId": id, "displayName": name})
		}
	})
	register("POST /mattermost/users/{mmUserId}/avatar", func(w http.ResponseWriter, r *http.Request, b map[string]any) {
		id := r.PathValue("mmUserId")
		img, err := base64.StdEncoding.DecodeString(strings.TrimSpace(bodyString(b, "imageBase64", "avatarBase64", "pngBase64")))
		if err != nil || len(img) == 0 || len(img) > 5<<20 {
			server.WriteError(w, 400, "invalid_avatar_payload")
			return
		}
		if !chatFailed(w, c.UploadAvatar(r.Context(), id, img)) {
			server.WriteJSON(w, 200, map[string]any{"ok": true, "mmUserId": id})
		}
	})
	register("POST /mattermost/lookup", func(w http.ResponseWriter, r *http.Request, b map[string]any) {
		kind := bodyString(b, "kind")
		field, values := lookupRequest(kind, b)
		if field == "" {
			server.WriteError(w, 400, "invalid_lookup")
			return
		}
		out, err := c.Lookup(r.Context(), kind, values)
		if !chatFailed(w, err) {
			server.WriteJSON(w, 200, map[string]any{field: out})
		}
	})
	register("POST /mattermost/posts", func(w http.ResponseWriter, r *http.Request, b map[string]any) { createChatPost(w, r, d, b) })
}

func chatFailed(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, hosts.ErrChatNotFound) {
		server.WriteError(w, 404, "not_found")
	} else {
		server.WriteError(w, 502, "mattermost_failed")
	}
	return true
}

func queryNumber(r *http.Request, key string, fallback, min, max int) int {
	if !r.URL.Query().Has(key) {
		return fallback
	}
	n, err := strconv.Atoi(r.URL.Query().Get(key))
	if err != nil || n < min || n > max {
		return -1
	}
	return n
}

func bodyString(b map[string]any, keys ...string) string {
	for _, key := range keys {
		if s, ok := b[key].(string); ok {
			return s
		}
	}
	return ""
}

func lookupRequest(kind string, b map[string]any) (string, []string) {
	switch kind {
	case "channel":
		if v := bodyString(b, "channelId"); mmID.MatchString(v) {
			return "channel", []string{v}
		}
	case "user":
		if v := bodyString(b, "userId"); mmID.MatchString(v) {
			return "user", []string{v}
		}
	case "channel-by-name":
		if team, name := bodyString(b, "teamId"), bodyString(b, "channelName"); mmID.MatchString(team) && mmChannel.MatchString(name) {
			return "channel", []string{team, name}
		}
	case "user-by-username":
		if v := bodyString(b, "username"); mmUsername.MatchString(v) {
			return "user", []string{v}
		}
	case "users-by-ids", "users-by-usernames":
		key, pattern := "userIds", mmID
		if kind == "users-by-usernames" {
			key, pattern = "usernames", mmUsername
		}
		values, ok := b[key].([]any)
		if !ok || len(values) > 200 {
			return "", nil
		}
		out := make([]string, len(values))
		for i, x := range values {
			s, _ := x.(string)
			if !pattern.MatchString(s) {
				return "", nil
			}
			out[i] = s
		}
		return "users", out
	}
	return "", nil
}

func normalizedPosts(raw map[string]any) map[string]any {
	order, ok := raw["order"].([]any)
	if !ok {
		return nil
	}
	posts, ok := raw["posts"].(map[string]any)
	if !ok {
		return nil
	}
	for key, item := range posts {
		p, _ := item.(map[string]any)
		id := key
		if v, exists := p["id"]; exists {
			id, ok = v.(string)
			if !ok {
				return nil
			}
		}
		user, uok := p["user_id"].(string)
		typ, tok := p["type"].(string)
		created, cok := p["create_at"].(float64)
		deleted, dok := p["delete_at"].(float64)
		if !uok || !tok || !cok || !dok {
			return nil
		}
		posts[key] = map[string]any{"id": id, "user_id": user, "type": typ, "create_at": created, "delete_at": deleted}
	}
	for _, value := range order {
		key, _ := value.(string)
		if key == "" || posts[key] == nil {
			return nil
		}
	}
	return map[string]any{"order": order, "posts": posts}
}

func createChatPost(w http.ResponseWriter, r *http.Request, d PlatformStateAPIDeps, b map[string]any) {
	id, msg := bodyString(b, "channelId"), bodyString(b, "message")
	if !mmID.MatchString(id) || strings.TrimSpace(msg) == "" || utf8.RuneCountInString(msg) > 16384 {
		server.WriteError(w, 400, "invalid_post_input")
		return
	}
	body := map[string]any{"channel_id": id, "message": msg}
	if v, ok := b["rootId"]; ok && v != "" {
		if !mmID.MatchString(bodyString(b, "rootId")) {
			server.WriteError(w, 400, "invalid_root_id")
			return
		}
		body["root_id"] = v
	}
	if v, ok := b["pendingPostId"]; ok {
		if !isSafeUID(bodyString(b, "pendingPostId")) {
			server.WriteError(w, 400, "invalid_pending_post_id")
			return
		}
		body["pending_post_id"] = v
	}
	if v, ok := b["props"]; ok {
		if _, ok := v.(map[string]any); !ok {
			server.WriteError(w, 400, "invalid_post_props")
			return
		}
		body["props"] = v
	}
	var token string
	if role, ok := b["as"]; ok && role != "admin" {
		uid := bodyString(b, "uid")
		if !isSafeUID(uid) {
			server.WriteError(w, 400, "invalid_uid")
			return
		}
		key := platformstate.DefaultAgentMattermostSecretID
		switch role {
		case "coach":
		case "project-agent":
			slug := bodyString(b, "projectSlug")
			if !mmChannel.MatchString(slug) {
				server.WriteError(w, 400, "invalid_project_agent_sender")
				return
			}
			key = platformstate.ProjectAgentSecretPrefix + slug
		default:
			server.WriteError(w, 400, "invalid_post_sender")
			return
		}
		secret, err := d.Store.GetUserSecret(r.Context(), uid, key)
		if err != nil {
			server.WriteError(w, 503, "store_unavailable")
			return
		}
		if secret == nil || secret.PersonalToken == "" || secret.Kind != platformstate.SecretKindOf(key) {
			server.WriteError(w, 404, "credentials_not_found")
			return
		}
		token = secret.PersonalToken
	}
	post, err := d.ChatHost.PostMessage(r.Context(), body, token)
	if !chatFailed(w, err) {
		server.WriteJSON(w, 201, post)
	}
}

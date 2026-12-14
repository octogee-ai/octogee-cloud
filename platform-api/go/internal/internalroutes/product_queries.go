package internalroutes

import (
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
	"net/http"
	"strings"
)

func productArray[T any](v []T) []T {
	if v == nil {
		return []T{}
	}
	return v
}
func productItems[T any](v []T) map[string][]T { return map[string][]T{"items": productArray(v)} }

func productChannelScope(r *http.Request) platformstate.WorkspaceChannelScope {
	scope := platformstate.WorkspaceChannelScope{WorkspaceSlug: r.PathValue("slug")}
	if p := r.URL.Query().Get("projectSlug"); p != "" {
		scope.ProjectSlug = &p
	}
	return scope
}
func publicCredential(uid string, c *platformstate.ModelCredentialRecord, links []map[string]any) map[string]any {
	out := map[string]any{"uid": uid, "provider": nil, "mode": nil, "connected": false, "status": nil, "reasonCode": nil, "fingerprint": nil, "baseUrl": nil, "model": nil, "subscriptionStatus": nil, "subscriptions": []any{}, "updatedAt": nil}
	if c != nil {
		out["provider"], out["mode"], out["connected"] = c.Provider, c.Mode, c.Active && c.Status == "active"
		out["status"], out["reasonCode"], out["fingerprint"] = c.Status, c.ReasonCode, c.Fingerprint
		out["baseUrl"], out["model"], out["updatedAt"] = c.BaseURL, c.Model, c.AddedAt
	}

	if c != nil && c.LastUsedAt != nil && *c.LastUsedAt > c.AddedAt {
		out["updatedAt"] = *c.LastUsedAt
	}
	out["subscriptions"] = productArray(links)
	var primary map[string]any
	for _, link := range links {
		if primary == nil || primary["status"] != "connected" && link["status"] == "connected" {
			primary = link
		}
		if agentNumber(link["updatedAt"]) > agentNumber(out["updatedAt"]) {
			out["updatedAt"] = link["updatedAt"]
		}
	}
	if primary != nil {
		if c == nil {
			out["provider"], out["mode"] = primary["provider"], "oauth"
		}
		out["subscriptionStatus"] = primary["status"]
		if primary["status"] == "connected" {
			out["connected"] = true
		}
	}
	return out
}

func writeWorkspaceIncludes(w http.ResponseWriter, r *http.Request, d PlatformStateAPIDeps, ws *platformstate.WorkspaceRecord) {
	out := struct {
		*platformstate.WorkspaceRecord
		Channels *[]platformstate.WorkspaceChannel `json:"channels,omitempty"`
		Members  *[]platformstate.WorkspaceMember  `json:"members,omitempty"`
		Projects *[]platformstate.WorkspaceProject `json:"projects,omitempty"`
		Identity *map[string]any                   `json:"agentIdentity,omitempty"`
	}{WorkspaceRecord: ws}
	var err error
	for _, field := range strings.Split(r.URL.Query().Get("include"), ",") {
		switch strings.TrimSpace(field) {
		case "":
			continue
		case "channels":
			var v []platformstate.WorkspaceChannel
			v, err = d.Store.ListWorkspaceChannels(r.Context(), platformstate.WorkspaceChannelScope{WorkspaceSlug: ws.Slug})
			v = productArray(v)
			out.Channels = &v
		case "members":
			var v []platformstate.WorkspaceMember
			v, err = d.Store.ListWorkspaceMembers(r.Context(), ws.Slug)
			v = productArray(v)
			out.Members = &v
		case "projects":
			var v []platformstate.WorkspaceProject
			v, err = d.Store.ListWorkspaceProjects(r.Context(), ws.Slug)
			v = productArray(v)
			out.Projects = &v
		case "agentIdentity":
			var v map[string]any
			v, err = d.Store.GetAgentIdentity(r.Context(), ws.OwnerUID)
			out.Identity = &v
		default:
			server.WriteError(w, 400, "invalid_include")
			return
		}
		if err != nil {
			server.WriteError(w, 503, "store_unavailable")
			return
		}
	}
	server.WriteJSON(w, 200, out)
}
func writeWorkspaceMember(w http.ResponseWriter, r *http.Request, d PlatformStateAPIDeps) {
	members, err := d.Store.ListWorkspaceMembers(r.Context(), r.PathValue("slug"))
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return
	}
	for _, m := range members {
		if m.UID == r.PathValue("uid") {
			server.WriteJSON(w, 200, m)
			return
		}
	}
	server.WriteError(w, 404, "not_found")
}
func writeProjectMembers(w http.ResponseWriter, r *http.Request, d PlatformStateAPIDeps) {
	uid := r.PathValue("uid")
	members, err := d.Store.ListProjectMembers(r.Context(), r.PathValue("slug"), r.PathValue("pid"), uid)
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return
	}
	if uid == "" {
		server.WriteJSON(w, 200, productItems(members))
		return
	}
	if len(members) != 1 || members[0].UID != uid {
		server.WriteError(w, 404, "not_found")
		return
	}
	server.WriteJSON(w, 200, members[0])
}
func writeProductProject(w http.ResponseWriter, r *http.Request, d PlatformStateAPIDeps, pid string, status int) {
	project, err := d.Store.GetWorkspaceProject(r.Context(), r.PathValue("slug"), pid)
	if err != nil || project == nil {
		server.WriteError(w, 503, "store_unavailable")
		return
	}
	server.WriteJSON(w, status, project)
}
func registerProductQueries(mux *http.ServeMux, d PlatformStateAPIDeps) {
	for _, path := range []string{"GET /workspaces/{slug}/projects/{pid}/members", "GET /workspaces/{slug}/projects/{pid}/members/{uid}"} {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) { writeProjectMembers(w, r, d) })
	}
	mux.HandleFunc("GET /channels/by-mattermost/{id}", func(w http.ResponseWriter, r *http.Request) {
		channel, err := d.Store.FindChannelByMattermostID(r.Context(), r.PathValue("id"))
		if err != nil {
			server.WriteError(w, 503, "store_unavailable")
			return
		}
		if channel == nil {
			server.WriteError(w, 404, "not_found")
			return
		}
		server.WriteJSON(w, 200, channel)
	})
}

func writeAgentIdentity(w http.ResponseWriter, r *http.Request, d PlatformStateAPIDeps) {
	ctx := r.Context()
	agent := r.PathValue("agentId")
	owner, err := d.Store.FindByAgent(ctx, agent, "")
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return
	}
	if owner == nil || owner.Slug == nil {
		server.WriteError(w, 404, "not_found")
		return
	}
	slug := *owner.Slug
	out := map[string]any{"agentId": agent, "uid": owner.UID, "workspaceSlug": slug, "projectSlug": nil, "mattermostUserId": nil, "displayName": nil, "username": slug + "-coach"}
	key := platformstate.DefaultAgentMattermostSecretID
	if strings.HasPrefix(agent, "octogee-"+slug+"-proj-") && strings.HasSuffix(agent, "-coach") {
		pid := strings.TrimSuffix(strings.TrimPrefix(agent, "octogee-"+slug+"-proj-"), "-coach")
		project, err := d.Store.GetWorkspaceProject(ctx, slug, pid)
		if err != nil {
			server.WriteError(w, 503, "store_unavailable")
			return
		}
		out["projectSlug"], out["username"], out["displayName"] = pid, projectAgentName(slug, pid), pid
		if project != nil {
			out["displayName"] = nonEmpty(agentObject(project.Agent["identity"])["name"], pid)
		}
		key = platformstate.ProjectAgentSecretPrefix + pid
	} else {
		id, err := d.Store.GetAgentIdentity(ctx, owner.UID)
		if err != nil {
			server.WriteError(w, 503, "store_unavailable")
			return
		}
		out["mattermostUserId"], out["displayName"], out["createdAt"], out["updatedAt"] = id["mattermostUserId"], id["name"], id["createdAt"], id["updatedAt"]
	}
	if out["mattermostUserId"] == nil {
		sec, err := d.Store.GetUserSecret(ctx, owner.UID, key)
		if err != nil {
			server.WriteError(w, 503, "store_unavailable")
			return
		}
		if sec != nil && sec.Kind == platformstate.SecretKindOf(key) {
			out["mattermostUserId"] = sec.MattermostUserID
		}
	}
	server.WriteJSON(w, 200, out)
}

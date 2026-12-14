package brokers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/publicroutes"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var errWorkspaceAccessScope = errors.New("workspace access requires a per-user gateway serving its owner's workspace")

type WorkspaceAccess struct {
	Runtime OpenClawRuntimeDeps
}

type workspaceAccessMember struct {
	UID      string   `json:"uid"`
	Sessions []string `json:"sessions"`
}

func (h WorkspaceAccess) scope(ctx context.Context, gatewayID string) (*platformstate.PlatformUserRecord, error) {
	root, err := h.Runtime.DB.Gateways.GetRoot(ctx, gatewayID)
	if err != nil {
		return nil, err
	}
	if !publicroutes.PerUserControlIdentity(root) || root.OwnerUID == nil {
		return nil, errWorkspaceAccessScope
	}
	owner, err := h.Runtime.DB.Users.Get(ctx, *root.OwnerUID)
	if err != nil {
		return nil, err
	}
	if owner == nil || !publicroutes.UserAssignedTo(owner, gatewayID, val(owner.Slug)) {
		return nil, errWorkspaceAccessScope
	}
	ws, err := h.Runtime.DB.Workspaces.Get(ctx, *owner.Slug)
	if err != nil {
		return nil, err
	}
	if ws == nil || ws.OwnerUID != owner.UID {
		return nil, errWorkspaceAccessScope
	}
	return owner, nil
}

func (h WorkspaceAccess) WorkspaceSlug(ctx context.Context, gatewayID string) (string, bool, error) {
	owner, err := h.scope(ctx, gatewayID)
	if errors.Is(err, errWorkspaceAccessScope) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return *owner.Slug, true, nil
}

func (h WorkspaceAccess) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	b, ok := middleware.BoundTenantFromContext(r.Context())
	if !ok || b.Kind != "gateway" || b.GatewayID == "" {
		server.WriteError(w, 403, "forbidden")
		return
	}
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, 400, "invalid_request")
		return
	}
	owner, err := h.scope(r.Context(), b.GatewayID)
	if errors.Is(err, errWorkspaceAccessScope) {
		server.WriteError(w, 403, "forbidden")
		return
	}
	if err != nil {
		server.WriteError(w, 503, "workspace_access_unavailable")
		return
	}
	if body["gatewayId"] != nil && body["gatewayId"] != b.GatewayID || body["workspaceSlug"] != nil && body["workspaceSlug"] != *owner.Slug {
		server.WriteError(w, 403, "forbidden")
		return
	}
	members, err := h.Runtime.desiredWorkspaceAccess(r.Context(), owner)
	if err != nil {
		server.WriteError(w, 503, "workspace_access_unavailable")
		return
	}
	raw, err := json.Marshal(members)
	if err != nil {
		server.WriteError(w, 503, "workspace_access_unavailable")
		return
	}
	sum := sha256.Sum256(raw)
	server.WriteJSON(w, 200, record{"workspaceSlug": *owner.Slug, "ownerUid": owner.UID, "revision": hex.EncodeToString(sum[:]), "members": members})
}

func (d OpenClawRuntimeDeps) desiredWorkspaceAccess(ctx context.Context, owner *platformstate.PlatformUserRecord) ([]workspaceAccessMember, error) {
	slug := *owner.Slug
	rows, err := d.DB.Workspaces.ListMembers(ctx, slug)
	if err != nil {
		return nil, err
	}
	members := []workspaceAccessMember{}
	for i := range rows {
		if rows[i].UID != owner.UID && publicroutes.IsCanonicalWorkspaceMembership(&rows[i]) {
			members = append(members, workspaceAccessMember{UID: rows[i].UID, Sessions: []string{}})
		}
	}
	slices.SortFunc(members, func(a, b workspaceAccessMember) int { return strings.Compare(a.UID, b.UID) })
	workspaceAgent, err := d.accessAgent(ctx, owner, "")
	if err != nil {
		return nil, err
	}
	shared, err := d.accessChannels(ctx, platformstate.WorkspaceChannelScope{WorkspaceSlug: slug}, workspaceAgent)
	if err != nil {
		return nil, err
	}
	for i := range members {
		members[i].Sessions = append(members[i].Sessions, shared...)
	}
	projects, err := d.DB.Workspaces.ListProjects(ctx, slug)
	if err != nil {
		return nil, err
	}
	for _, p := range projects {
		if p.ArchivedAt != nil || val(p.Status) == "archived" || val(p.CommercialLifecycleStatus) == "archived" {
			continue
		}
		agent := workspaceAgent
		if p.Agent != nil {
			if agent, err = d.accessAgent(ctx, owner, p.ProjectSlug); err != nil {
				return nil, err
			}
			if agent == "" {
				agent = workspaceAgent
			}
		}
		pid := p.ProjectSlug
		sessions, err := d.accessChannels(ctx, platformstate.WorkspaceChannelScope{WorkspaceSlug: slug, ProjectSlug: &pid}, agent)
		if err != nil {
			return nil, err
		}
		projectMembers, err := d.DB.Workspaces.ListProjectMembers(ctx, slug, pid, "")
		if err != nil {
			return nil, err
		}
		for i := range members {
			if slices.ContainsFunc(projectMembers, func(m platformstate.WorkspaceProjectMember) bool { return m.UID == members[i].UID }) {
				members[i].Sessions = append(members[i].Sessions, sessions...)
			}
		}
	}
	for i := range members {
		slices.Sort(members[i].Sessions)
	}
	return members, nil
}

func (d OpenClawRuntimeDeps) accessAgent(ctx context.Context, owner *platformstate.PlatformUserRecord, project string) (string, error) {
	agent, err := d.agentIdentity(ctx, owner, project)
	if err == errMissing {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	id, _ := agent["agentId"].(string)
	return id, nil
}

func (d OpenClawRuntimeDeps) accessChannels(ctx context.Context, scope platformstate.WorkspaceChannelScope, agent string) ([]string, error) {
	if agent == "" {
		return nil, nil
	}
	channels, err := d.DB.Workspaces.ListChannels(ctx, scope)
	if err != nil {
		return nil, err
	}
	if len(channels) > candidateLimit {
		return nil, errDirectory
	}
	sessions := []string{}
	for _, ch := range channels {
		shared := ch.ChannelID == "general" && val(ch.Kind) == "general" || scope.ProjectSlug == nil && val(ch.Kind) == "session"
		if ch.ArchivedAt != nil || !shared {
			continue
		}
		id := val(ch.MattermostChannelID)
		if !mmPostIDRe.MatchString(id) {
			return nil, errDirectory
		}
		sessions = append(sessions, "agent:"+agent+":mattermost:group:"+id)
	}
	return sessions, nil
}

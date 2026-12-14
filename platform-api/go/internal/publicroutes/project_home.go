package publicroutes

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var resourceSegment = regexp.MustCompile("^[A-Za-z0-9_.-]+$")

func publicResource(origin string, segments ...string) any {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" && u.Path != "/" {
		return nil
	}
	for _, s := range segments {
		if !resourceSegment.MatchString(s) || s == ".." || s == "." {
			return nil
		}
	}
	return u.Scheme + "://" + u.Host + "/" + strings.Join(segments, "/")
}

func (d WorkspaceSessions) home(w http.ResponseWriter, r *http.Request) {
	if os.Getenv("PROJECT_HOME_ENABLED") != "true" {
		server.WriteError(w, 404, "not-found")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	actor, _ := middleware.AuthUserFromContext(r.Context())
	result, err := d.homeProjects(r.Context(), actor.UID)
	if err != nil {
		server.WriteError(w, 503, "project_home_unavailable")
		return
	}
	server.WriteJSON(w, 200, result)
}
func (d WorkspaceSessions) homeProjects(ctx context.Context, uid string) (sessionObject, error) {
	u, err := d.DB.Users.Get(ctx, uid)
	if err != nil || u == nil {
		return nil, sessionBindingError
	}
	slug := sessionValue(u.Slug)
	owner, err := d.DB.Workspaces.Get(ctx, slug)
	if err != nil {
		return nil, err
	}
	mayCreate := owner != nil && owner.OwnerUID == uid && sessionValue(owner.MattermostTeamID) != "" && sessionValue(u.MattermostUserID) != ""
	var gateway sessionObject
	if u.Gateway != nil && d.Gateways != nil {
		root, err := d.Gateways.GetGatewayRoot(ctx, u.Gateway.GatewayID)
		if err != nil {
			return nil, err
		}
		if root != nil && sessionValue(root.OwnerUID) == uid && sessionValue(root.BuilderSlug) == slug {
			enabled := ControlUIAccessEnabled(root)
			gateway = sessionObject{"gatewayId": root.GatewayID, "gatewayClass": ResolveGatewayClass(root), "controlUiEligible": enabled, "controlUiReady": enabled && controlUIReady(ctx, d.Gateways, root)}
		}
	}
	projects := []sessionObject{}
	schema := pgx.Identifier{d.DB.Schema()}.Sanitize()
	rows, err := d.DB.Pool().Query(ctx, `SELECT workspace_slug,project_slug FROM `+schema+`.workspace_projects WHERE owner_uid=$1
 UNION SELECT workspace_slug,project_slug FROM `+schema+`.workspace_project_members WHERE uid=$1 ORDER BY 1,2`, uid)
	if err != nil {
		return nil, err
	}
	keys, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) ([2]string, error) {
		var k [2]string
		err := row.Scan(&k[0], &k[1])
		return k, err
	})
	if err != nil {
		return nil, err
	}
	for _, k := range keys {
		if !platformstate.ValidUsername(k[0]) || !projectNameRE.MatchString(k[1]) {
			continue
		}
		p, err := d.DB.Workspaces.GetProject(ctx, k[0], k[1])
		if err != nil {
			return nil, err
		}
		if p == nil {
			continue
		}
		ws, err := d.DB.Workspaces.Get(ctx, k[0])
		if err != nil {
			return nil, err
		}
		role := "member"
		var gw any
		if p.OwnerUID == uid {
			role = "owner"
			if k[0] == slug {
				gw = gateway
			}
		}
		readiness := "unavailable"
		if ws != nil && ws.OwnerUID == p.OwnerUID && sessionValue(p.Status) != "archived" && sessionValue(p.CommercialLifecycleStatus) != "archived" && p.ArchivedAt == nil && (p.PendingDeletion == nil || !*p.PendingDeletion) {
			switch sessionValue(p.ProvisioningState) {
			case "active":
				readiness = "ready"
			case "provisioning", "failed":
				readiness = *p.ProvisioningState
			}
		}
		var chat, git any
		hasChat, canAdd := false, false
		if readiness == "ready" {
			if sessionValue(ws.MattermostTeamID) != "" {
				channel, err := d.DB.Workspaces.GetChannel(ctx, platformstate.WorkspaceChannelScope{WorkspaceSlug: k[0], ProjectSlug: &k[1]}, "general")
				if err != nil {
					return nil, err
				}
				hasChat = channel != nil && channel.ArchivedAt == nil && sessionValue(channel.MattermostChannelID) != ""
				if hasChat {
					chat = publicResource(os.Getenv("MM_PUBLIC_URL"), k[0], "channels", k[0]+"-proj-"+k[1]+"-general")
				}
			}
			org, repo := sessionValue(ws.GiteaOrgName), sessionValue(p.GiteaRepoName)
			if org != "" && repo != "" {
				git = publicResource(os.Getenv("GITEA_PUBLIC_URL"), org, repo)
			}
			canAdd = role == "owner" && hasChat && repo != "" && org == hosts.WorkspaceGiteaOrg(k[0])
		}
		name := sessionValue(p.Name)
		if name == "" {
			name = k[1]
		}
		projects = append(projects, sessionObject{"workspaceSlug": k[0], "projectSlug": k[1], "name": name, "role": role, "canAddMember": canAdd, "readiness": readiness, "agentReady": hasChat && p.Agent["status"] == "ready", "chatUrl": chat, "gitUrl": git, "gateway": gw})
	}
	return sessionObject{"workspaceSlug": u.Slug, "canCreateProject": mayCreate, "projects": projects}, nil
}

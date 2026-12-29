package projects

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var (
	errProjectPrivate    = errors.New("This project is private. You need an invite to join.")
	errAccessChanged     = errors.New("Project access changed. Try again.")
	errAccessUnavailable = errors.New("Project chat or repository is not ready")
	errInactiveChat      = errors.New("Teammate does not have an active chat account")
	errChatMissing       = errors.New("Project chat membership is not provisioned")
)

type membershipChange struct {
	s                            *PlatformStateProjectsStore
	wid, pid, owner, caller, uid string
	self                         bool
}

func mountMembers(mux *http.ServeMux, deps ProjectsDeps) {
	for pattern, action := range map[string]string{
		"POST /{wid}/{pid}/members": "add", "DELETE /{wid}/{pid}/members/{guestUid}": "remove",
		"POST /{wid}/{pid}/join": "join", "POST /{wid}/{pid}/leave": "leave",
	} {
		var h http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { changeProjectMember(w, r, deps, action) })
		if deps.CreateLimiter != nil {
			h = deps.CreateLimiter.Middleware("user", h)
		}
		mux.Handle(pattern, middleware.RequireAuthenticatedUser(deps.VerifyToken, h))
	}
}

func changeProjectMember(w http.ResponseWriter, r *http.Request, deps ProjectsDeps, action string) {
	ctx := r.Context()
	actor, _ := middleware.AuthUserFromContext(ctx)
	managed := os.Getenv("PROJECT_HOME_ENABLED") == "true"
	wid, pid := r.PathValue("wid"), r.PathValue("pid")
	if action == "add" && !managed {
		server.WriteError(w, 404, "not-found")
		return
	}
	if !platformstate.ValidUsername(wid) || !validProjectIDRe.MatchString(pid) {
		server.WriteError(w, 404, "Project not found")
		return
	}
	p, err := deps.Store.GetWorkspaceProject(ctx, wid, pid)
	if err != nil {
		server.WriteError(w, 500, "Failed to read project")
		return
	}
	if p == nil {
		server.WriteError(w, 404, "Project not found")
		return
	}
	self := action == "join" || action == "leave"
	if !self && p.OwnerUID != actor.UID {
		msg := "Only the project owner can add teammates"
		if action == "remove" {
			msg = "Only the project owner can remove guests"
		}
		server.WriteError(w, 403, msg)
		return
	}
	adding := action == "add" || action == "join"
	if action == "add" && memberString(p.ProvisioningState) != "active" {
		state := memberString(p.ProvisioningState)
		if state == "" {
			state = "unknown"
		}
		server.WriteError(w, 409, "Project is not in a valid state for this action (current: "+state+")")
		return
	}
	if adding && memberString(p.CommercialLifecycleStatus) == "archived" {
		server.WriteJSON(w, 409, map[string]string{"error": "Project is archived", "code": "PROJECT_ARCHIVED"})
		return
	}
	s, ok := deps.Store.(*PlatformStateProjectsStore)
	if !ok || s.Store == nil || s.ChatHost == nil || s.GitHost == nil {
		server.WriteError(w, 503, "Project membership is unavailable")
		return
	}
	c := membershipChange{s: s, wid: wid, pid: pid, owner: p.OwnerUID, caller: actor.UID, uid: actor.UID, self: self}
	if action == "remove" {
		c.uid = r.PathValue("guestUid")
	}
	if action == "add" {
		body, readErr := server.ReadJSONMap(r)
		slug, _ := body["slug"].(string)
		slug = strings.TrimSpace(slug)
		if readErr != nil || !platformstate.ValidUsername(slug) {
			server.WriteError(w, 400, "Enter a valid teammate slug")
			return
		}
		u, lookupErr := s.Store.Users.FindBySlug(ctx, slug)
		if lookupErr != nil {
			server.WriteError(w, 500, "Failed to read teammate")
			return
		}
		if u == nil {
			server.WriteError(w, 404, "Teammate not found")
			return
		}
		c.uid = u.UID
	}
	if c.uid == c.owner {
		server.WriteError(w, 400, map[string]string{"add": "This account already owns the project", "join": "You already own this project", "remove": "Cannot remove the project owner", "leave": "You cannot leave your own project"}[action])
		return
	}
	result := map[string]bool{"success": true}
	if adding {
		var already bool
		if self && memberString(p.Visibility) == "private" {
			err = errProjectPrivate
		} else if managed {
			already, err = c.add(ctx)
		} else {
			already, err = c.legacyJoin(ctx)
		}
		if already {
			result["alreadyMember"] = true
		}
	} else {
		var absent bool
		absent, err = c.remove(ctx)
		if absent {
			result["notAMember"] = true
		}
	}
	if err == nil {
		server.WriteJSON(w, 200, result)
		return
	}
	switch err {
	case errProjectPrivate:
		server.WriteError(w, 403, err.Error())
	case errChatMissing:
		server.WriteError(w, 422, err.Error())
	case errInactiveChat, errAccessUnavailable, errAccessChanged:
		if action == "join" {
			server.WriteError(w, 409, "Project membership is not ready. Try again.")
		} else if err == errInactiveChat {
			server.WriteError(w, 422, err.Error())
		} else {
			server.WriteError(w, 409, err.Error())
		}
	default:
		if deps.Logger != nil {
			fields := servicelogger.Fields{"action": action, "workspaceSlug": wid, "projectSlug": pid, "error": err.Error()}
			if cause := errors.Unwrap(err); cause != nil {
				fields["cause"] = cause.Error()
			}
			deps.Logger.ErrorContext(ctx, "project access change failed", fields)
		}
		server.WriteError(w, 500, map[string]string{"add": "Could not finish adding the teammate. Retry with the same slug or contact your operator to revoke partial access.", "remove": "Failed to remove guest", "join": "Failed to join project", "leave": "Failed to leave project"}[action])
	}
}

func memberString(v *string) string {
	if v != nil {
		return *v
	}
	return ""
}
func (c membershipChange) channelName() string { return c.wid + "-proj-" + c.pid + "-general" }
func (c membershipChange) repo(name string) hosts.GitRepoRef {
	return hosts.GitRepoRef{Owner: hosts.WorkspaceGiteaOrg(c.wid), Repo: name}
}

func (c membershipChange) project(ctx context.Context, tx *platformstate.Store) (*platformstate.WorkspaceProject, error) {
	p, err := tx.Workspaces.GetProject(ctx, c.wid, c.pid)
	if err != nil {
		return nil, err
	}
	if p == nil || p.OwnerUID != c.owner || c.caller != c.owner && c.caller != c.uid {
		return nil, errAccessChanged
	}
	return p, nil
}

func (c membershipChange) bindings(ctx context.Context, tx *platformstate.Store, managed bool) (string, string, error) {
	ws, err := tx.Workspaces.Get(ctx, c.wid)
	if err != nil {
		return "", "", err
	}
	ch, err := tx.Workspaces.GetChannel(ctx, platformstate.WorkspaceChannelScope{WorkspaceSlug: c.wid, ProjectSlug: &c.pid}, "general")
	if err != nil {
		return "", "", err
	}
	if ws == nil || ws.OwnerUID != c.owner || memberString(ws.MattermostTeamID) == "" || ch == nil || memberString(ch.MattermostChannelID) == "" {
		return "", "", errAccessUnavailable
	}
	if managed && (ch.ArchivedAt != nil || ws.ChannelProvider != "managed" || ws.ChannelInstallation != "default" || ch.ChannelProvider != "managed" || ch.ChannelInstallation != "default" || ws.GitHost != "managed" || memberString(ws.GiteaOrgName) != hosts.WorkspaceGiteaOrg(c.wid)) {
		return "", "", errAccessUnavailable
	}
	return *ws.MattermostTeamID, *ch.MattermostChannelID, nil
}

func (c membershipChange) target(ctx context.Context, tx *platformstate.Store, p *platformstate.WorkspaceProject) (platformstate.ProjectGrant, error) {
	var g platformstate.ProjectGrant
	if c.self && (memberString(p.Visibility) == "" || *p.Visibility == "private") {
		return g, errProjectPrivate
	}
	if memberString(p.ProvisioningState) != "active" || p.OwnerActive != nil && !*p.OwnerActive || p.PendingDeletion != nil && *p.PendingDeletion || p.Archived != nil && *p.Archived || p.ArchivedAt != nil || memberString(p.CommercialLifecycleStatus) == "archived" || p.GitHost != "managed" || memberString(p.GiteaRepoName) == "" {
		return g, errAccessUnavailable
	}
	u, err := tx.Users.Get(ctx, c.uid)
	if err != nil {
		return g, err
	}
	if u == nil || memberString(u.Slug) == "" || memberString(u.MattermostUserID) == "" {
		if c.self {
			return g, errChatMissing
		}
		return g, errInactiveChat
	}
	if u.AccountLifecycle != nil && u.AccountLifecycle.Status != "active" {
		return g, errInactiveChat
	}
	team, room, err := c.bindings(ctx, tx, true)
	if err != nil {
		return g, err
	}
	return platformstate.ProjectGrant{UID: c.uid, TeamID: team, ChannelID: room, ChatUserID: *u.MattermostUserID, Repo: *p.GiteaRepoName, GitUsername: hosts.GiteaUsername(*u.Slug)}, nil
}

func (c membershipChange) verifyHosts(ctx context.Context, g platformstate.ProjectGrant) (string, error) {
	active, err := c.s.ChatHost.ActiveProjectUser(ctx, g.ChatUserID, false)
	if err != nil {
		return "", err
	}
	if !active {
		return "", errInactiveChat
	}
	bound, err := c.s.ChatHost.BoundProjectChannel(ctx, g.ChannelID, g.TeamID, c.channelName(), true)
	if err != nil {
		return "", err
	}
	if !bound {
		return "", errAccessUnavailable
	}
	id, err := c.s.GitHost.BoundProjectRepoID(ctx, c.repo(g.Repo))
	if err != nil {
		return "", err
	}
	if id == "" || g.RepoID != "" && g.RepoID != id {
		return "", errAccessUnavailable
	}
	return id, nil
}

func sameGrantTarget(a, b platformstate.ProjectGrant) bool {
	return a.TeamID == b.TeamID && a.ChannelID == b.ChannelID && a.ChatUserID == b.ChatUserID && a.Repo == b.Repo && a.GitUsername == b.GitUsername
}

// Persist the original host ownership before adding access. A retry after a
// partial host failure must still know which privileges the project owns.
func (c membershipChange) prepare(ctx context.Context, tx *platformstate.Store) (string, error) {
	p, err := c.project(ctx, tx)
	if err != nil {
		return "", err
	}
	g, err := c.target(ctx, tx, p)
	if err != nil {
		return "", err
	}
	existing, err := tx.Workspaces.GetProjectGrant(ctx, p, c.uid)
	if err != nil {
		return "", err
	}
	if existing != nil {
		if !sameGrantTarget(*existing, g) {
			return "", errAccessChanged
		}
		return existing.ID, nil
	}
	member, err := tx.Workspaces.HasProjectMember(ctx, p, c.uid)
	if err != nil {
		return "", err
	}
	if member {
		return "", tx.Workspaces.SyncProjectMemberCount(ctx, p, false)
	}
	team, err := tx.Workspaces.ProjectMembershipTeam(ctx, g.TeamID, g.ChatUserID)
	if err != nil {
		return "", err
	}
	bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	g.RepoID, err = c.verifyHosts(bounded, g)
	if err != nil {
		return "", err
	}
	chat, err := c.s.ChatHost.HasProjectChannelMember(bounded, g.ChannelID, g.ChatUserID)
	if err != nil {
		return "", err
	}
	git, err := c.s.GitHost.HasProjectCollaborator(bounded, c.repo(g.Repo), g.GitUsername)
	if err != nil {
		return "", err
	}
	var createTeam *bool
	if team == nil {
		present, err := c.s.ChatHost.HasProjectTeamMember(bounded, g.TeamID, g.ChatUserID)
		if err != nil {
			return "", err
		}
		manage := !present
		createTeam = &manage
	}
	g.ManageChat, g.ManageGit = !chat, !git
	var id [16]byte
	rand.Read(id[:])
	g.ID = fmt.Sprintf("%x", id)
	if err = tx.Workspaces.CreateProjectGrant(ctx, p, g, createTeam); err != nil {
		return "", err
	}
	return g.ID, tx.Workspaces.PatchProject(ctx, c.wid, c.pid, map[string]any{"updatedAt": platformstate.ServerNowMarker}, p.Revision)
}

func (c membershipChange) add(ctx context.Context) (bool, error) {
	var id string
	err := c.s.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "project.membership.prepare"}, func(tx *platformstate.Store) error {
		var e error
		id, e = c.prepare(ctx, tx)
		return e
	})
	var exists *platformstate.AlreadyExistsError
	if errors.As(err, &exists) {
		return false, errAccessChanged
	}
	if err != nil || id == "" {
		return id == "", err
	}
	var member bool
	err = c.s.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "project.membership.apply"}, func(tx *platformstate.Store) error {
		p, err := c.project(ctx, tx)
		if err != nil {
			return err
		}
		target, err := c.target(ctx, tx, p)
		if err != nil {
			return err
		}
		grant, err := tx.Workspaces.GetProjectGrant(ctx, p, c.uid)
		if err != nil {
			return err
		}
		if grant == nil || grant.ID != id || !sameGrantTarget(*grant, target) {
			return errAccessChanged
		}
		team, err := tx.Workspaces.ProjectMembershipTeam(ctx, grant.TeamID, grant.ChatUserID)
		if err != nil {
			return err
		}
		if team == nil {
			return errAccessChanged
		}
		member, err = tx.Workspaces.HasProjectMember(ctx, p, c.uid)
		if err != nil {
			return err
		}
		bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if _, err = c.verifyHosts(bounded, *grant); err != nil {
			return err
		}
		if err = c.s.ChatHost.EnsureProjectMembership(bounded, grant.TeamID, grant.ChannelID, grant.ChatUserID, *team, grant.ManageChat); err != nil {
			return err
		}
		git, err := c.s.GitHost.HasProjectCollaborator(bounded, c.repo(grant.Repo), grant.GitUsername)
		if err != nil {
			return err
		}
		if !git {
			if !grant.ManageGit {
				return errors.New("independent collaborator changed")
			}
			if err = c.s.GitHost.AddGiteaCollaborator(bounded, hosts.WorkspaceGiteaOrg(c.wid), grant.Repo, grant.GitUsername, "write"); err != nil {
				return err
			}
		}
		return c.commitMember(ctx, tx, p, member)
	})
	return member, err
}

func (c membershipChange) commitMember(ctx context.Context, tx *platformstate.Store, p *platformstate.WorkspaceProject, member bool) error {
	if !member {
		if err := tx.Workspaces.PutProjectMember(ctx, map[string]any{"workspaceSlug": c.wid, "projectSlug": c.pid, "uid": c.uid, "role": "member", "joinedAt": platformstate.ServerNowMarker}); err != nil {
			return err
		}
	}
	return tx.Workspaces.SyncProjectMemberCount(ctx, p, true)
}

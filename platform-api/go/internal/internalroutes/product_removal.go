package internalroutes

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

type projectLifecycleStore interface {
	ArchiveProject(context.Context, *platformstate.WorkspaceProject, []platformstate.WorkspaceChannel, map[string]any) error
	PrepareRemoval(context.Context, *platformstate.WorkspaceProject, func(platformstate.ProjectGrant) error) error
	FinalizeRemoval(context.Context, *platformstate.WorkspaceProject, []platformstate.WorkspaceChannel) error
	RevokeProjectMember(context.Context, *platformstate.WorkspaceProject, string, func(platformstate.ProjectGrant) error) (bool, error)
}

func (a *FullPlatformStateAdapter) RefuseSetup(ctx context.Context, uid string) error {
	return a.Store.Users.RefuseSetup(ctx, uid)
}

func (a *FullPlatformStateAdapter) RefuseWhileMoving(ctx context.Context, uid string) error {
	return a.Store.Users.RefuseWhileMoving(ctx, uid)
}

func (a *FullPlatformStateAdapter) ArchiveProject(ctx context.Context, p *platformstate.WorkspaceProject, channels []platformstate.WorkspaceChannel, patch map[string]any) error {
	return a.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "project.archive"}, func(tx *platformstate.Store) error {
		if err := tx.Users.RefuseWhileMoving(ctx, p.OwnerUID); err != nil {
			return err
		}
		scope := platformstate.WorkspaceChannelScope{WorkspaceSlug: p.WorkspaceSlug, ProjectSlug: &p.ProjectSlug}
		for _, channel := range channels {
			if err := tx.Workspaces.PatchProjectChannelArchive(ctx, scope, channel, patch["archivedAt"]); err != nil {
				return err
			}
		}
		if patch["archived"] == false && p.Agent != nil {
			if err := tx.Users.AddAgents(ctx, p.OwnerUID, []string{"octogee-" + projectAgentName(p.WorkspaceSlug, p.ProjectSlug)}); err != nil {
				return err
			}
		}
		return tx.Workspaces.PatchProject(ctx, p.WorkspaceSlug, p.ProjectSlug, patch, p.Revision)
	})
}

var errGatewayRepairing = errors.New("project owner's gateway is under source repair")

func ownerBusy(ctx context.Context, s *platformstate.Store, uid string, statuses ...string) error {
	if err := s.Users.RefuseWhileMoving(ctx, uid); err != nil {
		return err
	}
	moves, err := s.Journal.ListOperationsForUID(ctx, uid, "migrate-user", statuses)
	if err != nil {
		return err
	}
	if len(moves) > 0 {
		return platformstate.ErrUserMoving
	}
	repairs, err := s.Journal.ListOperationsByKind(ctx, "restart-gateway", "pending", "running")
	if err != nil {
		return err
	}
	for _, op := range repairs {
		recovery, _ := op.Input["sourceRecovery"].(map[string]any)
		pinned, _ := recovery["assignments"].([]any)
		for _, row := range pinned {
			if a, _ := row.(map[string]any); a["uid"] == uid {
				return errGatewayRepairing
			}
		}
	}
	return nil
}

func (a *FullPlatformStateAdapter) PrepareRemoval(ctx context.Context, p *platformstate.WorkspaceProject, revoke func(platformstate.ProjectGrant) error) error {
	if err := a.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "project.claimRemoval"}, func(tx *platformstate.Store) error {
		if err := ownerBusy(ctx, tx, p.OwnerUID, "pending", "running"); err != nil {
			return err
		}
		return tx.Workspaces.PatchProject(ctx, p.WorkspaceSlug, p.ProjectSlug, map[string]any{"pendingDeletion": true}, p.Revision)
	}); err != nil {
		return err
	}
	return a.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "project.prepareRemoval"}, func(tx *platformstate.Store) error {
		current, err := tx.Workspaces.GetProject(ctx, p.WorkspaceSlug, p.ProjectSlug)
		if err != nil {
			return err
		}
		if current == nil || current.OwnerUID != p.OwnerUID || current.PendingDeletion == nil || !*current.PendingDeletion {
			return errors.New("project changed")
		}
		return tx.Workspaces.RevokeProjectGrants(ctx, p, revoke)
	})
}

func (a *FullPlatformStateAdapter) RevokeProjectMember(ctx context.Context, p *platformstate.WorkspaceProject, uid string, revoke func(platformstate.ProjectGrant) error) (bool, error) {
	var tracked bool
	err := a.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "project.membership.revoke"}, func(tx *platformstate.Store) error {
		var err error
		tracked, err = tx.Workspaces.RevokeProjectGrant(ctx, p, uid, revoke)
		return err
	})
	return tracked, err
}

func (a *FullPlatformStateAdapter) FinalizeRemoval(ctx context.Context, p *platformstate.WorkspaceProject, channels []platformstate.WorkspaceChannel) error {
	return a.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "project.delete"}, func(tx *platformstate.Store) error {
		if err := ownerBusy(ctx, tx, p.OwnerUID, "running"); err != nil {
			return err
		}
		scope := platformstate.WorkspaceChannelScope{WorkspaceSlug: p.WorkspaceSlug, ProjectSlug: &p.ProjectSlug}
		current, err := tx.Workspaces.ListChannels(ctx, scope)
		if err != nil {
			return err
		}
		if len(current) != len(channels) {
			return errors.New("project channels changed")
		}
		revisions := map[string]string{}
		for _, channel := range channels {
			revisions[channel.ChannelID] = channel.Revision
		}
		members, err := tx.Workspaces.ListProjectMembers(ctx, p.WorkspaceSlug, p.ProjectSlug, "")
		if err != nil {
			return err
		}
		for _, channel := range current {
			if revisions[channel.ChannelID] != channel.Revision {
				return errors.New("project channel changed")
			}
			if err := tx.Workspaces.DeleteChannel(ctx, scope, channel.ChannelID); err != nil {
				return err
			}
		}
		for _, member := range members {
			if err := tx.Workspaces.DeleteProjectMember(ctx, p.WorkspaceSlug, p.ProjectSlug, member.UID); err != nil {
				return err
			}
		}
		id := "octogee-" + projectAgentName(p.WorkspaceSlug, p.ProjectSlug)
		if err := tx.Users.RemoveAgents(ctx, p.OwnerUID, []string{id}); err != nil {
			return err
		}
		if err := tx.AgentStores.RetireProject(ctx, p.OwnerUID, id); err != nil {
			return err
		}
		if err := tx.Secrets.Delete(ctx, p.OwnerUID, platformstate.ProjectAgentSecretPrefix+p.ProjectSlug); err != nil {
			return err
		}
		return tx.Workspaces.DeleteProjectRevision(ctx, p)
	})
}

func (d PlatformStateAPIDeps) projectChannels(ctx context.Context, p *platformstate.WorkspaceProject, archive, retire bool) ([]platformstate.WorkspaceChannel, error) {
	scope := platformstate.WorkspaceChannelScope{WorkspaceSlug: p.WorkspaceSlug, ProjectSlug: &p.ProjectSlug}
	channels, err := d.Store.ListWorkspaceChannels(ctx, scope)
	if err != nil {
		return nil, err
	}
	var team string
	for _, c := range channels {
		if c.MattermostChannelID == nil || *c.MattermostChannelID == "" {
			continue
		}
		if d.ChatHost == nil {
			return nil, errors.New("chat unavailable")
		}
		if team == "" {
			workspace, err := d.Store.GetWorkspace(ctx, p.WorkspaceSlug)
			if err != nil {
				return nil, err
			}
			if workspace == nil || workspace.MattermostTeamID == nil || *workspace.MattermostTeamID == "" {
				return nil, errors.New("missing workspace team")
			}
			team = *workspace.MattermostTeamID
		}
		name := p.WorkspaceSlug + "-proj-" + p.ProjectSlug + "-" + c.ChannelID
		if err := d.ChatHost.SetProjectChannelArchived(ctx, *c.MattermostChannelID, team, name, archive, retire, d.millis()); err != nil {
			return nil, err
		}
	}
	return channels, nil
}

func archiveProductProject(w http.ResponseWriter, r *http.Request, d PlatformStateAPIDeps, archive bool) {
	p := repositoryProject(w, r, d)
	if p == nil {
		return
	}
	store, ok := d.Store.(projectLifecycleStore)
	if !ok || d.GitHost == nil {
		server.WriteError(w, 503, "project_repo_unavailable")
		return
	}
	ctx := r.Context()
	if err := d.Store.RefuseWhileMoving(ctx, p.OwnerUID); writeOwnerRefusal(w, err) {
		return
	} else if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return
	}
	repo := nativeProjectRepo(p)
	now := d.millis()
	patch := map[string]any{"archived": archive, "archivedAt": nil, "commercialLifecycleStatus": "active", "updatedAt": now}
	var err error
	if archive {
		patch["archivedAt"] = now
		patch["commercialLifecycleStatus"] = "archived"
		err = d.GitHost.ArchiveRepo(ctx, repo)
	} else {
		err = d.GitHost.RestoreRepo(ctx, repo)
	}
	if err != nil {
		server.WriteError(w, 502, "project_repo_failed")
		return
	}
	channels, err := d.projectChannels(ctx, p, archive, false)
	if err != nil {
		server.WriteError(w, 502, "project_channel_failed")
		return
	}
	if err := store.ArchiveProject(ctx, p, channels, patch); writeOwnerRefusal(w, err) {
		return
	} else if err != nil {
		server.WriteError(w, 409, "archive_conflict")
		return
	}
	writeProductProject(w, r, d, p.ProjectSlug, 200)
}

func (d PlatformStateAPIDeps) revokeProjectGrant(ctx context.Context, p *platformstate.WorkspaceProject, g platformstate.ProjectGrant) error {
	bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if g.ManageGit {
		ref := hosts.GitRepoRef{Owner: hosts.WorkspaceGiteaOrg(p.WorkspaceSlug), Repo: g.Repo}
		if err := d.GitHost.RevokeManagedCollaborator(bounded, ref, g.RepoID, g.GitUsername); err != nil {
			return err
		}
	}
	if g.ManageChat || g.RemoveTeam {
		if d.ChatHost == nil {
			return errors.New("chat unavailable")
		}
		return d.ChatHost.RevokeProjectMember(bounded, g.ChannelID, g.TeamID, p.WorkspaceSlug+"-proj-"+p.ProjectSlug+"-general", g.ChatUserID, g.ManageChat, g.RemoveTeam, true)
	}
	return nil
}

func logAccessRemoval(ctx context.Context, action, workspace, project string, err error) {
	fields := []any{"action", action, "workspaceSlug", workspace, "projectSlug", project, "error", servicelogger.RedactSecrets(err.Error(), false)}
	if cause := errors.Unwrap(err); cause != nil {
		fields = append(fields, "cause", servicelogger.RedactSecrets(cause.Error(), false))
	}
	slog.ErrorContext(ctx, "project access removal failed", fields...)
}

func removeProductProjectMember(w http.ResponseWriter, r *http.Request, d PlatformStateAPIDeps) {
	ctx := r.Context()
	slug, pid, uid := r.PathValue("slug"), r.PathValue("pid"), r.PathValue("uid")
	store, ok := d.Store.(projectLifecycleStore)
	if !ok {
		server.WriteError(w, 503, "project_member_delete_failed")
		return
	}
	p, err := d.Store.GetWorkspaceProject(ctx, slug, pid)
	if err != nil {
		server.WriteError(w, 503, "project_member_delete_failed")
		return
	}
	if p != nil {
		tracked, err := store.RevokeProjectMember(ctx, p, uid, func(g platformstate.ProjectGrant) error {
			if g.ManageGit && d.GitHost == nil {
				return errors.New("git unavailable")
			}
			return d.revokeProjectGrant(ctx, p, g)
		})
		if err != nil {
			logAccessRemoval(ctx, "remove", slug, pid, err)
			server.WriteError(w, 502, "project_member_revoke_failed")
			return
		}
		if tracked {
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	if err := d.Store.DeleteProjectMember(ctx, slug, pid, uid); err != nil {
		logAccessRemoval(ctx, "remove", slug, pid, err)
		server.WriteError(w, 503, "project_member_delete_failed")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeOwnerRefusal(w http.ResponseWriter, err error) bool {
	if errors.Is(err, errGatewayRepairing) {
		server.WriteError(w, 409, "gateway_repairing")
		return true
	}
	status, code := server.OwnerRefusal(w, err)
	if code == "" {
		return false
	}
	server.WriteError(w, status, code)
	return true
}

func removeProductProject(w http.ResponseWriter, r *http.Request, d PlatformStateAPIDeps) {
	p := repositoryProject(w, r, d)
	if p == nil {
		return
	}
	store, ok := d.Store.(projectLifecycleStore)
	if !ok || d.GitHost == nil {
		server.WriteError(w, 503, "project_repo_unavailable")
		return
	}
	ctx := r.Context()
	if err := store.PrepareRemoval(ctx, p, func(g platformstate.ProjectGrant) error { return d.revokeProjectGrant(ctx, p, g) }); writeOwnerRefusal(w, err) {
		return
	} else if err != nil {
		logAccessRemoval(ctx, "delete", p.WorkspaceSlug, p.ProjectSlug, err)
		server.WriteError(w, 409, "project_access_changed")
		return
	}
	current, err := d.Store.GetWorkspaceProject(ctx, p.WorkspaceSlug, p.ProjectSlug)
	if err != nil || current == nil || current.OwnerUID != p.OwnerUID || current.PendingDeletion == nil || !*current.PendingDeletion {
		server.WriteError(w, 409, "project_changed")
		return
	}
	secret, err := d.Store.GetUserSecret(ctx, p.OwnerUID, platformstate.ProjectAgentSecretPrefix+p.ProjectSlug)
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return
	}
	if secret != nil && secret.MattermostUserID != nil && *secret.MattermostUserID != "" {
		if d.ChatHost == nil || d.ChatHost.RetireProjectAgent(ctx, *secret.MattermostUserID) != nil {
			server.WriteError(w, 502, "project_agent_failed")
			return
		}
	}
	channels, err := d.projectChannels(ctx, p, true, true)
	if err != nil {
		server.WriteError(w, 502, "project_channel_failed")
		return
	}
	refs := []hosts.GitRepoRef{{Owner: hosts.WorkspaceGiteaOrg(p.WorkspaceSlug), Repo: hosts.ProjectRepoName(p.ProjectSlug)}}
	if copy, ok := p.RepoSource["workingCopy"].(map[string]any); ok {
		id := bodyString(copy, "id")
		if !checkpointID.MatchString(id) {
			server.WriteError(w, 409, "checkpoint_changed")
			return
		}
		refs = append(refs, hosts.GitRepoRef{Owner: refs[0].Owner, Repo: "github_checkpoint_" + id})
	}
	for _, ref := range refs {
		if err := d.GitHost.DeleteVerifiedRepo(ctx, ref); err != nil {
			server.WriteError(w, 502, "project_repo_failed")
			return
		}
	}
	if err := store.FinalizeRemoval(ctx, current, channels); writeOwnerRefusal(w, err) {
		return
	} else if err != nil {
		server.WriteError(w, 503, "project_delete_failed")
		return
	}
	w.WriteHeader(204)
}

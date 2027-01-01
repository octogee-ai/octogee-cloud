package projects

import (
	"context"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func (c membershipChange) revoke(ctx context.Context, g platformstate.ProjectGrant, deleting bool) error {
	bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if g.ManageGit {
		if err := c.s.GitHost.RevokeManagedCollaborator(bounded, c.repo(g.Repo), g.RepoID, g.GitUsername); err != nil {
			return err
		}
	}
	return c.s.ChatHost.RevokeProjectMember(bounded, g.ChannelID, g.TeamID, c.channelName(), g.ChatUserID, g.ManageChat, g.RemoveTeam, deleting)
}

func (c membershipChange) remove(ctx context.Context) (bool, error) {
	var absent bool
	var untrackedLogin string
	err := c.s.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "project.membership.revoke"}, func(tx *platformstate.Store) error {
		absent, untrackedLogin = false, ""
		p, err := c.project(ctx, tx)
		if err != nil {
			return err
		}
		found, err := tx.Workspaces.RevokeProjectGrant(ctx, p, c.uid, func(g platformstate.ProjectGrant) error {
			return c.revoke(ctx, g, p.PendingDeletion != nil && *p.PendingDeletion)
		})
		if err != nil {
			return err
		}
		if found {
			return tx.Workspaces.SyncProjectMemberCount(ctx, p, true)
		}
		member, err := tx.Workspaces.HasProjectMember(ctx, p, c.uid)
		if err != nil {
			return err
		}
		if !member {
			absent = true
			return tx.Workspaces.SyncProjectMemberCount(ctx, p, false)
		}
		// Older memberships have no grant journal. Remove the project channel
		// and collaborator only, since ownership of team access is unknown.
		actor, err := tx.Users.Get(ctx, c.uid)
		if err != nil {
			return err
		}
		if actor != nil {
			if memberString(actor.MattermostUserID) != "" {
				team, channel, err := c.bindings(ctx, tx, false)
				if err != nil {
					return err
				}
				if err := c.s.ChatHost.RemoveUntrackedProjectMember(ctx, channel, team, c.channelName(), *actor.MattermostUserID); err != nil {
					return err
				}
			}
			if memberString(actor.Slug) != "" && memberString(p.GiteaRepoName) != "" {
				untrackedLogin = hosts.GiteaUsername(*actor.Slug)
			}
		}
		if err := tx.Workspaces.DeleteProjectMember(ctx, c.wid, c.pid, c.uid); err != nil {
			return err
		}
		return tx.Workspaces.SyncProjectMemberCount(ctx, p, true)
	})
	if err == nil && untrackedLogin != "" {
		_ = c.s.GitHost.RemoveGiteaCollaborator(ctx, hosts.WorkspaceGiteaOrg(c.wid), hosts.ProjectRepoName(c.pid), untrackedLogin)
	}
	return absent, err
}

func (c membershipChange) legacyJoin(ctx context.Context) (bool, error) {
	p, err := c.project(ctx, c.s.Store)
	if err != nil {
		return false, err
	}
	member, err := c.s.Store.Workspaces.HasProjectMember(ctx, p, c.uid)
	if err != nil {
		return false, err
	}
	if member {
		return true, c.s.Store.Workspaces.SyncProjectMemberCount(ctx, p, false)
	}
	actor, err := c.s.Store.Users.Get(ctx, c.uid)
	if err != nil {
		return false, err
	}
	if actor == nil || memberString(actor.MattermostUserID) == "" {
		return false, errChatMissing
	}
	team, channel, err := c.bindings(ctx, c.s.Store, false)
	if err == errAccessUnavailable {
		return false, errChatMissing
	}
	if err != nil {
		return false, err
	}
	user := *actor.MattermostUserID
	active, err := c.s.ChatHost.ActiveProjectUser(ctx, user, true)
	if err != nil {
		return false, err
	}
	if !active {
		return false, errChatMissing
	}
	valid, err := c.s.ChatHost.BoundProjectChannel(ctx, channel, team, c.channelName(), false)
	if err != nil {
		return false, err
	}
	if !valid {
		return false, errAccessUnavailable
	}
	if err := c.s.ChatHost.EnsureProjectMembership(ctx, team, channel, user, true, true); err != nil {
		return false, err
	}
	err = c.s.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "project.join"}, func(tx *platformstate.Store) error {
		current, err := c.project(ctx, tx)
		if err != nil {
			return err
		}
		if memberString(current.Visibility) == "private" {
			return errProjectPrivate
		}
		member, err = tx.Workspaces.HasProjectMember(ctx, current, c.uid)
		if err != nil {
			return err
		}
		return c.commitMember(ctx, tx, current, member)
	})
	if err == errProjectPrivate || err == errAccessChanged {
		if undoErr := c.s.ChatHost.RemoveUntrackedProjectMember(ctx, channel, team, c.channelName(), user); undoErr != nil {
			return false, undoErr
		}
		return false, errProjectPrivate
	}
	if err == nil && !member && memberString(actor.Slug) != "" && memberString(p.GiteaRepoName) != "" {
		_ = c.s.GitHost.AddGiteaCollaborator(ctx, hosts.WorkspaceGiteaOrg(c.wid), hosts.ProjectRepoName(c.pid), hosts.GiteaUsername(*actor.Slug), "write")
	}
	return member, err
}

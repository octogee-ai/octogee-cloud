package platformstate

import (
	"context"
	"errors"
)

type ProjectGrant struct {
	ID                                                            string
	UID, TeamID, ChannelID, ChatUserID, Repo, RepoID, GitUsername string
	ManageGit, ManageChat, RemoveTeam                             bool
}

// RetireProject records known UUIDs and always rotates the generation.
// A second store from the same incarnation may still be in flight.
func (r *AgentStoresRepo) RetireProject(ctx context.Context, uid, agentID string) error {
	if !r.session.Transactional() {
		return errors.New("project retirement requires a transaction")
	}
	_, err := r.session.Exec(ctx, "project.removal.retireStore", RecordKey{Aggregate: "agent-store", Key: agentID}, `
 WITH removed AS (
   DELETE FROM $schema.agent_stores
   WHERE uid = $1 AND store_key = $2 AND store_kind = 'agent'
   RETURNING uid, store_id
 ), retired AS (
   INSERT INTO $schema.retired_project_stores (uid, store_id)
   SELECT uid, store_id FROM removed
   ON CONFLICT DO NOTHING
 )
 INSERT INTO $schema.project_store_births (uid, agent_id)
 VALUES ($1, $2)
 ON CONFLICT (uid,agent_id) DO UPDATE SET generation=excluded.generation`, uid, agentID)
	return err
}

// RemovedProjectAgents distinguishes an isolated gateway's legacy on-disk
// roster from a deleted project, including one with no prior store UUID.
// Callers only query agent IDs missing from the current project inventory.
func (r *AgentStoresRepo) RemovedProjectAgents(ctx context.Context, uid string, ids []string) (map[string]bool, error) {
	rows, err := SelectRecords(ctx, r.session, "project.removal.removedAgents", `
 SELECT agent_id FROM $schema.project_store_births
 WHERE uid = $1 AND agent_id = ANY($2::text[])`, uid, ids)
	if err != nil {
		return nil, err
	}
	removed := make(map[string]bool, len(rows))
	for _, row := range rows {
		removed[row["agent_id"].(string)] = true
	}
	return removed, nil
}

func (r *AgentStoresRepo) RetiredProjectStores(ctx context.Context, uid string, ids []string) (map[string]bool, error) {
	rows, err := SelectRecords(ctx, r.session, "project.removal.retiredStores", `
 SELECT store_id FROM $schema.retired_project_stores
 WHERE uid = $1 AND store_id = ANY($2::text[])`, uid, ids)
	if err != nil {
		return nil, err
	}
	retired := make(map[string]bool, len(rows))
	for _, row := range rows {
		retired[row["store_id"].(string)] = true
	}
	return retired, nil
}

func (r *WorkspacesRepo) RevokeProjectGrants(ctx context.Context, p *WorkspaceProject, revoke func(ProjectGrant) error) error {
	return r.revokeProjectGrants(ctx, p, nil, revoke)
}

func (r *WorkspacesRepo) RevokeProjectGrant(ctx context.Context, p *WorkspaceProject, uid string, revoke func(ProjectGrant) error) (bool, error) {
	found := false
	err := r.revokeProjectGrants(ctx, p, &uid, func(g ProjectGrant) error {
		found = true
		return revoke(g)
	})
	return found, err
}

func (r *WorkspacesRepo) revokeProjectGrants(ctx context.Context, p *WorkspaceProject, uid *string, revoke func(ProjectGrant) error) error {
	if !r.session.Transactional() {
		return errors.New("membership removal requires a transaction")
	}
	rows, err := SelectRecords(ctx, r.session, "project.removal.grants", `
 SELECT g.*,
 NOT EXISTS (SELECT 1 FROM $schema.project_membership_grants other WHERE other.team_id=g.team_id AND other.chat_user_id=g.chat_user_id AND other.id<>g.id) AS last_grant,
 EXISTS (SELECT 1 FROM $schema.workspaces w WHERE w.channel_host_team_id=g.team_id AND w.channel_provider='managed' AND w.channel_installation='default' AND (
   EXISTS (SELECT 1 FROM $schema.workspace_members m WHERE m.workspace_slug=w.slug AND m.uid=g.uid AND (m.canonical_state IS NULL OR m.canonical_state='active')) OR
   EXISTS (SELECT 1 FROM $schema.workspace_project_members m WHERE m.workspace_slug=w.slug AND m.uid=g.uid AND (m.workspace_slug<>g.workspace_slug OR m.project_slug<>g.project_slug))
 )) AS independent
 FROM $schema.project_membership_grants g
 WHERE g.workspace_slug=$1 AND g.project_slug=$2 AND ($3::text IS NULL OR g.uid=$3)
 ORDER BY g.team_id,g.chat_user_id FOR UPDATE OF g`, p.WorkspaceSlug, p.ProjectSlug, uid)
	if err != nil {
		return err
	}
	grants := make([]ProjectGrant, len(rows))
	for i, row := range rows {
		g := decodeProjectGrant(row)
		var managed bool
		err := r.session.QueryRow(ctx, "project.removal.team", "SELECT manage_team FROM $schema.project_membership_teams WHERE team_id=$1 AND chat_user_id=$2 FOR UPDATE", g.TeamID, g.ChatUserID).Scan(&managed)
		if err != nil {
			return err
		}
		g.RemoveTeam = managed && row["last_grant"] == true && row["independent"] != true
		grants[i] = g
	}
	for i, g := range grants {
		row := rows[i]
		if err := revoke(g); err != nil {
			return err
		}
		if err := r.DeleteProjectMember(ctx, p.WorkspaceSlug, p.ProjectSlug, g.UID); err != nil {
			return err
		}
		key := RecordKey{Aggregate: "project-membership-grant", Key: row["id"].(string)}
		if _, err := r.session.Exec(ctx, "project.removal.grant", key, "DELETE FROM $schema.project_membership_grants WHERE workspace_slug=$1 AND project_slug=$2 AND uid=$3 AND id=$4", p.WorkspaceSlug, p.ProjectSlug, g.UID, row["id"]); err != nil {
			return err
		}
		if row["last_grant"] == true {
			if _, err := r.session.Exec(ctx, "project.removal.team", key, "DELETE FROM $schema.project_membership_teams WHERE team_id=$1 AND chat_user_id=$2", g.TeamID, g.ChatUserID); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *WorkspacesRepo) PatchProjectChannelArchive(ctx context.Context, scope WorkspaceChannelScope, channel WorkspaceChannel, at any) error {
	return UpdateRecord(ctx, r.session, "workspaces.channels.archive", RecordTarget{Table: workspaceChannelsTable, Key: []any{scope.WorkspaceSlug, storedProjectSlug(scope), channel.ChannelID}}, map[string]any{"archivedAt": at}, RevisionFence(channel.Revision))
}

func (r *WorkspacesRepo) DeleteProjectRevision(ctx context.Context, p *WorkspaceProject) error {
	return DeleteRecord(ctx, r.session, "workspaces.projects.remove", RecordTarget{Table: workspaceProjectsTable, Key: []any{p.WorkspaceSlug, p.ProjectSlug}}, RevisionFence(p.Revision))
}

package platformstate

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

func decodeProjectGrant(row map[string]any) ProjectGrant {
	field := func(k string) string { s, _ := row[k].(string); return s }
	return ProjectGrant{
		ID: field("id"), UID: field("uid"), TeamID: field("team_id"), ChannelID: field("channel_id"), ChatUserID: field("chat_user_id"),
		Repo: field("repo"), RepoID: field("repo_id"), GitUsername: field("git_username"),
		ManageChat: row["manage_chat"] == true, ManageGit: row["manage_git"] == true,
	}
}

func (r *WorkspacesRepo) HasProjectMember(ctx context.Context, p *WorkspaceProject, uid string) (bool, error) {
	row, err := SelectByKey(ctx, r.session, "project.member.read", RecordTarget{Table: workspaceProjectMembersTable, Key: []any{p.WorkspaceSlug, p.ProjectSlug, uid}})
	return row != nil, err
}

func (r *WorkspacesRepo) GetProjectGrant(ctx context.Context, p *WorkspaceProject, uid string) (*ProjectGrant, error) {
	if !r.session.Transactional() {
		return nil, errors.New("grant lock requires a transaction")
	}
	rows, err := SelectRecords(ctx, r.session, "project.grant.read", "SELECT * FROM $schema.project_membership_grants WHERE workspace_slug=$1 AND project_slug=$2 AND uid=$3 FOR UPDATE", p.WorkspaceSlug, p.ProjectSlug, uid)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	g := decodeProjectGrant(rows[0])
	return &g, nil
}

func (r *WorkspacesRepo) ProjectMembershipTeam(ctx context.Context, team, user string) (*bool, error) {
	if !r.session.Transactional() {
		return nil, errors.New("membership lock requires a transaction")
	}
	rows, err := SelectRecords(ctx, r.session, "project.team.read", "SELECT manage_team FROM $schema.project_membership_teams WHERE team_id=$1 AND chat_user_id=$2 FOR UPDATE", team, user)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	managed := rows[0]["manage_team"] == true
	return &managed, nil
}

// Record responsibility for each remote grant before any host mutation.
// Other projects on this team share the first grant's team ownership.
func (r *WorkspacesRepo) CreateProjectGrant(ctx context.Context, p *WorkspaceProject, g ProjectGrant, newTeam *bool) error {
	if !r.session.Transactional() {
		return errors.New("grant creation requires a transaction")
	}
	if newTeam != nil {
		key := RecordKey{Aggregate: "project-membership-team", Key: g.TeamID + "/" + g.ChatUserID}
		if _, err := r.session.Exec(ctx, "project.team.create", key, "INSERT INTO $schema.project_membership_teams(team_id,chat_user_id,manage_team) VALUES ($1,$2,$3)", g.TeamID, g.ChatUserID, *newTeam); err != nil {
			return err
		}
	}
	key := RecordKey{Aggregate: "project-membership-grant", Key: g.ID}
	_, err := r.session.Exec(ctx, "project.grant.create", key, `INSERT INTO $schema.project_membership_grants
 (workspace_slug,project_slug,uid,id,chat_user_id,team_id,channel_id,repo,repo_id,git_username,manage_chat,manage_git)
 VALUES (@workspace,@project,@uid,@id,@chatUser,@team,@channel,@repo,@repoID,@login,@manageChat,@manageGit)`, pgx.StrictNamedArgs{
		"workspace": p.WorkspaceSlug, "project": p.ProjectSlug, "uid": g.UID, "id": g.ID,
		"chatUser": g.ChatUserID, "team": g.TeamID, "channel": g.ChannelID,
		"repo": g.Repo, "repoID": g.RepoID, "login": g.GitUsername,
		"manageChat": g.ManageChat, "manageGit": g.ManageGit,
	})
	return err
}

func (r *WorkspacesRepo) SyncProjectMemberCount(ctx context.Context, p *WorkspaceProject, changed bool) error {
	// Count inside the fenced write, including the owner exactly once even
	// for older projects without a separate owner membership row.
	key := RecordKey{Aggregate: "workspace-project", Key: p.WorkspaceSlug + "/" + p.ProjectSlug}
	tag, err := r.session.Exec(ctx, "project.members.count", key, `UPDATE $schema.workspace_projects p
 SET member_count = 1+(SELECT count(*) FROM $schema.workspace_project_members m
   WHERE m.workspace_slug=p.workspace_slug AND m.project_slug=p.project_slug AND m.uid<>p.owner_uid),
 updated_at=CASE WHEN $4 THEN $schema.now_ms() ELSE p.updated_at END
 WHERE p.workspace_slug=$1 AND p.project_slug=$2 AND p.revision::text=$3`, p.WorkspaceSlug, p.ProjectSlug, p.Revision, changed)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return &FenceMismatchError{Record: key, Fence: "revision", Expected: p.Revision}
	}
	return nil
}

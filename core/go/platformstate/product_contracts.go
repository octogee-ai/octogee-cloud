package platformstate

import "context"

type WorkspaceProjectMember struct {
	WorkspaceSlug string `json:"workspaceSlug"`
	ProjectSlug   string `json:"projectSlug"`
	UID           string `json:"uid"`
	Role          string `json:"role"`
	JoinedAt      *int64 `json:"joinedAt"`
}

func (r *WorkspacesRepo) ListProjectMembers(ctx context.Context, slug, project, uid string) ([]WorkspaceProjectMember, error) {
	rows, err := SelectRecords(ctx, r.session, "workspaces.projectMembers.list", "SELECT * FROM $schema.workspace_project_members WHERE workspace_slug=$1::text AND project_slug=$2::text AND ($3::text='' OR uid=$3::text) ORDER BY uid", slug, project, uid)
	if err != nil {
		return nil, err
	}
	out := make([]WorkspaceProjectMember, 0, len(rows))
	for _, row := range rows {
		m := WorkspaceProjectMember{WorkspaceSlug: slug, ProjectSlug: project}
		m.UID, _ = rowString(row, "uid")
		m.Role, _ = rowString(row, "role")
		if ts, ok := rowInt64(row, "joined_at"); ok {
			m.JoinedAt = &ts
		}
		out = append(out, m)
	}
	return out, nil
}

func (r *WorkspacesRepo) FindChannelByMattermostID(ctx context.Context, id string) (*WorkspaceChannel, error) {
	rows, err := SelectRecords(ctx, r.session, "workspaces.channels.findByMattermostId", "SELECT * FROM $schema.workspace_channels WHERE channel_provider=$1::text AND channel_installation=$2::text AND channel_host_channel_id=$3::text", ManagedChannelProvider, ManagedChannelInstallation, id)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	channel := decodeChannelRow(rows[0])
	return &channel, nil
}

func (r *WorkspacesRepo) ListProjectsByOwner(ctx context.Context, uid string) ([]WorkspaceProject, error) {
	rows, err := SelectRecords(ctx, r.session, "workspaces.projects.listByOwner", "SELECT * FROM $schema.workspace_projects WHERE owner_uid=$1::text ORDER BY workspace_slug,project_slug", uid)
	if err != nil {
		return nil, err
	}
	out := make([]WorkspaceProject, 0, len(rows))
	for _, row := range rows {
		out = append(out, decodeProjectRow(row))
	}
	return out, nil
}

func (r *WorkspacesRepo) GetAgentIdentity(ctx context.Context, uid string) (map[string]any, error) {
	rows, err := SelectRecords(ctx, r.session, "workspaces.agentIdentities.get", "SELECT *, "+managedExternalUserIDSQL("agent", "user_agent_identities.uid")+" AS channel_host_user_id FROM $schema.user_agent_identities WHERE uid=$1::text", uid)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	row := rows[0]
	return map[string]any{"uid": uid, "mattermostUserId": row["channel_host_user_id"], "createdAt": row["created_at"], "updatedAt": row["updated_at"]}, nil
}

func (r *WorkspacesRepo) ReserveProject(ctx context.Context, project map[string]any) error {
	return InsertRecord(ctx, r.session, "workspaces.projects.reserve", workspaceProjectsTable, project, false)
}

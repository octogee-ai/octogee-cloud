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

func (r *WorkspacesRepo) ReserveWorkspace(ctx context.Context, workspace map[string]any) error {
	return InsertRecord(ctx, r.session, "workspaces.records.reserve", workspacesTable, workspace, false)
}

// ReserveProject creates a project row. It returns ErrUserMoving while a move
// holds the owner, and ErrAccountInactive if the owner's account is not active.
func (r *WorkspacesRepo) ReserveProject(ctx context.Context, project map[string]any) error {
	owner, _ := project["ownerUid"].(string)
	return r.session.Atomically(ctx, "workspaces.projects.reserve", func(session Session) error {
		if err := refuseSetup(ctx, session, owner); err != nil {
			return err
		}
		return InsertRecord(ctx, session, "workspaces.projects.reserve", workspaceProjectsTable, project, false)
	})
}

func (r *AccessRepo) DeleteSessionsByAttachment(ctx context.Context, id string) (int, error) {
	tag, err := r.session.Exec(ctx, "access.controlSessions.deleteByAttachment", RecordKey{Aggregate: "control-session", Key: id}, "DELETE FROM $schema.control_sessions WHERE attachment_id=$1::text", id)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

func (r *AccessRepo) PutScheduleTicket(ctx context.Context, t GatewayTicket) error {
	return InsertRecord(ctx, r.session, "access.gatewayTickets.putSchedule", gatewayTicketsTable, map[string]any{"ticketId": t.TicketID, "uid": t.UID, "gatewayId": t.GatewayID, "expiresAt": t.ExpiresAt, "grant": t.Grant}, true)
}

func (r *UsersRepo) FindByAgent(ctx context.Context, agentID, gatewayID string) (*PlatformUserRecord, error) {
	rows, err := SelectRecords(ctx, r.session, "builders.records.listByAgentId", selectUsersSQL+" WHERE EXISTS (SELECT 1 FROM $schema.user_agents AS a WHERE a.uid=b.uid AND a.agent_id=$1::text) ORDER BY b.uid LIMIT 20", agentID)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		user, err := decodeUserRow(row)
		if err != nil {
			return nil, err
		}
		if gatewayID == "" || user.Gateway != nil && user.Gateway.GatewayID == gatewayID {
			return user, nil
		}
	}
	return nil, nil
}
func (r *WorkspacesRepo) PutAgentIdentity(ctx context.Context, uid, id string, now int64) error {
	const op = "workspaces.agentIdentities.put"
	key := RecordKey{Aggregate: "builder-agent-identity", Key: uid}
	return r.session.Atomically(ctx, op, func(tx Session) error {
		if _, err := tx.Exec(ctx, op, key, `INSERT INTO $schema.user_agent_identities(uid,created_at,updated_at) VALUES ($1,$2,$2) ON CONFLICT (uid) DO UPDATE SET updated_at=EXCLUDED.updated_at`, uid, now); err != nil {
			return err
		}
		if id == "" {
			return nil
		}
		return LinkChannelIdentity(ctx, tx, op, key, ChannelIdentity{Provider: ManagedChannelProvider, Installation: ManagedChannelInstallation, ExternalUserID: id, OwnerKind: "agent", OwnerID: uid}, "builder-agent-identity", "mattermostUserId")
	})
}
func (r *UsersRepo) SubscriptionSummaries(ctx context.Context, uid string) ([]map[string]any, error) {
	return SelectRecords(ctx, r.session, "users.subscriptionLinks.list", `SELECT provider, model_credential_provider AS "modelCredentialProvider", status, gateway_id AS "gatewayId", reason, updated_at AS "updatedAt" FROM $schema.user_subscription_links WHERE uid=$1::text ORDER BY provider`, uid)
}

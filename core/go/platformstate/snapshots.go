package platformstate

import "context"

func (r *WorkspacesRepo) SnapshotChannels(ctx context.Context, slug string) ([]WorkspaceChannel, error) {
	rows, err := SelectRecords(ctx, r.session, "workspaces.channels.snapshot", "SELECT * FROM $schema.workspace_channels WHERE workspace_slug = $1::text ORDER BY project_slug, channel_id", slug)
	if err != nil {
		return nil, err
	}
	channels := make([]WorkspaceChannel, 0, len(rows))
	for _, row := range rows {
		channels = append(channels, decodeChannelRow(row))
	}
	return channels, nil
}

func (r *UsersRepo) SnapshotAgentModels(ctx context.Context, uid string) (map[string]any, error) {
	rows, err := SelectRecords(ctx, r.session, "users.agentModels.snapshot", "SELECT agent_id,primary_model,fallback_models FROM $schema.user_agent_models WHERE uid = $1::text ORDER BY agent_id", uid)
	if err != nil {
		return nil, err
	}
	out := make(map[string]any, len(rows))
	for _, row := range rows {
		id, _ := rowString(row, "agent_id")
		out[id] = map[string]any{"primary": row["primary_model"], "fallbacks": row["fallback_models"]}
	}
	return out, nil
}

func (r *WorkspacesRepo) MirrorIdentity(ctx context.Context, uid, slug string) (bool, string, error) {
	rows, err := SelectRecords(ctx, r.session, "workspaces.members.mirrorIdentity",
		"SELECT EXISTS(SELECT 1 FROM $schema.workspace_members WHERE uid = $1::text AND workspace_slug = $2::text) AS member, (SELECT "+managedExternalUserIDSQL("agent", "user_agent_identities.uid")+" FROM $schema.user_agent_identities WHERE uid = $1::text) AS agent", uid, slug)
	if err != nil {
		return false, "", err
	}
	member, _ := rows[0]["member"].(bool)
	agent, _ := rows[0]["agent"].(string)
	return member, agent, nil
}

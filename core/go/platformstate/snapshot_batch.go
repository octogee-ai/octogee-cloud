package platformstate

import "context"

func (s *Store) Transactional() bool {
	return s != nil && s.Users != nil && s.Users.session != nil && s.Users.session.Transactional()
}

func (r *WorkspacesRepo) ListProjectsMany(ctx context.Context, workspaceSlugs []string) (map[string][]WorkspaceProject, error) {
	out := make(map[string][]WorkspaceProject, len(workspaceSlugs))
	if len(workspaceSlugs) == 0 {
		return out, nil
	}
	rows, err := SelectRecords(
		ctx, r.session, "workspaces.projects.listMany",
		"SELECT * FROM $schema.workspace_projects WHERE workspace_slug = ANY($1::text[]) ORDER BY workspace_slug, project_slug",
		workspaceSlugs,
	)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		p := decodeProjectRow(row)
		out[p.WorkspaceSlug] = append(out[p.WorkspaceSlug], p)
	}
	return out, nil
}

func (r *WorkspacesRepo) SnapshotChannelsMany(ctx context.Context, workspaceSlugs []string) (map[string][]WorkspaceChannel, error) {
	out := make(map[string][]WorkspaceChannel, len(workspaceSlugs))
	if len(workspaceSlugs) == 0 {
		return out, nil
	}
	rows, err := SelectRecords(
		ctx, r.session, "workspaces.channels.snapshotMany",
		"SELECT * FROM $schema.workspace_channels WHERE workspace_slug = ANY($1::text[]) ORDER BY workspace_slug, project_slug, channel_id",
		workspaceSlugs,
	)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		c := decodeChannelRow(row)
		out[c.Scope.WorkspaceSlug] = append(out[c.Scope.WorkspaceSlug], c)
	}
	return out, nil
}

func (r *SecretsRepo) ListSnapshotSecretsMany(ctx context.Context, uids []string) (map[string]*UserSecret, map[string][]UserSecret, error) {
	coaches := make(map[string]*UserSecret, len(uids))
	projectAgents := make(map[string][]UserSecret, len(uids))
	if len(uids) == 0 {
		return coaches, projectAgents, nil
	}
	rows, err := SelectRecords(
		ctx, r.session, "secrets.listSnapshotMany",
		"SELECT * FROM $schema.user_secrets WHERE uid = ANY($1::text[]) AND (secret_id = $2::text OR secret_kind = $3::text) ORDER BY uid, secret_id",
		uids, DefaultAgentMattermostSecretID, "project-agent-mattermost",
	)
	if err != nil {
		return nil, nil, err
	}
	for _, row := range rows {
		uid, _ := rowString(row, "uid")
		sec, err := r.decodeUserSecret(ctx, uid, row)
		if err != nil {
			return nil, nil, err
		}
		if sec.SecretID == DefaultAgentMattermostSecretID {
			coaches[uid] = sec
		}
		if sec.Kind == "project-agent-mattermost" {
			projectAgents[uid] = append(projectAgents[uid], *sec)
		}
	}
	return coaches, projectAgents, nil
}

func decodeModelCredentialRow(row map[string]any) ModelCredentialRecord {
	var c ModelCredentialRecord
	c.UID, _ = rowString(row, "uid")
	c.Active, _ = rowBool(row, "active")
	c.Provider, _ = rowString(row, "provider")
	c.Mode, _ = rowString(row, "mode")
	c.Status, _ = rowString(row, "status")
	c.ReasonCode, _ = rowString(row, "reason_code")
	c.SecretName, _ = rowString(row, "secret_name")
	if v, ok := rowString(row, "fingerprint"); ok {
		c.Fingerprint = &v
	}
	if v, ok := rowString(row, "key_hash"); ok {
		c.KeyHash = &v
	}
	if v, ok := rowString(row, "base_url"); ok {
		c.BaseURL = &v
	}
	if v, ok := rowString(row, "model"); ok {
		c.Model = &v
	}
	c.AddedAt, _ = rowInt64(row, "added_at")
	if v, ok := rowInt64(row, "last_used_at"); ok {
		c.LastUsedAt = &v
	}
	c.Revision = revisionOfRow(row)
	return c
}

func (r *SecretsRepo) GetManyModelCredentials(ctx context.Context, uids []string) (map[string]*ModelCredentialRecord, error) {
	out := make(map[string]*ModelCredentialRecord, len(uids))
	if len(uids) == 0 {
		return out, nil
	}
	rows, err := SelectRecords(
		ctx, r.session, "users.modelCredentials.getMany",
		"SELECT * FROM $schema.user_model_credentials WHERE uid = ANY($1::text[])",
		uids,
	)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		c := decodeModelCredentialRow(row)
		out[c.UID] = &c
	}
	return out, nil
}

func (r *UsersRepo) SnapshotAgentModelsMany(ctx context.Context, uids []string) (map[string]map[string]any, error) {
	out := make(map[string]map[string]any, len(uids))
	if len(uids) == 0 {
		return out, nil
	}
	rows, err := SelectRecords(
		ctx, r.session, "users.agentModels.snapshotMany",
		"SELECT uid, agent_id, primary_model, fallback_models FROM $schema.user_agent_models WHERE uid = ANY($1::text[]) ORDER BY uid, agent_id",
		uids,
	)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		uid, _ := rowString(row, "uid")
		id, _ := rowString(row, "agent_id")
		if out[uid] == nil {
			out[uid] = map[string]any{}
		}
		out[uid][id] = map[string]any{"primary": row["primary_model"], "fallbacks": row["fallback_models"]}
	}
	return out, nil
}

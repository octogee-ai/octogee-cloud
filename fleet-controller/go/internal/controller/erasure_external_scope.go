package controller

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

var (
	cleanupUID      = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	cleanupSlug     = regexp.MustCompile(`^[a-z0-9-]+$`)
	cleanupImportID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,160}$`)
)

type userCleanup struct {
	UID        string   `json:"uid"`
	Slug       string   `json:"slug"`
	Team       string   `json:"workspaceTeamId"`
	Owner      string   `json:"mmUserId"`
	Coach      string   `json:"mmCoachUserId"`
	Admin      string   `json:"adminChannelId"`
	Agents     []string `json:"projectAgentMmUserIds"`
	AgentPaths []string `json:"projectAgentCredentialDocPaths"`
	Repos      []string `json:"repoNames"`
	Projects   []string `json:"projectSlugs,omitempty"`
	AgentIDs   []string `json:"agentIds,omitempty"`
	Artifacts  []string `json:"chatArtifactIds"`
}

// projectBots finds the chat accounts of the workspace's project agents: those
// of the captured credentials, and those with an agent's name, which a setup
// that a closing overtook leaves. The accounts in doubt, by id, must not be
// deleted: another workspace could own the name, or no agent setup created the
// account. An error leaves the accounts found so far usable.
func (d *deploymentReconciler) projectBots(ctx context.Context, chat *hosts.MattermostChatHost, c userCleanup) (own []string, doubt map[string]string, err error) {
	doubt = map[string]string{}
	var failures []error
	var ids, created, names []string
	for _, id := range c.Agents {
		if exists, err := chat.UserExists(ctx, id); err != nil {
			failures = append(failures, err)
		} else if exists {
			ids = append(ids, id)
		}
	}
	for _, project := range c.Projects {
		if id, err := chat.BotID(ctx, hosts.ProjectAgentUsername(c.Slug, project)); err != nil {
			failures = append(failures, err)
		} else if id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	for _, id := range ids {
		name, ours, err := chat.ProjectAgent(ctx, id, c.Slug)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		doubt[id] = name
		if ours {
			created, names = append(created, id), append(names, name)
		}
	}
	names, err = d.store.OwnAgentNames(ctx, c.UID, c.Slug, names)
	for _, id := range created {
		if slices.Contains(names, doubt[id]) {
			own = append(own, id)
			delete(doubt, id)
		}
	}
	return own, doubt, errors.Join(append(failures, err)...)
}

func platformCredentialNames(uid, slug string) []string {
	names := []string{}
	if slug != "" {
		for _, id := range []string{"openai", "anthropic", "openrouter", "grok", "minimax", "openai-compatible"} {
			names = append(names, "byok-"+slug+"-"+id)
		}
	}
	for _, id := range []string{"openai", "anthropic", "google"} {
		names = append(names, "byosub-"+uid+"-"+id)
	}
	slices.Sort(names)
	return names
}

func readCleanup(job platformstate.UserDeletionJob) (userCleanup, error) {
	var c userCleanup
	raw, err := json.Marshal(job.CleanupContext)
	if err != nil {
		return c, err
	}
	if err = json.Unmarshal(raw, &c); err != nil {
		return c, err
	}
	if !cleanupUID.MatchString(c.UID) || c.UID != value(job.UID) || c.Slug != value(job.Slug) ||
		job.CleanupContext["slug"] != c.Slug || (c.Slug != "" && !cleanupSlug.MatchString(c.Slug)) ||
		c.Agents == nil || c.AgentPaths == nil || c.Repos == nil || c.Artifacts == nil {
		return c, errors.New("invalid or incomplete platform cleanup context")
	}
	for _, segment := range append(slices.Concat(c.Agents, c.Repos), c.Team, c.Owner, c.Coach, c.Admin) {
		if segment == "." || segment == ".." || strings.ContainsAny(segment, "/\\") {
			return c, errors.New("invalid cleanup resource name")
		}
	}
	for _, path := range c.AgentPaths {
		id, ok := strings.CutPrefix(path, "users/"+c.UID+"/secrets/projectAgentMattermost-")
		if !ok || id == "" || strings.Contains(id, "/") {
			return c, errors.New("invalid project agent secret scope")
		}
	}
	for _, agentID := range c.AgentIDs {
		if strings.TrimSpace(agentID) == "" || strings.ContainsAny(agentID, " \t\r\n\v\f\x00/\\") {
			return c, errOpenShellCleanupScope
		}
	}
	return c, nil
}

func (d *deploymentReconciler) cleanupSQL(sql string) string {
	return platformstate.Qualify(sql, pgx.Identifier{d.store.Schema()}.Sanitize())
}

// Capture public identifiers in one snapshot. Do not decrypt personal tokens
// merely to discover their owners and record paths.
func (d *deploymentReconciler) userCleanupContext(ctx context.Context, job platformstate.UserDeletionJob) (map[string]any, error) {
	uid, slug := value(job.UID), value(job.Slug)
	if !cleanupUID.MatchString(uid) || (slug != "" && !cleanupSlug.MatchString(slug)) {
		return nil, errors.New("invalid platform cleanup identity")
	}
	if job.CleanupContext != nil {
		c, err := readCleanup(job)
		if err != nil {
			return nil, err
		}
		if job.Status != "hibernating" {
			return job.CleanupContext, nil
		}
		var ids []string
		err = d.store.Pool().QueryRow(ctx, d.cleanupSQL(`SELECT ARRAY(SELECT artifact_id FROM $schema.chat_artifact_jobs WHERE owner_uid=$1)`), uid).Scan(&ids)
		if err != nil {
			return nil, err
		}
		all := slices.Concat(c.Artifacts, ids)
		slices.Sort(all)
		all = slices.Compact(all)
		if slices.Equal(all, c.Artifacts) {
			return job.CleanupContext, nil
		}
		fresh := make(map[string]any, len(job.CleanupContext))
		for k, v := range job.CleanupContext {
			fresh[k] = v
		}
		fresh["chatArtifactIds"] = all
		return fresh, nil
	}
	var email, shard, gateway, owner, coach, team, admin *string
	var projects, repos, agents, paths, imports, artifacts []string
	err := d.store.Pool().QueryRow(ctx, d.cleanupSQL(`
 SELECT nullif(lower(trim(a.email)),''), u.agent_store_shard_id,u.gateway_id,
   person.external_user_id, coach.external_user_id, w.channel_host_team_id, ch.channel_host_channel_id,
   ARRAY(SELECT project_slug FROM $schema.workspace_projects WHERE workspace_slug=u.slug ORDER BY project_slug),
   ARRAY(SELECT coalesce(nullif(git_repo,''),project_slug) FROM $schema.workspace_projects WHERE workspace_slug=u.slug ORDER BY project_slug),
   ARRAY(SELECT channel_host_user_id FROM $schema.user_secrets WHERE uid=u.uid AND secret_kind='project-agent-mattermost' AND channel_host_user_id<>'' ORDER BY channel_host_user_id),
   ARRAY(SELECT 'users/'||uid||'/secrets/'||secret_id FROM $schema.user_secrets WHERE uid=u.uid AND secret_kind='project-agent-mattermost' ORDER BY secret_id),
   ARRAY(SELECT import_id FROM $schema.agent_imports WHERE uid=u.uid ORDER BY import_id),
   ARRAY(SELECT artifact_id FROM $schema.chat_artifact_jobs WHERE owner_uid=u.uid ORDER BY artifact_id)
 FROM $schema.users u
 LEFT JOIN $schema.user_accounts a ON a.uid=u.uid
 LEFT JOIN $schema.channel_identities person ON person.owner_kind='user' AND person.owner_id=u.uid AND person.channel_provider='managed' AND person.channel_installation='default'
 LEFT JOIN $schema.user_agent_identities ai ON ai.uid=u.uid
 LEFT JOIN $schema.channel_identities coach ON coach.owner_kind='agent' AND coach.owner_id=ai.uid AND coach.channel_provider='managed' AND coach.channel_installation='default'
 LEFT JOIN $schema.workspaces w ON w.slug=u.slug
 LEFT JOIN $schema.workspace_channels ch ON ch.workspace_slug=w.slug AND ch.project_slug='' AND ch.channel_id='admin'
 WHERE u.uid=$1 AND coalesce(u.slug,'')=$2 AND (w.slug IS NULL OR w.owner_uid=u.uid)`), uid, slug).Scan(
		&email, &shard, &gateway, &owner, &coach, &team, &admin, &projects, &repos, &agents, &paths, &imports, &artifacts)
	if err != nil {
		return nil, err
	}
	for _, id := range imports {
		if !cleanupImportID.MatchString(id) {
			return nil, errors.New("invalid cleanup import id")
		}
	}
	if job.CurrentGatewayID != nil {
		gateway = job.CurrentGatewayID
	}
	if slug != "" {
		repos = append([]string{hosts.WorkspaceRepo, hosts.SystemConfigRepo}, repos...)
	}
	agentIDs := migration.DeriveUserOpenShellAgentIDs(slug, projects)
	result := map[string]any{
		"uid": uid, "slug": slug, "giteaOrg": slug, "email": email, "repoNames": repos, "projectSlugs": projects, "agentIds": agentIDs,
		"mmUserId": owner, "mmCoachUserId": coach, "workspaceTeamId": team, "adminChannelId": admin, "currentGatewayId": gateway,
		"projectAgentMmUserIds": agents, "projectAgentCredentialDocPaths": paths, "credentialSecretNames": platformCredentialNames(uid, slug),
		"agentImportIds": imports, "chatArtifactIds": artifacts,
	}
	if shard != nil {
		result["agentStoreShardId"] = *shard
	}
	// Match the representation returned from a persisted JSONB cleanup context.
	data, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(data, &result); err != nil {
		return nil, err
	}
	job.CleanupContext = result
	if _, err := readCleanup(job); err != nil {
		return nil, err
	}
	return result, nil
}

// Recheck reservations before irreversible host and storage operations.
func (d *deploymentReconciler) externalCleanupScope(ctx context.Context, job platformstate.UserDeletionJob) (userCleanup, error) {
	c, err := readCleanup(job)
	if err != nil {
		return c, err
	}
	var ok bool
	err = d.store.Pool().QueryRow(ctx, d.cleanupSQL(`
 SELECT NOT EXISTS(SELECT 1 FROM $schema.users WHERE slug=$2 AND uid<>$1)
 AND NOT EXISTS(SELECT 1 FROM $schema.workspaces WHERE slug=$2 AND owner_uid<>$1)
 AND NOT EXISTS(SELECT 1 FROM $schema.chat_artifact_jobs WHERE artifact_id=ANY($3::text[]) AND owner_uid<>$1)
 AND ($6::text <> 'hibernating' OR NOT EXISTS(
   SELECT 1 FROM $schema.chat_artifact_jobs WHERE owner_uid=$1 AND NOT (artifact_id=ANY($3::text[]))))
 AND EXISTS(SELECT 1 FROM $schema.user_deletion_jobs WHERE deletion_id=$4 AND uid=$1 AND coalesce(slug,'')=$2
   AND cleanup_context=$5::jsonb AND status=$6 AND revision::text=$7)`),
		c.UID, c.Slug, c.Artifacts, job.DeletionID, job.CleanupContext, job.Status, job.Revision).Scan(&ok)
	if err != nil {
		return c, err
	}
	if !ok {
		return c, errors.New("external cleanup ownership or captured context changed")
	}
	for _, agentID := range c.AgentIDs {
		if strings.TrimSpace(agentID) == "" || strings.ContainsAny(agentID, " \t\r\n\v\f\x00/\\") {
			return c, errOpenShellCleanupScope
		}
	}
	return c, nil
}

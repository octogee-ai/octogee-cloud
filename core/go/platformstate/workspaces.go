package platformstate

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
)

type WorkspaceRecord struct {
	Slug                string  `json:"slug"`
	ID                  string  `json:"id"`
	OwnerUID            string  `json:"ownerUid"`
	OwnerActive         *bool   `json:"ownerActive"`
	ChannelProvider     string  `json:"channelProvider,omitempty"`
	ChannelInstallation string  `json:"channelInstallation,omitempty"`
	MattermostTeamID    *string `json:"mattermostTeamId"`
	GitHost             string  `json:"gitHost,omitempty"`
	GiteaOrgName        *string `json:"giteaOrgName"`
	GiteaRepoName       *string `json:"giteaRepoName"`
	CreatedAt           *int64  `json:"createdAt"`
	UpdatedAt           *int64  `json:"updatedAt"`
	Revision            string  `json:"revision"`
}

type WorkspaceMember struct {
	WorkspaceSlug       string  `json:"workspaceSlug"`
	UID                 string  `json:"uid"`
	Role                string  `json:"role"`
	JoinedAt            *int64  `json:"joinedAt"`
	MattermostUserID    *string `json:"mattermostUserId"`
	MattermostChannelID *string `json:"mattermostChannelId"`
	CanonicalSource     *string `json:"canonicalSource"`
	CanonicalState      *string `json:"canonicalState"`
	Revision            string  `json:"revision"`
}

type WorkspaceProject struct {
	StoreGeneration           string         `json:"-"`
	WorkspaceSlug             string         `json:"workspaceSlug"`
	ProjectSlug               string         `json:"projectSlug"`
	Name                      *string        `json:"name,omitempty"`
	Tagline                   *string        `json:"tagline,omitempty"`
	OwnerUID                  string         `json:"ownerUid"`
	OwnerActive               *bool          `json:"ownerActive"`
	GitHost                   string         `json:"gitHost,omitempty"`
	GiteaRepoName             *string        `json:"giteaRepoName"`
	GiteaRepoID               *int64         `json:"giteaRepoId,omitempty"`
	ProvisioningState         *string        `json:"provisioningState"`
	ProvisioningError         *string        `json:"provisioningError"`
	ProvisioningCleanup       map[string]any `json:"provisioningCleanup,omitempty"`
	PendingVisibility         *string        `json:"pendingVisibility"`
	Visibility                *string        `json:"visibility"`
	CheckoutEnabled           *bool          `json:"checkoutEnabled"`
	Status                    *string        `json:"status"`
	Archived                  *bool          `json:"archived"`
	ArchivedAt                *int64         `json:"archivedAt"`
	CommercialLifecycleStatus *string        `json:"commercialLifecycleStatus"`
	RepoSource                map[string]any `json:"repoSource"`
	Agent                     map[string]any `json:"agent"`
	CanvasFile                *string        `json:"canvasFile,omitempty"`
	Recipe                    any            `json:"recipe,omitempty"`
	PreviewSettings           map[string]any `json:"previewSettings,omitempty"`
	MemberCount               *int           `json:"memberCount,omitempty"`
	PendingDeletion           *bool          `json:"pendingDeletion,omitempty"`
	UpdatedAt                 *int64         `json:"updatedAt"`
	Revision                  string         `json:"revision"`
}

// Active reports whether the managed project can be used for writes.
func (p *WorkspaceProject) Active() bool {
	return p != nil && p.OwnerActive != nil && *p.OwnerActive && p.ProvisioningState != nil && *p.ProvisioningState == "active" && (p.Archived == nil || !*p.Archived) && (p.PendingDeletion == nil || !*p.PendingDeletion) && (p.CommercialLifecycleStatus == nil || *p.CommercialLifecycleStatus == "active")
}

type WorkspaceChannelScope struct {
	WorkspaceSlug string  `json:"workspaceSlug"`
	ProjectSlug   *string `json:"projectSlug"`
}

type WorkspaceChannel struct {
	Scope               WorkspaceChannelScope `json:"scope"`
	ChannelID           string                `json:"channelId"`
	Kind                *string               `json:"kind"`
	ChannelProvider     string                `json:"channelProvider,omitempty"`
	ChannelInstallation string                `json:"channelInstallation,omitempty"`
	MattermostChannelID *string               `json:"mattermostChannelId"`
	Purpose             *string               `json:"purpose,omitempty"`
	ArchivedAt          *int64                `json:"archivedAt"`
	CreatedBy           *string               `json:"createdBy"`
	CreatedAt           *int64                `json:"createdAt"`
	Revision            string                `json:"revision"`
}

var workspacesTable = TableSpec{
	Table:      "workspaces",
	Aggregate:  "workspace",
	KeyColumns: []string{"slug"},
	Columns: []ColumnSpec{
		col("slug", ColText),
		col("id", ColText),
		col("ownerUid", ColText),
		col("ownerActive", ColBoolean, withNullAsNull()),
		col("channelProvider", ColText, withColumn("channel_provider")),
		col("channelInstallation", ColText, withColumn("channel_installation")),
		col("mattermostTeamId", ColText, withColumn("channel_host_team_id"), withNullAsNull()),
		col("gitHost", ColText, withColumn("git_host")),
		col("giteaOrgName", ColText, withColumn("git_owner"), withNullAsNull()),
		col("giteaRepoName", ColText, withColumn("git_repo"), withNullAsNull()),
		col("createdAt", ColBigint, withNullAsNull()),
		col("updatedAt", ColBigint, withNullAsNull()),
	},
	ImmutableFields: []string{"slug", "id"},
}

var workspaceMembersTable = TableSpec{
	Table:      "workspace_members",
	Aggregate:  "workspace-member",
	KeyColumns: []string{"workspace_slug", "uid"},
	Columns: []ColumnSpec{
		col("workspaceSlug", ColText),
		col("uid", ColText),
		col("role", ColText),
		col("joinedAt", ColBigint, withNullAsNull()),
		col("mattermostUserId", ColText, withColumn("channel_host_user_id"), withNullAsNull()),
		col("mattermostChannelId", ColText, withColumn("channel_host_channel_id"), withNullAsNull()),
		col("canonicalSource", ColText, withNullAsNull()),
		col("canonicalState", ColText, withNullAsNull()),
	},
}

var workspaceProjectsTable = TableSpec{
	Table:      "workspace_projects",
	Aggregate:  "workspace-project",
	KeyColumns: []string{"workspace_slug", "project_slug"},
	Columns: []ColumnSpec{
		col("workspaceSlug", ColText),
		col("projectSlug", ColText),
		col("name", ColText, withNullAsNull()),
		col("tagline", ColText, withNullAsNull()),
		col("ownerUid", ColText),
		col("ownerActive", ColBoolean, withNullAsNull()),
		col("gitHost", ColText, withColumn("git_host")),
		col("giteaRepoName", ColText, withColumn("git_repo"), withNullAsNull()),
		col("giteaRepoId", ColBigint, withColumn("git_repo_id")),
		col("provisioningState", ColText, withNullAsNull()),
		col("provisioningError", ColText, withNullAsNull()),
		col("provisioningCleanup", ColJSONB, withNullAsNull()),
		col("pendingVisibility", ColText, withNullAsNull()),
		col("visibility", ColText, withNullAsNull()),
		col("checkoutEnabled", ColBoolean, withNullAsNull()),
		col("status", ColText, withNullAsNull()),
		col("archived", ColBoolean, withNullAsNull()),
		col("archivedAt", ColBigint, withNullAsNull()),
		col("commercialLifecycleStatus", ColText, withNullAsNull()),
		col("repoSource", ColJSONB, withNullAsNull()),
		col("agent", ColJSONB, withNullAsNull()),
		col("canvasFile", ColText),
		col("recipe", ColJSONB),
		col("previewSettings", ColJSONB),
		col("memberCount", ColInteger),
		col("pendingDeletion", ColBoolean),
		col("updatedAt", ColBigint, withNullAsNull()),
	},
}

var workspaceProjectMembersTable = TableSpec{
	Table:      "workspace_project_members",
	Aggregate:  "workspace-project-member",
	KeyColumns: []string{"workspace_slug", "project_slug", "uid"},
	Columns: []ColumnSpec{
		col("workspaceSlug", ColText),
		col("projectSlug", ColText),
		col("uid", ColText),
		col("role", ColText),
		col("joinedAt", ColBigint, withNullAsNull()),
	},
}

var workspaceChannelsTable = TableSpec{
	Table:      "workspace_channels",
	Aggregate:  "workspace-channel",
	KeyColumns: []string{"workspace_slug", "project_slug", "channel_id"},
	Columns: []ColumnSpec{
		col("workspaceSlug", ColText),
		col("projectSlug", ColText),
		col("channelId", ColText),
		col("kind", ColText, withNullAsNull()),
		col("channelProvider", ColText, withColumn("channel_provider")),
		col("channelInstallation", ColText, withColumn("channel_installation")),
		col("mattermostChannelId", ColText, withColumn("channel_host_channel_id"), withNullAsNull()),
		col("purpose", ColText),
		col("archivedAt", ColBigint, withNullAsNull()),
		col("createdBy", ColText, withNullAsNull()),
		col("createdAt", ColBigint, withNullAsNull()),
	},
}

func mergePutRecord(ctx context.Context, session Session, operation string, table TableSpec, record RecordKey, input map[string]any, deepMergeFields []string) error {
	entries, err := inputFieldEntries(table, record, input)
	if err != nil {
		return err
	}
	keyCols := map[string]bool{}
	for _, k := range table.KeyColumns {
		keyCols[k] = true
	}
	deepSet := map[string]bool{}
	for _, f := range deepMergeFields {
		deepSet[f] = true
	}

	var filtered []struct {
		spec  ColumnSpec
		value any
	}
	for _, e := range entries {
		if keyCols[e.spec.Column] {
			filtered = append(filtered, e)
			continue
		}
		if e.value == nil {
			continue
		}
		if m, ok := e.value.(map[string]any); ok && len(m) == 0 {
			continue
		}
		filtered = append(filtered, e)
	}

	var now *int64
	for _, e := range filtered {
		if e.spec.Type == ColJSONB && containsServerNow(e.value) {
			n, err := ServerNowMillis(ctx, session)
			if err != nil {
				return err
			}
			now = &n
			break
		}
	}

	params := &SQLParams{}
	cols := make([]string, 0, len(filtered))
	vals := make([]string, 0, len(filtered))
	var updates []string
	for _, e := range filtered {
		isKey := keyCols[e.spec.Column]
		cols = append(cols, e.spec.Column)
		if !deepSet[e.spec.Field] {
			enc, err := encodeColumn(e.spec, e.value, params, now)
			if err != nil {
				return err
			}
			vals = append(vals, enc)
			if !isKey {
				updates = append(updates, fmt.Sprintf("%s = EXCLUDED.%s", e.spec.Column, e.spec.Column))
			}
			continue
		}
		if isClearValue(e.value) {
			vals = append(vals, "NULL")
			updates = append(updates, e.spec.Column+" = NULL")
			continue
		}
		resolved, err := resolveMergeValue(e.value, now, e.spec.Field)
		if err != nil {
			return err
		}
		b, err := json.Marshal(resolved)
		if err != nil {
			return err
		}
		patchParam := params.Add(string(b), "jsonb")
		vals = append(vals, "$schema.jsonb_merge_deep(NULL, "+patchParam+")")
		updates = append(updates, fmt.Sprintf("%s = $schema.jsonb_merge_deep(existing.%s, %s)", e.spec.Column, e.spec.Column, patchParam))
	}
	if len(updates) == 0 {
		updates = append(updates, fmt.Sprintf("%s = EXCLUDED.%s", table.KeyColumns[0], table.KeyColumns[0]))
	}
	sqlText := fmt.Sprintf(
		"INSERT INTO $schema.%s AS existing (%s) VALUES (%s) ON CONFLICT (%s) DO UPDATE SET %s",
		table.Table, strings.Join(cols, ", "), strings.Join(vals, ", "), strings.Join(table.KeyColumns, ", "), strings.Join(updates, ", "),
	)
	_, err = session.Exec(ctx, operation, record, sqlText, params.Values...)
	return err
}

func decodeWorkspaceRow(row map[string]any) WorkspaceRecord {
	var r WorkspaceRecord
	r.Slug, _ = rowString(row, "slug")
	r.ID, _ = rowString(row, "id")
	r.OwnerUID, _ = rowString(row, "owner_uid")
	if v, ok := rowBool(row, "owner_active"); ok {
		r.OwnerActive = &v
	}
	r.ChannelProvider, _ = rowString(row, "channel_provider")
	r.ChannelInstallation, _ = rowString(row, "channel_installation")
	if v, ok := rowString(row, "channel_host_team_id"); ok {
		r.MattermostTeamID = &v
	}
	r.GitHost, _ = rowString(row, "git_host")
	if v, ok := rowString(row, "git_owner"); ok {
		r.GiteaOrgName = &v
	}
	if v, ok := rowString(row, "git_repo"); ok {
		r.GiteaRepoName = &v
	}
	if v, ok := rowInt64(row, "created_at"); ok {
		r.CreatedAt = &v
	}
	if v, ok := rowInt64(row, "updated_at"); ok {
		r.UpdatedAt = &v
	}
	r.Revision = revisionOfRow(row)
	return r
}

func decodeProjectRow(row map[string]any) WorkspaceProject {
	var r WorkspaceProject
	r.StoreGeneration, _ = rowString(row, "store_generation")
	r.WorkspaceSlug, _ = rowString(row, "workspace_slug")
	r.ProjectSlug, _ = rowString(row, "project_slug")
	if v, ok := rowString(row, "name"); ok {
		r.Name = &v
	}
	if v, ok := rowString(row, "tagline"); ok {
		r.Tagline = &v
	}
	r.OwnerUID, _ = rowString(row, "owner_uid")
	if v, ok := rowBool(row, "owner_active"); ok {
		r.OwnerActive = &v
	}
	r.GitHost, _ = rowString(row, "git_host")
	if v, ok := rowString(row, "git_repo"); ok {
		r.GiteaRepoName = &v
	}
	if v, ok := rowInt64(row, "git_repo_id"); ok {
		r.GiteaRepoID = &v
	}
	if v, ok := rowString(row, "provisioning_state"); ok {
		r.ProvisioningState = &v
	}
	if v, ok := rowString(row, "provisioning_error"); ok {
		r.ProvisioningError = &v
	}
	r.ProvisioningCleanup, _ = row["provisioning_cleanup"].(map[string]any)
	if v, ok := rowString(row, "pending_visibility"); ok {
		r.PendingVisibility = &v
	}
	if v, ok := rowString(row, "visibility"); ok {
		r.Visibility = &v
	}
	if v, ok := rowBool(row, "checkout_enabled"); ok {
		r.CheckoutEnabled = &v
	}
	if v, ok := rowString(row, "status"); ok {
		r.Status = &v
	}
	if v, ok := rowBool(row, "archived"); ok {
		r.Archived = &v
	}
	if v, ok := rowInt64(row, "archived_at"); ok {
		r.ArchivedAt = &v
	}
	if v, ok := rowString(row, "commercial_lifecycle_status"); ok {
		r.CommercialLifecycleStatus = &v
	}
	r.RepoSource, _ = row["repo_source"].(map[string]any)
	r.Agent, _ = row["agent"].(map[string]any)
	if v, ok := rowString(row, "canvas_file"); ok {
		r.CanvasFile = &v
	}
	r.Recipe = row["recipe"]
	r.PreviewSettings, _ = row["preview_settings"].(map[string]any)
	if v, ok := rowInt(row, "member_count"); ok {
		r.MemberCount = &v
	}
	if v, ok := rowBool(row, "pending_deletion"); ok {
		r.PendingDeletion = &v
	}
	if v, ok := rowInt64(row, "updated_at"); ok {
		r.UpdatedAt = &v
	}
	r.Revision = revisionOfRow(row)
	return r
}

func decodeChannelRow(row map[string]any) WorkspaceChannel {
	wsSlug, _ := rowString(row, "workspace_slug")
	pSlug, _ := rowString(row, "project_slug")
	var projectSlugPtr *string
	if pSlug != "" {
		projectSlugPtr = &pSlug
	}
	var c WorkspaceChannel
	c.Scope = WorkspaceChannelScope{WorkspaceSlug: wsSlug, ProjectSlug: projectSlugPtr}
	c.ChannelID, _ = rowString(row, "channel_id")
	if v, ok := rowString(row, "kind"); ok {
		c.Kind = &v
	}
	c.ChannelProvider, _ = rowString(row, "channel_provider")
	c.ChannelInstallation, _ = rowString(row, "channel_installation")
	if v, ok := rowString(row, "channel_host_channel_id"); ok {
		c.MattermostChannelID = &v
	}
	if v, ok := rowString(row, "purpose"); ok {
		c.Purpose = &v
	}
	if v, ok := rowInt64(row, "archived_at"); ok {
		c.ArchivedAt = &v
	}
	if v, ok := rowString(row, "created_by"); ok {
		c.CreatedBy = &v
	}
	if v, ok := rowInt64(row, "created_at"); ok {
		c.CreatedAt = &v
	}
	c.Revision = revisionOfRow(row)
	return c
}

type WorkspacesRepo struct {
	session Session
}

func (r *WorkspacesRepo) Get(ctx context.Context, slug string) (*WorkspaceRecord, error) {
	row, err := SelectByKey(ctx, r.session, "workspaces.records.get", RecordTarget{Table: workspacesTable, Key: []any{slug}})
	if err != nil || row == nil {
		return nil, err
	}
	ws := decodeWorkspaceRow(row)
	return &ws, nil
}

func (r *WorkspacesRepo) ListByOwner(ctx context.Context, ownerUid string) ([]WorkspaceRecord, error) {
	rows, err := SelectRecords(ctx, r.session, "workspaces.records.listByOwner", "SELECT * FROM $schema.workspaces WHERE owner_uid = $1::text ORDER BY slug", ownerUid)
	if err != nil {
		return nil, err
	}
	out := make([]WorkspaceRecord, 0, len(rows))
	for _, row := range rows {
		out = append(out, decodeWorkspaceRow(row))
	}
	return out, nil
}

func (r *WorkspacesRepo) FindByChannelTeamID(ctx context.Context, provider, installation, teamID string) (*WorkspaceRecord, error) {
	rows, err := SelectRecords(
		ctx, r.session, "workspaces.records.findByChannelTeamId",
		"SELECT * FROM $schema.workspaces WHERE channel_provider = $1::text AND channel_installation = $2::text AND channel_host_team_id = $3::text ORDER BY slug LIMIT 2",
		provider, installation, teamID,
	)
	if err != nil {
		return nil, err
	}
	if len(rows) > 1 {
		keys := make([]string, len(rows))
		for i, row := range rows {
			keys[i], _ = rowString(row, "slug")
		}
		return nil, &DuplicateRecordError{Aggregate: "workspace", Lookup: "mattermostTeamId", Value: teamID, KeysFound: keys}
	}
	if len(rows) == 0 {
		return nil, nil
	}
	ws := decodeWorkspaceRow(rows[0])
	return &ws, nil
}

func (r *WorkspacesRepo) FindByMattermostTeamID(ctx context.Context, teamID string) (*WorkspaceRecord, error) {
	return r.FindByChannelTeamID(ctx, ManagedChannelProvider, ManagedChannelInstallation, teamID)
}

func (r *WorkspacesRepo) Put(ctx context.Context, record map[string]any) error {
	slug, _ := record["slug"].(string)
	return mergePutRecord(ctx, r.session, "workspaces.records.put", workspacesTable, RecordKey{Aggregate: "workspace", Key: slug}, record, nil)
}

func (r *WorkspacesRepo) Patch(ctx context.Context, slug string, patch map[string]any, revision string) error {
	return UpdateRecord(ctx, r.session, "workspaces.records.patch", RecordTarget{Table: workspacesTable, Key: []any{slug}}, patch, RevisionFence(revision))
}

func (r *WorkspacesRepo) Delete(ctx context.Context, slug string) error {
	return DeleteRecord(ctx, r.session, "workspaces.records.delete", RecordTarget{Table: workspacesTable, Key: []any{slug}}, nil)
}

func (r *WorkspacesRepo) GetProject(ctx context.Context, workspaceSlug, projectSlug string) (*WorkspaceProject, error) {
	row, err := SelectByKey(ctx, r.session, "workspaces.projects.get", RecordTarget{Table: workspaceProjectsTable, Key: []any{workspaceSlug, projectSlug}})
	if err != nil || row == nil {
		return nil, err
	}
	p := decodeProjectRow(row)
	return &p, nil
}

// A reused project needs proof on its first report. Read the challenge
// alongside the project so it cannot be attached to an older snapshot.
const snapshotProjects = `SELECT p.*, b.generation AS store_generation FROM $schema.workspace_projects p
 LEFT JOIN $schema.project_store_births b ON b.uid=p.owner_uid
 AND b.agent_id='octogee-'||p.workspace_slug||'-proj-'||p.project_slug||'-coach'
 WHERE p.workspace_slug `

func (r *WorkspacesRepo) ListProjects(ctx context.Context, workspaceSlug string) ([]WorkspaceProject, error) {
	rows, err := SelectRecords(ctx, r.session, "workspaces.projects.list", snapshotProjects+"= $1::text ORDER BY workspace_slug, project_slug", workspaceSlug)
	if err != nil {
		return nil, err
	}
	out := make([]WorkspaceProject, 0, len(rows))
	for _, row := range rows {
		out = append(out, decodeProjectRow(row))
	}
	return out, nil
}

func (r *WorkspacesRepo) PutProject(ctx context.Context, project map[string]any) error {
	wsSlug, _ := project["workspaceSlug"].(string)
	pSlug, _ := project["projectSlug"].(string)
	return mergePutRecord(ctx, r.session, "workspaces.projects.put", workspaceProjectsTable, RecordKey{Aggregate: "workspace-project", Key: wsSlug + "/" + pSlug}, project, []string{"repoSource", "agent"})
}

func (r *WorkspacesRepo) PatchProject(ctx context.Context, workspaceSlug, projectSlug string, patch map[string]any, revision string) error {
	return UpdateRecord(ctx, r.session, "workspaces.projects.patch", RecordTarget{Table: workspaceProjectsTable, Key: []any{workspaceSlug, projectSlug}}, patch, RevisionFence(revision))
}

func (r *WorkspacesRepo) DeleteProject(ctx context.Context, workspaceSlug, projectSlug string) error {
	return DeleteRecord(ctx, r.session, "workspaces.projects.delete", RecordTarget{Table: workspaceProjectsTable, Key: []any{workspaceSlug, projectSlug}}, nil)
}

func storedProjectSlug(scope WorkspaceChannelScope) string {
	if scope.ProjectSlug == nil {
		return ""
	}
	return *scope.ProjectSlug
}

func channelKey(scope WorkspaceChannelScope, channelID string) RecordKey {
	if scope.ProjectSlug == nil {
		return RecordKey{Aggregate: "workspace-channel", Key: scope.WorkspaceSlug + "/" + channelID}
	}
	return RecordKey{Aggregate: "workspace-channel", Key: scope.WorkspaceSlug + "/" + *scope.ProjectSlug + "/" + channelID}
}

func (r *WorkspacesRepo) GetChannel(ctx context.Context, scope WorkspaceChannelScope, channelID string) (*WorkspaceChannel, error) {
	row, err := SelectByKey(ctx, r.session, "workspaces.channels.get", RecordTarget{Table: workspaceChannelsTable, Key: []any{scope.WorkspaceSlug, storedProjectSlug(scope), channelID}})
	if err != nil || row == nil {
		return nil, err
	}
	c := decodeChannelRow(row)
	return &c, nil
}

func (r *WorkspacesRepo) ListChannels(ctx context.Context, scope WorkspaceChannelScope) ([]WorkspaceChannel, error) {
	rows, err := SelectRecords(ctx, r.session, "workspaces.channels.list", "SELECT * FROM $schema.workspace_channels WHERE workspace_slug = $1::text AND project_slug = $2::text ORDER BY channel_id", scope.WorkspaceSlug, storedProjectSlug(scope))
	if err != nil {
		return nil, err
	}
	out := make([]WorkspaceChannel, 0, len(rows))
	for _, row := range rows {
		out = append(out, decodeChannelRow(row))
	}
	return out, nil
}

func (r *WorkspacesRepo) PutChannel(ctx context.Context, scope WorkspaceChannelScope, fields map[string]any) error {
	chID, _ := fields["channelId"].(string)
	input := make(map[string]any, len(fields)+2)
	maps.Copy(input, fields)
	input["workspaceSlug"] = scope.WorkspaceSlug
	input["projectSlug"] = storedProjectSlug(scope)
	return mergePutRecord(ctx, r.session, "workspaces.channels.put", workspaceChannelsTable, channelKey(scope, chID), input, nil)
}

func (r *WorkspacesRepo) PatchChannel(ctx context.Context, scope WorkspaceChannelScope, channelID string, patch map[string]any, revision string) error {
	return UpdateRecord(ctx, r.session, "workspaces.channels.patch", RecordTarget{Table: workspaceChannelsTable, Key: []any{scope.WorkspaceSlug, storedProjectSlug(scope), channelID}}, patch, RevisionFence(revision))
}

func (r *WorkspacesRepo) DeleteChannel(ctx context.Context, scope WorkspaceChannelScope, channelID string) error {
	return DeleteRecord(ctx, r.session, "workspaces.channels.delete", RecordTarget{Table: workspaceChannelsTable, Key: []any{scope.WorkspaceSlug, storedProjectSlug(scope), channelID}}, nil)
}

func (r *WorkspacesRepo) PutMember(ctx context.Context, member map[string]any) error {
	wsSlug, _ := member["workspaceSlug"].(string)
	uid, _ := member["uid"].(string)
	return mergePutRecord(ctx, r.session, "workspaces.members.put", workspaceMembersTable, RecordKey{Aggregate: "workspace-member", Key: wsSlug + "/" + uid}, member, nil)
}

func (r *WorkspacesRepo) ListMembers(ctx context.Context, workspaceSlug string) ([]WorkspaceMember, error) {
	rows, err := SelectRecords(ctx, r.session, "workspaces.members.list", "SELECT * FROM $schema.workspace_members WHERE workspace_slug = $1::text ORDER BY workspace_slug, uid", workspaceSlug)
	return decodeMembers(rows, err)
}

func (r *WorkspacesRepo) MembersForUID(ctx context.Context, uid string) ([]WorkspaceMember, error) {
	return decodeMembers(SelectRecords(ctx, r.session, "workspaces.members.forUID", "SELECT * FROM $schema.workspace_members WHERE uid =$1::text ORDER BY workspace_slug", uid))
}

func (r *WorkspacesRepo) GetMember(ctx context.Context, slug, uid string) (*WorkspaceMember, error) {
	rows, err := decodeMembers(SelectRecords(ctx, r.session, "workspaces.members.get", "SELECT * FROM $schema.workspace_members WHERE workspace_slug=$1::text AND uid=$2::text", slug, uid))
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return &rows[0], nil
}

func (r *WorkspacesRepo) ProjectMembershipWorkspaces(ctx context.Context, uid string) ([]string, error) {
	rows, err := SelectRecords(ctx, r.session, "workspaces.projectMembers.workspaces", "SELECT DISTINCT workspace_slug FROM $schema.workspace_project_members WHERE uid=$1::text ORDER BY workspace_slug", uid)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		slug, _ := rowString(row, "workspace_slug")
		out = append(out, slug)
	}
	return out, nil
}

func decodeMembers(rows []map[string]any, err error) ([]WorkspaceMember, error) {
	if err != nil {
		return nil, err
	}
	out := make([]WorkspaceMember, 0, len(rows))
	for _, row := range rows {
		var m WorkspaceMember
		m.WorkspaceSlug, _ = rowString(row, "workspace_slug")
		m.UID, _ = rowString(row, "uid")
		m.Role, _ = rowString(row, "role")
		if v, ok := rowInt64(row, "joined_at"); ok {
			m.JoinedAt = &v
		}
		if v, ok := rowString(row, "channel_host_user_id"); ok {
			m.MattermostUserID = &v
		}
		if v, ok := rowString(row, "channel_host_channel_id"); ok {
			m.MattermostChannelID = &v
		}
		if v, ok := rowString(row, "canonical_source"); ok {
			m.CanonicalSource = &v
		}
		if v, ok := rowString(row, "canonical_state"); ok {
			m.CanonicalState = &v
		}
		m.Revision = revisionOfRow(row)
		out = append(out, m)
	}
	return out, nil
}

func (r *WorkspacesRepo) DeleteMember(ctx context.Context, workspaceSlug, uid string) error {
	return DeleteRecord(ctx, r.session, "workspaces.members.delete", RecordTarget{Table: workspaceMembersTable, Key: []any{workspaceSlug, uid}}, nil)
}

func (r *WorkspacesRepo) PutProjectMember(ctx context.Context, member map[string]any) error {
	wsSlug, _ := member["workspaceSlug"].(string)
	pSlug, _ := member["projectSlug"].(string)
	uid, _ := member["uid"].(string)
	return mergePutRecord(ctx, r.session, "workspaces.projectMembers.put", workspaceProjectMembersTable, RecordKey{Aggregate: "workspace-project-member", Key: wsSlug + "/" + pSlug + "/" + uid}, member, nil)
}

func (r *WorkspacesRepo) DeleteProjectMember(ctx context.Context, workspaceSlug, projectSlug, uid string) error {
	return DeleteRecord(ctx, r.session, "workspaces.projectMembers.delete", RecordTarget{Table: workspaceProjectMembersTable, Key: []any{workspaceSlug, projectSlug, uid}}, nil)
}

// LockRepositorySelection keeps a workspace's repository coordinates stable
// while an operator transfers repositories. Call before reading the plan.
func (r *WorkspacesRepo) LockRepositorySelection(ctx context.Context, slug string) error {
	if !r.session.Transactional() {
		return fmt.Errorf("repository selection requires a transaction")
	}
	for _, q := range []string{
		"SELECT w.slug FROM $schema.workspaces w JOIN $schema.users u ON u.uid=w.owner_uid WHERE w.slug=$1 FOR UPDATE OF w,u",
		"SELECT project_slug FROM $schema.workspace_projects WHERE workspace_slug=$1 ORDER BY project_slug FOR UPDATE",
	} {
		if _, err := r.session.ExecRaw(ctx, q, slug); err != nil {
			return err
		}
	}
	return nil
}

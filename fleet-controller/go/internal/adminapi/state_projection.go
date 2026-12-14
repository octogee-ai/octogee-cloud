package adminapi

import (
	"context"
	"fmt"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

// Project only the fields consumed by the one-way product projector. The snapshot
// and incremental keys must be derived from the same public record shape.
func projectionRows(ctx context.Context, store *platformstate.Store, aggregate string) ([]map[string]any, error) {
	var query string
	var args []any
	switch aggregate {
	case "workspaces":
		query = `SELECT slug, id, owner_uid AS "ownerUid", owner_active AS "ownerActive",
channel_host_team_id AS "mattermostTeamId", git_owner AS "giteaOrgName", git_repo AS "giteaRepoName",
created_at AS "createdAt", updated_at AS "updatedAt" FROM $schema.workspaces`
	case "workspaceMembers":
		query = `SELECT workspace_slug AS "workspaceSlug", uid, role, joined_at AS "joinedAt",
channel_host_user_id AS "mattermostUserId", channel_host_channel_id AS "mattermostChannelId",
canonical_source AS "canonicalSource", canonical_state AS "canonicalState" FROM $schema.workspace_members`
	case "workspaceProjects":
		query = `SELECT workspace_slug AS "workspaceSlug", project_slug AS "projectSlug",
owner_uid AS "ownerUid", owner_active AS "ownerActive", git_repo AS "giteaRepoName",
provisioning_state AS "provisioningState", provisioning_error AS "provisioningError",
pending_visibility AS "pendingVisibility", visibility, checkout_enabled AS "checkoutEnabled",
status, archived, archived_at AS "archivedAt", commercial_lifecycle_status AS "commercialLifecycleStatus",
repo_source AS "repoSource", agent, updated_at AS "updatedAt" FROM $schema.workspace_projects`
	case "workspaceProjectMembers":
		query = `SELECT workspace_slug AS "workspaceSlug", project_slug AS "projectSlug", uid, role,
joined_at AS "joinedAt" FROM $schema.workspace_project_members`
	case "workspaceChannels":
		query = `SELECT jsonb_build_object('workspaceSlug',workspace_slug,'projectSlug',nullif(project_slug,'')) AS scope,
channel_id AS "channelId", kind, channel_host_channel_id AS "mattermostChannelId", archived_at AS "archivedAt",
created_by AS "createdBy", created_at AS "createdAt" FROM $schema.workspace_channels`
	case "agentIdentities":
		query = `SELECT a.uid, i.external_user_id AS "mattermostUserId" FROM $schema.user_agent_identities a
LEFT JOIN $schema.channel_identities i ON i.owner_kind='agent' AND i.owner_id=a.uid
AND i.channel_provider=$1 AND i.channel_installation=$2`
		args = []any{platformstate.ManagedChannelProvider, platformstate.ManagedChannelInstallation}
	default:
		return nil, fmt.Errorf("unknown projection aggregate %q", aggregate)
	}
	session := platformstate.NewDirectSession(store.Pool(), store.Schema(), platformstate.DefaultRetryPolicy())
	return platformstate.SelectRecords(ctx, session, "state-changes."+aggregate, query, args...)
}

// Builder watches share the raw SQL source with the fleet event hub. Only the
// state-changes endpoint consumes the product-facing shape.
func stateFeedRecord(aggregate string, row map[string]any) map[string]any {
	if _, raw := row["provisioning_status"]; aggregate != "builders" || !raw {
		return row
	}
	var lifecycle, gateway any
	if row["lifecycle_status"] != nil {
		lifecycle = map[string]any{"status": row["lifecycle_status"], "deletionId": row["lifecycle_deletion_id"], "suspendedAt": row["lifecycle_suspended_at"], "eraseAfter": row["lifecycle_erase_after"]}
	}
	if row["gateway_id"] != nil {
		gateway = map[string]any{"gatewayId": row["gateway_id"], "gatewayProfile": row["gateway_profile"], "controlUiEnabled": row["control_ui_enabled"]}
	}
	return map[string]any{
		"uid": row["uid"], "slug": row["slug"], "role": row["role"], "workspaceId": row["workspace_id"], "mattermostUserId": row["channel_host_user_id"],
		"accountLifecycle": lifecycle, "gateway": gateway, "activationLease": row["activation_lease"],
		"fences":       map[string]any{"migration": row["migration_marker"]},
		"provisioning": map[string]any{"status": row["provisioning_status"], "startedAt": row["provisioning_started_at"]},
		"openclaw": map[string]any{
			"status": row["openclaw_status"], "customerDir": row["user_dir"], "version": row["openclaw_version"],
			"agentId": row["agent_id"], "provisionedAt": row["provisioned_at"], "toolchain": row["toolchain"],
		},
	}
}

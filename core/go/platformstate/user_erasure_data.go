package platformstate

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

const ownedErasureSlugSQL = `@slug <> '' AND NOT EXISTS (SELECT 1 FROM $schema.workspaces w WHERE w.slug = @slug AND w.owner_uid <> @uid) AND NOT EXISTS (SELECT 1 FROM $schema.users u WHERE u.slug = @slug AND u.uid <> @uid)`

// Use the same predicates for deletion and verification. All SQL identifiers
// are constants. User values, including literal rate-window prefixes, stay bound.
var platformErasureRecords = []struct{ table, where string }{
	{"schedule_transfers", "uid = @uid"},
	{"migration_transfer_tasks", `(migration_id IN (SELECT 'mig-' || id FROM $schema.operations
 WHERE (input_uid = @uid OR input_uid_raw = @uid OR created_by = @uid)
 AND id <> @erase AND id <> @suspend)
 OR (` + ownedErasureSlugSQL + ` AND slug = @slug))
 AND status <> 'running'`},
	{"operations", `(input_uid = @uid OR input_uid_raw = @uid OR created_by = @uid)
 AND id <> @erase AND id <> @suspend`},
	{"gateway_recovery_receipts", "input_uid = @uid OR input_uid_raw = @uid"},
	{"gateway_assignments", "uid = @uid"},
	{"project_membership_teams", `(EXISTS (
 SELECT 1 FROM $schema.project_membership_grants g
 WHERE g.team_id = $schema.project_membership_teams.team_id
   AND g.chat_user_id = $schema.project_membership_teams.chat_user_id
   AND ((` + ownedErasureSlugSQL + ` AND g.workspace_slug = @slug) OR g.uid = @uid)
) AND NOT EXISTS (
 SELECT 1 FROM $schema.project_membership_grants keep
 WHERE keep.team_id = $schema.project_membership_teams.team_id
   AND keep.chat_user_id = $schema.project_membership_teams.chat_user_id
   AND NOT ((` + ownedErasureSlugSQL + ` AND keep.workspace_slug = @slug) OR keep.uid = @uid)
))
 OR team_id IN (
   SELECT channel_host_team_id FROM $schema.workspaces
   WHERE slug = @slug AND owner_uid = @uid AND channel_host_team_id IS NOT NULL
 )
 OR chat_user_id IN (
   SELECT external_user_id FROM $schema.channel_identities WHERE owner_kind = 'user' AND owner_id = @uid
   UNION
   SELECT channel_host_user_id FROM $schema.user_secrets WHERE uid = @uid AND channel_host_user_id IS NOT NULL
 )`},
	{"project_membership_grants", "(" + ownedErasureSlugSQL + " AND workspace_slug = @slug) OR uid = @uid"},
	{"workspace_project_members", "(" + ownedErasureSlugSQL + " AND workspace_slug = @slug) OR uid = @uid"},
	{"workspace_members", "(" + ownedErasureSlugSQL + " AND workspace_slug = @slug) OR uid = @uid"},
	{"project_agent_handoffs", ownedErasureSlugSQL + " AND workspace_slug = @slug"},
	{"project_agent_delivery_intents", ownedErasureSlugSQL + " AND workspace_slug = @slug"},
	{"workspace_storage_accounting_entries", ownedErasureSlugSQL + " AND workspace_slug = @slug"},
	{"workspace_storage_accounting", ownedErasureSlugSQL + " AND workspace_slug = @slug"},
	{"model_broker_gateway_tokens", "owner_uid = @uid"},
	{"model_broker_tokens", "owner_uid = @uid"},
	{"model_broker_balance_adjustments", "owner_uid = @uid"},
	{"model_broker_balances", "owner_uid = @uid"},
	{"model_broker_spend_leases", `lease_key = 'balance:model_broker_balances/' || @uid
 OR lease_key = 'spend:' || @uid
 OR lease_key IN (SELECT 'funded:' || ledger_key FROM $schema.model_broker_funded_budgets WHERE owner_uid = @uid)`},
	// Serialize with allowance resets before deleting receipts and funded rows.
	{"model_broker_owner_grants", "owner_uid = @uid"},
	{"model_broker_allowance_resets", "owner_uid = @uid"},
	{"model_broker_funded_budgets", "owner_uid = @uid"},
	{"model_broker_metering_holds", "owner_id = @uid"},
	{"gateway_tickets", "uid = @uid"},
	{"gateway_ticket_mint_log", "uid = @uid"},
	{"control_tickets", "uid = @uid"},
	{"control_sessions", "uid = @uid"},
	{"gateway_access_audit", "uid = @uid OR detail ->> 'ownerUid' = @uid OR detail ->> 'actorUid' = @uid"},
	{"model_broker_usage_events", "owner_key = @uid OR event ->> 'ownerUid' = @uid"},
	{"model_broker_spend_periods", "owner_key = @uid"},
	{"model_broker_rate_windows", "owner_key = @uid OR starts_with(owner_key, @uid::text || ':')"},
	{"chat_artifact_jobs", "owner_uid = @uid OR workspace_owner_uid = @uid OR (" + ownedErasureSlugSQL + " AND workspace_slug = @slug AND coalesce(workspace_owner_uid, @uid) = @uid)"},
	{"user_agent_identities", "uid = @uid"},
	{"workspaces", "slug = @slug AND owner_uid = @uid"},
	{"user_secrets", "uid = @uid"},
	{"users", "uid = @uid"},
}

func platformErasureArgs(job UserDeletionJob) (pgx.NamedArgs, error) {
	if job.Status != "hibernating" || job.DeletionID == "" || job.Revision == "" ||
		job.UID == nil || *job.UID == "" || job.ErasureOperationID == nil || *job.ErasureOperationID == "" {
		return nil, errors.New("platform erasure requires a hibernating deletion job with a revision and operation")
	}
	var slug, suspend string
	if job.Slug != nil {
		slug = *job.Slug
	}
	if job.SuspensionOperationID != nil {
		suspend = *job.SuspensionOperationID
	}
	if job.CleanupContext["uid"] != *job.UID || job.CleanupContext["slug"] != slug || suspend == *job.ErasureOperationID {
		return nil, errors.New("platform erasure scope does not match deletion job")
	}
	return pgx.NamedArgs{
		"id": job.DeletionID, "revision": job.Revision,
		"uid": *job.UID, "slug": slug,
		"erase": *job.ErasureOperationID, "suspend": suspend,
	}, nil
}

// EraseUserPlatformData removes the suspended account's platform records.
// A retry may find the user and workspace already gone. Only the controller
// may retire owned gateways and finalize the two protected journal operations.
func (s *Store) EraseUserPlatformData(ctx context.Context, job UserDeletionJob) error {
	args, err := platformErasureArgs(job)
	if err != nil {
		return err
	}
	erase := func(tx Session) error {
		// Fence the entire transaction against a changed job or reassigned slug.
		rows, err := tx.QueryRaw(ctx, `
			SELECT deletion_id FROM $schema.user_deletion_jobs
			WHERE deletion_id = @id AND revision::text = @revision AND status = 'hibernating'
			AND erase_after <= $schema.now_ms() AND uid = @uid AND coalesce(slug,'') = @slug
			AND cleanup_context ->> 'uid' = @uid AND cleanup_context ->> 'slug' = @slug
			AND erasure_operation_id = @erase AND coalesce(suspension_operation_id,'') = @suspend
			AND NOT EXISTS (SELECT 1 FROM $schema.users WHERE uid = @uid AND
			  (coalesce(slug,'') <> @slug OR lifecycle_deletion_id IS DISTINCT FROM @id
			       OR coalesce(lifecycle_status,'') NOT IN ('deletion_scheduled','erasing')))
			AND (@slug = '' OR NOT EXISTS (SELECT 1 FROM $schema.users WHERE slug = @slug AND uid <> @uid))
			AND NOT EXISTS (SELECT 1 FROM $schema.workspaces WHERE slug = @slug AND owner_uid <> @uid)
			FOR UPDATE`, args)
		if err != nil {
			return err
		}
		_, err = pgx.CollectExactlyOneRow(rows, pgx.RowTo[string])
		if errors.Is(err, pgx.ErrNoRows) {
			return errors.New("platform erasure blocked by changed scope, revision or retention deadline")
		}
		if err != nil {
			return err
		}

		// Set-based deletes avoid loading access tokens, encrypted secrets, or
		// hundreds of journal IDs into the controller. Verify before committing.
		checks := []string{"SELECT 'gateways' WHERE EXISTS (SELECT 1 FROM $schema.gateways WHERE owner_uid = @uid)"}
		for _, record := range platformErasureRecords {
			target := "$schema." + record.table + " WHERE " + record.where
			if _, err := tx.ExecRaw(ctx, "DELETE FROM "+target, args); err != nil {
				return fmt.Errorf("erase %s: %w", record.table, err)
			}
			checks = append(checks, "SELECT '"+record.table+"' WHERE EXISTS (SELECT 1 FROM "+target+")")
		}
		rows, err = tx.QueryRaw(ctx, strings.Join(checks, " UNION ALL "), args)
		if err != nil {
			return err
		}
		remaining, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		if len(remaining) > 0 {
			return fmt.Errorf("platform erasure incomplete in %s", strings.Join(remaining, ", "))
		}
		return nil
	}
	if tx := s.Users.session; tx.Transactional() {
		return erase(tx)
	}
	return WithTransaction(ctx, s.pool, s.schemaIdent, s.retry, TransactionOptions{Label: "customer-erasure.platform-references"}, erase)
}

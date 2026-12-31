package platformstate

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type parsedFK struct {
	constraint string
	target     string
	onDelete   string
}

type parsedSchema struct {
	columns map[string][]string
	fks     map[string][]parsedFK
}

func parseMigratedTables() parsedSchema {
	createRe := regexp.MustCompile(`(?is)CREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?([a-z0-9_]+)\s*\((.*?)\);`)
	inlineRefRe := regexp.MustCompile(`(?i)REFERENCES\s+([a-z0-9_]+)\s*\([^)]*\)(?:\s+ON\s+DELETE\s+(CASCADE|RESTRICT|SET\s+NULL|NO\s+ACTION))?`)
	tableFKRe := regexp.MustCompile(`(?i)(?:CONSTRAINT\s+([a-z0-9_]+)\s+)?FOREIGN\s+KEY\s*\(([^)]+)\)\s*REFERENCES\s+([a-z0-9_]+)\s*\([^)]*\)(?:\s+ON\s+DELETE\s+(CASCADE|RESTRICT|SET\s+NULL|NO\s+ACTION))?`)
	alterRe := regexp.MustCompile(`(?is)ALTER\s+TABLE\s+(?:ONLY\s+)?([a-z0-9_]+)\s+(.*?);`)
	dropConRe := regexp.MustCompile(`(?i)DROP\s+CONSTRAINT\s+(?:IF\s+EXISTS\s+)?([a-z0-9_]+)`)
	addColRe := regexp.MustCompile(`(?i)ADD\s+COLUMN\s+(?:IF\s+NOT\s+EXISTS\s+)?([a-z0-9_]+)\b`)
	colIdentRe := regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

	out := parsedSchema{
		columns: map[string][]string{},
		fks:     map[string][]parsedFK{},
	}

	splitTopLevel := func(body string) []string {
		var parts []string
		depth := 0
		inQuote := false
		start := 0
		for i := 0; i < len(body); i++ {
			switch body[i] {
			case '\'':
				inQuote = !inQuote
			case '(':
				if !inQuote {
					depth++
				}
			case ')':
				if !inQuote && depth > 0 {
					depth--
				}
			case ',':
				if !inQuote && depth == 0 {
					parts = append(parts, strings.TrimSpace(body[start:i]))
					start = i + 1
				}
			}
		}
		if tail := strings.TrimSpace(body[start:]); tail != "" {
			parts = append(parts, tail)
		}
		return parts
	}

	for _, mig := range Migrations {
		for _, m := range createRe.FindAllStringSubmatch(mig.SQL, -1) {
			table := m[1]
			if _, ok := out.columns[table]; !ok {
				out.columns[table] = nil
			}
			for _, item := range splitTopLevel(m[2]) {
				upper := strings.ToUpper(item)
				if strings.HasPrefix(upper, "PRIMARY KEY") || strings.HasPrefix(upper, "UNIQUE") || strings.HasPrefix(upper, "CHECK") {
					continue
				}
				if strings.HasPrefix(upper, "FOREIGN KEY") || strings.HasPrefix(upper, "CONSTRAINT") {
					if fkMatch := tableFKRe.FindStringSubmatch(item); fkMatch != nil {
						conName := fkMatch[1]
						if conName == "" {
							cols := strings.ReplaceAll(strings.ReplaceAll(fkMatch[2], " ", ""), ",", "_")
							conName = table + "_" + cols + "_fkey"
						}
						action := strings.ToUpper(strings.TrimSpace(fkMatch[4]))
						if action == "" {
							action = "NO ACTION"
						}
						out.fks[table] = append(out.fks[table], parsedFK{constraint: conName, target: fkMatch[3], onDelete: action})
					}
					continue
				}
				fields := strings.Fields(item)
				if len(fields) < 2 {
					continue
				}
				col := strings.Trim(fields[0], `"`)
				if !colIdentRe.MatchString(col) {
					continue
				}
				if !slices.Contains(out.columns[table], col) {
					out.columns[table] = append(out.columns[table], col)
				}
				if refMatch := inlineRefRe.FindStringSubmatch(item); refMatch != nil {
					action := strings.ToUpper(strings.TrimSpace(refMatch[2]))
					if action == "" {
						action = "NO ACTION"
					}
					out.fks[table] = append(out.fks[table], parsedFK{
						constraint: table + "_" + col + "_fkey",
						target:     refMatch[1],
						onDelete:   action,
					})
				}
			}
		}

		for _, m := range alterRe.FindAllStringSubmatch(mig.SQL, -1) {
			table := m[1]
			if _, ok := out.columns[table]; !ok {
				continue
			}
			for _, clause := range splitTopLevel(m[2]) {
				if dc := dropConRe.FindStringSubmatch(clause); dc != nil {
					out.fks[table] = slices.DeleteFunc(out.fks[table], func(fk parsedFK) bool {
						return fk.constraint == dc[1]
					})
				}
				if fkMatch := tableFKRe.FindStringSubmatch(clause); fkMatch != nil {
					conName := fkMatch[1]
					if conName == "" {
						cols := strings.ReplaceAll(strings.ReplaceAll(fkMatch[2], " ", ""), ",", "_")
						conName = table + "_" + cols + "_fkey"
					}
					action := strings.ToUpper(strings.TrimSpace(fkMatch[4]))
					if action == "" {
						action = "NO ACTION"
					}
					out.fks[table] = append(out.fks[table], parsedFK{constraint: conName, target: fkMatch[3], onDelete: action})
				}
				if ac := addColRe.FindStringSubmatch(clause); ac != nil {
					col := ac[1]
					if colIdentRe.MatchString(col) && !slices.Contains(out.columns[table], col) {
						out.columns[table] = append(out.columns[table], col)
					}
				}
			}
		}
	}
	return out
}

type fakeStringRows struct {
	pgx.Rows
	values []string
	idx    int
	err    error
}

func (r *fakeStringRows) Close()                                       {}
func (r *fakeStringRows) Err() error                                   { return r.err }
func (r *fakeStringRows) CommandTag() pgconn.CommandTag                { return pgconn.NewCommandTag("") }
func (r *fakeStringRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *fakeStringRows) Next() bool {
	if r.idx >= len(r.values) {
		return false
	}
	r.idx++
	return true
}
func (r *fakeStringRows) Scan(dest ...any) error {
	if len(dest) != 1 {
		return errors.New("expected single string column")
	}
	ptr, ok := dest[0].(*string)
	if !ok {
		return errors.New("expected *string destination")
	}
	*ptr = r.values[r.idx-1]
	return nil
}
func (r *fakeStringRows) Values() ([]any, error) { return []any{r.values[r.idx-1]}, nil }
func (r *fakeStringRows) RawValues() [][]byte    { return nil }
func (r *fakeStringRows) Conn() *pgx.Conn        { return nil }

type simulatedErasureSession struct {
	schema parsedSchema
	rows   map[string][]map[string]string
}

func (s *simulatedErasureSession) SchemaIdent() string { return `"platform"` }
func (s *simulatedErasureSession) Transactional() bool { return true }
func (s *simulatedErasureSession) ReadOnly() bool      { return false }
func (s *simulatedErasureSession) Query(context.Context, string, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("unexpected Query")
}
func (s *simulatedErasureSession) QueryRow(context.Context, string, string, ...any) pgx.Row {
	return nil
}
func (s *simulatedErasureSession) Exec(context.Context, string, RecordKey, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("unexpected Exec")
}
func (s *simulatedErasureSession) Atomically(_ context.Context, _ string, fn func(Session) error) error {
	return fn(s)
}

func (s *simulatedErasureSession) slugAllowed(where, uid, slug string) bool {
	if slug == "" {
		return false
	}
	// Only enforce workspace/user ownership in the simulator if the SQL predicate itself carries the ownership guard!
	if strings.Contains(where, "w.owner_uid <> @uid") {
		for _, ws := range s.rows["workspaces"] {
			if ws["slug"] == slug && ws["owner_uid"] != "" && ws["owner_uid"] != uid {
				return false
			}
		}
	}
	if strings.Contains(where, "u.uid <> @uid") {
		for _, u := range s.rows["users"] {
			if u["slug"] == slug && u["uid"] != "" && u["uid"] != uid {
				return false
			}
		}
	}
	return true
}

func (s *simulatedErasureSession) matchesRecord(table, where string, row map[string]string, args pgx.NamedArgs) bool {
	uid, _ := args["uid"].(string)
	slug, _ := args["slug"].(string)
	eraseOp, _ := args["erase"].(string)
	suspendOp, _ := args["suspend"].(string)
	slugOwned := s.slugAllowed(where, uid, slug)

	switch table {
	case "operations":
		if row["id"] == eraseOp || row["id"] == suspendOp {
			return false
		}
		return row["input_uid"] == uid || row["input_uid_raw"] == uid || row["created_by"] == uid
	case "migration_transfer_tasks":
		if row["status"] == "running" {
			return false
		}
		if slugOwned && row["slug"] == slug {
			return true
		}
		for _, op := range s.rows["operations"] {
			if "mig-"+op["id"] == row["migration_id"] && op["id"] != eraseOp && op["id"] != suspendOp &&
				(op["input_uid"] == uid || op["input_uid_raw"] == uid || op["created_by"] == uid) {
				return true
			}
		}
		return false
	case "project_membership_teams":
		for _, g := range s.rows["project_membership_grants"] {
			if g["team_id"] == row["team_id"] && g["chat_user_id"] == row["chat_user_id"] &&
				((slugOwned && g["workspace_slug"] == slug) || g["uid"] == uid) {
				hasKeep := false
				for _, keep := range s.rows["project_membership_grants"] {
					if keep["team_id"] == row["team_id"] && keep["chat_user_id"] == row["chat_user_id"] &&
						!((slugOwned && keep["workspace_slug"] == slug) || keep["uid"] == uid) {
						hasKeep = true
						break
					}
				}
				if !hasKeep {
					return true
				}
			}
		}
		for _, ws := range s.rows["workspaces"] {
			if ws["slug"] == slug && ws["owner_uid"] == uid && ws["channel_host_team_id"] != "" && ws["channel_host_team_id"] == row["team_id"] {
				return true
			}
		}
		if strings.Contains(where, "channel_identities") {
			for _, ci := range s.rows["channel_identities"] {
				if ci["owner_kind"] == "user" && ci["owner_id"] == uid && ci["external_user_id"] != "" && ci["external_user_id"] == row["chat_user_id"] {
					return true
				}
			}
		}
		if strings.Contains(where, "user_secrets") {
			for _, sec := range s.rows["user_secrets"] {
				if sec["uid"] == uid && sec["channel_host_user_id"] != "" && sec["channel_host_user_id"] == row["chat_user_id"] {
					return true
				}
			}
		}
		return false
	case "project_membership_grants":
		return (slugOwned && row["workspace_slug"] == slug) || row["uid"] == uid
	case "workspaces":
		return row["slug"] == slug && row["owner_uid"] == uid
	}

	if strings.Contains(where, "workspace_slug = @slug") {
		if slugOwned && row["workspace_slug"] == slug {
			return true
		}
	}
	if strings.Contains(where, "workspace_owner_uid = @uid") && row["workspace_owner_uid"] == uid {
		return true
	}
	if strings.Contains(where, "owner_uid = @uid") && row["owner_uid"] == uid {
		return true
	}
	if strings.Contains(where, "owner_key = @uid") {
		if row["owner_key"] == uid || strings.HasPrefix(row["owner_key"], uid+":") {
			return true
		}
	}
	if strings.Contains(where, "input_uid = @uid") && (row["input_uid"] == uid || row["input_uid_raw"] == uid) {
		return true
	}
	if strings.Contains(where, "uid = @uid") && row["uid"] == uid {
		return true
	}
	return false
}

func (s *simulatedErasureSession) deleteTableRows(table string, pred func(map[string]string) bool) error {
	var kept, removed []map[string]string
	for _, r := range s.rows[table] {
		if pred(r) {
			removed = append(removed, r)
		} else {
			kept = append(kept, r)
		}
	}
	if len(removed) == 0 {
		return nil
	}
	// Check FKs referencing this table across all child tables.
	for child, fks := range s.schema.fks {
		for _, fk := range fks {
			if fk.target != table {
				continue
			}
			childMatchesParent := func(cr, pr map[string]string) bool {
				switch table {
				case "users":
					return cr["uid"] == pr["uid"] || cr["actor_uid"] == pr["uid"]
				case "workspaces":
					return cr["workspace_slug"] == pr["slug"]
				case "workspace_projects":
					return cr["workspace_slug"] == pr["workspace_slug"] && cr["project_slug"] == pr["project_slug"]
				case "workspace_channels":
					return cr["workspace_slug"] == pr["workspace_slug"] && cr["project_slug"] == pr["project_slug"] && cr["channel_id"] == pr["channel_id"]
				case "agent_imports":
					return cr["uid"] == pr["uid"] && cr["import_id"] == pr["import_id"]
				case "model_broker_tokens":
					return cr["token_hash"] == pr["token_hash"]
				}
				return false
			}
			if fk.onDelete == "RESTRICT" || fk.onDelete == "NO ACTION" {
				for _, pr := range removed {
					for _, cr := range s.rows[child] {
						if childMatchesParent(cr, pr) {
							return &pgconn.PgError{
								Code:           "23503",
								ConstraintName: fk.constraint,
								TableName:      child,
								Message:        fmt.Sprintf("update or delete on table %q violates foreign key constraint %q on table %q", table, fk.constraint, child),
							}
						}
					}
				}
			} else if fk.onDelete == "CASCADE" {
				if err := s.deleteTableRows(child, func(cr map[string]string) bool {
					for _, pr := range removed {
						if childMatchesParent(cr, pr) {
							return true
						}
					}
					return false
				}); err != nil {
					return err
				}
			}
		}
	}
	s.rows[table] = kept
	return nil
}

func (s *simulatedErasureSession) ExecRaw(_ context.Context, sql string, rawArgs ...any) (pgconn.CommandTag, error) {
	args := rawArgs[0].(pgx.NamedArgs)
	trimmed := strings.TrimPrefix(strings.TrimSpace(sql), "DELETE FROM $schema.")
	table, where, ok := strings.Cut(trimmed, " WHERE ")
	if !ok {
		return pgconn.CommandTag{}, fmt.Errorf("unexpected ExecRaw SQL: %s", sql)
	}
	if _, exists := s.schema.columns[table]; !exists {
		return pgconn.CommandTag{}, fmt.Errorf("unknown table in platformErasureRecords: %s", table)
	}
	err := s.deleteTableRows(table, func(r map[string]string) bool {
		return s.matchesRecord(table, where, r, args)
	})
	return pgconn.NewCommandTag("DELETE"), err
}

func (s *simulatedErasureSession) QueryRaw(_ context.Context, sql string, rawArgs ...any) (pgx.Rows, error) {
	args := rawArgs[0].(pgx.NamedArgs)
	if strings.Contains(sql, "FROM $schema.user_deletion_jobs") {
		return &fakeStringRows{values: []string{args["id"].(string)}}, nil
	}
	var remaining []string
	uid, _ := args["uid"].(string)
	for _, gw := range s.rows["gateways"] {
		if gw["owner_uid"] == uid {
			remaining = append(remaining, "gateways")
			break
		}
	}
	for _, rec := range platformErasureRecords {
		for _, r := range s.rows[rec.table] {
			if s.matchesRecord(rec.table, rec.where, r, args) {
				remaining = append(remaining, rec.table)
				break
			}
		}
	}
	return &fakeStringRows{values: remaining}, nil
}

func TestPlatformErasureCoversAllMigratedTablesAndRestrictGrants(t *testing.T) {
	schema := parseMigratedTables()
	if len(schema.columns) < 45 {
		t.Fatalf("expected all migrated tables parsed, got %d", len(schema.columns))
	}

	erasedInOrder := map[string]int{}
	for idx, rec := range platformErasureRecords {
		if _, ok := schema.columns[rec.table]; !ok {
			t.Fatalf("platformErasureRecords references non-existent table %q", rec.table)
		}
		if strings.TrimSpace(rec.where) == "" {
			t.Fatalf("platformErasureRecords[%s] has empty predicate", rec.table)
		}
		erasedInOrder[rec.table] = idx
	}

	// A reset holds the owner grant until its receipt commits.
	if erasedInOrder["model_broker_owner_grants"] >= erasedInOrder["model_broker_allowance_resets"] {
		t.Fatal("erasure must wait for in-flight resets before removing receipts")
	}

	// Compute transitive ON DELETE CASCADE closure rooted at users and workspaces
	// (only for tables that have no RESTRICT / NO ACTION incoming or outgoing blocking erasure).
	cascaded := map[string]bool{
		"channel_identities": true, // AFTER DELETE triggers on users and user_agent_identities
	}
	roots := map[string]bool{"users": true, "workspaces": true}
	for changed := true; changed; {
		changed = false
		for table, fks := range schema.fks {
			if cascaded[table] || roots[table] {
				continue
			}
			for _, fk := range fks {
				if fk.onDelete == "CASCADE" && (roots[fk.target] || cascaded[fk.target]) {
					cascaded[table] = true
					changed = true
					break
				}
			}
		}
	}
	// Any table that itself is a RESTRICT parent of an un-erased child cannot rely solely on cascade!
	for child, fks := range schema.fks {
		for _, fk := range fks {
			if (fk.onDelete == "RESTRICT" || fk.onDelete == "NO ACTION") && (cascaded[fk.target] || roots[fk.target]) {
				if _, explicitlyErased := erasedInOrder[child]; !explicitlyErased {
					t.Errorf("table %q has ON DELETE %s referencing %q (%s) and is missing from platformErasureRecords", child, fk.onDelete, fk.target, fk.constraint)
				}
			}
		}
	}

	// Pre-erasure controller-retired gateway tables & deletion lifecycle tombstone table.
	fencedLifecycleTables := map[string]bool{
		"gateways":                     true, // checked empty WHERE owner_uid = @uid in EraseUserPlatformData
		"gateway_releases":             true, // ON DELETE CASCADE from gateways
		"gateway_turn_capability_keys": true, // ON DELETE CASCADE from gateways
		"gateway_wake_receipts":        true, // ON DELETE CASCADE from gateways
		"gateway_sleep_state":          true, // retired with gateways (ON DELETE RESTRICT after snapshot cleanup)
		"gateway_vm_runtime":           true, // retired with gateways
		"fleet_registry":               true, // retired with gateways
		"user_deletion_jobs":           true, // fenced deletion lifecycle job record
	}

	// Explicitly system-global tables — verified below to carry ZERO user PII/UID/slug columns.
	systemGlobalTables := map[string]bool{
		"operation_audits":               true,
		"shared_pool_scaler_state":       true,
		"platform_release_record":        true,
		"orchestrator_config":            true,
		"writer_quiescence":              true,
		"channel_host_admin":             true,
		"platform_config":                true,
		"change_log":                     true,
		"change_log_retention":           true,
		"runtime_secret_key":             true,
		"runtime_secrets":                true,
		"runtime_secret_versions":        true,
		"anonymous_operational_archives": true,
	}
	piiCols := map[string]bool{
		"uid": true, "owner_uid": true, "actor_uid": true, "input_uid": true,
		"input_uid_raw": true, "workspace_owner_uid": true, "owner_key": true,
		"slug": true, "workspace_slug": true, "user_slug": true, "input_user_slug": true,
		"email": true, "chat_user_id": true, "git_username": true,
	}
	for table := range systemGlobalTables {
		for _, col := range schema.columns[table] {
			if piiCols[col] {
				t.Errorf("system-global table %q unexpectedly contains user-identifying column %q", table, col)
			}
		}
	}

	for table := range schema.columns {
		_, inErasure := erasedInOrder[table]
		if !inErasure && !cascaded[table] && !fencedLifecycleTables[table] && !systemGlobalTables[table] {
			t.Errorf("migrated table %q is missing from platformErasureRecords and has no ON DELETE CASCADE from users/workspaces", table)
		}
	}

	// Behavioral execution of Store.EraseUserPlatformData against a workspace with
	// project_membership_grants (ON DELETE RESTRICT -> workspace_projects) and all 10 tables.
	sim := &simulatedErasureSession{
		schema: schema,
		rows: map[string][]map[string]string{
			"users": {
				{"uid": "u1", "slug": "alice"},
				{"uid": "u10", "slug": "bob"},
			},
			"workspaces": {
				{"slug": "alice", "owner_uid": "u1", "channel_host_team_id": "team-alice"},
				{"slug": "bob", "owner_uid": "u10", "channel_host_team_id": "team-bob"},
			},
			"workspace_projects": {
				{"workspace_slug": "alice", "project_slug": "camp", "owner_uid": "u1"},
				{"workspace_slug": "bob", "project_slug": "sample", "owner_uid": "u10"},
			},
			"project_membership_grants": {
				{"workspace_slug": "alice", "project_slug": "camp", "uid": "u10", "team_id": "team-alice", "chat_user_id": "mm-bob"},
				{"workspace_slug": "bob", "project_slug": "sample", "uid": "u1", "team_id": "team-bob", "chat_user_id": "mm-alice"},
				{"workspace_slug": "bob", "project_slug": "sample", "uid": "u2", "team_id": "team-bob", "chat_user_id": "mm-charlie"},
			},
			"project_membership_teams": {
				{"team_id": "team-alice", "chat_user_id": "mm-bob"},
				{"team_id": "team-bob", "chat_user_id": "mm-alice"},
				{"team_id": "team-bob", "chat_user_id": "mm-alice-secret-only"},
				{"team_id": "team-bob", "chat_user_id": "mm-alice-ident-only"},
				{"team_id": "team-bob", "chat_user_id": "mm-charlie"},
			},
			"channel_identities": {
				{"owner_kind": "user", "owner_id": "u1", "external_user_id": "mm-alice-ident-only"},
				{"owner_kind": "user", "owner_id": "u2", "external_user_id": "mm-charlie"},
			},
			"user_secrets": {
				{"uid": "u1", "secret_id": "mattermost", "channel_host_user_id": "mm-alice-secret-only"},
				{"uid": "u10", "secret_id": "mattermost", "channel_host_user_id": "mm-bob"},
			},
			"project_agent_handoffs": {
				{"workspace_slug": "alice", "project_slug": "camp"},
				{"workspace_slug": "bob", "project_slug": "sample"},
			},
			"project_agent_delivery_intents": {
				{"workspace_slug": "alice", "project_slug": "camp"},
				{"workspace_slug": "bob", "project_slug": "sample"},
			},
			"workspace_storage_accounting_entries": {
				{"workspace_slug": "alice", "path": "a.txt"},
				{"workspace_slug": "bob", "path": "b.txt"},
			},
			"workspace_storage_accounting": {
				{"workspace_slug": "alice"},
				{"workspace_slug": "bob"},
			},
			"model_broker_balance_adjustments": {
				{"idempotency_key": "adj-1", "owner_uid": "u1"},
				{"idempotency_key": "adj-2", "owner_uid": "u10"},
			},
			"model_broker_balances": {
				{"owner_uid": "u1"},
				{"owner_uid": "u10"},
			},
			"model_broker_allowance_resets": {{"owner_uid": "u1"}, {"owner_uid": "u10"}},
			"model_broker_funded_budgets": {
				{"ledger_key": "fb-1", "owner_uid": "u1"},
				{"ledger_key": "fb-2", "owner_uid": "u10"},
			},
			"model_broker_owner_grants": {
				{"owner_uid": "u1"},
				{"owner_uid": "u10"},
			},
		},
	}
	store := &Store{Users: &UsersRepo{session: sim}}
	uid, slug, eraseOp, suspendOp := "u1", "alice", "erase-op", "suspend-op"
	job := UserDeletionJob{
		DeletionID:            "del-1",
		Revision:              "1",
		Status:                "hibernating",
		UID:                   &uid,
		Slug:                  &slug,
		ErasureOperationID:    &eraseOp,
		SuspensionOperationID: &suspendOp,
		CleanupContext:        map[string]any{"uid": uid, "slug": slug},
	}
	if err := store.EraseUserPlatformData(t.Context(), job); err != nil {
		t.Fatalf("EraseUserPlatformData failed on workspace with project_membership_grants: %v", err)
	}
	for _, table := range []string{
		"users", "workspaces", "workspace_projects",
		"project_membership_grants", "project_membership_teams",
		"project_agent_handoffs", "project_agent_delivery_intents",
		"workspace_storage_accounting_entries", "workspace_storage_accounting",
		"model_broker_balance_adjustments", "model_broker_balances",
		"model_broker_allowance_resets", "model_broker_funded_budgets", "model_broker_owner_grants",
	} {
		if got := len(sim.rows[table]); got != 1 {
			t.Errorf("after erasing u1/alice, table %s has %d rows, want 1 surviving peer row", table, got)
		}
	}

	// Reassigned/mismatched slug regression: if u10 now owns workspace "alice", erasing u1 with stale slug "alice"
	// MUST NOT delete any of u10's workspace-scoped records!
	reassignedSim := &simulatedErasureSession{
		schema: schema,
		rows: map[string][]map[string]string{
			"users":                                {{"uid": "u10", "slug": "alice"}},
			"workspaces":                           {{"slug": "alice", "owner_uid": "u10", "channel_host_team_id": "team-alice-new"}},
			"workspace_projects":                   {{"workspace_slug": "alice", "project_slug": "app", "owner_uid": "u10"}},
			"workspace_members":                    {{"workspace_slug": "alice", "uid": "u10"}},
			"workspace_project_members":            {{"workspace_slug": "alice", "project_slug": "app", "uid": "u10"}},
			"project_membership_grants":            {{"workspace_slug": "alice", "project_slug": "app", "uid": "u10", "team_id": "team-alice-new", "chat_user_id": "mm-u10"}},
			"project_membership_teams":             {{"team_id": "team-alice-new", "chat_user_id": "mm-u10"}},
			"project_agent_handoffs":               {{"workspace_slug": "alice", "project_slug": "app"}},
			"project_agent_delivery_intents":       {{"workspace_slug": "alice", "project_slug": "app"}},
			"workspace_storage_accounting_entries": {{"workspace_slug": "alice", "path": "keep.txt"}},
			"workspace_storage_accounting":         {{"workspace_slug": "alice"}},
			"chat_artifact_jobs":                   {{"artifact_id": "art-u10", "owner_uid": "u10", "workspace_slug": "alice", "workspace_owner_uid": "u10"}},
			"migration_transfer_tasks":             {{"id": "mig-u10__keys", "migration_id": "mig-u10", "slug": "alice", "status": "succeeded"}},
		},
	}
	reassignedStore := &Store{Users: &UsersRepo{session: reassignedSim}}
	if err := reassignedStore.EraseUserPlatformData(t.Context(), job); err != nil {
		t.Fatalf("unexpected error running predicate pass on reassigned slug: %v", err)
	}
	for table, rows := range reassignedSim.rows {
		if len(rows) != 1 {
			t.Errorf("reassigned slug 'alice' owned by u10 lost rows in %s during u1 erasure (got %d, want 1)", table, len(rows))
		}
	}
}

func TestPlatformErasureScope(t *testing.T) {
	uid, slug, erase := "u1", "alice", "erase"
	valid := UserDeletionJob{
		UID: &uid, Slug: &slug, Status: "hibernating", DeletionID: "d1", Revision: "1",
		ErasureOperationID: &erase, CleanupContext: map[string]any{"uid": uid, "slug": slug},
	}
	if _, err := platformErasureArgs(valid); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*UserDeletionJob){
		"missing job":          func(j *UserDeletionJob) { j.DeletionID = "" },
		"missing user":         func(j *UserDeletionJob) { j.UID = nil },
		"missing revision":     func(j *UserDeletionJob) { j.Revision = "" },
		"not suspended":        func(j *UserDeletionJob) { j.Status = "suspending" },
		"missing operation":    func(j *UserDeletionJob) { j.ErasureOperationID = nil },
		"duplicate operations": func(j *UserDeletionJob) { j.SuspensionOperationID = &erase },
		"wrong uid":            func(j *UserDeletionJob) { j.CleanupContext = map[string]any{"uid": "u2", "slug": slug} },
		"wrong slug":           func(j *UserDeletionJob) { j.Slug = nil },
		"missing context":      func(j *UserDeletionJob) { j.CleanupContext = nil },
	} {
		t.Run(name, func(t *testing.T) {
			j := valid
			change(&j)
			if _, err := platformErasureArgs(j); err == nil {
				t.Fatal("accepted unsafe erasure scope")
			}
		})
	}
	valid.Slug = nil
	valid.CleanupContext["slug"] = ""
	if _, err := platformErasureArgs(valid); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresEraseUserPlatformData(t *testing.T) {
	ctx := t.Context()
	db, cleanup := openTestPool(t, fmt.Sprintf("platform_erase_%d", time.Now().UnixNano()))
	defer cleanup()
	exec := func(sql string) {
		t.Helper()
		if _, err := db.Pool().Exec(ctx, Qualify(sql, db.schemaIdent)); err != nil {
			t.Fatal(err)
		}
	}
	count := func(table, where string, want int) {
		t.Helper()
		var n int
		if err := db.Pool().QueryRow(ctx, Qualify("SELECT count(*) FROM $schema."+table+" WHERE "+where, db.schemaIdent)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != want {
			t.Errorf("%s where %s: got %d, want %d", table, where, n, want)
		}
	}
	// u10 is intentionally a prefix collision. Both users share a gateway,
	// a workspace and a project. Only u1's personal workspace is removed.
	exec(`
		INSERT INTO $schema.users(uid,slug,lifecycle_status,lifecycle_deletion_id)
		VALUES ('u1','alice','deletion_scheduled','d1'),('u10','bob','active',null);
		INSERT INTO $schema.user_deletion_jobs(deletion_id,version,uid,slug,status,requested_by,requested_at,erase_after,erasure_operation_id,suspension_operation_id,cleanup_context)
		VALUES ('d1',1,'u1','alice','hibernating','operator',1,2,'erase','suspend','{"uid":"u1","slug":"alice"}');
		INSERT INTO $schema.operations(id,kind,created_at,status,input,created_by,input_uid) VALUES
 ('erase','erase-user',1,'running','{"uid":"u1"}','operator','u1'),
 ('suspend','suspend-user',1,'succeeded','{"uid":"u1"}','operator','u1'),
 ('by-field','migrate-user',1,'succeeded','{}','operator','u1'),
 ('by-input','migrate-user',1,'succeeded','{"uid":"u1"}','operator',null),
 ('by-creator','migrate-user',1,'succeeded','{}','u1',null),
 ('other','migrate-user',1,'succeeded','{"uid":"u10"}','u10','u10');
		INSERT INTO $schema.gateway_recovery_receipts(id,kind,status,created_by,created_at,input,gateway_id,input_uid)
		SELECT 'builder-recover-'||id,'recover-unreachable-disposable','succeeded','operator',1,input,'shared-test',coalesce(input_uid,'u10')
		FROM $schema.operations WHERE id IN ('by-field','by-input','other');
		INSERT INTO $schema.gateways(gateway_id,created_at,created_by,updated_at,updated_by,latest_release,desired_release,desired_status,config_schema_version,gateway_class,image_profile,owner_uid)
		VALUES ('shared-test',1,'operator',1,'operator',0,0,'running',1,'shared','standard',null),
 ('isolated-test',1,'operator',1,'operator',0,0,'running',1,'isolated','isolated','u1');
		INSERT INTO $schema.gateway_assignments(gateway_id,uid,slug,source,state,epoch,created_at,updated_at)
		SELECT 'shared-test',uid,slug,'repair','serving',1,1,1 FROM $schema.users;
		INSERT INTO $schema.workspaces(slug,id,owner_uid,channel_host_team_id) SELECT slug,slug,uid,'team-'||slug FROM $schema.users;
		INSERT INTO $schema.workspace_projects(workspace_slug,project_slug,owner_uid) VALUES ('alice','camp','u1'),('bob','sample','u10');
		INSERT INTO $schema.workspace_members(workspace_slug,uid,role) SELECT 'bob',uid,'member' FROM $schema.users;
		INSERT INTO $schema.workspace_project_members(workspace_slug,project_slug,uid,role) SELECT 'bob','sample',uid,'member' FROM $schema.users;
		INSERT INTO $schema.project_membership_teams(team_id,chat_user_id,manage_team) VALUES ('team-alice','mm-u10',true),('team-bob','mm-u1',true),('team-bob','mm-u1-secret-only',false),('team-bob','mm-u10',false);
		INSERT INTO $schema.project_membership_grants(workspace_slug,project_slug,uid,id,chat_user_id,team_id,channel_id,repo,repo_id,git_username,manage_chat,manage_git) VALUES
 ('alice','camp','u10','g-alice','mm-u10','team-alice','ch-alice','alice-camp','r1','bob',true,true),
 ('bob','sample','u1','g-u1','mm-u1','team-bob','ch-bob','bob-sample','r2','alice',true,true),
 ('bob','sample','u10','g-u10','mm-u10','team-bob','ch-bob','bob-sample','r2','bob',false,false);
		INSERT INTO $schema.project_agent_handoffs(workspace_slug,project_slug,generation,message,identity) VALUES ('alice','camp',1,'hi','{}'),('bob','sample',1,'hi','{}');
		INSERT INTO $schema.project_agent_delivery_intents(workspace_slug,project_slug,kind,started_at) VALUES ('alice','camp','kickoff',1),('bob','sample','kickoff',1);
		INSERT INTO $schema.workspace_storage_accounting(workspace_slug,used_bytes,limit_bytes) VALUES ('alice',10,100),('bob',20,100);
		INSERT INTO $schema.workspace_storage_accounting_entries(workspace_slug,path,size_bytes) VALUES ('alice','a.txt',10),('bob','b.txt',20);
		INSERT INTO $schema.model_broker_allowance_resets(owner_uid,request_id,terms,receipt) SELECT uid,'request','{}','{}' FROM $schema.users;
        INSERT INTO $schema.model_broker_owner_grants(owner_uid,grant_json,updated_at) SELECT uid,'{}',1 FROM $schema.users;
		INSERT INTO $schema.model_broker_balances(owner_uid,balance_usd,updated_at) SELECT uid,5.0,1 FROM $schema.users;
		INSERT INTO $schema.model_broker_balance_adjustments(idempotency_key,owner_uid,delta_usd,created_at) SELECT 'adj-'||uid,uid,5.0,1 FROM $schema.users;
		INSERT INTO $schema.model_broker_funded_budgets(ledger_key,owner_uid,binding,updated_at,expires_at) SELECT 'fb-'||uid,uid,'{}',1,2 FROM $schema.users;
		INSERT INTO $schema.model_broker_spend_leases(lease_id,lease_key,amount_usd,expires_at_ms)
		SELECT prefix||uid,prefix||uid,1,2 FROM $schema.users CROSS JOIN (VALUES ('balance:model_broker_balances/'),('funded:fb-'),('spend:')) AS keys(prefix);
		INSERT INTO $schema.model_broker_metering_holds(owner_id,expires_at_ms) SELECT uid,2 FROM $schema.users;
		INSERT INTO $schema.user_agent_identities(uid) SELECT uid FROM $schema.users;
		INSERT INTO $schema.retired_project_stores(uid,store_id) SELECT uid,'11111111-aaaa-bbbb-cccc-dddddddddddd' FROM $schema.users;
		INSERT INTO $schema.project_store_births(uid,agent_id) SELECT uid,'octogee-'||slug||'-proj-app-coach' FROM $schema.users;
		INSERT INTO $schema.user_secrets(uid,secret_id,detail) SELECT uid,'connector','{}' FROM $schema.users;
		INSERT INTO $schema.user_secrets(uid,secret_id,channel_host_user_id,detail) VALUES ('u1','mattermost-orphan','mm-u1-secret-only','{}');
		INSERT INTO $schema.chat_artifact_jobs(artifact_id,owner_uid,workspace_slug,workspace_owner_uid,status,attempt,job,created_at,updated_at)
		SELECT uid,uid,'bob','u10','queued',0,'{}','1','1' FROM $schema.users;
		INSERT INTO $schema.model_broker_tokens(token_hash,gateway_id,owner_uid,provider,purpose,secret_name,created_at,rail_policy,revoked,revoked_at)
		SELECT repeat(md5(uid),2),'shared-test',uid,'openai','model','example',1,'{}',true,2 FROM $schema.users;
		INSERT INTO $schema.model_broker_gateway_tokens(pointer_key,gateway_id,owner_uid,provider,secret_name,token_hash,updated_at)
		SELECT uid,'shared-test',uid,'openai','example',repeat(md5(uid),2),1 FROM $schema.users;
		INSERT INTO $schema.gateway_tickets(ticket_id,uid,gateway_id,expires_at,access_grant) SELECT uid,uid,'shared-test',2,'{}' FROM $schema.users;
		INSERT INTO $schema.gateway_ticket_mint_log SELECT uid,uid,'model',1,2 FROM $schema.users;
		INSERT INTO $schema.control_tickets(ticket_hash,gateway_id,uid,created_at,expires_at,access_grant) SELECT uid,'shared-test',uid,1,2,'{}' FROM $schema.users;
		INSERT INTO $schema.control_sessions(session_hash,gateway_id,uid,expires_at,access_grant) SELECT uid,'shared-test',uid,2,'{}' FROM $schema.users;
		INSERT INTO $schema.gateway_access_audit VALUES ('a',1,'shared-test','u1','test','{}'),('b',1,'shared-test',null,'test','{"actorUid":"u1"}'),('c',1,'shared-test',null,'test','{"ownerUid":"u1"}'),('d',1,'shared-test','u10','test','{}');
		INSERT INTO $schema.model_broker_usage_events VALUES ('a','u1',1,2,'{}'),('b','shared',1,2,'{"ownerUid":"u1"}'),('c','u10',1,2,'{}');
		INSERT INTO $schema.model_broker_spend_periods SELECT uid,'window',1,1,0,0,0 FROM $schema.users;
		INSERT INTO $schema.model_broker_rate_windows SELECT uid,1,1 FROM $schema.users;
		INSERT INTO $schema.model_broker_rate_windows SELECT uid||':model',1,1 FROM $schema.users;
		INSERT INTO $schema.schedule_transfers(uid,migration_id,slug,source_gateway_id,target_gateway_id,records,skipped,snapshot_at)
		SELECT uid,'mig-'||CASE WHEN uid='u1' THEN 'by-field' ELSE 'other' END,slug,'shared-test','isolated-test','[]','[]',10 FROM $schema.users;
		INSERT INTO $schema.migration_transfer_tasks(id,kind,migration_id,slug,mode,source_gateway_id,target_gateway_id,status,attempt,attempt_id,created_at,updated_at,started_at)
		VALUES
 ('mig-by-field__keys','transfer','mig-by-field','alice','keys','shared-test','isolated-test','succeeded',1,'a1',10,11,10),
 ('mig-by-input__pre','transfer','mig-by-input','old-alice','pre','shared-test','isolated-test','failed',1,'a2',10,11,10),
 ('mig-already-gone__final','transfer','mig-already-gone','alice','final','shared-test','isolated-test','succeeded',1,'a3',10,11,10),
 ('mig-by-creator__pre','transfer','mig-by-creator','alice','pre','shared-test','isolated-test','running',1,'a4',10,11,10),
 ('mig-other__keys','transfer','mig-other','bob','keys','shared-test','isolated-test','succeeded',1,'a5',10,11,10);
 `)
	load := func() UserDeletionJob {
		t.Helper()
		job, err := db.Jobs.GetDeletion(ctx, "d1")
		if err != nil || job == nil {
			t.Fatalf("load: %v", err)
		}
		return *job
	}
	job := load()
	if err := db.EraseUserPlatformData(ctx, job); err == nil || !strings.Contains(err.Error(), "gateways") {
		t.Fatalf("expected gateway refusal, got %v", err)
	}
	count("users", "true", 2)
	count("operations", "true", 6)
	count("model_broker_tokens", "true", 2)
	exec(`DELETE FROM $schema.gateways WHERE gateway_id='isolated-test';
		UPDATE $schema.user_deletion_jobs SET erase_after=9223372036854775807;`)
	if err := db.EraseUserPlatformData(ctx, load()); err == nil {
		t.Fatal("ignored retention deadline")
	}
	exec(`UPDATE $schema.user_deletion_jobs SET erase_after=2;`)
	if err := db.EraseUserPlatformData(ctx, job); err == nil {
		t.Fatal("accepted stale revision")
	}
	count("users", "true", 2)
	job = load()
	exec(`UPDATE $schema.users SET lifecycle_deletion_id='other' WHERE uid='u1';`)
	if err := db.EraseUserPlatformData(ctx, job); err == nil {
		t.Fatal("ignored changed user lifecycle")
	}
	exec(`UPDATE $schema.users SET lifecycle_deletion_id='d1' WHERE uid='u1';`)
	for range 2 {
		if err := db.EraseUserPlatformData(ctx, job); err != nil {
			t.Fatal(err)
		}
	}
	count("operations", "id IN ('erase','suspend','other')", 3)
	count("operations", "true", 3)
	count("gateway_recovery_receipts", "id='builder-recover-other'", 1)
	count("schedule_transfers", "uid='u10'", 1)
	count("schedule_transfers", "true", 1)
	count("migration_transfer_tasks", "id IN ('mig-by-creator__pre','mig-other__keys')", 2)
	count("migration_transfer_tasks", "true", 2)
	count("model_broker_rate_windows", "owner_key IN ('u10','u10:model')", 2)
	count("model_broker_rate_windows", "true", 2)
	count("model_broker_spend_leases", "lease_key IN ('balance:model_broker_balances/u10','funded:fb-u10','spend:u10')", 3)
	count("model_broker_spend_leases", "true", 3)
	count("model_broker_metering_holds", "owner_id='u10'", 1)
	count("model_broker_metering_holds", "true", 1)
	for _, table := range []string{
		"users", "user_secrets", "user_agent_identities", "gateway_assignments", "retired_project_stores", "project_store_births",
		"workspace_members", "workspace_project_members", "gateway_tickets",
		"gateway_ticket_mint_log", "control_tickets", "control_sessions", "gateway_access_audit",
	} {
		count(table, "uid='u10'", 1)
		count(table, "true", 1)
	}
	for _, table := range []string{
		"workspaces", "model_broker_tokens", "model_broker_gateway_tokens", "chat_artifact_jobs",
		"model_broker_owner_grants", "model_broker_balances", "model_broker_balance_adjustments", "model_broker_allowance_resets", "model_broker_funded_budgets",
	} {
		count(table, "owner_uid='u10'", 1)
		count(table, "true", 1)
	}
	for _, table := range []string{
		"workspace_projects", "project_membership_grants", "project_agent_handoffs",
		"project_agent_delivery_intents", "workspace_storage_accounting", "workspace_storage_accounting_entries",
	} {
		count(table, "workspace_slug='bob'", 1)
		count(table, "true", 1)
	}
	count("project_membership_teams", "team_id='team-bob' AND chat_user_id='mm-u10'", 1)
	count("project_membership_teams", "true", 1)
	for _, table := range []string{"model_broker_usage_events", "model_broker_spend_periods"} {
		count(table, "owner_key='u10'", 1)
		count(table, "true", 1)
	}
	count("gateway_recovery_receipts", "true", 1)
	count("user_deletion_jobs", "status='hibernating'", 1)

	t.Run("unclaimed signup", func(t *testing.T) {
		exec(`
		INSERT INTO $schema.users(uid,lifecycle_status,lifecycle_deletion_id)
		VALUES ('no-slug','deletion_scheduled','d2');
		INSERT INTO $schema.user_deletion_jobs(deletion_id,version,uid,status,requested_by,requested_at,erase_after,erasure_operation_id,suspension_operation_id,cleanup_context)
		VALUES ('d2',1,'no-slug','hibernating','operator',1,2,'erase2','suspend2','{"uid":"no-slug","slug":""}');`)
		signup, err := db.Jobs.GetDeletion(ctx, "d2")
		if err != nil || signup == nil || signup.Slug != nil {
			t.Fatalf("expected signup without slug: %v", err)
		}
		if err := db.EraseUserPlatformData(ctx, *signup); err != nil {
			t.Fatal(err)
		}
		count("users", "uid='no-slug'", 0)
		count("workspaces", "slug='bob'", 1)
	})

	t.Run("refuses when another user owns slug and preserves reassigned workspace rows", func(t *testing.T) {
		exec(`
		INSERT INTO $schema.users(uid,slug,lifecycle_status) VALUES ('u-new','reused','active');
		INSERT INTO $schema.workspaces(slug,id,owner_uid,channel_host_team_id) VALUES ('reused','reused','u-new','team-reused');
		INSERT INTO $schema.workspace_projects(workspace_slug,project_slug,owner_uid) VALUES ('reused','app','u-new');
		INSERT INTO $schema.workspace_members(workspace_slug,uid,role) VALUES ('reused','u-new','owner');
		INSERT INTO $schema.workspace_project_members(workspace_slug,project_slug,uid,role) VALUES ('reused','app','u-new','owner');
		INSERT INTO $schema.project_membership_teams(team_id,chat_user_id,manage_team) VALUES ('team-reused','mm-u-new',true);
		INSERT INTO $schema.project_membership_grants(workspace_slug,project_slug,uid,id,chat_user_id,team_id,channel_id,repo,repo_id,git_username,manage_chat,manage_git)
		VALUES ('reused','app','u-new','g-reused','mm-u-new','team-reused','ch-reused','reused-app','r9','reused','true','true');
		INSERT INTO $schema.project_agent_handoffs(workspace_slug,project_slug,generation,message,identity) VALUES ('reused','app',1,'hi','{}');
		INSERT INTO $schema.project_agent_delivery_intents(workspace_slug,project_slug,kind,started_at) VALUES ('reused','app','kickoff',1);
		INSERT INTO $schema.workspace_storage_accounting(workspace_slug,used_bytes,limit_bytes) VALUES ('reused',10,100);
		INSERT INTO $schema.workspace_storage_accounting_entries(workspace_slug,path,size_bytes) VALUES ('reused','keep.txt',10);
		INSERT INTO $schema.chat_artifact_jobs(artifact_id,owner_uid,workspace_slug,workspace_owner_uid,status,attempt,job,created_at,updated_at)
		VALUES ('art-reused','u-new','reused','u-new','queued',0,'{}','1','1');
		INSERT INTO $schema.user_deletion_jobs(deletion_id,version,uid,slug,status,requested_by,requested_at,erase_after,erasure_operation_id,suspension_operation_id,cleanup_context)
		VALUES ('d-reused',1,'u-old','reused','hibernating','operator',1,2,'erase-reused','suspend-reused','{"uid":"u-old","slug":"reused"}');
		INSERT INTO $schema.migration_transfer_tasks(id,kind,migration_id,slug,mode,source_gateway_id,target_gateway_id,status,attempt,attempt_id,created_at,updated_at,started_at)
		VALUES ('mig-new-owner__keys','transfer','mig-new-owner','reused','keys','shared-test','isolated-new','succeeded',1,'a-new',20,21,20);`)
		reusedJob, err := db.Jobs.GetDeletion(ctx, "d-reused")
		if err != nil || reusedJob == nil {
			t.Fatalf("load reused job: %v", err)
		}
		if err := db.EraseUserPlatformData(ctx, *reusedJob); err == nil {
			t.Fatal("erased data while another user owns the slug")
		}
		// Defense-in-depth: even if every platformErasureRecords DELETE statement is executed directly for u-old/reused,
		// every single row owned by u-new under slug 'reused' MUST survive!
		reusedArgs, err := platformErasureArgs(*reusedJob)
		if err != nil {
			t.Fatal(err)
		}
		for _, rec := range platformErasureRecords {
			if _, err := db.Pool().Exec(ctx, Qualify("DELETE FROM $schema."+rec.table+" WHERE "+rec.where, db.schemaIdent), reusedArgs); err != nil {
				t.Fatalf("direct delete %s: %v", rec.table, err)
			}
		}
		count("users", "uid='u-new' AND slug='reused'", 1)
		count("workspaces", "slug='reused' AND owner_uid='u-new'", 1)
		count("workspace_projects", "workspace_slug='reused'", 1)
		count("workspace_members", "workspace_slug='reused' AND uid='u-new'", 1)
		count("workspace_project_members", "workspace_slug='reused' AND uid='u-new'", 1)
		count("project_membership_grants", "workspace_slug='reused' AND uid='u-new'", 1)
		count("project_membership_teams", "team_id='team-reused' AND chat_user_id='mm-u-new'", 1)
		count("project_agent_handoffs", "workspace_slug='reused'", 1)
		count("project_agent_delivery_intents", "workspace_slug='reused'", 1)
		count("workspace_storage_accounting", "workspace_slug='reused'", 1)
		count("workspace_storage_accounting_entries", "workspace_slug='reused'", 1)
		count("chat_artifact_jobs", "artifact_id='art-reused'", 1)
		count("migration_transfer_tasks", "id='mig-new-owner__keys'", 1)
	})
}

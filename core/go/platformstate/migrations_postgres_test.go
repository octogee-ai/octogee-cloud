package platformstate

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type migrationDB struct {
	t      *testing.T
	pool   *pgxpool.Pool
	schema string
}

func newMigrationDB(t *testing.T) *migrationDB {
	t.Helper()
	if os.Getenv("OCTOGEE_TEST_POSTGRES_DSN") == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	settings, err := SettingsFromOS()
	if err != nil {
		t.Fatal(err)
	}
	pool, err := NewPool(t.Context(), settings, "go-migrations-test")
	if err != nil {
		t.Fatal(err)
	}
	db := &migrationDB{t: t, pool: pool, schema: fmt.Sprintf("platform_mig_%d", time.Now().UnixNano())}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+db.schema+" CASCADE")
		pool.Close()
	})
	return db
}

func (db *migrationDB) migrate(opts MigrateOptions) (MigrationResult, error) {
	opts.Schema = db.schema
	return Migrate(db.t.Context(), db.pool, opts)
}

func (db *migrationDB) through(version int) MigrationResult {
	db.t.Helper()
	result, err := db.migrate(MigrateOptions{Through: version})
	if err != nil {
		db.t.Fatalf("migrate through %d: %v", version, err)
	}
	return result
}

func (db *migrationDB) try(sql string, args ...any) error {
	_, err := db.pool.Exec(db.t.Context(), Qualify(sql, db.schema), args...)
	return err
}

func (db *migrationDB) exec(sql string, args ...any) {
	db.t.Helper()
	if err := db.try(sql, args...); err != nil {
		db.t.Fatalf("%v\nSQL: %s", err, sql)
	}
}

func (db *migrationDB) refuses(code, sql string, args ...any) {
	db.t.Helper()
	if err := db.try(sql, args...); SQLState(err) != code {
		db.t.Errorf("got %v, want SQLSTATE %s\nSQL: %s", err, code, sql)
	}
}

func (db *migrationDB) column(sql string, args ...any) []string {
	db.t.Helper()
	rows, err := db.pool.Query(db.t.Context(), Qualify(sql, db.schema), args...)
	if err != nil {
		db.t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		db.t.Fatal(err)
	}
	return got
}

func (db *migrationDB) want(sql string, want ...string) {
	db.t.Helper()
	if got := db.column(sql); !slices.Equal(got, want) {
		db.t.Errorf("got  %q\nwant %q\nSQL: %s", got, want, sql)
	}
}

func (db *migrationDB) tables() []string {
	return db.column("SELECT table_name::text FROM information_schema.tables WHERE table_schema = $1 ORDER BY 1", db.schema)
}

func allVersions() []int {
	versions := make([]int, len(Migrations))
	for i, m := range Migrations {
		versions[i] = m.Version
	}
	return versions
}

func TestPostgresMigratorRecordsWhatItApplied(t *testing.T) {
	t.Parallel()
	versions := allVersions()
	latest := versions[len(versions)-1]

	t.Run("resumes after the version it stopped at", func(t *testing.T) {
		t.Parallel()
		db := newMigrationDB(t)
		if got := db.through(1); !reflect.DeepEqual(got, MigrationResult{Applied: []int{1}, Version: 1}) {
			t.Fatalf("stopped at %+v", got)
		}
		if got := db.through(0); !reflect.DeepEqual(got, MigrationResult{Applied: versions[1:], Version: latest}) {
			t.Fatalf("resumed as %+v", got)
		}
		var names []string
		for _, m := range Migrations {
			names = append(names, m.Name)
		}
		db.want("SELECT name FROM $schema.platform_state_migrations ORDER BY version", names...)
	})

	t.Run("leaves a newer schema alone when an older release migrates", func(t *testing.T) {
		t.Parallel()
		db := newMigrationDB(t)
		db.through(3)
		if got := db.through(2); len(got.Applied) != 0 || got.Version != 3 {
			t.Fatalf("older release got %+v", got)
		}
	})

	t.Run("touches nothing for an unknown version or runtime role", func(t *testing.T) {
		t.Parallel()
		db := newMigrationDB(t)
		if _, err := db.migrate(MigrateOptions{Through: latest + 1}); err == nil {
			t.Error("accepted an unknown version")
		}
		if _, err := db.migrate(MigrateOptions{RuntimeRole: "no_such_role"}); SQLState(err) != "42704" {
			t.Errorf("unknown runtime role: %v", err)
		}
		if got := db.tables(); len(got) != 0 {
			t.Errorf("left tables %v", got)
		}
	})

	t.Run("applies each migration once when migrators race", func(t *testing.T) {
		t.Parallel()
		db := newMigrationDB(t)
		results := make(chan MigrationResult, 3)
		for range cap(results) {
			go func() {
				got, err := db.migrate(MigrateOptions{Through: 5})
				if err != nil {
					t.Error(err)
				}
				results <- got
			}()
		}
		var applied []int
		for range cap(results) {
			got := <-results
			applied = append(applied, got.Applied...)
			if got.Version != 5 {
				t.Errorf("racer finished at %d", got.Version)
			}
		}
		if !slices.Equal(applied, versions[:5]) {
			t.Errorf("racers applied %v", applied)
		}
	})

	t.Run("rolls every migration of a failed run back", func(t *testing.T) {
		t.Parallel()
		db := newMigrationDB(t)
		db.through(1)
		before := db.tables()
		blocked := "change_log"
		db.exec("CREATE TABLE $schema." + blocked + " (blocker integer)")
		if _, err := db.migrate(MigrateOptions{}); err == nil || !strings.Contains(err.Error(), blocked) {
			t.Fatalf("blocked migration: %v", err)
		}
		db.want("SELECT version::text FROM $schema.platform_state_migrations", "1")
		db.exec("DROP TABLE $schema." + blocked)
		if got := db.tables(); !slices.Equal(got, before) {
			t.Errorf("failed run left %v, want %v", got, before)
		}
	})
}

func TestPostgresMigratorRepeatsOnACurrentSchema(t *testing.T) {
	t.Parallel()
	db := newMigrationDB(t)
	versions := allVersions()
	for _, applied := range [][]int{versions, nil} {
		got, err := db.migrate(MigrateOptions{DeploymentTargetID: "test-central"})
		if want := (MigrationResult{Applied: applied, Version: versions[len(versions)-1]}); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("migrated as %+v, %v, want %+v", got, err, want)
		}
	}
	if err := AssertDeploymentTarget(t.Context(), db.pool, "test-central", db.schema); err != nil {
		t.Error(err)
	}
}

func TestPostgresMigratorBindsOneDeploymentTarget(t *testing.T) {
	t.Parallel()
	db := newMigrationDB(t)
	ctx := t.Context()
	db.through(1)
	if err := AssertDeploymentTarget(ctx, db.pool, "test-central", db.schema); err == nil || !strings.Contains(err.Error(), "no deployment target") {
		t.Fatalf("unbound database: %v", err)
	}
	for range 2 {
		if _, err := db.migrate(MigrateOptions{Through: 1, DeploymentTargetID: "prod-central"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := AssertDeploymentTarget(ctx, db.pool, "prod-central", db.schema); err != nil {
		t.Errorf("connection to its own target: %v", err)
	}
	const refusal = `belongs to deployment target "prod-central", not "test-central"`
	if err := AssertDeploymentTarget(ctx, db.pool, "test-central", db.schema); err == nil || !strings.Contains(err.Error(), refusal) {
		t.Errorf("connection to another target: %v", err)
	}
	if _, err := db.migrate(MigrateOptions{Through: 2, DeploymentTargetID: "test-central"}); err == nil || !strings.Contains(err.Error(), refusal) {
		t.Errorf("migration of another target: %v", err)
	}
	db.want("SELECT version::text FROM $schema.platform_state_migrations", "1")
	db.want("SELECT target_id FROM $schema.platform_deployment_target", "prod-central")
	db.refuses("23514", "INSERT INTO $schema.platform_deployment_target (singleton, target_id) VALUES (false, 'other')")
}

func TestPostgresMigratorGrantsTheRuntimeRole(t *testing.T) {
	t.Parallel()
	db := newMigrationDB(t)
	ctx := t.Context()
	role := fmt.Sprintf("platform_runtime_%d", time.Now().UnixNano())
	const password = "localonly"
	db.exec("CREATE ROLE " + role + " LOGIN PASSWORD '" + password + "'")
	t.Cleanup(func() {
		_, _ = db.pool.Exec(context.Background(), "DROP OWNED BY "+role+"; DROP ROLE "+role)
	})
	for _, through := range []int{1, 0} {
		if _, err := db.migrate(MigrateOptions{Through: through, RuntimeRole: role, DeploymentTargetID: "test-central"}); err != nil {
			t.Fatal(err)
		}
	}
	cfg := db.pool.Config()
	cfg.ConnConfig.User, cfg.ConnConfig.Password = role, password
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	runtime := &migrationDB{t: t, pool: pool, schema: db.schema}

	store := NewStore(StoreOptions{Pool: pool, Schema: db.schema})
	if err := store.Journal.CreateOperation(ctx, map[string]any{"id": "op", "kind": "rollout", "status": "pending", "createdAt": 1, "createdBy": "ci", "input": map[string]any{}}); err != nil {
		t.Fatal(err)
	}
	if err := store.Journal.PatchOperation(ctx, "op", map[string]any{"status": "running"}, nil); err != nil {
		t.Fatal(err)
	}
	for _, table := range db.tables() {
		if table != "platform_state_migrations" {
			runtime.exec("SELECT 1 FROM $schema." + table + " LIMIT 1")
		}
	}
	runtime.want("SELECT target_id FROM $schema.platform_deployment_target", "test-central")
	for _, sql := range []string{
		"CREATE TABLE $schema.intruder (id int)",
		"DROP TABLE $schema.operations",
		"DELETE FROM $schema.platform_state_migrations",
		"UPDATE $schema.platform_deployment_target SET target_id = 'prod-central'",
		"DELETE FROM $schema.platform_deployment_target",
	} {
		runtime.refuses("42501", sql)
	}
}

func TestPostgresSchemaIsProductNeutral(t *testing.T) {
	t.Parallel()
	db := newMigrationDB(t)
	db.through(0)
	names := db.column(`SELECT table_name::text FROM information_schema.tables WHERE table_schema = $1
		UNION SELECT column_name::text FROM information_schema.columns WHERE table_schema = $1
		UNION SELECT indexname::text FROM pg_indexes WHERE schemaname = $1
		UNION SELECT c.conname::text FROM pg_constraint c JOIN pg_namespace n ON n.oid = c.connamespace WHERE n.nspname = $1
		UNION SELECT t.tgname::text FROM pg_trigger t JOIN pg_class r ON r.oid = t.tgrelid JOIN pg_namespace n ON n.oid = r.relnamespace
			WHERE n.nspname = $1 AND NOT t.tgisinternal
		UNION SELECT p.proname::text FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = $1`, db.schema)
	if len(names) < 100 {
		t.Fatalf("found only %d schema objects", len(names))
	}
	for _, name := range names {
		for _, word := range []string{"builder", "customer", "mattermost", "gitea"} {
			if strings.Contains(name, word) {
				t.Errorf("schema object %s names %s", name, word)
			}
		}
	}
	if got := db.column("SELECT table_name::text FROM information_schema.columns WHERE table_schema = $1 AND column_name = 'channel_host_user_id' ORDER BY 1", db.schema); !slices.Equal(got, []string{"user_secrets", "workspace_members"}) {
		t.Errorf("external user IDs stored in %v", got)
	}
}

const gatewayRow = `INSERT INTO $schema.gateways
	(gateway_id, created_at, created_by, updated_at, updated_by, latest_release, desired_release, desired_status, config_schema_version, profile, gateway_class, image_profile)
	VALUES ($1, 1, 'ci', 1, 'ci', 0, 0, 'running', 1, NULLIF($3, 'standard'), $2, $3)`

func TestPostgresMigrationsNeutralizeStoredNames(t *testing.T) {
	t.Parallel()
	for _, step := range []struct {
		before, rename int
		moved          string
	}{
		{11, 12, "move user to an isolated gateway"},
		{15, 16, "give user an isolated gateway"},
	} {
		t.Run(fmt.Sprintf("migration %d", step.rename), func(t *testing.T) {
			t.Parallel()
			db := newMigrationDB(t)
			db.through(step.before)
			db.exec(gatewayRow, "ada", "builder", "builder")
			db.exec(gatewayRow, "shared-a", "shared", "standard")
			db.exec("INSERT INTO $schema.users (uid, gateway_profile) VALUES ('uid-ada', 'builder'), ('uid-bob', 'standard')")
			db.exec(`INSERT INTO $schema.gateway_assignments (gateway_id, uid, slug, source, state, epoch, created_at, updated_at)
				VALUES ('ada', 'uid-ada', 'ada', 'migrate-customer', 'serving', 1, 1, 1), ('shared-a', 'uid-bob', 'bob', 'onboarding', 'serving', 1, 1, 1)`)
			db.exec("UPDATE $schema.users SET gateway_id = 'ada' WHERE uid = 'uid-ada'")
			for _, kind := range []string{"migrate-customer", "deprovision-customer", "suspend-customer", "erase-customer", "rollout"} {
				db.exec(`INSERT INTO $schema.operations (id, kind, created_at, status, input, created_by, user_migration_v2)
					VALUES ($1, $1, 1, 'succeeded', '{"builderSlug":"ada"}', 'ci', '{"sourceRootFence":{"gatewayClass":"shared"},"targetRootFence":{"gatewayClass":"builder"}}')`, kind)
			}
			for _, kind := range []string{
				"accelerate-customer-erasure", "alias-flip", "assign-customer", "give-isolated-gateway",
				"park-builder", "place-builder", "schedule-customer-deletion", "unassign-customer",
			} {
				what := "flip alias"
				if kind == "give-isolated-gateway" {
					what = "give user an isolated gateway"
				}
				db.exec(`INSERT INTO $schema.operation_audits (id, schema_version, status, lifecycle_stage, idempotency_key, mutation_fingerprint,
						mutation, actor, forced, what, why, target, pre_action_status, alias_plan, created_at)
					VALUES ('audit-' || encode(sha256(convert_to($1, 'UTF8')), 'hex'), 1, 'recorded', 'intent-recorded', $1, 'print',
						jsonb_build_object('kind', $1::text), 'ci', false, $2, 'test', '{}', '{}', '[]', 1)`, kind, what)
			}

			if got := db.through(step.rename); !slices.Equal(got.Applied, []int{step.rename}) {
				t.Fatalf("applied %v", got.Applied)
			}

			db.want("SELECT kind FROM $schema.operations ORDER BY kind", "deprovision-user", "erase-user", "migrate-user", "rollout", "suspend-user")
			db.want("SELECT mutation->>'kind' || ': ' || what FROM $schema.operation_audits ORDER BY idempotency_key",
				"accelerate-user-erasure: flip alias", "alias-flip: flip alias", "assign-user: flip alias",
				"move-to-isolated-gateway: "+step.moved, "park-user: flip alias", "place-user: flip alias",
				"schedule-user-deletion: flip alias", "unassign-user: flip alias")
			db.want("SELECT source FROM $schema.gateway_assignments ORDER BY uid", "migrate-user", "onboarding")
			db.want("SELECT concat_ws(' ', gateway_id, profile, gateway_class, image_profile) FROM $schema.gateways ORDER BY gateway_id",
				"ada isolated isolated isolated", "shared-a shared standard")
			db.want("SELECT gateway_profile FROM $schema.users ORDER BY uid", "isolated", "standard")
			if step.rename < 16 {
				return
			}
			db.want(`SELECT DISTINCT concat_ws(' ', input->>'builderSlug', input->>'userSlug', input_user_slug, user_migration_v2#>>'{targetRootFence,gatewayClass}')
				FROM $schema.operations`, "ada ada ada isolated")
			db.refuses("23514", gatewayRow, "carol", "builder", "builder")
			db.refuses("23514", "INSERT INTO $schema.users (uid, gateway_profile) VALUES ('uid-carol', 'builder')")
			db.refuses("23514", "UPDATE $schema.operations SET kind = 'erase-customer' WHERE kind = 'erase-user'")
		})
	}
}

func TestPostgresMigration17FoldsTheSmallestSize(t *testing.T) {
	t.Parallel()
	profile := func(tier string, home int) map[string]any {
		return map[string]any{"isolation": "isolated", "sizingTier": tier, "computer": map[string]any{"runtime": "cluster", "homeSizeGiB": home}, "fallbackStorageGb": nil}
	}
	store := func(db *migrationDB, profiles map[string]any) {
		raw, err := json.Marshal(profiles)
		if err != nil {
			t.Fatal(err)
		}
		db.exec("INSERT INTO $schema.orchestrator_config (id, sizing_profiles) VALUES ('orchestrator', $1::text::jsonb)", string(raw))
	}
	t.Run("rewrites gateways and profiles", func(t *testing.T) {
		t.Parallel()
		db := newMigrationDB(t)
		db.through(16)
		for id, tier := range map[string]any{"g-m": "m", "g-none": nil, "g-xs": "xs"} {
			db.exec(gatewayRow, id, "isolated", "isolated")
			db.exec("UPDATE $schema.gateways SET sizing_tier = $2 WHERE gateway_id = $1", id, tier)
		}
		store(db, map[string]any{"pod": profile("xs", 10), "shared": map[string]any{"isolation": "shared"}, "pro": profile("m", 50)})
		db.through(17)
		db.want("SELECT concat_ws(' ', gateway_id, sizing_tier, sizing_profile) FROM $schema.gateways ORDER BY gateway_id", "g-m m", "g-none", "g-xs s")
		config, err := NewStore(StoreOptions{Pool: db.pool, Schema: db.schema}).Config.GetOrchestrator(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		got, _ := json.Marshal(config.SizingProfiles)
		want, _ := json.Marshal(map[string]any{"pod": profile("s", 10), "shared": map[string]any{"isolation": "shared"}, "pro": profile("m", 50)})
		if string(got) != string(want) {
			t.Errorf("got  %s\nwant %s", got, want)
		}
	})
	t.Run("refuses to merge different computers", func(t *testing.T) {
		t.Parallel()
		db := newMigrationDB(t)
		db.through(16)
		store(db, map[string]any{"small": profile("xs", 10), "roomy": profile("s", 20), "other": profile("m", 30)})
		_, err := db.migrate(MigrateOptions{})
		if err == nil || !strings.Contains(err.Error(), "sizing profiles small and roomy would share size s on one runtime with different computer settings") {
			t.Fatalf("got %v", err)
		}
		db.want("SELECT max(version)::text FROM $schema.platform_state_migrations", "16")
		db.want("SELECT sizing_profiles->'small'->>'sizingTier' FROM $schema.orchestrator_config", "xs")
	})
}

func TestPostgresMigrationsPreserveExistingRecords(t *testing.T) {
	t.Parallel()
	t.Run("11 adds a model provider beside the existing tokens", func(t *testing.T) {
		t.Parallel()
		db := newMigrationDB(t)
		db.through(10)
		const token = `INSERT INTO $schema.model_broker_tokens (token_hash, gateway_id, provider, purpose, secret_name, created_at, rail_policy)
			VALUES (repeat($1, 64), 'g1', $2, 'model', 'fixture', 1, '{}')`
		db.exec(token, "a", "openai")
		db.refuses("23514", token, "b", "meta")
		db.through(11)
		db.exec(token, "b", "meta")
		db.exec(`INSERT INTO $schema.model_broker_gateway_tokens (pointer_key, gateway_id, provider, secret_name, token_hash, updated_at)
			VALUES ('g1:meta', 'g1', 'meta', 'fixture', repeat('b', 64), 2)`)
		db.refuses("23514", token, "c", "unknown")
		db.want("SELECT provider FROM $schema.model_broker_tokens ORDER BY token_hash", "openai", "meta")
	})
	t.Run("22 admits computer prewarming", func(t *testing.T) {
		t.Parallel()
		db := newMigrationDB(t)
		const operation = "INSERT INTO $schema.operations (id, kind, created_at, status, input, created_by) VALUES ('op', 'prewarm-gateway', 1, 'pending', '{}', 'ci')"
		db.through(21)
		db.refuses("23514", operation)
		db.through(22)
		db.exec(operation)
	})
	t.Run("32 never claims a team it did not record and keeps tracked grants", func(t *testing.T) {
		t.Parallel()
		db := newMigrationDB(t)
		db.through(31)
		db.exec(`INSERT INTO $schema.workspaces (slug, id, owner_uid) VALUES ('mira', 'mira', 'owner-1');
			INSERT INTO $schema.workspace_projects (workspace_slug, project_slug, owner_uid) VALUES ('mira', 'orbit', 'owner-1'), ('mira', 'station', 'owner-1');
			INSERT INTO $schema.project_membership_grants
				(workspace_slug, project_slug, uid, id, chat_user_id, team_id, channel_id, repo, repo_id, git_username, manage_chat, manage_git)
			VALUES ('mira', 'orbit', 'uid-1', 'old-1', 'chat-user', 'team', 'channel-1', 'orbit', '11', 'git-user', true, true),
				('mira', 'station', 'uid-1', 'old-2', 'chat-user', 'team', 'channel-2', 'station', '12', 'git-user', true, true)`)
		db.through(32)
		db.want("SELECT concat_ws(' ', team_id, chat_user_id, manage_team) FROM $schema.project_membership_teams", "team chat-user f")
		db.want("SELECT id FROM $schema.project_membership_grants ORDER BY id", "old-1", "old-2")
		db.refuses("23503", "DELETE FROM $schema.workspace_projects WHERE project_slug = 'orbit'")
	})
	t.Run("35 keeps plaintext tokens readable until they are rewritten", func(t *testing.T) {
		t.Parallel()
		db := newMigrationDB(t)
		db.through(34)
		db.exec("INSERT INTO $schema.users (uid) VALUES ('u1')")
		db.exec("INSERT INTO $schema.user_secrets (uid, secret_id, personal_token) VALUES ('u1', 'mattermost', 'legacy-pat')")
		db.through(35)
		secret, err := NewStore(StoreOptions{Pool: db.pool, Schema: db.schema}).Secrets.Get(t.Context(), "u1", "mattermost")
		if err != nil || secret == nil || secret.PersonalToken != "legacy-pat" {
			t.Fatalf("legacy token: %+v, %v", secret, err)
		}
		db.refuses("23514", "UPDATE $schema.user_secrets SET encrypted_personal_token = 'both'")
		db.refuses("23514", "INSERT INTO $schema.user_secrets (uid, secret_id, detail, encrypted_personal_token) VALUES ('u1', 'google', '{}', 'x')")
	})
	t.Run("42 scopes retired project stores to their account", func(t *testing.T) {
		t.Parallel()
		db := newMigrationDB(t)
		db.through(41)
		db.exec("INSERT INTO $schema.users (uid) VALUES ('u1'), ('u10')")
		db.through(42)
		db.exec("INSERT INTO $schema.retired_project_stores (uid, store_id) SELECT uid, '11111111-aaaa-bbbb-cccc-dddddddddddd' FROM $schema.users")
		db.exec("INSERT INTO $schema.project_store_births (uid, agent_id) SELECT uid, 'octogee-alice-proj-app-coach' FROM $schema.users")
		db.exec("DELETE FROM $schema.users WHERE uid = 'u1'")
		db.want("SELECT uid FROM $schema.retired_project_stores", "u10")
		db.want("SELECT uid FROM $schema.project_store_births", "u10")
	})
	t.Run("43 keeps the replay boundary while an older controller cycles the gateway", func(t *testing.T) {
		t.Parallel()
		db := newMigrationDB(t)
		db.through(42)
		db.exec(gatewayRow, "iso", "isolated", "isolated")
		db.exec("INSERT INTO $schema.gateway_sleep_state (gateway_id, sleep_state, last_activity_at, last_state_change_at) VALUES ('iso', 'sleeping', 1, 10)")
		db.through(43)
		const row = "SELECT concat_ws(' ', COALESCE((replay_from_ms > 1000)::text, 'none'), next_scheduled_wake_at) FROM $schema.gateway_sleep_state"
		db.want("SELECT replay_from_ms::text FROM $schema.gateway_sleep_state", "1")
		advance := func(state string, at int) {
			db.exec(`UPDATE $schema.gateway_sleep_state SET sleep_state = $1, last_state_change_at = $2,
				next_scheduled_wake_at = CASE WHEN $1 = 'sleeping' THEN 90 ELSE next_scheduled_wake_at END`, state, at)
		}
		advance("awake", 20)
		db.want(row, "none")
		advance("sleeping_prep", 30)
		db.want(row, "true")
		prepared := db.column("SELECT replay_from_ms::text FROM $schema.gateway_sleep_state")
		db.exec("UPDATE $schema.gateway_sleep_state SET next_scheduled_wake_at = 35")
		for at, state := range []string{"sleeping", "waking"} {
			advance(state, 40+at)
			db.want(row, "true 35")
			db.want("SELECT replay_from_ms::text FROM $schema.gateway_sleep_state", prepared...)
		}
	})
}

func TestPostgresTransferLeaseAndReceipt(t *testing.T) {
	t.Parallel()
	db := newMigrationDB(t)
	db.through(44)
	db.exec(`INSERT INTO $schema.migration_transfer_tasks
 (id, kind, migration_id, slug, mode, source_gateway_id, target_gateway_id, status, attempt, attempt_id, created_at, updated_at, started_at, completed_at)
 SELECT 'move-'||i||'__keys', 'gateway-rsync-transfer', 'move-'||i, 'alice', 'keys',
        'shared-a', 'shared-b', 'succeeded', 1, 'copy', 10, 20, 10, 20 FROM generate_series(1, 2000) i`)
	const update = "UPDATE $schema.migration_transfer_tasks SET "
	const one = " WHERE migration_id = 'move-1'"
	// Transfer status and paired pod identity are enforced even before migration 45.
	db.refuses("23514", update+"status = 'pending'"+one)
	db.refuses("23514", update+"lease_pod_uid = 'stale'"+one)
	db.exec(update + "completed_at = 9" + one)
	if _, err := db.migrate(MigrateOptions{}); SQLState(err) != "23514" {
		t.Fatalf("upgrade accepted a receipt predating its claim: %v", err)
	}
	db.want("SELECT max(version)::text FROM $schema.platform_state_migrations", "44")
	db.want("SELECT completed_at::text FROM $schema.migration_transfer_tasks"+one, "9")
	db.exec(update + "completed_at = 20" + one)
	db.through(0)
	for _, bad := range []string{
		"attempt_id = ''", "completed_at = NULL", "completed_at = 9", "error = 'failed'",
		"status = 'failed'", "lease_owner = 'stale'", "lease_expires_at = 1",
		"lease_pod_name = 'stale', lease_pod_uid = 'other'", "lease_restart_count = 0",
		"status = 'running', completed_at = NULL",
		"status = 'running', completed_at = NULL, lease_owner = ''",
		"status = 'running', lease_owner = 'owner'",
		"status = 'running', completed_at = NULL, lease_owner = 'owner', error = 'failed'",
	} {
		db.refuses("23514", update+bad+one)
	}
	db.exec(update + "status = 'running', lease_owner = 'owner', completed_at = NULL" + one)
	db.exec(update + "status = 'failed', lease_owner = NULL, completed_at = 10, error = 'lost reply'" + one)
	db.want("SELECT count(*)::text FROM $schema.migration_transfer_tasks WHERE status = 'succeeded'", "1999")
}

func TestPostgresPlacementOwnership(t *testing.T) {
	t.Parallel()
	db := newMigrationDB(t)
	// The version 3 triggers only checked new writes. An earlier selection
	// can still be dangling even on a version 45 database.
	db.through(2)
	db.exec("INSERT INTO $schema.users(uid,gateway_id) VALUES ('alice','shared-old')")
	db.through(45)
	if _, err := db.migrate(MigrateOptions{}); SQLState(err) != "23503" {
		t.Fatalf("upgrade with a missing assignment: %v", err)
	}
	db.want("SELECT gateway_id FROM $schema.users WHERE uid='alice'", "shared-old")
	db.exec("UPDATE $schema.users SET gateway_id=NULL WHERE uid='alice'")
	db.exec(gatewayRow, "iso", "isolated", "isolated")
	const set = "UPDATE $schema.gateways SET "
	db.exec(set + "owner_uid='alice', allocation_generation=1, allocation_lease_id='lease', allocation_claimed_by_uid='bob'")
	if _, err := db.migrate(MigrateOptions{}); SQLState(err) != "23514" {
		t.Fatalf("upgrade with two owners: %v", err)
	}
	db.want("SELECT max(version)::text FROM $schema.platform_state_migrations", "45")
	// Migration 1 already pairs lease and claimant nullability.
	db.refuses("23514", set+"allocation_claimed_by_uid=NULL")
	db.exec(set + "allocation_claimed_by_uid=owner_uid")
	db.through(0)
	for _, change := range []string{"owner_uid=NULL", "allocation_claimed_by_uid=''", "owner_uid='bob'", "allocation_claimed_by_uid='bob'", "owner_uid='', allocation_claimed_by_uid=''", "allocation_lease_id=''"} {
		db.refuses("23514", set+change)
	}
	db.exec(set + "allocation_claimed_by_uid=NULL, allocation_generation=NULL, allocation_lease_id=NULL")
}

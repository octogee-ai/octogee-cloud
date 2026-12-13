package platformstate

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type MigrateOptions struct {
	Schema             string
	Through            int
	DeploymentTargetID string
	RuntimeRole        string
}

type MigrationResult struct {
	Applied []int
	Version int
}

func latestMigrationVersion() int {
	return Migrations[len(Migrations)-1].Version
}

func targetMigrationVersion(through int) (int, error) {
	if through == 0 {
		return latestMigrationVersion(), nil
	}
	for _, m := range Migrations {
		if m.Version == through {
			return through, nil
		}
	}
	return 0, fmt.Errorf("platform state has no migration version %d", through)
}

func grantRuntimeAccess(ctx context.Context, tx pgx.Tx, schemaIdent, role string) error {
	grantee := pgx.Identifier{role}.Sanitize()
	stmts := []string{
		fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s", schemaIdent, grantee),
		fmt.Sprintf("GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA %s TO %s", schemaIdent, grantee),
		fmt.Sprintf("REVOKE ALL ON TABLE %s.platform_state_migrations FROM %s", schemaIdent, grantee),
		fmt.Sprintf("REVOKE INSERT, UPDATE, DELETE ON TABLE %s.platform_deployment_target FROM %s", schemaIdent, grantee),
		fmt.Sprintf("GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA %s TO %s", schemaIdent, grantee),
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

func Migrate(ctx context.Context, pool *pgxpool.Pool, opts MigrateOptions) (MigrationResult, error) {
	schema := opts.Schema
	if schema == "" {
		schema = DefaultSchema
	}
	target, err := targetMigrationVersion(opts.Through)
	if err != nil {
		return MigrationResult{}, err
	}
	ident := pgx.Identifier{schema}.Sanitize()

	tx, err := pool.Begin(ctx)
	if err != nil {
		return MigrationResult{}, err
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", "octogee-platform-state-migrate:"+schema); err != nil {
		return MigrationResult{}, err
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf("CREATE SCHEMA IF NOT EXISTS %s", ident)); err != nil {
		return MigrationResult{}, err
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL search_path TO %s", ident)); err != nil {
		return MigrationResult{}, err
	}
	if _, err := tx.Exec(ctx, "CREATE TABLE IF NOT EXISTS platform_state_migrations (version integer PRIMARY KEY, name text NOT NULL, applied_at bigint NOT NULL)"); err != nil {
		return MigrationResult{}, err
	}
	if _, err := tx.Exec(ctx, "CREATE TABLE IF NOT EXISTS platform_deployment_target (singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton), target_id text NOT NULL CHECK (target_id <> ''))"); err != nil {
		return MigrationResult{}, err
	}

	rows, err := tx.Query(ctx, "SELECT version FROM platform_state_migrations")
	if err != nil {
		return MigrationResult{}, err
	}
	done := map[int]bool{}
	maxVersion := 0
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			return MigrationResult{}, err
		}
		done[v] = true
		if v > maxVersion {
			maxVersion = v
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return MigrationResult{}, err
	}
	rows.Close()

	var applied []int
	for _, m := range Migrations {
		if m.Version > target || done[m.Version] {
			continue
		}
		if _, err := tx.Exec(ctx, m.SQL); err != nil {
			return MigrationResult{}, fmt.Errorf("apply migration %d (%s): %w", m.Version, m.Name, err)
		}
		if _, err := tx.Exec(
			ctx,
			"INSERT INTO platform_state_migrations (version, name, applied_at) VALUES ($1, $2, (extract(epoch FROM clock_timestamp()) * 1000)::bigint)",
			m.Version, m.Name,
		); err != nil {
			return MigrationResult{}, fmt.Errorf("record migration %d: %w", m.Version, err)
		}
		applied = append(applied, m.Version)
		if m.Version > maxVersion {
			maxVersion = m.Version
		}
	}

	if opts.DeploymentTargetID != "" {
		if err := ClaimDeploymentTarget(ctx, tx, opts.DeploymentTargetID); err != nil {
			return MigrationResult{}, err
		}
	}
	if opts.RuntimeRole != "" {
		if err := grantRuntimeAccess(ctx, tx, ident, opts.RuntimeRole); err != nil {
			return MigrationResult{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return MigrationResult{}, err
	}
	return MigrationResult{
		Applied: slices.Clone(applied),
		Version: maxVersion,
	}, nil
}

func SchemaVersion(ctx context.Context, pool *pgxpool.Pool, schema string) (int, error) {
	if schema == "" {
		schema = DefaultSchema
	}
	ident := pgx.Identifier{schema}.Sanitize()
	var version int
	err := pool.QueryRow(ctx, fmt.Sprintf("SELECT COALESCE(MAX(version), 0) FROM %s.platform_state_migrations", ident)).Scan(&version)
	return version, err
}

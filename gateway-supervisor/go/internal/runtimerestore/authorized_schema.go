package runtimerestore

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// SchemaAdminDB is satisfied by *pgx.Conn, pgx.Tx, and *pgxpool.Pool.
type SchemaAdminDB interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type schemaAdminTxBeginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

func isAllowedTenantSchemaName(schemaName string) bool {
	if !schemaShapeRe.MatchString(schemaName) {
		return false
	}
	if schemaName == "public" || schemaName == "information_schema" || strings.HasPrefix(schemaName, "pg_") {
		return false
	}
	return true
}

func isAllowedTenantRoleIdent(roleName string) bool {
	if !schemaShapeRe.MatchString(roleName) {
		return false
	}
	switch roleName {
	case "public", "postgres", "cloudsqlsuperuser", "rds_superuser":
		return false
	}
	return !strings.HasPrefix(roleName, "pg_")
}

// ExpectedAgentPostgresAnchor computes the canonical OpenClaw PostgreSQL agent
// anchor identity (`octogee_agent_<16hex>`) for a UUIDv4 store ID.
func ExpectedAgentPostgresAnchor(storeID string) (PostgresAnchor, error) {
	if !storeIDShapeRe.MatchString(storeID) {
		return PostgresAnchor{}, fmt.Errorf("invalid PostgreSQL agent store ID %q", storeID)
	}
	short := strings.ReplaceAll(storeID, "-", "")
	if len(short) > 16 {
		short = short[:16]
	}
	return PostgresAnchor{
		StoreID: storeID,
		Schema:  "octogee_agent_" + short,
	}, nil
}

// NewAgentPostgresAnchor mints a fresh UUIDv4 store ID and canonical
// `octogee_agent_<16hex>` PostgreSQL schema name.
func NewAgentPostgresAnchor() PostgresAnchor {
	anchor, _ := ExpectedAgentPostgresAnchor(newUUIDv4())
	return anchor
}

// ResolveLoginOwnerRole looks up the single NOLOGIN, non-privileged
// (including NOBYPASSRLS) tenant owner role granted to loginRole over an admin
// connection.
func ResolveLoginOwnerRole(ctx context.Context, db SchemaAdminDB, loginRole string) (string, error) {
	if db == nil {
		return "", errors.New("schema administration connection unavailable")
	}
	if !isAllowedTenantRoleIdent(loginRole) {
		return "", fmt.Errorf("invalid gateway login role %q", loginRole)
	}
	var ownerRole string
	err := db.QueryRow(ctx, `
		SELECT owner.rolname::text
		FROM pg_catalog.pg_auth_members m
		JOIN pg_catalog.pg_roles login ON login.oid = m.member
		JOIN pg_catalog.pg_roles owner ON owner.oid = m.roleid
		WHERE login.rolname = $1
		  AND login.rolcanlogin
		  AND NOT login.rolsuper
		  AND NOT login.rolbypassrls
		  AND NOT owner.rolcanlogin
		  AND NOT owner.rolsuper
		  AND NOT owner.rolcreaterole
		  AND NOT owner.rolcreatedb
		  AND NOT owner.rolbypassrls
		  AND pg_catalog.pg_has_role(current_user, owner.oid, 'SET')
		  AND (SELECT count(*) FROM pg_catalog.pg_auth_members m2 WHERE m2.member = login.oid) = 1`,
		loginRole,
	).Scan(&ownerRole)
	if err != nil {
		return "", fmt.Errorf("unable to resolve unique owner role for login %q: %w", loginRole, err)
	}
	if !isAllowedTenantRoleIdent(ownerRole) {
		return "", fmt.Errorf("resolved owner role %q is ineligible", ownerRole)
	}
	return ownerRole, nil
}

// EnsureAuthorizedSchema pre-creates a tenant schema with AUTHORIZATION
// ownerRole using an admin connection so untrusted tenant roles can operate
// with CREATE ON DATABASE revoked. Whenever db supports Begin, creation and
// post-create ownership/ACL verification run inside one transaction so any
// unexpected PUBLIC/foreign grants roll back cleanly with zero committed schema.
func EnsureAuthorizedSchema(ctx context.Context, db SchemaAdminDB, schemaName, ownerRole string) error {
	if db == nil {
		return errors.New("schema administration connection unavailable")
	}
	if !isAllowedTenantSchemaName(schemaName) {
		return fmt.Errorf("invalid tenant schema identifier %q", schemaName)
	}
	if !isAllowedTenantRoleIdent(ownerRole) {
		return fmt.Errorf("invalid tenant owner role identifier %q", ownerRole)
	}
	if beginner, ok := db.(schemaAdminTxBeginner); ok {
		tx, err := beginner.Begin(ctx)
		if err != nil {
			return err
		}
		committed := false
		defer func() {
			if !committed {
				_ = tx.Rollback(context.WithoutCancel(ctx))
			}
		}()
		if err := ensureAuthorizedSchemaInScope(ctx, tx, schemaName, ownerRole); err != nil {
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		committed = true
		return nil
	}
	return ensureAuthorizedSchemaInScope(ctx, db, schemaName, ownerRole)
}

func ensureAuthorizedSchemaInScope(ctx context.Context, db SchemaAdminDB, schemaName, ownerRole string) error {
	var eligible bool
	if err := db.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM pg_catalog.pg_roles r
			WHERE r.rolname = $1
			  AND r.rolname <> current_user
			  AND NOT r.rolsuper
			  AND NOT r.rolcreaterole
			  AND NOT r.rolcreatedb
			  AND NOT r.rolbypassrls
			  AND NOT r.rolcanlogin
			  AND pg_catalog.pg_has_role(current_user, r.oid, 'SET')
		)`, ownerRole).Scan(&eligible); err != nil {
		return err
	}
	if !eligible {
		return fmt.Errorf("owner role %q is missing or ineligible for schema authorization", ownerRole)
	}

	const verifySQL = `
		SELECT r.rolname::text,
		       NOT EXISTS (
		           SELECT 1 FROM pg_catalog.aclexplode(n.nspacl) a
		           WHERE a.grantee <> n.nspowner
		       )
		FROM pg_catalog.pg_namespace n
		JOIN pg_catalog.pg_roles r ON r.oid = n.nspowner
		WHERE n.nspname = $1`

	var actualOwner string
	var cleanACL bool
	err := db.QueryRow(ctx, verifySQL, schemaName).Scan(&actualOwner, &cleanACL)
	if errors.Is(err, pgx.ErrNoRows) {
		qSchema := pgx.Identifier{schemaName}.Sanitize()
		qOwner := pgx.Identifier{ownerRole}.Sanitize()
		if _, err := db.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+qSchema+" AUTHORIZATION "+qOwner); err != nil {
			return err
		}
		err = db.QueryRow(ctx, verifySQL, schemaName).Scan(&actualOwner, &cleanACL)
	}
	if err != nil {
		return err
	}
	if actualOwner != ownerRole {
		return fmt.Errorf("schema %q is owned by a different role", schemaName)
	}
	if !cleanACL {
		return fmt.Errorf("schema %q carries unexpected non-owner grants", schemaName)
	}
	return nil
}

// OpenSchemaAdminConn connects to PostgreSQL over an admin DSN normalized for pgx.
func OpenSchemaAdminConn(ctx context.Context, rawDSN string) (*pgx.Conn, error) {
	normalized, err := NormalizePostgresDSN(rawDSN)
	if err != nil {
		return nil, err
	}
	cfg, err := pgx.ParseConfig(normalized)
	if err != nil {
		return nil, err
	}
	cfg.ConnectTimeout = agentStoreConnectTimeout
	return pgx.ConnectConfig(ctx, cfg)
}

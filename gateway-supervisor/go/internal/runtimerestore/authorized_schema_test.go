package runtimerestore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type simAdminRole struct {
	canLogin   bool
	isSuper    bool
	createRole bool
	createDB   bool
	bypassRLS  bool
	adopted    bool
	parents    []string
	dbCreate   bool
}

type simAdminSchema struct {
	owner        string
	foreignGrant bool
}

type simAdminRow struct {
	vals []any
	err  error
}

func (r simAdminRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	for i := range dest {
		switch d := dest[i].(type) {
		case *bool:
			*d = r.vals[i].(bool)
		case *string:
			*d = r.vals[i].(string)
		default:
			return fmt.Errorf("unsupported scan target %T", dest[i])
		}
	}
	return nil
}

type simAdminCatalog struct {
	currentUser                string
	roles                      map[string]*simAdminRole
	schemas                    map[string]*simAdminSchema
	injectForeignGrantOnCreate bool
	commits                    int
	rollbacks                  int
}

type simAdminTx struct {
	pgx.Tx
	parent  *simAdminCatalog
	working *simAdminCatalog
	done    bool
}

func cloneSimSchemas(src map[string]*simAdminSchema) map[string]*simAdminSchema {
	out := make(map[string]*simAdminSchema, len(src))
	for k, v := range src {
		cp := *v
		out[k] = &cp
	}
	return out
}

func newSimAdminCatalog() *simAdminCatalog {
	return &simAdminCatalog{
		currentUser: "octogee_admin",
		roles: map[string]*simAdminRole{
			"octogee_admin": {canLogin: true, dbCreate: true},
		},
		schemas: map[string]*simAdminSchema{},
	}
}

func (c *simAdminCatalog) Begin(_ context.Context) (pgx.Tx, error) {
	workingCopy := *c
	workingCopy.schemas = cloneSimSchemas(c.schemas)
	return &simAdminTx{parent: c, working: &workingCopy}, nil
}

func (tx *simAdminTx) Begin(ctx context.Context) (pgx.Tx, error) {
	return tx.working.Begin(ctx)
}

func (tx *simAdminTx) QueryRow(ctx context.Context, q string, args ...any) pgx.Row {
	return tx.working.QueryRow(ctx, q, args...)
}

func (tx *simAdminTx) Exec(ctx context.Context, stmt string, args ...any) (pgconn.CommandTag, error) {
	return tx.working.Exec(ctx, stmt, args...)
}

func (tx *simAdminTx) Commit(_ context.Context) error {
	if tx.done {
		return pgx.ErrTxClosed
	}
	tx.done = true
	tx.parent.schemas = cloneSimSchemas(tx.working.schemas)
	tx.parent.commits++
	return nil
}

func (tx *simAdminTx) Rollback(_ context.Context) error {
	if tx.done {
		return pgx.ErrTxClosed
	}
	tx.done = true
	tx.parent.rollbacks++
	return nil
}

func trimSQLIdent(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return strings.ReplaceAll(s[1:len(s)-1], `""`, `"`)
	}
	return s
}

func (c *simAdminCatalog) QueryRow(_ context.Context, q string, args ...any) pgx.Row {
	switch {
	case strings.Contains(q, "FROM pg_catalog.pg_roles") && strings.Contains(q, "pg_has_role"):
		roleName := args[0].(string)
		r := c.roles[roleName]
		ok := r != nil &&
			roleName != c.currentUser &&
			!r.isSuper &&
			!r.createRole &&
			!r.createDB &&
			!(strings.Contains(q, "NOT r.rolbypassrls") && r.bypassRLS) &&
			!r.canLogin &&
			r.adopted
		return simAdminRow{vals: []any{ok}}
	case strings.Contains(q, "FROM pg_catalog.pg_namespace"):
		schemaName := args[0].(string)
		s := c.schemas[schemaName]
		if s == nil {
			return simAdminRow{err: pgx.ErrNoRows}
		}
		return simAdminRow{vals: []any{s.owner, !s.foreignGrant}}
	case strings.Contains(q, "FROM pg_catalog.pg_auth_members"):
		loginName := args[0].(string)
		login := c.roles[loginName]
		if login == nil || !login.canLogin || login.isSuper || (strings.Contains(q, "NOT login.rolbypassrls") && login.bypassRLS) || len(login.parents) != 1 {
			return simAdminRow{err: pgx.ErrNoRows}
		}
		ownerName := login.parents[0]
		owner := c.roles[ownerName]
		if owner == nil || owner.canLogin || owner.isSuper || owner.createRole || owner.createDB || (strings.Contains(q, "NOT owner.rolbypassrls") && owner.bypassRLS) || !owner.adopted {
			return simAdminRow{err: pgx.ErrNoRows}
		}
		return simAdminRow{vals: []any{ownerName}}
	default:
		return simAdminRow{err: fmt.Errorf("unexpected QueryRow: %s", q)}
	}
}

func (c *simAdminCatalog) Exec(_ context.Context, stmt string, _ ...any) (pgconn.CommandTag, error) {
	actor := c.roles[c.currentUser]
	if actor == nil || (!actor.dbCreate && !actor.isSuper) {
		return pgconn.CommandTag{}, errors.New("permission denied for database")
	}
	if strings.HasPrefix(stmt, "CREATE SCHEMA IF NOT EXISTS ") {
		rest := strings.TrimPrefix(stmt, "CREATE SCHEMA IF NOT EXISTS ")
		schemaPart, ownerPart, ok := strings.Cut(rest, " AUTHORIZATION ")
		if !ok {
			return pgconn.CommandTag{}, fmt.Errorf("missing AUTHORIZATION clause: %s", stmt)
		}
		schemaName := trimSQLIdent(schemaPart)
		ownerName := trimSQLIdent(ownerPart)
		if c.schemas[schemaName] == nil {
			c.schemas[schemaName] = &simAdminSchema{
				owner:        ownerName,
				foreignGrant: c.injectForeignGrantOnCreate,
			}
		}
		return pgconn.CommandTag{}, nil
	}
	return pgconn.CommandTag{}, fmt.Errorf("unexpected Exec: %s", stmt)
}

func TestEnsureAuthorizedSchemaValidationOwnershipAndWithholdCreate(t *testing.T) {
	cat := newSimAdminCatalog()
	const (
		ownerA        = "octogee_builder_111111111111111111111111"
		ownerB        = "octogee_builder_222222222222222222222222"
		loginA        = "octogee_gateway_aaaaaaaaaaaaaaaaaaaaaaaa"
		ownerBypass   = "octogee_builder_bypassrls111111111111111"
		loginToBypass = "octogee_gateway_bypassrls_member11111111"
		loginBypass   = "octogee_gateway_bypassrls_login111111111"
	)
	// OCTOGEE_WITHHOLD_AGENT_STORE_CREATE=true: tenant owner and login have dbCreate=false.
	cat.roles[ownerA] = &simAdminRole{adopted: true, dbCreate: false}
	cat.roles[ownerB] = &simAdminRole{adopted: true, dbCreate: false}
	cat.roles[loginA] = &simAdminRole{canLogin: true, parents: []string{ownerA}, dbCreate: false}
	cat.roles["octogee_super"] = &simAdminRole{isSuper: true, adopted: true}
	cat.roles["octogee_unadopted"] = &simAdminRole{adopted: false}
	cat.roles[ownerBypass] = &simAdminRole{bypassRLS: true, adopted: true}
	cat.roles[loginToBypass] = &simAdminRole{canLogin: true, parents: []string{ownerBypass}}
	cat.roles[loginBypass] = &simAdminRole{canLogin: true, bypassRLS: true, parents: []string{ownerA}}

	// Untrusted tenant role without CREATE ON DATABASE cannot create schemas directly.
	tenantView := *cat
	tenantView.currentUser = ownerA
	if _, err := tenantView.Exec(t.Context(), `CREATE SCHEMA IF NOT EXISTS "octogee_agent_0123456789abcdef" AUTHORIZATION "`+ownerA+`"`); err == nil {
		t.Fatal("expected tenant without CREATE ON DATABASE to fail direct CREATE SCHEMA")
	}

	// ResolveLoginOwnerRole resolves loginA -> ownerA, and rejects BYPASSRLS owner or login roles.
	resolvedOwner, err := ResolveLoginOwnerRole(t.Context(), cat, loginA)
	if err != nil || resolvedOwner != ownerA {
		t.Fatalf("ResolveLoginOwnerRole(%q) = %q, %v; want %q", loginA, resolvedOwner, err, ownerA)
	}
	if _, err := ResolveLoginOwnerRole(t.Context(), cat, loginToBypass); err == nil {
		t.Fatal("expected ResolveLoginOwnerRole to reject owner role with BYPASSRLS")
	}
	if _, err := ResolveLoginOwnerRole(t.Context(), cat, loginBypass); err == nil {
		t.Fatal("expected ResolveLoginOwnerRole to reject login role with BYPASSRLS")
	}

	anchor, err := ExpectedAgentPostgresAnchor("92c817cc-770f-466d-b4a6-4e9b02998363")
	if err != nil || anchor.Schema != "octogee_agent_92c817cc770f466d" {
		t.Fatalf("ExpectedAgentPostgresAnchor = %+v, %v", anchor, err)
	}

	// Admin pre-creates tenant schema with AUTHORIZATION ownerA even though ownerA lacks CREATE ON DATABASE.
	if err := EnsureAuthorizedSchema(t.Context(), cat, anchor.Schema, ownerA); err != nil {
		t.Fatalf("EnsureAuthorizedSchema failed: %v", err)
	}
	if got := cat.schemas[anchor.Schema]; got == nil || got.owner != ownerA {
		t.Fatalf("expected schema %q owned by %q, got %+v", anchor.Schema, ownerA, got)
	}
	// Idempotent repeat for the same owner succeeds.
	if err := EnsureAuthorizedSchema(t.Context(), cat, anchor.Schema, ownerA); err != nil {
		t.Fatalf("idempotent EnsureAuthorizedSchema failed: %v", err)
	}

	// Cross-tenant collision (existing schema owned by ownerA requested for ownerB) MUST fail closed!
	if err := EnsureAuthorizedSchema(t.Context(), cat, anchor.Schema, ownerB); err == nil {
		t.Fatal("expected EnsureAuthorizedSchema to reject schema already owned by another tenant")
	}

	// Unexpected foreign ACL grant on existing schema MUST fail closed.
	cat.schemas["octogee_agent_foreign_acl"] = &simAdminSchema{owner: ownerA, foreignGrant: true}
	if err := EnsureAuthorizedSchema(t.Context(), cat, "octogee_agent_foreign_acl", ownerA); err == nil {
		t.Fatal("expected EnsureAuthorizedSchema to reject schema with foreign ACL grants")
	}

	// Strict identifier & role validation rejects unsafe schemas and ineligible roles (including BYPASSRLS).
	for _, badSchema := range []string{
		"",
		"public",
		"information_schema",
		"pg_catalog",
		"pg_temp_1",
		"pg_toast",
		"UpperCase",
		"octogee-agent-1",
		`octogee_agent_1"; DROP SCHEMA public; --`,
		strings.Repeat("a", 64),
	} {
		if err := EnsureAuthorizedSchema(t.Context(), cat, badSchema, ownerA); err == nil {
			t.Fatalf("expected invalid schema %q to be rejected", badSchema)
		}
	}
	for _, badOwner := range []string{
		"",
		"public",
		"postgres",
		"pg_read_all_data",
		"octogee_admin",
		loginA,
		"octogee_super",
		ownerBypass,
		"octogee_unadopted",
		"missing_role",
		`octogee_builder_1"; DROP ROLE postgres; --`,
	} {
		if err := EnsureAuthorizedSchema(t.Context(), cat, "octogee_agent_valid1234567890", badOwner); err == nil {
			t.Fatalf("expected ineligible owner role %q to be rejected", badOwner)
		}
	}
}

func TestEnsureAuthorizedSchemaRollsBackOnPostCreateACLViolation(t *testing.T) {
	cat := newSimAdminCatalog()
	const (
		ownerA     = "octogee_builder_111111111111111111111111"
		schemaName = "octogee_agent_rollback01234567"
	)
	cat.roles[ownerA] = &simAdminRole{adopted: true}
	cat.injectForeignGrantOnCreate = true

	err := EnsureAuthorizedSchema(t.Context(), cat, schemaName, ownerA)
	if err == nil || !strings.Contains(err.Error(), "unexpected non-owner grants") {
		t.Fatalf("expected post-create ACL verification failure, got %v", err)
	}
	if cat.commits != 0 || cat.rollbacks != 1 {
		t.Fatalf("expected atomic transaction rollback (commits=0, rollbacks=1), got commits=%d rollbacks=%d", cat.commits, cat.rollbacks)
	}
	if _, exists := cat.schemas[schemaName]; exists {
		t.Fatalf("schema %q remained committed after failed post-create ACL verification", schemaName)
	}
}

func TestPostgresEnsureAuthorizedSchemaWithWithheldCreate(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	ctx := t.Context()
	adminConn, err := OpenSchemaAdminConn(ctx, dsn)
	if err != nil {
		t.Fatalf("OpenSchemaAdminConn: %v", err)
	}
	// Register connection close BEFORE object-drop cleanup so LIFO drops committed objects over a live connection first.
	t.Cleanup(func() {
		if err := adminConn.Close(context.Background()); err != nil {
			t.Errorf("close adminConn: %v", err)
		}
	})

	pid := adminConn.PgConn().PID()
	ownerRole := fmt.Sprintf("octogee_builder_%024x", pid)
	schemaName := fmt.Sprintf("octogee_agent_%016x", pid)
	dbIdent := pgx.Identifier{adminConn.Config().Database}.Sanitize()
	ownerIdent := pgx.Identifier{ownerRole}.Sanitize()
	schemaIdent := pgx.Identifier{schemaName}.Sanitize()

	if _, err := adminConn.Exec(ctx, "DROP SCHEMA IF EXISTS "+schemaIdent+" CASCADE"); err != nil {
		t.Fatalf("pre-clean schema: %v", err)
	}
	if _, err := adminConn.Exec(ctx, "DROP ROLE IF EXISTS "+ownerIdent); err != nil {
		t.Fatalf("pre-clean role: %v", err)
	}
	if _, err := adminConn.Exec(ctx, "CREATE ROLE "+ownerIdent+" NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		if _, err := adminConn.Exec(cleanupCtx, "DROP SCHEMA IF EXISTS "+schemaIdent+" CASCADE"); err != nil {
			t.Errorf("cleanup drop schema %s: %v", schemaName, err)
		}
		if _, err := adminConn.Exec(cleanupCtx, "REVOKE ALL ON DATABASE "+dbIdent+" FROM "+ownerIdent); err != nil {
			t.Errorf("cleanup revoke database privileges from %s: %v", ownerRole, err)
		}
		if _, err := adminConn.Exec(cleanupCtx, "DROP ROLE IF EXISTS "+ownerIdent); err != nil {
			t.Errorf("cleanup drop role %s: %v", ownerRole, err)
		}
	})
	var currentAdmin string
	if err := adminConn.QueryRow(ctx, "SELECT current_user").Scan(&currentAdmin); err != nil {
		t.Fatal(err)
	}
	if _, err := adminConn.Exec(ctx, "GRANT "+ownerIdent+" TO "+pgx.Identifier{currentAdmin}.Sanitize()+" WITH INHERIT TRUE, SET TRUE"); err != nil {
		t.Fatal(err)
	}
	if _, err := adminConn.Exec(ctx, "GRANT CONNECT ON DATABASE "+dbIdent+" TO "+ownerIdent+"; REVOKE CREATE ON DATABASE "+dbIdent+" FROM "+ownerIdent); err != nil {
		t.Fatal(err)
	}

	if err := EnsureAuthorizedSchema(ctx, adminConn, schemaName, ownerRole); err != nil {
		t.Fatalf("EnsureAuthorizedSchema against real Postgres failed: %v", err)
	}
	var gotOwner string
	if err := adminConn.QueryRow(ctx, "SELECT r.rolname::text FROM pg_catalog.pg_namespace n JOIN pg_catalog.pg_roles r ON r.oid = n.nspowner WHERE n.nspname = $1", schemaName).Scan(&gotOwner); err != nil || gotOwner != ownerRole {
		t.Fatalf("nspowner = %q, %v; want %q", gotOwner, err, ownerRole)
	}
}

// The test server's administrator cannot make superusers or roles with CREATEDB
// or BYPASSRLS, so the simulated catalogue above refuses those.
//
// Everything here happens in one transaction that is rolled back, so the roles
// and schemas are never visible to anyone else on the server.
func TestPostgresAuthorizedSchemaRefusals(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	conn, err := OpenSchemaAdminConn(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	tx, err := conn.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	exec := func(statement string) {
		t.Helper()
		if _, err := tx.Exec(t.Context(), statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	role := func(name string) string { return fmt.Sprintf("octogee_refusal_%d_%s", conn.PgConn().PID(), name) }
	// The administrator of a managed server is not a superuser, who may act as every role.
	admin := role("admin")
	exec("CREATE ROLE " + admin + " LOGIN CREATEROLE")
	exec("GRANT " + admin + " TO CURRENT_USER WITH SET TRUE")
	exec("GRANT CREATE ON DATABASE " + pgx.Identifier{conn.Config().Database}.Sanitize() + " TO " + admin)
	for name, options := range map[string]string{
		"owner": "", "other": "", "unadopted": "", "createrole": "CREATEROLE", "login": "LOGIN",
	} {
		exec("CREATE ROLE " + role(name) + " " + options)
		if name != "unadopted" {
			exec("GRANT " + role(name) + " TO " + admin + " WITH SET TRUE")
		}
	}
	for name, login := range map[string]struct {
		options string
		owners  []string
	}{
		"one": {"LOGIN", []string{"owner"}}, "two": {"LOGIN", []string{"owner", "other"}}, "none": {"LOGIN", nil},
		"nologin": {"", []string{"owner"}}, "ofcreaterole": {"LOGIN", []string{"createrole"}}, "oflogin": {"LOGIN", []string{"login"}}, "ofunadopted": {"LOGIN", []string{"unadopted"}},
	} {
		exec("CREATE ROLE " + role(name) + " " + login.options)
		for _, owner := range login.owners {
			exec("GRANT " + role(owner) + " TO " + role(name))
		}
	}
	exec("SET LOCAL ROLE " + admin)

	for _, login := range []string{"two", "none", "nologin", "ofcreaterole", "oflogin", "ofunadopted", "missing"} {
		if owner, err := ResolveLoginOwnerRole(t.Context(), tx, role(login)); !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("owner of login %q = %q, %v, want none", login, owner, err)
		}
	}
	if owner, err := ResolveLoginOwnerRole(t.Context(), tx, role("one")); err != nil || owner != role("owner") {
		t.Errorf("owner = %q, %v, want %q", owner, err, role("owner"))
	}

	schema := role("schema")
	schemas := func() (n int) {
		t.Helper()
		if err := tx.QueryRow(t.Context(), "SELECT count(*) FROM pg_catalog.pg_namespace WHERE nspname = $1", schema).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, owner := range []string{"admin", "createrole", "login", "unadopted", "missing"} {
		if err := EnsureAuthorizedSchema(t.Context(), tx, schema, role(owner)); err == nil || !strings.Contains(err.Error(), "missing or ineligible") || schemas() != 0 {
			t.Errorf("schema for role %q: %v, %d schemas", owner, err, schemas())
		}
	}
	exec("RESET ROLE")
	exec("ALTER DEFAULT PRIVILEGES FOR ROLE " + role("owner") + " GRANT USAGE ON SCHEMAS TO " + role("other"))
	exec("ALTER DEFAULT PRIVILEGES FOR ROLE " + admin + " GRANT USAGE ON SCHEMAS TO " + role("other"))
	exec("SET LOCAL ROLE " + admin)
	if err := EnsureAuthorizedSchema(t.Context(), tx, schema, role("owner")); err == nil || !strings.Contains(err.Error(), "non-owner grants") || schemas() != 0 {
		t.Errorf("a schema born with a grant to another role: %v, %d schemas left", err, schemas())
	}
	exec("RESET ROLE")
	exec("ALTER DEFAULT PRIVILEGES FOR ROLE " + role("owner") + " REVOKE USAGE ON SCHEMAS FROM " + role("other"))
	exec("ALTER DEFAULT PRIVILEGES FOR ROLE " + admin + " REVOKE USAGE ON SCHEMAS FROM " + role("other"))
	exec("SET LOCAL ROLE " + admin)
	for range 2 {
		if err := EnsureAuthorizedSchema(t.Context(), tx, schema, role("owner")); err != nil || schemas() != 1 {
			t.Fatalf("its own schema: %v, %d schemas", err, schemas())
		}
	}
	if err := EnsureAuthorizedSchema(t.Context(), tx, schema, role("other")); err == nil || !strings.Contains(err.Error(), "owned by a different role") {
		t.Errorf("another owner's schema: %v", err)
	}
	for _, grantee := range []string{role("other"), "PUBLIC"} {
		exec("SET LOCAL ROLE " + role("owner"))
		exec("GRANT USAGE ON SCHEMA " + schema + " TO " + grantee)
		exec("SET LOCAL ROLE " + admin)
		if err := EnsureAuthorizedSchema(t.Context(), tx, schema, role("owner")); err == nil || !strings.Contains(err.Error(), "non-owner grants") {
			t.Errorf("a schema that %s may use: %v", grantee, err)
		}
		exec("SET LOCAL ROLE " + role("owner"))
		exec("REVOKE USAGE ON SCHEMA " + schema + " FROM " + grantee)
	}
}

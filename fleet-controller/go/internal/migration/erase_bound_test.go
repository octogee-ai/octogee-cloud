package migration

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type fakeEraseRows struct {
	pgx.Rows
	rows [][]any
	idx  int
}

func (r *fakeEraseRows) Close()                                       {}
func (r *fakeEraseRows) Err() error                                   { return nil }
func (r *fakeEraseRows) CommandTag() pgconn.CommandTag                { return pgconn.NewCommandTag("") }
func (r *fakeEraseRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *fakeEraseRows) Next() bool {
	if r.idx >= len(r.rows) {
		return false
	}
	r.idx++
	return true
}
func (r *fakeEraseRows) Scan(dest ...any) error {
	cur := r.rows[r.idx-1]
	for i := range dest {
		switch d := dest[i].(type) {
		case *string:
			*d = cur[i].(string)
		case *bool:
			*d = cur[i].(bool)
		default:
			return errors.New("unsupported scan dest")
		}
	}
	return nil
}
func (r *fakeEraseRows) Values() ([]any, error) { return r.rows[r.idx-1], nil }
func (r *fakeEraseRows) RawValues() [][]byte    { return nil }
func (r *fakeEraseRows) Conn() *pgx.Conn        { return nil }

type fakeEraseRow struct {
	vals []any
	err  error
}

func (r fakeEraseRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	for i := range dest {
		switch d := dest[i].(type) {
		case *string:
			*d = r.vals[i].(string)
		case *bool:
			*d = r.vals[i].(bool)
		default:
			return errors.New("unsupported row scan dest")
		}
	}
	return nil
}

type fakeEraseTx struct {
	pgx.Tx
	roleExists          bool
	hasRemainingObjects bool
	activeLogins        []string
	execs               []string
}

func (f *fakeEraseTx) Begin(context.Context) (pgx.Tx, error) { return f, nil }
func (f *fakeEraseTx) Commit(context.Context) error          { return nil }
func (f *fakeEraseTx) Rollback(context.Context) error        { return nil }

func (f *fakeEraseTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	entry := sql
	if len(args) > 0 {
		if s, ok := args[0].(string); ok {
			entry += " [" + s + "]"
		}
	}
	f.execs = append(f.execs, entry)
	if strings.HasPrefix(sql, "DROP ROLE IF EXISTS ") {
		if f.hasRemainingObjects {
			return pgconn.CommandTag{}, errors.New("role cannot be dropped because some objects depend on it")
		}
		f.roleExists = false
	}
	return pgconn.NewCommandTag("OK"), nil
}

func (f *fakeEraseTx) Query(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
	switch sql {
	case eraseCandidatesSQL:
		return &fakeEraseRows{}, nil
	case ownerLoginsSQL:
		out := make([][]any, 0, len(f.activeLogins))
		for _, login := range f.activeLogins {
			out = append(out, []any{login})
		}
		return &fakeEraseRows{rows: out}, nil
	default:
		return nil, errors.New("unexpected Query: " + sql)
	}
}

func (f *fakeEraseTx) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	if strings.Contains(sql, "SELECT current_database(), EXISTS(SELECT 1 FROM pg_roles WHERE rolname=$1)") {
		return fakeEraseRow{vals: []any{"agent_store_01", f.roleExists}}
	}
	if strings.Contains(sql, "nspowner") && strings.Contains(sql, "relowner") {
		return fakeEraseRow{vals: []any{f.hasRemainingObjects}}
	}
	return fakeEraseRow{err: errors.New("unexpected QueryRow: " + sql)}
}

func TestEraseBoundSchemasDropsBuilderOwnerRoleWhenNoLoginsRemain(t *testing.T) {
	const owner = "octogee_builder_0123456789abcdef01234567"
	catalog := TrustedCatalog{
		SourceSHA:   strings.Repeat("a", 40),
		Expressions: map[string][]string{"default": {"1"}},
	}
	custody := ErasureCustody{
		UID:           "u-erased",
		Slug:          "alice",
		Owner:         owner,
		AssertCurrent: func() error { return nil },
		AssertStopped: func([]ErasureTarget) ([]string, error) { return nil, nil },
		Bind:          func(targets []ErasureTarget) ([]ErasureTarget, error) { return targets, nil },
	}

	tx := &fakeEraseTx{roleExists: true}
	if err := catalog.EraseBoundSchemas(t.Context(), tx, custody); err != nil {
		t.Fatalf("EraseBoundSchemas failed: %v", err)
	}

	joined := strings.Join(tx.execs, "\n")
	if !strings.Contains(joined, "octogee-agent-store-credentials:shared-catalog") {
		t.Fatalf("expected shared catalog advisory lock before role cleanup, got:\n%s", joined)
	}
	if !strings.Contains(joined, `REVOKE ALL ON DATABASE "agent_store_01" FROM "`+owner+`"`) {
		t.Fatalf("expected REVOKE ALL ON DATABASE before dropping builder role, got:\n%s", joined)
	}
	if strings.Contains(joined, "DROP OWNED") {
		t.Fatalf("EraseBoundSchemas must never issue DROP OWNED (which silently destroys unexpected owned objects), got:\n%s", joined)
	}
	if !strings.Contains(joined, `DROP ROLE IF EXISTS "`+owner+`"`) {
		t.Fatalf("expected DROP ROLE IF EXISTS for builder owner role, got:\n%s", joined)
	}
	if tx.roleExists {
		t.Fatal("expected builder owner role to be dropped")
	}

	// Unexpected remaining owned objects MUST block role erasure rather than being destroyed.
	txUnexpectedObj := &fakeEraseTx{roleExists: true, hasRemainingObjects: true}
	if err := catalog.EraseBoundSchemas(t.Context(), txUnexpectedObj, custody); err == nil {
		t.Fatal("expected EraseBoundSchemas to fail when unexpected owned objects remain")
	}
	if !txUnexpectedObj.roleExists {
		t.Fatal("builder role must survive when unexpected owned objects block erasure")
	}

	// Idempotent retry when role is already absent must succeed without re-dropping.
	tx.execs = nil
	if err := catalog.EraseBoundSchemas(t.Context(), tx, custody); err != nil {
		t.Fatalf("idempotent EraseBoundSchemas retry failed: %v", err)
	}
	if strings.Contains(strings.Join(tx.execs, "\n"), "DROP ROLE") {
		t.Fatalf("did not expect DROP ROLE when role is already absent, got:\n%s", strings.Join(tx.execs, "\n"))
	}

	// Negative control: if an active login still holds membership in owner, do not drop role.
	txWithLogin := &fakeEraseTx{roleExists: true, activeLogins: []string{"octogee_gateway_0123456789abcdef01234567"}}
	if err := catalog.EraseBoundSchemas(t.Context(), txWithLogin, custody); err != nil {
		t.Fatalf("EraseBoundSchemas with stopped login failed: %v", err)
	}
	if strings.Contains(strings.Join(txWithLogin.execs, "\n"), "DROP ROLE") {
		t.Fatalf("must not DROP ROLE while a login still references owner, got:\n%s", strings.Join(txWithLogin.execs, "\n"))
	}
}

func TestPostgresEraseBoundSchemasRefusesUnexpectedOwnedObjectsAndDropsCleanBuilderRole(t *testing.T) {
	ctx := t.Context()
	pool, dbName := openScaleTestDB(t)

	owner := syntheticRole("builder", fmt.Sprintf("erase_bound_pg_owner_%d", time.Now().UnixNano()))
	suffix := strings.TrimPrefix(owner, "octogee_builder_")
	unexpectedTableSchema := "unexpected_tbl_" + suffix
	unexpectedOwnedSchema := "unexpected_own_" + suffix

	changeDatabaseRights := func(ctx context.Context, change string) error {
		return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if err := LockSharedCatalog(ctx, tx); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, change)
			return err
		})
	}
	cleanup := func() {
		_, _ = pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+schemaIdentifier(unexpectedTableSchema)+" CASCADE")
		_, _ = pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+schemaIdentifier(unexpectedOwnedSchema)+" CASCADE")
		_ = changeDatabaseRights(context.Background(), "REVOKE ALL ON DATABASE "+schemaIdentifier(dbName)+" FROM "+schemaIdentifier(owner))
		_, _ = pool.Exec(context.Background(), "DROP ROLE IF EXISTS "+schemaIdentifier(owner))
	}
	cleanup()
	t.Cleanup(cleanup)

	// Provision builder role identically to fleet-controller store.go under PostgreSQL 16 CREATEROLE non-superuser rules:
	// CREATE ROLE grants ADMIN OPTION only, so CURRENT_USER adopts INHERIT + SET explicitly before assigning ownership.
	if _, err := pool.Exec(ctx, "CREATE ROLE "+schemaIdentifier(owner)+" NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "GRANT "+schemaIdentifier(owner)+" TO CURRENT_USER WITH INHERIT TRUE, SET TRUE"); err != nil {
		t.Fatal(err)
	}
	if err := changeDatabaseRights(ctx, "GRANT CONNECT, CREATE ON DATABASE "+schemaIdentifier(dbName)+" TO "+schemaIdentifier(owner)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "CREATE SCHEMA "+schemaIdentifier(unexpectedTableSchema)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "GRANT USAGE, CREATE ON SCHEMA "+schemaIdentifier(unexpectedTableSchema)+" TO "+schemaIdentifier(owner)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "CREATE TABLE "+schemaIdentifier(unexpectedTableSchema)+".untracked_data (id int)"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "ALTER TABLE "+schemaIdentifier(unexpectedTableSchema)+".untracked_data OWNER TO "+schemaIdentifier(owner)); err != nil {
		t.Fatal(err)
	}

	catalog := TrustedCatalog{
		SourceSHA:   strings.Repeat("a", 40),
		Expressions: map[string][]string{"default": {"1"}},
	}
	custody := ErasureCustody{
		UID:           "u-pg-erased",
		Slug:          "alice-" + suffix,
		Owner:         owner,
		AssertCurrent: func() error { return nil },
		AssertStopped: func([]ErasureTarget) ([]string, error) { return nil, nil },
		Bind:          func(targets []ErasureTarget) ([]ErasureTarget, error) { return targets, nil },
	}

	// 1a. With an unexpected table owned by the builder role inside an admin-owned schema (which bypasses schema
	//     discovery and reaches role cleanup), EraseBoundSchemas MUST refuse role drop rather than issuing DROP OWNED!
	tx1, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	err = catalog.EraseBoundSchemas(ctx, tx1, custody)
	_ = tx1.Rollback(ctx)
	if err == nil || !strings.Contains(err.Error(), "unexpected database objects still owned by builder role") {
		t.Fatalf("expected unexpected-owned-objects refusal, got: %v", err)
	}

	var tableExists, roleExists bool
	if err := pool.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL, EXISTS(SELECT 1 FROM pg_roles WHERE rolname=$2)", unexpectedTableSchema+".untracked_data", owner).Scan(&tableExists, &roleExists); err != nil {
		t.Fatal(err)
	}
	if !tableExists || !roleExists {
		t.Fatalf("unexpected owned table or role was destroyed: tableExists=%v roleExists=%v", tableExists, roleExists)
	}
	if _, err := pool.Exec(ctx, "DROP SCHEMA "+schemaIdentifier(unexpectedTableSchema)+" CASCADE"); err != nil {
		t.Fatal(err)
	}

	// 1b. With an unexpected schema owned directly by the builder role, EraseBoundSchemas MUST also refuse erasure
	//     and preserve both the schema and role.
	if _, err := pool.Exec(ctx, "CREATE SCHEMA "+schemaIdentifier(unexpectedOwnedSchema)+" AUTHORIZATION "+schemaIdentifier(owner)); err != nil {
		t.Fatal(err)
	}
	tx2, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	err = catalog.EraseBoundSchemas(ctx, tx2, custody)
	_ = tx2.Rollback(ctx)
	if err == nil {
		t.Fatal("expected EraseBoundSchemas to refuse dropping builder role while unexpected owned schema exists")
	}
	var schemaExists bool
	if err := pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_namespace WHERE nspname=$1), EXISTS(SELECT 1 FROM pg_roles WHERE rolname=$2)", unexpectedOwnedSchema, owner).Scan(&schemaExists, &roleExists); err != nil {
		t.Fatal(err)
	}
	if !schemaExists || !roleExists {
		t.Fatalf("unexpected owned schema or role was destroyed: schemaExists=%v roleExists=%v", schemaExists, roleExists)
	}

	// 2. Once all owned objects are legitimately removed, EraseBoundSchemas revokes DB grants and drops the role cleanly.
	if _, err := pool.Exec(ctx, "DROP SCHEMA "+schemaIdentifier(unexpectedOwnedSchema)+" CASCADE"); err != nil {
		t.Fatal(err)
	}
	tx3, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := catalog.EraseBoundSchemas(ctx, tx3, custody); err != nil {
		_ = tx3.Rollback(ctx)
		t.Fatalf("EraseBoundSchemas on clean builder role failed: %v", err)
	}
	if err := tx3.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_roles WHERE rolname=$1)", owner).Scan(&roleExists); err != nil {
		t.Fatal(err)
	}
	if roleExists {
		t.Fatal("expected clean builder role to be dropped from pg_roles")
	}
}

package migration

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type queryMetric struct {
	sql      string
	args     []any
	duration time.Duration
}

type countingTx struct {
	pgx.Tx
	metrics []queryMetric
	count   int
}

func (c *countingTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	c.count++
	start := time.Now()
	tag, err := c.Tx.Exec(ctx, sql, args...)
	c.metrics = append(c.metrics, queryMetric{sql: sql, args: args, duration: time.Since(start)})
	return tag, err
}

func (c *countingTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	c.count++
	start := time.Now()
	rows, err := c.Tx.Query(ctx, sql, args...)
	c.metrics = append(c.metrics, queryMetric{sql: sql, args: args, duration: time.Since(start)})
	return rows, err
}

func (c *countingTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	c.count++
	start := time.Now()
	row := c.Tx.QueryRow(ctx, sql, args...)
	c.metrics = append(c.metrics, queryMetric{sql: sql, args: args, duration: time.Since(start)})
	return row
}

func syntheticRole(kind, seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return fmt.Sprintf("octogee_%s_%s", kind, hex.EncodeToString(sum[:])[:24])
}

func openScaleTestDB(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	var dbName string
	if err := pool.QueryRow(ctx, "SELECT current_database()").Scan(&dbName); err != nil {
		t.Fatal(err)
	}
	return pool, dbName
}

func TestReadOnlyRebuildGranteesBehaviorAndScale(t *testing.T) {
	ctx := context.Background()
	pool, _ := openScaleTestDB(t)

	prefix := fmt.Sprintf("scale_ro_%d", time.Now().UnixNano())
	schema := prefix + "_target"
	owner := syntheticRole("builder", prefix+":owner")
	posShared := syntheticRole("shared", prefix+":pos-shared")
	posBuilder := syntheticRole("builder", prefix+":pos-builder")
	posSelectOnly := syntheticRole("shared", prefix+":pos-select-only")
	negCreate := syntheticRole("shared", prefix+":neg-create")
	negInsert := syntheticRole("shared", prefix+":neg-insert")
	negGrantOpt := syntheticRole("shared", prefix+":neg-grant-opt")
	negSchemaGrantOpt := syntheticRole("shared", prefix+":neg-schema-grant-opt")
	negColGrant := syntheticRole("shared", prefix+":neg-col-grant")
	negSeqGrant := syntheticRole("shared", prefix+":neg-seq-grant")
	negLogin := syntheticRole("shared", prefix+":neg-login")
	negPrefix := prefix + "_nonmatching"

	const noiseRoleCount = 1500
	const extraReadOnlyCount = 120
	var createdRoles []string
	var extraPosRoles []string

	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+schemaIdentifier(schema)+" CASCADE")
		for _, r := range createdRoles {
			_, _ = pool.Exec(ctx, "DROP ROLE IF EXISTS "+schemaIdentifier(r))
		}
	})

	// Seed roles in batches via DO block for speed.
	namedRoles := []struct {
		name  string
		login bool
	}{
		{owner, false},
		{posShared, false},
		{posBuilder, false},
		{posSelectOnly, false},
		{negCreate, false},
		{negInsert, false},
		{negGrantOpt, false},
		{negSchemaGrantOpt, false},
		{negColGrant, false},
		{negSeqGrant, false},
		{negLogin, true},
		{negPrefix, false},
	}
	for _, r := range namedRoles {
		createdRoles = append(createdRoles, r.name)
		loginClause := "NOLOGIN"
		if r.login {
			loginClause = "LOGIN"
		}
		if _, err := pool.Exec(ctx, "CREATE ROLE "+schemaIdentifier(r.name)+" "+loginClause); err != nil {
			t.Fatal(err)
		}
	}
	for i := range noiseRoleCount {
		kind := "shared"
		if i%2 == 1 {
			kind = "builder"
		}
		r := syntheticRole(kind, fmt.Sprintf("%s:noise:%d", prefix, i))
		createdRoles = append(createdRoles, r)
		if i < extraReadOnlyCount {
			extraPosRoles = append(extraPosRoles, r)
		}
	}
	if err := execRoleBatch(ctx, pool, createdRoles[len(namedRoles):]); err != nil {
		t.Fatalf("batch role creation failed: %v", err)
	}

	// Create schema with 25 tables (10 columns each), 5 views, and 2 sequences.
	if _, err := pool.Exec(ctx, "CREATE SCHEMA "+schemaIdentifier(schema)+" AUTHORIZATION "+schemaIdentifier(owner)); err != nil {
		t.Fatal(err)
	}
	for i := range 25 {
		q := fmt.Sprintf("CREATE TABLE %s.t_%02d (id bigint PRIMARY KEY, c1 text, c2 text, c3 text, c4 text, c5 text, c6 text, c7 text, c8 text, c9 text)", schemaIdentifier(schema), i)
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, fmt.Sprintf("ALTER TABLE %s.t_%02d OWNER TO %s", schemaIdentifier(schema), i, schemaIdentifier(owner))); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 5 {
		q := fmt.Sprintf("CREATE VIEW %s.v_%02d AS SELECT id, c1 FROM %s.t_%02d", schemaIdentifier(schema), i, schemaIdentifier(schema), i)
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, fmt.Sprintf("ALTER VIEW %s.v_%02d OWNER TO %s", schemaIdentifier(schema), i, schemaIdentifier(owner))); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 2 {
		q := fmt.Sprintf("CREATE SEQUENCE %s.s_%02d", schemaIdentifier(schema), i)
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, fmt.Sprintf("ALTER SEQUENCE %s.s_%02d OWNER TO %s", schemaIdentifier(schema), i, schemaIdentifier(owner))); err != nil {
			t.Fatal(err)
		}
	}

	// Grant positive (read-only rebuild) privileges.
	grants := []string{
		fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s", schemaIdentifier(schema), schemaIdentifier(posShared)),
		fmt.Sprintf("GRANT SELECT ON ALL TABLES IN SCHEMA %s TO %s", schemaIdentifier(schema), schemaIdentifier(posShared)),
		fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s", schemaIdentifier(schema), schemaIdentifier(posBuilder)),
		fmt.Sprintf("GRANT SELECT ON %s.t_00 TO %s", schemaIdentifier(schema), schemaIdentifier(posBuilder)),
		fmt.Sprintf("GRANT SELECT ON %s.t_00 TO %s", schemaIdentifier(schema), schemaIdentifier(posSelectOnly)),
		// Negative cases.
		fmt.Sprintf("GRANT USAGE, CREATE ON SCHEMA %s TO %s", schemaIdentifier(schema), schemaIdentifier(negCreate)),
		fmt.Sprintf("GRANT SELECT ON ALL TABLES IN SCHEMA %s TO %s", schemaIdentifier(schema), schemaIdentifier(negCreate)),
		fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s", schemaIdentifier(schema), schemaIdentifier(negInsert)),
		fmt.Sprintf("GRANT SELECT, INSERT ON %s.t_00 TO %s", schemaIdentifier(schema), schemaIdentifier(negInsert)),
		fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s", schemaIdentifier(schema), schemaIdentifier(negGrantOpt)),
		fmt.Sprintf("GRANT SELECT ON %s.t_00 TO %s WITH GRANT OPTION", schemaIdentifier(schema), schemaIdentifier(negGrantOpt)),
		fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s WITH GRANT OPTION", schemaIdentifier(schema), schemaIdentifier(negSchemaGrantOpt)),
		fmt.Sprintf("GRANT SELECT ON %s.t_00 TO %s", schemaIdentifier(schema), schemaIdentifier(negSchemaGrantOpt)),
		fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s", schemaIdentifier(schema), schemaIdentifier(negColGrant)),
		fmt.Sprintf("GRANT SELECT ON ALL TABLES IN SCHEMA %s TO %s", schemaIdentifier(schema), schemaIdentifier(negColGrant)),
		fmt.Sprintf("GRANT SELECT (c1) ON %s.t_00 TO %s", schemaIdentifier(schema), schemaIdentifier(negColGrant)),
		fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s", schemaIdentifier(schema), schemaIdentifier(negSeqGrant)),
		fmt.Sprintf("GRANT SELECT ON %s.s_00 TO %s", schemaIdentifier(schema), schemaIdentifier(negSeqGrant)),
		fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s", schemaIdentifier(schema), schemaIdentifier(negLogin)),
		fmt.Sprintf("GRANT SELECT ON ALL TABLES IN SCHEMA %s TO %s", schemaIdentifier(schema), schemaIdentifier(negLogin)),
		fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s", schemaIdentifier(schema), schemaIdentifier(negPrefix)),
		fmt.Sprintf("GRANT SELECT ON ALL TABLES IN SCHEMA %s TO %s", schemaIdentifier(schema), schemaIdentifier(negPrefix)),
	}
	for _, r := range extraPosRoles {
		grants = append(grants,
			fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s", schemaIdentifier(schema), schemaIdentifier(r)),
			fmt.Sprintf("GRANT SELECT ON ALL TABLES IN SCHEMA %s TO %s", schemaIdentifier(schema), schemaIdentifier(r)),
		)
	}
	for _, g := range grants {
		if _, err := pool.Exec(ctx, g); err != nil {
			t.Fatalf("grant %q failed: %v", g, err)
		}
	}

	if _, err := pool.Exec(ctx, "ANALYZE pg_catalog.pg_namespace; ANALYZE pg_catalog.pg_class; ANALYZE pg_catalog.pg_attribute; ANALYZE pg_catalog.pg_authid;"); err != nil {
		t.Fatal(err)
	}

	rawTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawTx.Rollback(ctx) }()

	// Capture the emitted lookup query before revocations so we can inspect its plan.
	tx := &countingTx{Tx: rawTx}
	var planJSON []byte
	var lookupSQL string
	if err := revokeReadOnlyRebuildGrants(ctx, tx, schema); err != nil {
		t.Fatal(err)
	}
	if len(tx.metrics) == 0 {
		t.Fatal("expected revokeReadOnlyRebuildGrants to issue at least one query")
	}
	lookupSQL = tx.metrics[0].sql
	lookupDur := tx.metrics[0].duration

	// Verify positive roles were revoked.
	allPos := append([]string{posShared, posBuilder, posSelectOnly}, extraPosRoles...)
	sort.Strings(allPos)
	for _, r := range allPos {
		var hasUsage, hasSel bool
		if err := tx.Tx.QueryRow(ctx, "SELECT has_schema_privilege($1, $2, 'USAGE'), has_table_privilege($1, $3, 'SELECT')", r, schema, schema+".t_00").Scan(&hasUsage, &hasSel); err != nil {
			t.Fatal(err)
		}
		if hasUsage || hasSel {
			t.Fatalf("expected positive read-only role %s to be revoked, got usage=%v select=%v", r, hasUsage, hasSel)
		}
	}

	// Verify negative roles were NOT revoked.
	for _, r := range []string{owner, negCreate, negInsert, negGrantOpt, negSchemaGrantOpt, negColGrant, negSeqGrant, negLogin, negPrefix} {
		var hasUsage bool
		if err := tx.Tx.QueryRow(ctx, "SELECT has_schema_privilege($1, $2, 'USAGE')", r, schema).Scan(&hasUsage); err != nil {
			t.Fatal(err)
		}
		if !hasUsage {
			t.Fatalf("expected negative role %s to retain schema USAGE privilege", r)
		}
	}

	// Verify single-pass plan without repeated aclexplode / Nested Loop Semi Join over relations.
	if err := tx.Tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	explainTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = explainTx.Rollback(ctx) }()
	if err := explainTx.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+lookupSQL, schema).Scan(&planJSON); err != nil {
		t.Fatal(err)
	}
	planText := string(planJSON)
	var plans []struct {
		ExecutionTime float64 `json:"Execution Time"`
	}
	if err := json.Unmarshal(planJSON, &plans); err != nil {
		t.Fatal(err)
	}
	execMs := plans[0].ExecutionTime
	t.Logf("readOnlyRebuildGrantees: %d roles, %d read-only grantees, lookup=%v, explainExec=%.2fms",
		len(createdRoles), len(allPos), lookupDur, execMs)

	// Old query uses Anti/Semi Nested Loops scanning pg_class + pg_attribute per grantee.
	// Single-pass bad_grantees / grantee_summary aggregates once across ACL entries with no SubPlan/Nested Loop anti-join.
	if strings.Contains(planText, "Anti") {
		t.Fatalf("expected single-pass aggregation without Anti join per grantee, got plan:\n%s", planText)
	}
	if execMs > 25 {
		t.Fatalf("expected readOnlyRebuildGrantees EXPLAIN execution < 25ms, got %.2fms", execMs)
	}
	if strings.Count(planText, `"Relation Name": "pg_attribute"`) > 1 {
		t.Fatalf("expected single scan of pg_attribute, got:\n%s", planText)
	}
}

func execRoleBatch(ctx context.Context, pool *pgxpool.Pool, roles []string) error {
	for start := 0; start < len(roles); start += 100 {
		end := min(start+100, len(roles))
		var b strings.Builder
		b.WriteString("DO $$ BEGIN ")
		for _, r := range roles[start:end] {
			b.WriteString("CREATE ROLE ")
			b.WriteString(schemaIdentifier(r))
			b.WriteString(" NOLOGIN; ")
		}
		b.WriteString("END $$;")
		if _, err := pool.Exec(ctx, b.String()); err != nil {
			return err
		}
	}
	return nil
}

func seedAgentMetaSchema(ctx context.Context, pool *pgxpool.Pool, schema, owner, storeKind, storeID, role string, agentID *string) error {
	qSchema := schemaIdentifier(schema)
	qOwner := schemaIdentifier(owner)
	stmts := []string{
		fmt.Sprintf("CREATE SCHEMA %s AUTHORIZATION %s", qSchema, qOwner),
		fmt.Sprintf("CREATE TABLE %s.schema_meta (meta_key text PRIMARY KEY, role text NOT NULL, agent_id text)", qSchema),
		fmt.Sprintf("CREATE TABLE %s.openclaw_schema_meta (store text NOT NULL, store_id text NOT NULL)", qSchema),
		fmt.Sprintf("ALTER TABLE %s.schema_meta OWNER TO %s", qSchema, qOwner),
		fmt.Sprintf("ALTER TABLE %s.openclaw_schema_meta OWNER TO %s", qSchema, qOwner),
	}
	for _, s := range stmts {
		if _, err := pool.Exec(ctx, s); err != nil {
			return err
		}
	}
	if _, err := pool.Exec(ctx, fmt.Sprintf("INSERT INTO %s.schema_meta (meta_key, role, agent_id) VALUES ('primary', $1, $2)", qSchema), role, agentID); err != nil {
		return err
	}
	if _, err := pool.Exec(ctx, fmt.Sprintf("INSERT INTO %s.openclaw_schema_meta (store, store_id) VALUES ($1, $2)", qSchema), storeKind, storeID); err != nil {
		return err
	}
	return nil
}

func TestErasureDiscoveryRoundTripsAndBehaviorAtScale(t *testing.T) {
	ctx := context.Background()
	pool, _ := openScaleTestDB(t)

	prefix := fmt.Sprintf("scale_er_%d", time.Now().UnixNano())
	aliceOwner := syntheticRole("builder", prefix+":alice")
	cleanOwner := syntheticRole("builder", prefix+":clean")
	const sharedAgentCount = 400
	const sharedNonAgentCount = 20

	var roles []string
	var schemas []string
	t.Cleanup(func() {
		for _, s := range schemas {
			_, _ = pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+schemaIdentifier(s)+" CASCADE")
		}
		for _, r := range roles {
			_, _ = pool.Exec(ctx, "DROP ROLE IF EXISTS "+schemaIdentifier(r))
		}
	})

	roles = append(roles, aliceOwner, cleanOwner)
	sharedRoles := make([]string, sharedAgentCount+sharedNonAgentCount)
	for i := range sharedRoles {
		r := syntheticRole("shared", fmt.Sprintf("%s:slot:%d", prefix, i))
		sharedRoles[i] = r
		roles = append(roles, r)
	}
	if err := execRoleBatch(ctx, pool, roles); err != nil {
		t.Fatal(err)
	}

	// Seed 400 shared agent stores (2 belonging to alice, 398 belonging to other users).
	aliceShared1 := fmt.Sprintf("%s_alice_s1", prefix)
	aliceShared2 := fmt.Sprintf("%s_alice_s2", prefix)
	aliceBuilder1 := fmt.Sprintf("%s_alice_b1", prefix)
	aliceCoach := "octogee-alice-coach"
	aliceProj := "octogee-alice-proj-p1-coach"
	aliceProj2 := "octogee-alice-proj-p2-coach"
	storeID1 := "11111111-1111-4111-8111-111111111111"
	storeID2 := "22222222-2222-4222-8222-222222222222"
	storeID3 := "33333333-3333-4333-8333-333333333333"

	schemas = append(schemas, aliceShared1, aliceShared2, aliceBuilder1)
	if err := seedAgentMetaSchema(ctx, pool, aliceShared1, sharedRoles[0], "agent", storeID1, "agent", &aliceCoach); err != nil {
		t.Fatal(err)
	}
	if err := seedAgentMetaSchema(ctx, pool, aliceShared2, sharedRoles[1], "agent", storeID2, "agent", &aliceProj); err != nil {
		t.Fatal(err)
	}
	if err := seedAgentMetaSchema(ctx, pool, aliceBuilder1, aliceOwner, "agent", storeID3, "agent", &aliceProj2); err != nil {
		t.Fatal(err)
	}

	var b strings.Builder
	b.WriteString("DO $$ BEGIN ")
	for i := 2; i < sharedAgentCount; i++ {
		s := fmt.Sprintf("%s_other_%03d", prefix, i)
		schemas = append(schemas, s)
		r := sharedRoles[i]
		uid := fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
		agent := fmt.Sprintf("octogee-other%d-coach", i)
		b.WriteString(fmt.Sprintf(
			"CREATE SCHEMA %s AUTHORIZATION %s; "+
				"CREATE TABLE %s.schema_meta (meta_key text PRIMARY KEY, role text NOT NULL, agent_id text); "+
				"CREATE TABLE %s.openclaw_schema_meta (store text NOT NULL, store_id text NOT NULL); "+
				"ALTER TABLE %s.schema_meta OWNER TO %s; "+
				"ALTER TABLE %s.openclaw_schema_meta OWNER TO %s; "+
				"INSERT INTO %s.schema_meta VALUES ('primary', 'agent', '%s'); "+
				"INSERT INTO %s.openclaw_schema_meta VALUES ('agent', '%s'); ",
			schemaIdentifier(s), schemaIdentifier(r),
			schemaIdentifier(s), schemaIdentifier(s),
			schemaIdentifier(s), schemaIdentifier(r),
			schemaIdentifier(s), schemaIdentifier(r),
			schemaIdentifier(s), agent,
			schemaIdentifier(s), uid,
		))
		if (i-1)%25 == 0 {
			b.WriteString("END $$;")
			if _, err := pool.Exec(ctx, b.String()); err != nil {
				t.Fatal(err)
			}
			b.Reset()
			b.WriteString("DO $$ BEGIN ")
		}
	}
	if b.Len() > len("DO $$ BEGIN ") {
		b.WriteString("END $$;")
		if _, err := pool.Exec(ctx, b.String()); err != nil {
			t.Fatal(err)
		}
	}

	// Seed 20 shared schemas with no schema_meta (e.g., gateway state schemas).
	for i := range sharedNonAgentCount {
		s := fmt.Sprintf("%s_state_%02d", prefix, i)
		schemas = append(schemas, s)
		r := sharedRoles[sharedAgentCount+i]
		if _, err := pool.Exec(ctx, fmt.Sprintf("CREATE SCHEMA %s AUTHORIZATION %s; CREATE TABLE %s.control_state (k text);", schemaIdentifier(s), schemaIdentifier(r), schemaIdentifier(s))); err != nil {
			t.Fatal(err)
		}
	}

	aliceCustody := ErasureCustody{UID: "alice-uid", Slug: "alice", Owner: aliceOwner}
	cleanCustody := ErasureCustody{UID: "clean-uid", Slug: "clean", Owner: cleanOwner}

	// Measure discover for alice.
	rawTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawTx.Rollback(ctx) }()
	tx := &countingTx{Tx: rawTx}
	start := time.Now()
	targets, err := aliceCustody.discover(ctx, tx)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 3 {
		t.Fatalf("expected 3 targets for alice, got %d: %+v", len(targets), targets)
	}
	gotSchemas := []string{targets[0].Schema, targets[1].Schema, targets[2].Schema}
	sort.Strings(gotSchemas)
	wantSchemas := []string{aliceBuilder1, aliceShared1, aliceShared2}
	sort.Strings(wantSchemas)
	for i := range wantSchemas {
		if gotSchemas[i] != wantSchemas[i] {
			t.Fatalf("expected schemas %v, got %v", wantSchemas, gotSchemas)
		}
	}
	t.Logf("discover(alice) across %d shared schemas: roundTrips=%d elapsed=%v", sharedAgentCount+sharedNonAgentCount, tx.count, elapsed)

	// Measure NoRemainingSchemas for clean user.
	cleanTx := &countingTx{Tx: rawTx}
	start = time.Now()
	if err := cleanCustody.NoRemainingSchemas(ctx, cleanTx); err != nil {
		t.Fatalf("expected clean user to have no remaining schemas, got: %v", err)
	}
	cleanElapsed := time.Since(start)
	t.Logf("NoRemainingSchemas(clean) across %d shared schemas: roundTrips=%d elapsed=%v", sharedAgentCount+sharedNonAgentCount, cleanTx.count, cleanElapsed)

	// Assert bounded round-trips (no N+1 loop over all shared schemas).
	if tx.count > 25 {
		t.Fatalf("expected discover round-trips <= 25 for %d shared schemas, got %d", sharedAgentCount+sharedNonAgentCount, tx.count)
	}
	if cleanTx.count > 25 {
		t.Fatalf("expected NoRemainingSchemas round-trips <= 25 for %d shared schemas, got %d", sharedAgentCount+sharedNonAgentCount, cleanTx.count)
	}
	if err := aliceCustody.NoRemainingSchemas(ctx, rawTx); err == nil {
		t.Fatal("expected NoRemainingSchemas(alice) to fail while schemas remain")
	}

	// Negative case: shared schema with missing openclaw_schema_meta must fail closed.
	t.Run("rejects unsafe metadata in shared schema", func(t *testing.T) {
		badRole := syntheticRole("shared", prefix+":bad-meta-role")
		badSchema := prefix + "_bad_meta"
		roles = append(roles, badRole)
		schemas = append(schemas, badSchema)
		if _, err := pool.Exec(ctx, "CREATE ROLE "+schemaIdentifier(badRole)+" NOLOGIN"); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, fmt.Sprintf("CREATE SCHEMA %s AUTHORIZATION %s; CREATE TABLE %s.schema_meta (meta_key text, role text, agent_id text);", schemaIdentifier(badSchema), schemaIdentifier(badRole), schemaIdentifier(badSchema))); err != nil {
			t.Fatal(err)
		}
		badTx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = badTx.Rollback(ctx) }()
		if _, err := cleanCustody.discover(ctx, badTx); err == nil {
			t.Fatal("expected discover to fail closed when shared schema has schema_meta without openclaw_schema_meta")
		}
	})

	t.Run("rejects non-text metadata column type", func(t *testing.T) {
		badRole := syntheticRole("shared", prefix+":bad-type-role")
		badSchema := prefix + "_bad_type"
		roles = append(roles, badRole)
		schemas = append(schemas, badSchema)
		if _, err := pool.Exec(ctx, "CREATE ROLE "+schemaIdentifier(badRole)+" NOLOGIN"); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, fmt.Sprintf(
			"CREATE SCHEMA %s AUTHORIZATION %s; "+
				"CREATE TABLE %s.schema_meta (meta_key text, role text, agent_id integer); "+
				"CREATE TABLE %s.openclaw_schema_meta (store text, store_id text);",
			schemaIdentifier(badSchema), schemaIdentifier(badRole), schemaIdentifier(badSchema), schemaIdentifier(badSchema))); err != nil {
			t.Fatal(err)
		}
		badTx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = badTx.Rollback(ctx) }()
		if _, err := cleanCustody.discover(ctx, badTx); err == nil {
			t.Fatal("expected discover to fail closed when shared schema has non-text agent_id")
		}
	})

	t.Run("rejects RLS-enabled metadata table", func(t *testing.T) {
		badRole := syntheticRole("shared", prefix+":bad-rls-role")
		badSchema := prefix + "_bad_rls"
		roles = append(roles, badRole)
		schemas = append(schemas, badSchema)
		if _, err := pool.Exec(ctx, "CREATE ROLE "+schemaIdentifier(badRole)+" NOLOGIN"); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, fmt.Sprintf(
			"CREATE SCHEMA %s AUTHORIZATION %s; "+
				"CREATE TABLE %s.schema_meta (meta_key text, role text, agent_id text); "+
				"ALTER TABLE %s.schema_meta ENABLE ROW LEVEL SECURITY; "+
				"CREATE TABLE %s.openclaw_schema_meta (store text, store_id text);",
			schemaIdentifier(badSchema), schemaIdentifier(badRole), schemaIdentifier(badSchema), schemaIdentifier(badSchema), schemaIdentifier(badSchema))); err != nil {
			t.Fatal(err)
		}
		badTx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = badTx.Rollback(ctx) }()
		if _, err := cleanCustody.discover(ctx, badTx); err == nil {
			t.Fatal("expected discover to fail closed when shared schema has RLS on schema_meta")
		}
	})
}

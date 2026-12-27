package platformstate

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func generateTestCACertPEM(t *testing.T) string {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test-ca"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IsCA:         true,
		KeyUsage:     x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestSettingsFromEnvTCPAndUnixSocket(t *testing.T) {
	dsnSettings, err := SettingsFromEnv(map[string]string{
		"OCTOGEE_TEST_POSTGRES_DSN": "postgresql://octogee_ci_admin@localhost/octogee_ci?host=%2Ftmp%2Foc-pg-123%2Fsocket",
	})
	if err != nil {
		t.Fatalf("SettingsFromEnv DSN unix socket: %v", err)
	}
	if dsnSettings.Host != "/tmp/oc-pg-123/socket" || dsnSettings.Database != "octogee_ci" || dsnSettings.User != "octogee_ci_admin" || dsnSettings.SSLMode != SSLDisable {
		t.Fatalf("unexpected unix socket DSN settings: %+v", dsnSettings)
	}
	poolCfg, err := dsnSettings.PoolConfig("go-test")
	if err != nil {
		t.Fatalf("PoolConfig unix socket: %v", err)
	}
	if poolCfg.ConnConfig.Host != "/tmp/oc-pg-123/socket" || poolCfg.ConnConfig.TLSConfig != nil {
		t.Fatalf("expected unix socket host and nil TLSConfig, got host=%q tls=%v", poolCfg.ConnConfig.Host, poolCfg.ConnConfig.TLSConfig)
	}

	caPEM := generateTestCACertPEM(t)
	tcpSettings, err := SettingsFromEnv(map[string]string{
		"PLATFORM_DB_HOST":                "10.0.0.5",
		"PLATFORM_DB_PORT":                "5432",
		"PLATFORM_DB_NAME":                "octogee",
		"PLATFORM_DB_USER":                "app",
		"PLATFORM_DB_PASSWORD":            "pw",
		"PLATFORM_DB_SSLMODE":             "verify-full",
		"PLATFORM_DB_CA_CERT":             caPEM,
		"PLATFORM_DB_TLS_SERVER_IDENTITY": "db.internal.example",
		"PLATFORM_DB_POOL_MAX":            "25",
	})
	if err != nil {
		t.Fatalf("SettingsFromEnv TCP verify-full: %v", err)
	}
	tcpCfg, err := tcpSettings.PoolConfig("api")
	if err != nil {
		t.Fatalf("PoolConfig TCP: %v", err)
	}
	if tcpCfg.MaxConns != 25 || tcpCfg.ConnConfig.TLSConfig == nil || tcpCfg.ConnConfig.TLSConfig.ServerName != "db.internal.example" {
		t.Fatalf("unexpected TCP pool config: max=%d tls=%+v", tcpCfg.MaxConns, tcpCfg.ConnConfig.TLSConfig)
	}

	if _, err := SettingsFromEnv(map[string]string{
		"PLATFORM_DB_HOST":     "db.example",
		"PLATFORM_DB_NAME":     "octogee",
		"PLATFORM_DB_USER":     "app",
		"PLATFORM_DB_PASSWORD": "pw",
		"PLATFORM_DB_SSLMODE":  "disable",
		"PLATFORM_DB_CA_CERT":  caPEM,
	}); err == nil {
		t.Fatalf("expected error when CA cert provided with sslmode=disable")
	}
}

func TestSettingsFromEnvPoolMax(t *testing.T) {
	env := map[string]string{
		"PLATFORM_DB_HOST":    "/tmp",
		"PLATFORM_DB_NAME":    "octogee",
		"PLATFORM_DB_USER":    "app",
		"PLATFORM_DB_SSLMODE": "disable",
	}
	for raw, want := range map[string]int32{"": DefaultPoolMax, "1": 1, "1000": 1000} {
		env["PLATFORM_DB_POOL_MAX"] = raw
		settings, err := SettingsFromEnv(env)
		if err != nil {
			t.Fatalf("pool maximum %q: %v", raw, err)
		}
		cfg, err := settings.PoolConfig("go-test")
		if err != nil {
			t.Fatalf("pool maximum %q: %v", raw, err)
		}
		if cfg.MaxConns != want {
			t.Errorf("pool maximum %q: got %d, want %d", raw, cfg.MaxConns, want)
		}
	}
	for _, raw := range []string{"-1", "0", "1001", "2147483648", "4294967297", "9223372036854775808"} {
		env["PLATFORM_DB_POOL_MAX"] = raw
		if _, err := SettingsFromEnv(env); err == nil {
			t.Errorf("accepted invalid PLATFORM_DB_POOL_MAX %q", raw)
		}
	}
	settings := DatabaseSettings{Host: "/tmp", PoolMax: 1001}
	if _, err := settings.PoolConfig("go-test"); err == nil {
		t.Error("accepted an oversized pool from programmatic settings")
	}
}

func TestTranslateWriteErrorAndContention(t *testing.T) {
	pkErr := &pgconn.PgError{Code: "23505", ConstraintName: "users_pkey", TableName: "users"}
	translated := TranslateWriteError(pkErr, RecordKey{Aggregate: "builder", Key: "u1"})
	var already *AlreadyExistsError
	if !errors.As(translated, &already) {
		t.Fatalf("expected AlreadyExistsError, got %T", translated)
	}

	uniqErr := &pgconn.PgError{
		Code:           "23505",
		ConstraintName: "users_slug_idx",
		TableName:      "users",
		Detail:         "Key (slug)=(alice) already exists.",
	}
	translated = TranslateWriteError(uniqErr, RecordKey{Aggregate: "builder", Key: "u2"})
	var dup *DuplicateRecordError
	if !errors.As(translated, &dup) || dup.Value != "alice" || dup.Lookup != "slug" {
		t.Fatalf("expected DuplicateRecordError for slug=alice, got %#v", translated)
	}

	fkErr := &pgconn.PgError{
		Code:   "23503",
		Detail: `Key (gateway_id)=(gw-1) is not present in table "gateways".`,
	}
	translated = TranslateWriteError(fkErr, RecordKey{Aggregate: "gateway-assignment", Key: "gw-1/u1"})
	var missing *MissingRecordError
	if !errors.As(translated, &missing) || missing.Record.Aggregate != "gateway" || missing.Record.Key != "gw-1" {
		t.Fatalf("expected MissingRecordError for gateways/gw-1, got %#v", translated)
	}

	if !IsContention(&pgconn.PgError{Code: "40001"}) || !IsContention(&pgconn.PgError{Code: "40P01"}) {
		t.Fatalf("expected 40001 and 40P01 to be classified as contention")
	}
	if IsContention(&pgconn.PgError{Code: "23505"}) {
		t.Fatalf("did not expect 23505 to be contention")
	}
	timeout := &pgconn.PgError{Code: "55P03"}
	if !IsBusy(fmt.Errorf("write: %w", timeout)) || !IsBusy(&ContentionExhaustedError{Cause: errors.New("connection reset")}) || IsBusy(&pgconn.PgError{Code: "23505"}) || IsContention(timeout) {
		t.Fatal("a lock timeout and exhausted retries are busy, and transactions do not retry a lock timeout")
	}
}

func TestMigrationsEmbeddedCount(t *testing.T) {
	if len(Migrations) != 41 {
		t.Fatalf("expected 41 migrations, got %d", len(Migrations))
	}
	if Migrations[0].Version != 1 || Migrations[len(Migrations)-1].Version != 41 {
		t.Fatalf("unexpected migration version range: %d..%d", Migrations[0].Version, Migrations[len(Migrations)-1].Version)
	}
	schema := parseMigratedTables()
	var hasCascade bool
	for _, fk := range schema.fks["gateway_turn_capability_keys"] {
		if fk.target == "gateways" && fk.onDelete == "CASCADE" {
			hasCascade = true
			break
		}
	}
	if !hasCascade {
		t.Fatalf("gateway_turn_capability_keys must reference gateways with ON DELETE CASCADE, got fks=%+v", schema.fks["gateway_turn_capability_keys"])
	}
}

func TestTransactionTimeoutSQLSkipsRedundantDefaults(t *testing.T) {
	if got := transactionTimeoutSQL(nil, TransactionOptions{}); got == "" {
		t.Fatal("expected SET LOCAL when pool is nil")
	}
	if got := transactionTimeoutSQL(nil, TransactionOptions{LockTimeout: "2s"}); !strings.Contains(got, "lock_timeout = '2s'") {
		t.Fatalf("unexpected override SQL: %q", got)
	}
	cfg, err := (DatabaseSettings{Host: "/tmp", Database: "octogee", User: "app", SSLMode: SSLDisable}).PoolConfig("test")
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if got := transactionTimeoutSQL(pool, TransactionOptions{}); got != "" {
		t.Fatalf("expected empty SQL when pool sets default RuntimeParams, got %q", got)
	}
	if got := transactionTimeoutSQL(pool, TransactionOptions{StatementTimeout: "15s"}); !strings.Contains(got, "statement_timeout = '15s'") {
		t.Fatalf("expected override SQL when option set, got %q", got)
	}
}

func TestAssignmentsWatchSelectKeysUsesUnnest(t *testing.T) {
	src, err := buildWatchSource(WatchRequest{Aggregate: "assignments", Filter: map[string]any{"gatewayId": "gw-1"}})
	if err != nil {
		t.Fatal(err)
	}
	params := &SQLParams{}
	sql := src.SelectKeys([]string{"gw-1/u1", "gw-2/u2", "malformed"}, params)
	if strings.Contains(sql, "|| '/' ||") {
		t.Fatalf("expected index-friendly join instead of string concatenation: %s", sql)
	}
	if !strings.Contains(sql, "JOIN unnest($1::text[], $2::text[]) AS k(gateway_id, uid) USING (gateway_id, uid)") {
		t.Fatalf("unexpected SQL: %s", sql)
	}
	if !strings.Contains(sql, "AND a.gateway_id = $3::text") {
		t.Fatalf("missing qualified gateway filter: %s", sql)
	}
	wantValues := []any{[]string{"gw-1", "gw-2"}, []string{"u1", "u2"}, "gw-1"}
	if !reflect.DeepEqual(params.Values, wantValues) {
		t.Fatalf("params = %#v, want %#v", params.Values, wantValues)
	}
}

type fakeGatewayRevRows struct {
	pgx.Rows
	revs []int64
	idx  int
}

func (r *fakeGatewayRevRows) Close()                        {}
func (r *fakeGatewayRevRows) Err() error                    { return nil }
func (r *fakeGatewayRevRows) CommandTag() pgconn.CommandTag { return pgconn.CommandTag{} }
func (r *fakeGatewayRevRows) FieldDescriptions() []pgconn.FieldDescription {
	return []pgconn.FieldDescription{{Name: "revision"}}
}
func (r *fakeGatewayRevRows) Next() bool {
	if r.idx >= len(r.revs) {
		return false
	}
	r.idx++
	return true
}
func (r *fakeGatewayRevRows) Scan(dest ...any) error { return nil }
func (r *fakeGatewayRevRows) Values() ([]any, error) { return []any{r.revs[r.idx-1]}, nil }
func (r *fakeGatewayRevRows) RawValues() [][]byte    { return nil }
func (r *fakeGatewayRevRows) Conn() *pgx.Conn        { return nil }

type fakeTurnKeySession struct {
	gateways   map[string]int64
	keys       map[string]string
	atomicUsed bool
	forShare   bool
}

func (s *fakeTurnKeySession) SchemaIdent() string { return `"platform"` }
func (s *fakeTurnKeySession) Transactional() bool { return true }
func (s *fakeTurnKeySession) ReadOnly() bool      { return false }
func (s *fakeTurnKeySession) QueryRow(context.Context, string, string, ...any) pgx.Row {
	return nil
}
func (s *fakeTurnKeySession) ExecRaw(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("unexpected ExecRaw")
}
func (s *fakeTurnKeySession) QueryRaw(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("unexpected QueryRaw")
}
func (s *fakeTurnKeySession) Atomically(_ context.Context, _ string, fn func(Session) error) error {
	s.atomicUsed = true
	return fn(s)
}
func (s *fakeTurnKeySession) Query(_ context.Context, _ string, sql string, args ...any) (pgx.Rows, error) {
	if strings.Contains(sql, "FROM $schema.gateways") && strings.Contains(sql, "FOR SHARE") {
		s.forShare = true
		gwID, _ := args[0].(string)
		if rev, ok := s.gateways[gwID]; ok {
			return &fakeGatewayRevRows{revs: []int64{rev}}, nil
		}
		return &fakeGatewayRevRows{}, nil
	}
	return nil, fmt.Errorf("unexpected Query: %s", sql)
}
func (s *fakeTurnKeySession) Exec(_ context.Context, _ string, _ RecordKey, sql string, args ...any) (pgconn.CommandTag, error) {
	if !strings.Contains(sql, "INSERT INTO $schema.gateway_turn_capability_keys") {
		return pgconn.CommandTag{}, fmt.Errorf("unexpected Exec: %s", sql)
	}
	gwID, _ := args[0].(string)
	kid, _ := args[1].(string)
	s.keys[gwID] = kid
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func TestPutTurnCapabilityKeyFencesGatewayRevision(t *testing.T) {
	ctx := t.Context()
	sess := &fakeTurnKeySession{
		gateways: map[string]int64{},
		keys:     map[string]string{},
	}
	repo := &GatewaysRepo{session: sess}

	// Missing expected revision is rejected before touching the database.
	var malformed *MalformedRecordError
	if err := repo.PutTurnCapabilityKey(ctx, "shared-a", "kid-1", "pem-1", 1000, ""); !errors.As(err, &malformed) {
		t.Fatalf("expected MalformedRecordError for empty revision, got %v", err)
	}

	// Publishing for a non-existent gateway returns MissingRecordError.
	var missing *MissingRecordError
	if err := repo.PutTurnCapabilityKey(ctx, "shared-a", "kid-1", "pem-1", 1000, "10"); !errors.As(err, &missing) {
		t.Fatalf("expected MissingRecordError for missing gateway, got %v", err)
	}
	if !sess.atomicUsed || !sess.forShare {
		t.Fatalf("expected atomic SELECT ... FOR SHARE lock, atomic=%v forShare=%v", sess.atomicUsed, sess.forShare)
	}

	// First incarnation (revision 10) publishes its key cleanly.
	sess.gateways["shared-a"] = 10
	if err := repo.PutTurnCapabilityKey(ctx, "shared-a", "kid-old", "pem-old", 1005, "10"); err != nil {
		t.Fatalf("PutTurnCapabilityKey(incarnation 1): %v", err)
	}
	if sess.keys["shared-a"] != "kid-old" {
		t.Fatalf("stored key = %q, want kid-old", sess.keys["shared-a"])
	}

	// Simulate gateway delete (FK cascade removes key) and ID reuse (new revision 25).
	delete(sess.gateways, "shared-a")
	delete(sess.keys, "shared-a")
	sess.gateways["shared-a"] = 25

	// Delayed publication from predecessor incarnation (revision 10) must be rejected.
	var fence *FenceMismatchError
	err := repo.PutTurnCapabilityKey(ctx, "shared-a", "kid-old-delayed", "pem-old", 2001, "10")
	if !errors.As(err, &fence) || fence.Fence != "revision" || fence.Expected != "10" || fence.Actual != "25" {
		t.Fatalf("expected FenceMismatchError(10 vs 25), got %v", err)
	}
	if got := sess.keys["shared-a"]; got != "" {
		t.Fatalf("replacement gateway inherited delayed predecessor key %q", got)
	}

	// Replacement incarnation (revision 25) publishes its own key cleanly.
	if err := repo.PutTurnCapabilityKey(ctx, "shared-a", "kid-new", "pem-new", 2005, "25"); err != nil {
		t.Fatalf("PutTurnCapabilityKey(incarnation 2): %v", err)
	}
	if sess.keys["shared-a"] != "kid-new" {
		t.Fatalf("stored key = %q, want kid-new", sess.keys["shared-a"])
	}
}

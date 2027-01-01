package platformstate

import (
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
	t.Parallel()
	dsnSettings, err := SettingsFromEnv(map[string]string{
		"OCTOGEE_TEST_POSTGRES_DSN": "postgresql://octogee_ci_admin@localhost/octogee_ci?host=%2Ftmp%2Foc-pg-123%2Fsocket",
	})
	if err != nil {
		t.Fatalf("SettingsFromEnv DSN unix socket: %v", err)
	}
	if dsnSettings.Host != "/tmp/oc-pg-123/socket" || dsnSettings.Database != "octogee_ci" || dsnSettings.User != "octogee_ci_admin" || dsnSettings.SSLMode != SSLDisable || dsnSettings.PoolMax != 10 {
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
	t.Parallel()
	if DefaultPoolMax != 10 {
		t.Fatalf("DefaultPoolMax = %d, want 10 so 10 HPA replicas consume <= 100 connections", DefaultPoolMax)
	}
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
	t.Parallel()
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

func TestMigrationVersionsHaveNoGaps(t *testing.T) {
	t.Parallel()
	for i, migration := range Migrations {
		if migration.Version != i+1 {
			t.Fatalf("migration %d has version %d, want %d", i, migration.Version, i+1)
		}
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
	t.Parallel()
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
	t.Parallel()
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

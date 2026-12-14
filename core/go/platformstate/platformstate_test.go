package platformstate

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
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
	for raw, want := range map[string]int32{"": 10, "1": 1, "1000": 1000} {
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
}

func TestMigrationsEmbeddedCount(t *testing.T) {
	if len(Migrations) != 37 {
		t.Fatalf("expected 37 migrations, got %d", len(Migrations))
	}
	if Migrations[0].Version != 1 || Migrations[len(Migrations)-1].Version != 37 {
		t.Fatalf("unexpected migration version range: %d..%d", Migrations[0].Version, Migrations[len(Migrations)-1].Version)
	}
}

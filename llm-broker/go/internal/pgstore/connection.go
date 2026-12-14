package pgstore

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	DefaultPlatformStateSchema = "platform"
	defaultPort                = 5432
	maxPort                    = 65535
	defaultPoolMax             = 10
	connectionTimeout          = 10 * time.Second
	instanceCAPath             = "/etc/octogee/platform-db/ca.crt"
)

type SSLMode string

const (
	SSLDisable    SSLMode = "disable"
	SSLRequire    SSLMode = "require"
	SSLVerifyFull SSLMode = "verify-full"
)

type DatabaseSettings struct {
	Host              string
	Port              int
	Database          string
	User              string
	Password          string
	SSLMode           SSLMode
	CACertificate     string
	TLSServerIdentity string
	instanceCAFile    string
	PoolMax           int32
}

type DBQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func presentEnv(getenv func(string) string, name string) (string, bool) {
	v := getenv(name)
	return v, v != ""
}

func requiredEnv(getenv func(string) string, name string) (string, error) {
	v, ok := presentEnv(getenv, name)
	if !ok {
		return "", fmt.Errorf("%s is required for the PostgreSQL platform state store", name)
	}
	return v, nil
}

func positiveIntEnv(getenv func(string) string, name string, fallback int, maximum int) (int, error) {
	v, ok := presentEnv(getenv, name)
	if !ok {
		return fallback, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > maximum {
		return 0, fmt.Errorf("%s must be an integer from 1 to %d, got %q", name, maximum, v)
	}
	return n, nil
}

func sslModeFromEnv(getenv func(string) string) (SSLMode, error) {
	v, err := requiredEnv(getenv, "PLATFORM_DB_SSLMODE")
	if err != nil {
		return "", err
	}
	switch SSLMode(v) {
	case SSLDisable, SSLRequire, SSLVerifyFull:
		return SSLMode(v), nil
	default:
		return "", fmt.Errorf("PLATFORM_DB_SSLMODE must be one of disable, require, verify-full, got %q", v)
	}
}

func DatabaseSettingsFromEnvironment(getenv func(string) string) (DatabaseSettings, error) {
	host, err := requiredEnv(getenv, "PLATFORM_DB_HOST")
	if err != nil {
		return DatabaseSettings{}, err
	}
	sslMode, err := sslModeFromEnv(getenv)
	if err != nil {
		return DatabaseSettings{}, err
	}
	caCert, hasCA := presentEnv(getenv, "PLATFORM_DB_CA_CERT")
	tlsIdentity, hasIdentity := presentEnv(getenv, "PLATFORM_DB_TLS_SERVER_IDENTITY")
	instanceCA := getenv("LLM_BROKER_PLATFORM_DB_CA_FILE")
	if instanceCA != "" {
		ip, parseErr := netip.ParseAddr(host)
		if instanceCA != instanceCAPath || sslMode != SSLRequire || hasCA || hasIdentity || parseErr != nil || ip.Zone() != "" {
			return DatabaseSettings{}, fmt.Errorf("broker instance CA requires the fixed CA mount, an IP host and sslmode=require without other TLS overrides")
		}
	}
	if hasCA && sslMode != SSLVerifyFull {
		return DatabaseSettings{}, fmt.Errorf("PLATFORM_DB_CA_CERT only applies with PLATFORM_DB_SSLMODE=verify-full, got %s", sslMode)
	}
	if hasIdentity {
		if sslMode != SSLVerifyFull {
			return DatabaseSettings{}, fmt.Errorf("PLATFORM_DB_TLS_SERVER_IDENTITY requires verify-full and an IP address in PLATFORM_DB_HOST")
		}
		if _, parseErr := netip.ParseAddr(host); parseErr != nil {
			return DatabaseSettings{}, fmt.Errorf("PLATFORM_DB_TLS_SERVER_IDENTITY requires verify-full and an IP address in PLATFORM_DB_HOST")
		}
	}
	port, err := positiveIntEnv(getenv, "PLATFORM_DB_PORT", defaultPort, maxPort)
	if err != nil {
		return DatabaseSettings{}, err
	}
	database, err := requiredEnv(getenv, "PLATFORM_DB_NAME")
	if err != nil {
		return DatabaseSettings{}, err
	}
	user, err := requiredEnv(getenv, "PLATFORM_DB_USER")
	if err != nil {
		return DatabaseSettings{}, err
	}
	password, err := requiredEnv(getenv, "PLATFORM_DB_PASSWORD")
	if err != nil {
		return DatabaseSettings{}, err
	}
	poolMax, err := positiveIntEnv(getenv, "PLATFORM_DB_POOL_MAX", defaultPoolMax, 1<<30)
	if err != nil {
		return DatabaseSettings{}, err
	}
	if poolMax < 1 || poolMax > 1<<30 {
		return DatabaseSettings{}, fmt.Errorf("invalid database pool size")
	}
	return DatabaseSettings{
		Host:              host,
		Port:              port,
		Database:          database,
		User:              user,
		Password:          password,
		SSLMode:           sslMode,
		CACertificate:     caCert,
		TLSServerIdentity: tlsIdentity,
		instanceCAFile:    instanceCA,
		PoolMax:           int32(poolMax),
	}, nil
}

func buildTLSConfig(settings DatabaseSettings) (*tls.Config, error) {
	switch settings.SSLMode {
	case SSLDisable:
		return nil, nil
	case SSLRequire:
		return &tls.Config{
			ServerName: settings.Host,
			MinVersion: tls.VersionTLS12,
		}, nil
	case SSLVerifyFull:
		identity := settings.TLSServerIdentity
		if identity == "" {
			identity = settings.Host
		}
		cfg := &tls.Config{
			ServerName: identity,
			MinVersion: tls.VersionTLS12,
		}
		if settings.CACertificate != "" {
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM([]byte(settings.CACertificate)) {
				return nil, fmt.Errorf("invalid PLATFORM_DB_CA_CERT PEM")
			}
			cfg.RootCAs = pool
		}
		return cfg, nil
	default:
		return nil, fmt.Errorf("unsupported ssl mode: %s", settings.SSLMode)
	}
}

func NewPool(ctx context.Context, settings DatabaseSettings, applicationName string) (*pgxpool.Pool, error) {
	if settings.Port < 1 || settings.Port > maxPort {
		return nil, fmt.Errorf("invalid database port")
	}
	// Some managed databases issue certificates without DNS or IP SANs.
	// In this opt-in case the dedicated instance CA is the trust boundary.
	// Use pgx's native chain verifier and never fall back to system roots.
	dsn := ""
	if settings.instanceCAFile != "" {
		u := url.URL{Scheme: "postgresql", Host: net.JoinHostPort(settings.Host, strconv.Itoa(settings.Port)), RawQuery: url.Values{
			"sslmode": {"verify-ca"}, "sslrootcert": {settings.instanceCAFile},
		}.Encode()}
		dsn = u.String()
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	if settings.instanceCAFile != "" {
		tlsCfg := cfg.ConnConfig.TLSConfig
		if tlsCfg == nil || tlsCfg.RootCAs == nil || len(tlsCfg.RootCAs.Subjects()) != 1 || tlsCfg.VerifyPeerCertificate == nil {
			return nil, fmt.Errorf("broker requires a single dedicated database CA and pgx chain verification")
		}
		tlsCfg.MinVersion = tls.VersionTLS12
	} else {
		cfg.ConnConfig.TLSConfig, err = buildTLSConfig(settings)
		if err != nil {
			return nil, err
		}
	}
	cfg.ConnConfig.Host = settings.Host
	cfg.ConnConfig.Port = uint16(settings.Port)
	cfg.ConnConfig.Fallbacks = nil
	cfg.ConnConfig.Database = settings.Database
	cfg.ConnConfig.User = settings.User
	cfg.ConnConfig.Password = settings.Password
	cfg.ConnConfig.ConnectTimeout = connectionTimeout
	cfg.ConnConfig.RuntimeParams["application_name"] = applicationName
	cfg.ConnConfig.RuntimeParams["lock_timeout"] = "5000"
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = "60000"
	cfg.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = "30000"
	cfg.MaxConns = settings.PoolMax
	return pgxpool.NewWithConfig(ctx, cfg)
}

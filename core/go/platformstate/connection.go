package platformstate

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	DefaultSchema            = "platform"
	DefaultPort              = 5432
	MaxPort                  = 65535
	DefaultPoolMax           = 25
	maxPoolConnections       = 1000
	connectTimeout           = 10 * time.Second
	lockTimeoutMs            = "5000"
	statementTimeoutMs       = "60000"
	idleInTxSessionTimeoutMs = "30000"
)

type SSLMode string

const (
	SSLDisable    SSLMode = "disable"
	SSLRequire    SSLMode = "require"
	SSLVerifyCA   SSLMode = "verify-ca"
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
	PoolMax           int
	RawDSN            string
}

func isValidSSLMode(mode SSLMode) bool {
	switch mode {
	case SSLDisable, SSLRequire, SSLVerifyCA, SSLVerifyFull:
		return true
	default:
		return false
	}
}

func SettingsFromOS() (DatabaseSettings, error) {
	return SettingsFromEnv(nil)
}

func SettingsFromEnv(env map[string]string) (DatabaseSettings, error) {
	getenv := os.Getenv
	if env != nil {
		getenv = func(k string) string { return env[k] }
	}

	if dsn := strings.TrimSpace(getenv("OCTOGEE_TEST_POSTGRES_DSN")); dsn != "" {
		return settingsFromDSN(dsn, getenv)
	}

	host := getenv("PLATFORM_DB_HOST")
	if host == "" {
		return DatabaseSettings{}, errors.New("PLATFORM_DB_HOST is required for the PostgreSQL platform state store")
	}
	sslRaw := getenv("PLATFORM_DB_SSLMODE")
	if sslRaw == "" {
		return DatabaseSettings{}, errors.New("PLATFORM_DB_SSLMODE is required for the PostgreSQL platform state store")
	}
	sslMode := SSLMode(sslRaw)
	if !isValidSSLMode(sslMode) {
		return DatabaseSettings{}, fmt.Errorf("PLATFORM_DB_SSLMODE must be one of disable, require, verify-ca, verify-full, got %q", sslRaw)
	}
	caCert := getenv("PLATFORM_DB_CA_CERT")
	tlsIdentity := getenv("PLATFORM_DB_TLS_SERVER_IDENTITY")
	if caCert != "" && sslMode != SSLVerifyFull && sslMode != SSLVerifyCA {
		return DatabaseSettings{}, fmt.Errorf("PLATFORM_DB_CA_CERT only applies with PLATFORM_DB_SSLMODE=verify-ca or verify-full, got %s", sslMode)
	}
	if tlsIdentity != "" && (sslMode != SSLVerifyFull || net.ParseIP(host) == nil) {
		return DatabaseSettings{}, errors.New("PLATFORM_DB_TLS_SERVER_IDENTITY requires verify-full and an IP address in PLATFORM_DB_HOST")
	}
	dbName := getenv("PLATFORM_DB_NAME")
	if dbName == "" {
		return DatabaseSettings{}, errors.New("PLATFORM_DB_NAME is required for the PostgreSQL platform state store")
	}
	user := getenv("PLATFORM_DB_USER")
	if user == "" {
		return DatabaseSettings{}, errors.New("PLATFORM_DB_USER is required for the PostgreSQL platform state store")
	}
	password := getenv("PLATFORM_DB_PASSWORD")
	if password == "" && !strings.HasPrefix(host, "/") {
		return DatabaseSettings{}, errors.New("PLATFORM_DB_PASSWORD is required for the PostgreSQL platform state store")
	}

	port := DefaultPort
	if portRaw := getenv("PLATFORM_DB_PORT"); portRaw != "" {
		p, err := strconv.Atoi(portRaw)
		if err != nil || p < 1 || p > MaxPort {
			return DatabaseSettings{}, fmt.Errorf("PLATFORM_DB_PORT must be an integer from 1 to %d, got %q", MaxPort, portRaw)
		}
		port = p
	}
	poolMax := DefaultPoolMax
	if maxRaw := getenv("PLATFORM_DB_POOL_MAX"); maxRaw != "" {
		m, err := strconv.Atoi(maxRaw)
		if err != nil || m < 1 || m > maxPoolConnections {
			return DatabaseSettings{}, fmt.Errorf("PLATFORM_DB_POOL_MAX must be an integer from 1 to %d, got %q", maxPoolConnections, maxRaw)
		}
		poolMax = m
	}

	return DatabaseSettings{
		Host:              host,
		Port:              port,
		Database:          dbName,
		User:              user,
		Password:          password,
		SSLMode:           sslMode,
		CACertificate:     caCert,
		TLSServerIdentity: tlsIdentity,
		PoolMax:           poolMax,
	}, nil
}

func settingsFromDSN(dsn string, getenv func(string) string) (DatabaseSettings, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return DatabaseSettings{}, fmt.Errorf("parse postgres DSN: %w", err)
	}
	q := u.Query()
	host := q.Get("host")
	if host == "" {
		host = u.Hostname()
	}
	if host == "" {
		host = "localhost"
	}
	port := DefaultPort
	if pStr := u.Port(); pStr != "" {
		if p, err := strconv.Atoi(pStr); err == nil && p > 0 && p <= MaxPort {
			port = p
		}
	}
	dbName := strings.TrimPrefix(u.Path, "/")
	if dbName == "" {
		dbName = getenv("PLATFORM_DB_NAME")
	}
	user := ""
	password := ""
	if u.User != nil {
		user = u.User.Username()
		password, _ = u.User.Password()
	}
	sslMode := SSLMode(q.Get("sslmode"))
	if sslMode == "" {
		if strings.HasPrefix(host, "/") {
			sslMode = SSLDisable
		} else {
			sslMode = SSLRequire
		}
	}
	if !isValidSSLMode(sslMode) {
		return DatabaseSettings{}, fmt.Errorf("invalid sslmode %q in DSN", sslMode)
	}
	return DatabaseSettings{
		Host:              host,
		Port:              port,
		Database:          dbName,
		User:              user,
		Password:          password,
		SSLMode:           sslMode,
		CACertificate:     getenv("PLATFORM_DB_CA_CERT"),
		TLSServerIdentity: getenv("PLATFORM_DB_TLS_SERVER_IDENTITY"),
		PoolMax:           DefaultPoolMax,
		RawDSN:            dsn,
	}, nil
}

func buildTLSConfig(s DatabaseSettings) (*tls.Config, error) {
	if strings.HasPrefix(s.Host, "/") || s.SSLMode == SSLDisable {
		return nil, nil
	}
	switch s.SSLMode {
	case SSLRequire:
		return &tls.Config{
			InsecureSkipVerify: true,
			MinVersion:         tls.VersionTLS12,
		}, nil
	case SSLVerifyCA, SSLVerifyFull:
		var rootCAs *x509.CertPool
		if s.CACertificate != "" {
			rootCAs = x509.NewCertPool()
			if !rootCAs.AppendCertsFromPEM([]byte(s.CACertificate)) {
				return nil, errors.New("PLATFORM_DB_CA_CERT contains no valid PEM certificates")
			}
		}
		if s.SSLMode == SSLVerifyCA {
			return &tls.Config{
				InsecureSkipVerify: true,
				MinVersion:         tls.VersionTLS12,
				VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
					if len(rawCerts) == 0 {
						return errors.New("server presented no TLS certificates")
					}
					certs := make([]*x509.Certificate, 0, len(rawCerts))
					for _, raw := range rawCerts {
						c, err := x509.ParseCertificate(raw)
						if err != nil {
							return err
						}
						certs = append(certs, c)
					}
					intermediates := x509.NewCertPool()
					for _, c := range certs[1:] {
						intermediates.AddCert(c)
					}
					_, err := certs[0].Verify(x509.VerifyOptions{
						Roots:         rootCAs,
						Intermediates: intermediates,
					})
					return err
				},
			}, nil
		}
		serverName := s.TLSServerIdentity
		if serverName == "" {
			serverName = s.Host
		}
		return &tls.Config{
			RootCAs:    rootCAs,
			ServerName: serverName,
			MinVersion: tls.VersionTLS12,
		}, nil
	default:
		return nil, fmt.Errorf("unsupported sslmode %q", s.SSLMode)
	}
}

func (s DatabaseSettings) PoolConfig(applicationName string) (*pgxpool.Config, error) {
	var cfg *pgxpool.Config
	var err error
	if s.RawDSN != "" {
		cfg, err = pgxpool.ParseConfig(s.RawDSN)
		if err != nil {
			return nil, fmt.Errorf("parse pool DSN: %w", err)
		}
	} else {
		cfg, err = pgxpool.ParseConfig("")
		if err != nil {
			return nil, err
		}
		cfg.ConnConfig.Host = s.Host
		port := s.Port
		if port <= 0 {
			port = DefaultPort
		}
		cfg.ConnConfig.Port = uint16(port)
		cfg.ConnConfig.Database = s.Database
		cfg.ConnConfig.User = s.User
		cfg.ConnConfig.Password = s.Password
		// pgx derives these from its default host, without TLS.
		cfg.ConnConfig.Fallbacks = nil
	}

	if strings.HasPrefix(s.Host, "/") {
		cfg.ConnConfig.Host = s.Host
		if s.Port > 0 {
			cfg.ConnConfig.Port = uint16(s.Port)
		}
		cfg.ConnConfig.TLSConfig = nil
	} else {
		tlsCfg, err := buildTLSConfig(s)
		if err != nil {
			return nil, err
		}
		cfg.ConnConfig.TLSConfig = tlsCfg
	}

	if s.PoolMax > maxPoolConnections {
		return nil, fmt.Errorf("pool maximum must not exceed %d, got %d", maxPoolConnections, s.PoolMax)
	}
	if s.PoolMax > 0 {
		cfg.MaxConns = int32(s.PoolMax)
	}
	cfg.ConnConfig.ConnectTimeout = connectTimeout
	if cfg.ConnConfig.RuntimeParams == nil {
		cfg.ConnConfig.RuntimeParams = map[string]string{}
	}
	if applicationName != "" {
		cfg.ConnConfig.RuntimeParams["application_name"] = applicationName
	}
	cfg.ConnConfig.RuntimeParams["lock_timeout"] = lockTimeoutMs
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = statementTimeoutMs
	cfg.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = idleInTxSessionTimeoutMs
	return cfg, nil
}

func NewPool(ctx context.Context, settings DatabaseSettings, applicationName string) (*pgxpool.Pool, error) {
	cfg, err := settings.PoolConfig(applicationName)
	if err != nil {
		return nil, err
	}
	return pgxpool.NewWithConfig(ctx, cfg)
}

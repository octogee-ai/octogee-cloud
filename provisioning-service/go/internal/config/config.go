package config

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	FakeHostAdaptersConsent = "for-tests-only"
	inClusterReviewerToken  = "/var/run/secrets/kubernetes-api/token"
	inClusterReviewerCA     = "/var/run/secrets/kubernetes-api/ca.crt"
	dbEnvPrefix             = "PROVISIONING_DB_"
)

var (
	schemaPattern = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)
	digitsPattern = regexp.MustCompile(`^\d+$`)
)

type DatabaseSSLMode string

const (
	SSLModeDisable    DatabaseSSLMode = "disable"
	SSLModeRequire    DatabaseSSLMode = "require"
	SSLModeVerifyCA   DatabaseSSLMode = "verify-ca"
	SSLModeVerifyFull DatabaseSSLMode = "verify-full"
)

type DatabaseSettings struct {
	Host              string
	Port              int
	Database          string
	User              string
	Password          string
	SSLMode           DatabaseSSLMode
	CACertificate     string
	TLSServerIdentity string
	PoolMax           int
}

type CallerLimits struct {
	RequestsPerMinute int
	ConcurrentWaits   int
}

type RealHostSettings struct {
	ChatHostURL           string
	ChatHostAdminToken    string
	ChatHostAdminUserID   string
	ChatControlCommandURL string
	GitHostURL            string
	GitHostAdminToken     string
}

type FakeGitKey struct {
	PublicKey string  `json:"publicKey"`
	Holder    *string `json:"holder"`
}

type HostAdapterConfig struct {
	Kind    string
	DelayMs int
	GitKeys map[string][]FakeGitKey
	Real    RealHostSettings
}

type ServiceConfig struct {
	Port                   int
	Database               DatabaseSettings
	DatabaseSchema         string
	CallerNamespace        string
	CallerRoles            map[string][]string
	TokenReviewURL         string
	TokenReviewTokenFile   string
	TokenReviewCAFile      string
	CredentialKey          []byte
	Hosts                  HostAdapterConfig
	ReplicaID              string
	Limits                 CallerLimits
	ChangeRetentionSeconds int
}

type CallerServiceAccounts struct {
	FleetController string
	PlatformAPI     string
}

func CallerRoleTable(accounts CallerServiceAccounts) (map[string][]string, error) {
	if accounts.FleetController == accounts.PlatformAPI {
		return nil, fmt.Errorf("PROVISIONING_FLEET_CONTROLLER_SERVICE_ACCOUNT and PROVISIONING_PLATFORM_API_SERVICE_ACCOUNT must name different service accounts")
	}
	return map[string][]string{
		accounts.FleetController: {"writer", "key-retirer", "credential-reader"},
		accounts.PlatformAPI:     {"key-writer", "reader", "credential-reader"},
	}, nil
}

func present(getenv func(string) string, name string) (string, bool) {
	value := getenv(name)
	if value == "" {
		return "", false
	}
	return value, true
}

func requiredTrimmed(getenv func(string) string, name string) (string, error) {
	value := strings.TrimSpace(getenv(name))
	if value == "" {
		return "", fmt.Errorf("%s is required", name)
	}
	return value, nil
}

func optionalTrimmed(getenv func(string) string, name string) string {
	return strings.TrimSpace(getenv(name))
}

func parseHTTPURL(getenv func(string) string, name string) (string, error) {
	value, err := requiredTrimmed(getenv, name)
	if err != nil {
		return "", err
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Host == "" {
		return "", fmt.Errorf("%s must be a URL", name)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("%s must be an http or https URL", name)
	}
	return strings.TrimRight(value, "/"), nil
}

func wholeNumber(getenv func(string) string, name string, fallback int, min int) (int, error) {
	text := optionalTrimmed(getenv, name)
	if text == "" {
		return fallback, nil
	}
	if !digitsPattern.MatchString(text) {
		return 0, fmt.Errorf("%s must be a whole number of at least %d", name, min)
	}
	parsed, err := strconv.Atoi(text)
	if err != nil || parsed < min {
		return 0, fmt.Errorf("%s must be a whole number of at least %d", name, min)
	}
	return parsed, nil
}

func positiveInteger(getenv func(string) string, name string, fallback int) (int, error) {
	return wholeNumber(getenv, name, fallback, 1)
}

func dbPositiveInteger(getenv func(string) string, name string, fallback int, maximum int) (int, error) {
	full := dbEnvPrefix + name
	value, ok := present(getenv, full)
	if !ok {
		return fallback, nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed < 1 || parsed > maximum {
		return 0, fmt.Errorf("%s must be an integer from 1 to %d, got %q", full, maximum, value)
	}
	return parsed, nil
}

func DatabaseSettingsFromEnvironment(getenv func(string) string) (DatabaseSettings, error) {
	req := func(name string) (string, error) {
		full := dbEnvPrefix + name
		value, ok := present(getenv, full)
		if !ok {
			return "", fmt.Errorf("%s is required", full)
		}
		return value, nil
	}

	host, err := req("HOST")
	if err != nil {
		return DatabaseSettings{}, err
	}
	modeStr, err := req("SSLMODE")
	if err != nil {
		return DatabaseSettings{}, err
	}
	sslMode := DatabaseSSLMode(modeStr)
	switch sslMode {
	case SSLModeDisable, SSLModeRequire, SSLModeVerifyCA, SSLModeVerifyFull:
	default:
		return DatabaseSettings{}, fmt.Errorf("%sSSLMODE must be one of disable, require, verify-ca, verify-full, got %q", dbEnvPrefix, modeStr)
	}

	caCert, hasCA := present(getenv, dbEnvPrefix+"CA_CERT")
	tlsIdentity, hasIdentity := present(getenv, dbEnvPrefix+"TLS_SERVER_IDENTITY")
	if hasCA && sslMode != SSLModeVerifyFull && sslMode != SSLModeVerifyCA {
		return DatabaseSettings{}, fmt.Errorf("%sCA_CERT only applies with %sSSLMODE=verify-full or verify-ca, got %s", dbEnvPrefix, dbEnvPrefix, sslMode)
	}
	if hasIdentity && (sslMode != SSLModeVerifyFull || net.ParseIP(host) == nil) {
		return DatabaseSettings{}, fmt.Errorf("%sTLS_SERVER_IDENTITY requires verify-full and an IP address in %sHOST", dbEnvPrefix, dbEnvPrefix)
	}

	port, err := dbPositiveInteger(getenv, "PORT", 5432, 65535)
	if err != nil {
		return DatabaseSettings{}, err
	}
	database, err := req("NAME")
	if err != nil {
		return DatabaseSettings{}, err
	}
	user, err := req("USER")
	if err != nil {
		return DatabaseSettings{}, err
	}
	password, err := req("PASSWORD")
	if err != nil {
		return DatabaseSettings{}, err
	}
	poolMax, err := dbPositiveInteger(getenv, "POOL_MAX", 10, 1000)
	if err != nil {
		return DatabaseSettings{}, err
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
		PoolMax:           poolMax,
	}, nil
}

func (s DatabaseSettings) TLSConfig() (*tls.Config, error) {
	switch s.SSLMode {
	case SSLModeDisable:
		return nil, nil
	case SSLModeRequire:
		return &tls.Config{
			InsecureSkipVerify: true,
			MinVersion:         tls.VersionTLS12,
		}, nil
	case SSLModeVerifyCA:
		roots, err := rootCAPool(s.CACertificate)
		if err != nil {
			return nil, err
		}
		return &tls.Config{
			InsecureSkipVerify: true,
			MinVersion:         tls.VersionTLS12,
			VerifyConnection: func(cs tls.ConnectionState) error {
				if len(cs.PeerCertificates) == 0 {
					return fmt.Errorf("server presented no TLS certificates")
				}
				intermediates := x509.NewCertPool()
				for _, cert := range cs.PeerCertificates[1:] {
					intermediates.AddCert(cert)
				}
				_, verifyErr := cs.PeerCertificates[0].Verify(x509.VerifyOptions{
					Roots:         roots,
					Intermediates: intermediates,
				})
				return verifyErr
			},
		}, nil
	case SSLModeVerifyFull:
		roots, err := rootCAPool(s.CACertificate)
		if err != nil {
			return nil, err
		}
		identity := s.Host
		if s.TLSServerIdentity != "" {
			identity = s.TLSServerIdentity
		}
		return &tls.Config{
			RootCAs:    roots,
			ServerName: identity,
			MinVersion: tls.VersionTLS12,
		}, nil
	default:
		return nil, fmt.Errorf("unsupported SSL mode: %s", s.SSLMode)
	}
}

func rootCAPool(pemCert string) (*x509.CertPool, error) {
	if pemCert == "" {
		return nil, nil
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(pemCert)) {
		return nil, fmt.Errorf("%sCA_CERT does not contain a valid PEM certificate", dbEnvPrefix)
	}
	return pool, nil
}

func (s DatabaseSettings) BuildPgxPoolConfig(appName string) (*pgxpool.Config, error) {
	cfg, err := pgxpool.ParseConfig("")
	if err != nil {
		return nil, err
	}
	cfg.ConnConfig.Host = s.Host
	cfg.ConnConfig.Port = uint16(s.Port)
	cfg.ConnConfig.Database = s.Database
	cfg.ConnConfig.User = s.User
	cfg.ConnConfig.Password = s.Password
	// pgx derives these from its default host, without TLS.
	cfg.ConnConfig.Fallbacks = nil
	cfg.ConnConfig.ConnectTimeout = 10 * time.Second
	if cfg.ConnConfig.RuntimeParams == nil {
		cfg.ConnConfig.RuntimeParams = make(map[string]string)
	}
	cfg.ConnConfig.RuntimeParams["application_name"] = appName
	cfg.ConnConfig.RuntimeParams["lock_timeout"] = "5000"
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = "60000"
	cfg.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = "30000"

	tlsCfg, err := s.TLSConfig()
	if err != nil {
		return nil, err
	}
	cfg.ConnConfig.TLSConfig = tlsCfg
	if strings.HasPrefix(s.Host, "/") {
		cfg.ConnConfig.TLSConfig = nil
	}
	cfg.MaxConns = int32(s.PoolMax)
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	cfg.ConnConfig.DialFunc = dialer.DialContext
	return cfg, nil
}

func parseFakeGitKeys(getenv func(string) string) (map[string][]FakeGitKey, error) {
	raw := optionalTrimmed(getenv, "PROVISIONING_FAKE_GIT_KEYS")
	if raw == "" {
		return map[string][]FakeGitKey{}, nil
	}
	var parsed map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil || parsed == nil {
		return nil, fmt.Errorf("PROVISIONING_FAKE_GIT_KEYS must be JSON")
	}
	out := make(map[string][]FakeGitKey, len(parsed))
	for owner, rawList := range parsed {
		var items []map[string]json.RawMessage
		if err := json.Unmarshal(rawList, &items); err != nil || items == nil {
			return nil, fmt.Errorf("PROVISIONING_FAKE_GIT_KEYS must map each git owner to a list of { publicKey, holder }")
		}
		keys := make([]FakeGitKey, 0, len(items))
		for _, item := range items {
			rawPub, hasPub := item["publicKey"]
			rawHolder, hasHolder := item["holder"]
			if !hasPub || !hasHolder {
				return nil, fmt.Errorf("PROVISIONING_FAKE_GIT_KEYS must map each git owner to a list of { publicKey, holder }")
			}
			var pub string
			if err := json.Unmarshal(rawPub, &pub); err != nil {
				return nil, fmt.Errorf("PROVISIONING_FAKE_GIT_KEYS must map each git owner to a list of { publicKey, holder }")
			}
			var holder *string
			if string(rawHolder) != "null" {
				var h string
				if err := json.Unmarshal(rawHolder, &h); err != nil {
					return nil, fmt.Errorf("PROVISIONING_FAKE_GIT_KEYS must map each git owner to a list of { publicKey, holder }")
				}
				holder = &h
			}
			keys = append(keys, FakeGitKey{PublicKey: pub, Holder: holder})
		}
		out[owner] = keys
	}
	return out, nil
}

func parseHostAdapters(getenv func(string) string) (HostAdapterConfig, error) {
	kind, err := requiredTrimmed(getenv, "PROVISIONING_HOST_ADAPTERS")
	if err != nil {
		return HostAdapterConfig{}, err
	}
	if kind == "fake" {
		if optionalTrimmed(getenv, "PROVISIONING_ALLOW_FAKE_HOST_ADAPTERS") != FakeHostAdaptersConsent {
			return HostAdapterConfig{}, fmt.Errorf("PROVISIONING_HOST_ADAPTERS=fake is for tests only; it also needs PROVISIONING_ALLOW_FAKE_HOST_ADAPTERS=%s", FakeHostAdaptersConsent)
		}
		delayMs, err := wholeNumber(getenv, "PROVISIONING_FAKE_HOST_DELAY_MS", 0, 0)
		if err != nil {
			return HostAdapterConfig{}, err
		}
		gitKeys, err := parseFakeGitKeys(getenv)
		if err != nil {
			return HostAdapterConfig{}, err
		}
		return HostAdapterConfig{
			Kind:    "fake",
			DelayMs: delayMs,
			GitKeys: gitKeys,
		}, nil
	}
	if kind != "real" {
		return HostAdapterConfig{}, fmt.Errorf("PROVISIONING_HOST_ADAPTERS must be \"real\" or \"fake\", not %q", kind)
	}
	chatHostURL, err := parseHTTPURL(getenv, "PROVISIONING_CHAT_HOST_URL")
	if err != nil {
		return HostAdapterConfig{}, err
	}
	chatAdminToken, err := requiredTrimmed(getenv, "PROVISIONING_CHAT_HOST_ADMIN_TOKEN")
	if err != nil {
		return HostAdapterConfig{}, err
	}
	chatAdminUserID := optionalTrimmed(getenv, "PROVISIONING_CHAT_HOST_ADMIN_USER_ID")
	controlCommandURL, err := parseHTTPURL(getenv, "PROVISIONING_CHAT_CONTROL_COMMAND_URL")
	if err != nil {
		return HostAdapterConfig{}, err
	}
	gitHostURL, err := parseHTTPURL(getenv, "PROVISIONING_GIT_HOST_URL")
	if err != nil {
		return HostAdapterConfig{}, err
	}
	gitAdminToken, err := requiredTrimmed(getenv, "PROVISIONING_GIT_HOST_ADMIN_TOKEN")
	if err != nil {
		return HostAdapterConfig{}, err
	}
	return HostAdapterConfig{
		Kind: "real",
		Real: RealHostSettings{
			ChatHostURL:           chatHostURL,
			ChatHostAdminToken:    chatAdminToken,
			ChatHostAdminUserID:   chatAdminUserID,
			ChatControlCommandURL: controlCommandURL,
			GitHostURL:            gitHostURL,
			GitHostAdminToken:     gitAdminToken,
		},
	}, nil
}

func LoadConfig(getenv func(string) string) (ServiceConfig, error) {
	portText, ok := present(getenv, "PROVISIONING_PORT")
	port := 8080
	if ok {
		parsed, err := strconv.Atoi(portText)
		if err != nil || parsed < 0 || parsed > 65535 {
			return ServiceConfig{}, fmt.Errorf("PROVISIONING_PORT must be a port number")
		}
		port = parsed
	}

	schema := optionalTrimmed(getenv, "PROVISIONING_DATABASE_SCHEMA")
	if schema == "" {
		schema = "provisioning_service"
	}
	if !schemaPattern.MatchString(schema) {
		return ServiceConfig{}, fmt.Errorf("PROVISIONING_DATABASE_SCHEMA must be a lower-case identifier")
	}

	rawKey, err := requiredTrimmed(getenv, "PROVISIONING_CREDENTIAL_KEY")
	if err != nil {
		return ServiceConfig{}, err
	}
	credKey, err := base64.StdEncoding.DecodeString(rawKey)
	if err != nil || len(credKey) != 32 {
		return ServiceConfig{}, fmt.Errorf("PROVISIONING_CREDENTIAL_KEY must be 32 bytes, base64 encoded")
	}

	tokenReviewURL := optionalTrimmed(getenv, "PROVISIONING_TOKEN_REVIEW_URL")
	if tokenReviewURL == "" {
		k8sHost, err := requiredTrimmed(getenv, "KUBERNETES_SERVICE_HOST")
		if err != nil {
			return ServiceConfig{}, err
		}
		k8sPort := optionalTrimmed(getenv, "KUBERNETES_SERVICE_PORT_HTTPS")
		if k8sPort == "" {
			k8sPort = "443"
		}
		tokenReviewURL = fmt.Sprintf("https://%s:%s/apis/authentication.k8s.io/v1/tokenreviews", k8sHost, k8sPort)
	}

	tokenReviewCAFile := optionalTrimmed(getenv, "PROVISIONING_TOKEN_REVIEW_CA_FILE")
	if tokenReviewCAFile == "" && strings.HasPrefix(tokenReviewURL, "https:") {
		tokenReviewCAFile = inClusterReviewerCA
	}
	tokenReviewTokenFile := optionalTrimmed(getenv, "PROVISIONING_TOKEN_REVIEW_TOKEN_FILE")
	if tokenReviewTokenFile == "" {
		tokenReviewTokenFile = inClusterReviewerToken
	}

	dbSettings, err := DatabaseSettingsFromEnvironment(getenv)
	if err != nil {
		return ServiceConfig{}, err
	}

	callerNamespace, err := requiredTrimmed(getenv, "PROVISIONING_CALLER_NAMESPACE")
	if err != nil {
		return ServiceConfig{}, err
	}
	fcSA, err := requiredTrimmed(getenv, "PROVISIONING_FLEET_CONTROLLER_SERVICE_ACCOUNT")
	if err != nil {
		return ServiceConfig{}, err
	}
	apiSA, err := requiredTrimmed(getenv, "PROVISIONING_PLATFORM_API_SERVICE_ACCOUNT")
	if err != nil {
		return ServiceConfig{}, err
	}
	callerRoles, err := CallerRoleTable(CallerServiceAccounts{
		FleetController: fcSA,
		PlatformAPI:     apiSA,
	})
	if err != nil {
		return ServiceConfig{}, err
	}

	hosts, err := parseHostAdapters(getenv)
	if err != nil {
		return ServiceConfig{}, err
	}

	replicaID := optionalTrimmed(getenv, "HOSTNAME")
	if replicaID == "" {
		replicaID = fmt.Sprintf("replica-%d", os.Getpid())
	}

	rpm, err := positiveInteger(getenv, "PROVISIONING_CALLER_REQUESTS_PER_MINUTE", 3000)
	if err != nil {
		return ServiceConfig{}, err
	}
	waits, err := positiveInteger(getenv, "PROVISIONING_CALLER_CONCURRENT_WAITS", 100)
	if err != nil {
		return ServiceConfig{}, err
	}
	retention, err := positiveInteger(getenv, "PROVISIONING_CHANGE_RETENTION_SECONDS", 86400)
	if err != nil {
		return ServiceConfig{}, err
	}

	return ServiceConfig{
		Port:                 port,
		Database:             dbSettings,
		DatabaseSchema:       schema,
		CallerNamespace:      callerNamespace,
		CallerRoles:          callerRoles,
		TokenReviewURL:       tokenReviewURL,
		TokenReviewTokenFile: tokenReviewTokenFile,
		TokenReviewCAFile:    tokenReviewCAFile,
		CredentialKey:        credKey,
		Hosts:                hosts,
		ReplicaID:            replicaID,
		Limits: CallerLimits{
			RequestsPerMinute: rpm,
			ConcurrentWaits:   waits,
		},
		ChangeRetentionSeconds: retention,
	}, nil
}

package config

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"
)

func baseEnv() map[string]string {
	key := make([]byte, 32)
	for i := range key {
		key[i] = 7
	}
	return map[string]string{
		"PROVISIONING_DB_HOST":                          "10.1.2.3",
		"PROVISIONING_DB_NAME":                          "provisioning",
		"PROVISIONING_DB_USER":                          "provisioning",
		"PROVISIONING_DB_PASSWORD":                      "database-password",
		"PROVISIONING_DB_SSLMODE":                       "verify-full",
		"PROVISIONING_CALLER_NAMESPACE":                 "platform",
		"PROVISIONING_FLEET_CONTROLLER_SERVICE_ACCOUNT": "fleet-controller-account",
		"PROVISIONING_PLATFORM_API_SERVICE_ACCOUNT":     "platform-api-account",
		"PROVISIONING_CREDENTIAL_KEY":                   base64.StdEncoding.EncodeToString(key),
		"KUBERNETES_SERVICE_HOST":                       "10.0.0.1",
	}
}

func realEnv() map[string]string {
	m := baseEnv()
	m["PROVISIONING_HOST_ADAPTERS"] = "real"
	m["PROVISIONING_CHAT_HOST_URL"] = "http://chat.internal:8065/"
	m["PROVISIONING_CHAT_HOST_ADMIN_TOKEN"] = "chat-admin"
	m["PROVISIONING_CHAT_CONTROL_COMMAND_URL"] = "http://api.platform.svc/control"
	m["PROVISIONING_GIT_HOST_URL"] = "http://git.internal:3000"
	m["PROVISIONING_GIT_HOST_ADMIN_TOKEN"] = "git-admin"
	return m
}

func mapGetenv(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadConfigDefaultsAndLimits(t *testing.T) {
	cfg, err := LoadConfig(mapGetenv(realEnv()))
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}
	if cfg.Limits.RequestsPerMinute != 3000 || cfg.Limits.ConcurrentWaits != 100 {
		t.Fatalf("unexpected default limits: %+v", cfg.Limits)
	}
	if cfg.Hosts.Kind != "real" || cfg.Hosts.Real.ChatHostURL != "http://chat.internal:8065" {
		t.Fatalf("unexpected real host config: %+v", cfg.Hosts)
	}
	if cfg.TokenReviewURL != "https://10.0.0.1:443/apis/authentication.k8s.io/v1/tokenreviews" {
		t.Fatalf("unexpected token review URL: %s", cfg.TokenReviewURL)
	}
	if cfg.TokenReviewCAFile != "/var/run/secrets/kubernetes-api/ca.crt" {
		t.Fatalf("unexpected token review CA file: %s", cfg.TokenReviewCAFile)
	}
	if cfg.DatabaseSchema != "provisioning_service" {
		t.Fatalf("unexpected default schema: %s", cfg.DatabaseSchema)
	}
	if cfg.ChangeRetentionSeconds != 86400 {
		t.Fatalf("unexpected retention seconds: %d", cfg.ChangeRetentionSeconds)
	}

	custom := realEnv()
	custom["PROVISIONING_CALLER_REQUESTS_PER_MINUTE"] = "50"
	custom["PROVISIONING_CALLER_CONCURRENT_WAITS"] = "4"
	custom["PROVISIONING_CHANGE_RETENTION_SECONDS"] = "2"
	cfg, err = LoadConfig(mapGetenv(custom))
	if err != nil {
		t.Fatalf("LoadConfig custom failed: %v", err)
	}
	if cfg.Limits.RequestsPerMinute != 50 || cfg.Limits.ConcurrentWaits != 4 || cfg.ChangeRetentionSeconds != 2 {
		t.Fatalf("unexpected custom config: %+v", cfg)
	}
}

func TestLoadConfigValidationErrors(t *testing.T) {
	invalid := [][2]string{
		{"PROVISIONING_CALLER_REQUESTS_PER_MINUTE", "0"},
		{"PROVISIONING_CALLER_REQUESTS_PER_MINUTE", "1.5"},
		{"PROVISIONING_CALLER_CONCURRENT_WAITS", "-1"},
		{"PROVISIONING_CALLER_CONCURRENT_WAITS", "many"},
		{"PROVISIONING_CHANGE_RETENTION_SECONDS", "0"},
		{"PROVISIONING_CREDENTIAL_KEY", "c2hvcnQ="},
		{"PROVISIONING_DATABASE_SCHEMA", "x; DROP"},
		{"PROVISIONING_HOST_ADAPTERS", "mattermost"},
		{"PROVISIONING_PLATFORM_API_SERVICE_ACCOUNT", "fleet-controller-account"},
	}
	for _, tc := range invalid {
		env := realEnv()
		env[tc[0]] = tc[1]
		if _, err := LoadConfig(mapGetenv(env)); err == nil || !strings.Contains(err.Error(), tc[0]) {
			t.Fatalf("expected error naming %s=%s, got %v", tc[0], tc[1], err)
		}
	}

	for key := range baseEnv() {
		env := realEnv()
		delete(env, key)
		if _, err := LoadConfig(mapGetenv(env)); err == nil || !strings.Contains(err.Error(), key) {
			t.Fatalf("expected error naming %s, got %v", key, err)
		}
	}
}

func TestFakeHostsConfigAndGitKeys(t *testing.T) {
	noConsent := baseEnv()
	noConsent["PROVISIONING_HOST_ADAPTERS"] = "fake"
	if _, err := LoadConfig(mapGetenv(noConsent)); err == nil {
		t.Fatalf("expected fake host error without consent")
	}

	env := baseEnv()
	env["PROVISIONING_HOST_ADAPTERS"] = "fake"
	env["PROVISIONING_ALLOW_FAKE_HOST_ADAPTERS"] = FakeHostAdaptersConsent
	env["PROVISIONING_FAKE_HOST_DELAY_MS"] = "200"
	env["PROVISIONING_FAKE_GIT_KEYS"] = `{"lin":[{"publicKey":"ssh-ed25519 AAAA gateway","holder":"gw-1/pod-1"}]}`
	cfg, err := LoadConfig(mapGetenv(env))
	if err != nil {
		t.Fatalf("LoadConfig fake failed: %v", err)
	}
	if cfg.Hosts.Kind != "fake" || cfg.Hosts.DelayMs != 200 || len(cfg.Hosts.GitKeys["lin"]) != 1 {
		t.Fatalf("unexpected fake host config: %+v", cfg.Hosts)
	}

	for _, bad := range []string{"[1]", `{"lin":[{"holder":"x"}]}`} {
		badEnv := baseEnv()
		badEnv["PROVISIONING_HOST_ADAPTERS"] = "fake"
		badEnv["PROVISIONING_ALLOW_FAKE_HOST_ADAPTERS"] = FakeHostAdaptersConsent
		badEnv["PROVISIONING_FAKE_GIT_KEYS"] = bad
		if _, err := LoadConfig(mapGetenv(badEnv)); err == nil {
			t.Fatalf("expected malformed PROVISIONING_FAKE_GIT_KEYS error for %s", bad)
		}
	}
}

func testCAPEM(t *testing.T) string {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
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

func TestDatabaseSettingsAndPgxConfig(t *testing.T) {
	t.Setenv("PGHOST", "localhost")
	caPEM := testCAPEM(t)
	env := map[string]string{
		"PROVISIONING_DB_HOST":                "10.1.2.3",
		"PROVISIONING_DB_NAME":                "provisioning",
		"PROVISIONING_DB_USER":                "provisioning",
		"PROVISIONING_DB_PASSWORD":            "secret",
		"PROVISIONING_DB_SSLMODE":             "verify-full",
		"PROVISIONING_DB_CA_CERT":             caPEM,
		"PROVISIONING_DB_TLS_SERVER_IDENTITY": "db.internal",
	}
	settings, err := DatabaseSettingsFromEnvironment(mapGetenv(env))
	if err != nil {
		t.Fatalf("DatabaseSettingsFromEnvironment failed: %v", err)
	}
	poolCfg, err := settings.BuildPgxPoolConfig("provisioning-service")
	if err != nil {
		t.Fatalf("BuildPgxPoolConfig failed: %v", err)
	}
	if poolCfg.ConnConfig.TLSConfig == nil || poolCfg.ConnConfig.TLSConfig.ServerName != "db.internal" || poolCfg.ConnConfig.TLSConfig.RootCAs == nil {
		t.Fatalf("unexpected TLS config: %+v", poolCfg.ConnConfig.TLSConfig)
	}
	if len(poolCfg.ConnConfig.Fallbacks) != 0 {
		t.Fatalf("falls back to %+v without the verified identity", poolCfg.ConnConfig.Fallbacks[0])
	}

	unixEnv := map[string]string{
		"PROVISIONING_DB_HOST":     "/tmp/ps-pg-123/socket",
		"PROVISIONING_DB_NAME":     "provisioning_ci",
		"PROVISIONING_DB_USER":     "provisioning_ci",
		"PROVISIONING_DB_PASSWORD": "unused",
		"PROVISIONING_DB_SSLMODE":  "disable",
	}
	unixSettings, err := DatabaseSettingsFromEnvironment(mapGetenv(unixEnv))
	if err != nil {
		t.Fatalf("unix DatabaseSettingsFromEnvironment failed: %v", err)
	}
	unixPoolCfg, err := unixSettings.BuildPgxPoolConfig("provisioning-service")
	if err != nil {
		t.Fatalf("unix BuildPgxPoolConfig failed: %v", err)
	}
	if unixPoolCfg.ConnConfig.Host != "/tmp/ps-pg-123/socket" || unixPoolCfg.ConnConfig.TLSConfig != nil {
		t.Fatalf("unexpected unix pool config: host=%s tls=%v", unixPoolCfg.ConnConfig.Host, unixPoolCfg.ConnConfig.TLSConfig)
	}

	caOnlyEnv := map[string]string{
		"PROVISIONING_DB_HOST":     "db.internal",
		"PROVISIONING_DB_NAME":     "provisioning",
		"PROVISIONING_DB_USER":     "provisioning",
		"PROVISIONING_DB_PASSWORD": "secret",
		"PROVISIONING_DB_SSLMODE":  "verify-ca",
		"PROVISIONING_DB_CA_CERT":  caPEM,
	}
	caSettings, err := DatabaseSettingsFromEnvironment(mapGetenv(caOnlyEnv))
	if err != nil {
		t.Fatalf("verify-ca failed: %v", err)
	}
	caTLS, err := caSettings.TLSConfig()
	if err != nil || caTLS == nil || caTLS.VerifyConnection == nil {
		t.Fatalf("expected verify-ca VerifyConnection callback, got err=%v tls=%+v", err, caTLS)
	}

	bad := map[string]string{
		"PROVISIONING_DB_HOST":     "10.1.2.3",
		"PROVISIONING_DB_NAME":     "provisioning",
		"PROVISIONING_DB_USER":     "provisioning",
		"PROVISIONING_DB_PASSWORD": "secret",
		"PROVISIONING_DB_SSLMODE":  "require",
		"PROVISIONING_DB_CA_CERT":  caPEM,
	}
	if _, err := DatabaseSettingsFromEnvironment(mapGetenv(bad)); err == nil {
		t.Fatalf("expected error for CA_CERT with sslmode=require")
	}
	bad["PROVISIONING_DB_SSLMODE"] = "prefer"
	delete(bad, "PROVISIONING_DB_CA_CERT")
	if _, err := DatabaseSettingsFromEnvironment(mapGetenv(bad)); err == nil {
		t.Fatalf("expected error for unknown sslmode")
	}
}

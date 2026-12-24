package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/broker"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/pgstore"
)

func TestLoggerJSONFormattingAndSanitization(t *testing.T) {
	var buf bytes.Buffer
	getenv := func(k string) string {
		if k == "LOG_LEVEL" {
			return "warn"
		}
		if k == "GATEWAY_ID" {
			return "gw-1"
		}
		return ""
	}
	l, err := NewLogger("llm-broker", getenv, &buf)
	if err != nil {
		t.Fatalf("NewLogger failed: %v", err)
	}
	l.Info("ignored info", nil)
	if buf.Len() != 0 {
		t.Fatalf("expected info log to be filtered at LOG_LEVEL=warn, got %q", buf.String())
	}
	l.Error("bad\x1b[31m text\x07", map[string]any{
		"severity": "OVERRIDE",
		"service":  "other",
		"ownerUid": "u1",
	})

	var entry map[string]any
	if err := json.Unmarshal(buf.Bytes(), &entry); err != nil {
		t.Fatalf("unmarshal log line: %v", err)
	}
	if entry["severity"] != "ERROR" {
		t.Fatalf("severity = %v, want ERROR", entry["severity"])
	}
	if entry["service"] != "llm-broker" {
		t.Fatalf("service = %v, want llm-broker", entry["service"])
	}
	if entry["gatewayId"] != "gw-1" || entry["ownerUid"] != "u1" {
		t.Fatalf("unexpected fields: %v", entry)
	}
	msg, _ := entry["message"].(string)
	if strings.Contains(msg, "\x1b") || strings.Contains(msg, "\x07") || msg != "bad text" {
		t.Fatalf("unexpected sanitized message %q", msg)
	}
}

func TestBuildAppDepsHealthzAndVertexValidation(t *testing.T) {
	var buf bytes.Buffer
	logger, _ := NewLogger("llm-broker", func(string) string { return "" }, &buf)
	state := pgstore.NewInMemoryStateStore()
	tokens := pgstore.NewInMemoryTokenStore()
	ledger := pgstore.NewInMemoryUsageLedger()
	secretReader := pgstore.NewPostgresSecretStore(nil, nil, pgstore.DefaultPlatformStateSchema)

	badEnv := map[string]string{"PLATFORM_VERTEX_ENABLED": "true"}
	if _, err := buildAppDeps(func(k string) string { return badEnv[k] }, state, tokens, ledger, secretReader, &http.Client{}, logger, func() int64 { return 1000 }); err == nil {
		t.Fatal("expected buildAppDeps to fail when VERTEX_ENABLED=true without VERTEX_PROJECT_ID")
	}

	goodEnv := map[string]string{
		"ANTHROPIC_API_KEY":  "sk-ant-test",
		"OPENROUTER_API_KEY": "sk-or-test",
	}
	deps, err := buildAppDeps(func(k string) string { return goodEnv[k] }, state, tokens, ledger, secretReader, &http.Client{}, logger, func() int64 { return 1000 })
	if err != nil {
		t.Fatalf("buildAppDeps failed: %v", err)
	}
	if len(deps.Rails.RailIDs) == 0 {
		t.Fatal("expected non-empty rail IDs")
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/usage/events", nil)
	rec := httptest.NewRecorder()
	deps.ControlHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("control handler expected 401 without auth, got %d", rec.Code)
	}
	_ = model.ProviderAnthropic
}

func TestMeteringErrorLoggerCarriesUnrecordedUsage(t *testing.T) {
	var buf bytes.Buffer
	l, err := NewLogger("llm-broker", func(string) string { return "" }, &buf)
	if err != nil {
		t.Fatal(err)
	}
	owner := "u1"
	meteringErrorLogger(l)(&broker.UsageNotRecordedError{
		Input: broker.ModelBrokerUsageRecordInput{EventID: "event-1", RequestID: "request-1", GatewayID: "gw1", OwnerUID: &owner, Provider: model.ProviderMeta, Model: "muse-ember-9", Path: "/v1/responses", UpstreamStatus: 200, Now: 42, Usage: model.AnthropicTokenUsage{InputTokens: 50, OutputTokens: 20}},
		Err:   errors.New("No Meta pricing for muse-ember-9"),
	})
	var entry map[string]any
	if err := json.Unmarshal(buf.Bytes(), &entry); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]any{"severity": "ERROR", "eventId": "event-1", "requestId": "request-1", "ownerUid": "u1", "provider": "meta", "model": "muse-ember-9", "inputTokens": float64(50), "outputTokens": float64(20)} {
		if entry[key] != want {
			t.Errorf("%s = %v", key, entry[key])
		}
	}
}

func TestLoggerRedactsSensitiveKeysRecursively(t *testing.T) {
	var buf bytes.Buffer
	l, err := NewLogger("llm-broker", func(string) string { return "" }, &buf)
	if err != nil {
		t.Fatal(err)
	}
	sentinel := func(tag string) string { return tag + "-" + strings.Repeat("x", 10) }
	l.Info("audit", map[string]any{
		"Authorization":         "Bearer " + sentinel("auth"),
		"api_key":               sentinel("k1"),
		"apikey":                sentinel("k2"),
		"secret":                sentinel("sec"),
		"token":                 sentinel("tok"),
		"password":              sentinel("pw"),
		"inputTokens":           float64(123),
		"outputTokens":          float64(45),
		"totalTokens":           float64(168),
		"brokerTokenHash":       "sha256-safe-hash",
		"brokerTokenSecretName": "agent-model-token",
		"nested": map[string]any{
			"client_secret": sentinel("nsec"),
			"access_token":  sentinel("ntok"),
			"headers": http.Header{
				"Authorization": []string{"Bearer " + sentinel("nhdr")},
				"Content-Type":  []string{"application/json"},
			},
			"items": []any{
				map[string]string{
					"apiKey": sentinel("smap"),
					"safe":   "visible-value",
				},
			},
		},
	})
	raw := buf.String()
	for _, tag := range []string{"auth", "k1", "k2", "sec", "tok", "pw", "nsec", "ntok", "nhdr", "smap"} {
		secret := sentinel(tag)
		if strings.Contains(raw, secret) {
			t.Fatalf("logger leaked secret %q in output: %s", secret, raw)
		}
	}
	var entry map[string]any
	if err := json.Unmarshal(buf.Bytes(), &entry); err != nil {
		t.Fatal(err)
	}
	if entry["inputTokens"] != float64(123) || entry["outputTokens"] != float64(45) || entry["totalTokens"] != float64(168) {
		t.Fatalf("non-secret token counts should not be redacted: %+v", entry)
	}
	if entry["brokerTokenHash"] != "sha256-safe-hash" || entry["brokerTokenSecretName"] != "agent-model-token" {
		t.Fatalf("safe identifier fields should not be redacted: %+v", entry)
	}
}

func TestRunSharesSingleDatabasePoolAcrossStateUsageAndSecrets(t *testing.T) {
	env := map[string]string{
		"PLATFORM_DB_HOST":     "127.0.0.1",
		"PLATFORM_DB_PORT":     "5432",
		"PLATFORM_DB_NAME":     "octogee",
		"PLATFORM_DB_USER":     "broker",
		"PLATFORM_DB_PASSWORD": "pw",
		"PLATFORM_DB_SSLMODE":  "disable",
		"SECRET_STORE_BACKEND": "postgres",
		"ENCRYPTION_ROOT_KEY":  base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32)),
	}
	ctx := t.Context()
	pool, stateStore, usageLedger, secretReader, err := openBrokerStores(ctx, func(k string) string { return env[k] }, &http.Client{})
	if err != nil {
		t.Fatalf("openBrokerStores: %v", err)
	}
	cfg := pool.Config()
	if cfg.MaxConns != 10 {
		pool.Close()
		t.Fatalf("expected consolidated pool MaxConns=10, got %d", cfg.MaxConns)
	}
	if cfg.ConnConfig.RuntimeParams["application_name"] != "llm-broker" {
		pool.Close()
		t.Fatalf("expected application_name=llm-broker, got %q", cfg.ConnConfig.RuntimeParams["application_name"])
	}

	// Closing the single shared pool must close database access for all three stores
	// (stateStore, usageLedger, and secretReader) without leaving any secondary pool open.
	pool.Close()

	if _, err := stateStore.LookupTokenRaw(ctx, strings.Repeat("a", 64)); err == nil || !strings.Contains(err.Error(), "closed pool") {
		t.Fatalf("expected stateStore to use the closed shared pool, got err=%v", err)
	}
	if _, err := usageLedger.ReadBalance(ctx, "u1"); err == nil || !strings.Contains(err.Error(), "closed pool") {
		t.Fatalf("expected usageLedger to use the closed shared pool, got err=%v", err)
	}
	if _, err := secretReader.ReadSecret(ctx, "byok-alice-openai", "latest"); err == nil || !strings.Contains(err.Error(), "closed pool") {
		t.Fatalf("expected secretReader to use the closed shared pool, got err=%v", err)
	}
}

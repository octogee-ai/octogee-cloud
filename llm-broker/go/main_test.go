package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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

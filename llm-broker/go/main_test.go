package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/pgstore"
)

func TestParsePreStopSleepCommand(t *testing.T) {
	valid := []struct {
		args []string
		want time.Duration
	}{
		{[]string{"sh", "-c", "sleep 15"}, 15 * time.Second},
		{[]string{"/bin/sh", "-c", "sleep 0"}, 0},
		{[]string{"sh", "-c", "sleep 1.5"}, 1500 * time.Millisecond},
		{[]string{"sh", "-c", "sleep 2s"}, 2 * time.Second},
		{[]string{"sh", "-c", "sleep   0.25s"}, 250 * time.Millisecond},
	}
	for _, tc := range valid {
		d, ok := parsePreStopSleepCommand(tc.args)
		if !ok || d != tc.want {
			t.Fatalf("parsePreStopSleepCommand(%v) = (%v, %v), want (%v, true)", tc.args, d, ok, tc.want)
		}
	}

	invalid := [][]string{
		{"sh"},
		{"sh", "-c"},
		{"sh", "-c", "sleep 15", "extra"},
		{"sh", "-lc", "sleep 15"},
		{"sh", "-c", "sleep 15; id"},
		{"sh", "-c", "sleep -5"},
		{"sh", "-c", "sleep 15m"},
		{"sh", "-c", "echo hi"},
		{"sh", "-c", " sleep 15"},
		{"sh", "-c", "sleep 15 && true"},
	}
	for _, args := range invalid {
		if d, ok := parsePreStopSleepCommand(args); ok {
			t.Fatalf("parsePreStopSleepCommand(%v) unexpectedly accepted (%v)", args, d)
		}
	}

	validNode := [][]string{
		{"node", "dist/main.js"},
		{"/usr/bin/node", "./dist/main.js"},
		{"/usr/local/bin/node", "/workspace/llm-broker/dist/main.js"},
	}
	for _, args := range validNode {
		if !isAllowedNodeEntrypointInvocation(args) {
			t.Fatalf("isAllowedNodeEntrypointInvocation(%v) = false, want true", args)
		}
	}
	invalidNode := [][]string{
		{"node"},
		{"node", "-e", "process.exit(0)"},
		{"node", "dist/other.js"},
		{"node", "dist/main.js", "--extra"},
	}
	for _, args := range invalidNode {
		if isAllowedNodeEntrypointInvocation(args) {
			t.Fatalf("isAllowedNodeEntrypointInvocation(%v) = true, want false", args)
		}
	}
}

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

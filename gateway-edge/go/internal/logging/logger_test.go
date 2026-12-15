package logging

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRedactSecretsAndPaths(t *testing.T) {
	in := "Authorization: Bearer supersecretvalue12345 sk-proj-abcdef1234567890"
	got := RedactSecrets(in, RedactOptions{})
	if strings.Contains(got, "supersecretvalue12345") || strings.Contains(got, "sk-proj-abcdef1234567890") {
		t.Fatalf("expected secrets redacted, got %q", got)
	}
	if RedactRequestPath("/api/g/gw1/openclaw/launch/secret-ticket-123") != "/api/g/gw1/openclaw/launch/<redacted>" {
		t.Fatalf("unexpected launch path redaction")
	}
	if RedactRequestPath("/p/0123456789abcdef0123456789abcdef/app") != "/p/<redacted>/app" {
		t.Fatalf("unexpected preview path redaction")
	}
}

func TestStructuredLoggerEmitsJSONAndRedactsFields(t *testing.T) {
	var out, errBuf bytes.Buffer
	l := NewLoggerWithWriters("gateway-edge", LevelDebug, &out, &errBuf)
	l.Info("hello \x1b[31mworld\x1b[0m", Fields{
		"token":     "my-secret-token",
		"gatewayId": "gw-alpha",
	})
	var row map[string]any
	if err := json.Unmarshal(out.Bytes(), &row); err != nil {
		t.Fatalf("unmarshal log line: %v", err)
	}
	if row["service"] != "gateway-edge" || row["severity"] != "INFO" || row["token"] != redacted {
		t.Fatalf("unexpected log row: %+v", row)
	}
	if row["message"] != "hello world" {
		t.Fatalf("expected VT sequences stripped, got %v", row["message"])
	}
	if row["gatewayId"] != "gw-alpha" {
		t.Fatalf("expected gatewayId preserved, got %v", row["gatewayId"])
	}

	l.Warn("warning event", nil)
	if errBuf.Len() == 0 {
		t.Fatalf("expected warning to go to stderr")
	}
}

func TestRequestLoggerMiddleware(t *testing.T) {
	var out, errBuf bytes.Buffer
	l := NewLoggerWithWriters("gateway-edge", LevelDebug, &out, &errBuf)
	h := RequestLoggerMiddleware(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest("GET", "/api/g/gw1/openclaw/launch/secret123", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if !strings.Contains(out.String(), "/api/g/gw1/openclaw/launch/<redacted>") {
		t.Fatalf("expected redacted path in request log, got %s", out.String())
	}
}

func TestLoggerReadsGatewayAndLongTokenSettingsAtConstruction(t *testing.T) {
	t.Setenv("GATEWAY_ID", " gw-env ")
	t.Setenv("LOG_KEEP_LONG_IDENTIFIERS", "true")
	var out bytes.Buffer
	l := NewLoggerWithWriters("gateway-edge", LevelInfo, &out, &out)
	long := "0123456789abcdef0123456789abcdef01234567"
	l.Child(Fields{"revision": long}).Info("commit " + long)
	var row map[string]any
	if err := json.Unmarshal(out.Bytes(), &row); err != nil {
		t.Fatalf("unmarshal log line: %v", err)
	}
	if row["gatewayId"] != "gw-env" || row["revision"] != long || row["message"] != "commit "+long {
		t.Fatalf("unexpected log row: %+v", row)
	}
}

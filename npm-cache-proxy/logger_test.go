package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestServiceLoggerNamesLinesNpmCacheProxy(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("GATEWAY_ID", "")

	var out, errOut bytes.Buffer
	logger := NewServiceLogger("npm-cache-proxy", &out, &errOut)
	logger.Info("proxy line", nil)

	if errOut.Len() != 0 {
		t.Fatalf("expected no stderr output, got %q", errOut.String())
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 line, got %d: %q", len(lines), out.String())
	}

	var parsed map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &parsed); err != nil {
		t.Fatalf("invalid json log line: %v", err)
	}
	if parsed["service"] != "npm-cache-proxy" {
		t.Fatalf("expected service=npm-cache-proxy, got %v", parsed["service"])
	}
	if parsed["message"] != "proxy line" {
		t.Fatalf("expected message='proxy line', got %v", parsed["message"])
	}
	if parsed["severity"] != "INFO" {
		t.Fatalf("expected severity=INFO, got %v", parsed["severity"])
	}
	if _, ok := parsed["timestamp"].(string); !ok {
		t.Fatalf("expected string timestamp, got %T", parsed["timestamp"])
	}
}

func TestServiceLoggerLevelsAndRedaction(t *testing.T) {
	t.Setenv("LOG_LEVEL", "warn")
	t.Setenv("GATEWAY_ID", "")

	var out, errOut bytes.Buffer
	logger := NewServiceLogger("npm-cache-proxy", &out, &errOut)
	logger.Info("suppressed", nil)
	if out.Len() != 0 || errOut.Len() != 0 {
		t.Fatalf("expected info suppressed at warn level")
	}

	logger.Warn("Authorization: Bearer supersecretvalue123", map[string]any{
		"accessToken": "should-be-redacted",
		"gatewayId":   "gw-1",
		"severity":    "spoofed",
	})

	var parsed map[string]any
	if err := json.Unmarshal(errOut.Bytes(), &parsed); err != nil {
		t.Fatalf("invalid stderr json: %v", err)
	}
	if parsed["severity"] != "WARNING" {
		t.Fatalf("expected severity=WARNING, got %v", parsed["severity"])
	}
	if parsed["accessToken"] != "[redacted]" {
		t.Fatalf("expected accessToken redacted, got %v", parsed["accessToken"])
	}
	if parsed["gatewayId"] != "gw-1" {
		t.Fatalf("expected gatewayId=gw-1, got %v", parsed["gatewayId"])
	}
	if strings.Contains(errOut.String(), "supersecretvalue123") {
		t.Fatalf("secret leaked in log output: %s", errOut.String())
	}
}

package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestLoggerEmitsServiceGatewayRouterJsonFormat(t *testing.T) {
	var buf bytes.Buffer
	env := map[string]string{
		"LOG_LEVEL":  "debug",
		"GATEWAY_ID": "gw-default",
	}
	logger, err := NewLogger("gateway-router", func(k string) string { return env[k] }, &buf)
	if err != nil {
		t.Fatalf("NewLogger failed: %v", err)
	}
	fixed := time.Date(2026, 12, 13, 14, 15, 16, 789_000_000, time.UTC)
	logger.now = func() time.Time { return fixed }

	logger.Info("router \x1b[31mline\x1b[0m", map[string]any{
		"port":      3001,
		"namespace": "staging",
		"service":   "hijacked",
		"severity":  "FAKE",
		"timestamp": "bad",
		"message":   "bad",
	})

	var entry map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &entry); err != nil {
		t.Fatalf("invalid json log: %v (%s)", err, buf.String())
	}
	if entry["service"] != "gateway-router" {
		t.Fatalf("expected service gateway-router, got %v", entry["service"])
	}
	if entry["severity"] != "INFO" {
		t.Fatalf("expected severity INFO, got %v", entry["severity"])
	}
	if entry["timestamp"] != "2026-12-13T14:15:16.789Z" {
		t.Fatalf("expected UTC ISO timestamp, got %v", entry["timestamp"])
	}
	if entry["message"] != "router line" {
		t.Fatalf("expected stripped message 'router line', got %v", entry["message"])
	}
	if entry["gatewayId"] != "gw-default" {
		t.Fatalf("expected gatewayId gw-default, got %v", entry["gatewayId"])
	}
	if entry["namespace"] != "staging" {
		t.Fatalf("expected namespace staging, got %v", entry["namespace"])
	}
}

func TestLoggerSeverityMappingAndFiltering(t *testing.T) {
	var buf bytes.Buffer
	logger, err := NewLogger("gateway-router", func(k string) string {
		if k == "LOG_LEVEL" {
			return "warn"
		}
		return ""
	}, &buf)
	if err != nil {
		t.Fatalf("NewLogger failed: %v", err)
	}

	logger.Info("ignored", nil)
	logger.Warn("warn msg", nil)
	logger.Error("err msg", nil)
	logger.Fatal("crit msg", nil)

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 lines, got %d: %q", len(lines), buf.String())
	}
	expectedSeverities := []string{"WARNING", "ERROR", "CRITICAL"}
	for i, line := range lines {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("line %d invalid json: %v", i, err)
		}
		if entry["severity"] != expectedSeverities[i] {
			t.Fatalf("line %d severity = %v, want %s", i, entry["severity"], expectedSeverities[i])
		}
	}
}

func TestLoggerRejectsInvalidLogLevel(t *testing.T) {
	_, err := NewLogger("gateway-router", func(k string) string {
		if k == "LOG_LEVEL" {
			return "verbose"
		}
		return ""
	}, &bytes.Buffer{})
	if err == nil {
		t.Fatal("expected error for invalid LOG_LEVEL")
	}
}

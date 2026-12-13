package servicelogger

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func parseLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	raw := strings.TrimSpace(buf.String())
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, "\n")
	out := make([]map[string]any, 0, len(parts))
	for _, part := range parts {
		var row map[string]any
		if err := json.Unmarshal([]byte(part), &row); err != nil {
			t.Fatalf("invalid json line %q: %v", part, err)
		}
		out = append(out, row)
	}
	return out
}

func TestLoggerContract(t *testing.T) {
	var out, errBuf bytes.Buffer
	fixedTime := time.Date(2026, 12, 13, 16, 1, 6, 42_000_000, time.UTC)
	env := map[string]string{"GATEWAY_ID": "shared-a"}
	log := New("provisioner",
		WithWriters(&out, &errBuf),
		WithClock(func() time.Time { return fixedTime }),
		WithEnvLookup(func(k string) string { return env[k] }),
	)
	log.Info("\x1b[31mTarget ready\x1b[0m", Fields{
		"builderSlug": "alice",
		"category":    "migration",
		"status":      "done",
	})

	rows := parseLines(t, &out)
	if len(rows) != 1 {
		t.Fatalf("expected 1 line, got %d", len(rows))
	}
	row := rows[0]
	if row["timestamp"] != "2026-12-13T16:01:06.042Z" {
		t.Fatalf("unexpected timestamp: %v", row["timestamp"])
	}
	if row["severity"] != "INFO" {
		t.Fatalf("unexpected severity: %v", row["severity"])
	}
	if row["service"] != "provisioner" {
		t.Fatalf("unexpected service: %v", row["service"])
	}
	if row["gatewayId"] != "shared-a" {
		t.Fatalf("unexpected gatewayId: %v", row["gatewayId"])
	}
	if row["builderSlug"] != "alice" || row["category"] != "migration" || row["status"] != "done" {
		t.Fatalf("unexpected metadata: %v", row)
	}
	if row["message"] != "Target ready" {
		t.Fatalf("expected VT escapes stripped, got %q", row["message"])
	}
}

func TestReservedKeysAndChildIsolation(t *testing.T) {
	var buf bytes.Buffer
	log := New("api", WithWriter(&buf), WithEnvLookup(func(string) string { return "" }))
	child := log.Child(Fields{"category": "auth"})
	child.Error("real failure", Fields{
		"service":   "fake",
		"severity":  "INFO",
		"timestamp": "fake",
		"message":   "fake",
	})
	log.Info("parent")

	rows := parseLines(t, &buf)
	if len(rows) != 2 {
		t.Fatalf("expected 2 lines, got %d", len(rows))
	}
	if rows[0]["service"] != "api" || rows[0]["severity"] != "ERROR" || rows[0]["message"] != "real failure" {
		t.Fatalf("reserved keys overwritten: %v", rows[0])
	}
	if rows[0]["timestamp"] == "fake" || rows[0]["category"] != "auth" {
		t.Fatalf("unexpected first row: %v", rows[0])
	}
	if _, exists := rows[1]["category"]; exists {
		t.Fatalf("child bindings leaked to parent: %v", rows[1])
	}
}

func TestContextFieldsAndConcurrency(t *testing.T) {
	var buf bytes.Buffer
	log := New("api", WithWriter(&buf), WithEnvLookup(func(string) string { return "" }))

	var wg sync.WaitGroup
	for _, slug := range []string{"alice", "bob"} {
		wg.Add(1)
		go func(s string) {
			defer wg.Done()
			ctx := WithContext(context.Background(), Fields{"builderSlug": s})
			log.InfoContext(ctx, "work for "+s)
		}(slug)
	}
	wg.Wait()
	log.Info("shared work")

	rows := parseLines(t, &buf)
	if len(rows) != 3 {
		t.Fatalf("expected 3 lines, got %d", len(rows))
	}
	seen := map[string]bool{}
	for _, r := range rows[:2] {
		slug, _ := r["builderSlug"].(string)
		seen[slug] = true
		if r["message"] != "work for "+slug {
			t.Fatalf("mismatched context message: %v", r)
		}
	}
	if !seen["alice"] || !seen["bob"] {
		t.Fatalf("missing concurrent slugs: %v", seen)
	}
	if _, ok := rows[2]["builderSlug"]; ok {
		t.Fatalf("context leaked to bare call: %v", rows[2])
	}
}

func TestLogLevelFiltering(t *testing.T) {
	var out, errBuf bytes.Buffer
	env := map[string]string{"LOG_LEVEL": "warn"}
	log := New("fleet", WithWriters(&out, &errBuf), WithEnvLookup(func(k string) string { return env[k] }))
	log.Debug("d")
	log.Info("i")
	log.Warn("w")
	log.Error("e")

	if out.Len() != 0 {
		t.Fatalf("expected no stdout output, got %q", out.String())
	}
	rows := parseLines(t, &errBuf)
	if len(rows) != 2 || rows[0]["severity"] != "WARN" || rows[1]["severity"] != "ERROR" {
		t.Fatalf("unexpected warn/error rows: %v", rows)
	}
}

func TestSecretRedaction(t *testing.T) {
	hexID := strings.Repeat("c", 20) + strings.Repeat("0", 20)
	mixedID := "mig-placement-9c0d0bb72a5b3330e28eb4c448c0e0d8-attempt-1"
	operationID := "mig-placement-9c0d0bb72a5b3330e28eb4c448c0e0d8"
	migrationID := "mig-builder-activate-b-profile-alice-20261112-g12"

	var buf bytes.Buffer
	env := map[string]string{}
	log := New("provisioner", WithWriter(&buf), WithEnvLookup(func(k string) string { return env[k] }))

	log.Info("Migration started", Fields{
		"operationId": operationID,
		"migrationId": migrationID,
		"token":       "secret",
		"err":         errors.New("Authorization: Bearer topsecret1234567890"),
	})
	log.Info("Migration identifier rejected", Fields{"migrationId": "sk-ant-abcdefghijklmnop1234"})
	log.Info("commit "+hexID, Fields{"revision": hexID, "attempt": mixedIdWithDigit(mixedID)})

	env["LOG_KEEP_LONG_IDENTIFIERS"] = "true"
	log.Info("commit "+hexID, Fields{"revision": hexID, "nested": map[string]any{"attempt": mixedID}})
	log.Info("Authorization: Bearer abcdefghijklmnop", Fields{
		"token":  hexID,
		"detail": "sk-ant-abcdefghijklmnop1234",
		"header": "password=hunter2-hunter2",
		"url":    "postgres://app:" + hexID + "@db:5432/x",
	})

	rows := parseLines(t, &buf)
	if len(rows) != 5 {
		t.Fatalf("expected 5 rows, got %d", len(rows))
	}
	if rows[0]["operationId"] != operationID || rows[0]["migrationId"] != migrationID || rows[0]["token"] != redactedText {
		t.Fatalf("unexpected row 0: %v", rows[0])
	}
	errObj := rows[0]["err"].(map[string]any)
	if errObj["message"] != "Authorization: Bearer [redacted]" {
		t.Fatalf("unexpected error redaction: %v", errObj)
	}
	if rows[1]["migrationId"] != redactedText {
		t.Fatalf("expected bad migrationId redacted, got %v", rows[1]["migrationId"])
	}
	if rows[2]["message"] != "commit [redacted]" || rows[2]["revision"] != redactedText || rows[2]["attempt"] != redactedText {
		t.Fatalf("expected default long token redaction, got %v", rows[2])
	}
	if rows[3]["message"] != "commit "+hexID || rows[3]["revision"] != hexID {
		t.Fatalf("expected long identifiers kept when opted in, got %v", rows[3])
	}
	if rows[4]["message"] != "Authorization: Bearer [redacted]" || rows[4]["token"] != redactedText || rows[4]["detail"] != redactedText || rows[4]["header"] != "password=[redacted]" || rows[4]["url"] != "postgres://app:[redacted]@db:5432/x" {
		t.Fatalf("expected credentials redacted even with keepLongTokens, got %v", rows[4])
	}
}

func mixedIdWithDigit(s string) string {
	return s
}

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestServiceLoggerContract(t *testing.T) {
	t.Setenv("GATEWAY_ID", "shared-a")
	var out, errOut bytes.Buffer
	logger := CreateServiceLogger("provisioner", WithOutputWriters(&out, &errOut), WithClock(func() time.Time {
		return time.Date(2026, 9, 5, 10, 15, 0, 0, time.UTC)
	}))
	logger.Info("Target \x1b[31mready\x1b[0m", LogContext{"builderSlug": "alice", "category": "migration", "status": "done"})

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 line, got %d", len(lines))
	}
	var row map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &row); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if row["severity"] != "INFO" || row["service"] != "provisioner" || row["gatewayId"] != "shared-a" ||
		row["message"] != "Target ready" || row["builderSlug"] != "alice" || row["category"] != "migration" || row["status"] != "done" {
		t.Fatalf("unexpected row: %#v", row)
	}
	if row["timestamp"] != "2026-09-05T10:15:00.000Z" {
		t.Fatalf("unexpected timestamp: %v", row["timestamp"])
	}
	if strings.Contains(lines[0], "\x1b") {
		t.Fatal("line should not contain VT escapes")
	}
}

func TestServiceLoggerRedactsErrorsAndProtectedFields(t *testing.T) {
	var out, errOut bytes.Buffer
	logger := CreateServiceLogger("api", WithOutputWriters(&out, &errOut))
	err := errors.New("Authorization: Bearer topsecret1234567890")
	logger.Error("real failure", LogContext{
		"service":   "fake",
		"severity":  "INFO",
		"timestamp": "fake",
		"message":   "fake",
		"context":   map[string]any{"err": err, "credential": "topsecret1234567890"},
	})
	var row map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(errOut.Bytes()), &row); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if row["service"] != "api" || row["severity"] != "ERROR" || row["message"] != "real failure" || row["timestamp"] == "fake" {
		t.Fatalf("reserved fields overwritten: %#v", row)
	}
	ctxMap := row["context"].(map[string]any)
	if ctxMap["credential"] != "[redacted]" {
		t.Fatalf("credential not redacted: %#v", ctxMap)
	}
	errMap := ctxMap["err"].(map[string]any)
	if errMap["message"] != "Authorization: Bearer [redacted]" {
		t.Fatalf("err message not redacted: %#v", errMap)
	}
}

func TestServiceLoggerOperationalIDsAndLongTokens(t *testing.T) {
	hexID := strings.Repeat("c", 20) + strings.Repeat("0", 20)
	mixedID := "mig-placement-9c0d0bb72a5b3330e28eb4c448c0e0d8-attempt-1"

	var out, errOut bytes.Buffer
	logger := CreateServiceLogger("provisioner", WithOutputWriters(&out, &errOut))
	logger.Info("Migration started", LogContext{
		"operationId": "mig-placement-9c0d0bb72a5b3330e28eb4c448c0e0d8",
		"migrationId": "mig-builder-activate-b-profile-alice-20261112-g12",
		"token":       "secret",
	})
	logger.Info("Migration identifier rejected", LogContext{"migrationId": "sk-ant-abcdefghijklmnop1234"})
	logger.Info("commit "+hexID, LogContext{"revision": hexID, "attempt": mixedID})

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	var r0, r1, r2 map[string]any
	_ = json.Unmarshal([]byte(lines[0]), &r0)
	_ = json.Unmarshal([]byte(lines[1]), &r1)
	_ = json.Unmarshal([]byte(lines[2]), &r2)
	if r0["operationId"] != "mig-placement-9c0d0bb72a5b3330e28eb4c448c0e0d8" || r0["token"] != "[redacted]" {
		t.Fatalf("r0 mismatch: %#v", r0)
	}
	if r1["migrationId"] != "[redacted]" {
		t.Fatalf("r1 mismatch: %#v", r1)
	}
	if r2["message"] != "commit [redacted]" || r2["revision"] != "[redacted]" || r2["attempt"] != "[redacted]" {
		t.Fatalf("r2 mismatch: %#v", r2)
	}

	t.Setenv("LOG_KEEP_LONG_IDENTIFIERS", "true")
	out.Reset()
	logger.Info("commit "+hexID, LogContext{"revision": hexID, "nested": []any{map[string]any{"attempt": mixedID}}})
	logger.Info("Authorization: Bearer abcdefghijklmnop", LogContext{
		"token": hexID, "detail": "sk-ant-abcdefghijklmnop1234", "header": "password=hunter2-hunter2",
	})
	lines = strings.Split(strings.TrimSpace(out.String()), "\n")
	var k0, k1 map[string]any
	_ = json.Unmarshal([]byte(lines[0]), &k0)
	_ = json.Unmarshal([]byte(lines[1]), &k1)
	if k0["message"] != "commit "+hexID || k0["revision"] != hexID {
		t.Fatalf("keep long failed: %#v", k0)
	}
	if k1["message"] != "Authorization: Bearer [redacted]" || k1["token"] != "[redacted]" || k1["detail"] != "[redacted]" || k1["header"] != "password=[redacted]" {
		t.Fatalf("keep long credential redaction failed: %#v", k1)
	}

	cases := []struct{ in, want string }{
		{"token=" + hexID, "token=[redacted]"},
		{"Token: " + hexID, "Token: [redacted]"},
		{`{"token":"` + hexID + `"}`, `{"token":"[redacted]"}`},
		{`{\"gitea_token\":\"` + hexID + `\"}`, `{\"gitea_token\":\"[redacted]\"}`},
		{"Authorization: token " + hexID, "Authorization: token [redacted]"},
		{"https://oauth2:" + hexID + "@git.example/x.git", "https://oauth2:[redacted]@git.example/x.git"},
		{"postgres://app:" + hexID + "@db:5432/x", "postgres://app:[redacted]@db:5432/x"},
		{"/hook?secret=" + hexID + "&a=1", "/hook?secret=[redacted]&a=1"},
		{"X-Goog-Signature=" + hexID, "X-Goog-Signature=[redacted]"},
		{`{"Cookie":"session=` + hexID + `"}`, `{"Cookie":"[redacted]"}`},
		{`{\"Set-Cookie\":\"session=` + hexID + `; Path=/\"}`, `{\"Set-Cookie\":\"[redacted]\"}`},
		{`{"set-cookie":["a=` + hexID + `","b=` + hexID + `"]}`, `{"set-cookie":[redacted]}`},
		{`{"set-cookie":["a=` + hexID + `","b=` + hexID, `{"set-cookie":[redacted]`},
		{`{"credential":"` + hexID + `"}`, `{"credential":"[redacted]"}`},
		{`{"private_key":"` + hexID + `"}`, `{"private_key":"[redacted]"}`},
	}
	for _, tc := range cases {
		if got := RedactSecrets(tc.in, true); got != tc.want {
			t.Fatalf("RedactSecrets(%q, true) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestServiceLoggerLevelsAndFatal(t *testing.T) {
	t.Setenv("LOG_LEVEL", "warn")
	var out, errOut bytes.Buffer
	logger := CreateServiceLogger("cowboy", WithOutputWriters(&out, &errOut))
	logger.Debug("debug")
	logger.Info("info")
	logger.Warn("warning")
	logger.Error("error")
	logger.Fatal("fatal")
	if out.Len() != 0 {
		t.Fatalf("expected no stdout at warn level, got %q", out.String())
	}
	lines := strings.Split(strings.TrimSpace(errOut.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 stderr lines, got %d", len(lines))
	}
	var sevs []string
	for _, l := range lines {
		var row map[string]any
		_ = json.Unmarshal([]byte(l), &row)
		sevs = append(sevs, row["severity"].(string))
	}
	if strings.Join(sevs, ",") != "WARNING,ERROR,CRITICAL" {
		t.Fatalf("unexpected severities: %v", sevs)
	}
}

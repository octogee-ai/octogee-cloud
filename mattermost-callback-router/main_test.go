package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestServiceLoggerNamesLinesAndHonorsContract(t *testing.T) {
	var stdout, stderr bytes.Buffer
	logger, err := newServiceLogger("mattermost-callback-router", map[string]string{
		"LOG_LEVEL":  "warn",
		"GATEWAY_ID": "shared-a",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("newServiceLogger: %v", err)
	}

	logger.Info("ignored info", nil)
	if stdout.Len() != 0 {
		t.Fatalf("expected info to be filtered at warn level, got %q", stdout.String())
	}

	logger.Warn("warn line", map[string]any{
		"service":  "fake",
		"severity": "INFO",
		"message":  "fake",
		"extra":    "ok",
	})
	var row map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(stderr.Bytes()), &row); err != nil {
		t.Fatalf("unmarshal log line: %v", err)
	}
	if row["service"] != "mattermost-callback-router" || row["severity"] != "WARNING" || row["message"] != "warn line" {
		t.Fatalf("unexpected log record: %#v", row)
	}
	if row["gatewayId"] != "shared-a" || row["extra"] != "ok" {
		t.Fatalf("unexpected metadata: %#v", row)
	}
	ts, _ := row["timestamp"].(string)
	if !strings.HasSuffix(ts, "Z") {
		t.Fatalf("expected UTC Z timestamp, got %q", ts)
	}

	var infoOut, errOut bytes.Buffer
	infoLogger, err := newServiceLogger("mattermost-callback-router", nil, &infoOut, &errOut)
	if err != nil {
		t.Fatalf("newServiceLogger default: %v", err)
	}
	infoLogger.Info("callback line", nil)
	var infoRow map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(infoOut.Bytes()), &infoRow); err != nil {
		t.Fatalf("unmarshal info line: %v", err)
	}
	if infoRow["service"] != "mattermost-callback-router" || infoRow["message"] != "callback line" || infoRow["severity"] != "INFO" {
		t.Fatalf("unexpected info record: %#v", infoRow)
	}

	if _, err := newServiceLogger("mattermost-callback-router", map[string]string{"LOG_LEVEL": "bogus"}, &infoOut, &errOut); err == nil {
		t.Fatal("expected error for invalid LOG_LEVEL")
	}
}

func TestMainBootsAndListensWithMinimalEnv(t *testing.T) {
	signingKey, _ := generateTestKeyPair(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var stdout, stderr bytes.Buffer
	readyCh := make(chan net.Addr, 1)
	errCh := make(chan error, 1)

	go func() {
		errCh <- run(ctx, map[string]string{
			"K8S_NAMESPACE":            "octogee-local",
			"PORT":                     "0",
			"AGENT_CONTROL_ROUTER_KEY": signingKey,
		}, &stdout, &stderr, func(addr net.Addr) {
			readyCh <- addr
		})
	}()

	var addr net.Addr
	select {
	case addr = <-readyCh:
	case err := <-errCh:
		t.Fatalf("run failed before ready: %v (stderr=%s)", err, stderr.String())
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for server ready")
	}

	if addr == nil || addr.String() == "" {
		t.Fatalf("expected bound listener address, got %v", addr)
	}

	handler, err := newMattermostCallbackRouterHandler(serverOptions{
		env: map[string]string{
			"K8S_NAMESPACE":            "octogee-local",
			"AGENT_CONTROL_ROUTER_KEY": signingKey,
		},
	})
	if err != nil {
		t.Fatalf("newMattermostCallbackRouterHandler: %v", err)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != `{"status":"ok"}` {
		t.Fatalf("health = (%d, %q)", rec.Code, rec.Body.String())
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("run shutdown error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for graceful shutdown")
	}

	var bootLog map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &bootLog); err != nil {
		t.Fatalf("unmarshal boot log %q: %v", stdout.String(), err)
	}
	if bootLog["service"] != "mattermost-callback-router" || bootLog["namespace"] != "octogee-local" || bootLog["sha"] != "unknown" {
		t.Fatalf("unexpected boot log: %#v", bootLog)
	}
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"
)

func TestMainBootsAndListensWithOnlyNamespaceAndPort(t *testing.T) {
	var buf bytes.Buffer
	env := map[string]string{
		"K8S_NAMESPACE": "staging",
		"PORT":          "0",
		"BUILD_SHA":     "deadbeef",
	}
	logger, err := NewLogger("gateway-router", func(k string) string { return env[k] }, &buf)
	if err != nil {
		t.Fatalf("NewLogger failed: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	listened := make(chan net.Addr, 1)
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, func(k string) string { return env[k] }, logger, func(addr net.Addr) {
			listened <- addr
		})
	}()

	select {
	case addr := <-listened:
		if addr.(*net.TCPAddr).Port == 0 {
			t.Fatalf("expected non-zero bound port")
		}
	case err := <-done:
		t.Fatalf("run exited prematurely: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for server listen")
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run returned error on shutdown: %v", err)
	}

	var entry map[string]any
	line := strings.TrimSpace(buf.String())
	if err := json.Unmarshal([]byte(line), &entry); err != nil {
		t.Fatalf("invalid boot log json %q: %v", line, err)
	}
	if entry["service"] != "gateway-router" || entry["namespace"] != "staging" || entry["sha"] != "deadbeef" {
		t.Fatalf("unexpected boot log entry: %v", entry)
	}
}

func TestRunSleepHonorsDuration(t *testing.T) {
	start := time.Now()
	code := runSleep([]string{"10ms"})
	if code != 0 {
		t.Fatalf("expected exit 0, got %d", code)
	}
	if time.Since(start) < 5*time.Millisecond {
		t.Fatal("sleep returned too fast")
	}
	if code := runSleep([]string{"invalid"}); code != 2 {
		t.Fatalf("expected exit 2 for invalid duration, got %d", code)
	}
}

func TestParsePreStopSleepCommandAcceptsOnlySleep(t *testing.T) {
	dur, ok := parsePreStopSleepCommand([]string{"-c", "sleep 15"})
	if !ok || dur != "15" {
		t.Fatalf("expected ('15', true), got (%q, %v)", dur, ok)
	}
	for _, rejected := range [][]string{
		{},
		{"-c"},
		{"sleep", "15"},
		{"-c", "id"},
		{"-c", "sleep 15; id"},
		{"-c", "sleep 15 && id"},
		{"-c", "sleep 15 | cat"},
		{"-c", "sleep $(id)"},
		{"-c", "sleep 15 extra"},
	} {
		if _, ok := parsePreStopSleepCommand(rejected); ok {
			t.Fatalf("expected rejection for %v", rejected)
		}
	}
}

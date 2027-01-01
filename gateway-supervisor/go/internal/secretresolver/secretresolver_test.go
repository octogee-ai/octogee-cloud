package secretresolver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonHTTPResp(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func setupAgentsDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, sub := range []string{
		"octogee-alice-coach/agent",
		"octogee-alice-proj-garden-coach/agent",
		"octogee-bob-coach/agent",
		"main",
		"octogee-ops-gw-test",
	} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestExecuteGrammarRosterAuditCapAndFatal(t *testing.T) {
	agentsDir := setupAgentsDir(t)
	cfg := Config{
		BrokerBaseURL:   "http://broker.local",
		KSATokenPath:    "/nonexistent-ksa",
		AgentsDir:       agentsDir,
		ExpiryDir:       t.TempDir(),
		BatchDeadlineMs: 5000,
		LookupEnv:       func(string) string { return "" },
	}

	var stdout, stderr bytes.Buffer
	cfg.Stderr = &stderr
	in := `{"protocolVersion":1,"provider":"gcp-secret-manager","ids":["../../../../etc/passwd","byok-/anthropic","byok-alice-","byok-alice-anthropic-extra","completely-unrelated-secret","byok-eve-anthropic/latest","byok-alice-mistral/latest"]}`
	code := Execute(strings.NewReader(in), &stdout, &stderr, cfg)
	if code != 0 {
		t.Fatalf("code = %d", code)
	}
	var resp Response
	if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Values) != 0 || len(resp.Errors) != 7 {
		t.Fatalf("unexpected resp: %+v", resp)
	}
	for id, e := range resp.Errors {
		if !strings.HasPrefix(e.Message, "Refused by resolver:") {
			t.Fatalf("id %s error = %q", id, e.Message)
		}
	}
	if !strings.Contains(stderr.String(), "[secret-resolver/audit] reject") {
		t.Fatalf("missing audit log: %s", stderr.String())
	}

	// Reject flood cap (25 -> 10 reject lines + summary)
	stdout.Reset()
	stderr.Reset()
	flood := make([]string, 25)
	for i := range flood {
		flood[i] = fmt.Sprintf("byok-attacker%d-anthropic/latest", i)
	}
	floodBytes, _ := json.Marshal(map[string]any{"protocolVersion": 1, "ids": flood})
	Execute(bytes.NewReader(floodBytes), &stdout, &stderr, cfg)
	rejectLines := strings.Count(stderr.String(), "[secret-resolver/audit] reject id=")
	if rejectLines != 10 || !strings.Contains(stderr.String(), "reject-summary suppressed=15") {
		t.Fatalf("unexpected flood audit: lines=%d stderr=%s", rejectLines, stderr.String())
	}

	// Empty stdin -> fatal sentinel _all, exit 0
	stdout.Reset()
	stderr.Reset()
	if code := Execute(strings.NewReader("   "), &stdout, &stderr, cfg); code != 0 {
		t.Fatalf("fatal code = %d", code)
	}
	var fatalResp Response
	if err := json.Unmarshal(stdout.Bytes(), &fatalResp); err != nil {
		t.Fatal(err)
	}
	if fatalResp.Errors["_all"].Message == "" {
		t.Fatalf("missing _all error: %+v", fatalResp)
	}
}

func TestResolveBatchConcurrencyCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ids := make([]string, 84)
		for i := range ids {
			ids[i] = fmt.Sprintf("id-%d", i)
		}
		var active int32
		var peak int32
		var mu sync.Mutex

		vals, errs := ResolveBatch(context.Background(), ids, func(_ context.Context, id string) (string, error) {
			cur := atomic.AddInt32(&active, 1)
			mu.Lock()
			if cur > peak {
				peak = cur
			}
			mu.Unlock()
			time.Sleep(2 * time.Millisecond)
			atomic.AddInt32(&active, -1)
			if id == "id-83" {
				return "", errors.New("broker refused final id")
			}
			return "value-" + id, nil
		}, 10000)

		if peak != BrokerConcurrency {
			t.Fatalf("peak concurrency = %d, want %d", peak, BrokerConcurrency)
		}
		if len(vals) != 83 || errs["id-83"].Message != "broker refused final id" {
			t.Fatalf("vals=%d errs=%+v", len(vals), errs)
		}
	})
}

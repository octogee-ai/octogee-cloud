package provisioner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestSubscriptionRoutes(t *testing.T) {
	for _, provider := range []string{"device-auth", "claude-sso", "google-plan"} {
		t.Run(provider, func(t *testing.T) {
			var calls []subscriptionInput
			handler := NewHTTPHandler(ServerOptions{InternalServiceKey: "fixture", SubscriptionCall: func(_ context.Context, p string, in subscriptionInput) (json.RawMessage, error) {
				if p != provider {
					t.Fatalf("wrong manager %q", p)
				}
				calls = append(calls, in)
				if in.FlowID == "missing" {
					return nil, nil
				}
				if in.FlowID == "unavailable" {
					return nil, fmt.Errorf("private detail")
				}
				return json.RawMessage(`{"flowId":"fixture-flow"}`), nil
			}})
			check := func(method, path, body, key string, status int) {
				t.Helper()
				req := httptest.NewRequest(method, "/internal/byosub/"+provider+path, strings.NewReader(body))
				req.Header.Set(InternalServiceKeyHeader, key)
				res := httptest.NewRecorder()
				handler.ServeHTTP(res, req)
				if res.Code != status || strings.Contains(res.Body.String(), "private detail") || (status == 200 && strings.TrimSpace(res.Body.String()) != `{"flowId":"fixture-flow"}`) {
					t.Fatalf("%s: %d %s", path, res.Code, res.Body.String())
				}
			}
			check("POST", "/start", `{"agentId":"main"}`, "", 401)
			check("POST", "/start", `{"agentId":"../"}`, "fixture", 400)
			check("GET", "/status/fixture-flow", "", "", 401)
			if len(calls) > 0 {
				t.Fatal("invalid inputs reached provider")
			}
			check("POST", "/start", `{"agentId":"main"}`, "fixture", 200)
			check("GET", "/status/fixture-flow", "", "fixture", 200)
			if calls[0].Action != "start" || calls[0].AgentID != "main" || calls[1].Action != "status" || calls[1].FlowID != "fixture-flow" {
				t.Fatal("unexpected manager requests")
			}
			if provider != "device-auth" {
				check("POST", "/submit", `{"flowId":"fixture-flow","code":"test"}`, "fixture", 200)
				if calls[2].Action != "submit" || calls[2].Code != "test" {
					t.Fatal("missing submit")
				}
			}
			check("GET", "/status/missing", "", "fixture", 404)
			check("GET", "/status/unavailable", "", "fixture", 503)
		})
	}
}

func TestOpenClawSubscriptionWorker(t *testing.T) {
	root := "../../.."
	tool := filepath.Join(root, "node_modules/.bin/esbuild")
	if _, err := exec.LookPath(tool); err != nil {
		t.Skip("requires installed gateway-supervisor workspace")
	}
	dir, err := os.MkdirTemp(root, ".subscription-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	runner := filepath.Join(dir, "subscriptions.mjs")
	cmd := exec.CommandContext(t.Context(), tool, filepath.Join(root, "entrypoints/openclaw-subscriptions.ts"), "--bundle", "--platform=node", "--format=esm", "--packages=external", "--outfile="+runner)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bundle: %s: %v", out, err)
	}
	worker := subscriptionWorker{ctx: t.Context(), dir: t.TempDir(), runner: runner}
	defer worker.close()
	var wg sync.WaitGroup
	for _, provider := range []string{"device-auth", "claude-sso", "google-plan"} {
		wg.Go(func() {
			got, err := worker.call(t.Context(), provider, subscriptionInput{Action: "status", FlowID: "unknown"})
			if err != nil || string(got) != "null" {
				t.Errorf("%s status returned %s: %v", provider, got, err)
			}
		})
	}
	wg.Wait()
}

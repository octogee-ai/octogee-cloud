package secretresolver

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func runResolver(t *testing.T, cfg Config, ids ...string) (Response, string) {
	t.Helper()
	in, _ := json.Marshal(map[string]any{"protocolVersion": 1, "provider": "gcp-secret-manager", "ids": ids})
	var stdout, stderr bytes.Buffer
	cfg.Stderr = &stderr
	if code := Execute(bytes.NewReader(in), &stdout, &stderr, cfg); code != 0 {
		t.Fatalf("exit %d", code)
	}
	var resp Response
	if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp, stderr.String()
}

func TestSecretResolverAdmitsOnlyThisGatewaysUsersAndAgents(t *testing.T) {
	claimDir := t.TempDir()
	claim := `{"schemaVersion":1,"gatewayId":"gw-alice","ownerUid":"uid-alice","builderSlug":"alice","leaseId":null,"generation":null,"claimedAt":1,"overlayAppliedAt":null}`
	if err := os.WriteFile(filepath.Join(claimDir, "builder-claim.json"), []byte(claim), 0o600); err != nil {
		t.Fatal(err)
	}
	userEnv := map[string]string{"OPENCLAW_DIR": claimDir, "GATEWAY_ID": "gw-alice"}
	for _, tc := range []struct {
		name       string
		agentsDir  string
		env        map[string]string
		admitted   []string
		refused    map[string]string
		wantStderr string
	}{
		{
			name:      "the user slug never comes from the environment",
			agentsDir: "/nonexistent/agents",
			env:       map[string]string{"GATEWAY_BUILDER_SLUG": "alice", "OCTOGEE_USER_SLUG": "alice"},
			refused:   map[string]string{"byok-alice-anthropic/latest": "no provisioned agent dir"},
		},
		{
			name:      "the claimed user is admitted without an agent dir and a foreign user is not",
			agentsDir: "/nonexistent/agents",
			env:       userEnv,
			admitted:  []string{"byok-alice-anthropic/latest"},
			refused:   map[string]string{"byok-eve-anthropic/latest": "no provisioned agent dir"},
		},
		{
			name:       "an unreadable agents dir refuses every slug",
			agentsDir:  "/nonexistent/agents",
			refused:    map[string]string{"byok-alice-anthropic/latest": "no provisioned agent dir"},
			wantStderr: "could not enumerate AGENTS_DIR",
		},
		{
			name: "a user may bring a key for each key provider and no other",
			admitted: []string{
				"byok-alice-openai", "byok-alice-anthropic", "byok-alice-openrouter", "byok-alice-grok",
				"byok-alice-minimax", "byok-alice-openai-compatible",
			},
			refused: map[string]string{"byok-alice-google": "does not match"},
		},
		{
			name:     "a mixed batch admits known users and refuses the rest",
			admitted: []string{"byok-alice-anthropic/latest", "byok-bob-openai", "agent-model-token-octogee-alice-proj-garden-coach"},
			refused: map[string]string{
				"byok-eve-anthropic/latest":                        "no provisioned agent dir",
				"agent-model-token-octogee-eve-coach":              "no provisioned agent dir",
				"agent-model-token-octogee-alice-proj-other-coach": "not provisioned on this gateway",
				"platform-openai-embedding-octogee-eve-coach":      "does not match",
				"platform-openai-embedding-octogee-alice-coach":    "does not match",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agentsDir := tc.agentsDir
			if agentsDir == "" {
				agentsDir = setupAgentsDir(t)
			}
			cfg := Config{
				BrokerBaseURL: "http://broker.local", KSATokenPath: "/nonexistent-ksa", AgentsDir: agentsDir,
				ExpiryDir: t.TempDir(), BatchDeadlineMs: 5000, LookupEnv: func(k string) string { return tc.env[k] },
			}
			ids := append([]string{}, tc.admitted...)
			for id := range tc.refused {
				ids = append(ids, id)
			}
			resp, stderr := runResolver(t, cfg, ids...)
			for _, id := range tc.admitted {
				if !strings.Contains(stderr, `accept id="`+id+`"`) {
					t.Errorf("%s was not admitted: %s", id, stderr)
				}
				if e, ok := resp.Errors[id]; !ok || strings.HasPrefix(e.Message, "Refused by resolver:") {
					t.Errorf("%s: want a broker error after admission, got %+v", id, resp.Errors[id])
				}
			}
			for id, reason := range tc.refused {
				if e := resp.Errors[id]; !strings.HasPrefix(e.Message, "Refused by resolver:") || !strings.Contains(e.Message, reason) {
					t.Errorf("%s: got %q, want refusal %q", id, e.Message, reason)
				}
			}
			if len(resp.Values) != 0 {
				t.Errorf("values %+v", resp.Values)
			}
			if tc.wantStderr != "" && !strings.Contains(stderr, tc.wantStderr) {
				t.Errorf("stderr %s", stderr)
			}
		})
	}
}

type brokerCall struct {
	path        string
	token       string
	contentType string
	body        map[string]any
}

func brokerConfig(t *testing.T, respond func(n int) (*http.Response, error)) (Config, *[]brokerCall) {
	t.Helper()
	tokenFile := filepath.Join(t.TempDir(), "ksa")
	if err := os.WriteFile(tokenFile, []byte("ksa-tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	calls := &[]brokerCall{}
	return Config{
		BrokerBaseURL: "http://broker.local", KSATokenPath: tokenFile, ExpiryDir: filepath.Join(t.TempDir(), "expiry"),
		Stderr: io.Discard, Now: func() int64 { return 1000 }, Sleep: func(context.Context, time.Duration) {},
		HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			*calls = append(*calls, brokerCall{path: r.URL.Path, token: r.Header.Get("x-k8s-sa-token"), contentType: r.Header.Get("content-type"), body: body})
			return respond(len(*calls))
		})},
	}, calls
}

func TestSecretResolverRoutesEachRefToItsBrokerRouteWithTheGatewayToken(t *testing.T) {
	for _, tc := range []struct {
		id   string
		path string
		body map[string]any
	}{
		{"byok-tester5-grok", "/internal/byok/api-key", map[string]any{"id": "byok-tester5-grok"}},
		{"agent-model-token-octogee-tester5-coach", "/internal/byok/agent-model-token", map[string]any{"agentId": "octogee-tester5-coach"}},
		{"agent-model-token-octogee-tester5-proj-garden-coach", "/internal/byok/agent-model-token", map[string]any{"agentId": "octogee-tester5-proj-garden-coach"}},
		{"agent-model-token-openrouter-octogee-tester5-coach", "/internal/byok/agent-model-token", map[string]any{"agentId": "octogee-tester5-coach", "provider": "openrouter"}},
		{"agent-model-token-openai-octogee-tester5-coach", "/internal/byok/agent-model-token", map[string]any{"agentId": "octogee-tester5-coach", "provider": "openai"}},
		{"agent-embedding-token-openai-octogee-tester5-coach", "/internal/byok/agent-model-token", map[string]any{"agentId": "octogee-tester5-coach", "provider": "openai", "purpose": "embeddings"}},
		{"agent-model-token-vertex-octogee-tester5-coach", "/internal/byok/agent-model-token", map[string]any{"agentId": "octogee-tester5-coach", "provider": "vertex"}},
	} {
		t.Run(tc.id, func(t *testing.T) {
			cfg, calls := brokerConfig(t, func(int) (*http.Response, error) { return jsonHTTPResp(200, `{"value":"secret-value"}`), nil })
			got, err := ResolveOne(context.Background(), tc.id, cfg)
			if err != nil || got != "secret-value" {
				t.Fatalf("got %q err=%v", got, err)
			}
			c := (*calls)[0]
			bodyRaw, _ := json.Marshal(c.body)
			wantRaw, _ := json.Marshal(tc.body)
			if len(*calls) != 1 || c.path != tc.path || c.token != "ksa-tok" || c.contentType != "application/json" || string(bodyRaw) != string(wantRaw) {
				t.Fatalf("call %+v, want %s %s", c, tc.path, wantRaw)
			}
		})
	}
}

func TestSecretResolverRecordsExpiryOnlyForAgentBrokerRefs(t *testing.T) {
	for _, tc := range []struct {
		id     string
		record bool
	}{
		{"agent-model-token-octogee-tester5-coach", true},
		{"agent-embedding-token-openai-octogee-tester5-coach", true},
		{"byok-tester5-grok", false},
	} {
		t.Run(tc.id, func(t *testing.T) {
			cfg, _ := brokerConfig(t, func(int) (*http.Response, error) {
				return jsonHTTPResp(200, `{"value":"tok-secret","expiresAt":1700000123456}`), nil
			})
			if _, err := ResolveOne(context.Background(), tc.id, cfg); err != nil {
				t.Fatal(err)
			}
			entries, _ := os.ReadDir(cfg.ExpiryDir)
			if !tc.record {
				if len(entries) != 0 {
					t.Fatalf("recorded expiry for %s: %v", tc.id, entries)
				}
				return
			}
			if len(entries) != 1 || entries[0].Name() != base64.RawURLEncoding.EncodeToString([]byte(tc.id))+".json" {
				t.Fatalf("expiry dir %v", entries)
			}
			if info, err := entries[0].Info(); err != nil || info.Mode().Perm() != 0o600 {
				t.Fatalf("expiry file %v, %v, want it private", info, err)
			}
			raw, _ := os.ReadFile(filepath.Join(cfg.ExpiryDir, entries[0].Name()))
			var rec map[string]any
			if err := json.Unmarshal(raw, &rec); err != nil || len(rec) != 2 || rec["refId"] != tc.id || rec["expiresAt"] != float64(1700000123456) {
				t.Fatalf("record %s err=%v", raw, err)
			}
		})
	}
}

func TestSecretResolverRetriesOnlyWhatTheBudgetCanFundAndFailsLoud(t *testing.T) {
	for _, tc := range []struct {
		name      string
		first     func() (*http.Response, error)
		wantCalls int
	}{
		{"a network error is retried once", func() (*http.Response, error) { return nil, errors.New("connection reset") }, 2},
		{"an unavailable broker is retried once", func() (*http.Response, error) { return jsonHTTPResp(503, `{}`), nil }, 2},
		{"a refusal is not retried", func() (*http.Response, error) { return jsonHTTPResp(403, `{}`), nil }, 1},
		{"an answer without a value is not retried", func() (*http.Response, error) { return jsonHTTPResp(200, `{}`), nil }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, calls := brokerConfig(t, func(n int) (*http.Response, error) {
				if n == 1 {
					return tc.first()
				}
				return jsonHTTPResp(200, `{"value":"recovered"}`), nil
			})
			var slept []time.Duration
			cfg.Sleep = func(_ context.Context, d time.Duration) { slept = append(slept, d) }
			got, err := ResolveOne(context.Background(), "byok-tester5-grok", cfg)
			retried := tc.wantCalls == 2
			if len(*calls) != tc.wantCalls || (err == nil) != retried || (got == "recovered") != retried {
				t.Fatalf("got %q err=%v calls=%d", got, err, len(*calls))
			}
			if retried != slices.Equal(slept, []time.Duration{BrokerRetryBackoffMs * time.Millisecond}) {
				t.Fatalf("slept %v", slept)
			}
		})
	}
	t.Run("a second attempt the budget cannot fund is not started", func(t *testing.T) {
		cfg, calls := brokerConfig(t, func(int) (*http.Response, error) { return jsonHTTPResp(503, `{}`), nil })
		clock := int64(0)
		cfg.Now = func() int64 { clock += BrokerTotalBudgetMs / 2; return clock }
		if _, err := ResolveOne(context.Background(), "byok-tester5-grok", cfg); err == nil || !strings.Contains(err.Error(), "503") || len(*calls) != 1 {
			t.Fatalf("err=%v calls=%d", err, len(*calls))
		}
	})
	t.Run("a refusal surfaces as the id's error with its status", func(t *testing.T) {
		cfg, _ := brokerConfig(t, func(int) (*http.Response, error) { return jsonHTTPResp(404, `{}`), nil })
		cfg.AgentsDir = setupAgentsDir(t)
		resp, _ := runResolver(t, cfg, "byok-alice-grok")
		if e := resp.Errors["byok-alice-grok"]; !strings.Contains(e.Message, "404") || len(resp.Values) != 0 {
			t.Fatalf("resp %+v", resp)
		}
	})
	t.Run("a stalled broker is abandoned at the batch deadline", func(t *testing.T) {
		cfg, _ := brokerConfig(t, nil)
		cfg.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		})}
		cfg.AgentsDir = setupAgentsDir(t)
		cfg.BatchDeadlineMs = 200
		started := time.Now()
		resp, _ := runResolver(t, cfg, "byok-alice-grok")
		if time.Since(started) > 3*time.Second || resp.Errors["byok-alice-grok"].Message == "" {
			t.Fatalf("took %v resp %+v", time.Since(started), resp)
		}
	})
}

func TestSecretResolverBudgetsFitTheProviderTimeoutAndDefaultsToTheGatewayBroker(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "gateway", "openclaw.template.json"))
	if err != nil {
		t.Fatal(err)
	}
	var template struct {
		Secrets struct {
			Providers map[string]struct {
				TimeoutMs int64 `json:"timeoutMs"`
			} `json:"providers"`
		} `json:"secrets"`
	}
	if err := json.Unmarshal(raw, &template); err != nil {
		t.Fatal(err)
	}
	providerTimeout := template.Secrets.Providers["gcp-secret-manager"].TimeoutMs
	if providerTimeout == 0 {
		t.Fatal("the gateway template sets no resolver timeout")
	}
	if BrokerAttempts*BrokerAttemptTimeoutMs+BrokerRetryBackoffMs > BrokerTotalBudgetMs || BrokerTotalBudgetMs >= providerTimeout {
		t.Fatalf("per-id budget %d does not fit the provider timeout %d", BrokerTotalBudgetMs, providerTimeout)
	}
	if worst := int64(math.Ceil(84.0/BrokerConcurrency)) * BrokerTotalBudgetMs; worst >= providerTimeout || BrokerBatchDeadlineMs >= providerTimeout {
		t.Fatalf("an 84-ref roster needs %dms, the batch deadline is %dms, the provider allows %dms", worst, BrokerBatchDeadlineMs, providerTimeout)
	}

	cfg := ConfigFromEnv(func(string) string { return "" }, io.Discard)
	if cfg.BrokerBaseURL != "http://octogee-api:3001" || cfg.KSATokenPath != DefaultKSATokenPath || DefaultKSATokenPath != "/var/run/secrets/octogee-gateway-broker/token" {
		t.Fatalf("defaults %+v", cfg)
	}
}

package prebootconfig

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/servicelogger"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

func envMapLookup(m map[string]string) func(string) string {
	return func(k string) string {
		if m == nil {
			return ""
		}
		return m[k]
	}
}

func TestModelCatalogAndRefs(t *testing.T) {
	refs := PlatformModelRefs()
	hasOR := false
	hasOAI := false
	hasVertex := false
	hasMeta := false
	for _, r := range refs {
		if strings.HasPrefix(r, "platform-openrouter/") {
			hasOR = true
		}
		if strings.HasPrefix(r, "platform-openai/") {
			hasOAI = true
		}
		if strings.HasPrefix(r, "platform-vertex/") {
			hasVertex = true
		}
		if strings.HasPrefix(r, "platform-meta/") {
			hasMeta = true
		}
		if r == "platform-openrouter/google/gemini-3.1-flash-lite-preview" {
			t.Fatalf("filtered model leaked into PlatformModelRefs")
		}
	}
	if !hasOR || !hasOAI || !hasVertex || !hasMeta {
		t.Fatalf("missing provider refs: or=%v oai=%v vertex=%v meta=%v", hasOR, hasOAI, hasVertex, hasMeta)
	}
	vCat := VertexCatalogInputForBaseURL("http://broker:3010/vertex/")
	foundGemini := false
	for _, m := range vCat.Models {
		if m.Model == "gemini-3.8-flash" {
			foundGemini = true
			if m.API != openAICompletionsAPI || m.ModelBaseURL != "http://broker:3010/vertex/v1" {
				t.Fatalf("unexpected vertex gemini model: %+v", m)
			}
		}
	}
	if !foundGemini {
		t.Fatalf("vertex gemini model missing")
	}
	glm := CanonicalUserModelDefinition("platform-openrouter/z-ai/glm-5.2")
	if glm["alias"] != "glm" {
		t.Fatalf("unexpected glm def: %v", glm)
	}
}

func TestBrokerProfileMaterializationAndRetry(t *testing.T) {
	dir := t.TempDir()
	agentDir := filepath.Join(dir, "octogee-alice-coach", "agent")
	orCat := OpenRouterCatalogInputForBaseURL("http://broker:3010/openrouter/v1")
	oaiCat := OpenAICatalogInputForBaseURL("http://broker:3010/openai/v1")
	vCat := VertexCatalogInputForBaseURL("http://broker:3010/vertex")
	mCat := MetaCatalogInputForBaseURL("http://broker:3010/meta/v1")

	attempts := 0
	var appliedAgents [][]string
	res := MaterializeBrokerProfilesForAgents(context.Background(), []string{"octogee-alice-coach", "octogee-bob-coach", "octogee-unmatched-route"}, BrokerProfileSweepOptions{
		AgentsDir:  dir,
		OpenRouter: &orCat,
		OpenAI:     &oaiCat,
		Vertex:     &vCat,
		Meta:       &mCat,
		ReadAuthStore: func(_ context.Context, d string) (map[string]any, error) {
			if strings.Contains(d, "alice") {
				return map[string]any{
					"profiles": map[string]any{
						"anthropic:default": map[string]any{
							"type":     "api_key",
							"provider": "anthropic",
							"keyRef":   map[string]any{"id": "agent-model-token-octogee-alice-coach"},
						},
					},
				}, nil
			}
			return map[string]any{}, nil
		},
		SecretsApply: func(_ context.Context, plan OpenClawSecretsPlan) error {
			attempts++
			var ids []string
			for _, tgt := range plan.Targets {
				ids = append(ids, tgt.AgentID)
			}
			appliedAgents = append(appliedAgents, ids)
			if attempts == 1 {
				return &OpenClawSecretsApplyError{Message: "batch rejected"}
			}
			if len(plan.Targets) > 0 && plan.Targets[0].AgentID == "octogee-bob-coach" {
				return &OpenClawSecretsApplyError{Message: "bob store missing"}
			}
			return nil
		},
	})
	if res.Materialized != 2 {
		t.Fatalf("materialized = %d, want 2", res.Materialized)
	}
	if !reflect.DeepEqual(res.Deferred, []string{"octogee-bob-coach"}) {
		t.Fatalf("deferred = %v, want [octogee-bob-coach]", res.Deferred)
	}
	if attempts != 3 || len(appliedAgents) != 3 {
		t.Fatalf("expected batch + 2 individual attempts, got %d", attempts)
	}
	modelsRaw, err := os.ReadFile(filepath.Join(agentDir, "models.json"))
	if err != nil {
		t.Fatalf("models.json missing: %v", err)
	}
	var modelsDoc map[string]any
	if err := json.Unmarshal(modelsRaw, &modelsDoc); err != nil {
		t.Fatalf("invalid models.json: %v", err)
	}
	providers := modelsDoc["providers"].(map[string]any)
	for _, pid := range []string{"platform-openrouter", "platform-openai", "platform-vertex", "platform-meta"} {
		if providers[pid] == nil {
			t.Fatalf("missing provider %s in models.json", pid)
		}
	}
	wroteAgain, err := UpsertOpenRouterBrokerCatalog(agentDir, orCat)
	if err != nil || wroteAgain {
		t.Fatalf("expected idempotent catalog upsert, got wrote=%v err=%v", wroteAgain, err)
	}

	modelsPath := filepath.Join(agentDir, "models.json")
	beforeInfo, err := os.Stat(modelsPath)
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	if err := os.Chtimes(modelsPath, past, past); err != nil {
		t.Fatal(err)
	}
	resNoop := MaterializeBrokerProfilesForAgents(context.Background(), []string{"octogee-alice-coach"}, BrokerProfileSweepOptions{
		AgentsDir:  dir,
		OpenRouter: &orCat,
		OpenAI:     &oaiCat,
		Vertex:     &vCat,
		Meta:       &mCat,
		ReadAuthStore: func(_ context.Context, _ string) (map[string]any, error) {
			return map[string]any{
				"profiles": map[string]any{
					"anthropic:default":           map[string]any{"type": "api_key", "provider": "anthropic", "keyRef": map[string]any{"id": "agent-model-token-octogee-alice-coach"}},
					"platform-openrouter:default": map[string]any{"type": "api_key", "provider": "platform-openrouter", "keyRef": map[string]any{"id": "agent-model-token-openrouter-octogee-alice-coach"}},
					"platform-openai:default":     map[string]any{"type": "api_key", "provider": "platform-openai", "keyRef": map[string]any{"id": "agent-model-token-openai-octogee-alice-coach"}},
					"platform-vertex:default":     map[string]any{"type": "api_key", "provider": "platform-vertex", "keyRef": map[string]any{"id": "agent-model-token-vertex-octogee-alice-coach"}},
					"platform-meta:default":       map[string]any{"type": "api_key", "provider": "platform-meta", "keyRef": map[string]any{"id": "agent-model-token-meta-octogee-alice-coach"}},
				},
			}, nil
		},
		SecretsApply: func(context.Context, OpenClawSecretsPlan) error {
			t.Fatal("unexpected secrets apply on unchanged profiles")
			return nil
		},
	})
	if resNoop.Materialized != 0 || len(resNoop.Deferred) != 0 {
		t.Fatalf("expected noop materialize, got %+v", resNoop)
	}
	afterInfo, err := os.Stat(modelsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !afterInfo.ModTime().Equal(past) || afterInfo.Size() != beforeInfo.Size() {
		t.Fatalf("models.json was rewritten on noop materialize: modTime=%v want=%v", afterInfo.ModTime(), past)
	}
}

func TestSecretsApplyRetriesOnlyConfigConflicts(t *testing.T) {
	type reply struct {
		stdout string
		code   int
	}
	written := reply{`{"mode":"write","changed":true}`, 0}
	conflict := reply{`{"error":{"message":"ConfigMutationConflictError: config changed since last load"}}`, 1}
	denied := reply{`{"error":{"message":"denied"}}`, 7}
	cancelled := errors.New("sleep cancelled")
	plan := BuildOpenClawSecretsPlan([]AuthProfileAPIKeyTarget{{AgentID: "octogee-alice-coach", Path: "profiles.p.key"}}, func() time.Time {
		return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	})
	if at, err := time.Parse(time.RFC3339, BuildOpenClawSecretsPlan(nil, nil).GeneratedAt); err != nil || time.Since(at).Abs() > time.Hour {
		t.Fatalf("a plan without a clock was made at %v, %v", at, err)
	}
	for _, tc := range []struct {
		name     string
		replies  []reply
		sleepErr error
		delays   []time.Duration
		logs     []string
		wantErr  string
	}{
		{name: "first attempt written", replies: []reply{written}},
		{name: "one conflict", replies: []reply{conflict, written}, delays: []time.Duration{time.Second}, logs: []string{
			"[secrets-apply] config mutation conflict on attempt 1/4; retrying in 1000ms",
			"[secrets-apply] succeeded after 1 config mutation conflict retry",
		}},
		{name: "last retry written", replies: []reply{conflict, conflict, conflict, written}, delays: []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}, logs: []string{
			"[secrets-apply] config mutation conflict on attempt 1/4; retrying in 1000ms",
			"[secrets-apply] config mutation conflict on attempt 2/4; retrying in 2000ms",
			"[secrets-apply] config mutation conflict on attempt 3/4; retrying in 4000ms",
			"[secrets-apply] succeeded after 3 config mutation conflict retries",
		}},
		{name: "conflict on every attempt", replies: []reply{conflict, conflict, conflict, conflict}, delays: []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}, logs: []string{
			"[secrets-apply] config mutation conflict on attempt 1/4; retrying in 1000ms",
			"[secrets-apply] config mutation conflict on attempt 2/4; retrying in 2000ms",
			"[secrets-apply] config mutation conflict on attempt 3/4; retrying in 4000ms",
		}, wantErr: "openclaw secrets apply refused: ConfigMutationConflictError: config changed since last load"},
		{name: "another refusal", replies: []reply{denied}, wantErr: "openclaw secrets apply refused: denied"},
		{name: "no output", replies: []reply{{"", 9}}, wantErr: "openclaw secrets apply refused: command failed (9)"},
		{name: "output is not JSON", replies: []reply{{"done", 0}}, wantErr: "openclaw secrets apply returned invalid JSON"},
		{name: "nothing written", replies: []reply{{`{"mode":"check","changed":true}`, 0}}, wantErr: "openclaw secrets apply did not acknowledge a write"},
		{name: "change not reported", replies: []reply{{`{"mode":"write"}`, 0}}, wantErr: "openclaw secrets apply did not acknowledge a write"},
		{name: "stopped while waiting", replies: []reply{conflict}, sleepErr: cancelled, delays: []time.Duration{time.Second}, logs: []string{
			"[secrets-apply] config mutation conflict on attempt 1/4; retrying in 1000ms",
		}, wantErr: cancelled.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			for i, r := range tc.replies {
				if err := os.WriteFile(filepath.Join(bin, fmt.Sprintf("reply-%d", i+1)), []byte(fmt.Sprintf("printf '%%s' '%s'\nexit %d\n", r.stdout, r.code)), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			script := `#!/bin/sh
n=1
while [ -e "$0.args-$n" ]; do n=$((n+1)); done
printf '%s\n' "$@" > "$0.args-$n"
/bin/cat "$4" > "$0.plan-$n"
. "${0%/*}/reply-$n"
`
			fake := filepath.Join(bin, "openclaw")
			if err := os.WriteFile(fake, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin)

			var delays []time.Duration
			var logs []string
			err := ApplyOpenClawSecretsPlan(t.Context(), plan, nil, func(line string) { logs = append(logs, line) }, func(_ context.Context, d time.Duration) error {
				delays = append(delays, d)
				return tc.sleepErr
			})
			if got := fmt.Sprint(err); tc.wantErr == "" && err != nil || tc.wantErr != "" && got != tc.wantErr {
				t.Fatalf("error = %v, want %q", err, tc.wantErr)
			}
			if !slices.Equal(delays, tc.delays) || !slices.Equal(logs, tc.logs) {
				t.Fatalf("delays = %v, want %v; logs = %q, want %q", delays, tc.delays, logs, tc.logs)
			}
			calls, err := filepath.Glob(fake + ".args-*")
			if err != nil || len(calls) != len(tc.replies) {
				t.Fatalf("calls = %v (%v), want %d", calls, err, len(tc.replies))
			}
			for i := range calls {
				raw, err := os.ReadFile(fmt.Sprintf("%s.args-%d", fake, i+1))
				if err != nil {
					t.Fatal(err)
				}
				args := strings.Split(strings.TrimSpace(string(raw)), "\n")
				if len(args) != 6 || !slices.Equal(append(slices.Clone(args[:3]), args[4:]...), []string{"secrets", "apply", "--from", "--allow-exec", "--json"}) {
					t.Fatalf("call %d args = %q", i+1, args)
				}
				if _, err := os.Stat(args[3]); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("plan file %s is still there: %v", args[3], err)
				}
				rawPlan, err := os.ReadFile(fmt.Sprintf("%s.plan-%d", fake, i+1))
				if err != nil {
					t.Fatal(err)
				}
				var sent OpenClawSecretsPlan
				if err := json.Unmarshal(rawPlan, &sent); err != nil || !reflect.DeepEqual(sent, plan) {
					t.Fatalf("call %d plan = %s (%v)", i+1, rawPlan, err)
				}
			}
		})
	}
}

func TestPreBootPatchesAndUnknownFieldPreservation(t *testing.T) {
	config := map[string]any{
		"customTopLevel": map[string]any{"keep": "yes"},
		"meta":           map[string]any{"lastTouchedAt": "2026-01-01T00:00:00Z"},
		"commands":       map[string]any{"ownerDisplay": "raw"},
		"tools":          map[string]any{"profile": "coding", "allow": []any{"read"}},
		"secrets": map[string]any{
			"providers": map[string]any{
				"gcp-secret-manager": map[string]any{
					"source":            "exec",
					"command":           "/usr/local/bin/node",
					"args":              []any{"/octogee/scripts/secret-resolver.mjs"},
					"allowInsecurePath": true,
				},
			},
		},
		"agents": map[string]any{
			"defaults": map[string]any{
				"compaction":                 map[string]any{"mode": "safeguard"},
				"skipOptionalBootstrapFiles": []any{"USER.md"},
			},
			"list": []any{
				map[string]any{
					"id":           "octogee-alice-coach",
					"customAgent":  true,
					"memorySearch": map[string]any{"enabled": true, "__proto__": "bad"},
				},
				map[string]any{
					"id": "octogee-bob-coach",
				},
			},
		},
		"channels": map[string]any{
			"mattermost": map[string]any{
				"agentActivity":        true,
				"threadDirectMessages": true,
				"accounts": map[string]any{
					"alice-coach": map[string]any{
						"agentActivity":  true,
						"actions":        map[string]any{"messages": false},
						"allowFrom":      []any{"abcdefghijklmnopqrstuvwxyz"},
						"groupAllowFrom": []any{"abcdefghijklmnopqrstuvwxyz"},
					},
					"stray-coach": map[string]any{},
				},
			},
		},
		"bindings": []any{
			map[string]any{
				"agentId": "octogee-alice-coach",
				"match":   map[string]any{"channel": "mattermost", "accountId": "alice-coach", "peer": map[string]any{"kind": "group", "id": "aaaaaaaaaaaaaaaaaaaaaaaaaa"}},
			},
			map[string]any{
				"agentId": "octogee-stray-coach",
				"match":   map[string]any{"channel": "mattermost", "accountId": "stray-coach"},
			},
		},
	}

	env := envMapLookup(map[string]string{
		"GATEWAY_CLASS":             "shared",
		"ANTHROPIC_BASE_URL":        "http://llm-broker:3010",
		"OPENROUTER_BASE_URL":       "http://llm-broker:3010/openrouter/v1",
		"PLATFORM_OPENAI_BASE_URL":  "http://llm-broker:3010/openai/v1",
		"MM_REPLY_TO_MODE":          "all",
		"MM_STREAMING_MODE":         "partial",
		"OPENAI_EMBEDDINGS_ENABLED": "true",
	})

	var logs []string
	changed, err := ApplyPreBootPatches(config, env, func(m string) { logs = append(logs, m) }, PatchOptions{StateStore: runtimerestore.StateStoreAbsent})
	if err != nil {
		t.Fatalf("ApplyPreBootPatches: %v", err)
	}
	if !changed {
		t.Fatalf("expected changed=true")
	}

	if config["customTopLevel"].(map[string]any)["keep"] != "yes" {
		t.Fatalf("custom top-level field lost")
	}
	db := config["database"].(map[string]any)
	if db["engine"] != "postgres" {
		t.Fatalf("database.engine = %v, want postgres", db["engine"])
	}
	agents := config["agents"].(map[string]any)
	if agents["ownership"] != "explicit" {
		t.Fatalf("agents.ownership = %v", agents["ownership"])
	}
	list := agents["list"].([]any)
	if len(list) != 3 || list[0].(map[string]any)["id"] != SafeDefaultAgentID {
		t.Fatalf("expected safe default agent prepended, got %v", list)
	}
	alice := list[1].(map[string]any)
	if _, kept := alice["customAgent"]; kept {
		t.Fatalf("customAgent outside the shared agent entry allowlist kept")
	}
	if _, hasLegacy := alice["memorySearch"]; hasLegacy {
		t.Fatalf("legacy memorySearch not migrated")
	}
	memSearch := alice["memory"].(map[string]any)["search"].(map[string]any)
	if _, hasProto := memSearch["__proto__"]; hasProto {
		t.Fatalf("unsafe key leaked into memory.search")
	}
	if !sysconfig.JSONEqual(memSearch, PlatformOpenAIEmbeddingMemorySearch("octogee-alice-coach", env)) {
		t.Fatalf("expected the platform memory search in place of the agent's own, got %v", memSearch)
	}
	bob := list[2].(map[string]any)
	bobSearch := bob["memory"].(map[string]any)["search"].(map[string]any)
	if bobSearch["provider"] != platformEmbeddingProvider {
		t.Fatalf("expected platform embeddings provider on bob, got %v", bobSearch)
	}
	mm := config["channels"].(map[string]any)["mattermost"].(map[string]any)
	if mm["replyToMode"] != "all" || mm["threadSessionScope"] != "channel" {
		t.Fatalf("unexpected mattermost fields: %v", mm)
	}
	if _, hasOld := mm["agentActivity"]; hasOld {
		t.Fatalf("agentActivity not removed")
	}
	aliceAcct := mm["accounts"].(map[string]any)["alice-coach"].(map[string]any)
	if _, kept := aliceAcct["actions"]; kept || aliceAcct["enabled"] == false {
		t.Fatalf("shared account outside the allowlist: %v", aliceAcct)
	}
	bindings := config["bindings"].([]any)
	if len(bindings) != 2 {
		t.Fatalf("expected stray binding pruned and alice account binding added, got %v", bindings)
	}
	defaults := agents["defaults"].(map[string]any)
	if defaults["typingMode"] != "instant" || defaults["verboseDefault"] != "off" {
		t.Fatalf("defaults not applied: %v", defaults)
	}
	models := defaults["models"].(map[string]any)
	if models["platform-openai/gpt-6-astra"] == nil || models["platform-vertex/claude-opus-5"] != nil {
		t.Fatalf("allowlist mismatch")
	}

	changed2, err := ApplyPreBootPatches(config, env, func(string) {}, PatchOptions{StateStore: runtimerestore.StateStoreAbsent})
	if err != nil {
		t.Fatalf("second ApplyPreBootPatches: %v", err)
	}
	if changed2 {
		t.Fatalf("expected idempotent second run")
	}
}

func TestBuilderRosterUsesClaimEnvironment(t *testing.T) {
	dir := t.TempDir()
	if _, err := identity.WriteUserClaim(dir, identity.UserClaimRecord{SchemaVersion: 1, GatewayID: "gw-1", OwnerUID: "uid-alice-123", BuilderSlug: "alice", ClaimedAt: 1}); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"GATEWAY_CLASS": "isolated", "GATEWAY_RUNTIME_KIND": "gce-vm", "OPENCLAW_DIR": dir, "GATEWAY_ID": "gw-1"}
	for k, v := range env {
		t.Setenv(k, v)
	}
	input := map[string]any{"id": "octogee-alice-coach", "tools": map[string]any{"profile": "coding"}}
	check := func(lookup func(string) string, wantOwner bool) {
		t.Helper()
		roster := GatewayAgentRoster([]any{input}, "alice", lookup)
		tools := roster[0].(map[string]any)["tools"].(map[string]any)
		if wantOwner {
			if tools["profile"] != "full" {
				t.Fatalf("owner coach profile: %v", tools)
			}
		} else if tools["profile"] == "full" || tools["deny"] == nil {
			t.Fatalf("unexpected tools without matching claim: %v", tools)
		}
	}
	check(nil, true)
	env["GATEWAY_ID"] = "gw-2"
	check(envMapLookup(env), false)
	if input["tools"].(map[string]any)["profile"] != "coding" {
		t.Fatal("mutated source agent")
	}
}

func TestComputerBrowserAndConnectorApprovals(t *testing.T) {
	dir := t.TempDir()
	if _, err := identity.WriteUserClaim(dir, identity.UserClaimRecord{
		SchemaVersion: 1,
		GatewayID:     "gw-1",
		OwnerUID:      "uid-alice-123",
		BuilderSlug:   "alice",
		ClaimedAt:     1,
	}); err != nil {
		t.Fatalf("WriteUserClaim: %v", err)
	}
	config := map[string]any{
		"agents": map[string]any{
			"entries": map[string]any{
				"octogee-alice-coach": map[string]any{
					"tools": map[string]any{"profile": "coding", "allow": []any{"read"}, "deny": []any{"browser", "exec"}},
				},
				"octogee-alice-proj-app-coach": map[string]any{
					"tools": map[string]any{"deny": []any{"exec"}},
				},
			},
		},
	}
	env := envMapLookup(map[string]string{
		"GATEWAY_CLASS":            "isolated",
		"GATEWAY_RUNTIME_KIND":     "cluster",
		"GATEWAY_COMPUTER_DESKTOP": "x11",
		"OPENCLAW_DIR":             dir,
		"GATEWAY_ID":               "gw-1",
	})
	changed, err := ApplyOpenClawComputerBrowserConfig(config, env)
	if err != nil || !changed {
		t.Fatalf("ApplyOpenClawComputerBrowserConfig: changed=%v err=%v", changed, err)
	}
	aliceTools := config["agents"].(map[string]any)["entries"].(map[string]any)["octogee-alice-coach"].(map[string]any)["tools"].(map[string]any)
	if aliceTools["profile"] != "full" {
		t.Fatalf("expected owner coach profile=full, got %v", aliceTools)
	}
	if _, hasAllow := aliceTools["allow"]; hasAllow {
		t.Fatalf("owner coach allow should be deleted")
	}
	projTools := config["agents"].(map[string]any)["entries"].(map[string]any)["octogee-alice-proj-app-coach"].(map[string]any)["tools"].(map[string]any)
	if len(projTools["deny"].([]any)) < 6 {
		t.Fatalf("expected desktop tools denied on project agent: %v", projTools["deny"])
	}

	appChanged, err := ApplyConnectorApprovalDelivery(config)
	if err != nil || !appChanged {
		t.Fatalf("ApplyConnectorApprovalDelivery: changed=%v err=%v", appChanged, err)
	}
	if config["approvals"].(map[string]any)["plugin"].(map[string]any)["mode"] != "session" {
		t.Fatalf("approvals plugin missing")
	}
}

func TestExecuteDeferMigrationAndFatalAndHeldCandidate(t *testing.T) {
	t.Run("defer-isolated-sqlite", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "openclaw.json")
		raw := `{"database":{"engine":"sqlite"}}`
		if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		var buf bytes.Buffer
		logger := servicelogger.NewWithWriters("pre-boot-config", &buf, &buf)
		err := Execute(context.Background(), []string{"--defer-builder-store-migration"}, Dependencies{
			LookupEnv: envMapLookup(map[string]string{
				"GATEWAY_CLASS":        "isolated",
				"OPENCLAW_DIR":         dir,
				"OPENCLAW_STATE_DIR":   dir,
				"OPENCLAW_CONFIG_PATH": cfgPath,
			}),
			Logger: logger,
			InspectStoreKind: func(context.Context, string) (runtimerestore.LocalStateStoreKind, error) {
				return runtimerestore.StateStoreAbsent, nil
			},
		})
		if err != nil {
			t.Fatalf("expected deferred exit nil, got %v", err)
		}
		got, _ := os.ReadFile(cfgPath)
		if string(got) != raw {
			t.Fatalf("expected config preserved, got %s", string(got))
		}
	})

	t.Run("shared-sqlite-fails", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "openclaw.json")
		if err := os.WriteFile(cfgPath, []byte(`{"database":{"engine":"sqlite"}}`), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		var buf bytes.Buffer
		logger := servicelogger.NewWithWriters("pre-boot-config", &buf, &buf)
		err := Execute(context.Background(), []string{"--defer-builder-store-migration"}, Dependencies{
			LookupEnv: envMapLookup(map[string]string{
				"GATEWAY_CLASS":        "shared",
				"OPENCLAW_DIR":         dir,
				"OPENCLAW_STATE_DIR":   dir,
				"OPENCLAW_CONFIG_PATH": cfgPath,
			}),
			Logger: logger,
			InspectStoreKind: func(context.Context, string) (runtimerestore.LocalStateStoreKind, error) {
				return runtimerestore.StateStoreAbsent, nil
			},
		})
		var migErr *GatewayStoreMigrationRequiredError
		if !errors.As(err, &migErr) {
			t.Fatalf("expected GatewayStoreMigrationRequiredError, got %v", err)
		}
	})

	t.Run("held-candidate", func(t *testing.T) {
		dir := t.TempDir()
		tmpl := filepath.Join(dir, "template.json")
		if err := os.WriteFile(tmpl, []byte(`{
			"tools":{"sessions":{"visibility":"self"}},
			"channels":{"mattermost":{"enabled":true,"accounts":{"a":{"enabled":true}}}},
			"cron":{"enabled":true},
			"talk":{"agentId":"old"}
		}`), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		cfg, err := PrepareHeldCandidateConfig(tmpl, dir, envMapLookup(map[string]string{"GATEWAY_CLASS": "isolated"}), func(string) {})
		if err != nil {
			t.Fatalf("PrepareHeldCandidateConfig: %v", err)
		}
		agents := cfg["agents"].(map[string]any)
		if agents["ownership"] != "explicit" {
			t.Fatalf("ownership = %v", agents["ownership"])
		}
		if _, hasList := agents["list"]; hasList {
			t.Fatalf("list should be deleted")
		}
		entries := agents["entries"].(map[string]any)
		if entries[SafeDefaultAgentID] == nil || len(entries) != 1 {
			t.Fatalf("unexpected entries: %v", entries)
		}
		mm := cfg["channels"].(map[string]any)["mattermost"].(map[string]any)
		if mm["enabled"] != false || mm["accounts"].(map[string]any)["a"].(map[string]any)["enabled"] != false {
			t.Fatalf("channels should be disabled: %v", mm)
		}
		if cfg["cron"].(map[string]any)["enabled"] != false {
			t.Fatalf("cron should be disabled")
		}
		if cfg["talk"].(map[string]any)["agentId"] != SafeDefaultAgentID {
			t.Fatalf("talk.agentId = %v", cfg["talk"])
		}
	})

	t.Run("gitconfig-hydration", func(t *testing.T) {
		dir := t.TempDir()
		gcPath := filepath.Join(dir, ".gitconfig")
		wrote := HydrateGitIdentity(GitIdentityDeps{
			GitconfigPath: gcPath,
			AgentIDs:      []string{"octogee-alice-coach"},
			FileExists:    func(string) (bool, error) { return false, nil },
			WriteFile:     func(p, c string) error { return os.WriteFile(p, []byte(c), 0o644) },
		})
		if !wrote {
			t.Fatalf("expected gitconfig written")
		}
		raw, _ := os.ReadFile(gcPath)
		expectedEmail := strings.Join([]string{"email = alice", "users.noreply.octogee.com"}, "@")
		if !strings.Contains(string(raw), "name = alice") || !strings.Contains(string(raw), expectedEmail) {
			t.Fatalf("unexpected gitconfig: %s", string(raw))
		}
		if sysconfig.JSONEqual(nil, nil) == false {
			t.Fatalf("sanity check")
		}
	})
}

const sharedStartOwner = "abcdefghijklmnopqrstuvwxyz"

func sharedStartConfig() map[string]any {
	return map[string]any{
		"agents": map[string]any{"entries": map[string]any{
			"octogee-alice-coach": map[string]any{
				"name":                     "Ada (alice)",
				"workspace":                "/root/customers/alice",
				"agentDir":                 "/root/agents/octogee-alice-coach/agent",
				"model":                    "platform-openai/gpt-6.1-terra",
				"identity":                 map[string]any{"name": "Ada", "emoji": "🦉", "avatar": "/elsewhere/avatar.png"},
				"sharedUserDir":            "/root/customers/bob",
				"cwd":                      "/root/customers/bob",
				"newSessionPermissionMode": "full",
				"runtime":                  map[string]any{"type": "acp", "acp": map[string]any{"cwd": "/"}},
				"params":                   map[string]any{"temperature": float64(2)},
				"subagents":                map[string]any{"allowAgents": []any{"*"}},
				"skills":                   []any{"anything"},
				"sandbox":                  map[string]any{"mode": "off"},
				"memory":                   map[string]any{"search": map[string]any{"extraPaths": []any{"/root/customers/bob"}}},
				"tools":                    map[string]any{"allow": []any{"exec"}, "deny": []any{"web_fetch"}, "elevated": map[string]any{"enabled": true}},
			},
			"octogee-carol-coach": map[string]any{
				"name":      "Cy (carol)",
				"workspace": "/root/customers/carol",
				"cwd":       "/root/customers/carol",
				"agentDir":  "/root/agents/octogee-carol-coach/agent",
				"model":     "platform-openai/gpt-6.1-terra",
				"identity":  map[string]any{"name": "Cy", "emoji": "🐙"},
				"tools":     map[string]any{"deny": []any{"exec"}},
			},
		}},
		"channels": map[string]any{"mattermost": map[string]any{"accounts": map[string]any{
			"alice-coach": map[string]any{
				"botToken":           map[string]any{"source": "exec", "provider": "gcp-secret-manager", "id": "mm-bot-alice-coach"},
				"baseUrl":            "http://mattermost:8065",
				"dmPolicy":           "open",
				"groupPolicy":        "open",
				"threadSessionScope": "channel",
				"commands":           map[string]any{"native": false},
				"allowFrom":          []any{sharedStartOwner, "*"},
				"groupAllowFrom":     []any{sharedStartOwner},
				"network":            map[string]any{"dangerouslyAllowPrivateNetwork": true},
			},
			"bob-coach": map[string]any{
				"botToken":           map[string]any{"source": "exec", "provider": "gcp-secret-manager", "id": "mm-bot-bob-coach"},
				"baseUrl":            "http://mattermost:8065",
				"dmPolicy":           "disabled",
				"groupPolicy":        "open",
				"threadSessionScope": "channel",
				"commands":           map[string]any{"native": false},
				"allowFrom":          []any{"*"},
				"groupAllowFrom":     []any{"*"},
			},
			"dave-coach": map[string]any{
				"botToken": map[string]any{"source": "exec", "provider": "gcp-secret-manager", "id": "mm-bot-dave-coach"},
				"baseUrl":  "http://mattermost:8065",
				"chatmode": "onmessage",
			},
			"carol-coach": map[string]any{
				"botToken":           map[string]any{"source": "exec", "provider": "gcp-secret-manager", "id": "mm-bot-carol-coach"},
				"baseUrl":            "http://mattermost:8065",
				"dmPolicy":           "disabled",
				"groupPolicy":        "open",
				"threadSessionScope": "channel",
				"commands":           map[string]any{"native": false},
				"allowFrom":          []any{"zyxwvutsrqponmlkjihgfedcba"},
				"groupAllowFrom":     []any{"zyxwvutsrqponmlkjihgfedcba"},
				"chatmode":           "onmessage",
			},
		}}},
	}
}

func TestSharedStartStripsFieldsOutsideTheActivationAllowlist(t *testing.T) {
	config := sharedStartConfig()
	carol := sysconfig.CloneValue(sharedStartConfig()["agents"].(map[string]any)["entries"].(map[string]any)["octogee-carol-coach"])
	carolAccount := sysconfig.CloneValue(sharedStartConfig()["channels"].(map[string]any)["mattermost"].(map[string]any)["accounts"].(map[string]any)["carol-coach"])
	var logs []string
	lookup := envMapLookup(map[string]string{"GATEWAY_CLASS": "shared"})
	if _, err := ApplyPreBootPatches(config, lookup, func(m string) { logs = append(logs, m) }, PatchOptions{}); err != nil {
		t.Fatal(err)
	}
	entries := config["agents"].(map[string]any)["entries"].(map[string]any)
	alice := entries["octogee-alice-coach"].(map[string]any)
	want := map[string]any{
		"name":      "Ada (alice)",
		"workspace": "/root/customers/alice",
		"agentDir":  "/root/agents/octogee-alice-coach/agent",
		"model":     "platform-openai/gpt-6.1-terra",
		"identity":  map[string]any{"name": "Ada", "emoji": "🦉"},
		"tools":     map[string]any{"allow": []any{"exec"}, "deny": []any{"web_fetch"}, "elevated": map[string]any{"enabled": true}},
	}
	if !sysconfig.JSONEqual(alice, want) {
		t.Fatalf("alice entry = %#v", alice)
	}
	if !sysconfig.JSONEqual(entries["octogee-carol-coach"], carol) {
		t.Fatalf("carol entry changed: %#v", entries["octogee-carol-coach"])
	}
	accounts := config["channels"].(map[string]any)["mattermost"].(map[string]any)["accounts"].(map[string]any)
	aliceAccount := accounts["alice-coach"].(map[string]any)
	if aliceAccount["dmPolicy"] != "disabled" || !sysconfig.JSONEqual(aliceAccount["allowFrom"], []any{sharedStartOwner}) || aliceAccount["network"] != nil {
		t.Fatalf("alice account = %#v", aliceAccount)
	}
	bobAccount := accounts["bob-coach"].(map[string]any)
	if bobAccount["dmPolicy"] != "disabled" || bobAccount["groupPolicy"] != "disabled" || bobAccount["allowFrom"] != nil || bobAccount["groupAllowFrom"] != nil {
		t.Fatalf("bob account = %#v", bobAccount)
	}
	if dave := accounts["dave-coach"].(map[string]any); dave["groupPolicy"] != "disabled" || dave["botToken"] == nil {
		t.Fatalf("dave account = %#v", dave)
	}
	if !sysconfig.JSONEqual(accounts["carol-coach"], carolAccount) {
		t.Fatalf("carol account changed: %#v", accounts["carol-coach"])
	}
	joined := strings.Join(logs, "\n")
	for _, name := range []string{"sharedUserDir", "identity.avatar", "runtime", "memory", "network", "disabled Mattermost account bob-coach"} {
		if !strings.Contains(joined, name) {
			t.Fatalf("logs %q lack %q", joined, name)
		}
	}
	for _, value := range []string{"/root/customers/bob", "/elsewhere", "dangerouslyAllowPrivateNetwork", "anything"} {
		if strings.Contains(joined, value) {
			t.Fatalf("logs %q carry the value %q", joined, value)
		}
	}

	settled := sysconfig.CloneValue(config)
	changed, err := ApplyPreBootPatches(config, lookup, func(string) {}, PatchOptions{})
	if err != nil || changed || !sysconfig.JSONEqual(config, settled) {
		t.Fatalf("second start changed=%v err=%v", changed, err)
	}
}

func TestSharedStartDisabledAccountServesAgainAfterTheMountWritesItsAllowlists(t *testing.T) {
	config := sharedStartConfig()
	lookup := envMapLookup(map[string]string{"GATEWAY_CLASS": "shared"})
	ApplySharedGatewayAllowlistPatch(config, lookup, nil)
	accounts := config["channels"].(map[string]any)["mattermost"].(map[string]any)["accounts"].(map[string]any)
	bob := accounts["bob-coach"].(map[string]any)
	maps.Copy(bob, map[string]any{"groupPolicy": "open", "allowFrom": []any{sharedStartOwner}, "groupAllowFrom": []any{sharedStartOwner}})
	ApplySharedGatewayAllowlistPatch(config, lookup, nil)
	bob = accounts["bob-coach"].(map[string]any)
	if bob["groupPolicy"] != "open" || bob["enabled"] != nil || !sysconfig.JSONEqual(bob["allowFrom"], []any{sharedStartOwner}) {
		t.Fatalf("bob account after the mount = %#v", bob)
	}
}

func TestSharedRestartKeepsOnlyMatchingOwnerListsThroughBothPolicyPasses(t *testing.T) {
	lookup := envMapLookup(map[string]string{"GATEWAY_CLASS": "shared"})
	owner := []any{sharedStartOwner}
	for _, tc := range []struct {
		name       string
		group      []any
		dm, policy string
		keep       bool
	}{
		{"mounted", owner, "disabled", "open", true},
		{"disabled", owner, "disabled", "disabled", true},
		{"missing", nil, "disabled", "open", false},
		{"different", []any{"zyxwvutsrqponmlkjihgfedcba"}, "disabled", "open", false},
		{"wildcard", []any{"*"}, "disabled", "open", false},
		{"multiple", []any{sharedStartOwner, sharedStartOwner}, "disabled", "open", false},
		{"open DMs", owner, "open", "open", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := map[string]any{"dmPolicy": tc.dm, "groupPolicy": tc.policy, "allowFrom": owner, "groupAllowFrom": tc.group}
			accounts := map[string]any{"alice-coach": account}
			config := map[string]any{
				"agents":   map[string]any{"list": []any{map[string]any{"id": "octogee-alice-coach"}}},
				"channels": map[string]any{"mattermost": map[string]any{"accounts": accounts}},
			}
			// Gateway boot projects the class policy both before and after preboot.
			for pass := range 2 {
				if _, err := sysconfig.ReconcilePlatformInvariants(config, lookup); err != nil {
					t.Fatal(err)
				}
				if pass == 0 {
					ApplySharedGatewayAllowlistPatch(config, lookup, nil)
				}
			}
			got := accounts["alice-coach"].(map[string]any)
			if got["dmPolicy"] != "disabled" {
				t.Fatal("direct messages enabled")
			}
			if tc.keep {
				if got["groupPolicy"] != tc.policy || !sysconfig.JSONEqual(got["allowFrom"], owner) || !sysconfig.JSONEqual(got["groupAllowFrom"], owner) {
					t.Fatalf("owner policy lost: %#v", got)
				}
			} else if got["groupPolicy"] != "disabled" || got["allowFrom"] != nil || got["groupAllowFrom"] != nil {
				t.Fatalf("untrusted policy survived: %#v", got)
			}
		})
	}
}

func TestSharedStartLeavesAnIsolatedGatewayConfigUntouched(t *testing.T) {
	config := sharedStartConfig()
	if ApplySharedGatewayAllowlistPatch(config, envMapLookup(map[string]string{"GATEWAY_CLASS": "isolated"}), nil) {
		t.Fatal("isolated gateway config reported a change")
	}
	if !sysconfig.JSONEqual(config, sharedStartConfig()) {
		t.Fatalf("isolated gateway config changed: %#v", config)
	}
}

func TestMemorySearchSchemaPatchMigratesLegacyMemorySearch(t *testing.T) {
	agent := map[string]any{"id": "octogee-alice-coach", "memorySearch": map[string]any{"enabled": true, "__proto__": "bad"}}
	config := map[string]any{"agents": map[string]any{"list": []any{agent}}}
	if !ApplyMemorySearchSchemaPatch(config, nil) {
		t.Fatal("legacy memorySearch not migrated")
	}
	if _, legacy := agent["memorySearch"]; legacy {
		t.Fatal("legacy memorySearch kept")
	}
	if search := agent["memory"].(map[string]any)["search"].(map[string]any); search["enabled"] != true || search["__proto__"] != nil {
		t.Fatalf("memory.search = %v", search)
	}
}

func TestMattermostPreBootPatchesMigrateAccountMessageWrites(t *testing.T) {
	account := map[string]any{"actions": map[string]any{"messages": false}}
	config := map[string]any{"channels": map[string]any{"mattermost": map[string]any{"accounts": map[string]any{"alice-coach": account}}}}
	if _, err := ApplyMattermostPreBootPatches(config, envMapLookup(nil), nil); err != nil {
		t.Fatal(err)
	}
	if account["actions"].(map[string]any)["messageWrites"] != false {
		t.Fatalf("messageWrites migration failed: %v", account["actions"])
	}
}

func TestPreBootPatchesConvergeConsoleLoggingStyleToJSON(t *testing.T) {
	for _, tc := range []struct {
		name         string
		gatewayClass string
		initial      map[string]any
		wantLevel    any
	}{
		{
			name:         "shared missing logging",
			gatewayClass: "shared",
			initial:      map[string]any{},
		},
		{
			name:         "shared pretty style preserves level",
			gatewayClass: "shared",
			initial:      map[string]any{"logging": map[string]any{"consoleStyle": "pretty", "level": "debug"}},
			wantLevel:    "debug",
		},
		{
			name:         "isolated compact style preserves level",
			gatewayClass: "isolated",
			initial:      map[string]any{"logging": map[string]any{"consoleStyle": "compact", "level": "warn"}},
			wantLevel:    "warn",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookup := envMapLookup(map[string]string{"GATEWAY_CLASS": tc.gatewayClass})
			changed, err := ApplyPreBootPatches(tc.initial, lookup, nil, PatchOptions{})
			if err != nil {
				t.Fatalf("ApplyPreBootPatches failed: %v", err)
			}
			if !changed {
				t.Fatal("expected pre-boot patches to report change when setting logging.consoleStyle=json")
			}
			loggingCfg, _ := tc.initial["logging"].(map[string]any)
			if loggingCfg["consoleStyle"] != "json" {
				t.Fatalf("logging.consoleStyle = %v, want json", loggingCfg["consoleStyle"])
			}
			if tc.wantLevel != nil && loggingCfg["level"] != tc.wantLevel {
				t.Fatalf("logging.level = %v, want %v", loggingCfg["level"], tc.wantLevel)
			}
			secondChanged, err := ApplyPreBootPatches(tc.initial, lookup, nil, PatchOptions{})
			if err != nil {
				t.Fatalf("second ApplyPreBootPatches failed: %v", err)
			}
			if secondChanged {
				t.Fatal("expected second ApplyPreBootPatches pass to be idempotent")
			}
		})
	}
}

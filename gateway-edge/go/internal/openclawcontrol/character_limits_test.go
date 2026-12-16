package openclawcontrol

import (
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/configinvariants"
)

func TestRPCFrameLimitsCountCharactersAsTypeScript(t *testing.T) {
	for _, tc := range []struct {
		name, id, cursor, approvalID string
		allowed                      bool
		reason                       string
	}{
		{"request id of 256 CJK characters", strings.Repeat("あ", 256), "c", "a", true, ""},
		{"request id of 257 CJK characters", strings.Repeat("あ", 257), "c", "a", false, "invalid-frame"},
		{"cursor of 512 CJK characters", "1", strings.Repeat("あ", 512), "a", true, ""},
		{"cursor of 513 CJK characters", "1", strings.Repeat("あ", 513), "a", false, "approval-schema-invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dec := EvaluateOpenClawControlRPC(map[string]any{
				"type": "req", "id": tc.id, "method": "approval.history",
				"params": map[string]any{"cursor": tc.cursor},
			}, RpcPolicyContext{}, false)
			if dec.Allowed != tc.allowed || dec.Reason != tc.reason {
				t.Fatalf("approval.history = allowed %v reason %q, want allowed %v reason %q", dec.Allowed, dec.Reason, tc.allowed, tc.reason)
			}
		})
	}
	for _, tc := range []struct {
		name, id string
		allowed  bool
	}{
		{"approval id of 4096 accented characters", strings.Repeat("é", 4096), true},
		{"approval id of 4097 accented characters", strings.Repeat("é", 4097), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dec := EvaluateOpenClawControlRPC(map[string]any{
				"type": "req", "id": "1", "method": "approval.get", "params": map[string]any{"id": tc.id},
			}, RpcPolicyContext{}, false)
			if dec.Allowed != tc.allowed {
				t.Fatalf("approval.get = allowed %v reason %q, want allowed %v", dec.Allowed, dec.Reason, tc.allowed)
			}
		})
	}
}

func TestConfigSnapshotHashLimitCountsCharactersAsTypeScript(t *testing.T) {
	frame := func(hash string) map[string]any {
		return map[string]any{"type": "res", "ok": true, "payload": map[string]any{"raw": "{}", "hash": hash}}
	}
	if snap := ConfigSnapshotFromGetResponse(frame(strings.Repeat("é", 512)), "config.get"); snap == nil {
		t.Fatal("hash of 512 accented characters was refused")
	}
	if snap := ConfigSnapshotFromGetResponse(frame(strings.Repeat("é", 513)), "config.get"); snap != nil {
		t.Fatal("hash of 513 accented characters was accepted")
	}
}

func TestConfigPatchMergesRecordsWhoseIDsFitInTwoHundredFiftySixCharacters(t *testing.T) {
	env := map[string]string{"GATEWAY_CLASS": "isolated", "GATEWAY_ID": "gw-1", "API_PUBLIC_URL": "https://api.example.com", "OPENCLAW_DIR": t.TempDir()}
	for _, tc := range []struct {
		name, id string
		merged   bool
	}{
		{"id of 256 CJK characters", strings.Repeat("あ", 256), true},
		{"id of 257 CJK characters", strings.Repeat("あ", 257), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := map[string]any{"ui": map[string]any{"panels": []any{map[string]any{"id": tc.id, "kept": true}}}}
			if err := configinvariants.Reconcile(current, func(k string) string { return env[k] }); err != nil {
				t.Fatal(err)
			}
			dec := EvaluateOpenClawControlRPC(map[string]any{
				"type": "req", "id": "1", "method": "config.patch",
				"params": map[string]any{"raw": `{"ui":{"panels":[{"id":"` + tc.id + `","added":true}]}}`},
			}, RpcPolicyContext{
				InstalledMethods: map[string]bool{"config.patch": true},
				InvariantEnv:     func(k string) string { return env[k] },
				CurrentConfig:    &ConfigSnapshot{Hash: "h1", Raw: current},
			}, true)
			if !dec.Allowed {
				t.Fatalf("config.patch refused: %q", dec.Reason)
			}
			panels := dec.ProposedConfig["ui"].(map[string]any)["panels"]
			want := []any{map[string]any{"id": tc.id, "added": true}}
			if tc.merged {
				want = []any{map[string]any{"id": tc.id, "kept": true, "added": true}}
			}
			if !reflect.DeepEqual(panels, want) {
				_, kept := panels.([]any)[0].(map[string]any)["kept"]
				t.Fatalf("panels merged=%v, want merged=%v", kept, tc.merged)
			}
		})
	}
}

func TestAssistantMediaSourceLimitCountsCharactersAsTypeScript(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		allowed      bool
	}{
		{"source of 8192 CJK characters", strings.Repeat("あ", 8192), true},
		{"source of 8193 CJK characters", strings.Repeat("あ", 8193), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := IsOpenClawControlHTTPResource("/api/g/gw-1/openclaw/__openclaw__/assistant-media?source="+url.QueryEscape(tc.source), "gw-1")
			if got != tc.allowed {
				t.Fatalf("IsOpenClawControlHTTPResource = %v, want %v", got, tc.allowed)
			}
		})
	}
}

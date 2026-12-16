package provisioner

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type accountVerifyRPC struct {
	GatewayRPCClient
	cfg     map[string]any
	patches int
}

func (r *accountVerifyRPC) ConfigGet(context.Context) (ConfigGetResult, error) {
	return ConfigGetResult{Hash: "hash", Config: r.cfg}, nil
}

func (r *accountVerifyRPC) ConfigPatch(context.Context, any, string, []string) (ConfigPatchResult, error) {
	r.patches++
	return ConfigPatchResult{}, fmt.Errorf("unexpected config write")
}

func TestFirstReconcileVerifiesActivatedAccountsAgainstTheMount(t *testing.T) {
	const owner = "aaaaaaaaaaaaaaaaaaaaaaaaaa"
	const other = "bbbbbbbbbbbbbbbbbbbbbbbbbb"
	const desired = "0123456789abcdef"
	mounted := func(t *testing.T) map[string]any {
		ownerID := owner
		token := "orbit-pat"
		built, err := BuildMattermostAccountsMap("alice", &ownerID, "coach-pat", []BrokerProjectAgent{{ProjectID: "orbit", Enabled: true, Token: &token}})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(built)
		var accounts map[string]any
		if err := json.Unmarshal(raw, &accounts); err != nil {
			t.Fatal(err)
		}
		for _, account := range accounts {
			delete(account.(map[string]any), "groups")
			account.(map[string]any)["botToken"] = map[string]any{"source": "file", "provider": "octogee-mattermost", "id": "__OPENCLAW_REDACTED__"}
		}
		return accounts
	}
	const coachDM = "cccccccccccccccccccccccccc"
	coachChannels := []any{map[string]any{"scope": "workspace", "kind": "coach-dm", "channelId": coachDM}}
	mentionDefault := map[string]any{"*": map[string]any{}, coachDM: map[string]any{"requireMention": false}}
	type change map[string]map[string]any
	for _, tc := range []struct {
		name     string
		channels []any
		changes  change
		verified bool
		applied  string
		logged   string
	}{
		{"clean shared-to-shared move", nil, change{}, true, desired, ""},
		{"clean return keeping the owner's channel policy", nil, change{"alice-coach": {"chatmode": "onmessage", "groups": map[string]any{"*": map[string]any{}}}}, true, desired, ""},
		{"clean return keeping the coach mention default", coachChannels, change{"alice-coach": {"groups": mentionDefault}}, true, desired, ""},
		{"return keeping its own groups beside a coach channel", coachChannels, change{"alice-coach": {"groups": map[string]any{other: map[string]any{"requireMention": true}}}}, true, desired, ""},
		{"return without the coach mention default the mount adds", coachChannels, change{}, false, NeedsFullAttachFingerprint, "alice-coach.groups"},
		{"return with an extra id", nil, change{"alice-coach": {"allowFrom": []any{owner, other}}}, false, NeedsFullAttachFingerprint, "alice-coach.allowFrom"},
		{"return with the owner replaced by another single id", nil, change{"alice-proj-orbit": {"allowFrom": []any{other}, "groupAllowFrom": []any{other}}}, false, NeedsFullAttachFingerprint, "alice-proj-orbit.allowFrom, alice-proj-orbit.groupAllowFrom"},
		{"return missing a project account", nil, change{"alice-proj-orbit": nil}, false, NeedsFullAttachFingerprint, "alice-proj-orbit"},
		{"return carrying a project account the snapshot does not list", nil, change{"alice-proj-ghost": {"allowFrom": []any{other}, "groupAllowFrom": []any{other}}}, false, NeedsFullAttachFingerprint, "alice-proj-ghost"},
		{"return with a non-default group policy on an expected account", nil, change{"alice-coach": {"groupPolicy": "allowlist"}}, false, NeedsFullAttachFingerprint, "alice-coach.groupPolicy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "applied-fingerprints.json"), []byte(`{"alice":"`+AccountVerifyAppliedFingerprint(desired)+`"}`), 0600); err != nil {
				t.Fatal(err)
			}
			broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/internal/fleet/user-snapshot" {
					http.NotFound(w, r)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"user": map[string]any{
					"uid": "u1", "slug": "alice", "gatewayId": "gw", "status": "complete", "planInputs": map[string]any{}, "contextTemplateKey": "fixture", "persona": nil,
					"customerMmUserId": owner, "coachToken": "coach-pat", "channels": tc.channels,
					"projectAgents": []any{map[string]any{"projectId": "orbit", "enabled": true, "mmUserId": "orbit-bot", "token": "orbit-pat"}},
				}})
			}))
			defer broker.Close()
			fixture := filepath.Join(root, "fixture")
			if err := os.WriteFile(fixture, []byte("fixture"), 0600); err != nil {
				t.Fatal(err)
			}
			env := map[string]string{"FLEET_BROKER_URL": broker.URL, "OCTOGEE_API_URL": broker.URL, "OCTOGEE_API_SA_TOKEN_PATH": fixture, "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": fixture}
			lookup := func(k string) string { return env[k] }
			accounts := mounted(t)
			for id, fields := range tc.changes {
				if fields == nil {
					delete(accounts, id)
					continue
				}
				account, _ := accounts[id].(map[string]any)
				if account == nil {
					account = maps.Clone(accounts["alice-proj-orbit"].(map[string]any))
				}
				maps.Copy(account, fields)
				accounts[id] = account
			}
			rpc := &accountVerifyRPC{cfg: map[string]any{"channels": map[string]any{"mattermost": map[string]any{"accounts": accounts}}}}
			var logs []string
			l := NewLifecycleService("gw", "shared", root, false, "", NewProvisionerBroker("gw", "rev", lookup, broker.Client()), rpc, NewRuntimeTracker(), lookup, func(m string) { logs = append(logs, m) })

			verified, err := l.settleImportedAccountVerification(t.Context(), "u1", "alice", desired)

			if err != nil || verified != tc.verified || rpc.patches != 0 || l.appliedFP["alice"] != tc.applied {
				t.Fatal(err, verified, rpc.patches, l.appliedFP["alice"])
			}
			joined := strings.Join(logs, "\n")
			if tc.logged != "" && !strings.Contains(joined, "differ from the mount at "+tc.logged) {
				t.Fatalf("logs %q lack the differing fields %q", joined, tc.logged)
			}
			for _, value := range []string{owner, other, "allowlist"} {
				if strings.Contains(joined, value) {
					t.Fatalf("logs %q carry the value %q", joined, value)
				}
			}
			if persisted := LoadAppliedFingerprints(filepath.Join(root, "applied-fingerprints.json"))["alice"]; persisted != tc.applied {
				t.Fatal("verification outcome not persisted", persisted)
			}
			again, err := l.settleImportedAccountVerification(t.Context(), "u1", "alice", desired)
			if err != nil || again {
				t.Fatal("the marker survived its verification", err, again)
			}
		})
	}
}

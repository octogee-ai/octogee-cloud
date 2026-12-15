package provisioner

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
)

const giteaToken = `{"username":"chris","token":"t","authorizationHeader":"Bearer t","remoteBaseUrl":"https://git.example.test","expiresAt":4102444800000}`

func quiescedHarness(t *testing.T, accounts map[string]any) *controlHarness {
	h := newControlHarness(t)
	h.withSharedLifecycle(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(giteaToken)) })
	if accounts != nil {
		h.rpc.cfg = map[string]any{"channels": map[string]any{"mattermost": map[string]any{"accounts": accounts}}}
	}
	return h
}

func (h *controlHarness) quiesce() (int, map[string]any) {
	return h.signed("quiesce", map[string]any{"migrationId": "mig-1", "slug": "chris", "timeoutMs": 5000})
}

func (h *controlHarness) resume() {
	h.t.Helper()
	if status, body := h.signed("resume", map[string]any{"migrationId": "mig-1", "slug": "chris"}); status != http.StatusOK {
		h.t.Fatalf("resume %d %v", status, body)
	}
}

func (h *controlHarness) enabled(want map[string]any) {
	h.t.Helper()
	for id, value := range want {
		if got := h.rpc.accountEnabled(id); got != value {
			h.t.Fatalf("%s enabled=%v, want %v (events %v)", id, got, value, h.rpc.recorded())
		}
	}
}

func TestQuiesceClosesTheUsersAccountsInTheGatewayConfigurationBeforeStoppingThem(t *testing.T) {
	h := quiescedHarness(t, nil)
	if status, body := h.quiesce(); status != http.StatusOK || body["drained"] != true {
		t.Fatalf("%d %v", status, body)
	}
	h.enabled(map[string]any{"chris-coach": false, "chris-proj-web": false, "dana-coach": "unset"})
	events := h.rpc.recorded()
	patched := slices.Index(events, "config patch")
	for i, e := range events {
		if strings.HasPrefix(e, "stop ") && (patched < 0 || i < patched) {
			t.Fatalf("a channel stopped before its closed state was written: %v", events)
		}
	}
}

func TestEveryReturnToTheSourceReopensExactlyTheAccountsTheQuiesceClosed(t *testing.T) {
	for _, tc := range []struct {
		name     string
		accounts map[string]any
		run      func(*controlHarness)
		want     map[string]any
	}{
		{"a rollback or cancel resume", nil, func(h *controlHarness) {
			h.quiesce()
			h.resume()
		}, map[string]any{"chris-coach": "unset", "chris-proj-web": "unset", "dana-coach": "unset"}},
		{"an account the user had already disabled stays disabled", map[string]any{"chris-coach": map[string]any{"enabled": true}, "chris-proj-web": map[string]any{"enabled": false}, "dana-coach": map[string]any{}}, func(h *controlHarness) {
			h.quiesce()
			h.enabled(map[string]any{"chris-coach": false, "chris-proj-web": false})
			h.resume()
		}, map[string]any{"chris-coach": true, "chris-proj-web": false, "dana-coach": "unset"}},
		{"a second quiesce of a quiesced user", nil, func(h *controlHarness) {
			h.quiesce()
			h.quiesce()
			h.resume()
		}, map[string]any{"chris-coach": "unset", "chris-proj-web": "unset"}},
		{"a quiesce interrupted after the write, then the rollback resume", nil, func(h *controlHarness) {
			h.rpc.stopErr = errors.New("connection reset")
			if status, _ := h.quiesce(); status == http.StatusOK {
				t.Fatal("the failed stop was reported as a quiesce")
			}
			h.enabled(map[string]any{"chris-coach": false, "chris-proj-web": false})
			h.rpc.stopErr = nil
			h.resume()
		}, map[string]any{"chris-coach": "unset", "chris-proj-web": "unset"}},
		{"a quiesce interrupted after the write, retried, then resumed", nil, func(h *controlHarness) {
			h.rpc.stopErr = errors.New("connection reset")
			h.quiesce()
			h.rpc.stopErr = nil
			if status, _ := h.quiesce(); status != http.StatusOK {
				t.Fatal("the retried quiesce failed")
			}
			h.resume()
		}, map[string]any{"chris-coach": "unset", "chris-proj-web": "unset"}},
		{"a user evicted after the commit and mounted again", nil, func(h *controlHarness) {
			h.quiesce()
			if err := RemoveDepartedUserFileState(h.dir, "chris", nil); err != nil {
				t.Fatal(err)
			}
			h.rpc.cfg = map[string]any{"channels": map[string]any{"mattermost": map[string]any{"accounts": map[string]any{"chris-coach": map[string]any{}, "chris-proj-web": map[string]any{"enabled": false}}}}}
			h.quiesce()
			h.resume()
		}, map[string]any{"chris-coach": "unset", "chris-proj-web": false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := quiescedHarness(t, tc.accounts)
			tc.run(h)
			h.enabled(tc.want)
		})
	}
}

func TestAReopenedAccountWithNoPriorSettingIsSentAsADeletion(t *testing.T) {
	h := quiescedHarness(t, nil)
	h.quiesce()
	h.resume()
	last := asMap(h.rpc.patches[len(h.rpc.patches)-1])
	for _, id := range []string{"chris-coach", "chris-proj-web"} {
		account := asMap(mattermostAccounts(last)[id])
		if value, sent := account["enabled"]; !sent || value != nil {
			t.Fatalf("%s reopen sent %v (present %v), want a JSON null that a merge patch deletes", id, value, sent)
		}
	}
}

func TestASourceResumeThatCannotResolveTheFinalTransferKeepsTheAccountsClosed(t *testing.T) {
	validReceipt := `{"sourceWorkspaceIdentities":{"migrationId":"mig-1","uid":"u1","gatewayId":"gw-a","podUid":"pod-1","epoch":1}}`
	for _, tc := range []struct {
		name    string
		receipt string
		final   bool
	}{
		{"an unreadable source receipt", `{}`, false},
		{"a source receipt and no final transfer support", validReceipt, false},
		{"a source receipt whose detached agents cannot be restored", validReceipt, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := quiescedHarness(t, nil)
			if status, _ := h.quiesce(); status != http.StatusOK {
				t.Fatal("quiesce failed")
			}
			receipt := filepath.Join(h.dir, ".octogee-migration-activation", "chris", "activation.json")
			if err := os.MkdirAll(filepath.Dir(receipt), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(receipt, []byte(tc.receipt), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := sourcetransferstage.SourceReceipt(h.dir, "chris"); (err == nil) != (tc.receipt == validReceipt) {
				t.Fatalf("receipt fixture: %v", err)
			}
			if tc.final {
				h.state.finalCandidate = &finalTransferCandidate{}
			}
			if status, body := h.signed("resume", map[string]any{"migrationId": "mig-1", "slug": "chris"}); status != http.StatusConflict {
				t.Fatalf("resume %d %v, want busy", status, body)
			}
			h.enabled(map[string]any{"chris-coach": false, "chris-proj-web": false})
			if _, err := os.Stat(filepath.Join(h.dir, publicationRoot, "chris", quiescedAccountsFile)); err != nil {
				t.Fatalf("the quiesce record is gone: %v", err)
			}
			if err := os.Remove(receipt); err != nil {
				t.Fatal(err)
			}
			h.state.finalCandidate = nil
			h.resume()
			h.enabled(map[string]any{"chris-coach": "unset", "chris-proj-web": "unset"})
		})
	}
}

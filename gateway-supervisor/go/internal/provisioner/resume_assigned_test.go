package provisioner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/mmsecrets"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/surgeopenclaw"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

type assignedRPC struct {
	deliveryRPC
	failChannel         bool
	reloads, startCalls int
	onReload            func() (SecretsReloadResult, error)
	revision            string
	degraded            []DegradedSecretOwner
	statusErr           error
	statusCalls         int
}

func (a *assignedRPC) ConfigGet(ctx context.Context) (ConfigGetResult, error) {
	got, err := a.deliveryRPC.ConfigGet(ctx)
	if a.revision != "" {
		got.AppliedConfigHash, got.ConfigRevisionHash = a.revision, a.revision
	}
	return got, err
}
func (a *assignedRPC) SecretsReload(ctx context.Context) (SecretsReloadResult, error) {
	a.reloads++
	if a.onReload != nil {
		return a.onReload()
	}
	return a.deliveryRPC.SecretsReload(ctx)
}
func (a *assignedRPC) DegradedSecretsStatus(context.Context) ([]DegradedSecretOwner, error) {
	a.statusCalls++
	return a.degraded, a.statusErr
}
func (a *assignedRPC) ConfigPatch(_ context.Context, patch any, base string, paths []string) (ConfigPatchResult, error) {
	if base != "hash" {
		return ConfigPatchResult{}, errRefuseStage
	}
	a.patches++
	a.cfg = patch
	return ConfigPatchResult{OK: true, Config: patch, Hash: "after"}, nil
}
func (a *assignedRPC) ChannelsStart(ctx context.Context, channel, id string) (bool, error) {
	a.startCalls++
	if a.failChannel {
		return false, errRefuseStage
	}
	return a.deliveryRPC.ChannelsStart(ctx, channel, id)
}

func TestResumeCommittedSettingsOnlyAfterAssignment(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	repo := sysconfig.SystemConfigDir(root)
	check(os.MkdirAll(repo, 0700))
	fixture := filepath.Join(root, "fixture")
	check(os.WriteFile(fixture, []byte("fixture"), 0600))
	when := int64(1700000000000)
	_, err := identity.WriteUserClaim(root, identity.UserClaimRecord{SchemaVersion: 1, GatewayID: "gw", OwnerUID: "u1", BuilderSlug: "alice", ClaimedAt: when, OverlayAppliedAt: &when})
	check(err)
	_, err = sysconfiglease.DisableSystemConfigWatch(t.Context(), root, "alice", sysconfiglease.WatchFenceOptions{RuntimeProjection: true})
	check(err)
	file := filepath.Join(repo, sysconfig.OpenClawConfigFilename)
	check(os.WriteFile(file, []byte(`{"cron":{"enabled":false},"talk":{"agentId":"octogee-alice-coach"},"channels":{"telegram":{"enabled":false},"mattermost":{"enabled":true}}}`), 0600))
	for _, args := range [][]string{{"init", "-q"}, {"add", sysconfig.OpenClawConfigFilename}, {"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--no-gpg-sign", "-qm", "settings"}} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = repo
		if out, e := cmd.CombinedOutput(); e != nil {
			t.Fatal(e, string(out))
		}
	}
	check(os.WriteFile(file, []byte(`{"cron":{"enabled":true}}`), 0600))
	var fenced, reportUnavailable, reassigned, newEpoch atomic.Bool
	var provisioned, resumed atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/fleet/uid-for-slug":
			if reassigned.Load() {
				fmt.Fprint(w, `{"uid":"u2"}`)
				return
			}
			fmt.Fprint(w, `{"uid":"u1"}`)
		case "/internal/fleet/user-snapshot":
			fmt.Fprintf(w, `{"user":{"uid":"u1","slug":"alice","gatewayId":"gw","status":"complete","persona":null,"planInputs":{},"contextTemplateKey":"fixture","runtimeMutationFenced":%t}}`, fenced.Load())
		case "/internal/fleet/assignment-roster":
			epoch := 1
			if newEpoch.Load() {
				epoch++
			}
			fmt.Fprintf(w, `{"assignments":[{"uid":"u1","epoch":%d,"state":"serving"}]}`, epoch)
		case "/internal/fleet/provisioned":
			var report struct {
				UID, GatewayID string
				First          *bool
			}
			if json.NewDecoder(r.Body).Decode(&report) != nil || report.UID != "u1" || report.GatewayID != "gw" || report.First == nil || *report.First {
				t.Error("resume should report the assigned user with first=false")
			}
			provisioned.Add(1)
			if reportUnavailable.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(204)
		case "/internal/openclaw/voice/v1/migration":
			operation := "mig-test"
			if resumed.Load() == 1 {
				operation = "mig-back"
			}
			var body map[string]string
			if json.NewDecoder(r.Body).Decode(&body) != nil || body["slug"] != "alice" || body["operationId"] != operation || body["phase"] != "resume" || r.Header.Get("Authorization") != "Bearer fixture" {
				w.WriteHeader(400)
				return
			}
			resumed.Add(1)
			fmt.Fprint(w, `{"activeCalls":0}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	env := map[string]string{"OPENCLAW_DIR": root, "GATEWAY_CLASS": "isolated", "GATEWAY_ID": "gw", "OPENCLAW_CONTROL_IDENTITY": "per-user", "OPENCLAW_VERSION": "2026.7.2", "API_PUBLIC_URL": "https://api.example.invalid", "OPENROUTER_BASE_URL": "http://llm-broker:3010/v1", "PLATFORM_OPENAI_BASE_URL": "http://llm-broker:3010/v1", "OCTOGEE_API_SA_TOKEN_PATH": fixture, "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": fixture, "FLEET_BROKER_URL": srv.URL, "OCTOGEE_API_URL": srv.URL, "GATEWAY_EDGE_INTERNAL_URL": srv.URL, "OPENCLAW_GATEWAY_TOKEN": "fixture", "POD_UID": "pod"}
	lookup := func(k string) string { return env[k] }
	pub, key := testEd25519Pair(t)
	rpc := &assignedRPC{}
	rpc.cfg = map[string]any{"channels": map[string]any{"mattermost": map[string]any{"accounts": map[string]any{"alice-coach": map[string]any{"enabled": false}}}}}
	m := &MigrationHTTPState{GatewayID: "gw", OpenClawDir: root, PublicKey: pub, LookupEnv: lookup, RPC: rpc, ProcessGate: surgeopenclaw.NewGate(root, nil), Lifecycle: &LifecycleService{GatewayID: "gw", OpenClawDir: root, Isolated: true, BuilderSlug: "alice", Broker: NewProvisionerBroker("gw", "rev", lookup, srv.Client())}}
	call := signedTransferCall(t, key)
	body := map[string]any{"slug": "alice", "role": "target", "migrationId": "mig-test"}
	fenced.Store(true)
	call(m, "resume", body, 409)
	if rpc.patches != 0 {
		t.Fatal("unassigned target configured")
	}
	fenced.Store(false)
	if _, err = m.resumeAssigned(t.Context(), "alice", "mig-test", 2); err == nil {
		t.Fatal("stale epoch accepted")
	}
	fence, err := sysconfiglease.ReadSystemConfigWatchFence(root)
	check(err)
	_, err = sysconfiglease.DisableSystemConfigWatch(t.Context(), root, "alice", sysconfiglease.WatchFenceOptions{})
	check(err)
	if err = sysconfiglease.EnableSystemConfigWatch(t.Context(), root, "alice", fence); err == nil {
		t.Fatal("released new watch generation")
	}
	if rpc.reloads != 0 || rpc.startCalls != 0 {
		t.Fatal("unassigned target reloaded or started")
	}
	// The first resume enables the dormant account. OpenClaw may have
	// published a cold secret owner even though the patch was applied.
	// Subsequent attempts must retry the reload without rewriting config.
	for _, mode := range []string{"reload-error", "missing-ack", "unresolved-owner", "status-error", "owner-changed", "epoch-changed", "config-replaced"} {
		t.Run(mode, func(t *testing.T) {
			before := rpc.reloads
			rpc.onReload = func() (SecretsReloadResult, error) {
				if asMap(mattermostAccounts(rpc.cfg)["alice-coach"])["enabled"] != true {
					t.Fatal("reloaded before enabling the assigned coach")
				}
				switch mode {
				case "reload-error":
					return SecretsReloadResult{}, errRefuseStage
				case "missing-ack":
					return SecretsReloadResult{}, nil
				case "unresolved-owner":
					rpc.degraded = []DegradedSecretOwner{{OwnerKind: "account", OwnerID: "mattermost:alice-coach", State: "unavailable"}}
					return SecretsReloadResult{OK: true, WarningCount: 1}, nil
				case "status-error":
					rpc.statusErr = errRefuseStage
					return SecretsReloadResult{OK: true, WarningCount: 1}, nil
				case "owner-changed":
					reassigned.Store(true)
				case "epoch-changed":
					newEpoch.Store(true)
				case "config-replaced":
					rpc.revision = "new-revision"
				}
				return SecretsReloadResult{OK: true}, nil
			}
			defer func() {
				rpc.onReload = nil
				rpc.degraded = nil
				rpc.statusErr = nil
				rpc.revision = ""
				reassigned.Store(false)
				newEpoch.Store(false)
			}()
			signedTransferCall(t, key)(m, "resume", body, 409)
			if rpc.patches != 1 || rpc.reloads != before+1 || rpc.startCalls != 0 {
				t.Fatalf("patches=%d reloads=%d starts=%d", rpc.patches, rpc.reloads-before, rpc.startCalls)
			}
			if v, err := sysconfiglease.IsSystemConfigRuntimeProjection(root, "alice"); !v || err != nil || provisioned.Load() != 0 || resumed.Load() != 0 {
				t.Fatal("unconfirmed reload released the target")
			}
		})
	}
	rpc.failChannel = true
	call(m, "resume", body, 409)
	if v, err := sysconfiglease.IsSystemConfigRuntimeProjection(root, "alice"); !v || err != nil || provisioned.Load() != 0 || resumed.Load() != 0 {
		t.Fatal("channel failure released projection")
	}
	rpc.failChannel = false
	// The broker can lose its user store after channels start. A retry must
	// complete the handoff without applying the committed settings twice.
	beforeReload := rpc.reloads
	reportUnavailable.Store(true)
	call(m, "resume", body, 500)
	if rpc.reloads != beforeReload+1 || rpc.patches != 1 || provisioned.Load() != 1 || resumed.Load() != 0 {
		t.Fatal("unexpected progress during broker outage")
	}
	reportUnavailable.Store(false)
	// Disabled account references can warn without a degraded owner.
	statusBefore := rpc.statusCalls
	rpc.onReload = func() (SecretsReloadResult, error) {
		return SecretsReloadResult{OK: true, WarningCount: 1}, nil
	}
	resume := func(request map[string]any) {
		t.Helper()
		reply := call(m, "resume", request, 200)
		if reply["resumed"] != true || reply["migrationId"] != request["migrationId"] || reply["slug"] != request["slug"] {
			t.Fatalf("unexpected resume reply: %v", reply)
		}
	}
	isolatedCustomers := filepath.Join(root, "customers")
	check(WriteMigratingInPin(isolatedCustomers, "alice", time.Now().UnixMilli()))
	resume(body)
	if _, err := os.Lstat(filepath.Join(isolatedCustomers, "alice", MigratingInPinFile)); !os.IsNotExist(err) {
		t.Fatalf("isolated resume left migrating-in pin behind: %v", err)
	}
	rpc.onReload = nil
	if rpc.statusCalls != statusBefore+1 {
		t.Fatal("warning accepted without checking runtime owners")
	}
	if v, err := sysconfiglease.IsSystemConfigRuntimeProjection(root, "alice"); v || err != nil || provisioned.Load() != 2 || resumed.Load() != 1 {
		t.Fatal("incomplete activation")
	}
	if rpc.patches != 1 || asMap(asMap(rpc.cfg)["cron"])["enabled"] != false || asMap(asMap(asMap(rpc.cfg)["channels"])["telegram"])["enabled"] != false || asMap(mattermostAccounts(rpc.cfg)["alice-coach"])["enabled"] != true {
		t.Fatal("committed effects not honored")
	}

	// A later move rolls back to this gateway as the source, with no role.
	beforeReload = rpc.reloads
	started := rpc.started
	resume(map[string]any{"slug": "alice", "migrationId": "mig-back"})
	if rpc.reloads != beforeReload || rpc.started != started+1 || resumed.Load() != 2 || provisioned.Load() != 2 || rpc.patches != 1 {
		t.Fatal("source rollback should only restart channels and voice")
	}
	// Shared activation already resolves its accounts before cutover. A
	// per-user resume must never reload unrelated Shared credentials.
	m.Lifecycle.Isolated = false
	m.Lifecycle.BuilderSlug = ""
	m.Lifecycle.CustomersDir = filepath.Join(root, "customers")
	check(WriteMigratingInPin(m.Lifecycle.CustomersDir, "alice", time.Now().UnixMilli()))
	if _, err := m.resumeAssigned(t.Context(), "alice", "mig-shared", 1); err != nil || rpc.reloads != beforeReload || rpc.started != started+2 {
		t.Fatalf("Shared resume changed reload behavior: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(m.Lifecycle.CustomersDir, "alice", MigratingInPinFile)); !os.IsNotExist(err) || IsMigratingInPinned(m.Lifecycle.CustomersDir, "alice", MigratingInPinTTLMs, time.Now().UnixMilli()) {
		t.Fatalf("Shared resume left migrating-in pin behind: %v", err)
	}
}

func TestActivationPolicy(t *testing.T) {
	const coachID = "alice-coach"
	owner, channel := "abcdefghijklmnopqrstuvwxyz", "zyxwvutsrqponmlkjihgfedcba"
	u := &BrokerUserSnapshot{Slug: "alice", CustomerMMUserID: &owner, Channels: []ChannelBinding{{Scope: "workspace", Kind: "coach-dm", ChannelID: channel}}}
	ref, err := mmsecrets.SecretRef(coachID)
	if err != nil {
		t.Fatal(err)
	}
	coach := map[string]any{"botToken": ref.AsMap(), "groupAllowFrom": []any{owner}, "dmPolicy": "disabled", "groupPolicy": "open"}
	current := map[string]any{"channels": map[string]any{"mattermost": map[string]any{"accounts": map[string]any{coachID: coach, "bob-coach": map[string]any{}}}}}
	for _, tc := range []struct {
		name             string
		desired          map[string]any
		rebuild, mention bool
	}{
		{"shared", nil, false, false},
		{"accepted", map[string]any{}, false, true},
		{"rebuild", map[string]any{"talk": map[string]any{"agentId": "other"}}, true, true},
		{"existing", map[string]any{"channels": map[string]any{"mattermost": map[string]any{"requireMention": true}}}, false, false},
	} {
		patch, e := resumeEffects(current, u, tc.desired, tc.rebuild)
		accounts := mattermostAccounts(patch)
		groups := asMap(asMap(accounts[coachID])["groups"])
		if e != nil || accounts["bob-coach"] != nil || tc.mention != (asMap(groups[channel])["requireMention"] == false) || tc.rebuild && patch["talk"] != nil {
			t.Errorf("%s: unexpected policy result", tc.name)
		}
	}
}

func TestVoiceHandoffRefusesMissingActiveCount(t *testing.T) {
	var valid atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]string
		if json.NewDecoder(r.Body).Decode(&req) != nil || req["phase"] != "hold" {
			w.WriteHeader(400)
			return
		}
		if valid.Load() {
			fmt.Fprint(w, `{"activeCalls":0}`)
		} else {
			fmt.Fprint(w, `{}`)
		}
	}))
	defer srv.Close()
	m := &MigrationHTTPState{LookupEnv: func(k string) string {
		if k == "GATEWAY_EDGE_INTERNAL_URL" {
			return srv.URL
		}
		return "fixture"
	}}
	if _, err := m.drainVoice(t.Context(), "alice", "mig-test"); err == nil {
		t.Fatal("missing count treated as drained")
	}
	valid.Store(true)
	if n, err := m.drainVoice(t.Context(), "alice", "mig-test"); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}

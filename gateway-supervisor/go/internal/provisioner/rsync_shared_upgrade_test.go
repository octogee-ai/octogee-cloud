package provisioner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
)

// Shared upgrades use an activation manifest without a transfer attempt.
// Both pods share the gateway ID, but only the receiver gets migration
// authority from the broker. A recovery pod can replace the logical target.
func TestNativeRsyncSharedUpgrade(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux rsync 3")
	}
	if _, err := os.Stat(rsyncBin); err != nil {
		t.Skip("requires rsync")
	}
	const (
		gateway     = "shared-a"
		migration   = "surge-shared-a-11111111-aaaa-bbbb-cccc-dddddddddddd"
		sourcePod   = "22222222-aaaa-bbbb-cccc-dddddddddddd"
		receiverPod = "33333333-aaaa-bbbb-cccc-dddddddddddd"
	)
	plan, src, _ := anchorTransferFixture(t)
	write := func(rel, data string) {
		t.Helper()
		file := filepath.Join(src, rel)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("customers/alice/IDENTITY.md", "original")
	write("applied-fingerprints.json", `{"alice":"abcdefabcdef0123"}`)
	write("secrets/mattermost-accounts.json", `{"alice-coach":"fixture"}`)
	write("openclaw.json", fmt.Sprintf(`{"agents":{"entries":{"octogee-alice-coach":{"workspace":%q}}},"channels":{"mattermost":{"accounts":{"alice-coach":{"allowFrom":["abcdefghijklmnopqrstuvwxyz"],"groupAllowFrom":["abcdefghijklmnopqrstuvwxyz"]}}}},"bindings":[{"agentId":"octogee-alice-coach","match":{"channel":"mattermost","accountId":"alice-coach"}}]}`, filepath.Join(src, "customers/alice")))
	write("fixture", "fixture")
	pub, key := testEd25519Pair(t)
	call := signedTransferCall(t, key)
	var reports atomic.Int32
	var moving atomic.Bool
	pod := func(root, uid string) *MigrationHTTPState {
		broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/internal/fleet/user-snapshot":
				fmt.Fprint(w, `{"user":{"uid":"u1","slug":"alice","gatewayId":"shared-a","status":"complete","persona":null,"planInputs":{},"contextTemplateKey":"fixture"}}`)
			case "/internal/fleet/uid-for-slug":
				fmt.Fprint(w, `{"uid":"u1"}`)
			case "/internal/fleet/assignment-roster":
				fmt.Fprint(w, `{"assignments":[{"uid":"u1","epoch":1,"state":"quiescing"}]}`)
			case "/internal/fleet/agent-anchors/read":
				var b fleetbroker.ReadAgentAnchorsInput
				if json.NewDecoder(r.Body).Decode(&b) != nil || b.MigrationID != migration || b.Slug != "alice" || (b.UID == "u1") != (uid == sourcePod) {
					w.WriteHeader(403)
					return
				}
				data := map[string]any{"anchors": plan.Anchors, "assignment": map[string]any{"uid": "u1", "epoch": 1, "state": "quiescing"}}
				if uid == receiverPod && moving.Load() {
					data["migration"] = map[string]any{"migrationId": migration, "sourceGatewayId": gateway, "sourceEpoch": 1, "claimStartedAt": 1200}
				}
				_ = json.NewEncoder(w).Encode(data)
			case "/internal/fleet/agent-anchors/report":
				var b fleetbroker.ReportAgentAnchorsInput
				if uid != receiverPod || json.NewDecoder(r.Body).Decode(&b) != nil || b.Migration == nil || b.Migration.MigrationID != migration || b.Migration.SourceGatewayID != gateway {
					w.WriteHeader(403)
					return
				}
				reports.Add(1)
				w.WriteHeader(204)
			default:
				t.Error("unexpected call", r.URL.Path)
				w.WriteHeader(404)
			}
		}))
		t.Cleanup(broker.Close)
		env := map[string]string{"POD_UID": uid, "GATEWAY_ID": gateway, "OPENCLAW_DIR": root, "GATEWAY_CLASS": "shared", "OCTOGEE_API_URL": broker.URL, "FLEET_BROKER_URL": broker.URL, "OCTOGEE_API_SA_TOKEN_PATH": filepath.Join(src, "fixture"), "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": filepath.Join(src, "fixture")}
		lookup := func(k string) string { return env[k] }
		rpc := &deliveryRPC{root: root, ready: true}
		m := &MigrationHTTPState{GatewayID: gateway, OpenClawDir: root, Runtime: NewRuntimeTracker(), LookupEnv: lookup, PublicKey: pub, RPC: rpc, Log: func(string) {}, finalCandidate: &finalTransferCandidate{schemaVersion: func() (int, error) { return 16, nil }, ops: deliveryOps{plan.Ops}}, ReadImportPermit: func(context.Context, string) (string, error) { return "permitted", nil }}
		m.Lifecycle = NewLifecycleService(gateway, "shared", root, false, "", NewProvisionerBroker(gateway, gateway, lookup, broker.Client()), rpc, m.Runtime, lookup, m.Log)
		return m
	}
	from, to := pod(src, sourcePod), pod(t.TempDir(), receiverPod)
	defer func() {
		if to.receiving != nil {
			to.receiving.close()
		}
	}()
	const prepare, finish, push = "prepare-rsync-import", "finish-rsync-import", "push-rsync-state"
	body := func(op string) map[string]any {
		b := map[string]any{"migrationId": migration, "slug": "alice", "mode": "final", "configTransferMode": ActivationManifestTransfer, "rpcPhase": op}
		if op != finish {
			b["transferKey"], b["transferUser"] = "fixture", "migration"
		}
		if op == prepare {
			b["sourcePodIp"] = "127.0.0.1"
		}
		return b
	}
	call(to, prepare, body(prepare), 409)
	moving.Store(true)
	ready := call(to, prepare, body(prepare), 200)
	send := body(push)
	send["includeActivationManifest"] = true
	send["targetHost"], send["targetPort"], send["targetCertificatePem"] = ready["host"], ready["port"], ready["certificatePem"]
	call(from, push, send, 200)
	done := body(finish)
	done["loadStrategy"] = "standard"
	call(to, finish, done, 200)
	if reports.Load() != 1 || !HasMountedMarker(to.Lifecycle.CustomersDir, "alice") || from.RPC.(*deliveryRPC).detached != 1 {
		t.Fatal("did not publish the shared replacement")
	}
}

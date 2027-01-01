package provisioner

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
)

func TestSignedSuspensionAfterSharedReturn(t *testing.T) {
	for _, mode := range []string{
		"evicted", "assigned", "rebound", "broker-down", "isolated", "wrong-pod", "wrong-owner", "wrong-retirement", "same-move", "mixed-intent",
		"missing-receipt", "no-epoch", "old-pod", "uid-in-flight", "bad-channel", "bad-agents", "wrong-gateway", "in-flight", "runtime-mount", "customer", "git", "activating",
		"incoming.json", "pre.json", "publishing", "cancelled.json", verifiedExportFile, "receiving", "exporting", "agent", "account", "binding", "disk-config",
		"fence-snapshot", "fence-closed", "fence-other-gateway", "fence-other-move", "fence-other-claim", "fence-bad-claim", "fence-other-agent",
		"fence-orphan-pause", "fence-releasing", "fence-partial", "fence-partial-enabled", "fence-partial-paused",
		"fence-malformed", "fence-duplicate", "fence-incomplete", "fence-symlink", "fence-extra-file", "fence-assigned",
	} {
		t.Run(mode, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/internal/fleet/assignment-roster":
					if mode == "broker-down" {
						w.WriteHeader(503)
						return
					}
					if mode == "assigned" || mode == "fence-assigned" {
						_, _ = w.Write([]byte(`{"assignments":[{"uid":"u1","state":"serving","epoch":3}]}`))
						return
					}
					_, _ = w.Write([]byte(`{"assignments":[]}`))
				case "/internal/fleet/uid-for-slug":
					if mode == "rebound" {
						_, _ = w.Write([]byte(`{"uid":"u2"}`))
						return
					}
					w.WriteHeader(404)
				default:
					t.Error("unexpected broker request", r.URL.Path)
					w.WriteHeader(403)
				}
			}))
			defer srv.Close()
			root := t.TempDir()
			put := func(name, data string) string {
				t.Helper()
				path := filepath.Join(root, name)
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
				return path
			}
			fixture := put("fixture", "fixture")
			env := func(k string) string {
				return map[string]string{"POD_UID": "pod", "OCTOGEE_API_URL": srv.URL, "FLEET_BROKER_URL": srv.URL, "OCTOGEE_API_SA_TOKEN_PATH": fixture, "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": fixture}[k]
			}
			put("openclaw.json", `{"agents":{"entries":{"octogee-bob-coach":{}}}}`)
			agent := put("agents/octogee-alice-coach/archive", "detached")
			keyFile := put("customer-keys/alice/id_ed25519.pub", "kept")
			broker := NewProvisionerBroker("shared-a", "rev", env, srv.Client())
			cfg := map[string]any{"agents": map[string]any{"entries": map[string]any{"octogee-bob-coach": map[string]any{}}}}
			rpc := &removalRPC{config: cfg, hash: "config"}
			l := NewLifecycleService("shared-a", "shared", root, false, "", broker, rpc, NewRuntimeTracker(), env, nil)
			pub, key := testEd25519Pair(t)
			send := signedTransferCall(t, key)
			m := &MigrationHTTPState{PublicKey: pub, GatewayID: "shared-a", OpenClawDir: root, Lifecycle: l, Runtime: l.Runtime, RPC: rpc, LookupEnv: env, finalCandidate: &finalTransferCandidate{}}
			epoch := int64(1)
			out := retirement{IdentityCustody: sourcetransferstage.IdentityCustody{MigrationID: "mig-out", UID: "u1", GatewayID: "shared-a", PodUID: "pod", Epoch: &epoch}}
			proof := map[string]any{"uid": "u1", "podUid": "pod", "deletionId": "deletion", "retiredMigrationId": "mig-out", "returnedMigrationId": "mig-in"}
			body := map[string]any{"migrationId": "suspend", "slug": "alice", "suspension": proof}
			want := 409
			switch mode {
			case "evicted":
				want = 200
			case "isolated":
				l.Isolated = true
				want = 400
			case "wrong-pod":
				proof["podUid"] = "bad"
				want = 400
			case "wrong-owner":
				proof["uid"] = "u2"
			case "wrong-retirement":
				proof["retiredMigrationId"] = "mig-other"
			case "same-move":
				proof["returnedMigrationId"] = "mig-out"
				want = 400
			case "mixed-intent":
				body["agentStoreErasure"] = map[string]any{"podUid": "pod", "agentIds": []any{}}
				want = 400
			case "no-epoch":
				out.Epoch = nil
			case "old-pod":
				out.PodUID = "old"
			case "wrong-gateway":
				out.GatewayID = "shared-b"
			case "in-flight":
				l.inFlightSlugs["alice"] = true
			case "uid-in-flight":
				l.inFlightUIDs["u1"] = true
			case "bad-channel":
				cfg["channels"] = false
			case "bad-agents":
				cfg["agents"] = map[string]any{}
			case "runtime-mount":
				l.Runtime.MarkMounted("alice")
			case "customer":
				put("customers/alice/note", "keep")
			case "git":
				put("git-metadata/alice/state", "keep")
			case "activating":
				put(".octogee-migration-activation/alice/activation.json", "{}")
			case "incoming.json", "pre.json", "publishing", "cancelled.json", verifiedExportFile:
				put(filepath.Join(publicationRoot, "alice", mode), "{}")
			case "receiving":
				m.setReceiving("alice", &rsyncImportSession{})
			case "exporting":
				m.verifiedExports = map[string]sourceExportReceipt{"alice": {}}
			case "agent":
				cfg["agents"] = map[string]any{"entries": map[string]any{"octogee-alice-coach": map[string]any{}}}
			case "binding":
				cfg["bindings"] = []any{map[string]any{"agentId": "octogee-alice-coach"}}
			case "account":
				cfg["channels"] = map[string]any{"mattermost": map[string]any{"accounts": map[string]any{"alice-coach": map[string]any{}}}}
			case "disk-config":
				put("openclaw.json", `{"agents":{"entries":{"octogee-alice-coach":{}}}}`)
			}
			file, err := publicationFile(root, "alice", "retired.json")
			if err != nil {
				t.Fatal(err)
			}
			if mode != "missing-receipt" {
				if err := writeReceipt(file, out); err != nil {
					t.Fatal(err)
				}
			}
			var fencePath, fenceData string
			if strings.HasPrefix(mode, "fence-") {
				fencePath = filepath.Join(filepath.Dir(file), "schedule-fence.json")
				const claim = `{"Gateway":"shared-a","Migration":"mig-out","Claim":"mig-out:scheduler:1:claim:1798636989123",`
				fenceData = claim + `"Enabled":{"job":"octogee-alice-coach"},"Paused":{"job":1798636989694},"Releasing":null}`
				switch mode {
				case "fence-snapshot":
					want = 200
				case "fence-closed":
					fenceData = claim + `"Enabled":{},"Paused":null,"Releasing":{}}`
					want = 200
				case "fence-other-gateway":
					fenceData = strings.Replace(fenceData, "shared-a", "shared-b", 1)
				case "fence-other-move":
					fenceData = strings.ReplaceAll(fenceData, "mig-out", "mig-in")
				case "fence-other-claim":
					fenceData = strings.Replace(fenceData, "mig-out:", "mig-in:", 1)
				case "fence-bad-claim":
					fenceData = strings.Replace(fenceData, ":claim:1798636989123", ":claim:0", 1)
				case "fence-other-agent":
					fenceData = strings.Replace(fenceData, "alice", "bob", 1)
				case "fence-orphan-pause":
					fenceData = strings.Replace(fenceData, "job", "other", 1)
				case "fence-releasing":
					fenceData = claim + `"Enabled":{},"Paused":null,"Releasing":{"job":1798636989694}}`
				case "fence-partial":
					fenceData = strings.Replace(fenceData, "null", "{}", 1)
				case "fence-partial-enabled":
					fenceData = claim + `"Enabled":{"job":"octogee-alice-coach"},"Paused":null,"Releasing":{}}`
				case "fence-partial-paused":
					fenceData = claim + `"Enabled":{},"Paused":{},"Releasing":{}}`
				case "fence-malformed":
					fenceData = claim
				case "fence-duplicate":
					fenceData = strings.Replace(fenceData, `"Gateway"`, `"Gateway":"shared-b","Gateway"`, 1)
				case "fence-incomplete":
					fenceData = claim + `"Enabled":{}}`
				case "fence-extra-file":
					put(filepath.Join(publicationRoot, "alice", "unexpected.json"), "{}")
				}
				if mode == "fence-symlink" {
					if err := os.Symlink(put("elsewhere", fenceData), fencePath); err != nil {
						t.Fatal(err)
					}
				} else if err := os.WriteFile(fencePath, []byte(fenceData), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if want == 200 {
				// A completed return is still mounted. Only ordinary reconciliation may evict it.
				if err := WriteMountedMarker(l.CustomersDir, "alice"); err != nil {
					t.Fatal(err)
				}
				l.Runtime.MarkMounted("alice")
				send(m, "unmount", body, 409)
				if err := l.evictSlug(t.Context(), "alice", func() error { return nil }); err != nil {
					t.Fatal(err)
				}
				send(m, "unmount", map[string]any{"migrationId": "suspend", "slug": "alice"}, 409)
			}
			got := send(m, "unmount", body, want)
			if want == 200 {
				if got["unmounted"] != false || got["slug"] != "alice" || got["migrationId"] != "suspend" || !reflect.DeepEqual(got["suspension"], proof) {
					t.Fatal(got)
				}
				send(m, "unmount", body, 200)
				send(m, "unmount", map[string]any{"migrationId": "mig-unrelated", "slug": "alice"}, 409)
				var after retirement
				if err := readReceipt(file, &after); err != nil || !reflect.DeepEqual(out, after) {
					t.Fatal("retirement changed", err)
				}
			}
			if fencePath != "" {
				if data, err := os.ReadFile(fencePath); err != nil || string(data) != fenceData {
					t.Fatal("schedule fence changed", err)
				}
			}
			for _, p := range []string{agent, keyFile} {
				if _, err := os.Stat(p); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

package provisioner

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSharedSourcePreflight(t *testing.T) {
	for _, mode := range []string{
		"default", "override", "existing directory", "wrong pod", "changed pod", "other build", "unmounted",
		"lost mount", "wrong gateway", "isolated", "missing RPC", "missing root", "receipt symlink", "receipt file", "receipt read-only",
		"bad source sha", "missing source sha", "mixed scope", "target fields", "bad uid",
	} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			dir := root
			env := map[string]string{"POD_UID": "source-pod"}
			if mode != "default" {
				dir = t.TempDir()
				env["OPENCLAW_STATE_DIR"] = dir
			}
			lookup := func(k string) string { return env[k] }
			runtime := NewRuntimeTracker()
			runtime.SetMountedUsers([]string{"alice", "bob"})
			rpc := &eraseRPC{}
			lifecycle := NewLifecycleService("shared-a", "shared", root, false, "", nil, rpc, runtime, lookup, nil)
			m := &MigrationHTTPState{GatewayID: "shared-a", OpenClawDir: root, Runtime: runtime, Lifecycle: lifecycle, LookupEnv: lookup}
			sha := strings.Repeat("b", 40)
			source := map[string]any{"sourcePodUid": "source-pod", "sourceOpenClawSourceSha": sha}
			body := map[string]any{"migrationId": "mig-1", "gatewayId": "shared-a", "uid": "uid-alice", "slug": "alice", "sharedSource": source}
			receipt := filepath.Join(dir, ".shared-durable-unmounts")
			var setupErr error
			malformed := false
			switch mode {
			case "existing directory":
				setupErr = os.Mkdir(receipt, 0700)
			case "receipt read-only":
				if os.Geteuid() == 0 {
					t.Skip("root bypasses mode-bit write permissions")
				}
				setupErr = os.Mkdir(receipt, 0500)
			case "receipt file":
				setupErr = os.WriteFile(receipt, nil, 0600)
			case "receipt symlink":
				setupErr = os.Symlink(t.TempDir(), receipt)
			case "missing root":
				env["OPENCLAW_STATE_DIR"] = filepath.Join(dir, "missing")
			case "wrong pod":
				source["sourcePodUid"] = "replacement"
			case "wrong gateway":
				lifecycle.GatewayID = "shared-other"
			case "isolated":
				lifecycle.Isolated = true
			case "missing RPC":
				lifecycle.RPC = nil
			case "unmounted":
				runtime.SetMountedUsers([]string{"bob"})
			case "bad source sha":
				source["sourceOpenClawSourceSha"] = "abcd"
				malformed = true
			case "missing source sha":
				delete(source, "sourceOpenClawSourceSha")
				malformed = true
			case "mixed scope":
				body["sharedEligibility"] = map[string]any{"targetPodUid": "source-pod"}
				malformed = true
			case "target fields":
				body["targetOpenClawSourceSha"] = sha
				malformed = true
			case "bad uid":
				body["uid"] = "bad/uid"
				malformed = true
			}
			if setupErr != nil {
				t.Fatal(setupErr)
			}
			p, err := m.configPreflight(&SignedMigrationEnvelope{Slug: "alice", MigrationID: "mig-1", Parsed: body})
			if malformed {
				if err == nil {
					t.Fatal("accepted malformed source")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if mode == "changed pod" {
				env["POD_UID"] = "replacement"
			}
			p.installed = func(string) (string, error) {
				if mode == "other build" {
					return strings.Repeat("c", 40), nil
				}
				if mode == "lost mount" {
					runtime.SetMountedUsers([]string{"bob"})
				}
				return sha, nil
			}
			got, err := p.run(t.Context())
			if len(rpc.detached) > 0 {
				t.Fatal("preflight detached agents")
			}
			if mode != "default" && mode != "override" && mode != "existing directory" {
				if err == nil || got != nil {
					t.Fatalf("attested unavailable source: %v", got)
				}
				return
			}
			want := map[string]any{"sourcePodUid": "source-pod", "sourceOpenClawSourceSha": sha, "durableExclusionReceipts": true}
			if err != nil || !reflect.DeepEqual(got, want) || !slices.Equal(runtime.MountedUsers(), []string{"alice", "bob"}) {
				t.Fatalf("got %v, error %v, mounted %v", got, err, runtime.MountedUsers())
			}
			if mode == "existing directory" {
				dir = receipt
			}
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
				t.Fatalf("unexpected receipt writes: %v %v", entries, err)
			}
		})
	}
}

// The controller sends only sharedSource, without a target SHA or config revision.
// A stale pod must reach the runtime check (409), never the malformed-body path (400).
func TestSharedSourceSignedRequest(t *testing.T) {
	pub, key := testEd25519Pair(t)
	m := &MigrationHTTPState{GatewayID: "shared-a", PublicKey: pub, OpenClawDir: t.TempDir(), LookupEnv: func(k string) string {
		if k == "POD_UID" {
			return "replacement"
		}
		return ""
	}}
	const path = "/durable-rebuild-preflight/shared-a"
	raw := `{"migrationId":"mig-1","gatewayId":"shared-a","uid":"uid-alice","slug":"alice","sharedSource":{"sourcePodUid":"pod","sourceOpenClawSourceSha":"` + strings.Repeat("a", 40) + `"}}`
	req := httptest.NewRequest("POST", path, strings.NewReader(raw))
	req.Header.Set(SignatureHeader, SignFleetHTTPRequest(key, FleetHTTPRequest{Method: "POST", Path: path, JobID: GatewayScopedJobID("durable-rebuild-preflight/mig-1", m.GatewayID), RawBody: raw}, time.Now().UnixMilli()))
	rec := httptest.NewRecorder()
	NewHTTPHandler(ServerOptions{GatewayID: m.GatewayID, Migration: m}).ServeHTTP(rec, req)
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), "durable_config_preflight_unavailable") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

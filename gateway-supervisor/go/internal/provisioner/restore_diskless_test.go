package provisioner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

func TestDisklessReturnRestore(t *testing.T) {
	git, cmd, fixture, _ := checkoutFixture(t)
	commit := cmd(fixture, "rev-parse", "HEAD")
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ops := &storeFixture{agent: fleetbroker.AgentAnchor{AgentID: freshCoach, StoreID: "22222222-2222-4222-8222-222222222222", Schema: "new_agent"}}
	local := runtimerestore.AgentStorePath(root, freshCoach)
	if err := os.MkdirAll(filepath.Dir(local), 0700); err != nil {
		t.Fatal(err)
	}
	creds := filepath.Join(root, "fixture")
	for path, data := range map[string]string{creds: "fixture", local: "fixture", filepath.Join(root, "openclaw.json"): `{"database":{"engine":"postgres"}}`} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const id = "builder-return-source-g1"
	const mig = "mig-" + id
	a := dispatchFixture()
	a.FreshRuntimeStores, a.ExpectedSystemConfigCommit = false, ""
	a.OperationID, a.AttemptID, a.MigrationID = id, id+"-5", mig
	owner, coach, channel := strings.Repeat("a", 26), strings.Repeat("b", 26), strings.Repeat("c", 26)
	snap := map[string]any{"uid": "owner", "slug": "alice", "gatewayId": "gw-test", "status": "complete", "repoUrl": git.URL + "/alice/workspace.git", "planInputs": map[string]any{}, "persona": nil, "contextTemplateKey": "fixture", "runtimeMutationFenced": true, "restoreAuthority": a, "restoreWorkspaceCommits": map[string]string{"workspace": commit}, "customerMmUserId": owner, "coachMmUserId": coach, "coachToken": "fixture", "channels": []map[string]string{{"scope": "workspace", "kind": "coach-dm", "channelId": channel}}}
	var absent, stale atomic.Bool
	var reports atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/gitea/http-token":
			fmt.Fprintf(w, `{"username":"fixture","token":"fixture","authorizationHeader":"Basic fixture","remoteBaseUrl":%q,"expiresAt":%d}`, git.URL, time.Now().Add(time.Hour).UnixMilli())
		case "/internal/fleet/user-snapshot":
			if stale.Load() {
				w.WriteHeader(403)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"user": snap})
		case "/internal/fleet/agent-anchors/read":
			anchors := []fleetbroker.AgentAnchor{ops.agent}
			if absent.Load() {
				anchors = anchors[:0]
			}
			json.NewEncoder(w).Encode(map[string]any{"anchors": anchors, "assignment": map[string]any{"uid": "owner", "state": "serving", "epoch": 8}})
		case "/internal/fleet/agent-anchors/report":
			var body map[string]any
			if json.NewDecoder(r.Body).Decode(&body) != nil || body["assignmentEpoch"] != float64(8) || body["freshRuntimeStoreRestore"] != nil {
				t.Error("unexpected custody report")
			}
			reports.Add(1)
			w.WriteHeader(204)
		case "/api/v4/users/me":
			fmt.Fprintf(w, `{"id":%q}`, coach)
		case "/api/v4/channels/" + channel:
			fmt.Fprintf(w, `{"id":%q,"type":"P"}`, channel)
		case "/api/v4/channels/" + channel + "/members/" + owner:
			fmt.Fprintf(w, `{"channel_id":%q,"user_id":%q}`, channel, owner)
		case "/api/v4/channels/" + channel + "/posts":
			fmt.Fprint(w, `{"order":[],"posts":{}}`)
		default:
			t.Error(r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	env := map[string]string{"POD_UID": "p2", "OPENCLAW_DIR": root, "GATEWAY_ID": "gw-test", "GATEWAY_CLASS": "shared", "OCTOGEE_API_SA_TOKEN_PATH": creds, "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": creds, "FLEET_BROKER_URL": srv.URL, "OCTOGEE_API_URL": srv.URL, "GITEA_URL": git.URL, "GITEA_ADMIN_BROKER_URL": srv.URL, "MM_URL": srv.URL}
	lookup := func(k string) string { return env[k] }
	rpc := &mountRPC{deliveryRPC: deliveryRPC{root: root}, profiles: func([]string) error { return nil }}
	l := NewLifecycleService("gw-test", "shared", root, false, "", NewProvisionerBroker("gw-test", "gw-test", lookup, srv.Client()), rpc, NewRuntimeTracker(), lookup, func(s string) { t.Log(s) })
	l.mountAnchorOps = ops
	l.mountProfiles.ReadAuthStore = func(context.Context, string) (map[string]any, error) { return nil, nil }
	public, key := testEd25519Pair(t)
	m := &MigrationHTTPState{GatewayID: "gw-test", PublicKey: public, Lifecycle: l, Runtime: l.Runtime, LookupEnv: lookup}
	m.Log = func(s string) { t.Errorf("unexpected fresh restore diagnostics on diskless return: %q", s) }
	call := func(sha string, code int) {
		t.Helper()
		raw, err := json.Marshal(map[string]any{"uid": "owner", "slug": "alice", "migrationId": mig, "snapshot": snap, "workspaceCommits": map[string]string{"workspace": sha}})
		if err != nil {
			t.Fatal(err)
		}
		const path = "/resume-restore/gw-test"
		req := httptest.NewRequest("POST", path, strings.NewReader(string(raw)))
		req.Header.Set(SignatureHeader, SignFleetHTTPRequest(key, FleetHTTPRequest{Method: "POST", Path: path, JobID: GatewayScopedJobID(mig, m.GatewayID), RawBody: string(raw)}, time.Now().UnixMilli()))
		rec := httptest.NewRecorder()
		m.HandleRestore(rec, req, m.GatewayID)
		if rec.Code != code || strings.Contains(rec.Body.String(), `"restored":true`) != (code == 200) {
			t.Fatalf("response %d %s", rec.Code, rec.Body.String())
		}
	}
	user, err := l.Broker.UserSnapshot(t.Context(), "owner")
	if err != nil || validateMount(user, "owner", "alice", "gw-test") == nil {
		t.Fatal("ordinary mount must remain fenced", err)
	}
	call(strings.Repeat("f", 40), 409)
	absent.Store(true)
	call(commit, 409)
	if rpc.created || reports.Load() != 0 || HasMountedMarker(l.CustomersDir, "alice") {
		t.Fatal("mounted without complete store evidence")
	}
	absent.Store(false)
	if err := WriteMigratingInPin(l.CustomersDir, "alice", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	call(commit, 200)
	if _, err := os.Lstat(filepath.Join(l.CustomersDir, "alice", MigratingInPinFile)); !os.IsNotExist(err) {
		t.Fatalf("same-build diskless restore left migrating-in pin behind: %v", err)
	}
	// mountRPC saves only the patch. Restore the unchanged engine setting.
	if err := os.WriteFile(l.OpenClawConfig, []byte(`{"database":{"engine":"postgres"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	absent.Store(true)
	call(commit, 409)
	absent.Store(false)
	if err := WriteMigratingInPin(l.CustomersDir, "alice", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	call(commit, 200)
	if _, err := os.Lstat(filepath.Join(l.CustomersDir, "alice", MigratingInPinFile)); !os.IsNotExist(err) {
		t.Fatalf("same-build diskless restore left migrating-in pin behind: %v", err)
	}
	if !rpc.ready || !slices.Contains(l.Runtime.MountedUsers(), "alice") || reports.Load() != 1 || !HasMountedMarker(l.CustomersDir, "alice") {
		t.Fatal("missing restore receipt")
	}
	stale.Store(true)
	call(commit, 409)
}

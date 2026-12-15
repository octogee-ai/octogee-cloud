package provisioner

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRsyncAttemptFence(t *testing.T) {
	m := &MigrationHTTPState{}
	p := transferRequest{transferScope: transferScope{"mig", "alice", "pre"}, body: map[string]any{}}
	for _, tc := range []struct {
		id     string
		seq    float64
		status int
	}{
		{"id", 0, 400}, {"id", 1.5, 400}, {"id", 1, 0}, {"id", 2, 409}, {"next", 1, 409}, {"", 2, 409}, {"next", 2, 0},
	} {
		p.attemptID = tc.id
		p.body["transferAttempt"] = tc.seq
		if got := m.admitAttempt(p); got != tc.status {
			t.Fatalf("attempt %v got %d", tc, got)
		}
	}
	if addr, err := transferBind(nil, ""); err != nil || addr.Port() != 30873 {
		t.Fatalf("port: %v %v", addr, err)
	}
}

func TestRsyncStagingScope(t *testing.T) {
	for rel, ok := range map[string]bool{"customers/alice/note": true, "customers/bob/note": false, "customer-keys/alice/key": false, "agents/octogee-bob-coach/note": false, "customers/alice/openclaw-agent.sqlite": false, "customers/alice/link": false} {
		s := &rsyncImportSession{transferScope: transferScope{"m", "alice", "pre"}, stage: t.TempDir()}
		stage := filepath.Join(s.stage, rel)
		if err := os.MkdirAll(filepath.Dir(stage), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(s.stage, "customers", "alice"), 0700); err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(rel, "link") {
			if err := os.Symlink("other", stage); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(stage, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := checkedImportRoots(s); (err == nil) != ok {
			t.Errorf("%s: %v", rel, err)
		}
	}
}

func TestNativeRsyncSigned(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux rsync 3 and openssl")
	}
	if _, err := os.Stat(rsyncBin); err != nil {
		t.Skip("requires rsync")
	}
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/fleet/user-snapshot":
			fmt.Fprint(w, `{"user":{"uid":"u","slug":"alice","gatewayId":"src","status":"complete","persona":null,"planInputs":{},"contextTemplateKey":"test"}}`)
		case "/internal/fleet/uid-for-slug":
			fmt.Fprint(w, `{"uid":"u"}`)
		case "/internal/fleet/assignment-roster":
			fmt.Fprint(w, `{"assignments":[{"uid":"u","epoch":1,"state":"quiescing"}]}`)
		case "/internal/fleet/agent-anchors/read":
			fmt.Fprint(w, `{"anchors":[{"agentId":"octogee-alice-coach","storeId":"11111111-aaaa-bbbb-cccc-dddddddddddd","schema":"test"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer broker.Close()
	fixture := filepath.Join(t.TempDir(), "fixture")
	if err := os.WriteFile(fixture, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	reserve, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(reserve.Addr().(*net.TCPAddr).Port)
	_ = reserve.Close()
	env := func(k string) string {
		switch k {
		case "OCTOGEE_API_SA_TOKEN_PATH", "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH":
			return fixture
		case "FLEET_BROKER_URL", "OCTOGEE_API_URL":
			return broker.URL
		case "POD_UID":
			return "pod"
		case "MIGRATION_RSYNC_PORT":
			return port
		}
		return ""
	}
	pub, key := testEd25519Pair(t)
	src, dst := t.TempDir(), t.TempDir()
	source := &LifecycleService{Broker: NewProvisionerBroker("src", "r", env, broker.Client())}
	state := func(id, dir string, life *LifecycleService) *MigrationHTTPState {
		return &MigrationHTTPState{GatewayID: id, OpenClawDir: dir, PublicKey: pub, LookupEnv: env, Runtime: NewRuntimeTracker(), Lifecycle: life, ReadImportPermit: func(context.Context, string) (string, error) { return "permitted", nil }}
	}
	from, to := state("src", src, source), state("dst", dst, &LifecycleService{})
	defer func() {
		if to.receiving != nil {
			to.receiving.close()
		}
	}()
	call := signedTransferCall(t, key)
	for _, rel := range []string{"customers/alice/data", "customers/alice/workspace/.mounted", "customers/alice/.system/.mounted", "agents/octogee-alice-coach/openclaw-agent.sqlite", "customer-keys/alice/fixture", "customers/bob/other"} {
		p := filepath.Join(src, rel)
		if err = os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(p, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const prepare = "prepare-rsync-import"
	const finish = "finish-rsync-import"
	const abort = "abort-rsync-import"
	const push = "push-rsync-state"
	for _, mode := range []string{"pre", "keys"} {
		request := func(op, id string) map[string]any {
			b := map[string]any{"migrationId": "mig", "slug": "alice", "mode": mode, "rpcPhase": op}
			if op != push {
				b["transferAttemptId"] = id
			}
			if op == prepare || op == push {
				b["transferUser"] = "test"
				b["transferKey"] = "fixture"
			}
			if op == prepare {
				b["sourcePodIp"] = "127.0.0.1"
				b["transferAttempt"] = map[string]int{"old": 1, "current": 2}[id]
			}
			return b
		}
		old := call(to, prepare, request(prepare, "old"), 200)
		call(to, prepare, request(prepare, "old"), 409)
		if mode == "pre" {
			interruptTransfer(t, to.receiving.listener)
			call(to, finish, request(finish, "old"), 409)
			if to.receiving != nil || dirExists(filepath.Join(dst, "customers")) {
				t.Fatal("partial transfer survived an interruption")
			}
		}
		result := call(to, prepare, request(prepare, "current"), 200)
		if result["certificatePem"] == old["certificatePem"] {
			t.Fatal("attempt reused certificate")
		}
		call(to, abort, request(abort, "old"), 409)
		call(to, finish, request(finish, "old"), 409)
		send := request(push, "")
		send["targetHost"], send["targetPort"], send["targetCertificatePem"] = result["host"], result["port"], result["certificatePem"]
		call(from, push, send, 200)
		call(to, finish, request(finish, "current"), 200)
		call(to, finish, request(finish, "current"), 404)
		rel := "customers/alice/data"
		if mode == "keys" {
			rel = "customer-keys/alice/fixture"
		} else if dirExists(filepath.Join(dst, "customer-keys")) {
			t.Fatal("key files sent with pre-copy")
		}
		if raw, err := os.ReadFile(filepath.Join(dst, rel)); err != nil || string(raw) != "fixture" {
			t.Fatalf("%s: %s %v", mode, raw, err)
		}
	}
	for _, rel := range []string{"agents", "customers/bob", "customers/alice/.system/.mounted"} {
		if _, err = os.Lstat(filepath.Join(dst, rel)); !os.IsNotExist(err) {
			t.Fatalf("published %s during pre-copy", rel)
		}
	}
	if data, err := os.ReadFile(filepath.Join(dst, "customers/alice/workspace/.mounted")); err != nil || string(data) != "fixture" {
		t.Fatal("lost a user workspace file", err)
	}
	if !IsMigratingInPinned(filepath.Join(dst, "customers"), "alice", 60000, time.Now().UnixMilli()) {
		t.Fatal("pre-copy is not pinned")
	}
	call(to, finish, map[string]any{"migrationId": "mig", "slug": "alice", "mode": "final", "rpcPhase": finish}, 409)
	call(to, "activate-import", map[string]any{"migrationId": "mig", "slug": "alice"}, 409)
	if len(to.Runtime.MountedUsers()) > 0 || HasMountedMarker(filepath.Join(dst, "customers"), "alice") {
		t.Fatal("unproven activation")
	}
}
func TestRsyncTargetClaimBinding(t *testing.T) {
	ctx := t.Context()
	var changed, changedOwner atomic.Bool
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			http.Error(w, "bad", 400)
			return
		}
		if r.URL.Path != "/internal/fleet/agent-anchors/read" || body["gatewayId"] != "dst" || body["revisionId"] != "dst" ||
			body["uid"] != nil || body["slug"] != "alice" || body["migrationId"] != "mig-test" {
			t.Error("unexpected target request", body)
			http.Error(w, "bad", 400)
			return
		}
		owner := "abcdefghijklmnopqrstuvwxyz"
		if changedOwner.Load() {
			owner = "zyxwvutsrqponmlkjihgfedcba"
		}
		started := 12345
		if changed.Load() {
			started++
		}
		fmt.Fprintf(w, `{"assignment":{"uid":"u1","state":"quiescing","epoch":0},"migration":{"migrationId":"mig-test","sourceGatewayId":"src","sourceEpoch":0,"claimStartedAt":%d},"mattermostUserId":%q,"sharedToShared":true,"anchors":[{"agentId":"octogee-alice-coach","storeId":"11111111-aaaa-bbbb-cccc-dddddddddddd","schema":"coach"}]}`, started, owner)
	}))
	defer broker.Close()
	fixture := filepath.Join(t.TempDir(), "fixture")
	if err := os.WriteFile(fixture, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	env := func(key string) string {
		switch key {
		case "OCTOGEE_API_SA_TOKEN_PATH", "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH":
			return fixture
		case "FLEET_BROKER_URL", "OCTOGEE_API_URL":
			return broker.URL
		case "POD_UID":
			return "pod1"
		}
		return ""
	}
	m := &MigrationHTTPState{GatewayID: "dst", LookupEnv: env, Lifecycle: &LifecycleService{Broker: NewProvisionerBroker("dst", "dst", env, broker.Client())}}
	scope := transferScope{"mig-test", "alice", "final"}
	claim, err := m.transferClaim(ctx, scope, false)
	handoff, workspace := m.handoff(scope, claim, t.TempDir())
	if err != nil || workspace.Custody.UID != "u1" || workspace.Custody.Epoch != nil || len(handoff.Anchors) != 1 || len(workspace.Agents) != 1 {
		t.Fatal(err, workspace)
	}
	if err := handoff.Current(ctx); err != nil {
		t.Fatal(err)
	}
	if claim.roster.MattermostUserID != "abcdefghijklmnopqrstuvwxyz" {
		t.Fatal("broker omitted the target owner")
	}
	old := claim
	old.roster.MattermostUserID = ""
	if rosterDigest(old) != rosterDigest(claim) {
		t.Fatal("owner metadata invalidated a pre-upgrade publication")
	}
	changedOwner.Store(true)
	if handoff.Current(ctx) == nil || workspace.Current(ctx) == nil {
		t.Fatal("accepted changed Mattermost owner")
	}
	changedOwner.Store(false)
	changed.Store(true)
	if handoff.Current(ctx) == nil || workspace.Current(ctx) == nil {
		t.Fatal("accepted a replaced migration claim")
	}
}

func signedTransferCall(t *testing.T, key ed25519.PrivateKey) func(*MigrationHTTPState, string, map[string]any, int) map[string]any {
	return func(m *MigrationHTTPState, op string, body map[string]any, status int) map[string]any {
		t.Helper()
		raw, path, signature := signedTransferRequest(t, key, m.GatewayID, op, body)
		r := httptest.NewRequest("POST", path, strings.NewReader(raw))
		r.Header.Set(SignatureHeader, signature)
		w := httptest.NewRecorder()
		NewHTTPHandler(ServerOptions{GatewayID: m.GatewayID, Migration: m}).ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s: got %d want %d: %s", op, w.Code, status, w.Body)
		}
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
}

func signedTransferRequest(t *testing.T, key ed25519.PrivateKey, id, op string, body map[string]any) (string, string, string) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	path := "/" + op + "/" + id
	return string(raw), path, SignFleetHTTPRequest(key, FleetHTTPRequest{Method: "POST", Path: path, JobID: GatewayScopedJobID(body["migrationId"].(string), id), RawBody: string(raw)}, time.Now().UnixMilli())
}

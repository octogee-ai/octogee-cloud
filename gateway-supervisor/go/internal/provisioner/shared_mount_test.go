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
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

// Simulate the OpenClaw boundary, including the files written when Native
// creates a store and the namespace-specific address required to connect.
type mountRPC struct {
	deliveryRPC
	profiles    func([]string) error
	created     bool
	automation  bool
	endpoint    string
	coachGroups any
}

func (r *mountRPC) BrokerProfilesMaterialize(_ context.Context, ids []string) error {
	return r.profiles(ids)
}

func (r *mountRPC) AgentsCreate(_ context.Context, in map[string]any) (string, error) {
	if in["name"] != freshCoach || in["workspace"] != filepath.Join(r.root, "customers", "alice") {
		return "", errRefuseStage
	}
	r.created = true
	r.cfg = map[string]any{"agents": map[string]any{"entries": map[string]any{freshCoach: in}}}
	return freshCoach, os.WriteFile(runtimerestore.AgentStorePath(r.root, freshCoach), []byte("fixture"), 0600)
}

func (r *mountRPC) ConfigPatch(_ context.Context, patch any, base string, paths []string) (ConfigPatchResult, error) {
	accounts := asMap(asMap(asMap(asMap(patch)["channels"])["mattermost"])["accounts"])
	r.endpoint, _ = asMap(accounts["alice-coach"])["baseUrl"].(string)
	r.coachGroups = asMap(accounts["alice-coach"])["groups"]
	r.ready = r.endpoint == "${MM_URL}"
	r.cfg = patch
	b, err := json.Marshal(patch)
	if err != nil {
		return ConfigPatchResult{}, err
	}
	return ConfigPatchResult{OK: true, Config: patch, Hash: "new"}, os.WriteFile(filepath.Join(r.root, "openclaw.json"), b, 0600)
}

func (r *mountRPC) CronAdd(_ context.Context, spec map[string]any) (CronAddResult, error) {
	if spec["agentId"] != freshCoach || !r.ready {
		return CronAddResult{}, errRefuseStage
	}
	return CronAddResult{ID: "job", Created: true}, nil
}

func (r *mountRPC) CronRequest(_ context.Context, method string, params map[string]any) (any, error) {
	r.automation = method == "cron.scratch.set" && params["id"] == "job"
	return map[string]any{"ok": r.automation}, nil
}

func TestSharedMountFirstAssignment(t *testing.T) {
	git, _, _, _ := checkoutFixture(t)
	for _, test := range []struct {
		name, diagnostic string
		created          bool
	}{
		{"new", "", true},
		{"quiescing", "anchor-read failed", false},
		{"different-store", "anchor-read failed", false},
		{"stale-epoch", "anchor-report http-403", true},
		{"profile-deferred", "profiles failed", true},
		{"project-clone-failed", "", true},
	} {
		t.Run(test.name, func(t *testing.T) { checkSharedMount(t, git.URL, test.name, test.diagnostic, test.created) })
	}
}

func checkSharedMount(t *testing.T, git, scenario, wantFailure string, wantCreate bool) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	projects := ""
	if scenario == "project-clone-failed" {
		projects = `,"projectCheckoutScope":"workspace-and-projects","projects":[{"projectSlug":"broken","giteaRepoName":"missing"}]`
	}
	snapshot := `{"uid":"u1","slug":"alice","gatewayId":"gw","status":"pending","provisionedBy":"service","planInputs":{},"contextTemplateKey":"fixture","persona":null,"customerMmUserId":"aaaaaaaaaaaaaaaaaaaaaaaaaa","coachToken":"fixture","channels":[{"scope":"workspace","kind":"coach-dm","channelId":"bbbbbbbbbbbbbbbbbbbbbbbbbb"}]` + projects + `}`
	const assignment = `{"uid":"u1","state":"serving","epoch":4}`
	var mu sync.Mutex
	var phases, reconcileErrors []string
	ops := &storeFixture{agent: fleetbroker.AgentAnchor{AgentID: freshCoach, StoreID: "22222222-2222-4222-8222-222222222222", Schema: "new_agent"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var in map[string]any
		if json.NewDecoder(r.Body).Decode(&in) != nil {
			w.WriteHeader(400)
			return
		}
		if r.URL.Path == "/internal/gitea/http-token" && in["slug"] == "alice" {
			fmt.Fprintf(w, `{"username":"fixture","token":"fixture","authorizationHeader":"Basic fixture","remoteBaseUrl":%q,"expiresAt":%d}`, git, time.Now().Add(time.Hour).UnixMilli())
			return
		}
		if in["gatewayId"] != "gw" {
			w.WriteHeader(400)
			return
		}
		switch r.URL.Path {
		case "/internal/fleet/assigned-users":
			fmt.Fprint(w, `{"users":[`+snapshot+`]}`)
			return
		case "/internal/fleet/assignment-roster":
			fmt.Fprint(w, `{"assignments":[`+assignment+`]}`)
			return
		case "/internal/fleet/user-snapshot":
			fmt.Fprint(w, `{"user":`+snapshot+`}`)
			return
		case "/internal/fleet/agent-anchors/read":
			if scenario == "quiescing" {
				fmt.Fprint(w, `{"anchors":[],"assignment":{"uid":"u1","state":"quiescing","epoch":4}}`)
				return
			}
			if scenario == "different-store" {
				fmt.Fprint(w, `{"anchors":[{"agentId":"octogee-alice-coach","storeId":"22222222-2222-4222-8222-222222222222","schema":"different"}],"assignment":`+assignment+"}")
				return
			}
			fmt.Fprint(w, `{"anchors":[],"assignment":`+assignment+`}`)
			return
		case "/internal/fleet/agent-anchors/report":
			a, _ := in["anchors"].([]any)
			if len(a) != 1 || asMap(a[0])["storeId"] != ops.agent.StoreID || in["assignmentState"] != "serving" || in["assignmentEpoch"] != float64(4) {
				t.Error("wrong store custody receipt")
				w.WriteHeader(403)
				return
			}
			if scenario == "stale-epoch" {
				http.Error(w, "fixture private detail", 403)
				return
			}
			phases = append(phases, "anchored")
		case "/internal/fleet/provisioning-readiness", "/internal/fleet/set-agent-ids", "/internal/fleet/clear-reconcile-error":
		case "/internal/fleet/set-provisioning-status":
			phases = append(phases, fmt.Sprint(in["status"]))
		case "/internal/fleet/mounted":
			if in["mounted"] == true {
				phases = append(phases, "mounted")
			}
		case "/internal/fleet/provisioned":
			if in["first"] == true {
				phases = append(phases, "first")
			}
		case "/internal/fleet/reconcile-error":
			reconcileErrors = append(reconcileErrors, fmt.Sprint(in["message"]))
			if wantFailure == "" && scenario != "project-clone-failed" {
				t.Errorf("reconciliation failed: %v", in["message"])
			}
		default:
			t.Errorf("unexpected broker path: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(204)
	}))
	defer srv.Close()
	fixture := filepath.Join(root, "fixture")
	if err := os.WriteFile(fixture, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"OPENCLAW_DIR": root, "GATEWAY_ID": "gw", "GATEWAY_CLASS": "shared", "OCTOGEE_API_SA_TOKEN_PATH": fixture, "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": fixture, "FLEET_BROKER_URL": srv.URL, "OCTOGEE_API_URL": srv.URL, "GITEA_URL": git, "GITEA_ADMIN_BROKER_URL": srv.URL, "MM_URL": "http://mattermost.octogee-local.svc.cluster.local:8065"}
	lookup := func(k string) string { return env[k] }
	rpc := &mountRPC{deliveryRPC: deliveryRPC{root: root}}
	var diagnostic string
	l := NewLifecycleService("gw", "shared", root, false, "", NewProvisionerBroker("gw", "gw", lookup, srv.Client()), rpc, NewRuntimeTracker(), lookup, func(s string) {
		if strings.HasPrefix(s, "[native-mount] ") {
			diagnostic = s
		}
	})
	l.mountAnchorOps = ops
	l.mountProfiles.ReadAuthStore = func(context.Context, string) (map[string]any, error) { return nil, nil }
	if l.mountProfiles.SecretsApply == nil {
		t.Fatal("native mount lacks runtime broker profile RPC")
	}
	restoring := false
	rpc.profiles = func(ids []string) error {
		if restoring {
			return nil
		}
		if scenario == "profile-deferred" {
			return errRefuseStage
		}
		if !slices.Equal(ids, []string{freshCoach}) || !rpc.created || rpc.ready {
			return errRefuseStage
		}
		mu.Lock()
		defer mu.Unlock()
		phases = append(phases, "profiles")
		return nil
	}
	if scenario == "different-store" {
		file := runtimerestore.AgentStorePath(root, freshCoach)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(l.OpenClawConfig, []byte(`{"database":{"families":{"agent":{"engine":"postgres"}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := l.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if wantFailure != "" {
		if diagnostic != "[native-mount] "+wantFailure || rpc.created != wantCreate || rpc.endpoint != "" || rpc.automation || slices.Contains(phases, "complete") || slices.Contains(phases, "mounted") || HasMountedMarker(l.CustomersDir, "alice") {
			t.Fatalf("unexpected result: diagnostic=%q created=%t endpoint=%q phases=%v", diagnostic, rpc.created, rpc.endpoint, phases)
		}
		return
	}
	if !rpc.ready || !rpc.created || !rpc.automation || !slices.Equal(phases, []string{"provisioning", "anchored", "profiles", "complete", "mounted", "first"}) || !slices.Equal(l.GetMountObservedSlugs(), []string{"alice"}) {
		t.Fatalf("mount failed: endpoint=%q created=%t automation=%t phases=%v", rpc.endpoint, rpc.created, rpc.automation, phases)
	}
	if groups, _ := json.Marshal(rpc.coachGroups); string(groups) != `{"*":{},"bbbbbbbbbbbbbbbbbbbbbbbbbb":{"requireMention":false}}` {
		t.Fatalf("mount wrote coach groups %s, want the mention default for the one coach channel", groups)
	}
	if scenario != "project-clone-failed" {
		if len(reconcileErrors) != 0 {
			t.Fatalf("unexpected reconcile errors: %v", reconcileErrors)
		}
		return
	}
	if !HasMountedMarker(l.CustomersDir, "alice") || !slices.Equal(reconcileErrors, []string{"project checkout still absent after 1 converge(s): broken"}) {
		t.Fatalf("pending clone did not settle as mounted and erroring: marker=%t errors=%v", HasMountedMarker(l.CustomersDir, "alice"), reconcileErrors)
	}
	l.mu.Lock()
	applied, retry := l.appliedFP["alice"], l.cloneRetry["alice"]
	l.mu.Unlock()
	if !strings.HasPrefix(applied, pendingCloneFingerprintPrefix) || retry == nil || retry.Attempts != 1 || retry.NextAtMs <= time.Now().UnixMilli() {
		t.Fatalf("pending clone must record its marker and back off: applied=%q retry=%+v", applied, retry)
	}
	restoring = true
	mu.Unlock()
	public, key := testEd25519Pair(t)
	m := &MigrationHTTPState{GatewayID: "gw", PublicKey: public, Lifecycle: l}
	body := `{"uid":"u1","slug":"alice","migrationId":"mig-1","snapshot":` + snapshot + `}`
	req := httptest.NewRequest("POST", "/restore/gw", strings.NewReader(body))
	req.Header.Set(SignatureHeader, SignFleetHTTPRequest(key, FleetHTTPRequest{Method: "POST", Path: "/restore/gw", JobID: GatewayScopedJobID("mig-1", "gw"), RawBody: body}, time.Now().UnixMilli()))
	rec := httptest.NewRecorder()
	m.HandleRestore(rec, req, "gw")
	mu.Lock()
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"restored":true`) {
		t.Fatalf("a restore that leaves a project pending must still report restored: %d %s", rec.Code, rec.Body.String())
	}
	l.mu.Lock()
	applied = l.appliedFP["alice"]
	l.mu.Unlock()
	if !strings.HasPrefix(applied, pendingCloneFingerprintPrefix) {
		t.Fatalf("a restore that leaves a project pending must leave the reconcile a stale fingerprint: %q", applied)
	}
}

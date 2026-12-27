package provisioner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
)

func TestSharedPublicationOutlivesImportPin(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	check(err)
	var status atomic.Int32
	status.Store(200)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/fleet/assigned-users":
			fmt.Fprint(w, `{"users":[]}`)
		case "/internal/fleet/assignment-roster":
			fmt.Fprint(w, `{"assignments":[]}`)
		case "/internal/fleet/uid-for-slug":
			w.WriteHeader(http.StatusNotFound)
		case "/internal/fleet/agent-anchors/read":
			w.WriteHeader(int(status.Load()))
			fmt.Fprint(w, `{"sharedToShared":true,"assignment":{"uid":"u1","epoch":1,"state":"quiescing"},"migration":{"migrationId":"mig-test","sourceGatewayId":"src","sourceEpoch":1,"claimStartedAt":100},"anchors":[{"agentId":"octogee-alice-coach","storeId":"a0556906-dcae-4809-9f22-9ee01d658379","schema":"alice_coach"}]}`)
		default:
			t.Error(r.URL.Path)
			w.WriteHeader(403)
		}
	}))
	defer srv.Close()
	file := filepath.Join(root, "fixture")
	check(os.WriteFile(file, []byte("fixture"), 0600))
	env := func(key string) string {
		return map[string]string{"POD_UID": "pod", "OCTOGEE_API_URL": srv.URL, "FLEET_BROKER_URL": srv.URL, "OCTOGEE_API_SA_TOKEN_PATH": file, "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": file}[key]
	}
	rpc := &evictRPC{deliveryRPC: &deliveryRPC{root: root, cfg: map[string]any{"agents": map[string]any{"entries": map[string]any{"octogee-alice-coach": map[string]any{}}}}}}
	lifecycle := func() *LifecycleService {
		return NewLifecycleService("dst", "shared", root, false, "", NewProvisionerBroker("dst", "dst", env, srv.Client()), rpc, NewRuntimeTracker(), env, func(string) {})
	}
	m := &MigrationHTTPState{GatewayID: "dst", OpenClawDir: root, LookupEnv: env, Lifecycle: lifecycle()}
	scope := transferScope{"mig-test", "alice", "final"}
	claim, err := m.transferClaim(ctx, scope, false)
	check(err)
	landing, err := os.MkdirTemp(root, ".migration-landing-")
	check(err)
	for _, name := range []string{"customers/alice", "agents/octogee-alice-coach"} {
		check(os.MkdirAll(filepath.Join(landing, name), 0700))
	}
	tx, err := m.newPublication(ctx, scope, claim, landing, func(ctx context.Context) error { return ctx.Err() })
	check(err)
	check(tx.install(ctx))
	tx.Manifest[0] = 1
	check(tx.mark("patching"))
	// Simulate a fresh auxiliary process with no in-memory migration state.
	l := lifecycle()
	check(WriteMigratingInPin(l.CustomersDir, "alice", time.Now().Add(-time.Hour).UnixMilli()))
	for name, change := range map[string]func(*stageReceipt){
		"old pod":           func(i *stageReceipt) { i.Custody.PodUID = "old" },
		"other claim":       func(i *stageReceipt) { i.Authority[0]++ },
		"foreign directory": func(i *stageReceipt) { i.Moves[1].After.Inode++ },
		"unknown phase":     func(i *stageReceipt) { i.Phase = "unknown" },
	} {
		copy := tx.stageReceipt
		copy.Moves = append([]publishMove(nil), copy.Moves...)
		change(&copy)
		check(writeReceipt(filepath.Join(tx.dir, "intent.json"), copy))
		if l.holdSharedPublication(ctx, "alice") {
			t.Fatal("stale receipt held eviction", name)
		}
	}
	check(tx.mark("patching"))
	for _, code := range []int32{http.StatusOK, http.StatusServiceUnavailable, http.StatusForbidden} {
		status.Store(code)
		check(l.ReconcileOnce(ctx))
		_, err := os.Stat(filepath.Join(l.CustomersDir, "alice"))
		if code == http.StatusForbidden {
			if !os.IsNotExist(err) || rpc.detached != 1 {
				t.Fatal("abandoned publication prevented eviction", err)
			}
		} else if err != nil || rpc.detached != 0 {
			t.Fatal("evicted pending publication", code, err)
		}
	}
}

func TestSharedReconcileEvictionDoesNotDeadlockRetryPublication(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	check(err)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/fleet/assigned-users":
			fmt.Fprint(w, `{"users":[]}`)
		case "/internal/fleet/assignment-roster":
			fmt.Fprint(w, `{"assignments":[]}`)
		case "/internal/fleet/uid-for-slug":
			w.WriteHeader(http.StatusNotFound)
		case "/internal/fleet/agent-anchors/read":
			fmt.Fprint(w, `{"builderToShared":true,"assignment":{"uid":"u1","epoch":3,"state":"quiescing"},"migration":{"migrationId":"mig-return","sourceGatewayId":"builder","sourceEpoch":3,"claimStartedAt":200},"anchors":[{"agentId":"octogee-alice-coach","storeId":"a0556906-dcae-4809-9f22-9ee01d658379","schema":"alice_coach"}]}`)
		default:
			t.Error("unexpected call", r.URL.Path)
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer srv.Close()
	token := filepath.Join(root, "fixture")
	check(os.WriteFile(token, []byte("fixture"), 0600))
	env := func(key string) string {
		return map[string]string{
			"POD_UID":                               "pod",
			"OCTOGEE_API_URL":                       srv.URL,
			"FLEET_BROKER_URL":                      srv.URL,
			"OCTOGEE_API_SA_TOKEN_PATH":             token,
			"OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": token,
		}[key]
	}

	// Unrelated users and prefix neighbors must survive Alice's eviction.
	for _, rel := range []string{
		"agents/octogee-bob-coach/agent",
		"agents/octogee-alicesmith-coach/agent",
		"agents/octogee-alice-proj-garden-coach/agent",
	} {
		check(os.MkdirAll(filepath.Join(root, rel), 0700))
	}
	check(os.WriteFile(filepath.Join(root, "agents/octogee-bob-coach/agent/keep"), []byte("bob"), 0600))
	check(os.WriteFile(filepath.Join(root, "agents/octogee-alicesmith-coach/agent/keep"), []byte("alicesmith"), 0600))

	// Simulate an older retired.json from an earlier Shared -> Builder move (epoch 2).
	retiredFile, err := publicationFile(root, "alice", "retired.json")
	check(err)
	oldEpoch := int64(2)
	check(writeReceipt(retiredFile, retirement{
		IdentityCustody: sourcetransferstage.IdentityCustody{
			MigrationID: "mig-outbound",
			GatewayID:   "dst",
			UID:         "u1",
			PodUID:      "pod",
			Epoch:       &oldEpoch,
		},
		Agents: map[string]retiredAgent{
			"octogee-alice-coach": {Key: directoryKey{Device: 1, Inode: 1}, Store: "a0556906-dcae-4809-9f22-9ee01d658379", Schema: "alice_coach", Digest: "stale-digest"},
		},
	}))

	rpc := &removalRPC{hash: "h1", config: map[string]any{
		"agents": map[string]any{"entries": map[string]any{
			"octogee-alice-coach":             map[string]any{},
			"octogee-alice-proj-garden-coach": map[string]any{},
			"octogee-bob-coach":               map[string]any{},
			"octogee-alicesmith-coach":        map[string]any{},
		}},
		"bindings": []any{},
		"channels": map[string]any{"mattermost": map[string]any{"accounts": map[string]any{
			"alice-coach":      map[string]any{},
			"bob-coach":        map[string]any{},
			"alicesmith-coach": map[string]any{},
		}}},
	}}
	l := NewLifecycleService("dst", "shared", root, false, "", NewProvisionerBroker("dst", "dst", env, srv.Client()), rpc, NewRuntimeTracker(), env, func(line string) { t.Log(line) })
	var syncLogs []string
	m := &MigrationHTTPState{
		GatewayID:   "dst",
		OpenClawDir: root,
		LookupEnv:   env,
		Lifecycle:   l,
		Log:         func(line string) { syncLogs = append(syncLogs, line) },
	}
	scope := transferScope{migration: "mig-return", slug: "alice", mode: "final"}
	claim, err := m.transferClaim(ctx, scope, false)
	check(err)
	current := func(ctx context.Context) error { return ctx.Err() }

	// Step 1: First finish-rsync-import completes d.finish() (writes .mounted,
	// clears .migrating-in, deletes publishing/) before cutover-firestore runs.
	landing1, err := os.MkdirTemp(root, ".migration-landing-")
	check(err)
	for _, rel := range []string{"customers/alice", "agents/octogee-alice-coach/agent"} {
		check(os.MkdirAll(filepath.Join(landing1, rel), 0700))
	}
	check(os.WriteFile(filepath.Join(landing1, "agents/octogee-alice-coach/agent/openclaw-agent.sqlite"), []byte("anchor-v1"), 0600))
	tx1, err := m.newPublication(ctx, scope, claim, landing1, current)
	check(err)
	check(tx1.install(ctx))
	tx1.Manifest[0] = 1
	check(WriteMountedMarker(l.CustomersDir, "alice"))
	check(tx1.mark("mounted"))
	l.Runtime.MarkMounted("alice")
	check(clearMigratingInPin(l.CustomersDir, "alice"))
	check(tx1.finishFiles(ctx))

	// Step 2: ReconcileOnce runs before cutover-firestore and evicts Alice.
	check(l.ReconcileOnce(ctx))
	if _, err := os.Stat(filepath.Join(l.CustomersDir, "alice")); !os.IsNotExist(err) {
		t.Fatalf("expected customers/alice evicted, got %v", err)
	}
	for _, gone := range []string{"agents/octogee-alice-coach", "agents/octogee-alice-proj-garden-coach"} {
		if _, err := os.Lstat(filepath.Join(root, gone)); !os.IsNotExist(err) {
			t.Errorf("expected %s removed on reconcile eviction, got %v", gone, err)
		}
	}
	for _, kept := range []string{
		"agents/octogee-bob-coach/agent/keep",
		"agents/octogee-alicesmith-coach/agent/keep",
		".migration-publications/alice/retired.json",
	} {
		if _, err := os.Lstat(filepath.Join(root, kept)); err != nil {
			t.Fatalf("expected %s preserved across Alice eviction: %v", kept, err)
		}
	}

	// Step 3: Retry of finish-rsync-import must succeed cleanly without hitting publish-agent-claim.
	landing2, err := os.MkdirTemp(root, ".migration-landing-")
	check(err)
	for _, rel := range []string{"customers/alice", "agents/octogee-alice-coach/agent"} {
		check(os.MkdirAll(filepath.Join(landing2, rel), 0700))
	}
	check(os.WriteFile(filepath.Join(landing2, "agents/octogee-alice-coach/agent/openclaw-agent.sqlite"), []byte("anchor-v2"), 0600))
	tx2, err := m.newPublication(ctx, scope, claim, landing2, current)
	if err != nil {
		t.Fatalf("retry newPublication failed after reconcile eviction (logs=%v): %v", syncLogs, err)
	}
	check(tx2.install(ctx))

	// Negative check A: A foreign/unretired pre-existing agent dir without a valid
	// retired.json must still be refused with publish-agent-claim.
	foreignRoot, err := filepath.EvalSymlinks(t.TempDir())
	check(err)
	check(os.MkdirAll(filepath.Join(foreignRoot, "agents/octogee-alice-coach/agent"), 0700))
	check(os.WriteFile(filepath.Join(foreignRoot, "agents/octogee-alice-coach/agent/openclaw-agent.sqlite"), []byte("foreign"), 0600))
	foreignLanding, err := os.MkdirTemp(foreignRoot, ".migration-landing-")
	check(err)
	for _, rel := range []string{"customers/alice", "agents/octogee-alice-coach/agent"} {
		check(os.MkdirAll(filepath.Join(foreignLanding, rel), 0700))
	}
	var foreignLogs string
	foreignM := &MigrationHTTPState{
		GatewayID:   "dst",
		OpenClawDir: foreignRoot,
		LookupEnv:   env,
		Lifecycle:   NewLifecycleService("dst", "shared", foreignRoot, false, "", NewProvisionerBroker("dst", "dst", env, srv.Client()), rpc, NewRuntimeTracker(), env, func(string) {}),
		Log:         func(line string) { foreignLogs += line },
	}
	if _, err := foreignM.newPublication(ctx, scope, claim, foreignLanding, current); err == nil {
		t.Fatal("foreign pre-existing agent directory was overwritten without retirement proof")
	}
	if foreignLogs != "[native-sync] publish-agent-claim failed" {
		t.Fatalf("expected publish-agent-claim failure, got %q", foreignLogs)
	}

	// Negative check B: evictSlug (used by unmountSource) must keep detached
	// agent directories on disk so unmountSource can write retired.json.
	unmountRoot, err := filepath.EvalSymlinks(t.TempDir())
	check(err)
	check(os.MkdirAll(filepath.Join(unmountRoot, "customers/alice"), 0700))
	check(os.MkdirAll(filepath.Join(unmountRoot, "agents/octogee-alice-coach/agent"), 0700))
	unmountRPC := &removalRPC{hash: "h1", config: map[string]any{"agents": map[string]any{"entries": map[string]any{"octogee-alice-coach": map[string]any{}}}}}
	unmountL := NewLifecycleService("dst", "shared", unmountRoot, false, "", NewProvisionerBroker("dst", "dst", env, srv.Client()), unmountRPC, NewRuntimeTracker(), env, func(string) {})
	check(unmountL.evictSlug(ctx, "alice", func() error { return nil }))
	if _, err := os.Stat(filepath.Join(unmountRoot, "agents/octogee-alice-coach")); err != nil {
		t.Fatalf("unmount evictSlug removed detached agent dir before retired.json could be written: %v", err)
	}

	// Negative check C: ReconcileOnce eviction refuses a symlinked agent path
	// and preserves customers/alice and the symlink target.
	symRoot, err := filepath.EvalSymlinks(t.TempDir())
	check(err)
	targetDir := filepath.Join(symRoot, "foreign-agent")
	check(os.MkdirAll(targetDir, 0700))
	check(os.WriteFile(filepath.Join(targetDir, "keep"), []byte("target"), 0600))
	check(os.MkdirAll(filepath.Join(symRoot, "agents"), 0700))
	check(os.Symlink(targetDir, filepath.Join(symRoot, "agents/octogee-alice-coach")))
	check(os.MkdirAll(filepath.Join(symRoot, "customers/alice"), 0700))
	symRPC := &removalRPC{hash: "h1", config: map[string]any{"agents": map[string]any{"entries": map[string]any{"octogee-alice-coach": map[string]any{}}}}}
	symL := NewLifecycleService("dst", "shared", symRoot, false, "", NewProvisionerBroker("dst", "dst", env, srv.Client()), symRPC, NewRuntimeTracker(), env, func(string) {})
	check(symL.ReconcileOnce(ctx))
	if _, err := os.Stat(filepath.Join(symRoot, "customers/alice")); err != nil {
		t.Fatalf("expected customers/alice retained when agent dir removal was refused: %v", err)
	}
	if _, err := os.Stat(filepath.Join(targetDir, "keep")); err != nil {
		t.Fatalf("symlink target was modified: %v", err)
	}
}

func TestSharedFinishPreservesMigratingInPinUntilCutover(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := func() string {
		d, err := filepath.EvalSymlinks(t.TempDir())
		check(err)
		return d
	}
	sourceRoot, incomingRoot, dstRoot := dir(), dir(), dir()
	const owner = "aaaaaaaaaaaaaaaaaaaaaaaaaa"
	const agentID = "octogee-alice-coach"
	ownerID := owner
	built, err := BuildMattermostAccountsMap("alice", &ownerID, "coach-pat", nil)
	check(err)
	rawAccounts, err := json.Marshal(built)
	check(err)
	var accounts map[string]any
	check(json.Unmarshal(rawAccounts, &accounts))
	for _, acc := range accounts {
		accMap := acc.(map[string]any)
		delete(accMap, "groups")
		accMap["botToken"] = map[string]any{"source": "file", "provider": "octogee-mattermost", "id": "__OPENCLAW_REDACTED__"}
	}
	coachAccountRaw, err := json.Marshal(accounts)
	check(err)

	var assigned atomic.Bool
	var started atomic.Int64
	started.Store(100)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/fleet/assigned-users":
			if !assigned.Load() {
				fmt.Fprint(w, `{"users":[]}`)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"users": []any{map[string]any{
				"uid": "u1", "slug": "alice", "gatewayId": "dst", "status": "complete",
				"planInputs": map[string]any{}, "contextTemplateKey": "fixture", "persona": nil,
				"customerMmUserId": owner, "coachToken": "coach-pat", "channels": []any{},
			}}})
		case "/internal/fleet/assignment-roster":
			if !assigned.Load() {
				fmt.Fprint(w, `{"assignments":[]}`)
				return
			}
			fmt.Fprint(w, `{"assignments":[{"uid":"u1","slug":"alice","epoch":2,"state":"serving","source":"migrate-user"}]}`)
		case "/internal/fleet/user-snapshot":
			_ = json.NewEncoder(w).Encode(map[string]any{"user": map[string]any{
				"uid": "u1", "slug": "alice", "gatewayId": "dst", "status": "complete",
				"planInputs": map[string]any{}, "contextTemplateKey": "fixture", "persona": nil,
				"customerMmUserId": owner, "coachToken": "coach-pat", "channels": []any{},
			}})
		case "/internal/fleet/uid-for-slug":
			if !assigned.Load() {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			fmt.Fprint(w, `{"uid":"u1"}`)
		case "/internal/fleet/agent-anchors/read":
			fmt.Fprintf(w, `{"sharedToShared":true,"assignment":{"uid":"u1","epoch":1,"state":"quiescing"},"migration":{"migrationId":"mig-pin","sourceGatewayId":"src","sourceEpoch":1,"claimStartedAt":%d},"anchors":[{"agentId":"octogee-alice-coach","storeId":"a0556906-dcae-4809-9f22-9ee01d658379","schema":"alice_coach"}]}`, started.Load())
		case "/internal/fleet/reconcile-error":
			fmt.Fprint(w, `{"ok":true}`)
		default:
			t.Errorf("unexpected broker call: %s", r.URL.Path)
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer srv.Close()

	token := filepath.Join(dstRoot, "fixture")
	check(os.WriteFile(token, []byte("fixture"), 0600))
	env := func(key string) string {
		return map[string]string{
			"POD_UID":                               "pod-dst",
			"OCTOGEE_API_URL":                       srv.URL,
			"FLEET_BROKER_URL":                      srv.URL,
			"OCTOGEE_API_SA_TOKEN_PATH":             token,
			"OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": token,
		}[key]
	}

	write := func(root, rel string, data []byte) {
		p := filepath.Join(root, rel)
		check(os.MkdirAll(filepath.Dir(p), 0700))
		check(os.WriteFile(p, data, 0600))
	}
	write(sourceRoot, "customers/alice/IDENTITY.md", []byte("alice-identity"))
	write(sourceRoot, "applied-fingerprints.json", []byte(`{"alice":"0123456789abcdef"}`))
	write(sourceRoot, "secrets/mattermost-accounts.json", []byte(`{"alice-coach":"fixture"}`))
	srcWS, err := json.Marshal(filepath.Join(sourceRoot, "customers/alice"))
	check(err)
	write(sourceRoot, "openclaw.json", []byte(`{"agents":{"entries":{"`+agentID+`":{"workspace":`+string(srcWS)+`}}},"channels":{"mattermost":{"accounts":`+string(coachAccountRaw)+`}},"bindings":[{"agentId":"`+agentID+`","match":{"channel":"mattermost","accountId":"alice-coach"}}]}`))

	current := func(ctx context.Context) error { return ctx.Err() }
	srcEpoch := int64(1)
	srcPlan := sourcetransferstage.WorkspacePlan{
		Root: sourceRoot, Slug: "alice", Agents: []string{agentID}, Current: current,
		Custody: sourcetransferstage.IdentityCustody{UID: "u1", GatewayID: "src", PodUID: "pod-src", MigrationID: "mig-pin", Epoch: &srcEpoch},
	}
	_, err = sourcetransferstage.CaptureSharedSource(ctx, srcPlan, incomingRoot, filepath.Join(sourceRoot, "openclaw.json"))
	check(err)
	write(incomingRoot, "customers/alice/IDENTITY.md", []byte("alice-identity"))
	dstPlan := sourcetransferstage.WorkspacePlan{
		Root: incomingRoot, Slug: "alice", Agents: []string{agentID}, Current: current,
		Custody: sourcetransferstage.IdentityCustody{UID: "u1", GatewayID: "dst", PodUID: "pod-dst", MigrationID: "mig-pin"},
	}
	activation, err := sourcetransferstage.CaptureSharedTarget(ctx, dstPlan, dstRoot, srcPlan.Custody)
	check(err)

	rpc := &removalRPC{hash: "h1", config: map[string]any{
		"agents":   map[string]any{"entries": map[string]any{agentID: map[string]any{"workspace": filepath.Join(dstRoot, "customers/alice")}}},
		"bindings": []any{map[string]any{"agentId": agentID, "match": map[string]any{"channel": "mattermost", "accountId": "alice-coach"}}},
		"channels": map[string]any{"mattermost": map[string]any{"accounts": accounts}},
	}}
	dstCfgPath := filepath.Join(dstRoot, "openclaw.json")
	cfgBytes, err := json.Marshal(rpc.config)
	check(err)
	check(os.WriteFile(dstCfgPath, cfgBytes, 0600))

	l := NewLifecycleService("dst", "shared", dstRoot, false, dstCfgPath, NewProvisionerBroker("dst", "dst", env, srv.Client()), rpc, NewRuntimeTracker(), env, func(line string) { t.Log(line) })
	m := &MigrationHTTPState{
		GatewayID:        "dst",
		OpenClawDir:      dstRoot,
		LookupEnv:        env,
		Lifecycle:        l,
		Runtime:          l.Runtime,
		ReadImportPermit: func(context.Context, string) (string, error) { return "permitted", nil },
	}
	scope := transferScope{migration: "mig-pin", slug: "alice", mode: "final"}
	claim, err := m.transferClaim(ctx, scope, false)
	check(err)

	landing, err := os.MkdirTemp(dstRoot, ".migration-landing-")
	check(err)
	write(landing, "customers/alice/IDENTITY.md", []byte("alice-identity"))
	write(landing, "agents/"+agentID+"/agent/openclaw-agent.sqlite", []byte("anchor"))

	tx, err := m.newPublication(ctx, scope, claim, landing, current)
	check(err)
	check(tx.install(ctx))
	tx.Manifest = activation.Digest()
	check(tx.mark("applied"))

	d := &sharedDelivery{m: m, scope: scope, claim: claim, a: activation, tx: tx}
	// Step 1: d.finish() completes on the Shared target before commitSharedCutover runs.
	activationPath := filepath.Join(dstRoot, ".octogee-migration-activation", "alice", "activation.json")
	activationReceipt, err := os.ReadFile(activationPath)
	check(err)
	check(d.finish(ctx, false))

	if !HasMountedMarker(l.CustomersDir, "alice") {
		t.Fatal("expected .mounted marker after d.finish()")
	}
	if _, err := os.Lstat(tx.dir); !os.IsNotExist(err) {
		t.Fatalf("expected publishing dir removed by d.finish(), got %v", err)
	}

	// Step 2: ReconcileOnce runs during the VerifyTarget -> commitSharedCutover window
	// (alice is NOT yet in assignedUsers). The migrating-in pin must protect her from eviction.
	check(l.ReconcileOnce(ctx))
	if _, err := os.Stat(filepath.Join(l.CustomersDir, "alice")); err != nil {
		t.Fatalf("ReconcileOnce evicted alice between d.finish() and commitSharedCutover: %v (detached=%v)", err, rpc.detached)
	}
	if _, err := os.Stat(filepath.Join(dstRoot, "agents", agentID)); err != nil {
		t.Fatalf("ReconcileOnce removed alice agent dir between d.finish() and commitSharedCutover: %v", err)
	}
	if len(rpc.detached) != 0 {
		t.Fatalf("ReconcileOnce detached alice agents between d.finish() and commitSharedCutover: detached=%v", rpc.detached)
	}
	if !IsMigratingInPinned(l.CustomersDir, "alice", MigratingInPinTTLMs, time.Now().UnixMilli()) {
		t.Fatal("expected migrating-in pin to remain present until post-cutover verification")
	}

	slot, err := publicationFile(dstRoot, "alice", "publishing")
	check(err)
	pub, key := testEd25519Pair(t)
	restarted := &MigrationHTTPState{
		GatewayID: "dst", PublicKey: pub, OpenClawDir: dstRoot, LookupEnv: env, RPC: rpc, Runtime: NewRuntimeTracker(), Lifecycle: l,
		ReadImportPermit: m.ReadImportPermit, finalCandidate: &finalTransferCandidate{},
	}
	retry := func(migration string, attempt, status int) map[string]any {
		t.Helper()
		return signedTransferCall(t, key)(restarted, "prepare-rsync-import", map[string]any{
			"migrationId": migration, "slug": "alice", "mode": "final", "rpcPhase": "prepare-rsync-import",
			"transferUser": "migration", "transferKey": "fixture", "sourcePodIp": "127.0.0.1",
			"transferAttemptId": fmt.Sprintf("attempt-%d", attempt), "transferAttempt": attempt,
		}, status)
	}
	handler := NewHTTPHandler(ServerOptions{GatewayID: "dst", PublicKey: pub, OpenClawDir: dstRoot, LookupEnv: env, Lifecycle: l})
	reported := func() any {
		t.Helper()
		raw := `{"requestId":"id","gatewayId":"dst"}`
		req := httptest.NewRequest(http.MethodPost, "/fleet-state/dst", strings.NewReader(raw))
		req.Header.Set(SignatureHeader, SignFleetHTTPRequest(key, FleetHTTPRequest{Method: req.Method, Path: req.URL.Path, JobID: "id", RawBody: raw}, time.Now().UnixMilli()))
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		var state map[string]any
		check(json.Unmarshal(out.Body.Bytes(), &state))
		return state["finishedImports"].(map[string]any)["alice"]
	}
	if got := reported(); got != "mig-pin" {
		t.Fatalf("mounted import does not name its move: %v", got)
	}
	ClearMountedMarker(l.CustomersDir, "alice")
	if got := reported(); got != nil {
		t.Fatalf("reported an import that is not mounted: %v", got)
	}
	check(WriteMountedMarker(l.CustomersDir, "alice"))
	unfinished := func() {
		t.Helper()
		retry("mig-pin", 1, http.StatusConflict)
		if got := reported(); got != nil {
			t.Fatalf("reported an import whose publication is not complete: %v", got)
		}
	}
	check(os.WriteFile(activationPath, activationReceipt, 0600))
	unfinished()
	check(os.Mkdir(slot, 0700))
	unfinished()
	check(os.Remove(activationPath))
	unfinished()
	check(os.Remove(slot))
	if got := reported(); got != "mig-pin" {
		t.Fatalf("completed import does not name its move: %v", got)
	}
	if got := retry("mig-pin", 2, http.StatusOK); got["finished"] != true || got["imported"] != true || got["port"] != nil {
		t.Fatalf("retry of a finished import was not recognised: %v", got)
	}
	retry("mig-pin", 1, http.StatusConflict)
	retry("mig-other", 1, http.StatusConflict)
	started.Store(101)
	retry("mig-pin", 3, http.StatusConflict)
	started.Store(100)
	pin := filepath.Join(l.CustomersDir, "alice", MigratingInPinFile)
	expiresIn := func(left time.Duration) {
		t.Helper()
		at := time.Now().Add(left - time.Duration(MigratingInPinTTLMs)*time.Millisecond)
		check(os.Chtimes(pin, at, at))
	}
	expiresIn(time.Minute)
	retry("mig-pin", 3, http.StatusConflict)
	expiresIn(10 * time.Minute)
	check(os.Chmod(filepath.Dir(pin), 0500))
	retry("mig-pin", 3, http.StatusConflict)
	check(os.Chmod(filepath.Dir(pin), 0700))
	if got := retry("mig-pin", 4, http.StatusOK); got["finished"] != true {
		t.Fatalf("retry of a finished import was not recognised: %v", got)
	}
	if !IsMigratingInPinned(l.CustomersDir, "alice", MigratingInPinTTLMs, time.Now().Add(50*time.Minute).UnixMilli()) {
		t.Fatal("a recognised import kept its old pin")
	}
	if len(rpc.patches) != 0 || len(rpc.detached) != 0 || !HasMountedMarker(l.CustomersDir, "alice") {
		t.Fatal("retry of a finished import changed the mounted user")
	}

	// Step 3: After commitSharedCutover adds alice to assignedUsers, ReconcileOnce
	// verifies the mounted accounts and clears the migrating-in pin.
	assigned.Store(true)
	check(l.ReconcileOnce(ctx))
	check(l.ReconcileOnce(ctx))
	if _, err := os.Lstat(filepath.Join(l.CustomersDir, "alice", MigratingInPinFile)); !os.IsNotExist(err) {
		t.Fatalf("expected post-cutover ReconcileOnce to clear migrating-in pin, got %v", err)
	}
	if _, pending := accountVerifyPendingFingerprint(l.appliedFP["alice"]); pending {
		t.Fatalf("expected pending account-verify suffix cleared after cutover, got %q", l.appliedFP["alice"])
	}
	retry("mig-pin", 5, http.StatusConflict)
	receipt, err := publicationFile(dstRoot, "alice", finishedImportFile)
	check(err)
	if _, err := os.Lstat(receipt); !os.IsNotExist(err) || reported() != nil {
		t.Fatalf("finished import record outlived the move: %v", err)
	}
}

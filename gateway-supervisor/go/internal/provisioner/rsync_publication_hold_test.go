package provisioner

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

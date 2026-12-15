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

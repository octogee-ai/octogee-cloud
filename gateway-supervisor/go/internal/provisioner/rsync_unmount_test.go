package provisioner

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
)

type evictRPC struct {
	*deliveryRPC
	detachErr error
}

func (r *evictRPC) AgentsDetach(ctx context.Context, id string) error {
	if r.detachErr != nil {
		return r.detachErr
	}
	return r.deliveryRPC.AgentsDetach(ctx, id)
}

func (r *evictRPC) AgentsDetachMany(ctx context.Context, ids []string) error {
	if r.detachErr != nil {
		return r.detachErr
	}
	return r.deliveryRPC.AgentsDetachMany(ctx, ids)
}

func TestRsyncEvictionRequiresDetachAndCurrentOwnership(t *testing.T) {
	var assigned atomic.Bool
	assigned.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/fleet/uid-for-slug":
			if assigned.Load() {
				_, _ = w.Write([]byte(`{"uid":"u1"}`))
			} else {
				w.WriteHeader(http.StatusNotFound)
			}
		default:
			t.Error("unexpected call", r.URL.Path)
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer srv.Close()
	root := t.TempDir()
	file := filepath.Join(root, "fixture")
	if err := os.WriteFile(file, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	env := func(key string) string {
		return map[string]string{"OCTOGEE_API_URL": srv.URL, "FLEET_BROKER_URL": srv.URL, "OCTOGEE_API_SA_TOKEN_PATH": file, "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": file}[key]
	}
	broker := NewProvisionerBroker("shared-a", "rev", env, srv.Client())
	rpc := &evictRPC{deliveryRPC: &deliveryRPC{root: root, cfg: map[string]any{"agents": map[string]any{"entries": map[string]any{"octogee-alice-coach": map[string]any{}}}}}}
	l := NewLifecycleService("shared-a", "shared", root, false, "", broker, rpc, NewRuntimeTracker(), env, func(string) {})
	if err := WriteMountedMarker(l.CustomersDir, "alice"); err != nil {
		t.Fatal(err)
	}
	l.Runtime.MarkMounted("alice")
	ok := func() error { return nil }
	blocked := errors.New("blocked")
	if err := l.evictSlug(t.Context(), "alice", ok); !errors.Is(err, staleSource) || rpc.detached != 0 {
		t.Fatal("attempted to remove a reassigned slug", err)
	}
	assigned.Store(false)
	rpc.detachErr = blocked
	if err := l.evictSlug(t.Context(), "alice", ok); !errors.Is(err, blocked) {
		t.Fatal("ignored detach failure", err)
	}
	rpc.detachErr = nil
	n := 0
	err := l.evictSlug(t.Context(), "alice", func() error {
		n++
		if n == 2 {
			return blocked
		}
		return nil
	})
	if !errors.Is(err, blocked) || !HasMountedMarker(l.CustomersDir, "alice") || len(l.Runtime.MountedUsers()) != 1 {
		t.Fatal("removed user after changed custody", err)
	}
	if err := l.evictSlug(t.Context(), "alice", ok); err != nil {
		t.Fatal(err)
	}
	if HasMountedMarker(l.CustomersDir, "alice") || len(l.Runtime.MountedUsers()) != 0 || rpc.detached != 1 {
		t.Fatal("failed to retire Shared mount")
	}
}

func TestUnmountOfPodHoldingNothingForMigrationIsNoOp(t *testing.T) {
	receipt := func(name string, value any) func(*testing.T, string) {
		return func(t *testing.T, root string) {
			file, err := publicationFile(root, "alice", name)
			if err != nil {
				t.Fatal(err)
			}
			if err := writeReceipt(file, value); err != nil {
				t.Fatal(err)
			}
		}
	}
	epoch := int64(1)
	validExport := func(pod string) sourceExportReceipt {
		return sourceExportReceipt{
			Version:  16,
			Roster:   [32]byte{1},
			Manifest: [32]byte{2},
			Custody: sourcetransferstage.IdentityCustody{
				MigrationID: "mig-1",
				UID:         "u1",
				GatewayID:   "shared-b",
				PodUID:      pod,
				Epoch:       &epoch,
			},
		}
	}
	for _, tc := range []struct {
		name               string
		state              func(*testing.T, string)
		status             int
		expectExportAbsent bool
		expectExportKept   bool
	}{
		{name: "fresh pod", state: func(*testing.T, string) {}, status: 200},
		{name: "mounted user", state: func(t *testing.T, root string) {
			if err := WriteMountedMarker(filepath.Join(root, "customers"), "alice"); err != nil {
				t.Fatal(err)
			}
		}, status: 409},
		{name: "home without marker", state: func(t *testing.T, root string) {
			if err := os.MkdirAll(filepath.Join(root, "customers", "alice"), 0700); err != nil {
				t.Fatal(err)
			}
		}, status: 409},
		{name: "import staged by another pod", state: receipt("incoming.json", incomingReceipt{Migration: "mig-1", Gateway: "shared-b", Pod: "old-pod", Slug: "alice"}), status: 409},
		{name: "another migration cancelled", state: receipt("cancelled.json", incomingReceipt{Migration: "mig-0", Gateway: "shared-b", Pod: "new-pod", Slug: "alice"}), status: 409},
		{name: "pre-copy staged", state: receipt("pre.json", map[string]any{}), status: 409},
		{name: "publication in progress", state: receipt("publishing", map[string]any{}), status: 409},
		{name: "live verified export for current pod", state: receipt(verifiedExportFile, validExport("new-pod")), status: 409, expectExportKept: true},
		{name: "verified export from previous pod", state: receipt(verifiedExportFile, validExport("old-pod")), status: 200, expectExportAbsent: true},
		{name: "invalid verified export receipt", state: receipt(verifiedExportFile, map[string]any{}), status: 200, expectExportAbsent: true},
		{name: "another migration retired", state: receipt("retired.json", map[string]any{}), status: 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Error("unexpected broker call", r.URL.Path)
				w.WriteHeader(http.StatusForbidden)
			}))
			defer srv.Close()
			root := t.TempDir()
			file := filepath.Join(root, "fixture")
			if err := os.WriteFile(file, []byte("fixture"), 0600); err != nil {
				t.Fatal(err)
			}
			env := func(key string) string {
				return map[string]string{"OPENCLAW_STATE_DIR": root, "POD_UID": "new-pod", "OCTOGEE_API_URL": srv.URL, "FLEET_BROKER_URL": srv.URL, "OCTOGEE_API_SA_TOKEN_PATH": file, "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": file}[key]
			}
			tc.state(t, root)
			rpc := &eraseRPC{live: map[string]any{}, root: root}
			runtime := NewRuntimeTracker()
			l := NewLifecycleService("shared-b", "shared", root, false, "", NewProvisionerBroker("shared-b", "rev", env, srv.Client()), rpc, runtime, env, nil)
			pub, key := testEd25519Pair(t)
			m := &MigrationHTTPState{PublicKey: pub, GatewayID: "shared-b", OpenClawDir: root, Lifecycle: l, Runtime: runtime, RPC: rpc, LookupEnv: env, finalCandidate: &finalTransferCandidate{}}
			got := signedTransferCall(t, key)(m, "unmount", map[string]any{"migrationId": "mig-1", "slug": "alice"}, tc.status)
			if tc.status == 200 && (got["unmounted"] != false || got["migrationId"] != "mig-1" || got["slug"] != "alice") {
				t.Fatal(got)
			}
			exportPath, err := publicationFile(root, "alice", verifiedExportFile)
			if err != nil {
				t.Fatal(err)
			}
			if tc.expectExportAbsent {
				if _, err := os.Lstat(exportPath); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("stale verified export remained after unmount: %v", err)
				}
			}
			if tc.expectExportKept {
				if _, err := os.Lstat(exportPath); err != nil {
					t.Fatalf("live verified export was removed: %v", err)
				}
			}
		})
	}
}

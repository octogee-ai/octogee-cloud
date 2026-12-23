package provisioner

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

type overlapRPC struct {
	*removalRPC
	onDetach func(string)
}

func (r *overlapRPC) AgentsDetach(ctx context.Context, id string) error {
	if r.onDetach != nil {
		r.onDetach(id)
	}
	return r.removalRPC.AgentsDetach(ctx, id)
}

func (r *overlapRPC) saw(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Contains(r.detached, id)
}

func TestDepartedUserCleanupAndAnotherMovesDetachNeverOverlap(t *testing.T) {
	check := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	setup := func(t *testing.T) (*MigrationHTTPState, *overlapRPC, func() <-chan error) {
		plan, root, sources := anchorTransferFixture(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/internal/fleet/assigned-users":
				fmt.Fprint(w, `{"users":[]}`)
			case "/internal/fleet/assignment-roster":
				fmt.Fprint(w, `{"assignments":[]}`)
			case "/internal/fleet/uid-for-slug":
				w.WriteHeader(http.StatusNotFound)
			default:
				t.Error("unexpected call", r.URL.Path)
				w.WriteHeader(http.StatusForbidden)
			}
		}))
		t.Cleanup(srv.Close)
		token := filepath.Join(t.TempDir(), "token")
		check(t, os.WriteFile(token, []byte("fixture"), 0600))
		env := func(key string) string {
			return map[string]string{"POD_UID": "pod", "OCTOGEE_API_URL": srv.URL, "FLEET_BROKER_URL": srv.URL, "OCTOGEE_API_SA_TOKEN_PATH": token, "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": token}[key]
		}
		check(t, os.MkdirAll(filepath.Join(root, "customers", "bob"), 0700))
		check(t, WriteMountedMarker(filepath.Join(root, "customers"), "bob"))
		rpc := &overlapRPC{removalRPC: &removalRPC{hash: "h1", config: map[string]any{
			"agents":   map[string]any{"entries": map[string]any{"octogee-alice-coach": map[string]any{}, "octogee-bob-coach": map[string]any{}}},
			"channels": map[string]any{"mattermost": map[string]any{"accounts": map[string]any{"alice-coach": map[string]any{}, "bob-coach": map[string]any{}}}},
		}}}
		l := NewLifecycleService("src", "shared", root, false, "", NewProvisionerBroker("src", "src", env, srv.Client()), rpc, NewRuntimeTracker(), env, func(string) {})
		m := &MigrationHTTPState{GatewayID: "src", OpenClawDir: root, LookupEnv: env, Lifecycle: l, Runtime: l.Runtime, RPC: rpc}
		export := func() <-chan error {
			done := make(chan error, 1)
			stage := t.TempDir()
			go func() {
				done <- m.stageSourceFiles(t.Context(), transferClaim{}, stage, sources, plan, nil)
			}()
			return done
		}
		return m, rpc, export
	}

	finished := func(t *testing.T, exported <-chan error) {
		t.Helper()
		select {
		case err := <-exported:
			t.Log("export ended:", err)
		case <-time.After(30 * time.Second):
			t.Fatal("export did not end")
		}
	}

	t.Run("detach waits for a clean-up", func(t *testing.T) {
		m, rpc, export := setup(t)
		var exported <-chan error
		rpc.onPatch = func(*removalRPC) {
			exported = export()
			time.Sleep(300 * time.Millisecond)
			if rpc.saw("octogee-alice-coach") {
				t.Error("detached another user during a clean-up's config write")
			}
		}
		check(t, m.Lifecycle.ReconcileOnce(t.Context()))
		if exported == nil {
			t.Fatal("clean-up wrote no config")
		}
		finished(t, exported)
		if !rpc.saw("octogee-alice-coach") {
			t.Fatal("detach did not continue after the clean-up")
		}
	})

	t.Run("clean-up waits for a detach", func(t *testing.T) {
		m, rpc, export := setup(t)
		detaching, release := make(chan struct{}), make(chan struct{})
		rpc.onDetach = func(id string) {
			if id == "octogee-alice-coach" {
				close(detaching)
				<-release
			}
		}
		exported := export()
		select {
		case <-detaching:
		case err := <-exported:
			t.Fatal("export ended before its detach", err)
		case <-time.After(30 * time.Second):
			t.Fatal("export did not detach")
		}
		check(t, m.Lifecycle.ReconcileOnce(t.Context()))
		if rpc.saw("octogee-bob-coach") || len(rpc.patches) != 0 {
			t.Error("cleaned up a user during another user's detach")
		}
		close(release)
		finished(t, exported)
		check(t, m.Lifecycle.ReconcileOnce(t.Context()))
		if !rpc.saw("octogee-bob-coach") || len(rpc.patches) != 1 {
			t.Fatal("clean-up did not run after the detach")
		}
		if _, err := os.Lstat(filepath.Join(m.Lifecycle.CustomersDir, "bob")); !os.IsNotExist(err) {
			t.Fatal("departed user remained", err)
		}
	})
}

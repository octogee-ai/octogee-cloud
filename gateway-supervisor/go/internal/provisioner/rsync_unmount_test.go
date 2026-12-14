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

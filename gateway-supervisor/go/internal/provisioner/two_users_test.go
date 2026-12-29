package provisioner

import (
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

// builderUsersRemote is the address of the workspace's Git server. It stays the
// same between the steps, because a checkout is only current for its own remote.
const builderUsersRemote = "127.0.0.1:38127"

// TestGatewayOnAHomeSharedWithTheEdge is one step of the two-user test in
// vm-gateway-agent. That test runs it inside the gateway's container, as the
// person's user, on the home that the edge's container mounts as another user.
func TestGatewayOnAHomeSharedWithTheEdge(t *testing.T) {
	step := os.Getenv("OCTOGEE_BUILDER_USERS")
	if step == "" {
		t.Skip("set by the two-user test in vm-gateway-agent")
	}
	dir := os.Getenv("OPENCLAW_DIR")
	l := checkoutServiceAt("http://"+builderUsersRemote, dir)
	workspace := filepath.Join(l.CustomersDir, "alice")
	identity := map[string]any{"openclawVersion": "2026.12.1", "openclawForkSha": strings.Repeat("a", 40)}

	switch step {
	case "first-start":
		// The gateway's start makes its folder private before anything else.
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := sysconfig.UpdateStatus(dir, identity, nil); err != nil {
			t.Fatal(err)
		}
		srv, _, _, id := checkoutFixture(t)
		listener, err := net.Listen("tcp", builderUsersRemote)
		if err != nil {
			t.Fatal(err)
		}
		remote := httptest.NewUnstartedServer(srv.Config.Handler)
		remote.Listener = listener
		remote.Start()
		defer remote.Close()
		snap := &BrokerUserSnapshot{Slug: "alice", ProjectCheckoutScope: "workspace-and-projects", Projects: []BrokerProjectRestore{{ProjectSlug: "app", GiteaRepoName: "github_checkpoint_" + id}}}
		for range 2 {
			if _, err := l.ensureWorkspaceCheckouts(t.Context(), snap); err != nil {
				t.Fatal(err)
			}
		}
		// The fixture workspace has no ignore rules, and an import needs a
		// workspace without untracked files.
		if err := os.WriteFile(filepath.Join(l.metadataPath("alice", ""), "info", "exclude"), []byte("/projects/\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	case "after-edge":
		seen, err := ObserveDashboardControl(dir, os.Getenv("GATEWAY_ID"), time.Now().UnixMilli())
		if err != nil || seen.DashboardControlState != "ready" {
			t.Fatalf("the edge's sign of life reads as %+v: %v", seen, err)
		}
		// The edge left its lease behind, as after a crash. Taking it over
		// renames and removes a folder that the edge's user made.
		later := time.Now().Add(time.Hour).UnixMilli()
		lease, err := sysconfiglease.AcquireSyncLease(sysconfiglease.SyncLeaseOptions{OpenClawDir: dir, Now: func() int64 { return later }})
		if err != nil || lease == nil {
			t.Fatalf("could not take over the edge's lease: %v", err)
		}
		if err := lease.Release(); err != nil {
			t.Fatal(err)
		}
		if _, err := sysconfig.UpdateStatus(dir, identity, nil); err != nil {
			t.Fatal(err)
		}
		edits, err := filepath.Glob(filepath.Join(workspace, "edge-*.md"))
		if err != nil || len(edits) == 0 {
			t.Fatalf("no file of the edge in the workspace: %v", err)
		}
		for _, edit := range edits {
			if err := os.WriteFile(edit, []byte("the gateway was here\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(edit); err != nil {
				t.Fatal(err)
			}
		}
		_, git, _, _ := checkoutFixture(t)
		if log := git(workspace, "log", "--format=%s", "-3"); !strings.Contains(log, "Import agent workspace") {
			t.Fatalf("the edge's import is not in the workspace's history: %s", log)
		}
		if status := git(workspace, "status", "--porcelain", "--untracked-files=all"); status != "" {
			t.Fatalf("the workspace is not clean after the edge's work: %s", status)
		}
	default:
		t.Fatalf("unknown step %q", step)
	}

	if !l.hasCanonicalWorkspace(t.Context(), "alice") {
		t.Fatal("the gateway does not accept the workspace checkout as its own")
	}
}

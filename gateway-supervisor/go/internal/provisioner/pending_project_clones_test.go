package provisioner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/giteabroker"
)

func pendingCloneLifecycle(t *testing.T, projectsMount string) (*LifecycleService, string, string, *[]string) {
	t.Helper()
	srv, _, _, id := checkoutFixture(t)
	lookup := func(k string) string {
		switch k {
		case "GITEA_URL":
			return srv.URL
		case "OCTOGEE_PROJECTS_MOUNT":
			return projectsMount
		}
		return ""
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var logs []string
	l := &LifecycleService{
		OpenClawDir:  dir,
		CustomersDir: filepath.Join(dir, "customers"),
		LookupEnv:    lookup,
		Gitea:        giteabroker.NewClient(giteabroker.ClientOptions{LookupEnv: lookup}),
		Log:          func(m string) { logs = append(logs, m) },
	}
	l.Gitea.SeedHTTPToken("alice", &giteabroker.HTTPToken{AuthorizationHeader: "Basic fixture", RemoteBaseURL: srv.URL, ExpiresAt: float64(time.Now().Add(time.Hour).UnixMilli())})
	return l, filepath.Join(l.CustomersDir, "alice"), "github_checkpoint_" + id, &logs
}

func TestEnsureWorkspaceRepoClonesProjectsOnlyForWorkspaceAndProjectsScope(t *testing.T) {
	l, workspace, repo, _ := pendingCloneLifecycle(t, "")
	snap := &BrokerUserSnapshot{Slug: "alice", Projects: []BrokerProjectRestore{{ProjectSlug: "app", GiteaRepoName: repo}}}

	if _, err := l.ensureWorkspaceCheckouts(context.Background(), snap); err != nil {
		t.Fatal(err)
	}
	if !l.hasCanonicalWorkspace(context.Background(), "alice") {
		t.Fatal("the workspace checkout must still be ensured")
	}
	if _, err := os.Stat(filepath.Join(workspace, "projects", "app")); !os.IsNotExist(err) {
		t.Fatal("a snapshot without the workspace-and-projects scope must not clone projects")
	}
}

func TestConfiguredUserAttachMarksAProjectWithoutCloneSourcePending(t *testing.T) {
	snapshot := func(repo string) *BrokerUserSnapshot {
		return &BrokerUserSnapshot{Slug: "alice", ProjectCheckoutScope: "workspace-and-projects", Projects: []BrokerProjectRestore{
			{ProjectSlug: "app", GiteaRepoName: repo},
			{ProjectSlug: "draft"},
		}}
	}

	t.Run("without a projects mount the attach continues and names the pending project", func(t *testing.T) {
		l, workspace, repo, logs := pendingCloneLifecycle(t, "")
		if err := l.attachConfiguredUserCheckouts(context.Background(), snapshot(repo)); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(workspace, "projects", "app", ".git")); err != nil {
			t.Fatal("projects with a clone source are still cloned")
		}
		log := strings.Join(*logs, "\n")
		if !strings.Contains(log, "[restore:alice/draft] ✖ project checkout skipped") || !strings.Contains(log, "still pending for alice; the reconcile loop converges them: draft") {
			t.Fatalf("pending project not reported: %q", *logs)
		}
	})

	t.Run("with a projects mount the attach fails", func(t *testing.T) {
		l, _, repo, _ := pendingCloneLifecycle(t, "/work/materialized")
		err := l.attachConfiguredUserCheckouts(context.Background(), snapshot(repo))
		if err == nil || err.Error() != "User project restoration is incomplete: draft" {
			t.Fatalf("expected incomplete restoration, got %v", err)
		}
	})
}

func TestProjectCloneFailureIsPendingAndTheAttachCarriesOn(t *testing.T) {
	snap := func(repo string) *BrokerUserSnapshot {
		return &BrokerUserSnapshot{Slug: "alice", ProjectCheckoutScope: "workspace-and-projects", Projects: []BrokerProjectRestore{
			{ProjectSlug: "app", GiteaRepoName: repo},
			{ProjectSlug: "broken", GiteaRepoName: "missing"},
		}}
	}

	t.Run("the clone failure is logged and the other project is cloned", func(t *testing.T) {
		l, workspace, repo, logs := pendingCloneLifecycle(t, "")
		if err := l.attachConfiguredUserCheckouts(context.Background(), snap(repo)); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(workspace, "projects", "app", ".git")); err != nil {
			t.Fatal("the project with a working clone was not cloned")
		}
		log := strings.Join(*logs, "\n")
		if !strings.Contains(log, "[restore:alice/broken] ⚠ project clone failed (non-fatal): ") || !strings.Contains(log, "converges them: broken") {
			t.Fatalf("clone failure not reported pending: %q", *logs)
		}
	})

	t.Run("with a projects mount the attach fails", func(t *testing.T) {
		l, _, repo, _ := pendingCloneLifecycle(t, "/work/materialized")
		err := l.attachConfiguredUserCheckouts(context.Background(), snap(repo))
		if err == nil || err.Error() != "User project restoration is incomplete: broken" {
			t.Fatalf("expected incomplete restoration, got %v", err)
		}
	})

	t.Run("a cancelled attach is not reported pending", func(t *testing.T) {
		l, _, repo, _ := pendingCloneLifecycle(t, "")
		if _, err := l.ensureWorkspaceCheckouts(context.Background(), &BrokerUserSnapshot{Slug: "alice"}); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		pending, err := l.ensureWorkspaceCheckouts(ctx, snap(repo))
		if err == nil || pending != nil {
			t.Fatalf("expected cancellation, got pending=%v err=%v", pending, err)
		}
	})
}

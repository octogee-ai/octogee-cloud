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

func TestRestoreRefusesUnsafeRepositoryConfig(t *testing.T) {
	srv, git, fixture, _ := checkoutFixture(t)
	lookup := func(k string) string {
		if k == "GITEA_URL" {
			return srv.URL
		}
		return ""
	}
	ctx := context.Background()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	l := &LifecycleService{OpenClawDir: dir, CustomersDir: filepath.Join(dir, "customers"), LookupEnv: lookup, Gitea: giteabroker.NewClient(giteabroker.ClientOptions{LookupEnv: lookup}), GatewayID: "gw-fixture", Runtime: NewRuntimeTracker()}
	l.Gitea.SeedHTTPToken("alice", &giteabroker.HTTPToken{AuthorizationHeader: "Basic fixture", RemoteBaseURL: srv.URL, ExpiresAt: float64(time.Now().Add(time.Hour).UnixMilli())})
	fenced := true
	snap := &BrokerUserSnapshot{Slug: "alice", UID: "uid", GatewayID: l.GatewayID, RepoURL: srv.URL, RuntimeMutationFenced: &fenced, ProjectCheckoutScope: "workspace-only"}
	snap.RestoreAuthority = &RestoreAuthority{UID: snap.UID, GatewayID: l.GatewayID, Slug: "alice", MigrationID: "migration", FreshRuntimeStores: true, Phase: "dispatched"}
	if _, err := l.ensureWorkspaceCheckouts(ctx, snap); err != nil {
		t.Fatal(err)
	}
	commits := map[string]string{"workspace": git(fixture, "rev-parse", "HEAD")}
	check := func() error { return nil }
	if err := l.restoreCommittedWorkspace(ctx, snap, commits, check); err != nil {
		t.Fatal(err)
	}
	l.Runtime.MarkMounted("alice")
	workspace := filepath.Join(l.CustomersDir, "alice")
	marker := filepath.Join(dir, "filter-ran")
	git(workspace, "config", "--file", filepath.Join(l.metadataPath("alice", ""), "config"), "filter.probe.clean", "touch "+marker+"; cat")
	for name, data := range map[string]string{".gitattributes": "* filter=probe\n", "content": "tset"} {
		if err := os.WriteFile(filepath.Join(workspace, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	err = l.restoreCommittedWorkspace(ctx, snap, commits, check)
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("repository filter command ran; restore returned %v", err)
	}
	if err == nil || !strings.Contains(err.Error(), "filter.probe.clean") {
		t.Fatalf("expected refusal, got %v", err)
	}
}

func TestRestoreRemovesANestedRepositoryFromTheIndex(t *testing.T) {
	for _, shape := range []string{"repository", "project checkout"} {
		for name, recorded := range map[string]bool{"staged": false, "recorded at the restored commit": true} {
			t.Run(shape+" "+name, func(t *testing.T) { restoreWithNestedRepository(t, recorded, shape == "project checkout") })
		}
	}
}

func restoreWithNestedRepository(t *testing.T, recorded, projectShaped bool) {
	rel := "nested"
	if projectShaped {
		rel = "projects/demo"
	}
	srv, git, fixture, _ := checkoutFixture(t)
	if recorded {
		git(fixture, "update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("1", 40)+","+rel)
		git(fixture, "-c", "user.email=fixture@example.com", "-c", "user.name=Fixture", "commit", "-qm", "nested")
		bare := filepath.Join(filepath.Dir(fixture), "alice", "workspace.git")
		git(fixture, "push", "-q", bare, "main")
		git(bare, "update-server-info")
	}
	lookup := func(k string) string {
		if k == "GITEA_URL" {
			return srv.URL
		}
		return ""
	}
	ctx := context.Background()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	l := &LifecycleService{OpenClawDir: dir, CustomersDir: filepath.Join(dir, "customers"), LookupEnv: lookup, Gitea: giteabroker.NewClient(giteabroker.ClientOptions{LookupEnv: lookup}), GatewayID: "gw-fixture", Runtime: NewRuntimeTracker()}
	l.Gitea.SeedHTTPToken("alice", &giteabroker.HTTPToken{AuthorizationHeader: "Basic fixture", RemoteBaseURL: srv.URL, ExpiresAt: float64(time.Now().Add(time.Hour).UnixMilli())})
	fenced := true
	snap := &BrokerUserSnapshot{Slug: "alice", UID: "uid", GatewayID: l.GatewayID, RepoURL: srv.URL, RuntimeMutationFenced: &fenced, ProjectCheckoutScope: "workspace-only"}
	snap.RestoreAuthority = &RestoreAuthority{UID: snap.UID, GatewayID: l.GatewayID, Slug: "alice", MigrationID: "migration", FreshRuntimeStores: true, Phase: "dispatched"}
	if _, err := l.ensureWorkspaceCheckouts(ctx, snap); err != nil {
		t.Fatal(err)
	}
	l.Runtime.MarkMounted("alice")
	workspace := filepath.Join(l.CustomersDir, "alice")
	nested := filepath.Join(workspace, rel)
	if projectShaped {
		metadata := filepath.Join(dir, "git-metadata", "alice", "projects", "demo.git")
		if err := os.MkdirAll(filepath.Dir(metadata), 0700); err != nil {
			t.Fatal(err)
		}
		git(workspace, "init", "-q", "-b", "main", "--separate-git-dir", metadata, nested)
		if pointer, err := os.ReadFile(filepath.Join(nested, ".git")); err != nil || !strings.Contains(string(pointer), metadata) {
			t.Fatalf("project checkout pointer %q %v", pointer, err)
		}
	} else {
		git(workspace, "init", "-q", "-b", "main", nested)
	}
	for name, data := range map[string]string{".gitattributes": "* filter=probe\n", "a.txt": "aaaa\n"} {
		if err := os.WriteFile(filepath.Join(nested, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git(nested, "add", ".")
	git(nested, "-c", "user.email=n@example.invalid", "-c", "user.name=n", "commit", "-qm", "nested")
	if !recorded {
		git(workspace, "add", rel)
	}
	marker := filepath.Join(dir, "filter-ran")
	git(nested, "config", "filter.probe.clean", "touch "+marker+"; cat")
	if err := os.WriteFile(filepath.Join(nested, "a.txt"), []byte("bbbb\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var logged []string
	l.Log = func(line string) { logged = append(logged, line) }
	err = l.restoreCommittedWorkspace(ctx, snap, map[string]string{"workspace": git(fixture, "rev-parse", "HEAD")}, func() error { return nil })
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("nested repository filter ran; restore returned %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	if entry := git(workspace, "ls-files", "-s", "--", rel); entry != "" {
		t.Fatalf("gitlink still in the index: %s", entry)
	}
	if len(logged) != 1 || !strings.Contains(logged[0], "removed nested repository "+rel+" from the index") || strings.Contains(logged[0], "bbbb") {
		t.Fatalf("repair log %q", logged)
	}
}

func TestRestoreRunsGitAgainstTheVerifiedMetadata(t *testing.T) {
	srv, git, _, _ := checkoutFixture(t)
	lookup := func(k string) string {
		if k == "GITEA_URL" {
			return srv.URL
		}
		return ""
	}
	ctx := context.Background()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	l := &LifecycleService{OpenClawDir: dir, CustomersDir: filepath.Join(dir, "customers"), LookupEnv: lookup, Gitea: giteabroker.NewClient(giteabroker.ClientOptions{LookupEnv: lookup}), GatewayID: "gw-fixture", Runtime: NewRuntimeTracker()}
	l.Gitea.SeedHTTPToken("alice", &giteabroker.HTTPToken{AuthorizationHeader: "Basic fixture", RemoteBaseURL: srv.URL, ExpiresAt: float64(time.Now().Add(time.Hour).UnixMilli())})
	fenced := true
	snap := &BrokerUserSnapshot{Slug: "alice", UID: "uid", GatewayID: l.GatewayID, RepoURL: srv.URL, RuntimeMutationFenced: &fenced, ProjectCheckoutScope: "workspace-only"}
	snap.RestoreAuthority = &RestoreAuthority{UID: snap.UID, GatewayID: l.GatewayID, Slug: "alice", MigrationID: "migration", FreshRuntimeStores: true, Phase: "dispatched"}
	if _, err := l.ensureWorkspaceCheckouts(ctx, snap); err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(l.CustomersDir, "alice")
	metadata := l.metadataPath("alice", "")
	next := git(workspace, "-c", "user.email=n@example.invalid", "-c", "user.name=n", "commit-tree", "-p", "HEAD", "-m", "next", "HEAD^{tree}")
	git(workspace, "update-ref", "refs/remotes/origin/main", next)
	elsewhere := filepath.Join(dir, "elsewhere")
	git(dir, "init", "-q", "-b", "main", elsewhere)
	git(elsewhere, "-c", "user.email=e@example.invalid", "-c", "user.name=e", "commit", "-q", "--allow-empty", "-m", "elsewhere")
	pointer := filepath.Join(workspace, ".git")
	calls := 0
	redirect := func() error {
		calls++
		if calls == 4 {
			if err := os.Remove(pointer); err != nil {
				return err
			}
			return os.WriteFile(pointer, []byte("gitdir: "+filepath.Join(elsewhere, ".git")+"\n"), 0600)
		}
		return nil
	}
	if err := l.restoreCommittedWorkspace(ctx, snap, map[string]string{"workspace": next}, redirect); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(pointer); !strings.Contains(string(raw), elsewhere) {
		t.Fatalf("pointer was not redirected during restore after %d checks", calls)
	}
	if head := git(dir, "--git-dir="+metadata, "rev-parse", "HEAD"); head != next {
		t.Fatalf("verified metadata HEAD %s, want %s", head, next)
	}
	if subject := git(elsewhere, "log", "-1", "--format=%s"); subject != "elsewhere" {
		t.Fatalf("restore moved the redirected repository to %q", subject)
	}
}

func TestFreshRestoreRefusesPendingProjectCheckouts(t *testing.T) {
	srv, git, fixture, _ := checkoutFixture(t)
	lookup := func(k string) string {
		if k == "GITEA_URL" {
			return srv.URL
		}
		return ""
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	l := &LifecycleService{OpenClawDir: dir, CustomersDir: filepath.Join(dir, "customers"), LookupEnv: lookup, Gitea: giteabroker.NewClient(giteabroker.ClientOptions{LookupEnv: lookup}), GatewayID: "gw-fixture", Runtime: NewRuntimeTracker(), Log: func(string) {}}
	l.Gitea.SeedHTTPToken("alice", &giteabroker.HTTPToken{AuthorizationHeader: "Basic fixture", RemoteBaseURL: srv.URL, ExpiresAt: float64(time.Now().Add(time.Hour).UnixMilli())})
	fenced := true
	snap := &BrokerUserSnapshot{Slug: "alice", UID: "uid", GatewayID: l.GatewayID, RepoURL: srv.URL, RuntimeMutationFenced: &fenced, ProjectCheckoutScope: "workspace-and-projects", Projects: []BrokerProjectRestore{{ProjectSlug: "broken", GiteaRepoName: "missing"}}}
	snap.RestoreAuthority = &RestoreAuthority{UID: snap.UID, GatewayID: l.GatewayID, Slug: "alice", MigrationID: "migration", FreshRuntimeStores: true, Phase: "dispatched"}
	commits := map[string]string{"workspace": git(fixture, "rev-parse", "HEAD")}
	err = l.restoreCommittedWorkspace(context.Background(), snap, commits, func() error { return nil })
	if err == nil || !strings.Contains(err.Error(), "project checkouts pending: broken") {
		t.Fatalf("a fresh restore with a pending project checkout must refuse, got %v", err)
	}
}

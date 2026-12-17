package provisioner

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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

func TestRestoreCallsVerifyAndRepairIndexBoundedPerRepoAndParallelizesMultiRepo(t *testing.T) {
	srv, git, fixture, _ := checkoutFixture(t)
	orgDir := filepath.Join(filepath.Dir(fixture), "alice")
	projectSlugs := []string{"alpha", "beta", "gamma", "delta"}
	projectFixtures := make(map[string]string, len(projectSlugs))
	for _, slug := range projectSlugs {
		repoName := "proj-" + slug
		bare := filepath.Join(orgDir, repoName+".git")
		git(orgDir, "init", "-q", "--bare", "-b", "main", bare)
		work := filepath.Join(t.TempDir(), slug)
		git(orgDir, "init", "-q", "-b", "main", work)
		if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("v1-"+slug+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		git(work, "add", ".")
		git(work, "-c", "user.email=fixture@example.com", "-c", "user.name=Fixture", "commit", "-qm", "v1")
		git(work, "push", "-q", bare, "main")
		git(bare, "update-server-info")
		projectFixtures[slug] = work
	}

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
	var logged []string
	l := &LifecycleService{
		OpenClawDir:  dir,
		CustomersDir: filepath.Join(dir, "customers"),
		LookupEnv:    lookup,
		Gitea:        giteabroker.NewClient(giteabroker.ClientOptions{LookupEnv: lookup}),
		GatewayID:    "gw-fixture",
		Runtime:      NewRuntimeTracker(),
		Log:          func(line string) { logged = append(logged, line) },
	}
	l.Gitea.SeedHTTPToken("alice", &giteabroker.HTTPToken{AuthorizationHeader: "Basic fixture", RemoteBaseURL: srv.URL, ExpiresAt: float64(time.Now().Add(time.Hour).UnixMilli())})

	fenced := true
	projects := make([]BrokerProjectRestore, 0, len(projectSlugs))
	commits := map[string]string{"workspace": git(fixture, "rev-parse", "HEAD")}
	for _, slug := range projectSlugs {
		repoName := "proj-" + slug
		projects = append(projects, BrokerProjectRestore{ProjectSlug: slug, GiteaRepoName: repoName})
		commits[repoName] = git(projectFixtures[slug], "rev-parse", "HEAD")
	}
	snap := &BrokerUserSnapshot{
		Slug:                  "alice",
		UID:                   "uid",
		GatewayID:             l.GatewayID,
		RepoURL:               srv.URL,
		RuntimeMutationFenced: &fenced,
		ProjectCheckoutScope:  "workspace-and-projects",
		Projects:              projects,
		RestoreAuthority:      &RestoreAuthority{UID: "uid", GatewayID: l.GatewayID, Slug: "alice", MigrationID: "migration", FreshRuntimeStores: true, Phase: "dispatched"},
	}

	ctx := context.Background()
	pending, err := l.ensureWorkspaceCheckouts(ctx, snap)
	if err != nil || len(pending) != 0 {
		t.Fatalf("ensureWorkspaceCheckouts failed: pending=%v err=%v", pending, err)
	}

	var mu sync.Mutex
	verifyCounts := map[string]int{}
	prevHook := restoreVerifyIndexHook
	restoreVerifyIndexHook = func(workTree string) {
		mu.Lock()
		verifyCounts[workTree]++
		mu.Unlock()
	}
	t.Cleanup(func() { restoreVerifyIndexHook = prevHook })

	if err := l.restoreCommittedWorkspace(ctx, snap, commits, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if len(verifyCounts) != 5 {
		t.Fatalf("expected 5 repos verified, got %d: %v", len(verifyCounts), verifyCounts)
	}
	for tree, count := range verifyCounts {
		if count != 1 {
			t.Fatalf("unchanged repo %s ran VerifyAndRepairIndex %d times, want 1", tree, count)
		}
	}

	clear(verifyCounts)
	nextCommits := map[string]string{"workspace": commits["workspace"]}
	for _, slug := range projectSlugs {
		repoName := "proj-" + slug
		checkoutDir := filepath.Join(l.CustomersDir, "alice", "projects", slug)
		next := git(checkoutDir, "-c", "user.email=fixture@example.com", "-c", "user.name=Fixture", "commit-tree", "-p", "HEAD", "-m", fmt.Sprintf("next-%s", slug), "HEAD^{tree}")
		git(checkoutDir, "update-ref", "refs/remotes/origin/main", next)
		nextCommits[repoName] = next
	}
	if err := l.restoreCommittedWorkspace(ctx, snap, nextCommits, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	for _, slug := range projectSlugs {
		checkoutDir := filepath.Join(l.CustomersDir, "alice", "projects", slug)
		if got := verifyCounts[checkoutDir]; got != 2 {
			t.Fatalf("advancing repo %s ran VerifyAndRepairIndex %d times, want 2", slug, got)
		}
		if head := git(checkoutDir, "rev-parse", "HEAD"); head != nextCommits["proj-"+slug] {
			t.Fatalf("repo %s HEAD = %s, want %s", slug, head, nextCommits["proj-"+slug])
		}
	}

	dirtyFile := filepath.Join(l.CustomersDir, "alice", "projects", "gamma", "README.md")
	if err := os.WriteFile(dirtyFile, []byte("dirty\n"), 0600); err != nil {
		t.Fatal(err)
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	stallDir := t.TempDir()
	stalled := filepath.Join(stallDir, "stalled")
	stallingGit := fmt.Sprintf("#!/bin/sh\ncase \"$*\" in *'%s'*) : > '%s'; exec sleep 30 ;; esac\nexec '%s' \"$@\"\n", l.metadataPath("alice", "alpha"), stalled, realGit)
	if err := os.WriteFile(filepath.Join(stallDir, "git"), []byte(stallingGit), 0700); err != nil {
		t.Fatal(err)
	}
	originalPath := os.Getenv("PATH")
	t.Setenv("PATH", stallDir+string(os.PathListSeparator)+originalPath)
	restoreVerifyIndexHook = func(workTree string) {
		if workTree != filepath.Dir(dirtyFile) {
			return
		}
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			if _, err := os.Stat(stalled); err == nil {
				return
			}
		}
		t.Error("alpha restore never reached git")
	}
	if err := l.restoreCommittedWorkspace(ctx, snap, nextCommits, func() error { return nil }); err != errRestoreDrift {
		t.Fatalf("expected errRestoreDrift for dirty parallel project repo, got %v", err)
	}
	t.Setenv("PATH", originalPath)

	snapWithMissing := *snap
	snapWithMissing.Projects = append(slices.Clone(projects),
		BrokerProjectRestore{ProjectSlug: "zeta", GiteaRepoName: "missing-zeta"},
		BrokerProjectRestore{ProjectSlug: "aardvark", GiteaRepoName: "missing-aardvark"},
	)
	pending, err = l.ensureWorkspaceCheckouts(ctx, &snapWithMissing)
	if err != nil || !slices.Equal(pending, []string{"aardvark", "zeta"}) {
		t.Fatalf("expected sorted pending [aardvark zeta], got pending=%v err=%v", pending, err)
	}
}

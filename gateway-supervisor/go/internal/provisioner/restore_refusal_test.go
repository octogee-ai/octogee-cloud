package provisioner

import (
	"crypto/md5"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/octoproject"
)

func restoreSnapshot(l *LifecycleService, repoURL string) *BrokerUserSnapshot {
	fenced := true
	return &BrokerUserSnapshot{
		Slug: "alice", UID: "uid", GatewayID: l.GatewayID, RepoURL: repoURL, RuntimeMutationFenced: &fenced, ProjectCheckoutScope: "workspace-only",
		RestoreAuthority: &RestoreAuthority{UID: "uid", GatewayID: l.GatewayID, Slug: "alice", MigrationID: "migration", FreshRuntimeStores: true, Phase: "dispatched"},
	}
}

func restoreService(t *testing.T, srv *httptest.Server) *LifecycleService {
	t.Helper()
	l := checkoutService(t, srv)
	l.GatewayID, l.Runtime = "gw-fixture", NewRuntimeTracker()
	return l
}

func restoredWorkspace(t *testing.T) (l *LifecycleService, snap *BrokerUserSnapshot, git func(string, ...string) string, dir string) {
	t.Helper()
	srv, git, _, _ := checkoutFixture(t)
	l = restoreService(t, srv)
	snap = restoreSnapshot(l, srv.URL)
	if _, err := l.ensureWorkspaceCheckouts(t.Context(), snap); err != nil {
		t.Fatal(err)
	}
	return l, snap, git, filepath.Join(l.CustomersDir, snap.Slug)
}

// The caller's own check runs right after the authority check, so reaching it
// proves acceptance without a checkout.
func TestRestoreRequiresAuthorityForThisUserGatewayAndMove(t *testing.T) {
	reached := errors.New("authority accepted")
	commits := map[string]string{"workspace": strings.Repeat("a", 40)}
	builder := func(slug string) func(*LifecycleService, *BrokerUserSnapshot) {
		return func(l *LifecycleService, _ *BrokerUserSnapshot) { l.Isolated, l.BuilderSlug = true, slug }
	}
	diskless := func(_ *LifecycleService, s *BrokerUserSnapshot) {
		a := s.RestoreAuthority
		a.FreshRuntimeStores, a.FromGatewayID, a.OperationID = false, "source", "builder-return-source-g1"
		a.MigrationID, a.AttemptID, a.AssignmentEpoch = "mig-"+a.OperationID, a.OperationID+"-5", 8
		a.ClaimStartedAt, a.DispatchClaimStartedAt, a.DispatchedAt = 5, 5, 6
		s.Status, s.RestoreWorkspaceCommits = "complete", maps.Clone(commits)
	}
	for _, tc := range []struct {
		name    string
		change  func(*LifecycleService, *BrokerUserSnapshot)
		noCheck bool
		accept  bool
	}{
		{name: "fresh stores on a shared gateway", change: func(*LifecycleService, *BrokerUserSnapshot) {}, accept: true},
		{name: "fresh stores on the user's Builder", change: builder("alice"), accept: true},
		{name: "diskless return to a shared gateway", change: diskless, accept: true},

		{name: "no authority", change: func(_ *LifecycleService, s *BrokerUserSnapshot) { s.RestoreAuthority = nil }},
		{name: "no user on either side", change: func(_ *LifecycleService, s *BrokerUserSnapshot) { s.UID, s.RestoreAuthority.UID = "", "" }},
		{name: "authority for another user", change: func(_ *LifecycleService, s *BrokerUserSnapshot) { s.RestoreAuthority.UID = "other" }},
		{name: "authority for another slug", change: func(_ *LifecycleService, s *BrokerUserSnapshot) { s.RestoreAuthority.Slug = "bob" }},
		{name: "authority for another gateway", change: func(_ *LifecycleService, s *BrokerUserSnapshot) {
			s.GatewayID, s.RestoreAuthority.GatewayID = "gw-other", "gw-other"
		}},
		{name: "snapshot of another gateway", change: func(_ *LifecycleService, s *BrokerUserSnapshot) { s.GatewayID = "gw-other" }},
		{name: "no move", change: func(_ *LifecycleService, s *BrokerUserSnapshot) { s.RestoreAuthority.MigrationID = "" }},
		{name: "move not dispatched", change: func(_ *LifecycleService, s *BrokerUserSnapshot) { s.RestoreAuthority.Phase = "claimed" }},
		{name: "retained stores without a diskless return", change: func(_ *LifecycleService, s *BrokerUserSnapshot) { s.RestoreAuthority.FreshRuntimeStores = false }},
		{name: "diskless return with other commits", change: func(l *LifecycleService, s *BrokerUserSnapshot) {
			diskless(l, s)
			s.RestoreWorkspaceCommits["workspace"] = strings.Repeat("b", 40)
		}},
		{name: "diskless return on a Builder", change: func(l *LifecycleService, s *BrokerUserSnapshot) {
			builder("alice")(l, s)
			diskless(l, s)
		}},
		{name: "write fence missing", change: func(_ *LifecycleService, s *BrokerUserSnapshot) { s.RuntimeMutationFenced = nil }},
		{name: "write fence lifted", change: func(_ *LifecycleService, s *BrokerUserSnapshot) { *s.RuntimeMutationFenced = false }},
		{name: "no check of current authority", change: func(*LifecycleService, *BrokerUserSnapshot) {}, noCheck: true},
		{name: "no runtime", change: func(l *LifecycleService, _ *BrokerUserSnapshot) { l.Runtime = nil }},
		{name: "no Git broker", change: func(l *LifecycleService, _ *BrokerUserSnapshot) { l.Gitea = nil }},
		{name: "Builder of another user", change: builder("bob")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := checkoutServiceAt("http://127.0.0.1:1", t.TempDir())
			l.GatewayID, l.Runtime = "gw-fixture", NewRuntimeTracker()
			snap := restoreSnapshot(l, "http://127.0.0.1:1")
			tc.change(l, snap)
			check := func() error { return reached }
			want := errRestoreScope
			if tc.accept {
				want = reached
			}
			if tc.noCheck {
				check = nil
			}
			if err := l.restoreCommittedWorkspace(t.Context(), snap, commits, check); !errors.Is(err, want) {
				t.Fatalf("restore answered %v, want %v", err, want)
			}
		})
	}
}

func TestAcknowledgedRepositoriesAreNamedOnce(t *testing.T) {
	sha, off := strings.Repeat("a", 40), false
	app := BrokerProjectRestore{ProjectSlug: "app", GiteaRepoName: "app-repo"}
	github := func(source string) BrokerProjectRestore {
		p := app
		if err := json.Unmarshal([]byte(source), &p.RepoSource); err != nil {
			t.Fatal(err)
		}
		return p
	}
	withWorkspace := func(repos ...string) map[string]string {
		commits := map[string]string{"workspace": sha}
		for _, repo := range repos {
			commits[repo] = sha
		}
		return commits
	}
	both := map[string]string{"workspace": "", "app-repo": "app"}
	for _, tc := range []struct {
		name     string
		change   func(*BrokerUserSnapshot)
		projects []BrokerProjectRestore
		commits  map[string]string
		want     map[string]string
	}{
		{name: "workspace alone", commits: withWorkspace(), want: map[string]string{"workspace": ""}},
		{name: "workspace and project", projects: []BrokerProjectRestore{app}, commits: withWorkspace("app-repo"), want: both},
		{name: "project without a commit is left out", projects: []BrokerProjectRestore{app}, commits: withWorkspace(), want: map[string]string{"workspace": ""}},
		{name: "ready GitHub working copy", projects: []BrokerProjectRestore{github(`{"provider":"github","workingCopy":{"ready":true}}`)}, commits: withWorkspace("app-repo"), want: both},

		{name: "invalid slug", change: func(s *BrokerUserSnapshot) { s.Slug = "../alice" }, commits: withWorkspace()},
		{name: "no repository address", change: func(s *BrokerUserSnapshot) { s.RepoURL = "" }, commits: withWorkspace()},
		{name: "no workspace commit", commits: map[string]string{}},
		{name: "workspace commit of 39 digits", commits: map[string]string{"workspace": sha[:39]}},
		{name: "workspace commit of 41 digits", commits: map[string]string{"workspace": sha + "a"}},
		{name: "workspace commit not hexadecimal", commits: map[string]string{"workspace": sha[:39] + "g"}},
		{name: "project commit of 39 digits", projects: []BrokerProjectRestore{app}, commits: map[string]string{"workspace": sha, "app-repo": sha[:39]}},
		{name: "commit for an unknown repository", commits: withWorkspace("app-repo")},
		{name: "commit for a disabled checkout", projects: []BrokerProjectRestore{{ProjectSlug: "app", GiteaRepoName: "app-repo", CheckoutEnabled: &off}}, commits: withWorkspace("app-repo")},
		{name: "commit for a project outside the scope", change: func(s *BrokerUserSnapshot) { s.ProjectCheckoutScope = "workspace-only" }, projects: []BrokerProjectRestore{app}, commits: withWorkspace("app-repo")},
		{name: "one repository for two projects", projects: []BrokerProjectRestore{app, {ProjectSlug: "web", GiteaRepoName: "app-repo"}}, commits: withWorkspace("app-repo")},
		{name: "the workspace repository as a project", projects: []BrokerProjectRestore{{ProjectSlug: "app", GiteaRepoName: "workspace"}}, commits: withWorkspace()},
		{name: "one project with two repositories", projects: []BrokerProjectRestore{app, {ProjectSlug: "app", GiteaRepoName: "web-repo"}}, commits: withWorkspace("app-repo", "web-repo")},
		{name: "project id that leaves its directory", projects: []BrokerProjectRestore{{ProjectSlug: "../bob", GiteaRepoName: "app-repo"}}, commits: withWorkspace("app-repo")},
		{name: "GitHub source without a working copy", projects: []BrokerProjectRestore{github(`{"provider":"github"}`)}, commits: withWorkspace("app-repo")},
		{name: "GitHub working copy not ready", projects: []BrokerProjectRestore{github(`{"provider":"github","workingCopy":{"ready":false}}`)}, commits: withWorkspace("app-repo")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := &BrokerUserSnapshot{Slug: "alice", RepoURL: "https://git.example.test", ProjectCheckoutScope: "workspace-and-projects", Projects: tc.projects}
			if tc.change != nil {
				tc.change(snap)
			}
			got, err := acknowledgedRepoScope(snap, tc.commits)
			if tc.want == nil {
				if !errors.Is(err, errRestoreScope) || got != nil {
					t.Fatalf("accepted %v, %v", got, err)
				}
				return
			}
			if err != nil || !maps.Equal(got, tc.want) {
				t.Fatalf("got %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

func TestRestoreRefusesACheckoutItDoesNotOwn(t *testing.T) {
	l, _, git, dir := restoredWorkspace(t)
	metadata := l.metadataPath("alice", "")
	pointer, receipt := filepath.Join(dir, ".git"), metadata+".octogee-trusted-v3"
	head := git(dir, "rev-parse", "HEAD")
	restore := func() error {
		return l.restoreCheckout(t.Context(), "alice", "", "workspace", head, false, func() error { return nil })
	}
	const source = "octogee-customer-git-v3\ngitea:workspace"
	replace := func(path, content string) func(*testing.T) {
		return func(t *testing.T) {
			if err := errors.Join(os.RemoveAll(path), os.WriteFile(path, []byte(content), 0600)); err != nil {
				t.Fatal(err)
			}
		}
	}
	remove := func(path string) func(*testing.T) {
		return func(t *testing.T) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}
	}
	behindLink := func(path string) func(*testing.T) {
		return func(t *testing.T) {
			moved := path + ".moved"
			if err := errors.Join(os.Rename(path, moved), os.Symlink(moved, path)); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := errors.Join(os.Remove(path), os.Rename(moved, path)); err != nil {
					t.Error(err)
				}
			})
		}
	}
	lease, err := octoproject.AcquireRestoreLease(dir, l.CustomersDir, metadata)
	if err != nil {
		t.Fatal(err)
	}
	if err := restore(); err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("restore of a leased checkout answered %v", err)
	}
	lease.Release()
	for _, tc := range []struct {
		name   string
		change func(*testing.T)
		accept bool
	}{
		{name: "receipt without a repository id", change: replace(receipt, source+"\n"), accept: true},
		{name: "receipt with repository id 1", change: replace(receipt, source+"@1\n"), accept: true},
		{name: "receipt with the largest repository id", change: replace(receipt, fmt.Sprintf("%s@%d\n", source, math.MaxInt64)), accept: true},
		{name: "receipt with a repository id out of range", change: replace(receipt, source+"@9223372036854775808\n")},
		{name: "receipt with repository id 0", change: replace(receipt, source+"@0\n")},
		{name: "receipt with a negative repository id", change: replace(receipt, source+"@-1\n")},
		{name: "receipt with a repository id that is no number", change: replace(receipt, source+"@x\n")},
		{name: "receipt with an empty repository id", change: replace(receipt, source+"@\n")},
		{name: "receipt for another repository", change: replace(receipt, "octogee-customer-git-v3\ngitea:other\n")},
		{name: "receipt for a longer repository name", change: replace(receipt, source+"-other\n")},
		{name: "receipt of an older format", change: replace(receipt, "octogee-customer-git-v2\ngitea:workspace\n")},
		{name: "receipt missing", change: remove(receipt)},
		{name: "pointer to another user's metadata", change: replace(pointer, "gitdir: "+l.metadataPath("bob", "")+"\n")},
		{name: "pointer with a second line", change: replace(pointer, "gitdir: "+metadata+"\nextra\n")},
		{name: "pointer missing", change: remove(pointer)},
		{name: "pointer behind a link", change: behindLink(pointer)},
		{name: "workspace behind a link", change: behindLink(dir)},
		{name: "metadata behind a link", change: behindLink(metadata)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			replace(receipt, source+"\n")(t)
			replace(pointer, "gitdir: "+metadata+"\n")(t)
			tc.change(t)
			if err := restore(); tc.accept && err != nil || !tc.accept && !errors.Is(err, errRestoreScope) {
				t.Fatalf("restore answered %v, want accepted %v", err, tc.accept)
			}
		})
	}
}

func TestRestoreStopsWhenTheUserIsMountedOrLeavesMeanwhile(t *testing.T) {
	for _, mounted := range []bool{false, true} {
		t.Run(fmt.Sprintf("mounted at the start %v", mounted), func(t *testing.T) {
			l := checkoutServiceAt("http://127.0.0.1:1", t.TempDir())
			l.GatewayID, l.Runtime = "gw-fixture", NewRuntimeTracker()
			flip := l.Runtime.MarkMounted
			if mounted {
				l.Runtime.MarkMounted("alice")
				flip = l.Runtime.UnmarkMounted
			}
			checks := 0
			err := l.restoreCommittedWorkspace(t.Context(), restoreSnapshot(l, "http://127.0.0.1:1"), map[string]string{"workspace": strings.Repeat("a", 40)}, func() error {
				checks++
				flip("alice")
				return nil
			})
			if !errors.Is(err, errRestoreDrift) || checks != 1 {
				t.Fatalf("restore answered %v after %d checks", err, checks)
			}
			if _, err := os.Lstat(filepath.Join(l.CustomersDir, "alice")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("restore went on to the checkout: %v", err)
			}
		})
	}
}

func TestRestoreAdvancesOnlyACleanCheckoutOfTheAcknowledgedBranch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mounted bool
		current error
		change  func(t *testing.T, git func(string, ...string) string, dir string)
		accept  bool
	}{
		{name: "clean", accept: true},
		{name: "mounted user", mounted: true},
		{name: "authority lost before the change", current: errors.New("superseded")},
		{name: "local edit", change: func(t *testing.T, _ func(string, ...string) string, dir string) {
			if err := os.WriteFile(filepath.Join(dir, "content"), []byte("local"), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "another branch", change: func(_ *testing.T, git func(string, ...string) string, dir string) {
			git(dir, "checkout", "-q", "-b", "side")
		}},
		{name: "another remote", change: func(_ *testing.T, git func(string, ...string) string, dir string) {
			git(dir, "remote", "set-url", "origin", "http://127.0.0.1:1/alice/other.git")
		}},
		{name: "local commit the target lacks", change: func(_ *testing.T, git func(string, ...string) string, dir string) {
			git(dir, "-c", "user.email=n@example.invalid", "-c", "user.name=n", "commit", "-q", "--allow-empty", "-m", "local")
		}},
		{name: "target not on the remote branch", change: func(_ *testing.T, git func(string, ...string) string, dir string) {
			git(dir, "update-ref", "refs/remotes/origin/main", "HEAD")
		}},
		{name: "untracked file where the target has one", change: func(t *testing.T, _ func(string, ...string) string, dir string) {
			if err := os.WriteFile(filepath.Join(dir, "incoming"), []byte("local"), 0600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, _, git, dir := restoredWorkspace(t)
			blob := git(dir, "rev-parse", "HEAD:content")
			git(dir, "update-index", "--add", "--cacheinfo", "100644,"+blob+",incoming")
			tree := git(dir, "write-tree")
			git(dir, "update-index", "--force-remove", "incoming")
			next := git(dir, "-c", "user.email=n@example.invalid", "-c", "user.name=n", "commit-tree", "-p", "HEAD", "-m", "next", tree)
			git(dir, "update-ref", "refs/remotes/origin/main", next)
			if tc.change != nil {
				tc.change(t, git, dir)
			}
			before := git(dir, "rev-parse", "HEAD")
			err := l.restoreCheckout(t.Context(), "alice", "", "workspace", next, tc.mounted, func() error { return tc.current })
			head, want := git(dir, "rev-parse", "HEAD"), before
			if tc.accept {
				want = next
			}
			if (err == nil) != tc.accept || head != want {
				t.Fatalf("restore answered %v with HEAD %s, want %s", err, head, want)
			}
			if data, readErr := os.ReadFile(filepath.Join(dir, "incoming")); tc.accept && string(data) != "test" || !tc.accept && string(data) == "test" {
				t.Fatalf("incoming file %q %v", data, readErr)
			}
		})
	}
}

func TestRestoreRetiresOneOfTwoLegacyMarkers(t *testing.T) {
	both := []string{MigratingInPinFile, MountedMarkerFile}
	for _, kept := range [][]string{nil, both[:1], both[1:]} {
		t.Run(fmt.Sprintf("target keeps %q", kept), func(t *testing.T) {
			srv, git, fixture, _ := checkoutFixture(t)
			commit := func(message string) string {
				git(fixture, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.com", "commit", "-qm", message)
				return git(fixture, "rev-parse", "HEAD")
			}
			if err := os.MkdirAll(filepath.Join(fixture, ".system"), 0700); err != nil {
				t.Fatal(err)
			}
			for _, marker := range both {
				if err := os.WriteFile(filepath.Join(fixture, marker), nil, 0600); err != nil {
					t.Fatal(err)
				}
				git(fixture, "add", marker)
			}
			commit("both markers")
			bare := filepath.Join(filepath.Dir(fixture), "alice", "workspace.git")
			git(fixture, "push", "-q", bare, "main")
			git(bare, "update-server-info")
			l := restoreService(t, srv)
			if _, err := l.ensureWorkspaceCheckouts(t.Context(), restoreSnapshot(l, srv.URL)); err != nil {
				t.Fatal(err)
			}
			for _, marker := range both {
				if !slices.Contains(kept, marker) {
					git(fixture, "rm", "-q", "--cached", marker)
				}
			}
			if err := os.WriteFile(filepath.Join(fixture, "content"), []byte("next"), 0600); err != nil {
				t.Fatal(err)
			}
			git(fixture, "add", "content")
			target := commit("retire")
			dir := filepath.Join(l.CustomersDir, "alice")
			git(dir, "fetch", "-q", fixture, "+refs/heads/main:refs/remotes/origin/main")
			if err := l.restoreCheckout(t.Context(), "alice", "", "workspace", target, false, func() error { return nil }); err != nil {
				t.Fatal(err)
			}
			tracked := strings.Fields(git(dir, "ls-files", "--", MigratingInPinFile, MountedMarkerFile))
			if !slices.Equal(tracked, kept) || git(dir, "rev-parse", "HEAD") != target {
				t.Fatalf("tracked markers %q at %s, want %q at %s", tracked, git(dir, "rev-parse", "HEAD"), kept, target)
			}
			if data, err := os.ReadFile(filepath.Join(dir, "content")); err != nil || string(data) != "next" {
				t.Fatalf("content %q %v", data, err)
			}
		})
	}
}

func TestRestoreVerifiesPinnedFiles(t *testing.T) {
	l, snap, git, dir := restoredWorkspace(t)
	const limit = 10 << 20
	served, during := "data", func() {}
	reads := 0
	mux := http.NewServeMux()
	files := httptest.NewServer(mux)
	defer files.Close()
	mux.HandleFunc("/internal/fleet/blob/materialization/read-url", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var in struct {
			Slug, Path string
			Size       int64
			Workspace  bool
		}
		if json.Unmarshal(raw, &in) != nil || in.Slug != "alice" || in.Path != "hello" || in.Size != 4 || !in.Workspace {
			t.Errorf("asked for %s", raw)
		}
		digest := md5.Sum([]byte("data"))
		_ = json.NewEncoder(w).Encode(map[string]any{"download": map[string]any{"gcsPath": "customers/alice/hello", "url": files.URL + "/blob", "method": "GET"}, "generation": "1", "size": 4, "md5Hash": base64.StdEncoding.EncodeToString(digest[:])})
	})
	mux.HandleFunc("/blob", func(w http.ResponseWriter, _ *http.Request) {
		reads++
		during()
		w.Header().Set("x-goog-generation", "1")
		_, _ = io.WriteString(w, served)
	})
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"OCTOGEE_API_SA_TOKEN_PATH": token, "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": token, "FLEET_BROKER_URL": files.URL, "OCTOGEE_API_URL": files.URL}
	broker := NewProvisionerBroker(l.GatewayID, l.GatewayID, func(k string) string { return env[k] }, files.Client())
	commit := []string{"-c", "user.email=n@example.invalid", "-c", "user.name=n", "commit", "-q", "--allow-empty", "-m", "change"}
	const manifest = `{"hello":{"size":4,"type":"blob","gcsPath":"customers/alice/hello","mimeType":"text/plain","uploadedAt":"timestamp"}}`
	path := filepath.Join(dir, ".files", "manifest.json")
	for _, tc := range []struct {
		name, manifest, mode, served string
		noBroker                     bool
		during                       func()
		reads                        int
		want                         error
		refused                      bool
	}{
		{name: "matching file", manifest: manifest, mode: "100644", reads: 1},
		{name: "executable manifest", manifest: manifest, mode: "100755", reads: 1},
		{name: "manifest of exactly 10 MiB", manifest: "{}" + strings.Repeat("\n", limit-2), mode: "100644"},
		{name: "manifest of 10 MiB and one byte", manifest: "{}" + strings.Repeat("\n", limit-1), mode: "100644", refused: true, want: errRestoreScope},
		{name: "manifest is a link", manifest: "other.json", mode: "120000", refused: true, want: errRestoreScope},
		{name: "manifest is not JSON", manifest: "[", mode: "100644", refused: true},
		{name: "no broker to verify with", manifest: manifest, mode: "100644", noBroker: true, refused: true, want: errRestoreScope},
		{name: "file with other contents", manifest: manifest, mode: "100644", served: "fail", reads: 1, refused: true},
		{name: "workspace edited during verification", manifest: manifest, mode: "100644", reads: 1, refused: true, want: errRestoreDrift, during: func() {
			if err := os.WriteFile(filepath.Join(dir, "content"), []byte("edit"), 0600); err != nil {
				t.Error(err)
			}
		}},
		{name: "workspace advanced during verification", manifest: manifest, mode: "100644", reads: 1, refused: true, want: errRestoreDrift, during: func() { git(dir, commit...) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			git(dir, "checkout", "-q", "HEAD", "--", "content")
			if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0700), os.WriteFile(path, []byte(tc.manifest), 0600)); err != nil {
				t.Fatal(err)
			}
			if tc.mode == "100755" {
				if err := os.Chmod(path, 0700); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Chmod(path, 0600); err != nil {
				t.Fatal(err)
			}
			git(dir, "update-index", "--add", "--cacheinfo", tc.mode+","+git(dir, "hash-object", "-w", path)+",.files/manifest.json")
			git(dir, commit...)
			l.Broker = broker
			if tc.noBroker {
				l.Broker = nil
			}
			served, during, reads = "data", func() {}, 0
			if tc.served != "" {
				served = tc.served
			}
			if tc.during != nil {
				during = tc.during
			}
			err := l.restoreCommittedWorkspace(t.Context(), snap, map[string]string{"workspace": git(dir, "rev-parse", "HEAD")}, func() error { return nil })
			if (err != nil) != tc.refused || tc.want != nil && !errors.Is(err, tc.want) || reads != tc.reads {
				t.Fatalf("restore answered %v after %d reads, want refused %v (%v) after %d", err, reads, tc.refused, tc.want, tc.reads)
			}
		})
	}
}

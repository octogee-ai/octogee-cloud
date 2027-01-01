package sysconfig

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/giteabroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

func TestRestartAfterReadOnlyPrelaunchSeed(t *testing.T) {
	t.Parallel()
	const slug = "alice"
	root := t.TempDir()
	lookup := writeValidIsolatedEnv(t, root, slug)
	dir, remote, template := SystemConfigDir(root), filepath.Join(root, "remote.git"), filepath.Join(root, "template.json")
	runRealGit(t, root, "init", "--bare", "--initial-branch=main", remote)
	runRealGit(t, root, "clone", remote, dir)
	runRealGit(t, dir, "config", "user.email", "fixture@example.test")
	runRealGit(t, dir, "config", "user.name", "Fixture")
	if err := os.WriteFile(template, []byte(`{"agents":{"list":[]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	broker := giteabroker.NewClient(giteabroker.ClientOptions{LookupEnv: lookup})
	token := func(scope string) {
		broker.SeedHTTPToken(slug, &giteabroker.HTTPToken{Scopes: []string{scope}, ExpiresAt: float64(time.Now().Add(time.Hour).UnixMilli())})
	}
	token("read:repository")
	log := func(s string) { t.Log(s) }
	git := func(cwd string, args []string, key string) (string, bool) {
		// Refresh rewrites origin to its canonical HTTP endpoint. Redirect only
		// the test checkout to the disposable bare remote before any network I/O.
		if args[0] == "fetch" {
			runRealGit(t, cwd, "remote", "set-url", "origin", remote)
		}
		return localTestGitRunner()(cwd, args, key)
	}
	if ok, err := seedSystemConfigIfMissing(slug, dir, template, broker, lookup, git, log); err != nil || !ok {
		t.Fatal(ok, err)
	}
	seed := runRealGit(t, dir, "rev-parse", "HEAD")
	file := filepath.Join(dir, OpenClawConfigFilename)
	if err := ensureUserRosterAtPath(file, slug, lookup, log); err != nil {
		t.Fatal(err)
	}
	projection, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if runRealGit(t, dir, "status", "--porcelain") == "" {
		t.Fatal("expected a projected roster")
	}
	retry := func(want bool) {
		t.Helper()
		ok, err := refreshSystemConfigRepo(slug, dir, template, broker, lookup, git, log)
		if err != nil || ok != want {
			t.Fatalf("refresh=%v, want %v, err=%v", ok, want, err)
		}
	}
	retry(false)
	if _, err := sysconfiglease.DisableSystemConfigWatch(t.Context(), root, slug, sysconfiglease.WatchFenceOptions{RuntimeProjection: true}); err != nil {
		t.Fatal(err)
	}
	runRealGit(t, dir, "add", "--", OpenClawConfigFilename)
	retry(false)
	runRealGit(t, dir, "restore", "--staged", "--", OpenClawConfigFilename)
	retry(true)
	if head := runRealGit(t, dir, "ls-remote", "origin", MainRef); head != "" {
		t.Fatal("prelaunch published a seed")
	}
	if err := os.WriteFile(template, []byte(`{"changed":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	retry(false)
	if err := os.WriteFile(template, []byte(`{"agents":{"list":[]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	token("write:repository")
	retry(true)
	if got := runRealGit(t, remote, "rev-parse", MainRef); got != seed {
		t.Fatalf("published %s instead of %s", got, seed)
	}
	if got, err := os.ReadFile(file); err != nil || string(got) != string(projection) {
		t.Fatal("retry overwrote the local projection")
	}
}

func TestBuilderAcceptedCommit(t *testing.T) {
	t.Parallel()
	for _, competing := range []bool{false, true} {
		name := "retained"
		if competing {
			name = "competing"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			lookup := writeValidIsolatedEnv(t, root, "alice")
			bare := filepath.Join(root, "bare.git")
			repo := SystemConfigDir(root)
			template := filepath.Join(root, "template.json")
			runRealGit(t, root, "init", "--bare", "--initial-branch=main", bare)
			runRealGit(t, root, "clone", bare, repo)
			runRealGit(t, repo, "config", "user.email", "fixture@example.test")
			runRealGit(t, repo, "config", "user.name", "fixture")
			if err := os.WriteFile(template, []byte("{}"), 0600); err != nil {
				t.Fatal(err)
			}
			broker := giteabroker.NewClient(giteabroker.ClientOptions{LookupEnv: lookup})
			broker.SeedHTTPToken("alice", &giteabroker.HTTPToken{Scopes: []string{"read:repository"}, ExpiresAt: float64(time.Now().Add(time.Hour).UnixMilli())})
			if ok, err := seedSystemConfigIfMissing("alice", repo, template, broker, lookup, localTestGitRunner(), func(string) {}); err != nil || !ok {
				t.Fatal(ok, err)
			}
			head := runRealGit(t, repo, "rev-parse", "HEAD")
			if err := os.WriteFile(filepath.Join(repo, OpenClawConfigFilename), []byte("runtime-only"), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := sysconfiglease.DisableSystemConfigWatch(t.Context(), root, "alice", sysconfiglease.WatchFenceOptions{RuntimeProjection: true}); err != nil {
				t.Fatal(err)
			}
			expected := head
			calls := 0
			opts := RestoreOptions{LookupEnv: lookup, OpenClawDir: root, TemplatePath: template, Broker: broker, GitExec: func(cwd string, args []string, key string) (string, bool) {
				for i, v := range args {
					if v == remoteURLForSlug("alice", lookup) {
						args[i] = bare
					}
				}
				if args[0] == "push" {
					calls++
					if competing {
						expected = runRealGit(t, repo, "commit-tree", "HEAD^{tree}", "-p", head, "-m", "competing")
						runRealGit(t, repo, "push", "origin", expected+":"+MainRef)
					}
				}
				return localTestGitRunner()(cwd, args, key)
			}}
			for i := 0; i < 2; i++ {
				got, err := EnsureBuilderHandoffSystemConfigCommit("alice", opts)
				if competing != (err != nil) || !competing && got != head {
					t.Fatal(got, err)
				}
			}
			if calls != 1 || runRealGit(t, bare, "rev-parse", MainRef) != expected {
				t.Fatal("clobbered remote or repeated push")
			}
		})
	}
}

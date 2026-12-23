package provisioner

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/giteabroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/octoproject"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/workspacegit"
)

const workspaceGitConcurrency = 4

var restoreVerifyIndexHook func(workTree string)

var errRestoreScope = errors.New("workspace restore requires a canonical acknowledged checkout")
var errRestoreDrift = errors.New("workspace restore branch is not clean or no longer at the acknowledged commit")
var restoreManifestEntry = regexp.MustCompile("^(?:100644|100755) blob ([a-f0-9]{40})\t\\.files/manifest\\.json$")

func acknowledgedRepoScope(snap *BrokerUserSnapshot, commits map[string]string) (map[string]string, error) {
	if snap == nil || !identity.IsValidUsername(snap.Slug) || snap.RepoURL == "" || !preflightSHA.MatchString(commits["workspace"]) {
		return nil, errRestoreScope
	}
	projects := map[string]string{"workspace": ""}
	used := map[string]bool{}
	for _, p := range snap.Projects {
		repo := p.GiteaRepoName
		if _, exists := commits[repo]; !exists || repo == "" || snap.ProjectCheckoutScope == "workspace-only" || p.CheckoutEnabled != nil && !*p.CheckoutEnabled || p.ProvisioningState != "" && p.ProvisioningState != "active" {
			continue
		}
		_, duplicate := projects[repo]
		if duplicate || used[p.ProjectSlug] || !identity.IsValidProjectID(p.ProjectSlug) || p.RepoSource != nil && p.RepoSource.Provider == "github" && (p.RepoSource.WorkingCopy == nil || !p.RepoSource.WorkingCopy.Ready) {
			return nil, errRestoreScope
		}
		used[p.ProjectSlug] = true
		projects[repo] = p.ProjectSlug
	}
	for repo, commit := range commits {
		if _, ok := projects[repo]; !ok || !preflightSHA.MatchString(commit) {
			return nil, errRestoreScope
		}
	}
	return projects, nil
}

func (l *LifecycleService) restoreCommittedWorkspace(ctx context.Context, snap *BrokerUserSnapshot, commits map[string]string, assertCurrent func() error) error {
	projects, err := acknowledgedRepoScope(snap, commits)
	if err != nil {
		return err
	}
	a := snap.RestoreAuthority
	if a == nil || a.UID == "" || a.UID != snap.UID || a.Slug != snap.Slug || a.GatewayID != l.GatewayID || a.GatewayID != snap.GatewayID || a.MigrationID == "" || a.Phase != "dispatched" || !a.FreshRuntimeStores && (l.Isolated || !disklessScope(snap, commits)) || snap.RuntimeMutationFenced == nil || !*snap.RuntimeMutationFenced || assertCurrent == nil || l.Runtime == nil || l.Gitea == nil || l.Isolated && !l.IsConfiguredUser(snap.Slug) {
		return errRestoreScope
	}
	mounted := slices.Contains(l.Runtime.MountedUsers(), snap.Slug)
	var checkMu sync.Mutex
	check := func() error {
		checkMu.Lock()
		defer checkMu.Unlock()
		if slices.Contains(l.Runtime.MountedUsers(), snap.Slug) != mounted {
			return errRestoreDrift
		}
		return assertCurrent()
	}
	var logMu sync.Mutex
	logFn := func(line string) {
		if l.Log == nil {
			return
		}
		logMu.Lock()
		defer logMu.Unlock()
		l.Log(line)
	}
	if err := check(); err != nil {
		return err
	}
	if !mounted {
		if _, err := l.Gitea.EnsureHTTPToken(ctx, snap.Slug, giteabroker.EnsureTokenOptions{}); err != nil {
			return err
		}
		if err := check(); err != nil {
			return err
		}
		pending, err := l.ensureWorkspaceCheckouts(ctx, snap)
		if err != nil {
			return err
		}
		if len(pending) > 0 {
			return &pendingProjectClonesError{projects: pending}
		}
	}
	repos := slices.Sorted(maps.Keys(projects))
	var projectRepos []string
	for _, repo := range repos {
		if repo == "workspace" {
			if err := check(); err != nil {
				return err
			}
			if err := l.restoreCheckoutWithLog(ctx, snap.Slug, projects[repo], repo, commits[repo], mounted, check, logFn); err != nil {
				return err
			}
			continue
		}
		projectRepos = append(projectRepos, repo)
	}
	if len(projectRepos) == 1 {
		repo := projectRepos[0]
		if err := check(); err != nil {
			return err
		}
		if err := l.restoreCheckoutWithLog(ctx, snap.Slug, projects[repo], repo, commits[repo], mounted, check, logFn); err != nil {
			return err
		}
	} else if len(projectRepos) > 1 {
		workCtx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		jobs := make(chan string, len(projectRepos))
		for _, repo := range projectRepos {
			jobs <- repo
		}
		close(jobs)
		workers := min(len(projectRepos), workspaceGitConcurrency)
		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				for repo := range jobs {
					if workCtx.Err() != nil {
						return
					}
					if err := check(); err != nil {
						cancel(err)
						return
					}
					if err := l.restoreCheckoutWithLog(workCtx, snap.Slug, projects[repo], repo, commits[repo], mounted, check, logFn); err != nil {
						cancel(err)
						return
					}
				}
			}()
		}
		wg.Wait()
		if err := context.Cause(workCtx); err != nil {
			return err
		}
	}
	return check()
}

func (l *LifecycleService) restoreCheckout(ctx context.Context, slug, project, repo, commit string, mounted bool, check func() error) error {
	return l.restoreCheckoutWithLog(ctx, slug, project, repo, commit, mounted, check, l.Log)
}

func (l *LifecycleService) restoreCheckoutWithLog(ctx context.Context, slug, project, repo, commit string, mounted bool, check func() error, logFn func(string)) error {
	dir, agentID := filepath.Join(l.CustomersDir, slug), "octogee-"+slug+"-coach"
	if project != "" {
		dir, agentID = filepath.Join(dir, "projects", project), "octogee-"+slug+"-proj-"+project+"-coach"
	}
	metadata := l.metadataPath(slug, project)
	canonical := func(path string) bool {
		real, e := filepath.EvalSymlinks(path)
		return e == nil && real == path && filepath.IsAbs(path)
	}
	if !canonical(dir) || !canonical(metadata) {
		return errRestoreScope
	}
	lease, err := octoproject.AcquireRestoreLease(dir, l.CustomersDir, metadata)
	if err != nil {
		return err
	}
	defer lease.Release()
	pointer := filepath.Join(dir, ".git")
	if !canonical(pointer) {
		return errRestoreScope
	}
	if payload, err := os.ReadFile(pointer); err != nil || string(payload) != "gitdir: "+metadata+"\n" {
		return errRestoreScope
	}
	receipt, err := os.ReadFile(metadata + ".octogee-trusted-v3")
	if err != nil {
		return errRestoreScope
	}
	source := "octogee-customer-git-v3\ngitea:" + repo
	if value := strings.TrimSuffix(string(receipt), "\n"); value != source {
		suffix, ok := strings.CutPrefix(value, source+"@")
		n, err := strconv.ParseInt(suffix, 10, 64)
		if !ok || err != nil || n < 1 {
			return errRestoreScope
		}
	}
	remote, err := giteabroker.GiteaHTTPRemoteURL(l.LookupEnv, giteabroker.WorkspaceGiteaOrg(slug), repo)
	if err != nil {
		return err
	}
	branch := "main"
	if parts := checkpointRepo.FindStringSubmatch(repo); parts != nil {
		branch = "octogee-" + parts[1]
	}
	env := []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "GIT_NO_REPLACE_OBJECTS=1"}
	guard := workspacegit.Checkout{MetadataRoot: filepath.Join(l.OpenClawDir, "git-metadata"), GitDir: metadata, WorkTree: dir, Remote: remote, Branch: branch}
	verify := func(ctx context.Context) error {
		if hook := restoreVerifyIndexHook; hook != nil {
			hook(dir)
		}
		untracked, err := guard.VerifyAndRepairIndex(ctx, env)
		for _, path := range untracked {
			if logFn != nil {
				logFn(fmt.Sprintf("[restore] removed nested repository %s from the index of %s", path, dir))
			}
		}
		return err
	}
	if err := verify(ctx); err != nil {
		return err
	}
	outputAt := func(index string, args ...string) (string, error) {
		bounded, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		cmd := exec.CommandContext(bounded, "git", append([]string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "core.symlinks=false", "--git-dir=" + metadata, "--work-tree=" + dir}, args...)...)
		cmd.Dir = dir
		cmd.Env = env
		if index != "" {
			cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+index)
		}
		out, err := cmd.Output()
		return string(out), err
	}
	runAt := func(index string, args ...string) (string, error) {
		out, err := outputAt(index, args...)
		return strings.TrimSpace(out), err
	}
	run := func(args ...string) (string, error) { return runAt("", args...) }
	matches := func(expect string, args ...string) bool { s, e := run(args...); return e == nil && s == expect }
	identityOK := func() bool {
		return matches(remote, "remote", "get-url", "origin") && matches(branch, "symbolic-ref", "--short", "HEAD")
	}
	clean := func() bool {
		return identityOK() && matches("", "status", "--porcelain", "--untracked-files=no", "--ignore-submodules=all")
	}
	if !mounted {
		if content, err := readWorkspaceIdentity(dir); err == nil && registeredIdentity(content, agentID) {
			if authored, err := outputAt("", "cat-file", "blob", "HEAD:"+identityFile); err == nil {
				if err := restoreAuthoredIdentity(dir, agentID, authored, check); err != nil {
					return err
				}
			}
		}
	}
	if !matches(commit, "rev-parse", "HEAD") {
		if mounted || !identityOK() || !matches(commit, "rev-parse", "refs/remotes/origin/"+branch+"^{commit}") || !matches("", "merge-base", "--is-ancestor", "HEAD", commit) {
			return errRestoreDrift
		}
		if project == "" && !matches("", "diff-tree", "--no-commit-id", "--name-only", "-r", "HEAD", commit, "--", MigratingInPinFile, MountedMarkerFile) {
			if err := retireMarkersAndAdvance(dir, metadata, commit, clean(), runAt, check, func() error { return verify(ctx) }); err != nil {
				return err
			}
		} else {
			if !clean() {
				return errRestoreDrift
			}
			if err := check(); err != nil {
				return err
			}
			if _, err := run("checkout", "--no-overwrite-ignore", "-B", branch, commit); err != nil {
				return errRestoreDrift
			}
			if err := verify(ctx); err != nil {
				return err
			}
		}
		if !matches(commit, "rev-parse", "HEAD") {
			return errRestoreDrift
		}
	}
	if !clean() {
		return errRestoreDrift
	}
	tree, err := run("ls-tree", commit, "--", ".files/manifest.json")
	if err != nil || tree == "" {
		return err
	}
	match := restoreManifestEntry.FindStringSubmatch(tree)
	if match == nil || l.Broker == nil || l.Broker.Base == nil {
		return errRestoreScope
	}
	sizeText, err := run("cat-file", "-s", match[1])
	size, e := strconv.Atoi(sizeText)
	if err != nil || e != nil || size < 0 || size > 10<<20 {
		return errRestoreScope
	}
	contents, err := run("cat-file", "blob", match[1])
	if err != nil {
		return err
	}
	if err := octoproject.VerifyPinnedBlobs(ctx, l.Broker.Base, l.Broker.HTTPClient, slug, project, contents); err != nil {
		return err
	}
	if !clean() || !matches(commit, "rev-parse", "HEAD") {
		return errRestoreDrift
	}
	return nil
}

// A normal checkout removes tracked paths even when they are skip-worktree.
// Build a marker-free comparison tree in a temporary index. The two-tree
// update then sees no change to the live paths, while retaining Git's
// conflict checks for every other path. Retire only the index entries.
func retireMarkersAndAdvance(dir, metadata, commit string, clean bool, runAt func(string, ...string) (string, error), check func() error, verify func() error) error {
	run := func(args ...string) (string, error) { return runAt("", args...) }
	head, err := run("rev-parse", "HEAD")
	if err != nil {
		return errRestoreDrift
	}
	markers := func(ref string) ([]string, error) {
		s, err := run("ls-tree", "-z", ref, "--", MigratingInPinFile, MountedMarkerFile)
		if err != nil {
			return nil, err
		}
		return workspacegit.EmptyRuntimeMarkers(s, MountedMarkerFile, MigratingInPinFile)
	}
	prior, err := markers(head)
	if err != nil {
		return errRestoreDrift
	}
	indexEntries, err := run("ls-files", "--stage", "-z", "--", MigratingInPinFile, MountedMarkerFile)
	if err != nil {
		return errRestoreDrift
	}
	tracked, err := workspacegit.EmptyRuntimeMarkers(indexEntries, MountedMarkerFile, MigratingInPinFile)
	if err != nil {
		return errRestoreDrift
	}
	next, err := markers(commit)
	if err != nil || len(next) >= len(prior) {
		return errRestoreDrift
	}
	for _, name := range next {
		if !slices.Contains(prior, name) {
			return errRestoreDrift
		}
	}
	beforeRemoval := slices.Equal(prior, tracked)
	if !beforeRemoval && (clean || !slices.Equal(next, tracked)) {
		return errRestoreDrift
	}
	removed := slices.DeleteFunc(prior, func(name string) bool { return slices.Contains(next, name) })
	root, err := run("ls-tree", commit, "--", ".system")
	if err != nil || root != "" && !strings.HasPrefix(root, "040000 tree ") {
		return errRestoreDrift
	}
	if st, e := os.Lstat(filepath.Join(dir, ".system")); !os.IsNotExist(e) && (e != nil || !st.IsDir()) {
		return errRestoreDrift
	}
	for _, name := range removed {
		if st, e := os.Lstat(filepath.Join(dir, name)); !os.IsNotExist(e) && (e != nil || !st.Mode().IsRegular() || st.Size() != 0) {
			return errRestoreDrift
		}
	}
	// A stop after read-tree or after the index-only removal leaves HEAD
	// behind. Resume only our own transition, with no worktree updates.
	receipt := metadata + ".octogee-retiring"
	expected := head + " " + commit + "\n"
	remove := append([]string{"update-index", "--force-remove", "--"}, removed...)
	if clean {
		temp, err := os.MkdirTemp(filepath.Dir(metadata), ".octogee-comparison-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(temp)
		index := filepath.Join(temp, "index")

		if _, err := runAt(index, "read-tree", head); err != nil {
			return errRestoreDrift
		}
		if _, err := runAt(index, remove...); err != nil {
			return errRestoreDrift
		}
		base, err := runAt(index, "write-tree")
		if err != nil {
			return errRestoreDrift
		}
		if err := check(); err != nil {
			return err
		}
		// checkout-index leaves the stat cache empty. Our read-only status
		// checks do not refresh it, so a clean edit could fail read-tree.
		if _, err := run("update-index", "--ignore-submodules", "--refresh"); err != nil {
			return errRestoreDrift
		}
		if err := atomicfile.ReplaceFileAtomically(receipt, []byte(expected), 0400); err != nil {
			return err
		}
		if _, err := run("read-tree", "-m", "-u", base, commit); err != nil {
			return errRestoreDrift
		}
		if verify != nil {
			if err := verify(); err != nil {
				return err
			}
		}
	} else if data, err := os.ReadFile(receipt); err != nil || string(data) != expected {
		return errRestoreDrift
	}
	// Only marker removal may remain staged differently from the target.
	if _, err := run("diff", "--cached", "--quiet", "--ignore-submodules=none", commit, "--", ".", ":(exclude)"+MigratingInPinFile, ":(exclude)"+MountedMarkerFile); err != nil {
		return errRestoreDrift
	}
	if _, err := run("diff", "--quiet", "--ignore-submodules=dirty"); err != nil {
		return errRestoreDrift
	}
	if err := check(); err != nil {
		return err
	}
	if beforeRemoval {
		if _, err := run(remove...); err != nil {
			return errRestoreDrift
		}
	}
	if _, err := run("diff", "--cached", "--quiet", "--ignore-submodules=none", commit); err != nil {
		return errRestoreDrift
	}
	if _, err := run("update-ref", "HEAD", commit, head); err != nil {
		return errRestoreDrift
	}

	_ = os.Remove(receipt)
	return nil
}

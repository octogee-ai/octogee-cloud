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
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/giteabroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/octoproject"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/workspacegit"
)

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
	check := func() error {
		if slices.Contains(l.Runtime.MountedUsers(), snap.Slug) != mounted {
			return errRestoreDrift
		}
		return assertCurrent()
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
	for _, repo := range slices.Sorted(maps.Keys(projects)) {
		if err := check(); err != nil {
			return err
		}
		if err := l.restoreCheckout(ctx, snap.Slug, projects[repo], repo, commits[repo], mounted, check); err != nil {
			return err
		}
	}
	return check()
}

func (l *LifecycleService) restoreCheckout(ctx context.Context, slug, project, repo, commit string, mounted bool, check func() error) error {
	dir := filepath.Join(l.CustomersDir, slug)
	if project != "" {
		dir = filepath.Join(dir, "projects", project)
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
		untracked, err := guard.VerifyAndRepairIndex(ctx, env)
		for _, path := range untracked {
			l.Log(fmt.Sprintf("[restore] removed nested repository %s from the index of %s", path, dir))
		}
		return err
	}
	if err := verify(ctx); err != nil {
		return err
	}
	run := func(args ...string) (string, error) {
		bounded, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		if err := verify(bounded); err != nil {
			return "", err
		}
		cmd := exec.CommandContext(bounded, "git", append([]string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "core.symlinks=false", "--git-dir=" + metadata, "--work-tree=" + dir}, args...)...)
		cmd.Dir = dir
		cmd.Env = env
		out, err := cmd.Output()
		return strings.TrimSpace(string(out)), err
	}
	matches := func(expect string, args ...string) bool { s, e := run(args...); return e == nil && s == expect }
	clean := func() bool {
		return matches(remote, "remote", "get-url", "origin") && matches(branch, "symbolic-ref", "--short", "HEAD") && matches("", "status", "--porcelain", "--untracked-files=no", "--ignore-submodules=all")
	}
	if !clean() {
		return errRestoreDrift
	}
	if !matches(commit, "rev-parse", "HEAD") {
		if mounted || !matches(commit, "rev-parse", "refs/remotes/origin/"+branch+"^{commit}") || !matches("", "merge-base", "--is-ancestor", "HEAD", commit) {
			return errRestoreDrift
		}
		// A fast-forward must not add, remove or replace a live runtime
		// marker. Only a fresh workspace checkout isolates legacy entries.
		if project == "" && !matches("", "diff-tree", "--no-commit-id", "--name-only", "-r", "HEAD", commit, "--", MigratingInPinFile, MountedMarkerFile) {
			return errRestoreDrift
		}
		if err := check(); err != nil {
			return err
		}
		if _, err := run("checkout", "--no-overwrite-ignore", "-B", branch, commit); err != nil || !clean() || !matches(commit, "rev-parse", "HEAD") {
			return errRestoreDrift
		}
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

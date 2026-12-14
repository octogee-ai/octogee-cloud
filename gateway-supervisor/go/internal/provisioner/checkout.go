package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/giteabroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/octoproject"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

var checkoutName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
var checkpointRepo = regexp.MustCompile(`^github_checkpoint_([0-9a-f]{32})$`)

func checkoutDirectory(dir string) error {
	if err := os.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return errors.New("checkout path is not a directory")
	}
	return nil
}

func (l *LifecycleService) metadataPath(slug, project string) string {
	root := filepath.Join(l.OpenClawDir, "git-metadata", slug)
	if project == "" {
		return filepath.Join(root, "workspace.git")
	}
	return filepath.Join(root, "projects", project+".git")
}

func checkoutMetadata(dir, target string) (bool, error) {
	local := filepath.Join(dir, ".git")
	meta, err := os.Lstat(local)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if meta.IsDir() {
		return true, nil
	}
	if !meta.Mode().IsRegular() || meta.Size() > 4096 {
		return false, errors.New("invalid repository pointer")
	}
	p, err := os.ReadFile(local)
	if err != nil || string(p) != "gitdir: "+target+"\n" {
		return false, errors.New("repository pointer changed")
	}
	if info, err := os.Lstat(target); err != nil || !info.IsDir() {
		return false, errors.New("repository metadata missing")
	}
	return true, nil
}

func (l *LifecycleService) hasWorkspaceGitDir(slug string) bool {
	ok, _ := checkoutMetadata(filepath.Join(l.CustomersDir, slug), l.metadataPath(slug, ""))
	return ok
}

// A valid Git pointer alone does not prove the user's workspace has
// the correct origin. Use the same check before and after a handoff.
func (l *LifecycleService) hasCanonicalWorkspace(ctx context.Context, slug string) bool {
	if l.LookupEnv == nil {
		return false
	}
	want, err := giteabroker.GiteaHTTPRemoteURL(l.LookupEnv, giteabroker.WorkspaceGiteaOrg(slug), giteabroker.WorkspaceRepo)
	return err == nil && l.canonicalCheckout(ctx, slug, "", "gitea:"+giteabroker.WorkspaceRepo, want)
}

var githubOwner = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)
var githubRepo = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)

// A private coach can work from the project checkout only on its Builder,
// and only when both the source receipt and the actual remote match.
func (l *LifecycleService) githubCheckoutReady(ctx context.Context, snap *BrokerUserSnapshot, project string) bool {
	if !l.Isolated || snap == nil || !identity.IsValidUsername(snap.Slug) || !identity.IsValidProjectID(project) || snap.ProjectCheckoutScope != "workspace-and-projects" {
		return false
	}
	for _, p := range snap.Projects {
		if p.ProjectSlug != project {
			continue
		}
		s := p.RepoSource
		if s == nil || s.Provider != "github" || p.CheckoutEnabled != nil && !*p.CheckoutEnabled {
			return false
		}
		if s.WorkingCopy != nil && s.WorkingCopy.Ready {
			if !checkpointRepo.MatchString(p.GiteaRepoName) || l.LookupEnv == nil {
				return false
			}
			source := "gitea:" + p.GiteaRepoName
			if p.GiteaRepoID != nil {
				if *p.GiteaRepoID <= 0 || *p.GiteaRepoID >= 1<<53 {
					return false
				}
				source += fmt.Sprintf("@%d", *p.GiteaRepoID)
			}
			want, err := giteabroker.GiteaHTTPRemoteURL(l.LookupEnv, giteabroker.WorkspaceGiteaOrg(snap.Slug), p.GiteaRepoName)
			return err == nil && l.canonicalCheckout(ctx, snap.Slug, project, source, want)
		}
		if !githubOwner.MatchString(s.Owner) || !githubRepo.MatchString(s.Repo) {
			return false
		}
		ref := s.Owner + "/" + s.Repo
		return l.canonicalCheckout(ctx, snap.Slug, project, "github:"+ref, "https://github.com/"+ref+".git")
	}
	return false
}

func (l *LifecycleService) canonicalCheckout(ctx context.Context, slug, project, source, want string) bool {
	meta := l.metadataPath(slug, project)
	dir := filepath.Join(l.CustomersDir, slug)
	if project != "" {
		dir = filepath.Join(dir, "projects", project)
	}
	pointer := filepath.Join(dir, ".git")
	receipt, config := meta+".octogee-trusted-v3", filepath.Join(meta, "config")
	for _, file := range []string{pointer, receipt, config} {
		if err := runtimerestore.AssertUserStorePath(l.OpenClawDir, file); err != nil {
			return false
		}
		if info, err := os.Lstat(file); err != nil || !info.Mode().IsRegular() || info.Size() > 65536 {
			return false
		}
	}
	if ok, err := checkoutMetadata(dir, meta); err != nil || !ok {
		return false
	}
	data, err := os.ReadFile(receipt)
	if err != nil || string(data) != "octogee-customer-git-v3\n"+source+"\n" {
		return false
	}
	bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(bounded, "git", "config", "--file", config, "--no-includes", "--get-all", "remote.origin.url")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0"}
	out, err := cmd.Output()
	return err == nil && strings.TrimSpace(string(out)) == want
}

func (l *LifecycleService) ensureWorkspaceRepo(ctx context.Context, snap *BrokerUserSnapshot) error {
	_, err := l.ensureWorkspaceCheckouts(ctx, snap)
	return err
}

func (l *LifecycleService) attachConfiguredUserCheckouts(ctx context.Context, snap *BrokerUserSnapshot) error {
	pending, err := l.ensureWorkspaceCheckouts(ctx, snap)
	if err != nil || len(pending) == 0 {
		return err
	}
	if l.LookupEnv != nil && l.LookupEnv("OCTOGEE_PROJECTS_MOUNT") != "" {
		return fmt.Errorf("User project restoration is incomplete: %s", strings.Join(pending, ", "))
	}
	l.Log(fmt.Sprintf("[surge-handoff] configured user project checkouts still pending for %s; the reconcile loop converges them: %s", snap.Slug, strings.Join(pending, ", ")))
	return nil
}

func (l *LifecycleService) ensureWorkspaceCheckouts(ctx context.Context, snap *BrokerUserSnapshot) ([]string, error) {
	slug := snap.Slug
	if !identity.IsValidUsername(slug) {
		return nil, errors.New("invalid workspace slug")
	}
	if err := checkoutDirectory(l.CustomersDir); err != nil {
		return nil, err
	}
	dir := filepath.Join(l.CustomersDir, slug)
	if err := checkoutDirectory(dir); err != nil {
		return nil, err
	}
	if err := l.ensureCheckout(ctx, slug, dir, BrokerProjectRestore{GiteaRepoName: giteabroker.WorkspaceRepo}); err != nil {
		return nil, fmt.Errorf("workspace checkout: %w", err)
	}
	for _, sub := range []string{"projects", "ideas", ".system"} {
		if err := checkoutDirectory(filepath.Join(dir, sub)); err != nil {
			return nil, err
		}
	}
	if snap.ProjectCheckoutScope != "workspace-and-projects" {
		return nil, nil
	}
	var pending []string
	for _, p := range snap.Projects {
		if p.CheckoutEnabled != nil && !*p.CheckoutEnabled || p.ProvisioningState != "" && p.ProvisioningState != "active" {
			continue
		}
		if p.GiteaRepoName == "" && (p.RepoSource == nil || p.RepoSource.Provider != "github") {
			l.Log(fmt.Sprintf("[restore:%s/%s] ✖ project checkout skipped — no Gitea repo and no GitHub repoSource", slug, p.ProjectSlug))
			pending = append(pending, p.ProjectSlug)
			continue
		}
		if !identity.IsValidProjectID(p.ProjectSlug) {
			return nil, errors.New("invalid project slug")
		}
		dest := filepath.Join(dir, "projects", p.ProjectSlug)
		if err := l.ensureCheckout(ctx, slug, dest, p); err != nil {
			return nil, fmt.Errorf("project %s checkout: %w", p.ProjectSlug, err)
		}
		if l.Isolated {
			if l.Broker == nil {
				return nil, errors.New("project assets broker unavailable")
			}
			if err := octoproject.PrepareAssets(ctx, l.Broker.Base, l.Broker.HTTPClient, l.CustomersDir, slug, p.ProjectSlug, checkpointRepo.MatchString(p.GiteaRepoName)); err != nil {
				return nil, fmt.Errorf("project %s assets: %w", p.ProjectSlug, err)
			}
		}
	}
	slices.Sort(pending)
	return pending, nil
}

func (l *LifecycleService) ensureCheckout(ctx context.Context, slug, dir string, p BrokerProjectRestore) error {
	target := l.metadataPath(slug, p.ProjectSlug)
	repo := p.GiteaRepoName
	github := p.RepoSource != nil && p.RepoSource.Provider == "github"
	checkpoint := checkpointRepo.FindStringSubmatch(repo)
	source := "gitea:" + repo
	if p.GiteaRepoID != nil {
		if *p.GiteaRepoID <= 0 {
			return errors.New("invalid Gitea repository id")
		}
		source += fmt.Sprintf("@%d", *p.GiteaRepoID)
	}
	if github && p.RepoSource.WorkingCopy != nil && p.RepoSource.WorkingCopy.Ready && checkpoint == nil {
		return errors.New("missing checkpoint repository")
	}
	if github && checkpoint == nil {
		source = "github:" + p.RepoSource.Owner + "/" + p.RepoSource.Repo
	}
	receipt := []byte("octogee-customer-git-v3\n" + source + "\n")
	if info, err := os.Lstat(dir); err == nil && !info.IsDir() {
		return errors.New("invalid checkout directory")
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	if ok, err := checkoutMetadata(dir, target); err != nil {
		return err
	} else if ok {
		if info, _ := os.Lstat(filepath.Join(dir, ".git")); info != nil && info.Mode().IsRegular() {
			data, err := os.ReadFile(target + ".octogee-trusted-v3")
			if err != nil || string(data) != string(receipt) {
				return errors.New("checkout source mismatch")
			}
		}
		return nil
	}
	if github && checkpoint == nil {
		if !l.Isolated || l.BuilderSlug != slug {
			return errors.New("GitHub checkout requires the configured owner")
		}
		return l.cloneGithub(ctx, slug, p.ProjectSlug, dir)
	}
	if checkpoint == nil && !checkoutName.MatchString(repo) {
		return errors.New("invalid Gitea repository")
	}
	if l.Gitea == nil {
		return errors.New("Gitea broker unavailable")
	}
	token, err := l.Gitea.EnsureHTTPToken(ctx, slug, giteabroker.EnsureTokenOptions{})
	if err != nil {
		return err
	}
	origin, err := giteabroker.GiteaHTTPOrigin(l.LookupEnv)
	if err != nil || origin != token.RemoteBaseURL {
		return errors.New("Gitea origin mismatch")
	}
	remote, err := giteabroker.GiteaHTTPRemoteURL(l.LookupEnv, giteabroker.WorkspaceGiteaOrg(slug), repo)
	if err != nil {
		return err
	}
	if err := checkoutDirectory(dir); err != nil {
		return err
	}
	root := filepath.Join(l.OpenClawDir, "git-metadata")
	for _, path := range []string{root, filepath.Join(root, slug), filepath.Dir(target)} {
		if err := checkoutDirectory(path); err != nil {
			return err
		}
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		return errors.New("repository metadata already exists without a pointer")
	}
	stage, err := os.MkdirTemp(dir, ".octogee-clone-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	metaRoot, err := os.MkdirTemp(filepath.Dir(target), ".octogee-meta-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(metaRoot)
	meta := filepath.Join(metaRoot, "repo.git")
	branch := "main"
	args := []string{"-c", "core.symlinks=false", "clone", "--separate-git-dir=" + meta}
	if checkpoint != nil {
		branch = "octogee-" + checkpoint[1]
		args = append(args, "--branch", branch)
	}
	bounded, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(bounded, "git", append(args, "--", remote, stage)...)
	cmd.Env = sysconfig.GiteaGitEnvironment(l.LookupEnv, token)
	cmd.Dir = filepath.Dir(dir)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("clone failed: %w", err)
	}
	limit := int64(256 << 20)
	if max, err := strconv.ParseInt(l.LookupEnv("OCTOGEE_WORKSPACE_REPO_MAX_BYTES"), 10, 64); err == nil && max > 0 {
		limit = max
	}
	if err := checkCheckoutSize(limit, stage, meta); err != nil {
		return err
	}
	cfg := fmt.Sprintf("[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = false\n\tlogallrefupdates = true\n\tsymlinks = false\n[user]\n\temail = %s@octogee.com\n\tname = Octo (%s)\n[remote \"origin\"]\n\turl = %s\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n[branch \"%s\"]\n\tremote = origin\n\tmerge = refs/heads/%s\n", slug, slug, remote, branch, branch)
	if err := atomicfile.ReplaceFileAtomically(filepath.Join(meta, "config"), []byte(cfg), 0600); err != nil {
		return err
	}
	if checkpoint != nil {
		if err := os.WriteFile(filepath.Join(meta, "octogee-checkpoint-branch"), []byte(branch+"\n"), 0400); err != nil {
			return err
		}
	}
	entries, err := os.ReadDir(stage)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if _, err := os.Lstat(filepath.Join(dir, entry.Name())); !os.IsNotExist(err) {
			return fmt.Errorf("would overwrite local checkout entry %q", entry.Name())
		}
	}
	if err := os.Rename(meta, target); err != nil {
		return err
	}
	if err := atomicfile.ReplaceFileAtomically(target+".octogee-trusted-v3", receipt, 0400); err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == ".git" {
			continue
		}
		if err := os.Rename(filepath.Join(stage, entry.Name()), filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return atomicfile.ReplaceFileAtomically(filepath.Join(dir, ".git"), []byte("gitdir: "+target+"\n"), 0444)
}

func checkCheckoutSize(limit int64, roots ...string) error {
	for _, root := range roots {
		err := filepath.WalkDir(root, func(_ string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				return nil
			}
			meta, err := entry.Info()
			if err != nil {
				return err
			}
			limit -= meta.Size()
			if limit < 0 {
				return errors.New("checkout size limit exceeded")
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (l *LifecycleService) cloneGithub(ctx context.Context, slug, project, dir string) error {
	base := strings.TrimRight(l.LookupEnv("GATEWAY_EDGE_INTERNAL_URL"), "/")
	if base == "" {
		base = giteabroker.DefaultEdgeBrokerURL
	}
	payload, _ := json.Marshal(map[string]string{"builderSlug": slug, "projectSlug": project})
	resp, err := fleetbroker.InternalFetch(ctx, fleetbroker.FetchOptions{Method: http.MethodPost, URL: base + "/internal/connectors/github/clone", Headers: map[string]string{"content-type": "application/json"}, Body: payload, LookupEnv: l.LookupEnv, Timeout: 5 * time.Minute, DisallowRedirects: true})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("GitHub clone broker returned %d", resp.StatusCode)
	}
	ok, err := checkoutMetadata(dir, l.metadataPath(slug, project))
	if err != nil || !ok {
		return errors.New("GitHub checkout not present after clone")
	}
	return nil
}

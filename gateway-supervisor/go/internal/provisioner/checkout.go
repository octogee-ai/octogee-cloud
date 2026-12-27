package provisioner

import (
	"cmp"
	"context"
	"crypto/rand"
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
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/giteabroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/octoproject"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/workspacegit"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/workspacelease"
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
	return originURL(ctx, config) == want
}

func originURL(ctx context.Context, config string) string {
	if info, err := os.Lstat(config); err != nil || !info.Mode().IsRegular() || info.Size() > 65536 {
		return ""
	}
	bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(bounded, "git", "config", "--file", config, "--no-includes", "--get-all", "remote.origin.url")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0"}
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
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
	type projectWork struct {
		project BrokerProjectRestore
		skipped bool
	}
	var eligible []projectWork
	var runnableIndices []int
	for _, p := range snap.Projects {
		if p.CheckoutEnabled != nil && !*p.CheckoutEnabled || p.ProvisioningState != "" && p.ProvisioningState != "active" {
			continue
		}
		idx := len(eligible)
		if p.GiteaRepoName == "" && (p.RepoSource == nil || p.RepoSource.Provider != "github") {
			eligible = append(eligible, projectWork{project: p, skipped: true})
			continue
		}
		eligible = append(eligible, projectWork{project: p})
		runnableIndices = append(runnableIndices, idx)
	}
	if len(eligible) == 0 {
		return nil, nil
	}
	errs := make([]error, len(eligible))
	var logMu sync.Mutex
	logFn := func(line string) {
		if l.Log == nil {
			return
		}
		logMu.Lock()
		defer logMu.Unlock()
		l.Log(line)
	}
	if len(runnableIndices) == 1 {
		idx := runnableIndices[0]
		if err := l.ensureProjectCheckoutWithLog(ctx, slug, dir, eligible[idx].project, logFn); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			errs[idx] = err
		}
	} else if len(runnableIndices) > 1 {
		workCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		jobs := make(chan int, len(runnableIndices))
		for _, idx := range runnableIndices {
			jobs <- idx
		}
		close(jobs)
		workers := min(len(runnableIndices), workspaceGitConcurrency)
		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				for idx := range jobs {
					if workCtx.Err() != nil {
						return
					}
					if err := l.ensureProjectCheckoutWithLog(workCtx, slug, dir, eligible[idx].project, logFn); err != nil {
						if ctx.Err() != nil {
							cancel()
							return
						}
						errs[idx] = err
					}
				}
			}()
		}
		wg.Wait()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	var pending []string
	for i, item := range eligible {
		if item.skipped {
			logFn(fmt.Sprintf("[restore:%s/%s] ✖ project checkout skipped — no Gitea repo and no GitHub repoSource", slug, item.project.ProjectSlug))
			pending = append(pending, item.project.ProjectSlug)
			continue
		}
		if errs[i] != nil {
			logFn(fmt.Sprintf("[restore:%s/%s] ⚠ project clone failed (non-fatal): %v", slug, item.project.ProjectSlug, errs[i]))
			pending = append(pending, item.project.ProjectSlug)
		}
	}
	slices.Sort(pending)
	return pending, nil
}

func (l *LifecycleService) ensureProjectCheckout(ctx context.Context, slug, dir string, p BrokerProjectRestore) error {
	return l.ensureProjectCheckoutWithLog(ctx, slug, dir, p, l.Log)
}

func (l *LifecycleService) ensureProjectCheckoutWithLog(ctx context.Context, slug, dir string, p BrokerProjectRestore, logFn func(string)) error {
	if !identity.IsValidProjectID(p.ProjectSlug) {
		return errors.New("invalid project slug")
	}
	if err := l.ensureCheckoutWithLog(ctx, slug, filepath.Join(dir, "projects", p.ProjectSlug), p, logFn); err != nil {
		return fmt.Errorf("checkout: %w", err)
	}
	if !l.Isolated {
		return nil
	}
	if l.Broker == nil {
		return errors.New("project assets broker unavailable")
	}
	if err := octoproject.PrepareAssets(ctx, l.Broker.Base, l.Broker.HTTPClient, l.CustomersDir, slug, p.ProjectSlug, checkpointRepo.MatchString(p.GiteaRepoName)); err != nil {
		return fmt.Errorf("assets: %w", err)
	}
	return nil
}

var errProjectClonesPending = errors.New("project checkouts pending")

type pendingProjectClonesError struct {
	projects []string
}

func (e *pendingProjectClonesError) Error() string {
	return errProjectClonesPending.Error() + ": " + strings.Join(e.projects, ", ")
}

func (e *pendingProjectClonesError) Unwrap() error {
	return errProjectClonesPending
}

func (l *LifecycleService) settlePendingProjectClones(slug, desiredFP string, pending *pendingProjectClonesError) error {
	l.mu.Lock()
	attempts := 1
	if prior := l.cloneRetry[slug]; prior != nil {
		attempts = prior.Attempts + 1
	}
	l.cloneRetry[slug] = &CloneRetryState{
		Attempts:    attempts,
		NextAtMs:    time.Now().Add(CloneRetryDelay(attempts)).UnixMilli(),
		Fingerprint: desiredFP,
	}
	l.mu.Unlock()
	return fmt.Errorf("project checkout still absent after %d converge(s): %s", attempts, strings.Join(pending.projects, ", "))
}

const (
	trustReceiptSuffix  = ".octogee-trusted-v3"
	refreshMarkerSuffix = ".octogee-refresh-required"
)

var errCheckoutSourceChanged = errors.New("checkout source changed")

var errCheckoutNotAdopted = errors.New("GitHub checkout not adopted")

var errUnadoptable = errors.New("checkout metadata cannot be adopted")
var trustReceipt = regexp.MustCompile(`^octogee-customer-git-v3\n(?:gitea|github):[^\n]+\n$`)

func readCheckoutFile(path string) string {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 {
		return ""
	}
	data, _ := os.ReadFile(path)
	return string(data)
}

func (l *LifecycleService) quarantineGitEntry(slug, target, path string) error {
	if _, err := os.Lstat(path); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	root := filepath.Join(l.OpenClawDir, "git-metadata-quarantine")
	for _, d := range []string{root, filepath.Join(root, slug)} {
		if err := checkoutDirectory(d); err != nil {
			return err
		}
	}
	dest := filepath.Join(root, slug, filepath.Base(target)+"-"+rand.Text())
	if err := os.Rename(path, dest); err != nil {
		return err
	}
	info, err := os.Lstat(dest)
	switch {
	case err != nil:
		return err
	case info.Mode()&fs.ModeSymlink != 0:
		return nil
	case !info.IsDir():
		return os.Chmod(dest, 0600)
	}
	if err := os.Chmod(dest, 0700); err != nil {
		return err
	}
	tree, err := os.OpenRoot(dest)
	if err != nil {
		return err
	}
	defer tree.Close()
	return fs.WalkDir(tree.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		mode := os.FileMode(0600)
		if entry.IsDir() {
			mode = 0700
		}
		if err := tree.Chmod(path, mode); err != nil {
			if now, lerr := tree.Lstat(path); errors.Is(lerr, fs.ErrNotExist) || lerr == nil && now.Mode()&fs.ModeSymlink != 0 {
				return nil
			}
			return err
		}
		return nil
	})
}

func (l *LifecycleService) setCheckoutAside(slug, project, dir, reason string) error {
	return l.setCheckoutAsideWithLog(slug, project, dir, reason, l.Log)
}

func (l *LifecycleService) setCheckoutAsideWithLog(slug, project, dir, reason string, logFn func(string)) error {
	if _, err := os.Lstat(dir); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	root := filepath.Join(l.OpenClawDir, "git-worktree-quarantine")
	for _, d := range []string{root, filepath.Join(root, slug)} {
		if err := checkoutDirectory(d); err != nil {
			return err
		}
	}
	dest := filepath.Join(root, slug, project+"-"+rand.Text())
	if err := os.Rename(dir, dest); err != nil {
		return err
	}
	if logFn != nil {
		logFn(fmt.Sprintf("⚠ [git] %s; set aside at %s", reason, dest))
	}
	return nil
}

func (l *LifecycleService) ensureCheckout(ctx context.Context, slug, dir string, p BrokerProjectRestore) error {
	return l.ensureCheckoutWithLog(ctx, slug, dir, p, l.Log)
}

func (l *LifecycleService) ensureCheckoutWithLog(ctx context.Context, slug, dir string, p BrokerProjectRestore, logFn func(string)) error {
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
	receipt := "octogee-customer-git-v3\n" + source + "\n"
	if info, err := os.Lstat(dir); err == nil && !info.IsDir() {
		return errors.New("invalid checkout directory")
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	pointer, receiptPath, marker := filepath.Join(dir, ".git"), target+trustReceiptSuffix, target+refreshMarkerSuffix
	switchFrom := ""
	if info, err := os.Lstat(target); err == nil && info.IsDir() {
		current := readCheckoutFile(receiptPath)
		if current == receipt {
			if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
				return err
			}
			if readCheckoutFile(pointer) == "gitdir: "+target+"\n" {
				return nil
			}
			if err := l.quarantineGitEntry(slug, target, pointer); err != nil {
				return err
			}
			return atomicfile.ReplaceFileAtomically(pointer, []byte("gitdir: "+target+"\n"), 0444)
		}
		if p.ProjectSlug != "" && trustReceipt.MatchString(current) {
			switchFrom = strings.Split(current, "\n")[1]
		}
	}
	if github && checkpoint == nil {
		remote := "https://github.com/" + p.RepoSource.Owner + "/" + p.RepoSource.Repo + ".git"
		reason := ""
		if switchFrom != "" {
			reason = fmt.Sprintf("%s/%s: checkout source changed from %s", slug, p.ProjectSlug, switchFrom)
		} else if info, err := os.Lstat(pointer); err == nil && info.IsDir() {
			err := l.adoptGithubCheckout(slug, dir, target, remote, []byte(receipt))
			if !errors.Is(err, errUnadoptable) {
				return err
			}
			reason = fmt.Sprintf("%s/%s: %v", slug, p.ProjectSlug, err)
		}
		if reason != "" {
			if err := l.switchGithubCheckout(ctx, slug, p.ProjectSlug, dir, target, remote, []byte(receipt), reason, logFn); err != nil {
				return fmt.Errorf("%w: %s: %v", errCheckoutSourceChanged, reason, err)
			}
			if logFn != nil {
				logFn(fmt.Sprintf("[git] Switched %s/%s to %s", slug, p.ProjectSlug, source))
			}
			return nil
		}
	}
	var token *giteabroker.HTTPToken
	var remote string
	if github && checkpoint == nil {
		if !l.Isolated || l.BuilderSlug != slug {
			return errors.New("GitHub checkout requires the configured owner")
		}
		remote = "https://github.com/" + p.RepoSource.Owner + "/" + p.RepoSource.Repo + ".git"
	} else {
		if checkpoint == nil && !checkoutName.MatchString(repo) {
			return errors.New("invalid Gitea repository")
		}
		if l.Gitea == nil {
			return errors.New("Gitea broker unavailable")
		}
		var err error
		if token, err = l.Gitea.EnsureHTTPToken(ctx, slug, giteabroker.EnsureTokenOptions{}); err != nil {
			return err
		}
		origin, err := giteabroker.GiteaHTTPOrigin(l.LookupEnv)
		if err != nil || origin != token.RemoteBaseURL {
			return errors.New("Gitea origin mismatch")
		}
		if remote, err = giteabroker.GiteaHTTPRemoteURL(l.LookupEnv, giteabroker.WorkspaceGiteaOrg(slug), repo); err != nil {
			return err
		}
	}
	if err := l.metadataDirectories(slug, target); err != nil {
		return err
	}
	if switchFrom != "" {
		if err := l.switchCheckout(ctx, slug, p.ProjectSlug, dir, target, remote, []byte(receipt), checkpoint, token); err != nil {
			return fmt.Errorf("%w from %s: %v", errCheckoutSourceChanged, switchFrom, err)
		}
		if logFn != nil {
			logFn(fmt.Sprintf("[git] Switched %s/%s to %s", slug, p.ProjectSlug, source))
		}
		return nil
	}
	heal := false
	for _, path := range []string{marker, target, receiptPath, pointer} {
		if _, err := os.Lstat(path); err == nil {
			heal = true
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	if heal && p.ProjectSlug != "" {
		reason := ""
		if info, err := os.Lstat(target); err == nil && info.IsDir() {
			if originURL(ctx, filepath.Join(target, "config")) != remote {
				reason = fmt.Sprintf("%s/%s: checkout metadata does not name its canonical source", slug, p.ProjectSlug)
			}
		} else if _, err := os.Lstat(marker); os.IsNotExist(err) {
			if p.GiteaRepoID != nil {
				reason = fmt.Sprintf("PROJECT_REPOSITORY_REPLACED %s/%s: checkout metadata is missing, project repository is %d", slug, p.ProjectSlug, *p.GiteaRepoID)
			} else if info, err := os.Lstat(pointer); err == nil && info.IsDir() {
				reason = fmt.Sprintf("%s/%s: checkout metadata is missing and the checkout carries its own .git", slug, p.ProjectSlug)
			}
		}
		if reason != "" {
			if err := l.setCheckoutAsideWithLog(slug, p.ProjectSlug, dir, reason, logFn); err != nil {
				return err
			}
		}
	}
	if heal {
		if err := atomicfile.ReplaceFileAtomically(marker, []byte("octogee-customer-git-v3\n"), 0400); err != nil {
			return err
		}
		for _, path := range []string{target, receiptPath, pointer} {
			if err := l.quarantineGitEntry(slug, target, path); err != nil {
				return err
			}
		}
	}
	if github && checkpoint == nil {
		if err := l.cloneAndAdoptGithub(ctx, slug, p.ProjectSlug, dir, target, remote, []byte(receipt), logFn); err != nil {
			return err
		}
	} else if err := l.cloneGitea(ctx, slug, dir, target, remote, []byte(receipt), checkpoint, token, heal); err != nil {
		return err
	}
	if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (l *LifecycleService) metadataDirectories(slug, target string) error {
	root := filepath.Join(l.OpenClawDir, "git-metadata")
	for _, path := range []string{root, filepath.Join(root, slug), filepath.Dir(target)} {
		if err := checkoutDirectory(path); err != nil {
			return err
		}
	}
	return nil
}

func checkoutConfig(slug, remote, branch string) []byte {
	return []byte(fmt.Sprintf("[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = false\n\tlogallrefupdates = true\n\tsymlinks = false\n[user]\n\temail = %s@octogee.com\n\tname = Octo (%s)\n[remote \"origin\"]\n\turl = %s\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n[branch \"%s\"]\n\tremote = origin\n\tmerge = refs/heads/%s\n", slug, slug, remote, branch, branch))
}

func cloneOrigin(config string) string {
	info, err := os.Lstat(config)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 65536 {
		return ""
	}
	data, err := os.ReadFile(config)
	if err != nil {
		return ""
	}
	section, url, urls := "", "", 0
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(strings.ToLower(line), "[include"):
			return ""
		case strings.HasPrefix(line, "["):
			section = line
		case section == `[remote "origin"]` && strings.HasPrefix(line, "url"):
			url, urls = strings.TrimPrefix(line, "url = "), urls+1
		}
	}
	if urls != 1 {
		return ""
	}
	return url
}

func (l *LifecycleService) checkoutSizeLimit() int64 {
	if max, err := strconv.ParseInt(l.LookupEnv("OCTOGEE_WORKSPACE_REPO_MAX_BYTES"), 10, 64); err == nil && max > 0 {
		return max
	}
	return 256 << 20
}

func (l *LifecycleService) adoptGithubCheckout(slug, dir, target, remote string, receipt []byte) error {
	if !l.Isolated || l.BuilderSlug != slug {
		return fmt.Errorf("%w: GitHub checkout requires the configured owner", errCheckoutNotAdopted)
	}
	lease, err := workspacelease.Acquire(dir, l.CustomersDir)
	if err != nil {
		return fmt.Errorf("%w: %v", errCheckoutNotAdopted, err)
	}
	if lease == nil {
		return fmt.Errorf("%w: project checkout is in use", errCheckoutNotAdopted)
	}
	defer lease.Release()
	err = l.adoptGithubCheckoutLeased(slug, dir, target, remote, receipt)
	if err != nil && !errors.Is(err, errUnadoptable) {
		return fmt.Errorf("%w: %v", errCheckoutNotAdopted, err)
	}
	return err
}

func (l *LifecycleService) adoptGithubCheckoutLeased(slug, dir, target, remote string, receipt []byte) error {
	local := filepath.Join(dir, ".git")
	if cloneOrigin(filepath.Join(local, "config")) != remote {
		return fmt.Errorf("%w: its .git does not name %s", errUnadoptable, remote)
	}
	if entry, err := workspacegit.UnsafeMetadataEntry(dir, local); err != nil || entry != "" {
		return fmt.Errorf("%w: its .git carries %s", errUnadoptable, cmp.Or(entry, "unreadable metadata"))
	}
	if err := checkCheckoutSize(l.checkoutSizeLimit(), local); err != nil {
		return fmt.Errorf("%w: %v", errUnadoptable, err)
	}
	if err := l.metadataDirectories(slug, target); err != nil {
		return err
	}
	for _, path := range []string{target, target + trustReceiptSuffix, filepath.Join(local, "hooks")} {
		if err := l.quarantineGitEntry(slug, target, path); err != nil {
			return err
		}
	}
	if err := os.Rename(local, target); err != nil {
		return err
	}
	if err := atomicfile.ReplaceFileAtomically(filepath.Join(target, "config"), checkoutConfig(slug, remote, "main"), 0600); err != nil {
		return err
	}
	if err := atomicfile.ReplaceFileAtomically(target+trustReceiptSuffix, receipt, 0400); err != nil {
		return err
	}
	return atomicfile.ReplaceFileAtomically(local, []byte("gitdir: "+target+"\n"), 0444)
}

func (l *LifecycleService) switchGithubCheckout(ctx context.Context, slug, project, dir, target, remote string, receipt []byte, reason string, logFn func(string)) error {
	if !l.Isolated || l.BuilderSlug != slug {
		return errors.New("GitHub checkout requires the configured owner")
	}
	lease, err := workspacelease.Acquire(dir, l.CustomersDir)
	if err != nil {
		return err
	}
	if lease == nil {
		return errors.New("project checkout is in use")
	}
	for _, path := range []string{target, target + trustReceiptSuffix, target + refreshMarkerSuffix} {
		if err == nil {
			err = l.quarantineGitEntry(slug, target, path)
		}
	}
	if err == nil {
		err = l.setCheckoutAsideWithLog(slug, project, dir, reason, logFn)
	}
	lease.Release()
	if err != nil {
		return err
	}
	return l.cloneAndAdoptGithub(ctx, slug, project, dir, target, remote, receipt, logFn)
}

func (l *LifecycleService) cloneAndAdoptGithub(ctx context.Context, slug, project, dir, target, remote string, receipt []byte, logFn func(string)) error {
	if err := l.cloneGithub(ctx, slug, project, dir); err != nil {
		return err
	}
	if info, err := os.Lstat(filepath.Join(dir, ".git")); err != nil || !info.IsDir() {
		return nil
	}
	err := l.adoptGithubCheckout(slug, dir, target, remote, receipt)
	if errors.Is(err, errUnadoptable) {
		reason := fmt.Sprintf("%s/%s: brokered clone %v", slug, project, err)
		if aside := l.setCheckoutAsideWithLog(slug, project, dir, reason, logFn); aside != nil {
			return errors.Join(fmt.Errorf("%w: %v", errCheckoutNotAdopted, err), aside)
		}
		return fmt.Errorf("%w: %v", errCheckoutNotAdopted, err)
	}
	return err
}

func (l *LifecycleService) switchCheckout(ctx context.Context, slug, project, dir, target, remote string, receipt []byte, checkpoint []string, token *giteabroker.HTTPToken) (err error) {
	state := filepath.Join(filepath.Dir(dir), ".octogee-state")
	if err := checkoutDirectory(state); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(state, project+"-switch-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	metaStage, err := os.MkdirTemp(filepath.Dir(target), ".octogee-switch-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(metaStage)
	staged := filepath.Join(metaStage, filepath.Base(target))
	if err := l.cloneGitea(ctx, slug, stage, staged, remote, receipt, checkpoint, token, false); err != nil {
		return err
	}
	lease, err := workspacelease.Acquire(dir, l.CustomersDir)
	if err != nil {
		return err
	}
	if lease == nil {
		return errors.New("project checkout is in use")
	}
	defer lease.Release()
	id := rand.Text()
	aside := filepath.Join(l.OpenClawDir, "git-worktree-quarantine", slug, project+"-"+id)
	backup := filepath.Join(l.OpenClawDir, "git-metadata-source-switch-backups", slug, project+"-"+id)
	for _, d := range []string{filepath.Dir(filepath.Dir(aside)), filepath.Dir(aside), filepath.Dir(filepath.Dir(backup)), filepath.Dir(backup), backup} {
		if err := checkoutDirectory(d); err != nil {
			return err
		}
	}
	base := filepath.Join(backup, filepath.Base(target))
	var moved [][2]string
	defer func() {
		for i := len(moved) - 1; err != nil && i >= 0; i-- {
			if rerr := os.Rename(moved[i][1], moved[i][0]); rerr != nil {
				err = errors.Join(err, rerr)
			}
		}
	}()
	for _, m := range [][2]string{
		{dir, aside},
		{target, base},
		{target + trustReceiptSuffix, base + trustReceiptSuffix},
		{target + refreshMarkerSuffix, base + refreshMarkerSuffix},
		{stage, dir},
		{staged, target},
		{staged + trustReceiptSuffix, target + trustReceiptSuffix},
	} {
		if _, err := os.Lstat(m[0]); os.IsNotExist(err) {
			continue
		}
		if err = os.Rename(m[0], m[1]); err != nil {
			return err
		}
		moved = append(moved, m)
	}
	return atomicfile.ReplaceFileAtomically(filepath.Join(dir, ".git"), []byte("gitdir: "+target+"\n"), 0444)
}

// A legacy workspace may track the supervisor's live mount and migration
// markers. Keep those paths in the clean index for the acknowledged commit,
// but never materialize them from Git. The next workspace save untracks them.
func (l *LifecycleService) populateWorkspace(ctx context.Context, stage string) error {
	git := func(args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.symlinks=false"}, args...)...)
		cmd.Dir = stage
		cmd.Env = sysconfig.GiteaGitEnvironment(l.LookupEnv, nil)
		return cmd
	}
	if err := git("rev-parse", "--verify", "--quiet", "HEAD").Run(); err != nil {
		if exit, ok := err.(*exec.ExitError); ok && exit.ExitCode() == 1 {
			return nil // Newly provisioned workspace without a first commit.
		}
		return err
	}
	if err := git("read-tree", "HEAD").Run(); err != nil {
		return err
	}
	entries, err := git("ls-files", "--stage", "-z", "--", MigratingInPinFile, MountedMarkerFile).Output()
	if err != nil {
		return err
	}
	paths, err := workspacegit.EmptyRuntimeMarkers(string(entries), MountedMarkerFile, MigratingInPinFile)
	if err != nil {
		return err
	}
	if len(paths) > 0 {
		markers := append([]string{"update-index", "--skip-worktree", "--"}, paths...)
		if err := git(markers...).Run(); err != nil {
			return err
		}
	}
	return git("checkout-index", "--all").Run()
}

func (l *LifecycleService) cloneGitea(ctx context.Context, slug, dir, target, remote string, receipt []byte, checkpoint []string, token *giteabroker.HTTPToken, keepExisting bool) error {
	if err := checkoutDirectory(dir); err != nil {
		return err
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
	workspace := target == l.metadataPath(slug, "")
	if workspace {
		args = append(args, "--no-checkout", "--no-recurse-submodules")
	}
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
	if workspace {
		if err := l.populateWorkspace(bounded, stage); err != nil {
			return fmt.Errorf("workspace checkout failed: %w", err)
		}
	}
	if err := checkCheckoutSize(l.checkoutSizeLimit(), stage, meta); err != nil {
		return err
	}
	if err := atomicfile.ReplaceFileAtomically(filepath.Join(meta, "config"), checkoutConfig(slug, remote, branch), 0600); err != nil {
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
	var missing []string
	for _, entry := range entries {
		if entry.Name() == ".git" {
			continue
		}
		if _, err := os.Lstat(filepath.Join(dir, entry.Name())); os.IsNotExist(err) {
			missing = append(missing, entry.Name())
		} else if err != nil {
			return err
		} else if !keepExisting {
			return fmt.Errorf("would overwrite local checkout entry %q", entry.Name())
		}
	}
	if err := os.Rename(meta, target); err != nil {
		return err
	}
	for _, name := range missing {
		if err := os.Rename(filepath.Join(stage, name), filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	if err := atomicfile.ReplaceFileAtomically(target+trustReceiptSuffix, receipt, 0400); err != nil {
		return err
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

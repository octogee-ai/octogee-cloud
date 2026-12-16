package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/logging"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/workspacegit"
)

type managedRepo struct {
	slug, repo, metadata, metadataRoot string
	project                            bool
	id                                 *int64
}

var receiptPattern = regexp.MustCompile("^octogee-customer-git-v3\\n(?:gitea:([^@\\n]+)(?:@([1-9][0-9]{0,15}))?|(github:[A-Za-z0-9][A-Za-z0-9._-]{0,62}/[A-Za-z0-9][A-Za-z0-9._-]{0,62}))\\n$")

func metadataFile(name string, limit int64) (string, bool) {
	info, err := os.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return "", false
	}
	raw, err := os.ReadFile(name)
	return string(raw), err == nil
}

func customersRoot() string {
	if root := os.Getenv("CUSTOMERS_DIR"); root != "" {
		return root
	}
	return "/home/node/.openclaw/customers"
}

func customerCheckout(dir string) (managedRepo, bool) {
	root := customersRoot()
	rel, err := filepath.Rel(root, dir)
	if err != nil {
		return managedRepo{}, false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if !IsSafeSlug(parts[0]) {
		return managedRepo{}, false
	}
	metadataRoot := filepath.Join(filepath.Dir(root), "git-metadata")
	base := filepath.Join(metadataRoot, parts[0])
	var meta string
	switch {
	case len(parts) == 1:
		meta = filepath.Join(base, "workspace.git")
	case len(parts) == 3 && parts[1] == "projects" && IsSafeSlug(parts[2]):
		meta = filepath.Join(base, "projects", parts[2]+".git")
	default:
		return managedRepo{}, false
	}
	return managedRepo{slug: parts[0], metadata: meta, metadataRoot: metadataRoot, project: len(parts) == 3}, true
}

func (m *managedRepo) bind(dir string) bool {
	for _, name := range []string{dir, m.metadata, filepath.Join(m.metadata, "objects")} {
		if actual, err := filepath.EvalSymlinks(name); err != nil || actual != filepath.Clean(name) {
			return false
		}
	}
	return m.readReceipt()
}

func CheckoutGitDirArgs(dir string) []string {
	if m, managed := customerCheckout(dir); managed {
		return []string{"--git-dir=" + m.metadata, "--work-tree=" + dir}
	}
	return nil
}

func (m *managedRepo) readReceipt() bool {
	receipt, ok := metadataFile(m.metadata+".octogee-trusted-v3", 1024)
	if !ok {
		return false
	}
	match := receiptPattern.FindStringSubmatch(receipt)
	if match != nil && match[3] != "" {
		m.repo = match[3]
		return true
	}
	if match == nil || !IsSafeSlug(match[1]) {
		return false
	}
	m.repo = match[1]
	if match[2] != "" {
		id, err := strconv.ParseInt(match[2], 10, 64)
		if err != nil || id > 1<<53-1 {
			return false
		}
		m.id = &id
	}
	return true
}

func workspaceCommandEnv(ctx context.Context, dir, command string, env []string) ([]string, error) {
	m, managed := customerCheckout(dir)
	if !managed {
		untracked, err := workspacegit.VerifyLocalConfigAndRepairIndex(ctx, dir, env)
		logUntrackedNestedRepositories(dir, untracked)
		if err != nil {
			return nil, err
		}
		return env, nil
	}
	if !m.bind(dir) {
		return nil, &workspacegit.UnsafeRepositoryError{Entry: workspacegit.UntrustedMetadata}
	}
	remote, err := workspacegit.Remote(m.slug, m.repo)
	if err != nil {
		return nil, err
	}
	branch := GithubCheckpointBranch(m.repo)
	if branch == "" {
		branch = "main"
	}
	untracked, err := (workspacegit.Checkout{MetadataRoot: m.metadataRoot, GitDir: m.metadata, WorkTree: dir, Remote: remote, Branch: branch}).VerifyAndRepairIndex(ctx, env)
	logUntrackedNestedRepositories(dir, untracked)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(m.repo, "github:") {
		if command == "push" {
			return nil, errors.New(githubPublishRequiredMsg)
		}
		return env, nil
	}
	if command != "ls-remote" && command != "push" && command != "fetch" {
		return env, nil
	}
	config, err := workspacegit.RequestEnvironment(ctx, m.slug, m.repo, command == "push")
	if err != nil {
		return nil, err
	}
	return append(env, config...), nil
}

func GuardCustomerCheckout(ctx context.Context, dir string, env []string) error {
	if _, managed := customerCheckout(dir); !managed {
		return nil
	}
	_, err := workspaceCommandEnv(ctx, dir, "", env)
	if err != nil && ctx.Err() == nil {
		gitRepairLogger.Warn("workspace-git: refused a workspace checkout", logging.Fields{"workTree": dir, "error": err.Error()})
	}
	return err
}

var gitRepairLogger = logging.NewServiceLogger("gateway-edge")

func logUntrackedNestedRepositories(dir string, paths []string) {
	for _, path := range paths {
		gitRepairLogger.Warn("workspace-git: removed a nested repository from the index", logging.Fields{"workTree": dir, "path": path})
	}
}

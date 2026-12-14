package workspace

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/workspacegit"
)

type managedRepo struct {
	slug, repo, metadata, metadataRoot string
	project                            bool
	id                                 *int64
}

var receiptPattern = regexp.MustCompile("^octogee-customer-git-v3\\ngitea:([^@\\n]+)(?:@([1-9][0-9]{0,15}))?\\n$")

func metadataFile(name string, limit int64) (string, bool) {
	info, err := os.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return "", false
	}
	raw, err := os.ReadFile(name)
	return string(raw), err == nil
}

func customerCheckout(dir string) (managedRepo, bool) {
	root := os.Getenv("CUSTOMERS_DIR")
	if root == "" {
		root = "/home/node/.openclaw/customers"
	}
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
	pointer, ok := metadataFile(filepath.Join(dir, ".git"), 4096)
	if !ok || pointer != "gitdir: "+m.metadata+"\n" {
		return false
	}
	return m.readReceipt()
}

func (m *managedRepo) readReceipt() bool {
	receipt, ok := metadataFile(m.metadata+".octogee-trusted-v3", 1024)
	if !ok {
		return false
	}
	match := receiptPattern.FindStringSubmatch(receipt)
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

// Only the broker's github-checkout decision enables local GitHub access.
// Bind it to the resolved project so an origin URL alone grants nothing.
type githubLocalDir struct{}

func (repo CheckoutRepository) localContext(ctx context.Context, dir string) context.Context {
	if repo.Kind == "github-checkout" {
		return context.WithValue(ctx, githubLocalDir{}, dir)
	}
	return ctx
}

func (m managedRepo) verifyGitHub(ctx context.Context, dir string, env []string) error {
	invalid := &workspacegit.UnsafeRepositoryError{Entry: workspacegit.UntrustedMetadata}
	if actual, err := filepath.EvalSymlinks(dir); err != nil || actual != filepath.Clean(dir) {
		return invalid
	}
	git := filepath.Join(dir, ".git")
	info, err := os.Lstat(git)
	if err != nil {
		return invalid
	}
	if info.IsDir() {
		// CloneGithubProjectCheckout creates a conventional inline .git.
		return (workspacegit.Checkout{MetadataRoot: dir, GitDir: git}).VerifyGitHubLocal(ctx, env)
	}
	pointer, ok := metadataFile(git, 4096)
	if !ok || pointer != "gitdir: "+m.metadata+"\n" {
		return invalid
	}
	receipt, ok := metadataFile(m.metadata+".octogee-trusted-v3", 1024)
	const prefix = "octogee-customer-git-v3\ngithub:"
	if !ok || !strings.HasPrefix(receipt, prefix) || !strings.HasSuffix(receipt, "\n") {
		return invalid
	}
	ref := strings.TrimSuffix(strings.TrimPrefix(receipt, prefix), "\n")
	checkout := workspacegit.Checkout{MetadataRoot: m.metadataRoot, GitDir: m.metadata, Remote: "https://github.com/" + ref + ".git"}
	return checkout.VerifyGitHubLocal(ctx, env)
}

func workspaceCommandEnv(ctx context.Context, dir, command string, env []string) ([]string, error) {
	m, managed := customerCheckout(dir)
	if local, ok := ctx.Value(githubLocalDir{}).(string); ok {
		if !managed || !m.project || local != dir || command == "ls-remote" || command == "push" || command == "fetch" {
			return nil, &workspacegit.UnsafeRepositoryError{Entry: workspacegit.UntrustedMetadata}
		}
		return env, m.verifyGitHub(ctx, dir, env)
	}
	if !managed {
		if err := workspacegit.VerifyLocalConfig(ctx, filepath.Join(dir, ".git"), env); err != nil {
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
	if err := (workspacegit.Checkout{MetadataRoot: m.metadataRoot, GitDir: m.metadata, Remote: remote, Branch: branch}).Verify(ctx, env); err != nil {
		return nil, err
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

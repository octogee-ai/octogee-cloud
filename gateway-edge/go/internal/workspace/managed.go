package workspace

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/workspacegit"
)

type managedRepo struct {
	slug, repo, metadata string
	project              bool
	id                   *int64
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
	base := filepath.Join(filepath.Dir(root), "git-metadata", parts[0])
	var meta string
	switch {
	case len(parts) == 1:
		meta = filepath.Join(base, "workspace.git")
	case len(parts) == 3 && parts[1] == "projects" && IsSafeSlug(parts[2]):
		meta = filepath.Join(base, "projects", parts[2]+".git")
	default:
		return managedRepo{}, false
	}
	return managedRepo{slug: parts[0], metadata: meta, project: len(parts) == 3}, true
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

func (m managedRepo) canonical(ctx context.Context, env []string) bool {
	remote, err := workspacegit.Remote(m.slug, m.repo)
	if err != nil {
		return false
	}
	cfg := filepath.Join(m.metadata, "config")
	if _, ok := metadataFile(cfg, 65536); !ok {
		return false
	}
	cmd := exec.CommandContext(ctx, "git", "config", "--no-includes", "--file", cfg, "--null", "--list")
	cmd.Env = env
	raw, err := cmd.Output()
	if err != nil {
		return false
	}
	branch := GithubCheckpointBranch(m.repo)
	if branch == "" {
		branch = "main"
	}
	var urls, fetches int
	for _, entry := range strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00") {
		key, value, ok := strings.Cut(entry, "\n")
		if !ok {
			return false
		}
		switch key {
		case "core.repositoryformatversion", "core.filemode", "core.bare", "core.logallrefupdates", "core.symlinks", "core.ignorecase", "core.precomposeunicode", "user.name", "user.email":
		case "remote.origin.url":
			if value != remote {
				return false
			}
			urls++
		case "remote.origin.fetch":
			if value != "+refs/heads/*:refs/remotes/origin/*" {
				return false
			}
			fetches++
		case "branch." + branch + ".remote":
			if value != "origin" {
				return false
			}
		case "branch." + branch + ".merge":
			if value != "refs/heads/"+branch {
				return false
			}
		default:
			return false
		}
	}
	return urls == 1 && fetches == 1
}

func workspaceRemoteEnv(ctx context.Context, dir, command string, env []string) ([]string, error) {
	if command != "ls-remote" && command != "push" && command != "fetch" {
		return env, nil
	}
	m, ok := customerCheckout(dir)
	if !ok {
		return env, nil
	}
	if !m.bind(dir) || !m.canonical(ctx, env) {
		return nil, errors.New("workspace remote binding unavailable")
	}
	config, err := workspacegit.RequestEnvironment(ctx, m.slug, m.repo, command == "push")
	if err != nil {
		return nil, err
	}
	return append(env, config...), nil
}

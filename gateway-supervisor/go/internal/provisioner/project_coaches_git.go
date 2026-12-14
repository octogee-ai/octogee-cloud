package provisioner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/giteabroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

// Fetch only main into a private temporary checkout. The delegated broker
// supplies credentials through Git's environment, never through remote URLs.
func (l *LifecycleService) withCoachRepo(ctx context.Context, slug string, use func(*os.Root) error) error {
	stage, err := os.MkdirTemp("", "octogee-project-coaches-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	origin, err := giteabroker.GiteaHTTPOrigin(l.LookupEnv)
	if err != nil {
		return err
	}
	remote, err := giteabroker.GiteaHTTPRemoteURL(l.LookupEnv, giteabroker.WorkspaceGiteaOrg(slug), giteabroker.ProjectAgentRepo)
	if err != nil {
		return err
	}
	token, err := l.Gitea.EnsureHTTPToken(ctx, slug, giteabroker.EnsureTokenOptions{})
	if err != nil {
		return err
	}
	run := func(args ...string) (string, error) {
		if token == nil || token.RemoteBaseURL != origin {
			return "", errors.New("project coach origin mismatch")
		}
		bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		flags := []string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "protocol.ext.allow=never"}
		cmd := exec.CommandContext(bounded, "git", append(flags, args...)...)
		cmd.Dir = stage
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + stage}
		for _, v := range sysconfig.GiteaGitEnvironment(l.LookupEnv, token) {
			if strings.HasPrefix(v, "GIT_CONFIG_") || strings.HasPrefix(v, "GIT_TERMINAL_PROMPT=") {
				cmd.Env = append(cmd.Env, v)
			}
		}
		out, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("project coach git %s failed: %w", args[0], err)
		}
		return strings.TrimSpace(string(out)), nil
	}
	network := func(args ...string) (string, error) {
		out, err := run(args...)
		if err == nil || ctx.Err() != nil || token == nil || token.RemoteBaseURL != origin {
			return out, err
		}
		fresh, refreshErr := l.Gitea.EnsureHTTPToken(ctx, slug, giteabroker.EnsureTokenOptions{ForceRefresh: true})
		if refreshErr != nil || fresh == nil || fresh.Token == token.Token {
			return "", err
		}
		token = fresh
		return run(args...)
	}
	if _, err := run("init", "--initial-branch=main"); err != nil {
		return err
	}
	head, err := network("ls-remote", "--heads", remote, "refs/heads/main")
	if err != nil {
		return err
	}
	if head == "" {
		return nil
	}
	if _, err := network("fetch", "--depth=1", "--no-tags", remote, "refs/heads/main"); err != nil {
		return err
	}
	if _, err := run("reset", "--hard", "FETCH_HEAD"); err != nil {
		return err
	}
	root, err := os.OpenRoot(stage)
	if err != nil {
		return err
	}
	defer root.Close()
	return use(root)
}

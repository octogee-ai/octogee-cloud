package hosts

import (
	"context"
	"encoding/base64"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

var (
	ErrCheckpointChanged = errors.New("checkpoint changed")
	ErrDiverged          = errors.New("project history diverged")
	gitSHA               = regexp.MustCompile(`^[a-f0-9]{40}$`)
	checkoutID           = regexp.MustCompile(`^[a-f0-9]{32}$`)
)

type GithubCheckpointExport struct {
	Workspace, CheckoutID, Commit, BaseCommit, Owner, Repo string
	PrivateID                                              int64
}

type GitCheckpointPublisher interface {
	PublishCheckpoint(context.Context, GithubCheckpointExport, string, func() error) error
}

type checkpointGit struct{ directory string }

func (g checkpointGit) command(ctx context.Context, remote, auth string, args ...string) *exec.Cmd {
	options := []string{"-c", "core.symlinks=false", "-c", "core.fsmonitor=", "-c", "core.pager=cat", "-c", "core.hooksPath=/dev/null", "-c", "credential.helper=", "-c", "commit.gpgSign=false", "-c", "tag.gpgSign=false", "-c", "gpg.program=/bin/false", "-c", "http.followRedirects=false", "-c", "protocol.allow=never", "-c", "protocol.http.allow=always", "-c", "protocol.https.allow=always", "-c", "protocol.file.allow=never", "-c", "protocol.ext.allow=never"}
	cmd := exec.CommandContext(ctx, "/usr/bin/git", append(options, args...)...)
	cmd.Dir = g.directory
	cmd.Env = []string{"PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=/bin/false", "SSH_ASKPASS=/bin/false", "GIT_EDITOR=/bin/false", "GIT_SEQUENCE_EDITOR=/bin/false", "GIT_PAGER=cat", "GIT_PROTOCOL_FROM_USER=0", "GIT_OPTIONAL_LOCKS=0"}
	if remote != "" {
		cmd.Env = append(cmd.Env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http."+remote+".extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Basic "+base64.StdEncoding.EncodeToString([]byte(auth)))
	}
	return cmd
}

func (g checkpointGit) run(ctx context.Context, remote, auth string, args ...string) (string, error) {
	bounded, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	out, err := g.command(bounded, remote, auth, args...).Output()
	if err != nil {
		if args[0] == "push" && (strings.Contains(string(out), "non-fast-forward") || strings.Contains(string(out), "fetch first") || strings.Contains(string(out), "stale info")) {
			return "", ErrDiverged
		}
		return "", errors.New("checkpoint git " + args[0] + " failed")
	}
	return strings.TrimSpace(string(out)), nil
}

func (g checkpointGit) verify(ctx context.Context, base, head string) error {
	if !gitSHA.MatchString(base) || !gitSHA.MatchString(head) || base == head {
		return ErrDiverged
	}
	if _, err := g.run(ctx, "", "", "merge-base", "--is-ancestor", base, head); err != nil {
		return ErrDiverged
	}
	// A merge counts only when it differs from every parent; a file taken from
	// one of them is judged at the commit that changed it. The second question
	// catches a merge that brings back a version older than its base.
	for _, question := range [][]string{
		{"log", "--format=", "--name-only", "--full-history", "-c", base + ".." + head},
		{"diff", "--name-only", base, head},
	} {
		reserved, err := g.run(ctx, "", "", append(question, "--", ".files/manifest.json", ".octogee/avatar.svg")...)
		if err != nil {
			return err
		}
		if reserved != "" {
			return ErrDiverged
		}
	}
	return nil
}

func (g *GiteaGitHost) PublishCheckpoint(ctx context.Context, in GithubCheckpointExport, token string, beforePush func() error) error {
	if !checkoutID.MatchString(in.CheckoutID) || in.PrivateID <= 0 || token == "" || beforePush == nil {
		return ErrCheckpointChanged
	}
	for _, s := range []string{in.Workspace, in.Owner, in.Repo} {
		if ValidateGiteaSudo(s) != nil {
			return ErrCheckpointChanged
		}
	}
	branch := "octogee-" + in.CheckoutID
	repo := GitRepoRef{Owner: WorkspaceGiteaOrg(in.Workspace), Repo: "github_checkpoint_" + in.CheckoutID}
	data, status, err := g.ProjectRequest(ctx, repo, "", "GET", "", nil)
	if err != nil {
		return err
	}
	row, _ := data.(map[string]any)
	if status != 200 || row["private"] != true || row["default_branch"] != branch || row["id"] != float64(in.PrivateID) {
		return ErrCheckpointChanged
	}
	origin, err := url.Parse(strings.TrimSuffix(g.apiBaseURL, "/api/v1"))
	if err != nil || origin.User != nil || origin.RawQuery != "" || origin.Fragment != "" {
		return errors.New("invalid Gitea base URL")
	}
	source := origin.JoinPath(repo.Owner, repo.Repo+".git").String()
	destination := "https://github.com/" + in.Owner + "/" + in.Repo + ".git"
	root, err := os.MkdirTemp("", "github-project-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	git := checkpointGit{directory: root}
	if _, err = git.run(ctx, "", "", "init", "--bare", "."); err != nil {
		return err
	}
	if _, err = git.run(ctx, source, g.token()+":x-oauth-basic", "fetch", "--no-tags", "--no-recurse-submodules", "--", source, "refs/heads/"+branch); err != nil {
		return err
	}
	head, err := git.run(ctx, "", "", "rev-parse", "--verify", "FETCH_HEAD^{commit}")
	if err != nil {
		return err
	}
	if head != in.Commit {
		return ErrCheckpointChanged
	}
	if err = git.verify(ctx, in.BaseCommit, head); err != nil {
		return err
	}
	if err = beforePush(); err != nil {
		return err
	}
	_, err = git.run(ctx, destination, "x-access-token:"+token, "push", "--porcelain", "--no-follow-tags", "--no-recurse-submodules", "--", destination, head+":refs/heads/"+branch)
	return err
}

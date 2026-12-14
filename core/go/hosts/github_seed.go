package hosts

import (
	"context"
	"errors"
	"net/url"
	"os"
	"strings"
)

// SeedCheckpoint initializes the private branch at the selected GitHub commit.
// A retry preserves subsequent customer commits and never force pushes.
func (g *GiteaGitHost) SeedCheckpoint(ctx context.Context, in GithubCheckpointExport, token string, current func() error) error {
	if !checkoutID.MatchString(in.CheckoutID) || !gitSHA.MatchString(in.BaseCommit) || token == "" || current == nil {
		return ErrCheckpointChanged
	}
	for _, v := range []string{in.Workspace, in.Owner, in.Repo} {
		if ValidateGiteaSudo(v) != nil || v == "." || v == ".." {
			return ErrCheckpointChanged
		}
	}
	if err := current(); err != nil {
		return err
	}
	branch := "octogee-" + in.CheckoutID
	repo := GitRepoRef{Owner: WorkspaceGiteaOrg(in.Workspace), Repo: "github_checkpoint_" + in.CheckoutID}
	res, err := g.send(ctx, "POST", "/orgs/"+url.PathEscape(repo.Owner)+"/repos", map[string]any{"name": repo.Repo, "private": true, "auto_init": false, "default_branch": branch, "description": "Private project checkpoint"}, nil)
	if err != nil {
		return err
	}
	if !isStatusOK(res.status, 409) {
		return giteaFail("create-checkpoint", res)
	}
	raw, status, err := g.ProjectRequest(ctx, repo, "", "GET", "", nil)
	if err != nil {
		return err
	}
	record, _ := raw.(map[string]any)
	if status != 200 || record["private"] != true || record["default_branch"] != branch {
		return ErrCheckpointChanged
	}
	origin, err := url.Parse(strings.TrimSuffix(g.apiBaseURL, "/api/v1"))
	if err != nil || origin.User != nil || origin.RawQuery != "" || origin.Fragment != "" || origin.Host == "" {
		return errors.New("invalid Gitea base URL")
	}
	private := origin.JoinPath(repo.Owner, repo.Repo+".git").String()
	source := "https://github.com/" + in.Owner + "/" + in.Repo + ".git"
	root, err := os.MkdirTemp("", "project-checkout-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	git := checkpointGit{directory: root}
	if _, err = git.run(ctx, "", "", "init", "--bare", "."); err != nil {
		return err
	}
	ref := "refs/heads/" + branch
	auth := g.token() + ":x-oauth-basic"
	existing, err := git.run(ctx, private, auth, "ls-remote", "--heads", "--", private, ref)
	if err != nil {
		return err
	}
	if existing != "" {
		return current()
	}
	if _, err = git.run(ctx, source, "x-access-token:"+token, "fetch", "--no-tags", "--no-recurse-submodules", "--", source, in.BaseCommit); err != nil {
		return err
	}
	head, err := git.run(ctx, "", "", "rev-parse", "--verify", "FETCH_HEAD^{commit}")
	if err != nil || head != in.BaseCommit {
		return ErrCheckpointChanged
	}
	if err = current(); err != nil {
		return err
	}
	_, err = git.run(ctx, private, auth, "push", "--porcelain", "--no-follow-tags", "--no-recurse-submodules", "--", private, head+":"+ref)
	return err
}

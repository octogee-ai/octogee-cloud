package hosts

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

var ErrUnrelated = errors.New("project and upstream share no history")
var ErrUnresolvable = errors.New("conflict needs a manual merge")

const (
	PreferProject = "project"
	PreferGithub  = "github"
)

// GithubCheckpointSync brings one upstream commit into the private branch.
// Prefer answers a conflict and applies only while the branch is still at Head.
type GithubCheckpointSync struct {
	Workspace, CheckoutID, BaseCommit, Owner, Repo string
	Upstream, Branch, Head, Prefer                 string
}

type GithubSyncResult struct {
	Head      string
	Merged    bool
	Conflicts []string
}

type GitCheckpointSyncer interface {
	SyncCheckpoint(context.Context, GithubCheckpointSync, string, func() error) (GithubSyncResult, error)
}

func (g checkpointGit) contains(ctx context.Context, ancestor, commit string) bool {
	_, err := g.run(ctx, "", "", "merge-base", "--is-ancestor", ancestor, commit)
	return err == nil
}

// A merge result is a tree. Exit status 1 with a tree means conflicts, and
// the conflicting paths follow the tree, each ended by a NUL byte.
func (g checkpointGit) mergeTree(ctx context.Context, head, upstream string) (string, []string, error) {
	bounded, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	out, err := g.command(bounded, "", "", "merge-tree", "--write-tree", "--name-only", "--no-messages", "-z", head, upstream).Output()
	var exit *exec.ExitError
	if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 1) {
		return "", nil, errors.New("checkpoint git merge-tree failed")
	}
	fields := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	if !gitSHA.MatchString(fields[0]) || err == nil && len(fields) != 1 || err != nil && len(fields) == 1 {
		return "", nil, errors.New("checkpoint git merge-tree failed")
	}
	return fields[0], fields[1:], nil
}

// Conflicting paths take the preferred side's whole file, or its absence.
func (g checkpointGit) resolve(ctx context.Context, tree, side string, paths []string) (string, error) {
	listing, err := g.run(ctx, "", "", "ls-tree", "-r", "-z", side)
	if err != nil {
		return "", err
	}
	entries := map[string]string{}
	for _, row := range strings.Split(listing, "\x00") {
		meta, path, ok := strings.Cut(row, "\t")
		fields := strings.Fields(meta)
		if ok && len(fields) == 3 {
			entries[path] = fields[0] + " " + fields[2]
		}
	}
	var index bytes.Buffer
	for _, path := range paths {
		entry, ok := entries[path]
		if !ok {
			// The other side may hold a directory here; removing the file
			// path would silently drop that directory from the result.
			if strings.Contains(listing, "\t"+path+"/") {
				return "", ErrUnresolvable
			}
			entry = "0 " + strings.Repeat("0", 40)
		}
		index.WriteString(entry + "\t" + path + "\x00")
	}
	if _, err = g.run(ctx, "", "", "read-tree", tree); err != nil {
		return "", err
	}
	bounded, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	update := g.command(bounded, "", "", "update-index", "-z", "--index-info")
	update.Stdin = &index
	if update.Run() != nil {
		return "", ErrUnresolvable
	}
	return g.run(ctx, "", "", "write-tree")
}

// conflictNames returns the conflicting paths as both sides know them. When a
// file on one side is a folder on the other, Git moves the file aside under a
// name neither side has; that conflict cannot be answered by choosing a side.
func (g checkpointGit) conflictNames(ctx context.Context, head, upstream string, conflicts []string) ([]string, bool, error) {
	known := map[string]bool{}
	for _, commit := range []string{head, upstream} {
		listing, err := g.run(ctx, "", "", "ls-tree", "-r", "-z", "--name-only", commit)
		if err != nil {
			return nil, false, err
		}
		for _, path := range strings.Split(listing, "\x00") {
			known[path] = true
		}
	}
	names, answerable := []string{}, true
	for _, path := range conflicts {
		if !known[path] {
			answerable = false
			if at := strings.LastIndex(path, "~"); at > 0 {
				path = path[:at]
			}
		}
		if !slices.Contains(names, path) {
			names = append(names, path)
		}
	}
	return names, answerable, nil
}

// combine returns the commit the private branch should move to. It returns
// head when upstream is already included and upstream when head adds nothing.
func (g checkpointGit) combine(ctx context.Context, in GithubCheckpointSync, head string) (string, []string, error) {
	if in.Upstream == head || g.contains(ctx, in.Upstream, head) {
		return head, nil, nil
	}
	if g.contains(ctx, head, in.Upstream) {
		return in.Upstream, nil, nil
	}
	if _, err := g.run(ctx, "", "", "merge-base", head, in.Upstream); err != nil {
		return "", nil, ErrUnrelated
	}
	tree, conflicts, err := g.mergeTree(ctx, head, in.Upstream)
	if err != nil {
		return "", nil, err
	}
	message := "Merge " + in.Branch + " from GitHub"
	if len(conflicts) > 0 {
		var answerable bool
		if conflicts, answerable, err = g.conflictNames(ctx, head, in.Upstream, conflicts); err != nil {
			return "", nil, err
		}
		if !answerable {
			return "", conflicts, ErrUnresolvable
		}
		side, kept := head, "the project's"
		switch in.Prefer {
		case PreferProject:
		case PreferGithub:
			side, kept = in.Upstream, "GitHub's"
		default:
			return "", conflicts, nil
		}
		if tree, err = g.resolve(ctx, tree, side, conflicts); err != nil {
			return "", conflicts, err
		}
		message += fmt.Sprintf("\n\nKept %s version of %d conflicting files.", kept, len(conflicts))
	}
	commit, err := g.run(ctx, "", "", "-c", "user.name=Octogee sync", "-c", "user.email="+in.Workspace+"@octogee.com", "commit-tree", tree, "-p", head, "-p", in.Upstream, "-m", message)
	if err != nil || !gitSHA.MatchString(commit) {
		return "", nil, errors.New("checkpoint git commit-tree failed")
	}
	return commit, nil, nil
}

// ConflictNames keeps the names that are safe to show, capped for a response.
func ConflictNames(paths []string, limit int) []string {
	names := []string{}
	for _, path := range paths {
		if len(names) == limit {
			break
		}
		if path != "" && len(path) <= 512 && utf8.ValidString(path) && !strings.ContainsFunc(path, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			names = append(names, path)
		}
	}
	return names
}

// SyncCheckpoint moves the private branch to include the upstream commit. It
// fast-forwards or merges, never rewrites, and leaves a conflict untouched
// unless the caller says which side wins.
func (g *GiteaGitHost) SyncCheckpoint(ctx context.Context, in GithubCheckpointSync, token string, beforePush func() error) (GithubSyncResult, error) {
	var none GithubSyncResult
	if !checkoutID.MatchString(in.CheckoutID) || !gitSHA.MatchString(in.BaseCommit) || !gitSHA.MatchString(in.Upstream) || in.Head != "" && !gitSHA.MatchString(in.Head) || in.Branch == "" || strings.ContainsAny(in.Branch, "\r\n\x00") || in.Prefer != "" && in.Prefer != PreferProject && in.Prefer != PreferGithub || token == "" || beforePush == nil {
		return none, ErrCheckpointChanged
	}
	for _, v := range []string{in.Workspace, in.Owner, in.Repo} {
		if ValidateGiteaSudo(v) != nil || v == "." || v == ".." {
			return none, ErrCheckpointChanged
		}
	}
	branch := "octogee-" + in.CheckoutID
	repo := GitRepoRef{Owner: WorkspaceGiteaOrg(in.Workspace), Repo: "github_checkpoint_" + in.CheckoutID}
	raw, status, err := g.ProjectRequest(ctx, repo, "", "GET", "", nil)
	if err != nil {
		return none, err
	}
	record, _ := raw.(map[string]any)
	if status != 200 || record["private"] != true || record["default_branch"] != branch {
		return none, ErrCheckpointChanged
	}
	origin, err := url.Parse(strings.TrimSuffix(g.apiBaseURL, "/api/v1"))
	if err != nil || origin.User != nil || origin.RawQuery != "" || origin.Fragment != "" || origin.Host == "" {
		return none, errors.New("invalid Gitea base URL")
	}
	private := origin.JoinPath(repo.Owner, repo.Repo+".git").String()
	source := "https://github.com/" + in.Owner + "/" + in.Repo + ".git"
	root, err := os.MkdirTemp("", "project-sync-")
	if err != nil {
		return none, err
	}
	defer os.RemoveAll(root)
	git := checkpointGit{directory: root}
	if _, err = git.run(ctx, "", "", "init", "--bare", "."); err != nil {
		return none, err
	}
	auth := g.token() + ":x-oauth-basic"
	if _, err = git.run(ctx, private, auth, "fetch", "--no-tags", "--no-recurse-submodules", "--", private, "refs/heads/"+branch); err != nil {
		return none, err
	}
	head, err := git.run(ctx, "", "", "rev-parse", "--verify", "FETCH_HEAD^{commit}")
	if err != nil {
		return none, err
	}
	if head != in.BaseCommit && !git.contains(ctx, in.BaseCommit, head) {
		return none, ErrCheckpointChanged
	}
	if head != in.Head {
		in.Prefer = ""
	}
	if _, err = git.run(ctx, source, "x-access-token:"+token, "fetch", "--no-tags", "--no-recurse-submodules", "--", source, in.Upstream); err != nil {
		return none, err
	}
	if fetched, err := git.run(ctx, "", "", "rev-parse", "--verify", "FETCH_HEAD^{commit}"); err != nil || fetched != in.Upstream {
		return none, ErrCheckpointChanged
	}
	target, conflicts, err := git.combine(ctx, in, head)
	if err != nil || len(conflicts) > 0 {
		return GithubSyncResult{Head: head, Conflicts: conflicts}, err
	}
	if target == head {
		return GithubSyncResult{Head: head}, nil
	}
	if err = beforePush(); err != nil {
		return none, err
	}
	if _, err = git.run(ctx, private, auth, "push", "--porcelain", "--no-follow-tags", "--no-recurse-submodules", "--", private, target+":refs/heads/"+branch); err != nil {
		if errors.Is(err, ErrDiverged) {
			return none, ErrCheckpointChanged
		}
		return none, err
	}
	return GithubSyncResult{Head: target, Merged: target != in.Upstream}, nil
}

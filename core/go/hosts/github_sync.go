package hosts

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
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

// ask runs a Git question that answers with its exit status: 0 for yes and 1
// for no. Any other end, such as a timeout, is an error and not an answer.
func (g checkpointGit) ask(ctx context.Context, args ...string) (bool, error) {
	bounded, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	err := g.command(bounded, "", "", args...).Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	if err != nil {
		return false, errors.New("checkpoint git " + args[0] + " failed")
	}
	return true, nil
}

func (g checkpointGit) contains(ctx context.Context, ancestor, commit string) (bool, error) {
	return g.ask(ctx, "merge-base", "--is-ancestor", ancestor, commit)
}

// mergeConflict is one conflicting path with each version Git left there, as
// "mode object": 1 is the common version, 2 the project's and 3 GitHub's.
type mergeConflict struct {
	path   string
	stages [4]string
}

// fileConflicts are the kinds of conflict that a choice between two versions of
// a file can settle, by the fixed names Git gives them.
var fileConflicts = []string{"CONFLICT (contents)", "CONFLICT (binary)", "CONFLICT (modify/delete)", "CONFLICT (rename/delete)", "CONFLICT (rename/rename)"}

// A merge result is a tree. Exit status 1 with a tree means conflicts. Their
// versions follow the tree, each ended by a NUL byte, then an empty row and the
// messages: a number of paths, the paths, the kind and the text. It also tells
// whether every conflict is of a kind that a choice can settle.
func (g checkpointGit) mergeTree(ctx context.Context, head, upstream string) (string, []mergeConflict, bool, error) {
	bounded, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	failed := errors.New("checkpoint git merge-tree failed")
	out, err := g.command(bounded, "", "", "merge-tree", "--write-tree", "--messages", "-z", head, upstream).Output()
	var exit *exec.ExitError
	if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 1) {
		return "", nil, false, failed
	}
	rows := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	tree := rows[0]
	if !gitSHA.MatchString(tree) {
		return "", nil, false, failed
	}
	if err == nil {
		return tree, nil, true, nil
	}
	var conflicts []mergeConflict
	for rows = rows[1:]; len(rows) > 0 && rows[0] != ""; rows = rows[1:] {
		meta, path, ok := strings.Cut(rows[0], "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 || len(fields[2]) != 1 || !strings.Contains("123", fields[2]) {
			return "", nil, false, failed
		}
		if len(conflicts) == 0 || conflicts[len(conflicts)-1].path != path {
			conflicts = append(conflicts, mergeConflict{path: path})
		}
		conflicts[len(conflicts)-1].stages[fields[2][0]-'0'] = fields[0] + " " + fields[1]
	}
	settles := len(conflicts) > 0
	for rows = rows[min(1, len(rows)):]; len(rows) > 0; {
		paths, err := strconv.Atoi(rows[0])
		if err != nil || paths < 0 || paths > len(rows)-3 {
			return "", nil, false, failed
		}
		if kind := rows[1+paths]; strings.HasPrefix(kind, "CONFLICT") && !slices.Contains(fileConflicts, kind) {
			settles = false
		}
		rows = rows[3+paths:]
	}
	return tree, conflicts, settles, nil
}

// resolve gives each conflicting path the preferred side's whole file, or its
// absence. The version comes from the conflict and not from the side's tree,
// so a file the other side renamed keeps its content under the new name.
func (g checkpointGit) resolve(ctx context.Context, tree string, stage int, conflicts []mergeConflict) (string, error) {
	var index bytes.Buffer
	for _, c := range conflicts {
		entry := c.stages[stage]
		if entry == "" {
			entry = "0 " + strings.Repeat("0", 40)
		}
		index.WriteString(entry + "\t" + c.path + "\x00")
	}
	if _, err := g.run(ctx, "", "", "read-tree", tree); err != nil {
		return "", err
	}
	bounded, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	update := g.command(bounded, "", "", "update-index", "-z", "--index-info")
	update.Stdin = &index
	if err := update.Run(); err != nil {
		return "", errors.New("checkpoint git update-index failed")
	}
	return g.run(ctx, "", "", "write-tree")
}

// eachFile reads the files of a commit one by one. A listing can be far larger
// than what is needed from it.
func (g checkpointGit) eachFile(ctx context.Context, commit string, visit func(path, version string)) error {
	bounded, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	failed := errors.New("checkpoint git ls-tree failed")
	list := g.command(bounded, "", "", "ls-tree", "-r", "-z", commit)
	out, err := list.StdoutPipe()
	if err != nil || list.Start() != nil {
		return failed
	}
	rows := bufio.NewReader(out)
	for {
		row, err := rows.ReadString(0)
		meta, path, ok := strings.Cut(strings.TrimSuffix(row, "\x00"), "\t")
		if fields := strings.Fields(meta); ok && len(fields) == 3 {
			visit(path, fields[0]+" "+fields[2])
		}
		if err != nil {
			if waited := list.Wait(); err != io.EOF || waited != nil {
				return failed
			}
			return nil
		}
	}
}

// describe returns the conflicting paths as both sides know them, and whether
// choosing a side answers them. It does not when a path is a name neither side
// has, which Git gives a file that is a folder on the other side. Nor does it
// when a side has the path but the conflict holds another version for it: Git
// mixed in a file renamed onto that path, and no side holds all of its work.
func (g checkpointGit) describe(ctx context.Context, head, upstream string, conflicts []mergeConflict) ([]string, bool, error) {
	var files [4]map[string]string
	var versions [4]map[string]bool
	paths, wanted := map[string]bool{}, map[string]bool{}
	for _, c := range conflicts {
		paths[c.path], wanted[c.stages[2]], wanted[c.stages[3]] = true, true, true
	}
	for stage, commit := range map[int]string{2: head, 3: upstream} {
		files[stage], versions[stage] = map[string]string{}, map[string]bool{"": true}
		err := g.eachFile(ctx, commit, func(path, version string) {
			if paths[path] {
				files[stage][path] = version
			}
			if wanted[version] {
				versions[stage][version] = true
			}
		})
		if err != nil {
			return nil, false, err
		}
	}
	names, seen, answerable := []string{}, map[string]bool{}, true
	for _, c := range conflicts {
		if c.stages[2] == "" && c.stages[3] == "" {
			continue // The old name of a file that each side renamed.
		}
		path, known := c.path, false
		for _, stage := range []int{2, 3} {
			own, has := files[stage][path]
			known = known || has
			if has && own != c.stages[stage] || !versions[stage][c.stages[stage]] {
				answerable = false
			}
		}
		if !known {
			answerable = false
			if at := strings.LastIndex(path, "~"); at > 0 {
				path = path[:at]
			}
		}
		if !seen[path] {
			seen[path] = true
			names = append(names, path)
		}
	}
	return names, answerable, nil
}

// renamedOnto tells whether one side renamed a file to a name that the other
// side gave to another file. A choice for that name would drop one of the two.
func (g checkpointGit) renamedOnto(ctx context.Context, head, upstream string, conflicts []mergeConflict) (bool, error) {
	added := map[string]bool{}
	for _, c := range conflicts {
		if c.stages[1] == "" && c.stages[2] != "" && c.stages[3] != "" {
			added[c.path] = true
		}
	}
	if len(added) == 0 {
		return false, nil
	}
	base, err := g.run(ctx, "", "", "merge-base", head, upstream)
	if err != nil {
		return false, err
	}
	for _, side := range []string{head, upstream} {
		names, err := g.run(ctx, "", "", "diff-tree", "-r", "-M", "-l7000", "--diff-filter=R", "--name-only", "-z", base, side)
		if err != nil {
			return false, err
		}
		for _, name := range strings.Split(names, "\x00") {
			if added[name] {
				return true, nil
			}
		}
	}
	return false, nil
}

// combine returns the commit the private branch should move to. It returns
// head when upstream is already included and upstream when head adds nothing.
func (g checkpointGit) combine(ctx context.Context, in GithubCheckpointSync, head string) (string, []string, error) {
	if in.Upstream == head {
		return head, nil, nil
	}
	if included, err := g.contains(ctx, in.Upstream, head); err != nil || included {
		return head, nil, err
	}
	if behind, err := g.contains(ctx, head, in.Upstream); err != nil || behind {
		return in.Upstream, nil, err
	}
	if related, err := g.ask(ctx, "merge-base", head, in.Upstream); err != nil {
		return "", nil, err
	} else if !related {
		return "", nil, ErrUnrelated
	}
	tree, unmerged, settles, err := g.mergeTree(ctx, head, in.Upstream)
	if err != nil {
		return "", nil, err
	}
	message := "Merge " + in.Branch + " from GitHub"
	if len(unmerged) > 0 || !settles {
		conflicts, answerable, err := g.describe(ctx, head, in.Upstream, unmerged)
		if err != nil {
			return "", nil, err
		}
		renamed, err := g.renamedOnto(ctx, head, in.Upstream, unmerged)
		if err != nil {
			return "", nil, err
		}
		if !answerable || !settles || renamed {
			return "", conflicts, ErrUnresolvable
		}
		stage, kept := 2, "the project's"
		switch in.Prefer {
		case PreferProject:
		case PreferGithub:
			stage, kept = 3, "GitHub's"
		default:
			return "", conflicts, nil
		}
		if tree, err = g.resolve(ctx, tree, stage, unmerged); err != nil {
			return "", nil, err
		}
		message += fmt.Sprintf("\n\nKept %s version of %d conflicting files.", kept, len(conflicts))
	}
	commit, err := g.run(ctx, "", "", "-c", "user.name=Octogee sync", "-c", "user.email="+in.Workspace+"@octogee.com", "commit-tree", tree, "-p", head, "-p", in.Upstream, "-m", message)
	if err != nil || !gitSHA.MatchString(commit) {
		return "", nil, errors.New("checkpoint git commit-tree failed")
	}
	return commit, nil, nil
}

// advance moves the private branch from the commit that was read to target. The
// lease refuses a branch that was moved, rewound or deleted in the meantime,
// which a fast-forward check alone would recreate or undo. With target equal to
// head it only confirms that the branch is still there.
func (g checkpointGit) advance(ctx context.Context, private, auth, branch, head, target string) error {
	ref := "refs/heads/" + branch
	_, err := g.run(ctx, private, auth, "push", "--porcelain", "--no-follow-tags", "--no-recurse-submodules", "--force-with-lease="+ref+":"+head, "--", private, target+":"+ref)
	if errors.Is(err, ErrDiverged) {
		return ErrCheckpointChanged
	}
	if err == nil {
		return nil
	}
	// The remote can also refuse the push after it named its tip, or apply it
	// and lose the answer. Where the branch stands now tells which.
	tip, unread := g.run(ctx, private, auth, "ls-remote", "--", private, ref)
	switch {
	case unread != nil || tip == head+"\t"+ref && head != target:
		return err
	case tip == target+"\t"+ref:
		return nil
	}
	return ErrCheckpointChanged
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
	// A branch that was replaced may not hold the base commit at all.
	held, err := git.ask(ctx, "cat-file", "-e", in.BaseCommit)
	if err == nil && held {
		held, err = git.contains(ctx, in.BaseCommit, head)
	}
	if err != nil {
		return none, err
	}
	if !held {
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
	if err = beforePush(); err != nil {
		return none, err
	}
	if err = git.advance(ctx, private, auth, branch, head, target); err != nil {
		return none, err
	}
	return GithubSyncResult{Head: target, Merged: target != head && target != in.Upstream}, nil
}

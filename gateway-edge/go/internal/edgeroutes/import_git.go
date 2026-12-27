package edgeroutes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/workspace"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/workspacegit"
)

const (
	maxImportObjectBytes = 100 << 20
	maxImportTipBytes    = 128 << 20
	maxImportStoredBytes = 256 << 20
	maxImportObjects     = 250000
	maxImportCommits     = 10000
)

func importFailure(code string) error {
	return &AgentImportError{Code: code, Message: "Agent import: " + strings.ReplaceAll(code, "_", " ")}
}

type importGit struct {
	dir       string
	index     string
	fixedTime bool
}

type importOutput struct {
	buf       bytes.Buffer
	remaining int
}

func (w *importOutput) Write(b []byte) (int, error) {
	if len(b) > w.remaining {
		w.remaining = 0
		return 0, io.ErrShortWrite
	}
	w.remaining -= len(b)
	return w.buf.Write(b)
}

// All source operations are local and use an isolated Git environment.
// Publication alone uses the workspace remote runner and its delegated access.
func (g importGit) run(ctx context.Context, stdin []byte, limit int, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	pins := workspace.WorkspaceGitHardeningPins()
	if args[0] == "fetch" || args[0] == "clone" {
		pins = append(pins, "-c", "protocol.file.allow=always")
	}
	if args[0] == "fetch" {
		args = append([]string{"fetch", "--no-recurse-submodules"}, args[1:]...)
	}
	cmd := exec.CommandContext(ctx, "/usr/bin/git", append(append(pins, workspace.CheckoutGitDirArgs(g.dir)...), args...)...)
	cmd.Dir = g.dir
	cmd.Env = workspace.WorkspaceGitEnv(map[string]string{"HOME": os.TempDir(), "LC_ALL": "C", "LANG": "C", "GIT_CEILING_DIRECTORIES": os.TempDir()}, g.dir)
	if err := workspace.GuardCustomerCheckout(ctx, g.dir, cmd.Env); err != nil {
		var unsafe *workspacegit.UnsafeRepositoryError
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case errors.As(err, &unsafe):
			return nil, importFailure("unsafe_workspace_repository")
		default:
			return nil, importFailure("git_command_failed")
		}
	}
	if g.index != "" {
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+g.index)
	}
	for _, role := range []string{"AUTHOR", "COMMITTER"} {
		prefix := "GIT_" + role + "_"
		cmd.Env = append(cmd.Env, prefix+"NAME=Octogee Agent Import", prefix+"EMAIL=agent-import@octogee.invalid")
		if g.fixedTime {
			cmd.Env = append(cmd.Env, prefix+"DATE=1970-01-01T00:00:00Z")
		}
	}
	out := &importOutput{remaining: limit}
	cmd.Stdin, cmd.Stdout = bytes.NewReader(stdin), out
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if out.remaining == 0 {
			return nil, importFailure("archive_too_large")
		}
		return nil, importFailure("git_command_failed")
	}
	return out.buf.Bytes(), nil
}

func (g importGit) git(ctx context.Context, args ...string) (string, error) {
	raw, err := g.run(ctx, nil, 16<<20, args...)
	return strings.TrimSpace(string(raw)), err
}

func (g importGit) head(ctx context.Context) (string, error) {
	sha, err := g.git(ctx, "rev-parse", "--verify", "HEAD")
	if err != nil || !gitSHARe.MatchString(sha) {
		return "", importFailure("invalid_git_head")
	}
	return sha, nil
}

func (g importGit) commit(ctx context.Context, tree, message string, parents ...string) (string, error) {
	args := []string{"commit-tree", tree}
	for _, parent := range parents {
		args = append(args, "-p", parent)
	}
	data, err := g.run(ctx, []byte(message+"\n"), 256, args...)
	if err != nil {
		return "", err
	}
	sha := strings.TrimSpace(string(data))
	if !gitSHARe.MatchString(sha) {
		return "", importFailure("invalid_git_head")
	}
	return sha, nil
}

// Count all stored objects, including unreachable ones, before reading
// expanded objects or checking out a supplied archive.
func (g importGit) checkExpansion(ctx context.Context, head string) error {
	raw, err := g.run(ctx, nil, 32<<20, "cat-file", "--batch-all-objects", "--batch-check=%(objectname) %(objecttype) %(objectsize)")
	if err != nil {
		return err
	}
	tiny := map[string]bool{}
	count, total := 0, 0
	for row := range strings.Lines(string(raw)) {
		fields := strings.Fields(row)
		if len(fields) != 3 || !gitSHARe.MatchString(fields[0]) {
			return importFailure("invalid_git_history")
		}
		size, err := strconv.Atoi(fields[2])
		if err != nil || size < 0 {
			return importFailure("invalid_git_history")
		}
		count++
		if count > maxImportObjects || size > maxImportObjectBytes || total+size > maxImportStoredBytes {
			return importFailure("archive_too_large")
		}
		total += size
		if fields[1] == "blob" && size <= 1024 {
			tiny[fields[0]] = true
		}
	}
	if len(tiny) == 0 {
		return nil
	}
	reachable, err := g.git(ctx, "rev-list", "--objects", "--no-object-names", head)
	if err != nil {
		return err
	}
	var ids []string
	for _, id := range strings.Fields(reachable) {
		if tiny[id] {
			ids = append(ids, id)
		}
	}
	for len(ids) > 0 {
		n := min(1000, len(ids))
		batch, err := g.run(ctx, []byte(strings.Join(ids[:n], "\n")+"\n"), 2<<20, "cat-file", "--batch")
		if err != nil {
			return err
		}
		for _, id := range ids[:n] {
			line, tail, ok := bytes.Cut(batch, []byte("\n"))
			fields := strings.Fields(string(line))
			if !ok || len(fields) != 3 || fields[0] != id || fields[1] != "blob" {
				return importFailure("invalid_git_history")
			}
			size, err := strconv.Atoi(fields[2])
			if err != nil || size < 0 || size >= len(tail) || tail[size] != '\n' {
				return importFailure("invalid_git_history")
			}
			if bytes.HasPrefix(tail[:size], []byte("version https://git-lfs.github.com/spec/v1\n")) {
				return importFailure("git_lfs_unsupported")
			}
			batch = tail[size+1:]
		}
		ids = ids[n:]
	}
	return nil
}

func (g importGit) tracked(ctx context.Context, head string) (raw string, count, total int, executables map[string]bool, err error) {
	raw, err = g.git(ctx, "ls-tree", "-r", "-l", "-z", head)
	if err != nil {
		return
	}
	executables = map[string]bool{}
	for row := range strings.SplitSeq(raw, "\x00") {
		if row == "" {
			continue
		}
		meta, name, ok := strings.Cut(row, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 4 {
			err = importFailure("invalid_git_tree")
			return
		}
		if fields[1] != "blob" || fields[0] != "100644" && fields[0] != "100755" || !utf8.ValidString(name) || !allowedImportWorkspacePath(name) {
			err = importFailure("unsafe_git_entry")
			return
		}
		size, parseErr := strconv.Atoi(fields[3])
		if parseErr != nil || size < 0 {
			err = importFailure("invalid_git_tree")
			return
		}
		if size > maxImportObjectBytes || total+size > maxImportTipBytes {
			err = importFailure("archive_too_large")
			return
		}
		count++
		total += size
		if fields[0] == "100755" {
			executables[name] = true
		}
	}
	return
}

// A root diff and the union of per-parent merge diffs cover every path
// introduction, mode change and rename without one Git process per commit.
func (g importGit) history(ctx context.Context, head string) ([]string, bool, error) {
	if !gitSHARe.MatchString(head) {
		return nil, false, importFailure("invalid_git_head")
	}
	log, err := g.git(ctx, "rev-list", "--parents", "--topo-order", "--reverse", "--max-count=10001", head)
	if err != nil {
		return nil, false, err
	}
	commits := strings.Split(log, "\n")
	if log == "" || len(commits) > maxImportCommits {
		return nil, false, importFailure("invalid_git_history")
	}
	data, err := g.run(ctx, nil, 64<<20, "log", "--root", "-m", "--format=", "--raw", "-r", "-z", "--no-renames", "--no-ext-diff", "--no-abbrev", head)
	if err != nil {
		return nil, false, err
	}
	blocked := false
	for len(data) > 0 {
		header, tail, ok := bytes.Cut(data, []byte{0})
		if !ok {
			return nil, false, importFailure("invalid_git_tree")
		}
		if len(bytes.TrimSpace(header)) == 0 {
			data = tail
			continue
		}
		path, rest, ok := bytes.Cut(tail, []byte{0})
		fields := bytes.Fields(header)
		if !ok || len(fields) != 5 || len(path) == 0 {
			return nil, false, importFailure("invalid_git_tree")
		}
		data = rest
		mode := string(fields[1])
		if mode != "000000" && mode != "100644" && mode != "100755" || !utf8.Valid(path) {
			return nil, false, importFailure("unsafe_git_entry")
		}
		if !allowedImportWorkspacePath(string(path)) {
			blocked = true
		}
	}
	return commits, blocked, nil
}

func inspectImportRepository(ctx context.Context, dir string) (map[string]any, error) {
	g := importGit{dir: dir}
	head, err := g.head(ctx)
	if err != nil {
		return nil, err
	}
	if err = g.checkExpansion(ctx, head); err != nil {
		return nil, err
	}
	if _, err = g.git(ctx, "fsck", "--strict", "--no-dangling"); err != nil {
		return nil, err
	}
	raw, count, total, _, err := g.tracked(ctx, head)
	if err != nil {
		return nil, err
	}
	history, blocked, err := g.history(ctx, head)
	if err != nil {
		return nil, err
	}
	if blocked {
		return nil, importFailure("unsafe_git_entry")
	}
	digest := sha256.Sum256([]byte(head + "\x00" + raw))
	return map[string]any{"head": head, "commitCount": len(history), "fileCount": count, "totalBytes": total, "workspaceDigest": fmt.Sprintf("sha256:%x", digest), "secretFindings": []SecretFinding{}}, nil
}

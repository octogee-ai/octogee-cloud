package edgeroutes

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// Only private, freshly extracted source repositories are rewritten. Rebuild
// the entire DAG with the same fixed identity and epoch as the TS importer.
func sanitizeImportHistory(ctx context.Context, dir, head string) (string, error) {
	g := importGit{dir: dir, fixedTime: true}
	if !gitSHARe.MatchString(head) {
		return "", importFailure("invalid_git_head")
	}
	if err := g.checkExpansion(ctx, head); err != nil {
		return "", err
	}
	commits, blocked, err := g.history(ctx, head)
	if err != nil {
		return "", err
	}
	if blocked {
		head, err = g.rewrite(ctx, head, commits)
		if err != nil {
			return "", err
		}
	}
	if _, _, _, _, err = g.tracked(ctx, head); err != nil {
		return "", err
	}
	if _, err = g.git(ctx, "read-tree", "--reset", "-u", head); err != nil {
		return "", err
	}
	return head, nil
}

func (g importGit) rewrite(ctx context.Context, head string, commits []string) (string, error) {
	scratch, err := os.MkdirTemp("", "octogee-import-index-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(scratch)
	idx := g
	idx.index = filepath.Join(scratch, "index")
	mapped := map[string]string{}
	for _, row := range commits {
		fields := strings.Fields(row)
		if len(fields) == 0 || !gitSHARe.MatchString(fields[0]) {
			return "", importFailure("invalid_git_history")
		}
		parents := make([]string, 0, len(fields)-1)
		for _, p := range fields[1:] {
			parent, ok := mapped[p]
			if !ok {
				return "", importFailure("invalid_git_history")
			}
			parents = append(parents, parent)
		}
		tree, err := idx.filteredTree(ctx, fields[0])
		if err != nil {
			return "", err
		}
		commit, err := g.commit(ctx, tree, "Sanitized agent import history", parents...)
		if err != nil {
			return "", err
		}
		mapped[fields[0]] = commit
	}
	rewritten := mapped[head]
	if rewritten == "" {
		return "", importFailure("invalid_git_history")
	}
	const ref = "refs/heads/octogee-import"
	if _, err = g.git(ctx, "update-ref", ref, rewritten); err != nil {
		return "", err
	}
	if _, err = g.git(ctx, "symbolic-ref", "HEAD", ref); err != nil {
		return "", err
	}
	refs, err := g.git(ctx, "for-each-ref", "--format=%(refname)", "refs")
	if err != nil {
		return "", err
	}
	for _, other := range strings.Fields(refs) {
		if other == ref {
			continue
		}
		if _, err = g.git(ctx, "update-ref", "--no-deref", "-d", other); err != nil {
			return "", err
		}
	}
	return rewritten, nil
}

func (g importGit) filteredTree(ctx context.Context, commit string) (string, error) {
	raw, err := g.run(ctx, nil, 64<<20, "ls-tree", "-r", "-z", commit)
	if err != nil {
		return "", err
	}
	var index bytes.Buffer
	for row := range bytes.SplitSeq(raw, []byte{0}) {
		if len(row) == 0 {
			continue
		}
		header, name, ok := bytes.Cut(row, []byte{'\t'})
		fields := strings.Fields(string(header))
		if !ok || len(fields) != 3 || !gitSHARe.MatchString(fields[2]) {
			return "", importFailure("invalid_git_tree")
		}
		if !utf8.Valid(name) || fields[1] != "blob" || fields[0] != "100644" && fields[0] != "100755" {
			return "", importFailure("unsafe_git_entry")
		}
		if allowedImportWorkspacePath(string(name)) {
			index.Write(row)
			index.WriteByte(0)
		}
	}
	if _, err = g.git(ctx, "read-tree", "--empty"); err != nil {
		return "", err
	}
	if index.Len() > 0 {
		if _, err = g.run(ctx, index.Bytes(), 1024, "update-index", "-z", "--index-info"); err != nil {
			return "", err
		}
	}
	return g.git(ctx, "write-tree")
}

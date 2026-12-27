package workspace

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const (
	bootstrapFile = "BOOTSTRAP.md"
	// Stock first-run BOOTSTRAP.md SHA-256 digests accepted on completion:
	// legacy TOOLS.md cross-reference and converged single-file AGENTS.md cross-reference.
	stockBootstrapLegacySHA256                  = "76b3f23c6b5965c5d3c25cf41d4919703b1ca966754cba1235ba6cbfc8ba8ce8"
	stockBootstrapSingleFileSHA256              = "a849b737c9da418cd593d66b178e5c395587c9fb0f2e9e9a0644a5c1e2eb623d"
	ErrOnboardingConflict          GitErrorCode = "ONBOARDING_CONFLICT"
)

var stockBootstrapDigests = []string{
	stockBootstrapLegacySHA256,
	stockBootstrapSingleFileSHA256,
}

// Called under the workspace mutation lease, only on explicit completion.
// Never let a caller specify the path or accepted template digest.
func retireStockBootstrap(ctx context.Context, runner GitRunner, dir string, expectedSHA256s ...string) *GitError {
	refuse := &GitError{Code: ErrOnboardingConflict}
	m, managed := customerCheckout(dir)
	if !managed || m.project || !m.bind(dir) || m.repo != "workspace" || m.id != nil {
		return refuse
	}
	tree, e := runner(ctx, dir, []string{"ls-tree", "-z", "HEAD", "--", bootstrapFile}, "", DefaultGitTimeout)
	if e != nil {
		return e
	}
	index, e := runner(ctx, dir, []string{"ls-files", "--stage", "-z", "--", bootstrapFile}, "", DefaultGitTimeout)
	if e != nil {
		return e
	}
	path := filepath.Join(dir, bootstrapFile)
	info, err := os.Lstat(path)
	// Allow a retry after either staging removal or committing locally.
	removed := os.IsNotExist(err) && index == ""
	if removed && tree == "" {
		return nil
	}
	oid := strings.TrimSuffix(strings.TrimPrefix(tree, "100644 blob "), "\t"+bootstrapFile+"\x00")
	if !fullCommitHashRe.MatchString(oid) || tree != "100644 blob "+oid+"\t"+bootstrapFile+"\x00" {
		return refuse
	}
	original, e := runner(ctx, dir, []string{"cat-file", "blob", oid}, "", DefaultGitTimeout)
	if e != nil {
		return e
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(original)))
	matched := false
	for _, allowed := range expectedSHA256s {
		if allowed != "" && digest == allowed {
			matched = true
			break
		}
	}
	if !matched {
		return refuse
	}
	if removed {
		return nil
	}
	if index != "100644 "+oid+" 0\t"+bootstrapFile+"\x00" {
		return refuse
	}
	if os.IsNotExist(err) {
		_, e = runner(ctx, dir, []string{"rm", "--cached", "--", bootstrapFile}, "", DefaultGitTimeout)
		return e
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(original)) {
		return refuse
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Nlink != 1 {
		return refuse
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return refuse
	}
	defer f.Close()
	current, err := f.Stat()
	if err != nil || !current.Mode().IsRegular() || snapFromInfo(current) != snapFromInfo(info) {
		return refuse
	}
	content, err := io.ReadAll(io.LimitReader(f, int64(len(original))+1))
	if err != nil || string(content) != original {
		return refuse
	}
	current, err = os.Lstat(path)
	if err != nil || snapFromInfo(current) != snapFromInfo(info) {
		return refuse
	}
	// Keep Git's own final staged and unstaged modification checks.
	_, e = runner(ctx, dir, []string{"rm", "--", bootstrapFile}, "", DefaultGitTimeout)
	return e
}

func verifyOnboardingComplete(ctx context.Context, runner GitRunner, dir, commit string) *GitError {
	tree, e := runner(ctx, dir, []string{"ls-tree", "-z", commit, "--", bootstrapFile}, "", DefaultGitTimeout)
	if e != nil {
		return e
	}
	if _, err := os.Lstat(filepath.Join(dir, bootstrapFile)); !os.IsNotExist(err) || tree != "" {
		return &GitError{Code: ErrOnboardingConflict}
	}
	return nil
}

package workspace

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/jstext"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/logging"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/workspacegit"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/workspacelease"
)

const (
	MaxGitOutputBytes        = 4 * 1024 * 1024
	DefaultGitTimeout        = 5 * time.Second
	DefaultGitPushTimeout    = 60 * time.Second
	DefaultGitCommitTimeout  = 30 * time.Second
	OpenClawScratchPath      = ".openclaw/tmp"
	endOfOptions             = "--end-of-options"
	githubPublishRequiredMsg = "GitHub project changes must be published through a pull request"
	checkpointConflictMsg    = "the project has newer commits that change the same files; merge the fetched branch, resolve the conflicts, git add the files and save again"
	unfinishedJoinNote       = "octogee-unfinished-join"
	joinBlockedMsg           = "newer commits replace files that are not saved in this checkout; save again, and move away the ones that stay unsaved"
	mergeByHandMsg           = "the project has newer commits and this checkout has its own; run git merge %s, resolve any conflicts, git add the files and save again"
	changedDuringSaveMsg     = "the checkout changed during the save; save again"
	openMergeMsg             = "a merge or rebase is open in this checkout; resolve its files and git add them, finish or abort a rebase, then save again"
	unfinishedMergeMsg       = "newer commits were only partly written to this checkout; compare these files with git diff HEAD, restore only what you did not write (for a new file git rm --cached, then delete it) or commit it, then save again"
)

var (
	safeSlugRe             = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	usernameRe             = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	projectIDRe            = regexp.MustCompile(`^[a-z0-9]+$`)
	safeRefRe              = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
	fullCommitHashRe       = regexp.MustCompile(`^[0-9a-f]{40}$`)
	githubCheckpointRepoRe = regexp.MustCompile(`^github_checkpoint_([a-f0-9]{32})$`)
	githubOwnerRe          = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
	githubRepoRe           = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
	reservedUsernames      = map[string]bool{"town-square": true, "off-topic": true, "general": true, "coach": true, "admin": true, "proj": true, "community": true}
	reservedTeamPrefixes   = []string{"admin", "api", "channel", "claim", "error", "files", "help", "landing", "login", "mfa", "oauth", "plug", "plugins", "post", "signup", "boards", "playbooks"}
	githubProjectMetaPaths = []string{".files/manifest.json", ".octogee/avatar.svg"}
)

type GitErrorCode string

const (
	ErrNotARepo           GitErrorCode = "NOT_A_REPO"
	ErrCustomerDirMissing GitErrorCode = "CUSTOMER_DIR_MISSING"
	ErrTimeout            GitErrorCode = "TIMEOUT"
	ErrGitFailed          GitErrorCode = "GIT_FAILED"
	ErrOutputTooLarge     GitErrorCode = "OUTPUT_TOO_LARGE"
	ErrWorkspaceBusy      GitErrorCode = "WORKSPACE_BUSY"
	ErrBlobDiversion      GitErrorCode = "BLOB_DIVERSION_FAILED"
	ErrRepoMismatch       GitErrorCode = "REPOSITORY_MISMATCH"
	ErrInternal           GitErrorCode = "INTERNAL"
	ErrUnfinishedMerge    GitErrorCode = "UNFINISHED_MERGE"
)

type GitError struct {
	Code       GitErrorCode
	Cwd        string
	Status     int
	Stderr     string
	DurationMs int64
	Cap        int
	Message    string
	Paths      []string
	Expected   *int64
	Recorded   *int64
}

func (e *GitError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("%s: %s", e.Code, e.Message)
	}
	return string(e.Code)
}

type CheckoutRepository struct {
	Kind string `json:"kind"`
	ID   *int64 `json:"id,omitempty"`
}

func ParseCheckoutRepository(m map[string]any) (CheckoutRepository, bool) {
	if m == nil {
		return CheckoutRepository{}, false
	}
	kind, _ := m["kind"].(string)
	switch kind {
	case "workspace", "unrecorded-project", "project-checkpoint", "github-checkout":
		if _, present := m["id"]; present {
			return CheckoutRepository{}, false
		}
		return CheckoutRepository{Kind: kind}, true
	case "repository":
		rawID, ok := m["id"]
		if !ok {
			return CheckoutRepository{}, false
		}
		var id int64
		switch v := rawID.(type) {
		case float64:
			id = int64(v)
			if float64(id) != v {
				return CheckoutRepository{}, false
			}
		case int64:
			id = v
		case int:
			id = int64(v)
		default:
			return CheckoutRepository{}, false
		}
		if id < 1 || id >= 1<<53 {
			return CheckoutRepository{}, false
		}
		return CheckoutRepository{Kind: kind, ID: &id}, true
	default:
		return CheckoutRepository{}, false
	}
}

type StatusEntry struct {
	Path   string `json:"path"`
	Change string `json:"change"`
}

type LogEntry struct {
	SHA     string `json:"sha"`
	Author  string `json:"author"`
	TS      int64  `json:"ts"`
	Subject string `json:"subject"`
}

type BranchEntry struct {
	Name    string `json:"name"`
	Current bool   `json:"current"`
}

type CommitAuthor struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

type CommitResult struct {
	SHA   string `json:"sha"`
	Empty bool   `json:"empty"`
}

type CommitPreparation struct {
	ExcludePaths []string
	Err          *GitError
}

type CommitAndPushOptions struct {
	Message                   string
	Author                    CommitAuthor
	BeforeCommit              func() CommitPreparation
	AssertCurrent             func() error
	Repository                CheckoutRepository
	SkipRemoteSyncWhenClean   bool
	ExpectedCleanRemoteCommit string
	CompleteOnboarding        bool
}

type CommitAndPushResult struct {
	Committed       bool   `json:"committed"`
	Pushed          bool   `json:"pushed"`
	NothingToCommit bool   `json:"nothingToCommit"`
	Commit          string `json:"commit,omitempty"`
	PushError       string `json:"pushError,omitempty"`
}

func IsSafeSlug(slug string) bool {
	return safeSlugRe.MatchString(slug)
}

func IsValidUsername(name string) bool {
	if len(name) < 2 || len(name) > 24 || !usernameRe.MatchString(name) {
		return false
	}
	if reservedUsernames[name] {
		return false
	}
	for _, p := range reservedTeamPrefixes {
		if strings.HasPrefix(name, p) {
			return false
		}
	}
	for _, seg := range strings.Split(name, "-") {
		if reservedUsernames[seg] {
			return false
		}
	}
	return true
}

func IsValidProjectID(id string) bool {
	return len(id) >= 1 && len(id) <= 16 && projectIDRe.MatchString(id)
}

func IsSafeRelativePath(p string) bool {
	if p == "" || len(p) > 1024 || strings.HasPrefix(p, "/") || strings.ContainsRune(p, '\x00') {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return false
		}
	}
	return true
}

func IsSafeRefName(ref string) bool {
	if ref == "" || len(ref) > 250 || strings.HasPrefix(ref, "-") {
		return false
	}
	return safeRefRe.MatchString(ref)
}

func GithubCheckpointBranch(repo string) string {
	m := githubCheckpointRepoRe.FindStringSubmatch(repo)
	if len(m) == 2 {
		return "octogee-" + m[1]
	}
	return ""
}

func ResolveUserDir(usersRoot, slug string) (string, bool) {
	if !IsSafeSlug(slug) {
		return "", false
	}
	return verifyGitDir(usersRoot, []string{slug})
}

func ResolveProjectDir(usersRoot, slug, projectSlug string) (string, bool) {
	if !IsSafeSlug(slug) || !IsSafeSlug(projectSlug) {
		return "", false
	}
	return verifyGitDir(usersRoot, []string{slug, "projects", projectSlug})
}

func verifyGitDir(usersRoot string, parts []string) (string, bool) {
	root, err := filepath.Abs(usersRoot)
	if err != nil {
		return "", false
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() {
		return "", false
	}
	prefix := root
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	dir := root
	for _, part := range parts {
		dir = filepath.Clean(filepath.Join(dir, part))
		if !strings.HasPrefix(dir, prefix) {
			return "", false
		}
		st, err := os.Lstat(dir)
		if err != nil || !st.IsDir() {
			return "", false
		}
	}
	metaPath := filepath.Clean(filepath.Join(dir, ".git"))
	if !strings.HasPrefix(metaPath, prefix) {
		return "", false
	}
	mst, err := os.Lstat(metaPath)
	if err != nil {
		return "", false
	}
	if mst.IsDir() || mst.Mode().IsRegular() {
		return dir, true
	}
	return "", false
}

func WorkspaceGitHardeningPins() []string {
	return []string{
		"-c", "protocol.file.allow=never",
		"-c", "protocol.ext.allow=never",
		"-c", "core.symlinks=false",
		"-c", "core.fsmonitor=false",
		"-c", "gc.auto=0",
		"-c", "core.hooksPath=/dev/null",
		"-c", "credential.helper=",
		"-c", "http.followRedirects=false",
		"-c", "protocol.allow=never",
		"-c", "protocol.http.allow=always",
		"-c", "protocol.https.allow=always",
	}
}

func WorkspaceGitEnv(source map[string]string, targetDir string) []string {
	env := make(map[string]string, len(source)+8)
	for k, v := range source {
		if k == "GIT_DIR" || k == "GIT_WORK_TREE" || k == "GIT_INDEX_FILE" ||
			k == "GIT_OBJECT_DIRECTORY" || k == "GIT_ALTERNATE_OBJECT_DIRECTORIES" ||
			k == "GIT_CONFIG" || k == "GIT_CONFIG_COUNT" || k == "GIT_CONFIG_PARAMETERS" ||
			strings.HasPrefix(k, "GIT_CONFIG_KEY_") || strings.HasPrefix(k, "GIT_CONFIG_VALUE_") ||
			k == "GIT_EXTERNAL_DIFF" || k == "GIT_SSH" || k == "GIT_SSH_COMMAND" {
			continue
		}
		env[k] = v
	}
	if _, ok := env["PATH"]; !ok {
		env["PATH"] = "/usr/local/bin:/usr/bin:/bin"
	}
	env["GIT_CONFIG_NOSYSTEM"] = "1"
	env["GIT_CONFIG_GLOBAL"] = "/dev/null"
	env["GIT_NO_REPLACE_OBJECTS"] = "1"
	env["GIT_TERMINAL_PROMPT"] = "0"
	_ = targetDir
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

func envSliceFromOS() map[string]string {
	out := make(map[string]string)
	for _, entry := range os.Environ() {
		if idx := strings.IndexByte(entry, '='); idx > 0 {
			out[entry[:idx]] = entry[idx+1:]
		}
	}
	return out
}

type GitRunner func(ctx context.Context, cwd string, args []string, stdin string, timeout time.Duration) (string, *GitError)

func DefaultGitRunner(ctx context.Context, cwd string, args []string, stdin string, timeout time.Duration) (string, *GitError) {
	if timeout <= 0 {
		timeout = DefaultGitTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if len(args) == 0 {
		return "", &GitError{Code: ErrInternal, Message: "missing git subcommand"}
	}
	switch args[0] {
	case "status", "diff", "diff-tree", "log", "branch", "switch", "add", "reset", "rm", "rev-parse", "ls-files", "ls-remote", "push", "ls-tree", "cat-file", "fetch", "merge-base", "merge", "merge-tree":
	case "-c":
		if len(args) < 5 || !strings.HasPrefix(args[1], "user.name=") || args[2] != "-c" || !strings.HasPrefix(args[3], "user.email=") || (args[4] != "commit" && args[4] != "commit-tree") {
			return "", &GitError{Code: ErrInternal, Message: "invalid git identity options"}
		}
	default:
		return "", &GitError{Code: ErrInternal, Message: "unsupported workspace git command"}
	}
	cmd := exec.CommandContext(runCtx, "git", append(WorkspaceGitHardeningPins(), CheckoutGitDirArgs(cwd)...)...)
	cmd.Args = append(cmd.Args, args...)
	// Git removes its lock files when it is asked to stop, not when it is killed.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	cmd.Dir = cwd
	env, accessErr := workspaceCommandEnv(runCtx, cwd, args[0], WorkspaceGitEnv(envSliceFromOS(), cwd))
	if accessErr != nil {
		return "", &GitError{Code: ErrInternal, Cwd: cwd, Message: accessErr.Error()}
	}
	cmd.Env = env
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &limitedWriter{buf: &stdoutBuf, max: MaxGitOutputBytes + 1}
	cmd.Stderr = &limitedWriter{buf: &stderrBuf, max: 64 * 1024}

	started := time.Now()
	err := cmd.Run()
	if stdoutBuf.Len() > MaxGitOutputBytes {
		return "", &GitError{Code: ErrOutputTooLarge, Cwd: cwd, Cap: MaxGitOutputBytes}
	}
	if runCtx.Err() == context.DeadlineExceeded {
		return "", &GitError{Code: ErrTimeout, Cwd: cwd, DurationMs: time.Since(started).Milliseconds()}
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return "", &GitError{
				Code:   ErrGitFailed,
				Cwd:    cwd,
				Status: exitErr.ExitCode(),
				Stderr: strings.TrimSpace(stderrBuf.String()),
			}
		}
		return "", &GitError{Code: ErrInternal, Cwd: cwd, Message: err.Error()}
	}
	return stdoutBuf.String(), nil
}

type limitedWriter struct {
	buf *bytes.Buffer
	max int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	rem := l.max - l.buf.Len()
	if rem > 0 {
		if len(p) <= rem {
			l.buf.Write(p)
		} else {
			l.buf.Write(p[:rem])
		}
	}
	return len(p), nil
}

func ParsePorcelain(stdout string) []StatusEntry {
	entries := []StatusEntry{}
	tokens := strings.Split(stdout, "\x00")
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if len(tok) < 4 {
			continue
		}
		xy := tok[:2]
		filePath := tok[3:]
		if xy[0] == 'R' || xy[1] == 'R' {
			if i+1 < len(tokens) {
				i++
			}
		}
		change := "modified"
		switch {
		case xy == "??":
			change = "untracked"
		case xy[0] == 'R' || xy[1] == 'R':
			change = "renamed"
		case xy[0] == 'A' || xy[1] == 'A':
			change = "added"
		case xy[0] == 'D' || xy[1] == 'D':
			change = "deleted"
		}
		entries = append(entries, StatusEntry{Path: filePath, Change: change})
	}
	return entries
}

const (
	workspaceMounted     = ".system/.mounted"
	workspaceMigratingIn = ".system/.migrating-in"
)

func WorkspaceExcludedPaths(dir string) []string {
	if filepath.Base(filepath.Dir(dir)) == "projects" {
		return []string{OpenClawScratchPath}
	}
	return []string{OpenClawScratchPath, "projects", strings.Join(ProjectAgentWorkspaceParts, "/"), workspaceMounted, workspaceMigratingIn}
}

func excludedPathspecs(dir string) []string {
	var specs []string
	for _, p := range WorkspaceExcludedPaths(dir) {
		specs = append(specs, ":(exclude,literal)"+p)
	}
	return specs
}

func GitStatus(ctx context.Context, runner GitRunner, dir string, untrackedAll bool) ([]StatusEntry, *GitError) {
	if runner == nil {
		runner = DefaultGitRunner
	}
	args := []string{"status", "--porcelain=v1", "-z"}
	if untrackedAll {
		args = append(args, "-uall")
	}
	args = append(append(args, "--"), excludedPathspecs(dir)...)
	out, gerr := runner(ctx, dir, args, "", DefaultGitTimeout)
	if gerr != nil {
		return nil, gerr
	}
	return ParsePorcelain(out), nil
}

func GitDiff(ctx context.Context, runner GitRunner, dir, filePath, ref string) (string, *GitError) {
	if runner == nil {
		runner = DefaultGitRunner
	}
	if ref == "" {
		ref = "HEAD"
	}
	args := []string{"diff", "--no-color", "--no-ext-diff", endOfOptions, ref}
	if filePath != "" {
		args = append(args, "--", filePath)
	}
	return runner(ctx, dir, args, "", DefaultGitTimeout)
}

func GitCommitDiff(ctx context.Context, runner GitRunner, dir, sha string) (string, *GitError) {
	if runner == nil {
		runner = DefaultGitRunner
	}
	args := []string{"diff-tree", "--no-commit-id", "--no-color", "--no-ext-diff", "-p", "-r", "--root", endOfOptions, sha}
	return runner(ctx, dir, args, "", DefaultGitTimeout)
}

func GitLog(ctx context.Context, runner GitRunner, dir string, limit int, branch string) ([]LogEntry, *GitError) {
	if runner == nil {
		runner = DefaultGitRunner
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	const fmtStr = "%H\x1f%aN\x1f%ct\x1f%s\x1e"
	args := []string{"log", "--no-ext-diff", fmt.Sprintf("-n%d", limit), "--pretty=format:" + fmtStr, endOfOptions}
	if branch != "" {
		args = append(args, branch)
	}
	out, gerr := runner(ctx, dir, args, "", DefaultGitTimeout)
	if gerr != nil {
		return nil, gerr
	}
	entries := []LogEntry{}
	for _, rec := range strings.Split(out, "\x1e") {
		if rec == "" {
			continue
		}
		parts := strings.Split(rec, "\x1f")
		if len(parts) < 4 {
			continue
		}
		ts, _ := strconv.ParseInt(strings.TrimSpace(parts[2]), 10, 64)
		entries = append(entries, LogEntry{
			SHA:     strings.TrimSpace(parts[0]),
			Author:  parts[1],
			TS:      ts,
			Subject: parts[3],
		})
	}
	return entries, nil
}

func GitBranches(ctx context.Context, runner GitRunner, dir string) ([]BranchEntry, *GitError) {
	if runner == nil {
		runner = DefaultGitRunner
	}
	out, gerr := runner(ctx, dir, []string{"branch", "--list", "--format=%(refname:short)\t%(HEAD)"}, "", DefaultGitTimeout)
	if gerr != nil {
		return nil, gerr
	}
	entries := []BranchEntry{}
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 2)
		if len(parts) != 2 {
			continue
		}
		entries = append(entries, BranchEntry{
			Name:    parts[0],
			Current: strings.TrimSpace(parts[1]) == "*",
		})
	}
	return entries, nil
}

func GitCheckout(ctx context.Context, runner GitRunner, dir, branch string, create bool) *GitError {
	if runner == nil {
		runner = DefaultGitRunner
	}
	if cp := checkpointBranchFromDir(dir); cp != "" && (create || branch != cp) {
		return &GitError{Code: ErrInternal, Message: fmt.Sprintf("Project checkpoint requires branch %s", cp)}
	}
	if branch == "" || len(branch) > 250 || strings.HasPrefix(branch, "-") {
		return &GitError{Code: ErrInternal, Message: "branch name empty, too long, or leading-dash"}
	}
	args := []string{"switch", "--", branch}
	if create {
		args = []string{"switch", "-c", branch}
	}
	_, gerr := runner(ctx, dir, args, "", DefaultGitTimeout)
	return gerr
}

func gitMetadataDir(dir string) (string, bool) {
	gitPath := filepath.Join(dir, ".git")
	st, err := os.Lstat(gitPath)
	if err != nil {
		return "", false
	}
	gitDir := gitPath
	if m, managed := customerCheckout(dir); managed {
		gitDir = m.metadata
	} else if st.Mode().IsRegular() {
		raw, err := os.ReadFile(gitPath)
		if err != nil {
			return "", false
		}
		txt := strings.TrimSpace(string(raw))
		if !strings.HasPrefix(txt, "gitdir: ") {
			return "", false
		}
		target := strings.TrimSpace(strings.TrimPrefix(txt, "gitdir: "))
		if !filepath.IsAbs(target) {
			target = filepath.Join(dir, target)
		}
		gitDir = target
	}
	return gitDir, true
}

func readGitMetadataText(dir, rel string) (string, bool) {
	gitDir, ok := gitMetadataDir(dir)
	if !ok {
		return "", false
	}
	data, err := os.ReadFile(filepath.Join(gitDir, rel))
	if err != nil {
		return "", false
	}
	return string(data), true
}

func checkpointBranchFromDir(dir string) string {
	if m, managed := customerCheckout(dir); managed && m.bind(dir) {
		return GithubCheckpointBranch(m.repo)
	}
	raw, ok := readGitMetadataText(dir, "octogee-checkpoint-branch")
	if !ok {
		return ""
	}
	b := strings.TrimSpace(raw)
	if strings.HasPrefix(b, "octogee-") && len(b) == len("octogee-")+32 {
		return b
	}
	return ""
}

func IsGithubProjectCheckpoint(dir string) bool {
	return checkpointBranchFromDir(dir) != ""
}

// The broker can identify a GitHub checkout without issuing a token.
// Legacy callers also rely on the checkout itself to identify GitHub.
func (repo CheckoutRepository) requiresPullRequest(dir string) bool {
	return repo.Kind == "github-checkout" || IsTrustedGithubUserCheckout(dir)
}

// reservedPaths are the files that saves of this checkout never commit.
func (repo CheckoutRepository) reservedPaths(dir string) []string {
	if checkpointBranchFromDir(dir) != "" || repo.requiresPullRequest(dir) {
		return githubProjectMetaPaths
	}
	return nil
}

func IsTrustedGithubUserCheckout(dir string) bool {
	cfg, ok := readGitMetadataText(dir, "config")
	if !ok {
		return false
	}
	for _, line := range strings.Split(cfg, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "url = https://github.com/") {
			return true
		}
	}
	return false
}

func IsTrustedGiteaUserCheckout(dir, repo string) bool {
	if m, managed := customerCheckout(dir); managed {
		return m.bind(dir) && m.repo == repo
	}
	cfg, ok := readGitMetadataText(dir, "config")
	if !ok {
		return false
	}
	if cp := checkpointBranchFromDir(dir); cp != "" {
		return GithubCheckpointBranch(repo) == cp && strings.Contains(cfg, "url = ")
	}
	for _, line := range strings.Split(cfg, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "url = ") {
			rawURL := strings.TrimSpace(strings.TrimPrefix(trimmed, "url = "))
			if strings.HasSuffix(rawURL, "/"+repo+".git") || strings.HasSuffix(rawURL, "/"+repo) {
				return true
			}
		}
	}
	return false
}

func RequireCheckoutRepository(dir string, repo CheckoutRepository) *GitError {
	if repo.Kind == "" {
		return nil
	}
	m, managed := customerCheckout(dir)
	if repo.Kind == "workspace" {
		if managed && m.project {
			return &GitError{Code: ErrInternal, Cwd: dir, Message: "a project checkout cannot be written as the workspace repository"}
		}
		return nil
	}
	if repo.Kind == "repository" && (!managed || !m.project || repo.ID == nil || !m.bind(dir)) {
		return &GitError{Code: ErrInternal, Cwd: dir, Message: "repository binding requires a canonical Gitea checkout"}
	}
	if managed && repo.Kind != "repository" {
		// Even an unbound project must not reuse an existing numbered checkout.
		m.readReceipt()
	}
	if (repo.ID == nil) != (m.id == nil) || (repo.ID != nil && *repo.ID != *m.id) {
		return &GitError{Code: ErrRepoMismatch, Cwd: dir, Expected: repo.ID, Recorded: m.id}
	}
	return nil
}

func AcquireWorkspaceMutationLease(dir string) (func(), bool) {
	return acquireWorkspaceMutationLease(dir, customersRoot())
}

func acquireWorkspaceMutationLease(dir, root string) (func(), bool) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, false
	}
	lease, err := workspacelease.Acquire(abs, root)
	if err != nil || lease == nil {
		return nil, false
	}
	var once sync.Once
	return func() { once.Do(func() { _ = lease.Release() }) }, true
}

// A mounted workspace can predate the supervisor's clone-time checks.
// Validate before staging any edits. A staged change also requires checking
// HEAD, since the index may already have lost the original marker contents.
func checkMarkerRemoval(ctx context.Context, runner GitRunner, dir string) *GitError {
	run := func(args ...string) (string, *GitError) {
		return runner(ctx, dir, append(args, "--", workspaceMounted, workspaceMigratingIn), "", DefaultGitTimeout)
	}
	refuse := &GitError{Code: ErrInternal, Message: "workspace contains an unexpected runtime marker"}
	index, gerr := run("ls-files", "--stage", "-z")
	if gerr != nil {
		return gerr
	}
	paths, err := workspacegit.EmptyRuntimeMarkers(index, workspaceMounted, workspaceMigratingIn)
	if err != nil {
		return refuse
	}
	for _, name := range paths {
		info, e := os.Lstat(filepath.Join(dir, name))
		if !os.IsNotExist(e) && (e != nil || !info.Mode().IsRegular() || info.Size() != 0) {
			return refuse
		}
	}
	staged, gerr := run("diff", "--cached", "--name-only", "-z")
	if gerr != nil || staged == "" {
		return gerr
	}
	tree, gerr := run("ls-tree", "-z", "HEAD")
	if gerr != nil {
		return gerr
	}
	if _, err := workspacegit.EmptyRuntimeMarkers(tree, workspaceMounted, workspaceMigratingIn); err != nil {
		return refuse
	}
	return nil
}

func GitCommit(ctx context.Context, runner GitRunner, dir, message string, author CommitAuthor, excludePaths []string, repo CheckoutRepository) (CommitResult, *GitError) {
	if runner == nil {
		runner = DefaultGitRunner
	}
	if gerr := RequireCheckoutRepository(dir, repo); gerr != nil {
		return CommitResult{}, gerr
	}
	msg := strings.TrimSpace(message)
	if msg == "" || jstext.Length(msg) > 5000 {
		return CommitResult{}, &GitError{Code: ErrInternal, Message: "commit message empty or too long"}
	}

	cp := checkpointBranchFromDir(dir)
	if cp != "" {
		cur, gerr := runner(ctx, dir, []string{"branch", "--show-current"}, "", DefaultGitTimeout)
		if gerr != nil {
			return CommitResult{}, gerr
		}
		if strings.TrimSpace(cur) != cp {
			return CommitResult{}, &GitError{Code: ErrInternal, Message: fmt.Sprintf("Project checkpoint requires branch %s", cp)}
		}
	}

	if repo.Kind == "workspace" {
		if err := checkMarkerRemoval(ctx, runner, dir); err != nil {
			return CommitResult{}, err
		}
	}
	excludedSet := map[string]bool{}
	for _, p := range append(WorkspaceExcludedPaths(dir), excludePaths...) {
		if p != "" {
			excludedSet[p] = true
		}
	}
	excluded := make([]string, 0, len(excludedSet))
	for k := range excludedSet {
		excluded = append(excluded, k)
	}
	reserved := repo.reservedPaths(dir)

	lsArgs := []string{"ls-files", "--modified", "--deleted", "--others", "--exclude-standard", "-z", "--", "."}
	for _, p := range excluded {
		lsArgs = append(lsArgs, ":(exclude,literal)"+p)
	}
	for _, p := range reserved {
		lsArgs = append(lsArgs, ":(exclude,literal)"+p)
	}
	changesOut, gerr := runner(ctx, dir, lsArgs, "", DefaultGitTimeout)
	if gerr != nil {
		return CommitResult{}, gerr
	}
	seen := map[string]bool{}
	var paths []string
	for _, p := range strings.Split(changesOut, "\x00") {
		if p != "" && !strings.HasSuffix(p, "/") && !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}
	// Staging would mark conflicted files as resolved.
	if gerr := refuseUnsettledCheckout(ctx, runner, dir, repo); gerr != nil {
		return CommitResult{}, gerr
	}
	_, merging := readGitMetadataText(dir, "MERGE_HEAD")
	if len(paths) > 0 {
		var pathspec strings.Builder
		for _, p := range paths {
			pathspec.WriteString(":(literal)")
			pathspec.WriteString(p)
			pathspec.WriteByte(0)
		}
		if _, gerr := runner(ctx, dir, []string{"add", "-A", "--pathspec-from-file=-", "--pathspec-file-nul"}, pathspec.String(), DefaultGitTimeout); gerr != nil {
			return CommitResult{}, gerr
		}
	}
	fromRemote := false
	if len(reserved) > 0 {
		args := append([]string{"reset", "-q", "HEAD", "--"}, reserved...)
		_, _ = runner(ctx, dir, args, "", DefaultGitTimeout)
		if merging && cp != "" {
			fromRemote, gerr = containsCommit(ctx, runner, dir, "MERGE_HEAD", "refs/remotes/origin/"+cp)
			if gerr != nil && !unreadableCommit(gerr) {
				return CommitResult{}, gerr
			}
		}
		if fromRemote {
			// The reset also dropped what the private branch changed in them.
			// Another local branch is no source for these files.
			args = append([]string{"diff", "--name-only", "--no-renames", "-z", "HEAD...MERGE_HEAD", "--"}, reserved...)
			theirs, gerr := runner(ctx, dir, args, "", DefaultGitTimeout)
			if gerr != nil {
				return CommitResult{}, gerr
			}
			if theirs = strings.TrimSuffix(theirs, "\x00"); theirs != "" {
				args = append([]string{"reset", "-q", "MERGE_HEAD", "--"}, strings.Split(theirs, "\x00")...)
				if _, gerr := runner(ctx, dir, args, "", DefaultGitTimeout); gerr != nil {
					return CommitResult{}, gerr
				}
			}
		}
	}
	if len(excluded) > 0 {
		// The supervisor keeps tracked legacy runtime markers out of the
		// worktree using skip-worktree. Remove those index entries too.
		args := []string{"rm", "-r", "--cached", "--sparse", "--ignore-unmatch", "--"}
		for _, p := range excluded {
			args = append(args, ":(literal)"+p)
		}
		if _, gerr := runner(ctx, dir, args, "", DefaultGitTimeout); gerr != nil {
			return CommitResult{}, gerr
		}
	}

	cachedOut, gerr := runner(ctx, dir, []string{"diff", "--cached", "--name-only", "-z"}, "", DefaultGitTimeout)
	if gerr != nil {
		return CommitResult{}, gerr
	}
	// A merge resolved in favour of this side changes no file, but its commit
	// still has to record that the other side is included. Another local branch
	// may differ only in reserved files, which must not enter the history.
	if cachedOut == "" && !(merging && (fromRemote || len(reserved) == 0)) {
		return CommitResult{Empty: true}, nil
	}

	_, gerr = runner(ctx, dir, []string{
		"-c", "user.name=" + author.Name,
		"-c", "user.email=" + author.Email,
		"commit", "--no-verify", "-m", msg,
	}, "", DefaultGitCommitTimeout)
	if gerr != nil {
		return CommitResult{}, gerr
	}

	shaOut, gerr := runner(ctx, dir, []string{"rev-parse", "HEAD"}, "", DefaultGitTimeout)
	if gerr != nil {
		return CommitResult{}, gerr
	}
	return CommitResult{SHA: strings.TrimSpace(shaOut), Empty: false}, nil
}

func GitHeadCommit(ctx context.Context, runner GitRunner, dir string) (string, *GitError) {
	if runner == nil {
		runner = DefaultGitRunner
	}
	out, gerr := runner(ctx, dir, []string{"rev-parse", "--verify", "HEAD^{commit}"}, "", DefaultGitTimeout)
	if gerr != nil {
		return "", gerr
	}
	c := strings.TrimSpace(out)
	if !fullCommitHashRe.MatchString(c) {
		return "", &GitError{Code: ErrInternal, Message: "HEAD is not a full 40-character commit hash"}
	}
	return c, nil
}

func GitPush(ctx context.Context, runner GitRunner, dir, branch string, setUpstream bool, commit string, repo CheckoutRepository) *GitError {
	if runner == nil {
		runner = DefaultGitRunner
	}
	if gerr := RequireCheckoutRepository(dir, repo); gerr != nil {
		return gerr
	}
	if repo.requiresPullRequest(dir) {
		return &GitError{Code: ErrInternal, Message: githubPublishRequiredMsg}
	}
	if cp := checkpointBranchFromDir(dir); cp != "" {
		if branch != "" && branch != cp {
			return &GitError{Code: ErrInternal, Message: fmt.Sprintf("Project checkpoint requires branch %s", cp)}
		}
		cur, gerr := runner(ctx, dir, []string{"branch", "--show-current"}, "", DefaultGitTimeout)
		if gerr != nil {
			return gerr
		}
		if strings.TrimSpace(cur) != cp {
			return &GitError{Code: ErrInternal, Message: fmt.Sprintf("Project checkpoint requires branch %s", cp)}
		}
		branch = cp
	}
	if commit != "" && (branch == "" || !fullCommitHashRe.MatchString(commit)) {
		return &GitError{Code: ErrInternal, Message: "pinned push requires a branch and a full commit hash"}
	}
	if branch != "" && !setUpstream {
		sha := commit
		if sha == "" {
			headOut, gerr := runner(ctx, dir, []string{"rev-parse", "HEAD"}, "", DefaultGitTimeout)
			if gerr != nil {
				return gerr
			}
			sha = strings.TrimSpace(headOut)
		}
		remoteOut, gerr := runner(ctx, dir, []string{"ls-remote", endOfOptions, "origin", "refs/heads/" + branch}, "", DefaultGitPushTimeout)
		if gerr != nil {
			return gerr
		}
		if fullCommitHashRe.MatchString(sha) && strings.TrimSpace(remoteOut) == sha+"\trefs/heads/"+branch {
			return nil
		}
		refspec := "HEAD:refs/heads/" + branch
		if commit != "" {
			refspec = commit + ":refs/heads/" + branch
		}
		_, gerr = runner(ctx, dir, []string{"push", endOfOptions, "origin", refspec}, "", DefaultGitPushTimeout)
		return gerr
	}
	args := []string{"push", endOfOptions}
	if branch != "" {
		args = []string{"push", "--set-upstream", endOfOptions, "origin", "HEAD:refs/heads/" + branch}
	}
	_, gerr := runner(ctx, dir, args, "", DefaultGitPushTimeout)
	return gerr
}

func checkCleanLocalCommit(ctx context.Context, runner GitRunner, dir string, repo CheckoutRepository) (bool, string, string, *GitError) {
	if runner == nil {
		runner = DefaultGitRunner
	}
	if gerr := RequireCheckoutRepository(dir, repo); gerr != nil {
		return false, "", "", gerr
	}
	if repo.requiresPullRequest(dir) {
		return false, "", "", nil
	}
	out, gerr := runner(ctx, dir, append([]string{"status", "--porcelain=v2", "--branch", "-z", "--untracked-files=all", "--"}, excludedPathspecs(dir)...), "", DefaultGitTimeout)
	if gerr != nil {
		return false, "", "", gerr
	}
	var oid, head, upstream, ab string
	for _, rec := range strings.Split(out, "\x00") {
		if rec == "" {
			continue
		}
		if !strings.HasPrefix(rec, "# ") {
			return false, "", "", nil
		}
		switch {
		case strings.HasPrefix(rec, "# branch.oid "):
			oid = strings.TrimPrefix(rec, "# branch.oid ")
		case strings.HasPrefix(rec, "# branch.head "):
			head = strings.TrimPrefix(rec, "# branch.head ")
		case strings.HasPrefix(rec, "# branch.upstream "):
			upstream = strings.TrimPrefix(rec, "# branch.upstream ")
		case strings.HasPrefix(rec, "# branch.ab "):
			ab = strings.TrimPrefix(rec, "# branch.ab ")
		}
	}
	if !fullCommitHashRe.MatchString(oid) || head == "" || head == "(detached)" || upstream == "" || ab != "+0 -0" {
		return false, "", "", nil
	}
	if repo.Kind == "workspace" {
		// A clean legacy checkout still needs one save to retire tracked markers.
		markers, err := runner(ctx, dir, []string{"ls-tree", oid, "--", workspaceMounted, workspaceMigratingIn}, "", DefaultGitTimeout)
		if err != nil || markers != "" {
			return false, "", "", err
		}
	}
	var remoteBranch string
	if cp := checkpointBranchFromDir(dir); cp != "" {
		if head == cp && upstream == "origin/"+cp {
			remoteBranch = cp
		}
	} else if strings.HasPrefix(upstream, "origin/") {
		remoteBranch = strings.TrimPrefix(upstream, "origin/")
	}
	if remoteBranch == "" {
		return false, "", "", nil
	}
	return true, oid, remoteBranch, nil
}

func CheckCleanAndSyncedWithOrigin(ctx context.Context, runner GitRunner, dir string, repo CheckoutRepository) (bool, string, *GitError) {
	if runner == nil {
		runner = DefaultGitRunner
	}
	clean, oid, remoteBranch, gerr := checkCleanLocalCommit(ctx, runner, dir, repo)
	if gerr != nil || !clean {
		return false, "", gerr
	}
	remOut, gerr := runner(ctx, dir, []string{"ls-remote", endOfOptions, "origin", "refs/heads/" + remoteBranch}, "", DefaultGitPushTimeout)
	if gerr != nil {
		return false, "", nil
	}
	if strings.TrimSpace(remOut) != oid+"\trefs/heads/"+remoteBranch {
		return false, "", nil
	}
	return true, oid, nil
}

func WorkspaceCommitIsRemoteHead(ctx context.Context, runner GitRunner, dir, repoName, commit string) bool {
	if runner == nil {
		runner = DefaultGitRunner
	}
	if !fullCommitHashRe.MatchString(commit) || !IsTrustedGiteaUserCheckout(dir, repoName) {
		return false
	}
	branch := GithubCheckpointBranch(repoName)
	if branch == "" {
		branch = "main"
	}
	remOut, gerr := runner(ctx, dir, []string{"ls-remote", endOfOptions, "origin", "refs/heads/" + branch}, "", DefaultGitPushTimeout)
	if gerr != nil {
		return false
	}
	return strings.TrimSpace(remOut) == commit+"\trefs/heads/"+branch
}

func ReadWorkspaceManifestAtCommit(ctx context.Context, runner GitRunner, dir, commit string) (string, bool, error) {
	if runner == nil {
		runner = DefaultGitRunner
	}
	if !fullCommitHashRe.MatchString(commit) {
		return "", false, errors.New("Workspace manifest requires an exact Git commit")
	}
	tree, gerr := runner(ctx, dir, []string{"ls-tree", commit, "--", ".files/manifest.json"}, "", DefaultGitTimeout)
	if gerr != nil {
		return "", false, errors.New("Workspace manifest tree could not be read")
	}
	if tree == "" {
		return "", false, nil
	}
	line := strings.TrimSpace(tree)
	parts := strings.SplitN(line, "\t", 2)
	if len(parts) != 2 || parts[1] != ".files/manifest.json" {
		return "", false, errors.New("Workspace manifest is not a regular Git blob")
	}
	fields := strings.Fields(parts[0])
	if len(fields) != 3 || (fields[0] != "100644" && fields[0] != "100755") || fields[1] != "blob" || !fullCommitHashRe.MatchString(fields[2]) {
		return "", false, errors.New("Workspace manifest is not a regular Git blob")
	}
	blob, gerr := runner(ctx, dir, []string{"cat-file", "blob", fields[2]}, "", DefaultGitTimeout)
	if gerr != nil {
		return "", false, errors.New("Workspace manifest blob could not be read")
	}
	return blob, true, nil
}

func describeGitError(err *GitError) string {
	switch err.Code {
	case ErrGitFailed:
		return fmt.Sprintf("git failed (status %d)", err.Status)
	case ErrTimeout:
		return "git timed out"
	case ErrNotARepo:
		return "not a git repository"
	case ErrWorkspaceBusy:
		return "workspace is busy"
	default:
		return string(err.Code)
	}
}

// refuseUnsettledCheckout stops a save that would stage conflict markers, or
// files of an interrupted join, as finished work.
func refuseUnsettledCheckout(ctx context.Context, runner GitRunner, dir string, repo CheckoutRepository) *GitError {
	if gitDir, ok := gitMetadataDir(dir); ok {
		for _, name := range []string{"rebase-merge", "rebase-apply"} {
			if _, err := os.Lstat(filepath.Join(gitDir, name)); err == nil {
				return &GitError{Code: ErrUnfinishedMerge, Cwd: dir, Message: openMergeMsg}
			}
		}
	}
	unmerged, gerr := runner(ctx, dir, []string{"ls-files", "--unmerged", "-z"}, "", DefaultGitTimeout)
	if gerr != nil {
		return gerr
	}
	if unmerged != "" {
		return &GitError{Code: ErrUnfinishedMerge, Cwd: dir, Message: openMergeMsg}
	}
	return refuseUnfinishedJoin(ctx, runner, dir, repo)
}

// containsCommit tells whether HEAD contains commit. A Git call that failed is
// an error, never a "no".
func containsCommit(ctx context.Context, runner GitRunner, dir, commit, head string) (bool, *GitError) {
	_, gerr := runner(ctx, dir, []string{"merge-base", "--is-ancestor", commit, head}, "", DefaultGitTimeout)
	if gerr != nil && gerr.Code == ErrGitFailed && gerr.Status == 1 {
		return false, nil
	}
	return gerr == nil, gerr
}

func unreadableCommit(gerr *GitError) bool {
	return gerr.Code == ErrGitFailed && gerr.Status == 128
}

// refuseUnfinishedJoin reads the note joinRemote keeps while it writes files:
// the commit it moves to, then the files. The note is obsolete once HEAD holds
// that commit or none of the files is unsaved. A note that cannot be read or
// does not end with an empty name was cut off and may mean any file.
func refuseUnfinishedJoin(ctx context.Context, runner GitRunner, dir string, repo CheckoutRepository) *GitError {
	gitDir, ok := gitMetadataDir(dir)
	if !ok {
		return nil
	}
	notePath := filepath.Join(gitDir, unfinishedJoinNote)
	note, err := os.ReadFile(notePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	target, paths, complete := strings.Cut(string(note), "\x00")
	complete = complete && err == nil && strings.HasSuffix(string(note), "\x00\x00") && fullCommitHashRe.MatchString(target)
	if complete {
		joined, gerr := containsCommit(ctx, runner, dir, target, "HEAD")
		// A crash can lose or damage the target. HEAD never moved to it then, and
		// the files decide.
		if gerr != nil && !unreadableCommit(gerr) {
			return gerr
		}
		if joined {
			_ = os.Remove(notePath)
			return nil
		}
	}
	args := append([]string{"status", "--porcelain=v1", "-z", "--untracked-files=all", "--no-renames", "--", "."}, excludedPathspecs(dir)...)
	for _, path := range repo.reservedPaths(dir) {
		args = append(args, ":(exclude,literal)"+path)
	}
	status, gerr := runner(ctx, dir, args, "", DefaultGitCommitTimeout)
	if gerr != nil {
		return gerr
	}
	written := map[string]bool{}
	for _, path := range strings.Split(paths, "\x00") {
		written[path] = true
	}
	var unsaved []string
	for _, row := range strings.Split(status, "\x00") {
		if len(row) > 3 && (!complete || written[row[3:]]) {
			unsaved = append(unsaved, row[3:])
		}
	}
	if len(unsaved) == 0 {
		_ = os.Remove(notePath)
		return nil
	}
	return &GitError{Code: ErrUnfinishedMerge, Cwd: dir, Message: unfinishedMergeMsg + ": " + firstPaths(unsaved), Paths: unsaved}
}

func firstPaths(paths []string) string {
	const shown = 5
	if len(paths) <= shown {
		return strings.Join(paths, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(paths[:shown], ", "), len(paths)-shown)
}

// joinRefusedUntouched explains a fast-forward that Git refused before it
// wrote any file. It is empty when files may have been written.
func joinRefusedUntouched(gerr *GitError) string {
	if gerr.Code != ErrGitFailed {
		return ""
	}
	has := func(text string) bool { return strings.Contains(gerr.Stderr, text) }
	switch {
	case has("would be overwritten by merge"), has("would be removed by merge"), has("would lose untracked files"):
		var names []string
		for _, line := range strings.Split(gerr.Stderr, "\n") {
			if name, ok := strings.CutPrefix(line, "\t"); ok {
				names = append(names, name)
			}
		}
		return joinBlockedMsg + ": " + firstPaths(names)
	case has("Not possible to fast-forward"), has("Unable to create") && has("index.lock") && !has("/refs/"):
		return changedDuringSaveMsg
	case has("not concluded your merge"):
		return openMergeMsg
	}
	return ""
}

// joinRemote brings the commits of remoteRef into the checkout. The result is
// made outside the working tree, so a conflict never reaches the files people
// work on and there is nothing to abort. Only the fast-forward to the finished
// result writes files, and Git refuses it before the first write when it would
// replace unsaved or ignored ones. An edit saved between that check and the
// write of the same file can still be lost.
//
// A GitHub-connected project is only fast-forwarded. When both sides have
// commits, whoever works in the checkout merges them.
//
// A fast-forward that is killed leaves some of its files behind. They are not
// restored, because new work may be among them; the note written beforehand
// makes the next save stop instead.
func joinRemote(ctx context.Context, runner GitRunner, dir, remoteRef string, author CommitAuthor, repo CheckoutRepository, private bool) (string, *GitError) {
	out, gerr := runner(ctx, dir, []string{"rev-parse", "--verify", "--quiet", remoteRef + "^{commit}"}, "", DefaultGitTimeout)
	if gerr != nil {
		if gerr.Code == ErrGitFailed && gerr.Status == 1 {
			return "", nil // The branch has not been pushed yet.
		}
		return describeGitError(gerr), nil
	}
	target := strings.TrimSpace(out)
	head, gerr := GitHeadCommit(ctx, runner, dir)
	if gerr != nil {
		return describeGitError(gerr), nil
	}
	joined, gerr := containsCommit(ctx, runner, dir, target, head)
	if joined || gerr != nil {
		if gerr != nil {
			return describeGitError(gerr), nil
		}
		return "", nil
	}
	forward, gerr := containsCommit(ctx, runner, dir, head, target)
	if gerr != nil {
		return describeGitError(gerr), nil
	}
	if !forward && private {
		return fmt.Sprintf(mergeByHandMsg, strings.TrimPrefix(remoteRef, "refs/remotes/")), nil
	}
	if !forward {
		tree, gerr := runner(ctx, dir, []string{"merge-tree", "--write-tree", "--no-messages", head, target}, "", DefaultGitCommitTimeout)
		if gerr != nil {
			if gerr.Code == ErrGitFailed && gerr.Status == 1 {
				return checkpointConflictMsg, nil
			}
			return describeGitError(gerr), nil
		}
		message := "Merge newer commits from " + strings.TrimPrefix(remoteRef, "refs/remotes/")
		out, gerr = runner(ctx, dir, []string{"-c", "user.name=" + author.Name, "-c", "user.email=" + author.Email, "commit-tree", strings.TrimSpace(tree), "-p", head, "-p", target, "-m", message}, "", DefaultGitTimeout)
		if gerr != nil {
			return describeGitError(gerr), nil
		}
		target = strings.TrimSpace(out)
	}
	paths, gerr := runner(ctx, dir, []string{"diff-tree", "-r", "--name-only", "--no-renames", "-z", head, target}, "", DefaultGitTimeout)
	if gerr != nil {
		if gerr.Code == ErrOutputTooLarge {
			return "newer commits change too many files to join them here; merge the fetched branch and save again", nil
		}
		return describeGitError(gerr), nil
	}
	// Tracked files that changed since the commit mean someone is working here.
	// A private branch still moves unless its commits touch those files, where
	// Git itself would bring a deleted one back.
	status, gerr := runner(ctx, dir, []string{"status", "--porcelain=v1", "-z", "--untracked-files=no", "--no-renames"}, "", DefaultGitCommitTimeout)
	if gerr != nil {
		return describeGitError(gerr), nil
	}
	incoming := map[string]bool{}
	for _, path := range strings.Split(paths, "\x00") {
		incoming[path] = !slices.Contains(githubProjectMetaPaths, path)
	}
	var changed []string
	for _, row := range strings.Split(status, "\x00") {
		if len(row) > 3 && (!private || incoming[row[3:]]) {
			changed = append(changed, row[3:])
		}
	}
	if len(changed) > 0 {
		return changedDuringSaveMsg + ": " + firstPaths(changed), nil
	}
	gitDir, ok := gitMetadataDir(dir)
	if !ok {
		return string(ErrNotARepo), nil
	}
	if err := atomicWriteFile(filepath.Join(gitDir, unfinishedJoinNote), []byte(target+"\x00"+paths+"\x00"), 0o600); err != nil {
		return "could not prepare the checkout for newer commits", nil
	}
	_, gerr = runner(ctx, dir, []string{"merge", "--ff-only", "--no-stat", "--no-overwrite-ignore", endOfOptions, target}, "", DefaultGitCommitTimeout)
	if gerr == nil {
		_ = os.Remove(filepath.Join(gitDir, unfinishedJoinNote))
		return "", nil
	}
	if reason := joinRefusedUntouched(gerr); reason != "" {
		_ = os.Remove(filepath.Join(gitDir, unfinishedJoinNote))
		return reason, nil
	}
	// This also runs when the request is over, so the answer is never missing.
	return describeGitError(gerr), refuseUnfinishedJoin(context.WithoutCancel(ctx), runner, dir, repo)
}

func rejectedAsBehind(err *GitError) bool {
	return err.Code == ErrGitFailed && (strings.Contains(err.Stderr, "(non-fast-forward)") || strings.Contains(err.Stderr, "(fetch first)"))
}

func CommitAndPushWorkspace(ctx context.Context, runner GitRunner, dir string, opts CommitAndPushOptions) (CommitAndPushResult, *GitError) {
	if runner == nil {
		runner = DefaultGitRunner
	}
	release, ok := AcquireWorkspaceMutationLease(dir)
	if !ok {
		return CommitAndPushResult{}, &GitError{Code: ErrWorkspaceBusy, Cwd: dir}
	}
	defer release()

	if opts.SkipRemoteSyncWhenClean && !opts.CompleteOnboarding {
		clean, oid, remoteBranch, gerr := checkCleanLocalCommit(ctx, runner, dir, opts.Repository)
		if gerr != nil {
			return CommitAndPushResult{}, gerr
		}
		if clean {
			synced := opts.ExpectedCleanRemoteCommit != "" && oid == opts.ExpectedCleanRemoteCommit
			if !synced {
				remOut, lerr := runner(ctx, dir, []string{"ls-remote", endOfOptions, "origin", "refs/heads/" + remoteBranch}, "", DefaultGitPushTimeout)
				synced = lerr == nil && strings.TrimSpace(remOut) == oid+"\trefs/heads/"+remoteBranch
			}
			if synced {
				return CommitAndPushResult{
					Committed:       false,
					Pushed:          true,
					NothingToCommit: true,
					Commit:          oid,
				}, nil
			}
		}
	}

	if gerr := RequireCheckoutRepository(dir, opts.Repository); gerr != nil {
		return CommitAndPushResult{}, gerr
	}
	// Checked again by GitCommit; BeforeCommit already stores files elsewhere.
	if gerr := refuseUnsettledCheckout(ctx, runner, dir, opts.Repository); gerr != nil {
		return CommitAndPushResult{}, gerr
	}
	var excludePaths []string
	if opts.BeforeCommit != nil {
		prep := opts.BeforeCommit()
		if prep.Err != nil {
			return CommitAndPushResult{}, prep.Err
		}
		excludePaths = prep.ExcludePaths
	}
	if opts.AssertCurrent != nil {
		if err := opts.AssertCurrent(); err != nil {
			return CommitAndPushResult{}, &GitError{Code: ErrInternal, Message: err.Error()}
		}
	}
	if opts.CompleteOnboarding {
		if opts.Repository.Kind != "workspace" {
			return CommitAndPushResult{}, &GitError{Code: ErrOnboardingConflict}
		}
		if gerr := retireStockBootstrap(ctx, runner, dir, stockBootstrapDigests...); gerr != nil {
			return CommitAndPushResult{}, gerr
		}
	}
	commitRes, gerr := GitCommit(ctx, runner, dir, opts.Message, opts.Author, excludePaths, opts.Repository)
	if gerr != nil {
		return CommitAndPushResult{}, gerr
	}
	committed := !commitRes.Empty
	if opts.Repository.requiresPullRequest(dir) {
		return CommitAndPushResult{
			Committed:       committed,
			Pushed:          false,
			NothingToCommit: !committed,
			PushError:       githubPublishRequiredMsg,
		}, nil
	}

	branchOut, gerr := runner(ctx, dir, []string{"branch", "--show-current"}, "", DefaultGitTimeout)
	if gerr != nil {
		return CommitAndPushResult{
			Committed:       committed,
			Pushed:          false,
			NothingToCommit: !committed,
			PushError:       describeGitError(gerr),
		}, nil
	}
	branch := strings.TrimSpace(branchOut)
	if branch == "" {
		return CommitAndPushResult{
			Committed:       committed,
			Pushed:          false,
			NothingToCommit: !committed,
			PushError:       "cannot push a detached workspace HEAD",
		}, nil
	}
	joinFailure := ""
	if cp := checkpointBranchFromDir(dir); cp != "" {
		branch = cp
		remoteRef := "refs/remotes/origin/" + cp
		_, ferr := runner(ctx, dir, []string{"fetch", "--no-tags", "--no-recurse-submodules", "origin", "+refs/heads/" + cp + ":" + remoteRef}, "", DefaultGitPushTimeout)
		if ferr != nil {
			joinFailure = describeGitError(ferr)
		} else if joinFailure, gerr = joinRemote(ctx, runner, dir, remoteRef, opts.Author, opts.Repository, true); gerr != nil {
			return CommitAndPushResult{}, gerr
		}
		if joinFailure != "" {
			return CommitAndPushResult{
				Committed:       committed,
				Pushed:          false,
				NothingToCommit: !committed,
				PushError:       joinFailure,
			}, nil
		}
	} else {
		remote := "refs/remotes/origin/" + branch
		_, _ = runner(ctx, dir, []string{"fetch", "--no-tags", "--no-recurse-submodules", endOfOptions, "origin", "+refs/heads/" + branch + ":" + remote}, "", DefaultGitPushTimeout)
		join := true
		if opts.Repository.Kind == "workspace" {
			// Never bring remote marker changes onto live runtime state.
			incoming, e := runner(ctx, dir, []string{"log", "-1", "--full-history", "--format=%H", "HEAD.." + remote, "--", workspaceMounted, workspaceMigratingIn}, "", DefaultGitTimeout)
			join = e == nil && incoming == ""
		}
		if join {
			if joinFailure, gerr = joinRemote(ctx, runner, dir, remote, opts.Author, opts.Repository, false); gerr != nil {
				return CommitAndPushResult{}, gerr
			}
		}
	}

	if opts.AssertCurrent != nil {
		if err := opts.AssertCurrent(); err != nil {
			return CommitAndPushResult{}, &GitError{Code: ErrInternal, Message: err.Error()}
		}
	}
	headCommit, gerr := GitHeadCommit(ctx, runner, dir)
	if gerr != nil {
		return CommitAndPushResult{}, gerr
	}
	if opts.CompleteOnboarding {
		if gerr := verifyOnboardingComplete(ctx, runner, dir, headCommit); gerr != nil {
			return CommitAndPushResult{}, gerr
		}
	}
	if pushErr := GitPush(ctx, runner, dir, branch, false, headCommit, opts.Repository); pushErr != nil {
		reason := describeGitError(pushErr)
		if joinFailure != "" && rejectedAsBehind(pushErr) {
			reason = joinFailure
		}
		return CommitAndPushResult{
			Committed:       committed,
			Pushed:          false,
			NothingToCommit: !committed,
			PushError:       reason,
		}, nil
	}
	return CommitAndPushResult{
		Committed:       committed,
		Pushed:          true,
		NothingToCommit: !committed,
		Commit:          headCommit,
	}, nil
}

func CloneGithubProjectCheckout(ctx context.Context, logger *logging.Logger, usersRoot, builderSlug, projectSlug, owner, repo, accessToken string) (string, error) {
	if !IsSafeSlug(builderSlug) || !IsSafeSlug(projectSlug) || !githubOwnerRe.MatchString(owner) || !githubRepoRe.MatchString(repo) || accessToken == "" {
		return "", errors.New("invalid GitHub project clone request")
	}
	root, err := filepath.Abs(usersRoot)
	if err != nil {
		return "", err
	}
	st, err := os.Lstat(root)
	if err != nil || !st.IsDir() {
		return "", errors.New("GitHub project clone parent is not a directory")
	}
	parent := filepath.Join(root, builderSlug, "projects")
	if err := ensureConfinedDir(root, parent); err != nil {
		return "", err
	}
	dest := filepath.Join(parent, projectSlug)
	quarantineDir := filepath.Join(filepath.Dir(root), "git-worktree-quarantine", builderSlug)
	if state := inspectCheckoutState(dest); state == "ready" {
		if len(retiredCheckouts(dest)) > 0 {
			if release, ok := acquireWorkspaceMutationLease(dest, root); ok {
				settleRetiredCheckouts(ctx, logger, dest, quarantineDir)
				release()
			}
		}
		return "exists", nil
	}
	staging, err := os.MkdirTemp(parent, "."+projectSlug+"-clone-")
	if err != nil {
		return "", err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(staging)
		}
	}()

	credField := "pass" + "word"
	credHelper := fmt.Sprintf(`credential.https://github.com.helper=!f() { test "$1" = get || exit 0; printf '%%s\n' username=x-access-token %s="$OCTOGEE_GITHUB_TOKEN"; }; f`, credField)
	cloneURL := fmt.Sprintf("https://github.com/%s/%s.git", url.PathEscape(owner), url.PathEscape(repo))
	if err := runCloneGit(ctx, parent, []string{"-c", credHelper, "clone", cloneURL, staging}, accessToken); err != nil {
		return "", err
	}
	if err := runCloneGit(ctx, staging, []string{"config", "user.email", builderSlug + "@octogee.com"}, ""); err != nil {
		return "", err
	}
	if err := runCloneGit(ctx, staging, []string{"config", "user.name", fmt.Sprintf("Octo (%s)", builderSlug)}, ""); err != nil {
		return "", err
	}

	// The first publication has no checkout metadata. Use the same root
	// that resolved dest to lock the supervisor's project source switch.
	release, ok := acquireWorkspaceMutationLease(dest, root)
	if !ok {
		return "", errors.New("workspace mutation lease unavailable")
	}
	defer release()
	settleRetiredCheckouts(ctx, logger, dest, quarantineDir)
	switch inspectCheckoutState(dest) {
	case "ready":
		return "exists", nil
	case "missing":
		if err := os.Rename(staging, dest); err != nil {
			return "", err
		}
		cleanup = false
		return "cloned", nil
	default:
		var b [8]byte
		_, _ = rand.Read(b[:])
		quarantine := filepath.Join(quarantineDir, projectSlug+"-"+hex.EncodeToString(b[:]))
		if err := os.MkdirAll(quarantineDir, 0o700); err != nil {
			return "", err
		}
		if err := replaceQuarantinedCheckout(ctx, logger, dest, staging, quarantine); err != nil {
			return "", err
		}
		cleanup = false
		return "cloned", nil
	}
}

func ensureConfinedDir(root, target string) error {
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return errors.New("invalid GitHub project clone target")
	}
	cur := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		st, err := os.Lstat(cur)
		if err == nil {
			if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
				return errors.New("GitHub project clone parent is not a directory")
			}
			continue
		}
		if !os.IsNotExist(err) {
			return err
		}
		if err := os.Mkdir(cur, 0o700); err != nil && !os.IsExist(err) {
			return err
		}
	}
	return nil
}

func inspectCheckoutState(dest string) string {
	st, err := os.Lstat(dest)
	if err != nil {
		return "missing"
	}
	if !st.IsDir() {
		return "placeholder"
	}
	mst, err := os.Lstat(filepath.Join(dest, ".git"))
	if err == nil && (mst.IsDir() || mst.Mode().IsRegular()) {
		return "ready"
	}
	return "placeholder"
}

func runCloneGit(ctx context.Context, cwd string, args []string, token string) error {
	runCtx, cancel := context.WithTimeout(ctx, DefaultGitPushTimeout)
	defer cancel()
	fullArgs := append(WorkspaceGitHardeningPins(), args...)
	cmd := exec.CommandContext(runCtx, "git", fullArgs...)
	cmd.Dir = cwd
	src := envSliceFromOS()
	delete(src, "GH_TOKEN")
	delete(src, "GITHUB_TOKEN")
	delete(src, "GH_ENTERPRISE_TOKEN")
	delete(src, "GITHUB_ENTERPRISE_TOKEN")
	delete(src, "OCTOGEE_GITHUB_TOKEN")
	if token != "" {
		src["OCTOGEE_GITHUB_TOKEN"] = token
	}
	cmd.Env = WorkspaceGitEnv(src, cwd)
	var stderr bytes.Buffer
	cmd.Stderr = &limitedWriter{buf: &stderr, max: 64 * 1024}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git %s failed: %s", args[0], strings.TrimSpace(stderr.String()))
	}
	return nil
}

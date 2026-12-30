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
	joinConflictMsg          = "the project has newer commits that change the same files; run git merge %s, resolve the conflicts, git add only those files, run git commit and save again"
	mergeByHandMsg           = "the project has newer commits and this checkout has its own; run git merge %s; if it stops at conflicts, resolve them, git add only those files and run git commit; then save again"
	mergeBlockedMsg          = "merging newer commits would replace files here that are not in Git; move them out of this checkout, keep them out until the merge is done, and save again"
	joinBlockedMsg           = "joining newer commits would replace files here that are not in Git; move them out of this checkout, save, and move back what you still need"
	joinFailedMsg            = "newer commits could not be joined with this checkout; save again, and if that does not help run git merge %s and save again"
	runtimeMarkerMsg         = "newer commits change runtime files of this workspace, which a save cannot join"
	openMergeMsg             = "a merge or rebase is open in this checkout; finish a merge with git commit or cancel it with git merge --abort, finish or abort a rebase, then save again"
	leftoverRebaseMsg        = "an old rebase was left open in this checkout; run git rebase --quit, which keeps your files and commits, then save again"
	unresolvedFilesMsg       = "files in this checkout have unresolved conflicts; resolve them and git add them, then save again"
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
	RemoteUpdated   bool   `json:"remoteUpdated,omitempty"`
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
	case "status", "diff", "diff-tree", "log", "branch", "switch", "add", "reset", "rm", "rev-parse", "ls-files", "ls-remote", "push", "ls-tree", "cat-file", "fetch", "merge-base", "merge", "rebase":
	case "-c":
		if len(args) < 5 || !strings.HasPrefix(args[1], "user.name=") || args[2] != "-c" || !strings.HasPrefix(args[3], "user.email=") || (args[4] != "commit" && args[4] != "rebase" && args[4] != "merge") {
			return "", &GitError{Code: ErrInternal, Message: "invalid git identity options"}
		}
	default:
		return "", &GitError{Code: ErrInternal, Message: "unsupported workspace git command"}
	}
	cmd := exec.CommandContext(runCtx, "git", append(WorkspaceGitHardeningPins(), CheckoutGitDirArgs(cwd)...)...)
	cmd.Args = append(cmd.Args, args...)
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
	var reserved []string
	if cp != "" || repo.requiresPullRequest(dir) {
		reserved = append(reserved, githubProjectMetaPaths...)
	}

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
	if gerr := refuseUnsettledCheckout(ctx, runner, dir); gerr != nil {
		return CommitResult{}, gerr
	}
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
	if len(reserved) > 0 {
		args := append([]string{"reset", "-q", "HEAD", "--"}, reserved...)
		_, _ = runner(ctx, dir, args, "", DefaultGitTimeout)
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
	if cachedOut == "" {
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

func lsRemoteMatchesRef(out, ref, sha string) bool {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		gotSHA, gotRef, ok := strings.Cut(line, "\t")
		if ok && gotRef == ref && gotSHA == sha {
			return true
		}
	}
	return false
}

func GitPush(ctx context.Context, runner GitRunner, dir, branch string, setUpstream bool, commit string, repo CheckoutRepository) *GitError {
	_, gerr := gitPushWithOutcome(ctx, runner, dir, branch, setUpstream, commit, repo)
	return gerr
}

func gitPushWithOutcome(ctx context.Context, runner GitRunner, dir, branch string, setUpstream bool, commit string, repo CheckoutRepository) (bool, *GitError) {
	if runner == nil {
		runner = DefaultGitRunner
	}
	if gerr := RequireCheckoutRepository(dir, repo); gerr != nil {
		return false, gerr
	}
	if repo.requiresPullRequest(dir) {
		return false, &GitError{Code: ErrInternal, Message: githubPublishRequiredMsg}
	}
	if cp := checkpointBranchFromDir(dir); cp != "" {
		if branch != "" && branch != cp {
			return false, &GitError{Code: ErrInternal, Message: fmt.Sprintf("Project checkpoint requires branch %s", cp)}
		}
		cur, gerr := runner(ctx, dir, []string{"branch", "--show-current"}, "", DefaultGitTimeout)
		if gerr != nil {
			return false, gerr
		}
		if strings.TrimSpace(cur) != cp {
			return false, &GitError{Code: ErrInternal, Message: fmt.Sprintf("Project checkpoint requires branch %s", cp)}
		}
		branch = cp
	}
	if commit != "" && (branch == "" || !fullCommitHashRe.MatchString(commit)) {
		return false, &GitError{Code: ErrInternal, Message: "pinned push requires a branch and a full commit hash"}
	}
	if branch != "" && !setUpstream {
		sha := commit
		if sha == "" {
			headOut, gerr := runner(ctx, dir, []string{"rev-parse", "HEAD"}, "", DefaultGitTimeout)
			if gerr != nil {
				return false, gerr
			}
			sha = strings.TrimSpace(headOut)
		}
		remoteOut, gerr := runner(ctx, dir, []string{"ls-remote", endOfOptions, "origin", "refs/heads/" + branch}, "", DefaultGitPushTimeout)
		if gerr != nil {
			return false, gerr
		}
		if fullCommitHashRe.MatchString(sha) && lsRemoteMatchesRef(remoteOut, "refs/heads/"+branch, sha) {
			return false, nil
		}
		refspec := "HEAD:refs/heads/" + branch
		if commit != "" {
			refspec = commit + ":refs/heads/" + branch
		}
		if _, gerr = runner(ctx, dir, []string{"push", endOfOptions, "origin", refspec}, "", DefaultGitPushTimeout); gerr != nil {
			return false, gerr
		}
		return true, nil
	}
	args := []string{"push", endOfOptions}
	if branch != "" {
		args = []string{"push", "--set-upstream", endOfOptions, "origin", "HEAD:refs/heads/" + branch}
	}
	out, gerr := runner(ctx, dir, args, "", DefaultGitPushTimeout)
	if gerr != nil {
		return false, gerr
	}
	return !strings.Contains(out, "Everything up-to-date"), nil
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

// refuseUnsettledCheckout stops a save while a merge or rebase is open or files
// hold conflict markers. Whoever opened a merge finishes it; a save never does.
func refuseUnsettledCheckout(ctx context.Context, runner GitRunner, dir string) *GitError {
	if gitDir, ok := gitMetadataDir(dir); ok {
		for _, name := range []string{"MERGE_HEAD", "rebase-merge", "rebase-apply/rebasing"} {
			if _, err := os.Lstat(filepath.Join(gitDir, name)); err != nil {
				continue
			}
			message := openMergeMsg
			// A running rebase has no branch checked out. Aborting an old one
			// would throw away what was done since.
			if head, _ := readGitMetadataText(dir, "HEAD"); name != "MERGE_HEAD" && strings.HasPrefix(head, "ref:") {
				message = leftoverRebaseMsg
			}
			return &GitError{Code: ErrUnfinishedMerge, Cwd: dir, Message: message}
		}
	}
	unmerged, gerr := runner(ctx, dir, []string{"ls-files", "--unmerged", "-z"}, "", DefaultGitTimeout)
	if gerr != nil {
		return gerr
	}
	if unmerged != "" {
		return &GitError{Code: ErrUnfinishedMerge, Cwd: dir, Message: unresolvedFilesMsg}
	}
	return nil
}

// filesInTheWay names files on disk that HEAD does not have and that joining
// remote would replace, the ignored ones without a word from Git. A rebase
// starts from all files of remote, a merge takes only what changed there.
func filesInTheWay(ctx context.Context, runner GitRunner, dir, action, remote string) ([]string, *GitError) {
	list := func(filter, revs string, options ...string) ([]string, *GitError) {
		args := append([]string{"diff", "--name-only", "--no-ext-diff", "--no-renames", "--diff-filter=" + filter, "-z"}, options...)
		out, gerr := runner(ctx, dir, append(args, endOfOptions, revs), "", DefaultGitCommitTimeout)
		if gerr != nil && gerr.Code == ErrOutputTooLarge {
			return nil, nil // Too many files to name must not stop every save.
		}
		return splitNames(out), gerr
	}
	names, gerr := list("A", "HEAD.."+remote)
	if gerr != nil {
		return nil, gerr
	}
	names = slices.DeleteFunc(names, func(name string) bool { return replacedBy(dir, name) == "" })
	if len(names) > 0 && action == "merge" {
		changed, gerr := list("AM", "HEAD..."+remote)
		if gerr != nil {
			return nil, gerr
		}
		names = slices.DeleteFunc(names, func(name string) bool { return !slices.Contains(changed, name) })
	}
	var blockers, folders, unsure []string
	for _, name := range names {
		path := replacedBy(dir, name)
		if st, err := os.Lstat(filepath.Join(dir, path)); err == nil && st.IsDir() {
			folders = append(folders, path)
		} else if path == name {
			blockers = append(blockers, name)
		} else if !slices.Contains(unsure, path) {
			unsure = append(unsure, path)
		}
	}
	if len(folders) > 0 {
		// Where a submodule arrives, Git leaves the folder as it is.
		files, gerr := list("A", "HEAD.."+remote, "--ignore-submodules=all")
		if gerr != nil {
			return nil, gerr
		}
		unsure = append(unsure, slices.DeleteFunc(folders, func(name string) bool { return !slices.Contains(files, name) })...)
	}
	if len(unsure) > 0 {
		// Git keeps what it has of these, so only the rest is in the way.
		args := []string{"ls-files", "--others", "--directory", "--no-empty-directory", "-z", "--"}
		for _, path := range unsure {
			args = append(args, ":(literal)"+path)
		}
		out, gerr := runner(ctx, dir, args, "", DefaultGitTimeout)
		if gerr != nil {
			return nil, gerr
		}
		blockers = append(blockers, splitNames(out)...)
	}
	return blockers, nil
}

func splitNames(out string) []string {
	return strings.FieldsFunc(out, func(r rune) bool { return r == 0 })
}

// replacedBy is what Git removes from dir to write the file name: what has
// that name, or a file or link where name needs a folder.
func replacedBy(dir, name string) string {
	path := ""
	for part := range strings.SplitSeq(name, "/") {
		path = filepath.Join(path, part)
		if st, err := os.Lstat(filepath.Join(dir, path)); err != nil {
			return ""
		} else if !st.IsDir() {
			break
		}
	}
	return path
}

func joinBlocked(message string, names []string) string {
	const shown = 5
	list := strings.Join(names[:min(shown, len(names))], ", ")
	if len(names) > shown {
		list += fmt.Sprintf(" and %d more", len(names)-shown)
	}
	return message + ": " + list
}

// joinPushedCommits rebases onto newer commits of the hosted branch. It returns
// why that was not possible, for the case that the push is then refused.
func joinPushedCommits(ctx context.Context, runner GitRunner, dir, branch string, author CommitAuthor, kind string) string {
	out, gerr := runner(ctx, dir, []string{"rev-parse", "--verify", "--quiet", "refs/remotes/origin/" + branch + "^{commit}"}, "", DefaultGitTimeout)
	if gerr != nil {
		return "" // The branch has not been pushed yet.
	}
	remote := strings.TrimSpace(out)
	if _, gerr := runner(ctx, dir, []string{"merge-base", "--is-ancestor", remote, "HEAD"}, "", DefaultGitTimeout); gerr == nil {
		return "" // A rebase would only take a merge made by hand apart again.
	}
	action := "rebase"
	if kind == "workspace" {
		// Never replay remote marker changes onto live runtime state. If
		// only our side retired markers, rebase would first check out the
		// old tree over the live files. Merge from the cleaned side instead.
		changes := func(revs string) (string, *GitError) {
			return runner(ctx, dir, []string{"log", "-1", "--full-history", "--format=%H", revs, "--", workspaceMounted, workspaceMigratingIn}, "", DefaultGitTimeout)
		}
		if touched, err := changes(remote + "...HEAD"); err != nil {
			return describeGitError(err)
		} else if touched != "" {
			if incoming, e := changes("HEAD.." + remote); e != nil {
				return describeGitError(e)
			} else if incoming != "" {
				return runtimeMarkerMsg
			}
			action = "merge"
		}
	}
	if names, gerr := filesInTheWay(ctx, runner, dir, action, remote); gerr != nil {
		return describeGitError(gerr)
	} else if len(names) > 0 {
		return joinBlocked(joinBlockedMsg, names)
	}
	args := []string{"-c", "user.name=" + author.Name, "-c", "user.email=" + author.Email, action}
	if action == "merge" {
		args = append(args, "--no-edit", "--no-overwrite-ignore", "--no-verify")
	}
	_, gerr = runner(ctx, dir, append(args, endOfOptions, remote), "", DefaultGitCommitTimeout)
	if gerr == nil {
		return ""
	}
	reason := fmt.Sprintf(joinFailedMsg, "origin/"+branch)
	if unmerged, e := runner(ctx, dir, []string{"ls-files", "--unmerged", "-z"}, "", DefaultGitTimeout); e == nil && unmerged != "" {
		reason = fmt.Sprintf(joinConflictMsg, "origin/"+branch)
	} else if gerr.Code != ErrGitFailed {
		reason = describeGitError(gerr)
	}
	// Also when the request has ended: later saves refuse what stays open.
	_, _ = runner(context.WithoutCancel(ctx), dir, []string{action, "--abort"}, "", DefaultGitTimeout)
	return reason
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
				synced = lerr == nil && lsRemoteMatchesRef(remOut, "refs/heads/"+remoteBranch, oid)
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
	if gerr := refuseUnsettledCheckout(ctx, runner, dir); gerr != nil {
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
		if _, ferr := runner(ctx, dir, []string{"fetch", "--no-tags", "--no-recurse-submodules", "origin", "+refs/heads/" + cp + ":" + remoteRef}, "", DefaultGitPushTimeout); ferr != nil {
			return CommitAndPushResult{
				Committed:       committed,
				Pushed:          false,
				NothingToCommit: !committed,
				PushError:       describeGitError(ferr),
			}, nil
		}
		if _, berr := runner(ctx, dir, []string{"merge-base", "--is-ancestor", "HEAD", remoteRef}, "", DefaultGitTimeout); berr == nil {
			if _, merr := runner(ctx, dir, []string{"merge", "--ff-only", "--no-overwrite-ignore", remoteRef}, "", DefaultGitCommitTimeout); merr != nil {
				reason := describeGitError(merr)
				if names, e := filesInTheWay(ctx, runner, dir, "merge", remoteRef); e == nil && len(names) > 0 {
					reason = joinBlocked(joinBlockedMsg, names)
				}
				return CommitAndPushResult{
					Committed:       committed,
					Pushed:          false,
					NothingToCommit: !committed,
					PushError:       reason,
				}, nil
			}
		}
		joinFailure = fmt.Sprintf(mergeByHandMsg, "origin/"+cp)
	} else {
		remote := "refs/remotes/origin/" + branch
		_, _ = runner(ctx, dir, []string{"fetch", "--no-tags", "--no-recurse-submodules", endOfOptions, "origin", "+refs/heads/" + branch + ":" + remote}, "", DefaultGitPushTimeout)
		joinFailure = joinPushedCommits(ctx, runner, dir, branch, opts.Author, opts.Repository.Kind)
		if joinFailure != "" {
			// A join that could not be aborted leaves only a part of the local
			// commits checked out.
			if gerr := refuseUnsettledCheckout(ctx, runner, dir); gerr != nil {
				reason := describeGitError(gerr)
				if gerr.Code == ErrUnfinishedMerge {
					reason = gerr.Message
				}
				return CommitAndPushResult{
					Committed:       committed,
					Pushed:          false,
					NothingToCommit: !committed,
					PushError:       reason,
				}, nil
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
	remoteUpdated, pushErr := gitPushWithOutcome(ctx, runner, dir, branch, false, headCommit, opts.Repository)
	if pushErr != nil {
		reason := describeGitError(pushErr)
		if joinFailure != "" && rejectedAsBehind(pushErr) {
			reason = joinFailure
			if checkpointBranchFromDir(dir) != "" {
				if names, e := filesInTheWay(ctx, runner, dir, "merge", "refs/remotes/origin/"+branch); e == nil && len(names) > 0 {
					reason = joinBlocked(mergeBlockedMsg, names)
				}
			}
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
		RemoteUpdated:   remoteUpdated,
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

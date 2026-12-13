package sysconfig

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/giteabroker"
)

const (
	OpenClawConfigFilename                          = "openclaw.json"
	SystemConfigMetadataFilename                    = ".octogee.json"
	SystemConfigGitignoreFilename                   = ".gitignore"
	SystemConfigGitignore                           = "*.bak\n*.tmp\n"
	CurrentSystemConfigSchemaVersion                = 5
	SystemConfigSchemaVersionMacLaneRemoved         = 1
	SystemConfigSchemaVersionHostCodeLockdownLifted = 2
	SystemConfigSchemaVersionUserAgentFenceLifted   = 5
	SystemConfigLegacyMacStateCleanup               = "legacy-mac"
	MainRef                                         = "refs/heads/main"
	disabledExecutable                              = "/bin/false"
)

var (
	SystemConfigDurableFilenames = []string{
		OpenClawConfigFilename,
		SystemConfigMetadataFilename,
		SystemConfigGitignoreFilename,
	}
	SystemConfigPathspecArgs = []string{
		OpenClawConfigFilename,
		SystemConfigMetadataFilename,
		SystemConfigGitignoreFilename,
	}
	gitSHARe               = regexp.MustCompile(`^[0-9a-f]{40,64}$`)
	shortGitSHARe          = regexp.MustCompile(`^[0-9a-f]{7,64}$`)
	gitConfigKeyIndexRe    = regexp.MustCompile(`^GIT_CONFIG_(?:KEY|VALUE)_\d+$`)
	systemConfigNetCmds    = map[string]bool{"clone": true, "fetch": true, "push": true, "ls-remote": true, "pull": true}
	standaloneGitCommands  = map[string]bool{"config": true, "init": true, "clone": true}
	unsafeLocalCfgPrefixes = []string{
		"alias.", "credential.", "diff.", "filter.", "http.", "https.",
		"include.", "includeif.", "merge.", "protocol.", "url.",
	}
	unsafeLocalCfgKeys = map[string]bool{
		"core.askpass": true, "core.editor": true, "core.fsmonitor": true, "core.gitproxy": true,
		"core.hookspath": true, "core.pager": true, "core.sshcommand": true, "core.worktree": true,
		"extensions.worktreeconfig": true, "gpg.program": true, "sequence.editor": true, "ssh.variant": true,
	}
	gitHardeningArgs = []string{
		"-c", "core.symlinks=false",
		"-c", "core.fsmonitor=false",
		"-c", "core.pager=cat",
		"-c", "core.hooksPath=/dev/null",
		"-c", "credential.helper=",
		"-c", "commit.gpgSign=false",
		"-c", "tag.gpgSign=false",
		"-c", "gpg.program=" + disabledExecutable,
		"-c", "http.followRedirects=false",
		"-c", "protocol.allow=never",
		"-c", "protocol.http.allow=always",
		"-c", "protocol.https.allow=always",
		"-c", "protocol.file.allow=never",
		"-c", "protocol.ext.allow=never",
	}
	redactAccessTokenRe = regexp.MustCompile(`x-access-token:[^\s@]+`)
	redactBasicRe       = regexp.MustCompile(`\bBasic [A-Za-z0-9+/=]+`)
	redactBearerRe      = regexp.MustCompile(`\bBearer [^\s"'|]+`)
)

func SystemConfigDir(openclawDir string) string {
	return filepath.Join(openclawDir, "system_config")
}

func SystemConfigPath(openclawDir string) string {
	return filepath.Join(SystemConfigDir(openclawDir), OpenClawConfigFilename)
}

func resolveGitBinary() string {
	if _, err := os.Stat("/usr/bin/git"); err == nil {
		return "/usr/bin/git"
	}
	return "git"
}

func AssertSystemConfigMetadata(contents string) error {
	var parsed any
	if err := json.Unmarshal([]byte(contents), &parsed); err != nil {
		return err
	}
	metadata, ok := parsed.(map[string]any)
	if !ok || metadata == nil {
		return errors.New("system_config metadata must contain an object")
	}
	sv, ok := metadata["schemaVersion"].(float64)
	if !ok || sv != float64(int(sv)) || int(sv) < 0 || int(sv) > CurrentSystemConfigSchemaVersion {
		return errors.New("system_config metadata schemaVersion is invalid")
	}
	if lm, exists := metadata["lastMigration"]; exists {
		if _, ok := lm.(string); !ok {
			return errors.New("system_config metadata lastMigration is invalid")
		}
	}
	if psc, exists := metadata["pendingStateCleanup"]; exists {
		if psc != SystemConfigLegacyMacStateCleanup {
			return errors.New("system_config metadata pendingStateCleanup is invalid")
		}
	}
	return nil
}

func AssertSystemConfigGitignore(contents string) error {
	if contents != SystemConfigGitignore {
		return errors.New("system_config .gitignore is invalid")
	}
	return nil
}

type ReadCommitBlobFn func(repoDir, commit, filename string) ([]byte, bool)

func DefaultReadSystemConfigCommitBlob(repoDir, commit, filename string) ([]byte, bool) {
	if commit != "HEAD" && !gitSHARe.MatchString(commit) {
		return nil, false
	}
	cmd := exec.Command(resolveGitBinary(), "show", commit+":"+filename)
	cmd.Dir = repoDir
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return nil, false
	}
	return stdout.Bytes(), true
}

func redactGitLogSecrets(text string) string {
	text = redactAccessTokenRe.ReplaceAllString(text, "x-access-token:***")
	text = redactBasicRe.ReplaceAllString(text, "Basic ***")
	return redactBearerRe.ReplaceAllString(text, "Bearer ***")
}

func sanitizedGitEnv(lookup func(string) string, extra map[string]string) []string {
	base := os.Environ()
	filtered := make([]string, 0, len(base)+16+len(extra))
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if k == "GH_TOKEN" || k == "GITHUB_TOKEN" || k == "GH_ENTERPRISE_TOKEN" ||
			k == "GITHUB_ENTERPRISE_TOKEN" || k == "OCTOGEE_GITHUB_CLONE_TOKEN" ||
			k == "OCTOGEE_GITEA_HTTP_TOKEN" || k == "OCTOGEE_GITEA_HTTP_AUTH_HEADER" ||
			k == "GIT_CONFIG" || k == "GIT_CONFIG_COUNT" || k == "GIT_CONFIG_PARAMETERS" ||
			gitConfigKeyIndexRe.MatchString(k) {
			continue
		}
		filtered = append(filtered, entry)
	}
	defaults := map[string]string{
		"GIT_CONFIG_NOSYSTEM":    "1",
		"GIT_CONFIG_SYSTEM":      "/dev/null",
		"GIT_CONFIG_GLOBAL":      "/dev/null",
		"GIT_TERMINAL_PROMPT":    "0",
		"GIT_ASKPASS":            disabledExecutable,
		"SSH_ASKPASS":            disabledExecutable,
		"GIT_EDITOR":             disabledExecutable,
		"GIT_SEQUENCE_EDITOR":    disabledExecutable,
		"GIT_PAGER":              "cat",
		"GIT_PROTOCOL_FROM_USER": "0",
		"GIT_OPTIONAL_LOCKS":     "0",
	}
	for k, v := range defaults {
		filtered = append(filtered, k+"="+v)
	}
	for k, v := range extra {
		filtered = append(filtered, k+"="+v)
	}
	_ = lookup
	return filtered
}

func GiteaGitEnvironment(lookup func(string) string, token *giteabroker.HTTPToken) []string {
	return sanitizedGitEnv(lookup, giteaCredentialEnv(token))
}

func giteaCredentialEnv(token *giteabroker.HTTPToken) map[string]string {
	if token == nil {
		return nil
	}
	return map[string]string{
		"GIT_CONFIG_COUNT":   "2",
		"GIT_CONFIG_KEY_0":   "http." + token.RemoteBaseURL + ".extraHeader",
		"GIT_CONFIG_VALUE_0": "Authorization: " + token.AuthorizationHeader,
		"GIT_CONFIG_KEY_1":   "http.followRedirects",
		"GIT_CONFIG_VALUE_1": "false",
	}
}

func trustedGitDir(cwd string) string {
	localGit := filepath.Join(cwd, ".git")
	info, err := os.Lstat(localGit)
	if err != nil {
		return ""
	}
	if info.IsDir() && (info.Mode()&os.ModeSymlink) == 0 {
		return localGit
	}
	return ""
}

func isUnsafeLocalConfigKey(key string) bool {
	normalized := strings.ToLower(key)
	if unsafeLocalCfgKeys[normalized] {
		return true
	}
	for _, prefix := range unsafeLocalCfgPrefixes {
		if strings.HasPrefix(normalized, prefix) {
			return true
		}
	}
	return false
}

func unsafeLocalRepositoryConfigKey(cwd string) string {
	gitDir := trustedGitDir(cwd)
	if gitDir == "" {
		return ""
	}
	configPath := filepath.Join(gitDir, "config")
	if _, err := os.Stat(configPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ""
		}
		return "<malformed>"
	}
	cmd := exec.Command(resolveGitBinary(), "config", "--file", configPath, "--null", "--name-only", "--list")
	cmd.Dir = cwd
	cmd.Env = sanitizedGitEnv(nil, nil)
	out, err := cmd.Output()
	if err != nil {
		return "<malformed>"
	}
	for _, key := range strings.Split(string(out), "\x00") {
		if key != "" && isUnsafeLocalConfigKey(key) {
			return key
		}
	}
	return ""
}

type GitExecFn func(cwd string, argv []string, keyPath string) (string, bool)

func runGitExecProcess(cwd string, fullArgv []string, token *giteabroker.HTTPToken, lookup func(string) string) (string, error) {
	cmd := exec.Command(resolveGitBinary(), fullArgv...)
	cmd.Dir = cwd
	cmd.Env = GiteaGitEnvironment(lookup, token)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		detail := strings.TrimSpace(stderr.String())
		out := strings.TrimSpace(stdout.String())
		if detail != "" && out != "" {
			detail = detail + " | " + out
		} else if detail == "" {
			detail = out
		}
		if detail == "" {
			detail = err.Error()
		}
		return "", fmt.Errorf("code=%d %s", exitStatus(err), detail)
	}
	return strings.TrimSpace(stdout.String()), nil
}

func exitStatus(err error) int {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

func systemConfigGitRunner(slug string, broker *giteabroker.Client, lookup func(string) string, logFn func(string), custom GitExecFn) GitExecFn {
	if custom != nil {
		return custom
	}
	return func(cwd string, argv []string, _ string) (string, bool) {
		if len(argv) == 0 {
			return "", false
		}
		isStandalone := standaloneGitCommands[argv[0]]
		if !isStandalone {
			if unsafe := unsafeLocalRepositoryConfigKey(cwd); unsafe != "" {
				if logFn != nil {
					logFn(fmt.Sprintf("⚠ [git] refusing repository with unsafe local config: %s", unsafe))
				}
				return "", false
			}
		}
		subcommand := argv[0]
		isNetwork := systemConfigNetCmds[subcommand]
		isPush := subcommand == "push"
		var token *giteabroker.HTTPToken
		if broker != nil {
			if isNetwork && broker.BrokerConfigured() {
				token, _ = broker.EnsureHTTPToken(context.Background(), slug, giteabroker.EnsureTokenOptions{
					RequireWrite: isPush,
				})
			} else {
				token = broker.CachedHTTPToken(slug)
			}
		}
		gitDir := trustedGitDir(cwd)
		var fullArgv []string
		fullArgv = append(fullArgv, gitHardeningArgs...)
		if gitDir != "" && !isStandalone {
			fullArgv = append(fullArgv, "--git-dir", gitDir, "--work-tree", cwd)
		}
		fullArgv = append(fullArgv, argv...)
		out, err := runGitExecProcess(cwd, fullArgv, token, lookup)
		if err == nil {
			return out, true
		}
		if isNetwork && broker != nil && broker.BrokerConfigured() && (!isPush || !giteabroker.IsReadOnlyGiteaHTTPToken(token)) {
			refreshed, rErr := broker.EnsureHTTPToken(context.Background(), slug, giteabroker.EnsureTokenOptions{
				ForceRefresh: true,
				RequireWrite: isPush,
			})
			if rErr == nil && refreshed != nil && (token == nil || refreshed.Token != token.Token) && (!isPush || !giteabroker.IsReadOnlyGiteaHTTPToken(refreshed)) {
				out2, err2 := runGitExecProcess(cwd, fullArgv, refreshed, lookup)
				if err2 == nil {
					return out2, true
				}
				err = err2
			}
		}
		if logFn != nil {
			safeArgs := redactGitLogSecrets(strings.Join(argv, " "))
			safeDetail := redactGitLogSecrets(err.Error())
			logFn(fmt.Sprintf("⚠ [git] exec failed: git %s → %s", safeArgs, safeDetail))
		}
		return "", false
	}
}

func setSystemConfigRepoSshCommand(repoDir, slug string, lookup func(string) string) error {
	if lookup == nil {
		lookup = os.Getenv
	}
	gitDir := trustedGitDir(repoDir)
	if gitDir == "" {
		return fmt.Errorf("[git] system config repository metadata is missing for %s", repoDir)
	}
	remoteURL, err := giteabroker.GiteaHTTPRemoteURL(lookup, giteabroker.WorkspaceGiteaOrg(slug), giteabroker.SystemConfigRepoName())
	if err != nil {
		return err
	}
	contents := strings.Join([]string{
		"[core]",
		"\trepositoryformatversion = 0",
		"\tfilemode = true",
		"\tbare = false",
		"\tlogallrefupdates = true",
		"\tsymlinks = false",
		"[user]",
		fmt.Sprintf("\temail = %s@octogee.com", slug),
		fmt.Sprintf("\tname = Octo (%s)", slug),
		"[remote \"origin\"]",
		fmt.Sprintf("\turl = %s", remoteURL),
		"\tfetch = +refs/heads/*:refs/remotes/origin/*",
		"[branch \"main\"]",
		"\tremote = origin",
		"\tmerge = refs/heads/main",
		"",
	}, "\n")
	return atomicfile.WriteFileStrictAtomically(filepath.Join(gitDir, "config"), []byte(contents), 0o600)
}

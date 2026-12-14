package workspacegit

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	UntrustedMetadata  = "<untrusted-metadata>"
	malformedRepo      = "<malformed>"
	maxConfigBytes     = 65536
	originFetchRefspec = "+refs/heads/*:refs/remotes/origin/*"
)

type UnsafeRepositoryError struct {
	Entry string
}

func (e *UnsafeRepositoryError) Error() string {
	return "repository local config contains an unsafe key: " + e.Entry
}

var unsafeConfigPrefixes = []string{
	"alias.", "credential.", "diff.", "filter.", "http.", "https.",
	"include.", "includeif.", "merge.", "protocol.", "url.",
}

var unsafeConfigKeys = map[string]bool{
	"core.askpass": true, "core.editor": true, "core.fsmonitor": true, "core.gitproxy": true,
	"core.hookspath": true, "core.pager": true, "core.sshcommand": true, "core.worktree": true,
	"extensions.worktreeconfig": true, "gpg.program": true, "sequence.editor": true, "ssh.variant": true,
}

var looseObjectDirectory = regexp.MustCompile(`^objects/[0-9a-f]{2}$`)

var gitIndirections = map[string]bool{
	"commondir": true, "objects/info/alternates": true, "objects/info/http-alternates": true,
	"info/grafts": true, "refs/replace": true, "worktrees": true, "modules": true,
}

var canonicalLocalKeys = map[string]bool{
	"core.repositoryformatversion": true, "core.filemode": true, "core.bare": true, "core.logallrefupdates": true,
	"core.symlinks": true, "core.ignorecase": true, "core.precomposeunicode": true, "user.name": true, "user.email": true,
}

type Checkout struct {
	MetadataRoot string
	GitDir       string
	Remote       string
	Branch       string
}

func (c Checkout) Verify(ctx context.Context, env []string) error {
	entry, err := unsafeMetadataEntry(c.MetadataRoot, c.GitDir)
	if err != nil {
		return &UnsafeRepositoryError{Entry: UntrustedMetadata}
	}
	if entry != "" {
		return &UnsafeRepositoryError{Entry: "<unsafe-metadata:" + entry + ">"}
	}
	entries, found, err := configEntries(ctx, filepath.Join(c.GitDir, "config"), env)
	if err != nil || !found {
		return &UnsafeRepositoryError{Entry: malformedRepo}
	}
	return unsafeConfig(entries, &c)
}

func VerifyLocalConfig(ctx context.Context, gitDir string, env []string) error {
	entries, found, err := configEntries(ctx, filepath.Join(gitDir, "config"), env)
	if err != nil || !found {
		return &UnsafeRepositoryError{Entry: malformedRepo}
	}
	return unsafeConfig(entries, nil)
}

func isUnsafeConfigEntry(key, value string) bool {
	normalized := strings.ToLower(key)
	if unsafeConfigKeys[normalized] || normalized == "core.symlinks" && !strings.EqualFold(value, "false") {
		return true
	}
	for _, prefix := range unsafeConfigPrefixes {
		if strings.HasPrefix(normalized, prefix) {
			return true
		}
	}
	return false
}

func unsafeConfig(entries []string, c *Checkout) error {
	var urls, fetches, upstreamRemotes, upstreamMerges int
	for _, entry := range entries {
		key, value, ok := strings.Cut(entry, "\n")
		if !ok || key == "" {
			return &UnsafeRepositoryError{Entry: malformedRepo}
		}
		if isUnsafeConfigEntry(key, value) {
			return &UnsafeRepositoryError{Entry: key}
		}
		if c == nil {
			continue
		}
		switch {
		case canonicalLocalKeys[key]:
		case key == "remote.origin.url" && value == c.Remote:
			urls++
		case key == "remote.origin.fetch" && value == originFetchRefspec:
			fetches++
		case key == "branch."+c.Branch+".remote" && value == "origin":
			upstreamRemotes++
		case key == "branch."+c.Branch+".merge" && value == "refs/heads/"+c.Branch:
			upstreamMerges++
		default:
			return &UnsafeRepositoryError{Entry: key}
		}
	}
	if c == nil {
		return nil
	}
	if urls != 1 || fetches != 1 {
		return &UnsafeRepositoryError{Entry: "remote.origin"}
	}
	if upstreamRemotes != upstreamMerges || upstreamRemotes > 1 {
		return &UnsafeRepositoryError{Entry: "branch." + c.Branch}
	}
	return nil
}

func configEntries(ctx context.Context, file string, env []string) ([]string, bool, error) {
	info, err := os.Lstat(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxConfigBytes {
		return nil, false, errors.New("repository config is not a regular file")
	}
	cmd := exec.CommandContext(ctx, "git", "config", "--no-includes", "--file", file, "--null", "--list")
	cmd.Env = env
	raw, err := cmd.Output()
	if err != nil {
		return nil, false, err
	}
	if len(raw) == 0 {
		return nil, true, nil
	}
	return strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00"), true, nil
}

func unsafeMetadataEntry(root, gitDir string) (string, error) {
	rel, err := filepath.Rel(root, gitDir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", errors.New("repository metadata is outside its root")
	}
	ancestor := root
	for _, segment := range append([]string{""}, strings.Split(rel, string(filepath.Separator))...) {
		ancestor = filepath.Join(ancestor, segment)
		info, err := os.Lstat(ancestor)
		if err != nil {
			return "", err
		}
		if !info.IsDir() {
			if entry, err := filepath.Rel(gitDir, ancestor); err == nil {
				return entry, nil
			}
			return ".", nil
		}
	}
	pending := []string{""}
	for len(pending) > 0 {
		dir := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		entries, err := os.ReadDir(filepath.Join(gitDir, dir))
		if err != nil {
			return "", err
		}
		for _, entry := range entries {
			child := path.Join(dir, entry.Name())
			mode := entry.Type()
			if gitIndirections[child] || !mode.IsRegular() && !mode.IsDir() {
				return child, nil
			}
			if mode.IsDir() && !looseObjectDirectory.MatchString(child) {
				pending = append(pending, child)
			}
		}
	}
	if info, err := os.Lstat(filepath.Join(gitDir, "objects")); err != nil || !info.IsDir() {
		return "objects", nil
	}
	return "", nil
}

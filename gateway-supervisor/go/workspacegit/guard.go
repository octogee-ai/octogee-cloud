package workspacegit

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

const (
	UntrustedMetadata  = "<untrusted-metadata>"
	malformedRepo      = "<malformed>"
	maxConfigBytes     = 65536
	originFetchRefspec = "+refs/heads/*:refs/remotes/origin/*"
	sha1Length         = 20
	sha256Length       = 32
	gitlinkMode        = 0o160000
	fileTypeMask       = 0o170000
)

type UnsafeRepositoryError struct {
	Entry string
}

func (e *UnsafeRepositoryError) Error() string {
	return "repository local config contains an unsafe key: " + e.Entry
}

var unsafeConfigPrefixes = []string{
	"alias.", "credential.", "diff.", "filter.", "gpg.", "http.", "https.", "include.", "includeif.",
	"merge.", "pager.", "protocol.", "submodule.", "trailer.", "url.",
}

var unsafeConfigKeys = map[string]bool{
	"commit.gpgsign": true, "core.alternaterefscommand": true, "core.askpass": true, "core.editor": true,
	"core.fsmonitor": true, "core.gitproxy": true, "core.hookspath": true, "core.pager": true,
	"core.sshcommand": true, "core.worktree": true, "extensions.worktreeconfig": true,
	"interactive.difffilter": true, "log.showsignature": true, "sequence.editor": true,
	"ssh.variant": true, "tag.gpgsign": true,
}

var errSplitIndex = errors.New("split index")

var unsafeRemoteVariables = []string{".uploadpack", ".receivepack", ".vcs"}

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
	WorkTree     string
	Remote       string
	Branch       string
}

func (c Checkout) VerifyAndRepairIndex(ctx context.Context, env []string) ([]string, error) {
	entry, err := unsafeMetadataEntry(c.MetadataRoot, c.GitDir)
	if err != nil {
		return nil, &UnsafeRepositoryError{Entry: UntrustedMetadata}
	}
	if entry != "" {
		return nil, &UnsafeRepositoryError{Entry: "<unsafe-metadata:" + entry + ">"}
	}
	entries, found, err := configEntries(ctx, filepath.Join(c.GitDir, "config"), env)
	if err != nil || !found {
		return nil, &UnsafeRepositoryError{Entry: malformedRepo}
	}
	if err := unsafeConfig(entries, &c); err != nil {
		return nil, err
	}
	return untrackNestedRepositories(ctx, c.GitDir, c.WorkTree, sha1Length, env)
}

func VerifyLocalConfigAndRepairIndex(ctx context.Context, workTree string, env []string) ([]string, error) {
	gitDir := filepath.Join(workTree, ".git")
	entries, found, err := configEntries(ctx, filepath.Join(gitDir, "config"), env)
	if err != nil || !found {
		return nil, &UnsafeRepositoryError{Entry: malformedRepo}
	}
	if err := unsafeConfig(entries, nil); err != nil {
		return nil, err
	}
	return untrackNestedRepositories(ctx, gitDir, workTree, objectHashLength(entries), env)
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
	if strings.HasPrefix(normalized, "remote.") {
		for _, variable := range unsafeRemoteVariables {
			if strings.HasSuffix(normalized, variable) {
				return true
			}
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

func UnsafeMetadataEntry(root, gitDir string) (string, error) {
	return unsafeMetadataEntry(root, gitDir)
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

func objectHashLength(entries []string) int {
	for _, entry := range entries {
		if key, value, _ := strings.Cut(entry, "\n"); strings.EqualFold(key, "extensions.objectformat") && strings.EqualFold(value, "sha256") {
			return sha256Length
		}
	}
	return sha1Length
}

func untrackNestedRepositories(ctx context.Context, gitDir, workTree string, hashLength int, env []string) ([]string, error) {
	index := filepath.Join(gitDir, "index")
	nested, err := populatedGitlinks(index, workTree, hashLength)
	if err != nil || len(nested) == 0 {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "git", "--git-dir="+gitDir, "--work-tree="+workTree,
		"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "update-index", "--force-remove", "-z", "--stdin")
	cmd.Dir = workTree
	cmd.Env = env
	cmd.Stdin = strings.NewReader(strings.Join(nested, "\x00") + "\x00")
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("untrack nested repository %s: %w: %s", nested[0], err, strings.TrimSpace(string(out)))
	}
	remaining, err := populatedGitlinks(index, workTree, hashLength)
	if err != nil {
		return nil, err
	}
	if len(remaining) > 0 {
		return nil, &UnsafeRepositoryError{Entry: "<gitlink:" + remaining[0] + ">"}
	}
	return nested, nil
}

func populatedGitlinks(index, workTree string, hashLength int) ([]string, error) {
	entries, err := parseIndex(index, workTree, hashLength)
	if errors.Is(err, errSplitIndex) {
		return nil, &UnsafeRepositoryError{Entry: "<split-index>"}
	}
	if err != nil {
		return nil, &UnsafeRepositoryError{Entry: "<malformed-index>"}
	}
	return entries, nil
}

func parseIndex(index, workTree string, hashLength int) ([]string, error) {
	raw, err := os.ReadFile(index)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	malformed := errors.New("malformed index")
	if len(raw) < 12+hashLength || string(raw[:4]) != "DIRC" {
		return nil, malformed
	}
	version := binary.BigEndian.Uint32(raw[4:8])
	if version < 2 || version > 4 {
		return nil, malformed
	}
	end := len(raw) - hashLength
	fixed := 40 + hashLength + 2
	pos, previous := 12, ""
	var nested []string
	for count := binary.BigEndian.Uint32(raw[8:12]); count > 0; count-- {
		if pos+fixed > end {
			return nil, malformed
		}
		mode := binary.BigEndian.Uint32(raw[pos+24 : pos+28])
		flags := binary.BigEndian.Uint16(raw[pos+40+hashLength:])
		start := pos + fixed
		if flags&0x4000 != 0 {
			if version < 3 {
				return nil, malformed
			}
			start += 2
		}
		if start > end {
			return nil, malformed
		}
		var name string
		if version == 4 {
			strip, width := indexVarint(raw[start:end])
			nul := bytes.IndexByte(raw[start+max(width, 0):end], 0)
			if width <= 0 || nul < 0 || strip > uint64(len(previous)) {
				return nil, malformed
			}
			name = previous[:len(previous)-int(strip)] + string(raw[start+width:start+width+nul])
			pos = start + width + nul + 1
		} else {
			nul := bytes.IndexByte(raw[start:end], 0)
			if nul < 0 {
				return nil, malformed
			}
			name = string(raw[start : start+nul])
			pos += (start - pos + nul + 8) &^ 7
		}
		if mode&fileTypeMask == gitlinkMode {
			if _, err := os.Stat(filepath.Join(workTree, filepath.FromSlash(name), ".git")); !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
				nested = append(nested, name)
			}
		}
		previous = name
	}
	for pos+8 <= end {
		if string(raw[pos:pos+4]) == "link" {
			return nil, errSplitIndex
		}
		pos += 8 + int(binary.BigEndian.Uint32(raw[pos+4:pos+8]))
	}
	return nested, nil
}

func indexVarint(buf []byte) (uint64, int) {
	if len(buf) == 0 {
		return 0, -1
	}
	c := buf[0]
	value := uint64(c & 127)
	n := 1
	for c&128 != 0 {
		if n >= len(buf) || n > 9 {
			return 0, -1
		}
		value++
		c = buf[n]
		n++
		value = value<<7 + uint64(c&127)
	}
	return value, n
}

// EmptyRuntimeMarkers recognizes only stage-zero index entries or tree blobs
// for the two empty legacy files. A subtree, link, conflict or other content
// belongs to the user and cannot be silently discarded during restore or save.
func EmptyRuntimeMarkers(entries, mounted, migrating string) ([]string, error) {
	const empty = "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391"
	if entries == "" {
		return nil, nil
	}
	var paths []string
	for entry := range strings.SplitSeq(strings.TrimSuffix(entries, "\x00"), "\x00") {
		info, name, ok := strings.Cut(entry, "\t")
		if !ok || (name != mounted && name != migrating) || (info != "100644 "+empty+" 0" && info != "100644 blob "+empty) {
			return nil, errors.New("workspace contains an unexpected runtime marker")
		}
		paths = append(paths, name)
	}
	return paths, nil
}

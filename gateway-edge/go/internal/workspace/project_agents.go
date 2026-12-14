package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/workspacegit"
)

const (
	ProjectAgentRepo          = "project_coaches"
	maxProjectAgentFileBytes  = 4 << 20
	maxProjectAgentTotalBytes = 64 << 20
)

var (
	ProjectAgentWorkspaceParts = []string{".system", "project-coaches"}
	projectAgentFiles          = []string{"AGENTS.md", "IDENTITY.md", "SOUL.md", "USER.md", "TOOLS.md", "HEARTBEAT.md", "BOOTSTRAP.md", "BRIEF.md", "MEMORY.md"}
	projectAgentMemoryName     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*\.md$`)
	errUnsafeProjectAgentPath  = errors.New("unsafe project agent workspace path")
)

type ProjectAgentTransport func(ctx context.Context, slug string, write bool) (remote string, env []string, err error)

func DefaultProjectAgentTransport(ctx context.Context, slug string, write bool) (string, []string, error) {
	remote, err := workspacegit.Remote(slug, ProjectAgentRepo)
	if err != nil {
		return "", nil, err
	}
	env, err := workspacegit.RequestEnvironment(ctx, slug, ProjectAgentRepo, write)
	if err != nil {
		return "", nil, err
	}
	return remote, env, nil
}

type ProjectAgentSave struct {
	CustomerDir     string
	Slug            string
	Projects        []string
	CheckpointEpoch int64
	AssertCurrent   func() error
	Transport       ProjectAgentTransport
}

func SaveProjectAgentWorkspaces(ctx context.Context, in ProjectAgentSave, previous string) (string, error) {
	if !IsValidUsername(in.Slug) {
		return "", errors.New("Invalid project agent workspace scope")
	}
	seen := make(map[string]bool, len(in.Projects))
	for _, p := range in.Projects {
		if !IsValidProjectID(p) || seen[p] {
			return "", errors.New("Invalid project agent workspace scope")
		}
		seen[p] = true
	}
	if len(in.Projects) == 0 {
		return previous, nil
	}
	local, err := os.OpenRoot(in.CustomerDir)
	if err != nil {
		return "", err
	}
	defer local.Close()
	hash := sha256.New()
	fmt.Fprintf(hash, "%d", in.CheckpointEpoch)
	snapshots := make(map[string]map[string][]byte, len(in.Projects))
	for _, p := range in.Projects {
		files, err := readProjectAgentFiles(local, append(append([]string{}, ProjectAgentWorkspaceParts...), p))
		if err != nil {
			return "", err
		}
		if len(files) == 0 {
			return "", fmt.Errorf("Project agent workspace has no durable files: %s", p)
		}
		snapshots[p] = files
		fmt.Fprintf(hash, "\x00%s", p)
		for _, name := range sortedNames(files) {
			sum := sha256.Sum256(files[name])
			fmt.Fprintf(hash, "\x00%s=%x", name, sum)
		}
	}
	fingerprint := hex.EncodeToString(hash.Sum(nil))
	if fingerprint == previous {
		return fingerprint, nil
	}
	transport := in.Transport
	if transport == nil {
		transport = DefaultProjectAgentTransport
	}
	assert := func() error {
		if in.AssertCurrent == nil {
			return nil
		}
		return in.AssertCurrent()
	}
	remote, env, err := transport(ctx, in.Slug, true)
	if err != nil {
		return "", err
	}
	stage, err := os.MkdirTemp("", "octogee-project-coaches-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(stage)
	git := func(args ...string) (string, error) {
		bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		flags := []string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "http.followRedirects=false", "-c", "protocol.ext.allow=never"}
		cmd := exec.CommandContext(bounded, "git", append(flags, args...)...)
		cmd.Dir = stage
		cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + stage, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0"}, env...)
		out, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("project agent git %s failed: %w", args[0], err)
		}
		return strings.TrimSpace(string(out)), nil
	}
	if _, err := git("init", "--quiet", "--initial-branch=main"); err != nil {
		return "", err
	}
	head, err := git("ls-remote", "--heads", remote, "refs/heads/main")
	if err != nil {
		return "", err
	}
	if head != "" {
		if _, err := git("fetch", "--quiet", "--no-tags", remote, "refs/heads/main"); err != nil {
			return "", err
		}
		if _, err := git("reset", "--quiet", "--hard", "FETCH_HEAD"); err != nil {
			return "", err
		}
	}
	checkout, err := os.OpenRoot(stage)
	if err != nil {
		return "", err
	}
	defer checkout.Close()
	for _, p := range in.Projects {
		if err := assert(); err != nil {
			return "", err
		}
		if err := requireRecordedRestore(local, checkout, p); err != nil {
			return "", err
		}
		if err := replaceProjectAgentFiles(checkout, p, snapshots[p]); err != nil {
			return "", err
		}
	}
	status, err := git("status", "--porcelain")
	if err != nil {
		return "", err
	}
	if status != "" {
		if _, err := git(append([]string{"add", "-A", "--"}, in.Projects...)...); err != nil {
			return "", err
		}
		if _, err := git("-c", "user.name=Octogee autosave", "-c", "user.email="+in.Slug+"@octogee.com", "commit", "--quiet", "-m", "autosave: project agent workspace"); err != nil {
			return "", err
		}
		if err := assert(); err != nil {
			return "", err
		}
		if _, err := git("push", "--quiet", remote, "refs/heads/main:refs/heads/main"); err != nil {
			return "", err
		}
		if err := assert(); err != nil {
			return "", err
		}
	}
	return fingerprint, nil
}

func requireRecordedRestore(local, checkout *os.Root, project string) error {
	stored, err := readProjectAgentFiles(checkout, []string{project})
	if err != nil || len(stored) == 0 {
		return err
	}
	dir, err := projectAgentDirectory(local, ProjectAgentWorkspaceParts, false)
	if err != nil {
		return err
	}
	defer dir.Close()
	marker, err := readProjectAgentFile(dir, "."+project+".restored")
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("Project agent workspace was not restored before saving: %s", project)
	}
	if err != nil {
		return err
	}
	if string(marker) != fmt.Sprintf("{\"version\":1,\"project\":%q}\n", project) {
		return fmt.Errorf("Project agent workspace restore record is invalid: %s", project)
	}
	return nil
}

func sortedNames(files map[string][]byte) []string {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func projectAgentDirectory(root *os.Root, parts []string, create bool) (*os.Root, error) {
	dir, err := root.OpenRoot(".")
	if err != nil {
		return nil, err
	}
	for _, part := range parts {
		if create {
			if err := dir.Mkdir(part, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
				dir.Close()
				return nil, err
			}
		}
		before, err := dir.Lstat(part)
		if err != nil {
			dir.Close()
			return nil, err
		}
		if !before.IsDir() {
			dir.Close()
			return nil, errUnsafeProjectAgentPath
		}
		sub, err := dir.OpenRoot(part)
		dir.Close()
		if err != nil {
			return nil, err
		}
		after, err := sub.Stat(".")
		if err != nil || !os.SameFile(before, after) {
			sub.Close()
			return nil, errUnsafeProjectAgentPath
		}
		dir = sub
	}
	return dir, nil
}

func readProjectAgentFile(dir *os.Root, name string) ([]byte, error) {
	f, err := dir.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !st.Mode().IsRegular() || st.Size() > maxProjectAgentFileBytes || !ok || sys.Nlink != 1 {
		return nil, fmt.Errorf("Unsafe project agent file: %s", name)
	}
	data, err := io.ReadAll(io.LimitReader(f, st.Size()+1))
	if err != nil {
		return nil, err
	}
	after, err := f.Stat()
	if err != nil || int64(len(data)) != st.Size() || !after.ModTime().Equal(st.ModTime()) || after.Size() != st.Size() {
		return nil, fmt.Errorf("Project agent file changed: %s", name)
	}
	return data, nil
}

func readProjectAgentFiles(root *os.Root, parts []string) (map[string][]byte, error) {
	files := map[string][]byte{}
	total := 0
	read := func(dir *os.Root, name, prefix string) error {
		data, err := readProjectAgentFile(dir, name)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		total += len(data)
		if total > maxProjectAgentTotalBytes {
			return errors.New("Project agent workspace exceeds its save limit")
		}
		files[prefix+name] = data
		return nil
	}
	dir, err := projectAgentDirectory(root, parts, false)
	if errors.Is(err, os.ErrNotExist) {
		return files, nil
	}
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	for _, name := range projectAgentFiles {
		if err := read(dir, name, ""); err != nil {
			return nil, err
		}
	}
	memory, err := projectAgentDirectory(dir, []string{"memory"}, false)
	if errors.Is(err, os.ErrNotExist) {
		return files, nil
	}
	if err != nil {
		return nil, err
	}
	defer memory.Close()
	listing, err := memory.Open(".")
	if err != nil {
		return nil, err
	}
	defer listing.Close()
	names, err := listing.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	for _, name := range names {
		if projectAgentMemoryName.MatchString(name) {
			if err := read(memory, name, "memory/"); err != nil {
				return nil, err
			}
		}
	}
	return files, nil
}

func replaceProjectAgentFiles(checkout *os.Root, project string, files map[string][]byte) error {
	prior, err := readProjectAgentFiles(checkout, []string{project})
	if err != nil {
		return err
	}
	dir, err := projectAgentDirectory(checkout, []string{project}, true)
	if err != nil {
		return err
	}
	defer dir.Close()
	var memory *os.Root
	defer func() {
		if memory != nil {
			memory.Close()
		}
	}()
	names := make(map[string]bool, len(files)+len(prior))
	for name := range files {
		names[name] = true
	}
	for name := range prior {
		names[name] = true
	}
	for name := range names {
		data, keep := files[name]
		if before, ok := prior[name]; keep && ok && bytes.Equal(before, data) {
			continue
		}
		target, base := dir, name
		if rest, ok := strings.CutPrefix(name, "memory/"); ok {
			if memory == nil {
				if memory, err = projectAgentDirectory(dir, []string{"memory"}, true); err != nil {
					return err
				}
			}
			target, base = memory, rest
		}
		if err := target.Remove(base); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if !keep {
			continue
		}
		f, err := target.OpenFile(base, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
		if err != nil {
			return err
		}
		_, writeErr := f.Write(data)
		if err := errors.Join(writeErr, f.Close()); err != nil {
			return err
		}
	}
	return nil
}

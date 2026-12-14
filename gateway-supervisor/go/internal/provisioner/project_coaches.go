package provisioner

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"syscall"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
)

// Only private project agents in the validated activation manifest participate.
// An imported identity is authoritative. Never replace it with a template.
func (d *sharedDelivery) prepareProjectWorkspaces(ctx context.Context, p *sourcetransferstage.SharedProjection) error {
	if p == nil || p.Slug != d.scope.slug || !identity.IsValidUsername(p.Slug) {
		return errRefuseStage
	}
	if len(p.Private) == 0 {
		return nil
	}
	l := d.m.Lifecycle
	if l == nil || l.CustomersDir != filepath.Join(d.m.OpenClawDir, "customers") {
		return errRefuseStage
	}
	var projects []string
	for _, entry := range p.Agents {
		id, _ := entry["id"].(string)
		if !p.Private[id] {
			continue
		}
		parsed := identity.ParseAgentID(id)
		if parsed.Kind != identity.AgentKindProject || parsed.Username != p.Slug ||
			entry["workspace"] != filepath.Join(l.CustomersDir, p.Slug, ".system", "project-coaches", parsed.Project) {
			return errRefuseStage
		}
		projects = append(projects, parsed.Project)
	}
	slices.Sort(projects)
	if len(slices.Compact(projects)) != len(p.Private) || len(projects) != len(p.Private) {
		return errRefuseStage
	}
	if err := l.restoreProjectCoaches(ctx, p.Slug, projects, d.current); err != nil {
		return err
	}
	if b := d.builder; b != nil {
		b.githubCheckoutReady = map[string]string{}
		if snap := b.projectSnapshot; snap != nil && snap.Slug == p.Slug && snap.UID == d.claim.custody.UID {
			for id := range p.Private {
				project := identity.ParseAgentID(id).Project
				if l.githubCheckoutReady(ctx, snap, project) {
					b.githubCheckoutReady[id] = filepath.Join(l.CustomersDir, p.Slug, "projects", project)
				}
			}
		}
	}
	return d.current(ctx)
}

func (l *LifecycleService) restoreMountedProjectAgents(ctx context.Context, snap *BrokerUserSnapshot, heldCurrent func() error) error {
	var projects []string
	for _, pa := range snap.ProjectAgents {
		if !pa.GithubBacked || !pa.Enabled || pa.Token == nil || *pa.Token == "" || pa.Status != nil && *pa.Status == "error" {
			continue
		}
		projects = append(projects, pa.ProjectID)
	}
	if len(projects) == 0 {
		return nil
	}
	if l.CustomersDir != filepath.Join(l.OpenClawDir, "customers") {
		return errRefuseStage
	}
	return l.restoreProjectCoaches(ctx, snap.Slug, projects, func(ctx context.Context) error {
		if heldCurrent != nil {
			if err := heldCurrent(); err != nil {
				return err
			}
		}
		return ctx.Err()
	})
}

func (l *LifecycleService) restoreProjectCoaches(ctx context.Context, slug string, projects []string, current func(context.Context) error) error {
	if err := current(ctx); err != nil {
		return err
	}
	if l.Gitea == nil || !identity.IsValidUsername(slug) || l.LookupEnv == nil {
		return errRefuseStage
	}
	if err := l.Gitea.EnsureProjectCoachRepo(ctx, slug); err != nil {
		return err
	}
	local, err := os.OpenRoot(l.OpenClawDir)
	if err != nil {
		return err
	}
	defer local.Close()
	var missing []string
	for _, project := range projects {
		if !identity.IsValidProjectID(project) {
			return errRefuseStage
		}
		files, err := readCoachFiles(local, coachParts(slug, project))
		if err != nil {
			return err
		}
		recorded, err := coachRestoreRecorded(local, slug, project)
		if err != nil {
			return err
		}
		if files["AGENTS.md"] == nil || files["IDENTITY.md"] == nil || !recorded {
			missing = append(missing, project)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	if err := current(ctx); err != nil {
		return err
	}
	return l.withCoachRepo(ctx, slug, func(remote *os.Root) error {
		for _, project := range missing {
			files, err := readCoachFiles(remote, []string{project})
			if err != nil {
				return err
			}
			if err := current(ctx); err != nil {
				return err
			}
			if len(files) > 0 {
				if err := restoreCoachFiles(local, coachParts(slug, project), files); err != nil {
					return err
				}
			}
			if err := recordCoachRestore(local, slug, project); err != nil {
				return err
			}
		}
		return current(ctx)
	})
}

func coachParts(slug, project string) []string {
	return []string{"customers", slug, ".system", "project-coaches", project}
}

func coachRestoreMarker(project string) (string, []byte) {
	return "." + project + ".restored", fmt.Appendf(nil, "{\"version\":1,\"project\":%q}\n", project)
}

func coachRestoreRecorded(local *os.Root, slug, project string) (bool, error) {
	dir, err := coachDirectory(local, coachParts(slug, project)[:4], false)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer dir.Close()
	name, want := coachRestoreMarker(project)
	data, err := readCoachFile(dir, name)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if string(data) != string(want) {
		return false, errRefuseStage
	}
	return true, nil
}

func recordCoachRestore(local *os.Root, slug, project string) error {
	dir, err := coachDirectory(local, coachParts(slug, project)[:4], true)
	if err != nil {
		return err
	}
	defer dir.Close()
	name, data := coachRestoreMarker(project)
	return restoreCoachFile(dir, name, data)
}

var coachManaged = []string{"SOUL.md", "USER.md", "TOOLS.md", "HEARTBEAT.md", "BOOTSTRAP.md", "BRIEF.md", "MEMORY.md", "AGENTS.md", "IDENTITY.md"}
var coachMemory = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*\.md$`)

// Pin each component and reject symlinks, including links to siblings under
// the same customer. Only validated project identifiers reach this traversal.
func coachDirectory(root *os.Root, parts []string, create bool) (*os.Root, error) {
	dir, err := root.OpenRoot(".")
	if err != nil {
		return nil, err
	}
	for _, part := range parts {
		if create {
			if err := dir.Mkdir(part, 0700); err != nil && !errors.Is(err, os.ErrExist) {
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
			return nil, errRefuseStage
		}
		sub, err := dir.OpenRoot(part)
		dir.Close()
		if err != nil {
			return nil, err
		}
		after, err := sub.Stat(".")
		if err != nil || !os.SameFile(before, after) {
			sub.Close()
			return nil, errRefuseStage
		}
		dir = sub
	}
	return dir, nil
}

func readCoachFile(dir *os.Root, name string) ([]byte, error) {
	f, err := dir.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil || !stat.Mode().IsRegular() || stat.Size() > 4<<20 || stat.Sys().(*syscall.Stat_t).Nlink != 1 {
		return nil, errRefuseStage
	}
	data, err := io.ReadAll(io.LimitReader(f, stat.Size()+1))
	if err != nil {
		return nil, err
	}
	after, err := dir.Lstat(name)
	if err != nil || !os.SameFile(stat, after) || int64(len(data)) != stat.Size() || after.Size() != stat.Size() ||
		!after.ModTime().Equal(stat.ModTime()) || after.Sys().(*syscall.Stat_t).Nlink != 1 {
		return nil, errRefuseStage
	}
	return data, nil
}

func readCoachFiles(root *os.Root, parts []string) (map[string][]byte, error) {
	result := map[string][]byte{}
	bytes := 0
	read := func(dir *os.Root, name, prefix string) error {
		data, err := readCoachFile(dir, name)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		bytes += len(data)
		if bytes > 64<<20 {
			return errRefuseStage
		}
		result[prefix+name] = data
		return nil
	}
	dir, err := coachDirectory(root, parts, false)
	if errors.Is(err, os.ErrNotExist) {
		return result, nil
	}
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	for _, name := range coachManaged {
		if err := read(dir, name, ""); err != nil {
			return nil, err
		}
	}
	memory, err := coachDirectory(dir, []string{"memory"}, false)
	if errors.Is(err, os.ErrNotExist) {
		return result, nil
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
	entries, err := listing.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if coachMemory.MatchString(entry.Name()) {
			if err := read(memory, entry.Name(), "memory/"); err != nil {
				return nil, err
			}
		}
	}
	return result, nil
}

func restoreCoachFiles(root *os.Root, parts []string, files map[string][]byte) error {
	dir, err := coachDirectory(root, parts, true)
	if err != nil {
		return err
	}
	defer dir.Close()
	var memory *os.Root
	for name, data := range files {
		if filepath.Dir(name) != "memory" {
			continue
		}
		if memory == nil {
			memory, err = coachDirectory(dir, []string{"memory"}, true)
			if err != nil {
				return err
			}
			defer memory.Close()
		}
		if err := restoreCoachFile(memory, filepath.Base(name), data); err != nil {
			return err
		}
	}
	// The two readiness markers are written last for safe partial retries.
	for _, name := range coachManaged {
		if data, ok := files[name]; ok {
			if err := restoreCoachFile(dir, name, data); err != nil {
				return err
			}
		}
	}
	return nil
}

func restoreCoachFile(dir *os.Root, name string, data []byte) error {
	if _, err := readCoachFile(dir, name); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	tmp := fmt.Sprintf(".restore-%x", nonce)
	f, err := dir.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer dir.Remove(tmp)
	_, writeErr := f.Write(data)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	return dir.Link(tmp, name)
}

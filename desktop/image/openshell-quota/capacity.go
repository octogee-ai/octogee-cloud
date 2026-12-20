package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// Labels set by the pinned OpenShell Docker driver after copying template
// labels. Only the workload carries the workspace. Its helpers must remain
// available even at capacity so restart and cleanup can complete.
const (
	roleKey      = "openshell.ai/isolation-role"
	ownerKey     = "openshell.ai/managed-by"
	workspaceKey = "openshell.ai/sandbox-workspace"
	sandboxKey   = "openshell.ai/sandbox-id"

	maxWorkspaceSandboxes = 2
	maxWorkerSandboxes    = 4
	minFreeBytes          = 4 << 30
	minFreeInodes         = 65536
)

var errCapacity = errors.New("OpenShell worker capacity reached")

type workload struct {
	ID     string
	Labels map[string]string
}

func (w workload) workspace() (string, error) {
	// The runtime extractor has no labels. All other containers must
	// use a role known to the pinned driver.
	if len(w.Labels) == 0 {
		return "", nil
	}
	switch w.Labels[roleKey] {
	case "supervisor", "identity", "staging":
		if w.Labels[ownerKey] != "openshell" || w.Labels[workspaceKey] != "" {
			return "", errors.New("unexpected OpenShell helper labels")
		}
		return "", nil
	case "sandbox":
	default:
		return "", errors.New("unknown OpenShell container role")
	}
	name := w.Labels[workspaceKey]
	if w.Labels[ownerKey] != "openshell" || strings.TrimSpace(name) == "" || strings.TrimSpace(w.Labels[sandboxKey]) == "" {
		return "", errors.New("missing OpenShell workload identity")
	}
	return name, nil
}

// Count containers even after stop, until Docker removes their writable layer.
// The Docker daemon is authoritative across worker and quota service restarts.
func capacity(data []byte, t http.RoundTripper, free func(string) (storage, error)) error {
	var proposed workload
	if err := json.Unmarshal(data, &proposed); err != nil {
		return err
	}
	workspace, err := proposed.workspace()
	if err != nil || workspace == "" {
		return err
	}
	for _, dir := range []string{"/var/lib/docker", "/var/lib/containerd"} {
		available, err := free(dir)
		if err != nil {
			return fmt.Errorf("storage check: %w", err)
		}
		if available.bytes < minFreeBytes || (!available.dynamicInodes && available.inodes < minFreeInodes) {
			return errCapacity
		}
	}

	filters, err := json.Marshal(map[string][]string{"label": {ownerKey + "=openshell", roleKey + "=sandbox"}})
	if err != nil {
		return err
	}
	client := http.Client{Transport: t, Timeout: 8 * time.Second}
	res, err := client.Get("http://docker/containers/json?all=1&filters=" + url.QueryEscape(string(filters)))
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return errors.New("Docker inventory unavailable")
	}
	const maxList = 4 << 20
	b, err := io.ReadAll(io.LimitReader(res.Body, maxList+1))
	var current []workload
	if err != nil || len(b) > maxList || json.Unmarshal(b, &current) != nil || current == nil {
		return errors.New("incomplete Docker inventory")
	}
	matching := 0
	for _, w := range current {
		name, err := w.workspace()
		if err != nil || name == "" || w.ID == "" {
			return errors.New("unexpected Docker inventory entry")
		}
		if name == workspace {
			matching++
		}
	}
	if len(current) >= maxWorkerSandboxes || matching >= maxWorkspaceSandboxes {
		return errCapacity
	}
	return nil
}

type storage struct {
	bytes, inodes uint64
	dynamicInodes bool
}

func freeStorage(dir string) (storage, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(dir, &stat); err != nil {
		return storage{}, err
	}
	return filesystemStorage(stat)
}

func filesystemStorage(stat syscall.Statfs_t) (storage, error) {
	// Builder uses Btrfs, which allocates inodes dynamically and reports
	// zero for both inode counters. Keep the byte check on every filesystem.
	const btrfsMagic = 0x9123683e
	dynamic := uint32(stat.Type) == btrfsMagic && stat.Files == 0 && stat.Ffree == 0
	if stat.Bsize <= 0 || (stat.Files == 0 && !dynamic) || stat.Ffree > stat.Files || stat.Bavail > stat.Blocks {
		return storage{}, errors.New("invalid filesystem capacity")
	}
	if uint64(stat.Bavail) > ^uint64(0)/uint64(stat.Bsize) {
		return storage{}, errors.New("filesystem capacity overflow")
	}
	return storage{uint64(stat.Bavail) * uint64(stat.Bsize), uint64(stat.Ffree), dynamic}, nil
}

package main

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"syscall"
)

// Labels set by the pinned OpenShell Docker driver after copying template
// labels. Only the workload carries the workspace. Its helpers must remain
// available even at capacity so restart and cleanup can complete.
const (
	roleKey      = "openshell.ai/isolation-role"
	ownerKey     = "openshell.ai/managed-by"
	workspaceKey = "openshell.ai/sandbox-workspace"
	sandboxKey   = "openshell.ai/sandbox-id"

	defaultMaxWorkspaceSandboxes = 2
	defaultMaxWorkerSandboxes    = 4
	minFreeBytes                 = 4 << 30
	minFreeInodes                = 65536
)

// The workload identity comes from the driver, never from arbitrary template
// labels. Keep legacy containers and the unlabeled extractor in the active cap.
func driverIdentity(labels map[string]string, names ...string) (pending, error) {
	for _, name := range names {
		match := driverNameRe.FindStringSubmatch(name)
		if match == nil {
			continue
		}
		if labels[roleKey] == "" {
			return pending{}, errors.New("missing OpenShell driver identity")
		}
		if labels[roleKey] == "sandbox" && match[1] != labels[workspaceKey] {
			return pending{}, errors.New("conflicting OpenShell workspace")
		}
	}
	switch labels[roleKey] {
	case "":
		for k := range labels {
			if strings.HasPrefix(k, "openshell.ai/") {
				return pending{}, errors.New("missing OpenShell role")
			}
		}
		return pending{}, nil
	case "supervisor", "identity", "staging":
		if labels[ownerKey] != "openshell" || labels[workspaceKey] != "" {
			return pending{}, errors.New("unexpected OpenShell helper labels")
		}
		return pending{}, nil
	case "sandbox":
		ws, id := labels[workspaceKey], labels[sandboxKey]
		if labels[ownerKey] != "openshell" || (ws != "octogee" && !workspaceStrictRe.MatchString(ws)) || strings.TrimSpace(id) == "" {
			return pending{}, errors.New("invalid OpenShell workload identity")
		}
		return pending{ws, id}, nil
	default:
		return pending{}, errors.New("unknown OpenShell container role")
	}
}

func checkStorage(free func(string) (storage, error)) (int, error) {
	for _, dir := range []string{"/var/lib/docker", "/var/lib/containerd"} {
		available, err := free(dir)
		if err != nil {
			return http.StatusServiceUnavailable, fmt.Errorf("storage check: %w", err)
		}
		if available.bytes < minFreeBytes || (!available.dynamicInodes && available.inodes < minFreeInodes) {
			return http.StatusTooManyRequests, fmt.Errorf("insufficient storage reserve on %s", dir)
		}
	}
	return 0, nil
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

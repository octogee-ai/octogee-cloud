package workspace

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/workspacelease"
)

const supervisorMutationLock = "octogee.workspace-mutation.lock"

type leaseLayout struct {
	root, customers, workspace, project, workspaceLockDir, projectLockDir string
}

func newLeaseLayout(t *testing.T) leaseLayout {
	t.Helper()
	root := t.TempDir()
	l := leaseLayout{
		root:             root,
		customers:        filepath.Join(root, "customers"),
		workspace:        filepath.Join(root, "customers", "alice"),
		project:          filepath.Join(root, "customers", "alice", "projects", "demo"),
		workspaceLockDir: filepath.Join(root, "git-metadata", "alice", "workspace.git"),
		projectLockDir:   filepath.Join(root, "git-source-switch-locks", "alice", "demo.git"),
	}
	for _, dir := range []string{l.workspace, l.project, l.workspaceLockDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("CUSTOMERS_DIR", l.customers)
	return l
}

func holdSupervisorLease(t *testing.T, lockDir string) {
	t.Helper()
	lock := filepath.Join(lockDir, supervisorMutationLock)
	if err := os.MkdirAll(lock, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lock, "6f1c3a52-7d1e-4b8a-9c3e-2a4b5c6d7e8f"), []byte("6f1c3a52-7d1e-4b8a-9c3e-2a4b5c6d7e8f\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceMutationLeaseExcludesTheSupervisor(t *testing.T) {
	for _, tc := range []struct {
		name    string
		dir     func(leaseLayout) string
		lockDir func(leaseLayout) string
	}{
		{"workspace", func(l leaseLayout) string { return l.workspace }, func(l leaseLayout) string { return l.workspaceLockDir }},
		{"project", func(l leaseLayout) string { return l.project }, func(l leaseLayout) string { return l.projectLockDir }},
	} {
		t.Run(tc.name+" held by the supervisor", func(t *testing.T) {
			l := newLeaseLayout(t)
			if err := os.MkdirAll(tc.lockDir(l), 0o700); err != nil {
				t.Fatal(err)
			}
			holdSupervisorLease(t, tc.lockDir(l))
			if release, ok := AcquireWorkspaceMutationLease(tc.dir(l)); ok {
				release()
				t.Fatal("edge took the lease while the supervisor held it")
			}
		})
		t.Run(tc.name+" held by the edge", func(t *testing.T) {
			l := newLeaseLayout(t)
			release, ok := AcquireWorkspaceMutationLease(tc.dir(l))
			if !ok {
				t.Fatal("lease refused on an idle checkout")
			}
			lock := filepath.Join(tc.lockDir(l), supervisorMutationLock)
			if st, err := os.Stat(lock); err != nil || !st.IsDir() {
				t.Fatalf("supervisor lock path %s not held: %v", lock, err)
			}
			if _, again := AcquireWorkspaceMutationLease(tc.dir(l)); again {
				t.Fatal("second edge lease granted")
			}
			release()
			if _, err := os.Stat(lock); !os.IsNotExist(err) {
				t.Fatalf("lock not released: %v", err)
			}
		})
	}
}

func TestWorkspaceMutationLeaseIgnoresTheCheckoutGitPointer(t *testing.T) {
	l := newLeaseLayout(t)
	redirect := filepath.Join(l.root, "agent-chosen.git")
	if err := os.MkdirAll(redirect, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(l.workspace, ".git"), []byte("gitdir: "+redirect+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	holdSupervisorLease(t, l.workspaceLockDir)
	if release, ok := AcquireWorkspaceMutationLease(l.workspace); ok {
		release()
		t.Fatal("a rewritten .git pointer moved the lease away from the trusted metadata")
	}

	unmanaged := filepath.Join(l.root, "elsewhere")
	if err := os.MkdirAll(unmanaged, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unmanaged, ".git"), []byte("gitdir: "+redirect+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if release, ok := AcquireWorkspaceMutationLease(unmanaged); ok {
		release()
		t.Fatal("an unmanaged checkout without a .git directory was leased")
	}
	if _, err := os.Stat(filepath.Join(redirect, supervisorMutationLock)); !os.IsNotExist(err) {
		t.Fatalf("lock written under the agent-chosen directory: %v", err)
	}
}

func TestWorkspaceMutationLeaseRequiresGitMetadata(t *testing.T) {
	l := newLeaseLayout(t)
	if err := os.RemoveAll(l.workspaceLockDir); err != nil {
		t.Fatal(err)
	}
	if release, ok := AcquireWorkspaceMutationLease(l.workspace); ok {
		release()
		t.Fatal("managed workspace leased without its git metadata")
	}
	bare := filepath.Join(l.root, "no-git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	if release, ok := AcquireWorkspaceMutationLease(bare); ok {
		release()
		t.Fatal("checkout leased without a lock")
	}
}

func TestClonePublishesWithExplicitRootLease(t *testing.T) {
	// Stub Git entirely offline. Only create the staging checkout that clone
	// would have made. Publication and both sides of the lease are real.
	bin := t.TempDir()
	const git = `#!/bin/sh
for arg; do
 case "$arg" in
 clone) clone=yes ;;
 config) exit 0 ;;
 esac
done
[ "$clone" = yes ] && /bin/mkdir "$arg/.git"
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(git), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	for _, state := range []string{"missing", "placeholder"} {
		t.Run(state, func(t *testing.T) {
			l := newLeaseLayout(t)
			t.Setenv("CUSTOMERS_DIR", filepath.Join(t.TempDir(), "customers"))
			if state == "missing" {
				if err := os.Remove(l.project); err != nil {
					t.Fatal(err)
				}
			}
			clone := func() (string, error) {
				return CloneGithubProjectCheckout(t.Context(), nil, l.customers, "alice", "demo", "example", "demo", "fixture")
			}
			lease, err := workspacelease.Acquire(l.project, l.customers)
			if err != nil || lease == nil {
				t.Fatalf("supervisor lease: %v", err)
			}
			status, err := clone()
			if releaseErr := lease.Release(); releaseErr != nil {
				t.Fatal(releaseErr)
			}
			if status != "" || err == nil || err.Error() != "workspace mutation lease unavailable" || inspectCheckoutState(l.project) != state {
				t.Fatalf("competing clone changed %s destination: %q, %v", state, status, err)
			}
			if status, err = clone(); err != nil || status != "cloned" || inspectCheckoutState(l.project) != "ready" {
				t.Fatalf("idle clone failed: %q, %v", status, err)
			}
			if _, err := os.Stat(filepath.Join(l.projectLockDir, supervisorMutationLock)); !os.IsNotExist(err) {
				t.Fatalf("mutation lease left behind: %v", err)
			}
			if status, err = clone(); err != nil || status != "exists" {
				t.Fatalf("retry: %q, %v", status, err)
			}
		})
	}
}

func TestCloneOfAReadyCheckoutQuarantinesALeftoverPreviousCheckout(t *testing.T) {
	l := newLeaseLayout(t)
	if err := os.MkdirAll(filepath.Join(l.project, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	leftover := filepath.Join(filepath.Dir(l.project), ".demo-retired-0123456789abcdef")
	if err := os.MkdirAll(leftover, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(leftover, "old.txt"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}

	status, err := CloneGithubProjectCheckout(t.Context(), nil, l.customers, "alice", "demo", "example", "demo", "fixture")
	if err != nil || status != "exists" {
		t.Fatalf("clone = %q %v", status, err)
	}
	if _, err := os.Lstat(leftover); !os.IsNotExist(err) {
		t.Fatalf("the leftover previous checkout must be removed: %v", err)
	}
	quarantined, err := filepath.Glob(filepath.Join(l.root, "git-worktree-quarantine", "alice", "demo-*", "old.txt"))
	if err != nil || len(quarantined) != 1 {
		t.Fatalf("the leftover previous checkout must be quarantined: %v %v", quarantined, err)
	}
	data, err := os.ReadFile(quarantined[0])
	if err != nil || string(data) != "old" {
		t.Fatalf("the leftover previous checkout must be quarantined: %q %v", data, err)
	}
}

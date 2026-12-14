package workspace

import (
	"os"
	"path/filepath"
	"testing"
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

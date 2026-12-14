package internalroutes

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/workspace"
)

func projectAgentSaveFixture(t *testing.T) (root, remote string, svc *PersistenceService) {
	t.Helper()
	root = t.TempDir()
	coach := filepath.Join(root, "alice", ".system", "project-coaches", "site")
	if err := os.MkdirAll(filepath.Join(coach, "memory"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"AGENTS.md": "# Project agent\n", "IDENTITY.md": "- Name: Site\n", "memory/2026-12-14.md": "remembered\n"} {
		if err := os.WriteFile(filepath.Join(coach, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	remote = filepath.Join(t.TempDir(), "project_coaches.git")
	if out, err := exec.Command("git", "init", "--bare", "--initial-branch=main", remote).CombinedOutput(); err != nil {
		t.Fatalf("init remote: %v %s", err, out)
	}
	svc = NewPersistenceService(ProjectPersistenceDeps{
		Getenv: func(string) string { return "" },
		ReadUser: func(_ context.Context, slug string) (PersistenceUser, error) {
			return PersistenceUser{
				UID: "u-alice", Slug: slug, GatewayID: "gw-1", Status: "complete", CheckpointEpoch: 3, CheckpointState: "serving",
				ProjectAgents: []PersistenceProjectAgent{{ProjectID: "site", GithubBacked: true, Enabled: true, Status: "ready", Token: "agent-token"}},
			}, nil
		},
		ResolveUser:  func(r, s string) (string, bool) { return filepath.Join(r, s), true },
		TrustedGitea: func(_, repo string) bool { return repo == "workspace" },
		CommitAndPush: func(context.Context, string, workspace.CommitAndPushOptions) (workspace.CommitAndPushResult, *workspace.GitError) {
			return workspace.CommitAndPushResult{Pushed: true, NothingToCommit: true, Commit: strings.Repeat("a", 40)}, nil
		},
		RecordCheckpoint:    func(context.Context, CheckpointRecordInput) error { return nil },
		ReadWorkspaceCommit: func(context.Context, string) (string, bool) { return strings.Repeat("a", 40), true },
		ProjectAgentTransport: func(_ context.Context, slug string, write bool) (string, []string, error) {
			if slug != "alice" || !write {
				t.Errorf("project agent transport requested for %q write=%v", slug, write)
			}
			return remote, nil, nil
		},
	})
	return root, remote, svc
}

func remoteProjectAgentFile(t *testing.T, remote, name string) string {
	t.Helper()
	out, err := exec.Command("git", "--git-dir", remote, "show", "main:site/"+name).CombinedOutput()
	if err != nil {
		t.Fatalf("project agent file %s was not saved: %v %s", name, err, out)
	}
	return string(out)
}

func TestSavesPushProjectAgentWorkspacesForExternallyHostedProjects(t *testing.T) {
	saves := map[string]func(*PersistenceService, string) error{
		"shared flush": func(svc *PersistenceService, root string) error {
			_, err := svc.PersistSharedUserFiles(context.Background(), root, "alice", false)
			return err
		},
		"project save": func(svc *PersistenceService, root string) error {
			_, err := svc.PersistUserProjects(context.Background(), root, "alice")
			return err
		},
		"builder checkpoint": func(svc *PersistenceService, root string) error {
			_, err := svc.ObserveBuilderWorkspaceCheckpoint(context.Background(), root, "alice")
			return err
		},
	}
	for name, save := range saves {
		t.Run(name, func(t *testing.T) {
			root, remote, svc := projectAgentSaveFixture(t)
			if err := save(svc, root); err != nil {
				t.Fatal(err)
			}
			if got := remoteProjectAgentFile(t, remote, "AGENTS.md"); got != "# Project agent\n" {
				t.Fatalf("AGENTS.md = %q", got)
			}
			if got := remoteProjectAgentFile(t, remote, "memory/2026-12-14.md"); got != "remembered\n" {
				t.Fatalf("memory = %q", got)
			}

			coach := filepath.Join(root, "alice", ".system", "project-coaches", "site")
			if err := os.WriteFile(filepath.Join(coach, "AGENTS.md"), []byte("# Project agent v2\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(coach, "memory", "2026-12-14.md")); err != nil {
				t.Fatal(err)
			}
			if err := save(svc, root); err != nil {
				t.Fatal(err)
			}
			if got := remoteProjectAgentFile(t, remote, "AGENTS.md"); got != "# Project agent v2\n" {
				t.Fatalf("changed AGENTS.md = %q", got)
			}
			if out, err := exec.Command("git", "--git-dir", remote, "cat-file", "-e", "main:site/memory/2026-12-14.md").CombinedOutput(); err == nil {
				t.Fatalf("a removed memory file must be removed remotely: %s", out)
			}
		})
	}
}

func TestProjectAgentWorkspaceWithoutFilesFailsTheSave(t *testing.T) {
	root, _, svc := projectAgentSaveFixture(t)
	if err := os.RemoveAll(filepath.Join(root, "alice", ".system")); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PersistSharedUserFiles(context.Background(), root, "alice", false); err == nil {
		t.Fatal("a configured project agent without durable files must fail the save")
	}
}

func TestAFailedProjectAgentSaveStillWritesTheWorkspaceCheckpoint(t *testing.T) {
	saves := map[string]func(*PersistenceService, string) error{
		"shared flush": func(svc *PersistenceService, root string) error {
			_, err := svc.PersistSharedUserFiles(context.Background(), root, "alice", false)
			return err
		},
		"builder checkpoint": func(svc *PersistenceService, root string) error {
			_, err := svc.ObserveBuilderWorkspaceCheckpoint(context.Background(), root, "alice")
			return err
		},
	}
	failures := map[string]func(t *testing.T, root string, svc *PersistenceService){
		"refused": func(t *testing.T, root string, _ *PersistenceService) {
			if err := os.RemoveAll(filepath.Join(root, "alice", ".system")); err != nil {
				t.Fatal(err)
			}
		},
		"failing": func(_ *testing.T, _ string, svc *PersistenceService) {
			svc.deps.ProjectAgentTransport = func(context.Context, string, bool) (string, []string, error) {
				return "", nil, errors.New("project agent transport unavailable")
			}
		},
	}
	for saveName, save := range saves {
		for failureName, fail := range failures {
			t.Run(saveName+" "+failureName, func(t *testing.T) {
				root, _, svc := projectAgentSaveFixture(t)
				fail(t, root, svc)
				var records atomic.Int32
				svc.deps.RecordCheckpoint = func(context.Context, CheckpointRecordInput) error {
					records.Add(1)
					return nil
				}
				if err := save(svc, root); err == nil {
					t.Fatal("the project agent failure must still be returned")
				}
				if records.Load() != 1 {
					t.Fatalf("the workspace checkpoint must be written despite the project agent failure: records=%d", records.Load())
				}
			})
		}
	}
}

func TestCleanAutosaveTicksPushOnlyChangedProjectAgentWorkspaces(t *testing.T) {
	root, remote, svc := projectAgentSaveFixture(t)
	transport := svc.deps.ProjectAgentTransport
	var transports, records atomic.Int32
	svc.deps.ProjectAgentTransport = func(ctx context.Context, slug string, write bool) (string, []string, error) {
		transports.Add(1)
		return transport(ctx, slug, write)
	}
	svc.deps.RecordCheckpoint = func(context.Context, CheckpointRecordInput) error {
		records.Add(1)
		return nil
	}
	tick := func() {
		t.Helper()
		if _, err := svc.PersistSharedUserFiles(context.Background(), root, "alice", true); err != nil {
			t.Fatal(err)
		}
	}
	pushes := func() string {
		t.Helper()
		out, err := exec.Command("git", "--git-dir", remote, "rev-list", "--count", "main").CombinedOutput()
		if err != nil {
			t.Fatalf("%v %s", err, out)
		}
		return strings.TrimSpace(string(out))
	}

	tick()
	if transports.Load() != 1 || records.Load() != 1 || pushes() != "1" {
		t.Fatalf("first tick: transports=%d records=%d pushes=%s", transports.Load(), records.Load(), pushes())
	}
	for range 10 {
		tick()
	}
	if transports.Load() != 1 || records.Load() != 1 || pushes() != "1" {
		t.Fatalf("unchanged ticks must not reach the broker or push: transports=%d records=%d pushes=%s", transports.Load(), records.Load(), pushes())
	}

	coach := filepath.Join(root, "alice", ".system", "project-coaches", "site")
	if err := os.WriteFile(filepath.Join(coach, "memory", "2026-12-15.md"), []byte("new note\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tick()
	if transports.Load() != 2 || pushes() != "2" {
		t.Fatalf("a changed agent workspace must be pushed on a clean tick: transports=%d pushes=%s", transports.Load(), pushes())
	}
	if got := remoteProjectAgentFile(t, remote, "memory/2026-12-15.md"); got != "new note\n" {
		t.Fatalf("new memory = %q", got)
	}
	if records.Load() != 1 {
		t.Fatalf("an agent-only change must not write the workspace checkpoint: records=%d", records.Load())
	}
}

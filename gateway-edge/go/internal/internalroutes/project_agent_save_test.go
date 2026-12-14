package internalroutes

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

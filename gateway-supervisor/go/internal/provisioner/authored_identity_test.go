package provisioner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/prebootconfig"
)

const alphaCoach, betaCoach = "octogee-alice-proj-alpha-coach", "octogee-alice-proj-beta-coach"

// Each pair is a file and what the pinned OpenClaw build leaves in its place.
var authoredIdentities = map[string]struct{ authored, registered string }{
	freshCoach: {"# Who I am\n\n- **Name:** Scout\n- **Emoji:** x\n\nI like maps.", "# Who I am\n\n- Name: octogee-alice-coach\n- **Emoji:** x\n\nI like maps.\n"},
	alphaCoach: {"# Alpha\n\n- Emoji: x\n\nKeep the tests green.\n", "# Alpha\n\n- Emoji: x\n- Name: octogee-alice-proj-alpha-coach\n\nKeep the tests green.\n"},
	betaCoach:  {"- Name: Ranger\n- _Name_: Other\n", "- Name: octogee-alice-proj-beta-coach\n"},
}

type identityRPC struct {
	multiAgentMountRPC
	registered map[string]string
	failOn     string
	requested  []string
}

func (r *identityRPC) AgentsCreate(ctx context.Context, params map[string]any) (string, error) {
	id, _ := params["name"].(string)
	r.requested = append(r.requested, id)
	if asMap(asMap(r.cfg["agents"])["entries"])[id] != nil {
		return "", &OpenclawWireError{Code: "rpc-error", Message: `agent "` + id + `" already exists`}
	}
	if err := os.WriteFile(filepath.Join(params["workspace"].(string), "IDENTITY.md"), []byte(r.registered[id]), 0600); err != nil {
		return "", err
	}
	if id == r.failOn {
		return "", errors.New("connection lost")
	}
	return r.multiAgentMountRPC.AgentsCreate(ctx, params)
}

func (r *identityRPC) ConfigPatch(context.Context, any, string, []string) (ConfigPatchResult, error) {
	return ConfigPatchResult{OK: true, Hash: "next"}, nil
}

func (r *identityRPC) SecretsReload(context.Context) (SecretsReloadResult, error) {
	return SecretsReloadResult{OK: true}, nil
}

type authoredMove struct {
	*LifecycleService
	rpc        *identityRPC
	snap       *BrokerUserSnapshot
	commits    map[string]string
	workspaces map[string]string
	git        func(string, ...string) string
}

func newAuthoredMove(t *testing.T) *authoredMove {
	t.Helper()
	srv, git, fixture, _ := checkoutFixture(t)
	l := checkoutService(t, srv)
	l.GatewayID, l.Runtime, l.Log = "gw-fixture", NewRuntimeTracker(), func(string) {}
	l.AgentsDir, l.OpenClawConfig, l.ConfigCache = filepath.Join(l.OpenClawDir, "agents"), filepath.Join(l.OpenClawDir, "openclaw.json"), &ConfigCache{}
	l.mountProfiles = prebootconfig.BrokerProfileSweepOptions{
		AgentsDir:     l.AgentsDir,
		ReadAuthStore: func(context.Context, string) (map[string]any, error) { return map[string]any{}, nil },
		SecretsApply:  func(context.Context, prebootconfig.OpenClawSecretsPlan) error { return nil },
	}
	rpc := &identityRPC{multiAgentMountRPC: multiAgentMountRPC{root: l.OpenClawDir}, registered: map[string]string{}}
	l.RPC = rpc
	owner, token, fenced := "oooooooooooooooooooooooooo", "fixture", true
	m := &authoredMove{LifecycleService: l, rpc: rpc, git: git, commits: map[string]string{}, workspaces: map[string]string{}}
	m.snap = &BrokerUserSnapshot{UID: "uid", Slug: "alice", GatewayID: l.GatewayID, RepoURL: srv.URL, RuntimeMutationFenced: &fenced, ProjectCheckoutScope: "workspace-and-projects", CustomerMMUserID: &owner, CoachToken: token}
	m.snap.RestoreAuthority = &RestoreAuthority{UID: "uid", Slug: "alice", GatewayID: l.GatewayID, MigrationID: "migration", FreshRuntimeStores: true, Phase: "dispatched"}
	for _, project := range []string{"", "alpha", "beta"} {
		id, repo, workspace := freshCoach, "workspace", filepath.Join(l.CustomersDir, "alice")
		if project != "" {
			id, repo, workspace = "octogee-alice-proj-"+project+"-coach", "proj-"+project, filepath.Join(workspace, "projects", project)
			m.snap.Projects = append(m.snap.Projects, BrokerProjectRestore{ProjectSlug: project, GiteaRepoName: repo})
			m.snap.ProjectAgents = append(m.snap.ProjectAgents, BrokerProjectAgent{ProjectID: project, Enabled: true, Token: &token})
		}
		git(fixture, "checkout", "-q", "-B", repo, "main")
		if err := os.WriteFile(filepath.Join(fixture, "IDENTITY.md"), []byte(authoredIdentities[id].authored), 0600); err != nil {
			t.Fatal(err)
		}
		git(fixture, "add", ".")
		git(fixture, "-c", "user.email=fixture@example.com", "-c", "user.name=Fixture", "commit", "-qm", "identity")
		bare := filepath.Join(filepath.Dir(fixture), "alice", repo+".git")
		if project != "" {
			git(fixture, "init", "-q", "--bare", "-b", "main", bare)
		}
		git(fixture, "push", "-q", bare, repo+":main")
		git(bare, "update-server-info")
		m.commits[repo], m.workspaces[id], rpc.registered[id] = git(fixture, "rev-parse", "HEAD"), workspace, authoredIdentities[id].registered
	}
	return m
}

func (m *authoredMove) restore(t *testing.T) error {
	return m.restoreCommittedWorkspace(t.Context(), m.snap, m.commits, func() error { return nil })
}

func (m *authoredMove) register(t *testing.T) error {
	return m.applyRuntimeMountConfigPatch(t.Context(), m.snap, func() error { return nil })
}

func (m *authoredMove) write(t *testing.T, id, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(m.workspaces[id], name), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func (m *authoredMove) read(t *testing.T, id, name string) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(m.workspaces[id], name))
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

func (m *authoredMove) wantAuthored(t *testing.T) {
	t.Helper()
	for id, workspace := range m.workspaces {
		if got := m.read(t, id, "IDENTITY.md"); got != authoredIdentities[id].authored {
			t.Errorf("%s identity = %q, want the authored file", id, got)
		}
		if changed := m.git(workspace, "status", "--porcelain", "--untracked-files=no"); changed != "" {
			t.Errorf("%s has changed tracked files: %s", id, changed)
		}
	}
}

func TestMoveKeepsAuthoredAgentIdentities(t *testing.T) {
	m := newAuthoredMove(t)
	if err := m.restore(t); err != nil {
		t.Fatal(err)
	}
	m.rpc.failOn = alphaCoach
	if err := m.register(t); err == nil {
		t.Fatal("registration succeeded without one of its agents")
	}
	m.rpc.failOn = ""
	if err := m.restore(t); err != nil {
		t.Fatalf("retry refused the partly registered target: %v", err)
	}
	if err := m.register(t); err != nil {
		t.Fatal(err)
	}
	if got := len(asMap(asMap(m.rpc.cfg["agents"])["entries"])); got != len(m.workspaces) {
		t.Fatalf("%d agents registered, want %d", got, len(m.workspaces))
	}
	m.wantAuthored(t)
	m.Runtime.MarkMounted("alice")
	if err := m.restore(t); err != nil {
		t.Fatalf("mounted replay refused: %v", err)
	}
}

func TestMoveLeavesTrackedFilesUnchanged(t *testing.T) {
	m := newAuthoredMove(t)
	if err := m.restore(t); err != nil {
		t.Fatal(err)
	}
	if err := m.register(t); err != nil {
		t.Fatal(err)
	}
	m.wantAuthored(t)
}

func TestMoveContinuesAfterAnInterruptedRegistration(t *testing.T) {
	m := newAuthoredMove(t)
	if err := m.restore(t); err != nil {
		t.Fatal(err)
	}
	for id, identity := range authoredIdentities {
		m.write(t, id, "IDENTITY.md", identity.registered)
	}
	lost := errors.New("authority lost")
	if err := m.restoreCheckout(t.Context(), "alice", "", "workspace", m.commits["workspace"], false, func() error { return lost }); !errors.Is(err, lost) {
		t.Errorf("restore without authority = %v", err)
	}
	if got := m.read(t, freshCoach, "IDENTITY.md"); got != authoredIdentities[freshCoach].registered {
		t.Errorf("restore without authority changed the identity to %q", got)
	}
	edited := authoredIdentities[freshCoach].registered + "I also like boats.\n"
	edit := func() error {
		m.write(t, freshCoach, "IDENTITY.md", edited)
		return nil
	}
	if err := m.restoreCheckout(t.Context(), "alice", "", "workspace", m.commits["workspace"], false, edit); !errors.Is(err, errRestoreDrift) {
		t.Errorf("restore during an owner edit = %v, want it refused", err)
	}
	if got := m.read(t, freshCoach, "IDENTITY.md"); got != edited {
		t.Errorf("restore replaced the owner's edit with %q", got)
	}
	m.write(t, freshCoach, "IDENTITY.md", authoredIdentities[freshCoach].registered)
	m.git(m.workspaces[freshCoach], "checkout", "-q", "-b", "elsewhere")
	if err := m.restore(t); err == nil {
		t.Error("restored a checkout on another branch")
	}
	if got := m.read(t, freshCoach, "IDENTITY.md"); got != authoredIdentities[freshCoach].registered {
		t.Errorf("refused restore changed the identity to %q", got)
	}
	m.git(m.workspaces[freshCoach], "checkout", "-q", "main")
	if err := m.restore(t); err != nil {
		t.Fatal(err)
	}
	m.wantAuthored(t)
}

func TestMoveDoesNotRegisterAnAgentWithAnUnreadableIdentity(t *testing.T) {
	m := newAuthoredMove(t)
	if err := m.restore(t); err != nil {
		t.Fatal(err)
	}
	identity := filepath.Join(m.workspaces[freshCoach], "IDENTITY.md")
	if err := os.Chmod(identity, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(identity); err == nil {
		t.Skip("this user can read every file")
	}
	if err := m.register(t); !errors.Is(err, os.ErrPermission) {
		t.Errorf("registration = %v, want the read error", err)
	}
	if len(m.rpc.requested) != 0 {
		t.Errorf("asked OpenClaw to create %v without a copy of the identity", m.rpc.requested)
	}
}

func TestMoveRefusesOwnerEditsBesideARegisteredName(t *testing.T) {
	m := newAuthoredMove(t)
	if err := m.restore(t); err != nil {
		t.Fatal(err)
	}
	registered := authoredIdentities[freshCoach].registered
	for _, tc := range []struct{ name, file, content string }{
		{"another line", "IDENTITY.md", registered + "I also like boats.\n"},
		{"another name", "IDENTITY.md", "# Who I am\n\n- Name: Pathfinder\n- **Emoji:** x\n\nI like maps.\n"},
		{"the ID of another agent", "IDENTITY.md", "# Who I am\n\n- Name: octogee-alice-proj-alpha-coach\n- **Emoji:** x\n\nI like maps.\n"},
		{"a second name", "IDENTITY.md", registered + "- Name: Scout\n"},
		{"another file", "content", "edited"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m.write(t, freshCoach, "content", "test")
			m.write(t, freshCoach, "IDENTITY.md", registered)
			m.write(t, freshCoach, tc.file, tc.content)
			if err := m.restore(t); !errors.Is(err, errRestoreDrift) {
				t.Fatalf("restore = %v, want it refused", err)
			}
			if got := m.read(t, freshCoach, tc.file); got != tc.content {
				t.Errorf("%s = %q, want the edit kept", tc.file, got)
			}
		})
	}
	m.write(t, freshCoach, "content", "test")
	m.write(t, freshCoach, "IDENTITY.md", registered)
	m.Runtime.MarkMounted("alice")
	if err := m.restore(t); !errors.Is(err, errRestoreDrift) {
		t.Fatalf("mounted replay = %v, want the changed file refused", err)
	}
}

func TestMountKeepsAnUncommittedAuthoredIdentity(t *testing.T) {
	m := newAuthoredMove(t)
	if err := m.restore(t); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.OpenClawConfig, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	edited := "# Who I am\r\n\r\n- **Name:** Pathfinder\r\n"
	m.write(t, freshCoach, "IDENTITY.md", edited)
	m.rpc.registered[freshCoach] = "# Who I am\n\n- Name: octogee-alice-coach\n"
	if err := m.applyUserMountConfigPatch(t.Context(), m.snap); err != nil {
		t.Fatal(err)
	}
	if got := m.read(t, freshCoach, "IDENTITY.md"); got != edited {
		t.Fatalf("identity = %q, want the owner's uncommitted edit", got)
	}
}

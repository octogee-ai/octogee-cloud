package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/giteabroker"
)

type mountProbeRPC struct {
	GatewayRPCClient
	onConfigGet func()
	calls       int
}

var errMountProbeStop = &OpenclawWireError{Code: "invalid-response", Message: "mount probe stops at the config patch"}

func (r *mountProbeRPC) ConfigGet(context.Context) (ConfigGetResult, error) {
	r.calls++
	if r.onConfigGet != nil {
		r.onConfigGet()
	}
	return ConfigGetResult{}, errMountProbeStop
}

func projectAgentRepoServer(t *testing.T, files map[string]string, ensureStatus int) func(string) string {
	t.Helper()
	temp := t.TempDir()
	repo := filepath.Join(temp, "alice/project_coaches.git")
	for name, data := range files {
		coachWrite(t, filepath.Join(repo, name), data)
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = repo
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + temp, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"}
		raw, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v %s", err, raw)
		}
		return strings.TrimSpace(string(raw))
	}
	git("init", "--initial-branch=main")
	git("add", ".")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "snapshot")
	backend := &cgi.Handler{Path: filepath.Join(git("--exec-path"), "git-http-backend"), Dir: temp, Env: []string{"GIT_PROJECT_ROOT=" + temp, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "HOME=" + temp}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/gitea/ensure-project-coach-repo":
			w.WriteHeader(ensureStatus)
		case "/internal/gitea/http-token":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "fixture", "username": "fixture", "authorizationHeader": "Bearer fixture", "remoteBaseUrl": "http://" + r.Host, "expiresAt": 480000, "scopes": []string{"read:repository"}})
		default:
			backend.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return func(k string) string {
		if k == "GITEA_URL" || k == "GITEA_ADMIN_BROKER_URL" {
			return server.URL
		}
		return ""
	}
}

func githubAgentMount(t *testing.T, lookup func(string) string, rpc GatewayRPCClient) (*LifecycleService, *BrokerUserSnapshot, string) {
	t.Helper()
	state := t.TempDir()
	l := &LifecycleService{
		OpenClawDir:  state,
		CustomersDir: filepath.Join(state, "customers"),
		AgentsDir:    filepath.Join(state, "agents"),
		Isolated:     true,
		LookupEnv:    lookup,
		Log:          func(string) {},
		RPC:          rpc,
		ConfigCache:  &ConfigCache{},
		Gitea:        giteabroker.NewClient(giteabroker.ClientOptions{LookupEnv: lookup, Now: func() int64 { return 1000 }}),
	}
	owner, member, token := "aaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbb", "fixture"
	snap := &BrokerUserSnapshot{Slug: "alice", CustomerMMUserID: &owner, CoachToken: "fixture",
		ProjectAgents: []BrokerProjectAgent{{ProjectID: "app1", Enabled: true, Token: &token, MMUserID: &member, GithubBacked: true}}}
	return l, snap, filepath.Join(state, "customers", "alice", ".system", "project-coaches", "app1")
}

func TestMountRestoresAGithubProjectAgentBeforeItsConfigPatch(t *testing.T) {
	lookup := projectAgentRepoServer(t, map[string]string{
		"app1/AGENTS.md": "guide", "app1/IDENTITY.md": "identity", "app1/memory/notes.md": "remembered",
	}, http.StatusOK)
	rpc := &mountProbeRPC{}
	l, snap, workspace := githubAgentMount(t, lookup, rpc)
	var atPatch []byte
	rpc.onConfigGet = func() { atPatch, _ = os.ReadFile(filepath.Join(workspace, "memory", "notes.md")) }

	if err := l.applyUserMountConfigPatch(t.Context(), snap); !errors.Is(err, errMountProbeStop) {
		t.Fatalf("mount must reach the config patch: %v", err)
	}
	if string(atPatch) != "remembered" {
		t.Fatalf("project agent memory must be on disk before the config patch, got %q", atPatch)
	}
}

func TestMountFailsWhenTheProjectAgentRestoreFails(t *testing.T) {
	lookup := projectAgentRepoServer(t, map[string]string{"app1/memory/notes.md": "remembered"}, http.StatusInternalServerError)
	rpc := &mountProbeRPC{}
	l, snap, workspace := githubAgentMount(t, lookup, rpc)

	if err := l.applyUserMountConfigPatch(t.Context(), snap); err == nil || errors.Is(err, errMountProbeStop) {
		t.Fatalf("a failed restore must fail the mount before the config patch: %v", err)
	}
	if rpc.calls != 0 {
		t.Fatal("the config patch must not run after a failed restore")
	}
	if _, err := os.Lstat(workspace); !os.IsNotExist(err) {
		t.Fatalf("no empty workspace may be left for the agent: %v", err)
	}
}

func TestGithubProjectAgentWorksInItsRestoredWorkspace(t *testing.T) {
	token, member := "fixture", "bbbbbbbbbbbbbbbbbbbbbbbbbb"
	entries := BuildProjectAgentEntries("alice", "/root/customers/alice", "/root/agents",
		[]BrokerProjectAgent{{ProjectID: "app1", Enabled: true, Token: &token, MMUserID: &member, GithubBacked: true}},
		"model", true, func(string) string { return "" })
	if len(entries) != 1 || entries[0]["workspace"] != "/root/customers/alice/.system/project-coaches/app1" {
		t.Fatalf("a GitHub-backed project agent must work where its workspace is restored and saved: %v", entries)
	}
}

func TestAProjectAgentInErrorIsLeftOutOfEveryMountSelection(t *testing.T) {
	owner, member, token, failed := "aaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbb", "fixture", "error"
	agents := []BrokerProjectAgent{
		{ProjectID: "app1", Enabled: true, Token: &token, MMUserID: &member, GithubBacked: true, Status: &failed},
		{ProjectID: "app2", Enabled: true, Token: &token},
	}
	entries := BuildProjectAgentEntries("alice", "/root/customers/alice", "/root/agents", agents, "model", true, func(string) string { return "" })
	if len(entries) != 1 || entries[0]["id"] != "octogee-alice-proj-app2-coach" {
		t.Fatalf("agent entries = %v", entries)
	}
	accounts, err := BuildMattermostAccountsMap("alice", &owner, "fixture", agents)
	if err != nil || accounts["alice-proj-app1"] != nil || accounts["alice-proj-app2"] == nil {
		t.Fatalf("accounts = %v %v", accounts, err)
	}
	for _, binding := range BuildUserBindings("alice", nil, agents) {
		if binding["agentId"] == "octogee-alice-proj-app1-coach" {
			t.Fatalf("bindings route to an agent in error: %v", binding)
		}
	}
	roster, err := freshRoster(&BrokerUserSnapshot{Slug: "alice", ProjectAgents: agents})
	if err != nil || slices.Contains(roster, "octogee-alice-proj-app1-coach") || !slices.Contains(roster, "octogee-alice-proj-app2-coach") {
		t.Fatalf("fresh roster = %v %v", roster, err)
	}
}

func TestAProjectAgentEnteringOrLeavingErrorMakesAMountedUserStale(t *testing.T) {
	token, member := "fixture", "bbbbbbbbbbbbbbbbbbbbbbbbbb"
	for _, githubBacked := range []bool{true, false} {
		snapshot := func(status string) *BrokerUserSnapshot {
			return &BrokerUserSnapshot{UID: "u1", Slug: "alice", CoachToken: "tok", ProjectAgents: []BrokerProjectAgent{
				{ProjectID: "app1", Enabled: true, Token: &token, MMUserID: &member, GithubBacked: githubBacked, Status: &status},
			}}
		}
		ready := SnapshotConfigFingerprint(snapshot("ready"))
		if SnapshotConfigFingerprint(snapshot("provisioning")) != ready {
			t.Fatalf("githubBacked=%v: a status change that keeps the agent active must not re-patch the user", githubBacked)
		}
		failed := SnapshotConfigFingerprint(snapshot("error"))
		for _, step := range []struct{ applied, desired string }{{ready, failed}, {failed, ready}} {
			applied := map[string]string{"alice": step.applied}
			pending := map[string]string{}
			desired := map[string]string{"alice": step.desired}
			SelectStableContentStale([]string{"alice"}, desired, applied, pending)
			if stale := SelectStableContentStale([]string{"alice"}, desired, applied, pending); !slices.Equal(stale, []string{"alice"}) {
				t.Fatalf("githubBacked=%v: a mounted user must be re-patched when its agent enters or leaves error: %v", githubBacked, stale)
			}
		}
	}
}

func TestMountRefusesToRestoreOutsideTheConfiguredCustomersDirectory(t *testing.T) {
	lookup := projectAgentRepoServer(t, map[string]string{"app1/memory/notes.md": "remembered"}, http.StatusOK)
	rpc := &mountProbeRPC{}
	l, snap, workspace := githubAgentMount(t, lookup, rpc)
	l.CustomersDir = filepath.Join(t.TempDir(), "customers")

	if err := l.applyUserMountConfigPatch(t.Context(), snap); !errors.Is(err, errRefuseStage) {
		t.Fatalf("a restore that would write outside the configured customers directory must be refused: %v", err)
	}
	if rpc.calls != 0 {
		t.Fatal("the config patch must not run after a refused restore")
	}
	if _, err := os.Lstat(workspace); !os.IsNotExist(err) {
		t.Fatalf("a refused restore must not write a workspace: %v", err)
	}
}

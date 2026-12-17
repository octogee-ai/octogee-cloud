package fleetbroker

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type provisioningStore struct {
	*mockFleetStore
	patch    map[string]any
	agents   []string
	channels []platformstate.WorkspaceChannel
}

func (s *provisioningStore) Transaction(_ context.Context, _ string, fn func(FleetBrokerStore) error) error {
	return fn(s)
}
func (s *provisioningStore) ReadTransaction(_ context.Context, _ string, fn func(FleetBrokerStore) error) error {
	return fn(s)
}
func (s *provisioningStore) PatchUser(_ context.Context, _ string, p map[string]any, f *platformstate.UserFence) error {
	s.patch = p
	return nil
}
func (s *provisioningStore) PatchWorkspaceProject(_ context.Context, _, _ string, p map[string]any, _ string) error {
	s.patch = p
	return nil
}
func (s *provisioningStore) AddAgents(_ context.Context, _ string, ids []string) error {
	s.agents = append(s.agents, ids...)
	return nil
}
func (s *provisioningStore) SnapshotChannels(context.Context, string) ([]platformstate.WorkspaceChannel, error) {
	return s.channels, nil
}

func TestProvisioningWrites(t *testing.T) {
	s, b := snapshotFixture()
	store := &provisioningStore{mockFleetStore: s}
	deps := FleetDeps{Store: store}
	s.users["u1"].OpenClaw.Toolchain = map[string]any{"version": "keep"}
	for _, tc := range []struct {
		path, payload, group, key string
		value                     any
	}{
		{"/set-provisioning-status", `"status":"provisioning"`, "provisioning", "status", "in_progress"},
		{"/set-provisioning-status", `"status":"complete"`, "openclaw", "status", "complete"},
		{"/mounted", `"mounted":false`, "openclaw", "mounted", false},
		{"/set-repo-url", `"repoUrl":"https://git.example/u1"`, "provisioning", "gitRepoUrl", "https://git.example/u1"},
		{"/set-toolchain-status", `"status":"ready"`, "toolchain", "version", "keep"},
	} {
		store.patch = nil
		postFleet(t, deps, b, tc.path, `{"uid":"u1",`+tc.payload+`}`, 204)
		p := store.patch
		if tc.group == "toolchain" {
			p = asObject(p["openclaw"])
		}
		if got := asObject(p[tc.group])[tc.key]; got != tc.value {
			t.Errorf("%s: %v", tc.path, store.patch)
		}
	}
	postFleet(t, deps, b, "/set-agent-ids", `{"uid":"u1","agentIds":["a","b"]}`, 204)
	if len(store.agents) != 2 {
		t.Fatal(store.agents)
	}
	for _, path := range []string{"/mounted", "/set-provisioning-status", "/set-toolchain-status", "/set-repo-url", "/set-agent-ids", "/runtime-reset-ack", "/project-agent-readiness", "/provisioned", "/set-mattermost-fields"} {
		postFleet(t, deps, b, path, `{"uid":"u1"}`, 400)
		postFleet(t, deps, b, path, `{"uid":"unknown"}`, 403)
	}
	for _, path := range []string{"/git-key", "/git-key/release", "/provisioning-readiness", "/provision-mattermost"} {
		if got := postFleet(t, deps, b, path, `{"uid":"u1","slug":"alice"}`, 409); got["error"] != "provisioning_service_not_configured" {
			t.Fatal(got)
		}
	}
}

func TestRuntimeResetAckRequiresMatchingAssignment(t *testing.T) {
	s, b := snapshotFixture()
	op := "op"
	a := &s.assignments["gw1"][0]
	a.UpdatedByOperationID = &op
	s.users["u1"].Fences.RuntimeReset = map[string]any{"uid": "u1", "slug": "alice", "targetGatewayId": "gw1", "operationId": op, "generation": 2, "status": "pending"}
	deps := FleetDeps{Store: s}
	body := `{"uid":"u1","operationId":"op","generation":2}`
	postFleet(t, deps, b, "/runtime-reset-ack", body, http.StatusConflict)
	a.Source = "repair"
	postFleet(t, deps, b, "/runtime-reset-ack", body, 204)
	if marker := s.users["u1"].Fences.RuntimeReset; marker["status"] != "acknowledged" || marker["operationId"] != "op" {
		t.Fatal(marker)
	}
	postFleet(t, deps, b, "/runtime-reset-ack", body, 204)
}

func TestProjectAgentReadiness(t *testing.T) {
	s, b := snapshotFixture()
	store := &provisioningStore{mockFleetStore: s}
	ready := ""
	deps := FleetDeps{Store: store, OnProjectReady: func(_ context.Context, uid, slug, pid string) error { ready = uid + "/" + slug + "/" + pid; return nil }}
	id, ch := "app1", "ch"
	pr := &s.projects["alice"][0]
	pr.OwnerUID = "u1"
	pr.Agent = map[string]any{"activationId": "id", "status": "provisioning", "identity": "keep"}
	s.secrets = map[string]platformstate.UserSecret{"u1:" + platformstate.ProjectAgentSecretPrefix + id: {Kind: "project-agent-mattermost", PersonalToken: "fixture"}}
	body := fmt.Sprintf(`{"uid":"u1","projects":[{"projectId":"app1","activationId":"id","tokenHash":"%x","channelIds":["ch"]}]}`, sha256.Sum256([]byte("fixture")))
	postFleet(t, deps, b, "/project-agent-readiness", body, 409)
	if store.patch != nil || ready != "" {
		t.Fatal("stale activation applied")
	}
	store.channels = []platformstate.WorkspaceChannel{{Scope: platformstate.WorkspaceChannelScope{ProjectSlug: &id}, MattermostChannelID: &ch}}
	postFleet(t, deps, b, "/project-agent-readiness", body, 204)
	if ready != "u1/alice/app1" {
		t.Fatal("readiness delivery callback missing")
	}
	if a := asObject(store.patch["agent"]); a["status"] != "ready" || a["identity"] != "keep" {
		t.Fatal(a)
	}
}

func (s *provisioningStore) MirrorIdentity(context.Context, string, string) (bool, string, error) {
	return true, "bot", nil
}
func (s *provisioningStore) GetWorkspace(context.Context, string) (*platformstate.WorkspaceRecord, error) {
	team := "team"
	return &platformstate.WorkspaceRecord{OwnerUID: "u1", MattermostTeamID: &team}, nil
}
func (s *provisioningStore) GetWorkspaceChannel(_ context.Context, _ platformstate.WorkspaceChannelScope, key string) (*platformstate.WorkspaceChannel, error) {
	return &platformstate.WorkspaceChannel{MattermostChannelID: &key}, nil
}

type refreshingMirrorStore struct {
	*provisioningStore
	initial, fresh platformstate.PlatformUserRecord
	reads          int
}

func (s *refreshingMirrorStore) GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	s.reads++
	if uid != s.initial.UID {
		return nil, nil
	}
	if s.reads == 1 {
		return &s.initial, nil
	}
	if _, ok := ctx.Deadline(); !ok {
		return nil, fmt.Errorf("unbounded mirror read")
	}
	return &s.fresh, ctx.Err()
}

func TestServiceProvisioningAndMirror(t *testing.T) {
	s, b := snapshotFixture()
	u := s.users["u1"]
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte("test-service\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		state, git, reason string
		status             int
	}{
		{"parked", "False", "Unavailable", 422},
		{"running", "False", "Unavailable", 503},
		{"idle", "True", "WaitingForMirror", 503},
		{"idle", "True", "", 204},
	} {
		t.Run(test.state+test.reason, func(t *testing.T) {
			service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer test-service" {
					t.Error("missing projected service token")
				}
				switch r.URL.Path {
				case "/v1/users/u1/provisioning":
					fmt.Fprintf(w, `{"uid":"u1","generation":1,"spec":{"slug":"alice","agentIds":["coach-alice"]},"status":{"observedGeneration":1,"conditions":[{"type":"ChatReady","status":"True"},{"type":"GitReady","status":%q,"reason":"Unavailable"}],"work":{"state":%q},"outputs":{"chat":{"teamId":"team","userId":"chat","agentBotUserId":"bot","channels":{"agent":"coach-dm","general":"general"}}}}}`, test.git, test.state)
				case "/v1/users/u1/credentials/agent-chat-token":
					fmt.Fprint(w, `{"name":"agent-chat-token","value":"fixture","version":1}`)
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer service.Close()
			at := int64(1)
			chat := "chat"
			u.OpenClaw.ProvisionedAt = &at
			u.MattermostUserID = &chat
			u.WorkspaceID = u.Slug
			u.Agents.AgentIDs = []string{"coach-alice"}
			if test.reason == "WaitingForMirror" {
				u.Agents.AgentIDs = nil
			}
			deps := FleetDeps{Store: &provisioningStore{mockFleetStore: s}, ProvisioningService: NewProvisioningService(service.URL, tokenPath, "https://proxy.example")}
			out := postFleet(t, deps, b, "/provisioning-readiness", `{"uid":"u1"}`, test.status)
			if test.reason != "" && out["reason"] != test.reason {
				t.Fatal(out)
			}
			if test.status != 204 {
				return
			}
			for _, tc := range []struct {
				name   string
				want   int
				reason string
			}{
				{"projected", 204, ""}, {"reassigned", 403, ""}, {"deleted", 422, "UserBeingErased"}, {"mismatch", 422, "ChatAccountMismatch"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					store := &refreshingMirrorStore{provisioningStore: &provisioningStore{mockFleetStore: s}, initial: *u, fresh: *u}
					switch tc.name {
					case "projected":
						store.initial.Agents.AgentIDs = nil
					case "reassigned":
						store.fresh.Gateway = &platformstate.IsolatedGatewayMirror{GatewayID: "other"}
					case "deleted":
						store.fresh.AccountLifecycle = &platformstate.AccountLifecycle{Status: "erasing"}
					case "mismatch":
						other := "other"
						store.fresh.MattermostUserID = &other
					}
					d := deps
					d.Store = store
					result := postFleet(t, d, b, "/provisioning-readiness", `{"uid":"u1"}`, tc.want)
					if store.reads != 2 || tc.reason != "" && result["reason"] != tc.reason {
						t.Fatalf("reads=%d result=%v", store.reads, result)
					}
				})
			}
			postFleet(t, deps, b, "/set-mattermost-fields", `{"uid":"u1","mmUpdate":{"mattermost.teamId":"ignored"}}`, 204)
			out = postFleet(t, deps, b, "/provision-mattermost", `{"uid":"u1"}`, 200)
			if mm := asObject(out["mmUpdate"]); mm["mattermost.channelName"] != "alice-coach" || mm["_coachPersonalToken"] != "fixture" || mm["mattermost.coachUserId"] != "bot" {
				t.Fatal("incomplete service response")
			}
		})
	}
}

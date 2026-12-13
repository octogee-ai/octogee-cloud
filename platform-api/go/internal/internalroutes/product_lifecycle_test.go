package internalroutes

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/projects"
)

type agentStore struct {
	*mockPlatformStore
	channel string
	roster  []string
}

func (s *agentStore) AddAgents(_ context.Context, uid string, ids []string) error {
	s.roster = append(s.roster, ids...)
	return nil
}
func (s *agentStore) PatchWorkspaceProject(_ context.Context, slug, pid string, patch map[string]any, revision string) error {
	p := s.projs[slug+"/"+pid]
	if p.Revision != revision {
		return errProjectAgent
	}
	p.Agent = agentObject(patch["agent"])
	p.Revision += "x"
	return nil
}
func (s *agentStore) GetWorkspaceChannel(_ context.Context, scope platformstate.WorkspaceChannelScope, id string) (*platformstate.WorkspaceChannel, error) {
	return &platformstate.WorkspaceChannel{Scope: scope, ChannelID: id, MattermostChannelID: &s.channel}, nil
}
func (s *agentStore) ListWorkspaceChannels(ctx context.Context, scope platformstate.WorkspaceChannelScope) ([]platformstate.WorkspaceChannel, error) {
	c, _ := s.GetWorkspaceChannel(ctx, scope, "general")
	return []platformstate.WorkspaceChannel{*c}, nil
}
func TestProductAgentLifecycle(t *testing.T) {
	const bot = "abcdefghijklmnopqrstuvwxyz"
	const base = "/workspaces/team/projects/app/agent/"
	team, active := "team1", "active"
	p := &platformstate.WorkspaceProject{WorkspaceSlug: "team", ProjectSlug: "app", OwnerUID: "u1", ProvisioningState: &active, Agent: map[string]any{"requestedName": "Rex"}}
	store := &agentStore{mockPlatformStore: &mockPlatformStore{
		ws:      map[string]*platformstate.WorkspaceRecord{"team": {Slug: "team", OwnerUID: "u1", MattermostTeamID: &team}},
		projs:   map[string]*platformstate.WorkspaceProject{"team/app": p},
		secrets: map[string]*platformstate.UserSecret{"u1:coachMattermost": {Kind: "coach-mattermost", PersonalToken: "fixture"}},
	}, channel: "ch"}
	posts := 0
	client := &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		raw := "{}"
		switch {
		case r.URL.Path == "/api/v4/bots":
			raw = `{"user_id":"` + bot + `"}`
		case strings.HasSuffix(r.URL.Path, "/tokens"):
			if len(store.roster) == 0 {
				t.Fatal("agent not rostered before provisioning")
			}
			raw = `{"token":"fixture-project"}`
		case r.URL.Path == "/api/v4/posts":
			posts++
			b, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(b), "Rex") || !strings.Contains(string(b), "team/app/handoff") || r.Header.Get("Authorization") != "Bearer fixture" {
				t.Errorf("unexpected delivery %s", b)
			}
			raw = `{"id":"post1"}`
		case strings.HasSuffix(r.URL.Path, "/posts"):
			raw = `{"order":["post1"],"posts":{"post1":{"id":"post1","props":{"octogee_project_delivery":"team/app/handoff"}}}}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(raw))}, nil
	})}
	d := PlatformStateAPIDeps{Store: store, ChatHost: hosts.NewMattermostChatHost(hosts.ChatHostConfig{BaseURL: "https://chat.test", HTTPClient: client}), Intents: projects.NewMemoryDeliveryIntentsStore()}
	h := NewPlatformStateAPIHandler(d)
	const handoff = `{"name":"demo","emoji":"!","persona":"write","message":"create","deliver":true}`
	for _, tc := range []struct {
		path, body string
		code       int
	}{
		{"sync", `{"actorUid":"other"}`, 403},
		{"sync", `{"name":" "}`, 400},
		{"sync", `{"actorUid":"u1","name":"Alice","provision":true}`, 200},
		{"handoff", `{"name":"missing fields"}`, 400},
		{"handoff", handoff, 200}, {"handoff", handoff, 200},
	} {
		r := productCall(h, "POST", base+tc.path, tc.body)
		if r.Code != tc.code {
			t.Fatalf("%s %s returned %d %s", tc.path, tc.body, r.Code, r.Body)
		}
	}
	if posts != 0 || p.Agent["activationId"] == nil || len(store.roster) != 1 || store.roster[0] != "octogee-team-proj-app-coach" || agentNumber(agentObject(p.Agent["handoff"])["generation"]) != 1 {
		t.Fatalf("before readiness: posts=%d, agent=%v", posts, p.Agent)
	}
	p.Agent["status"] = "ready"
	for i := 0; i < 2; i++ {
		if err := d.DeliverProjectAgent(context.Background(), "u1", "team", "app"); err != nil {
			t.Fatal(err)
		}
	}
	if posts != 1 || agentObject(p.Agent["handoff"])["postId"] != "post1" {
		t.Fatal("missing or duplicate post")
	}
	p.Agent["handoff"] = map[string]any{"status": "pending", "generation": 1}
	if err := d.DeliverProjectAgent(context.Background(), "u1", "team", "app"); err != nil || posts != 1 || agentObject(p.Agent["handoff"])["status"] != "sent" {
		t.Fatalf("receipt recovery failed: %v", err)
	}
}

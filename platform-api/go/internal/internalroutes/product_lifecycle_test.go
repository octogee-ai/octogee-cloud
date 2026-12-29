package internalroutes

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/projects"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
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
		case r.URL.Path == "/api/v4/bots/"+bot:
			raw = `{"owner_id":"admin","description":"Project agent"}`
		case r.URL.Path == "/api/v4/users/me":
			raw = `{"id":"admin"}`
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/tokens"):
			raw = `[]`
		case strings.HasSuffix(r.URL.Path, "/tokens"):
			if len(store.roster) == 0 {
				t.Fatal("agent not rostered before provisioning")
			}
			raw = `{"id":"token1","token":"fixture-project"}`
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

func TestSyncProjectAgentAvatarUploadAndPartialIdentity(t *testing.T) {
	const bot = "ffaohod84tdx5brkg11fsnbhyc"
	const base = "/workspaces/northpole17x/projects/wishlight/agent/sync"
	active := "active"
	mmID := bot
	p := &platformstate.WorkspaceProject{
		WorkspaceSlug:     "northpole17x",
		ProjectSlug:       "wishlight",
		OwnerUID:          "u1",
		ProvisioningState: &active,
		Agent:             map[string]any{"status": "ready", "requestedName": "Octo"},
	}
	store := &agentStore{mockPlatformStore: &mockPlatformStore{
		projs: map[string]*platformstate.WorkspaceProject{"northpole17x/wishlight": p},
		secrets: map[string]*platformstate.UserSecret{
			"u1:" + platformstate.ProjectAgentSecretPrefix + "wishlight": {
				SecretID:         platformstate.ProjectAgentSecretPrefix + "wishlight",
				Kind:             "project-agent-mattermost",
				MattermostUserID: &mmID,
				PersonalToken:    "pat-wishlight",
			},
		},
	}}

	var renamedTo string
	var uploadedImage []byte
	client := &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		bodyBytes, _ := io.ReadAll(r.Body)
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/api/v4/bots/"+bot:
			renamedTo = string(bodyBytes)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v4/users/"+bot+"/image":
			uploadedImage = bodyBytes
		default:
			t.Errorf("unexpected Mattermost call %s %s", r.Method, r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}
	d := PlatformStateAPIDeps{
		Store:    store,
		ChatHost: hosts.NewMattermostChatHost(hosts.ChatHostConfig{BaseURL: "https://chat.test", HTTPClient: client}),
	}
	h := NewPlatformStateAPIHandler(d)

	// Avatar-only sync with an SVG rasterizes to PNG and uploads to Mattermost without creating a broken empty identity.
	svg := `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64"><rect width="64" height="64" fill="#0E3D4A"/><circle cx="32" cy="32" r="16" fill="#FF9A8A"/></svg>`
	reqBody := `{"actorUid":"u1","avatarBase64":"` + base64.StdEncoding.EncodeToString([]byte(svg)) + `"}`
	rec := productCall(h, "POST", base, reqBody)
	if rec.Code != 200 {
		t.Fatalf("avatar-only sync returned %d: %s", rec.Code, rec.Body)
	}
	if _, hasIdentity := p.Agent["identity"]; hasIdentity {
		t.Fatalf("avatar-only sync should not create empty identity map, got %#v", p.Agent["identity"])
	}
	if !strings.Contains(string(uploadedImage), "\x89PNG\r\n\x1a\n") {
		t.Fatalf("expected PNG upload to Mattermost, got %d bytes", len(uploadedImage))
	}

	// Partial identity update (name + persona without emoji) normalizes emoji="" and renames the bot.
	uploadedImage = nil
	rec = productCall(h, "POST", base, `{"actorUid":"u1","name":"Octo","persona":"Dispatch helper"}`)
	if rec.Code != 200 {
		t.Fatalf("partial identity sync returned %d: %s", rec.Code, rec.Body)
	}
	if !strings.Contains(renamedTo, `"Octo"`) {
		t.Fatalf("expected bot rename to Octo, got %q", renamedTo)
	}
	ident := agentObject(p.Agent["identity"])
	if ident["name"] != "Octo" || ident["persona"] != "Dispatch helper" || ident["emoji"] != "" {
		t.Fatalf("expected normalized identity with emoji=\"\", got %#v", ident)
	}

	// Secret with empty MattermostUserID or wrong kind skips chat host upload cleanly.
	empty := "  "
	store.secrets["u1:"+platformstate.ProjectAgentSecretPrefix+"wishlight"] = &platformstate.UserSecret{
		SecretID:         platformstate.ProjectAgentSecretPrefix + "wishlight",
		Kind:             "project-agent-mattermost",
		MattermostUserID: &empty,
		PersonalToken:    "pat-wishlight",
	}
	uploadedImage = nil
	renamedTo = ""
	rec = productCall(h, "POST", base, `{"actorUid":"u1","name":"Octo2","avatarBase64":"`+base64.StdEncoding.EncodeToString([]byte(svg))+`"}`)
	if rec.Code != 200 {
		t.Fatalf("sync with empty mm uid returned %d: %s", rec.Code, rec.Body)
	}
	if uploadedImage != nil || renamedTo != "" {
		t.Fatalf("expected no Mattermost calls when MattermostUserID is blank")
	}
}

func TestMountedPlatformAvatarRoutesAcceptPayloadsAboveDefaultJSONLimit(t *testing.T) {
	const bot = "ffaohod84tdx5brkg11fsnbhyc"
	active := "active"
	mmID := bot
	p := &platformstate.WorkspaceProject{
		WorkspaceSlug:     "northpole17x",
		ProjectSlug:       "wishlight",
		OwnerUID:          "u1",
		ProvisioningState: &active,
		Agent:             map[string]any{"status": "ready", "requestedName": "Octo"},
	}
	store := &agentStore{mockPlatformStore: &mockPlatformStore{
		projs: map[string]*platformstate.WorkspaceProject{"northpole17x/wishlight": p},
		secrets: map[string]*platformstate.UserSecret{
			"u1:" + platformstate.ProjectAgentSecretPrefix + "wishlight": {
				SecretID:         platformstate.ProjectAgentSecretPrefix + "wishlight",
				Kind:             "project-agent-mattermost",
				MattermostUserID: &mmID,
				PersonalToken:    "pat-wishlight",
			},
		},
	}}

	var uploads [][]byte
	client := &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		bodyBytes, _ := io.ReadAll(r.Body)
		if r.Method == http.MethodPost && r.URL.Path == "/api/v4/users/"+bot+"/image" {
			uploads = append(uploads, bodyBytes)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		}
		t.Errorf("unexpected Mattermost call %s %s", r.Method, r.URL.Path)
		return &http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}

	mux := http.NewServeMux()
	mux.Handle("/internal/platform/", http.StripPrefix("/internal/platform", NewPlatformStateAPIHandler(PlatformStateAPIDeps{
		Store:    store,
		ChatHost: hosts.NewMattermostChatHost(hosts.ChatHostConfig{BaseURL: "https://chat.test", HTTPClient: client}),
	})))
	h := server.BodyLimitMiddleware(nil, mux)

	// 100 KiB raw PNG header + payload (~133 KiB base64 JSON), well above DefaultMaxJSONBodyBytes (64 KiB).
	rawPNG := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte("A"), 100*1024)...)
	encoded := base64.StdEncoding.EncodeToString(rawPNG)

	for _, tc := range []struct {
		method, path, body string
	}{
		{http.MethodPost, "/internal/platform/mattermost/users/" + bot + "/avatar", `{"imageBase64":"` + encoded + `"}`},
		{http.MethodPut, "/internal/platform/users/u1/agent-identity", `{"mattermostUserId":"` + bot + `","avatarBase64":"` + encoded + `","syncMattermost":true}`},
		{http.MethodPost, "/internal/platform/workspaces/northpole17x/projects/wishlight/agent/sync", `{"actorUid":"u1","avatarBase64":"` + encoded + `"}`},
	} {
		rec := productCall(h, tc.method, tc.path, tc.body)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s returned %d: %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
	if len(uploads) != 3 {
		t.Fatalf("expected 3 Mattermost avatar uploads, got %d", len(uploads))
	}
	for i, uploaded := range uploads {
		if !bytes.Contains(uploaded, rawPNG) {
			t.Fatalf("upload %d missing expected PNG payload (%d bytes)", i, len(uploaded))
		}
	}
}

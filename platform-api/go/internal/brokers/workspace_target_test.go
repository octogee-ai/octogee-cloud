package brokers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/turncap"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

type workspaceFixture struct {
	*mockBrokerAllStore
	channelsByMMID map[string]*platformstate.WorkspaceChannel
}

func (*workspaceFixture) ListProjectMembers(_ context.Context, slug, project, uid string) ([]platformstate.WorkspaceProjectMember, error) {
	if slug == "alice" && uid == "member" {
		return []platformstate.WorkspaceProjectMember{{WorkspaceSlug: slug, ProjectSlug: project, UID: uid}}, nil
	}
	return nil, nil
}

func (f *workspaceFixture) FindChannelByMattermostID(_ context.Context, id string) (*platformstate.WorkspaceChannel, error) {
	if f.channelsByMMID == nil {
		return nil, nil
	}
	return f.channelsByMMID[id], nil
}

func workspaceBrokerFixture(t *testing.T) (*workspaceFixture, http.Handler, *turncap.Signer) {
	t.Helper()
	id, bad := int64(71), int64(1<<53)
	gh := func(ready bool) map[string]any {
		return map[string]any{"provider": "github", "owner": "org", "repo": "demo", "workingCopy": map[string]any{"id": strings.Repeat("a", 32), "repositoryId": float64(100), "ready": ready, "baseCommit": strings.Repeat("f", 40), "baseBranch": "main"}}
	}
	demoSlug := "demo"
	otherSlug := "other"
	archivedAt := int64(1700000000000)
	demoCh := strings.Repeat("c", 26)
	generalCh := strings.Repeat("g", 26)
	otherProjCh := strings.Repeat("o", 26)
	archivedDemoCh := strings.Repeat("x", 26)
	store := &workspaceFixture{
		mockBrokerAllStore: &mockBrokerAllStore{
			users:   map[string]*platformstate.PlatformUserRecord{"owner": {UID: "owner", Slug: strPtr("alice"), Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw1"}}, "member": {UID: "member"}, "other": {UID: "other"}},
			ws:      map[string]*platformstate.WorkspaceRecord{"alice": {Slug: "alice", OwnerUID: "owner"}},
			secrets: map[string]*platformstate.UserSecret{"owner:coachMattermost": {PersonalToken: "fixture-coach"}, "owner:projectAgentMattermost-demo": {PersonalToken: "fixture-agent"}, "owner:projectAgentMattermost-blank": {PersonalToken: "fixture-agent"}},
			projs: map[string]*platformstate.WorkspaceProject{
				"alice/demo":       {OwnerUID: "owner", GiteaRepoID: &id, Agent: map[string]any{}},
				"alice/checkpoint": {OwnerUID: "owner", RepoSource: gh(true)},
				"alice/github":     {OwnerUID: "owner", RepoSource: gh(false)},
				"alice/blank":      {OwnerUID: "owner"},
				"alice/invalid":    {OwnerUID: "owner", GiteaRepoID: &bad},
				"alice/archive":    {OwnerUID: "owner", CommercialLifecycleStatus: strPtr("archived")},
			},
		},
		channelsByMMID: map[string]*platformstate.WorkspaceChannel{
			demoCh:         {Scope: platformstate.WorkspaceChannelScope{WorkspaceSlug: "alice", ProjectSlug: &demoSlug}, ChannelID: "general", MattermostChannelID: &demoCh},
			generalCh:      {Scope: platformstate.WorkspaceChannelScope{WorkspaceSlug: "alice"}, ChannelID: "general", MattermostChannelID: &generalCh},
			otherProjCh:    {Scope: platformstate.WorkspaceChannelScope{WorkspaceSlug: "alice", ProjectSlug: &otherSlug}, ChannelID: "general", MattermostChannelID: &otherProjCh},
			archivedDemoCh: {Scope: platformstate.WorkspaceChannelScope{WorkspaceSlug: "alice", ProjectSlug: &demoSlug}, ChannelID: "old", MattermostChannelID: &archivedDemoCh, ArchivedAt: &archivedAt},
		},
	}
	for _, project := range store.projs {
		active := true
		project.OwnerActive = &active
		project.ProvisioningState = strPtr("active")
	}
	now := time.UnixMilli(1700000000000)
	pubPEM, privPEM := generateTestTurnKeyPair(t)
	signer, err := turncap.NewSignerFromPEM(privPEM, turncap.WithSignerClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := NewTurnVerifierFromPEM(pubPEM, turncap.WithVerifierClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	deps := AuthBrokersDeps{Store: store, TurnVerifier: verifier, ResolveFileTarget: NewWorkspaceFileResolver(store), Now: func() time.Time { return now }}
	mux := http.NewServeMux()
	mux.Handle("/internal/workspace-commit/", http.StripPrefix("/internal/workspace-commit", NewWorkspaceCommitProofBrokerHandler(deps)))
	mux.Handle("/internal/workspace-git/", http.StripPrefix("/internal/workspace-git", NewWorkspaceGitAuthorizationBrokerHandler(deps)))
	return store, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := middleware.WithBoundTenant(r.Context(), middleware.BoundTenant{Kind: "gateway", GatewayID: "gw1", OwnerUID: "owner"})
		uid := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if uid != "" {
			slug := "other"
			if uid == "owner" {
				slug = "alice"
			}
			ctx = middleware.WithAuthUser(ctx, middleware.AuthUser{UID: uid, WorkspaceSlug: slug})
		}
		mux.ServeHTTP(w, r.WithContext(ctx))
	}), signer
}

func TestWorkspaceGitLanes(t *testing.T) {
	store, h, _ := workspaceBrokerFixture(t)
	for _, tc := range []struct {
		uid, project, access string
		resolve              bool
		status               int
		kind, reason         string
	}{
		{"owner", "", "read", false, 200, "workspace", ""},
		{"member", "", "read", false, 403, "", ""},
		{"member", "demo", "write", true, 200, "repository", ""},
		{"other", "demo", "read", false, 403, "", ""},
		{"owner", "blank", "write", true, 200, "unrecorded-project", ""},
		{"owner", "checkpoint", "write", true, 200, "project-checkpoint", ""},
		{"member", "checkpoint", "read", false, 403, "", ""},
		{"member", "github", "read", false, 200, "github-checkout", ""},
		{"owner", "github", "write", true, 409, "", "github_pull_request_required"},
		{"owner", "archive", "write", false, 409, "", "project_archived"},
		{"owner", "archive", "read", false, 200, "unrecorded-project", ""},
		{"owner", "missing", "read", false, 404, "", ""},
		{"owner", "invalid", "read", false, 503, "", ""},
	} {
		var project any
		if tc.project != "" {
			project = tc.project
		}
		data, _ := json.Marshal(map[string]any{"gatewayId": "gw1", "slug": "alice", "projectSlug": project, "access": tc.access, "resolveGithubToken": tc.resolve})
		req := httptest.NewRequest("POST", "/internal/workspace-git/authorize", strings.NewReader(string(data)))
		req.Header.Set("Authorization", "Bearer "+tc.uid)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		var reply struct {
			Reason     string
			Repository struct {
				Kind string
				ID   int64
			}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || w.Code != tc.status || reply.Reason != tc.reason || reply.Repository.Kind != tc.kind || (tc.kind == "repository" && reply.Repository.ID != 71) {
			t.Errorf("%+v got %d %s", tc, w.Code, w.Body.String())
		}
	}
	project := store.projs["alice/checkpoint"]
	for _, field := range []string{"repositoryId", "id", "baseBranch", "baseCommit", "ready"} {
		wc := project.RepoSource["workingCopy"].(map[string]any)
		old := wc[field]
		delete(wc, field)
		if checkoutRepository(project)["kind"] != "github-checkout" {
			t.Errorf("incomplete checkpoint without %s", field)
		}
		wc[field] = old
	}
}

// The requests are the bodies the gateway edge sends. It refuses a grant that differs from these
// replies: an id on any kind but "repository", a missing commit author or another project.
func TestWorkspaceBrokersAnswerTheGatewayEdgeWire(t *testing.T) {
	t.Setenv("OCTOGEE_PLACEHOLDER_EMAIL_DOMAIN", "users.example.test")
	_, h, signer := workspaceBrokerFixture(t)
	coach, _, err := signer.Mint(turncap.Claims{GatewayID: "gw1", WorkspaceID: "alice", AgentID: "octogee-alice-coach", ActorUID: "owner", IsOwner: true, ChannelID: strings.Repeat("c", 26), TurnID: "turn-wire", TaintClass: turncap.TaintTrustedOwner})
	if err != nil {
		t.Fatal(err)
	}
	post := func(path, header, credential, body string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set(header, credential)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s %s = %d %v %s", path, body, w.Code, w.Header(), w.Body)
		}
		return strings.TrimSpace(w.Body.String())
	}
	for _, tc := range []struct{ project, repository string }{
		{`null`, `{"kind":"workspace"}`},
		{`"demo"`, `{"id":71,"kind":"repository"}`},
		{`"blank"`, `{"kind":"unrecorded-project"}`},
		{`"checkpoint"`, `{"kind":"project-checkpoint"}`},
		{`"github"`, `{"kind":"github-checkout"}`},
	} {
		got := post("/internal/workspace-git/authorize", "Authorization", "Bearer owner",
			`{"access":"read","gatewayId":"gw1","projectSlug":`+tc.project+`,"resolveGithubToken":false,"slug":"alice"}`)
		want := `{"commitAuthor":{"email":"alice@users.example.test","name":"alice"},"gatewayId":"gw1","githubToken":null,"projectSlug":` + tc.project + `,"repository":` + tc.repository + `,"slug":"alice","uid":"owner"}`
		if got != want {
			t.Errorf("git authorization for project %s:\n got %s\nwant %s", tc.project, got, want)
		}
		got = post("/internal/workspace-commit/verify-proof", turncap.HeaderName, coach,
			`{"gatewayId":"gw1","target":{"agentId":"octogee-alice-coach","slug":"alice","project":`+tc.project+`}}`)
		if want := `{"repository":` + tc.repository + `}`; got != want {
			t.Errorf("commit proof for project %s: got %s, want %s", tc.project, got, want)
		}
	}
}

func TestWorkspaceCommitProjects(t *testing.T) {
	_, h, signer := workspaceBrokerFixture(t)
	chID := strings.Repeat("c", 26)
	mint := func(agent, actor string, isOwner bool, taint turncap.TaintClass) string {
		t.Helper()
		tok, _, err := signer.Mint(turncap.Claims{
			GatewayID:   "gw1",
			WorkspaceID: "alice",
			AgentID:     agent,
			ActorUID:    actor,
			IsOwner:     isOwner,
			ChannelID:   chID,
			TurnID:      "turn-wc-1",
			TaintClass:  taint,
		})
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	for _, tc := range []struct {
		agent, project, actor string
		isOwner               bool
		taint                 turncap.TaintClass
		status                int
		kind                  string
	}{
		{"octogee-alice-coach", "demo", "owner", true, turncap.TaintTrustedOwner, 200, "repository"},
		{"octogee-alice-coach", "checkpoint", "owner", true, turncap.TaintTrustedOwner, 200, "project-checkpoint"},
		{"octogee-alice-coach", "github", "owner", true, turncap.TaintTrustedOwner, 200, "github-checkout"},
		{"octogee-alice-coach", "blank", "owner", true, turncap.TaintTrustedOwner, 200, "unrecorded-project"},
		{"octogee-alice-proj-demo-coach", "demo", "owner", true, turncap.TaintTrustedOwner, 200, "repository"},
		{"octogee-alice-proj-demo-coach", "demo", "member", false, turncap.TaintCollaborator, 200, "repository"},
		{"octogee-alice-proj-demo-coach", "demo", "other", false, turncap.TaintCollaborator, 403, ""},
		{"octogee-alice-coach", "demo", "owner", true, turncap.TaintUntrustedExternal, 403, ""},
		{"octogee-alice-proj-demo-coach", "blank", "owner", true, turncap.TaintTrustedOwner, 403, ""},
		{"octogee-alice-proj-blank-coach", "blank", "owner", true, turncap.TaintTrustedOwner, 403, ""},
		{"octogee-alice-coach", "missing", "owner", true, turncap.TaintTrustedOwner, 404, ""},
		{"octogee-alice-coach", "invalid", "owner", true, turncap.TaintTrustedOwner, 503, ""},
	} {
		target := map[string]any{"agentId": tc.agent, "slug": "alice", "project": tc.project}
		data, _ := json.Marshal(map[string]any{"target": target, "gatewayId": "gw1"})
		req := httptest.NewRequest("POST", "/internal/workspace-commit/verify-proof", strings.NewReader(string(data)))
		req.Header.Set(turncap.HeaderName, mint(tc.agent, tc.actor, tc.isOwner, tc.taint))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		var reply struct {
			Repository struct {
				Kind string
				ID   int64
			}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || w.Code != tc.status || reply.Repository.Kind != tc.kind || (tc.kind == "repository" && reply.Repository.ID != 71) {
			t.Errorf("%+v got %d %s", tc, w.Code, w.Body.String())
		}
	}

	// Missing turn token MUST be rejected (403).
	data, _ := json.Marshal(map[string]any{"target": map[string]any{"agentId": "octogee-alice-coach", "slug": "alice", "project": "demo"}, "gatewayId": "gw1"})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/internal/workspace-commit/verify-proof", strings.NewReader(string(data))))
	if w.Code != http.StatusForbidden {
		t.Errorf("missing turn token got %d, want 403", w.Code)
	}

	// Empty agentId in signed turn token MUST be rejected (403).
	emptyAgentTok := mint("", "owner", true, turncap.TaintTrustedOwner)
	reqEmptyAgent := httptest.NewRequest("POST", "/internal/workspace-commit/verify-proof", strings.NewReader(string(data)))
	reqEmptyAgent.Header.Set(turncap.HeaderName, emptyAgentTok)
	wEmptyAgent := httptest.NewRecorder()
	h.ServeHTTP(wEmptyAgent, reqEmptyAgent)
	if wEmptyAgent.Code != http.StatusForbidden {
		t.Errorf("empty agentId token got %d, want 403", wEmptyAgent.Code)
	}

	// Non-owner collaborator turn from #general, another project's channel, an archived project channel,
	// or workspace coach agent MUST NOT mint commit proof for project "demo" (403).
	for name, tc := range map[string]struct {
		agent string
		ch    string
	}{
		"workspace general channel": {"octogee-alice-proj-demo-coach", strings.Repeat("g", 26)},
		"other project channel":     {"octogee-alice-proj-demo-coach", strings.Repeat("o", 26)},
		"archived demo channel":     {"octogee-alice-proj-demo-coach", strings.Repeat("x", 26)},
		"workspace coach agent":     {"octogee-alice-coach", strings.Repeat("c", 26)},
	} {
		tok, _, err := signer.Mint(turncap.Claims{
			GatewayID:   "gw1",
			WorkspaceID: "alice",
			AgentID:     tc.agent,
			ActorUID:    "member",
			IsOwner:     false,
			ChannelID:   tc.ch,
			TurnID:      "turn-wc-origin-mismatch",
			TaintClass:  turncap.TaintCollaborator,
		})
		if err != nil {
			t.Fatal(err)
		}
		payload, _ := json.Marshal(map[string]any{
			"gatewayId": "gw1",
			"target":    map[string]any{"agentId": tc.agent, "slug": "alice", "project": "demo"},
		})
		req := httptest.NewRequest("POST", "/internal/workspace-commit/verify-proof", strings.NewReader(string(payload)))
		req.Header.Set(turncap.HeaderName, tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s: expected 403, got %d: %s", name, rec.Code, rec.Body.String())
		}
	}
}

func TestWorkspaceCommitRejectsCollaboratorOnMismatchedIsolatedGatewayAndSupportsRolloutFallback(t *testing.T) {
	store, _, _ := workspaceBrokerFixture(t)
	now := time.UnixMilli(1700000000000)
	pubPEM, privPEM := generateTestTurnKeyPair(t)
	signer, err := turncap.NewSignerFromPEM(privPEM, turncap.WithSignerClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	strictVerifier, err := NewTurnVerifierFromPEM(pubPEM, turncap.WithVerifierClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	chID := strings.Repeat("c", 26)

	// 1. Collaborator token on a mismatched isolated gateway (bound.OwnerUID != ws.OwnerUID) MUST return 403.
	strictHandler := NewWorkspaceCommitProofBrokerHandler(AuthBrokersDeps{
		Store:        store,
		TurnVerifier: strictVerifier,
		Now:          func() time.Time { return now },
	})
	collabMismatchedTok, _, err := signer.Mint(turncap.Claims{
		GatewayID:   "gw-other",
		WorkspaceID: "alice",
		AgentID:     "octogee-alice-proj-demo-coach",
		ActorUID:    "member",
		IsOwner:     false,
		ChannelID:   chID,
		TurnID:      "turn-wc-mismatch",
		TaintClass:  turncap.TaintCollaborator,
	})
	if err != nil {
		t.Fatal(err)
	}
	bodyMismatch, _ := json.Marshal(map[string]any{
		"gatewayId": "gw-other",
		"target":    map[string]any{"agentId": "octogee-alice-proj-demo-coach", "slug": "alice", "project": "demo"},
	})
	reqMismatch := httptest.NewRequest(http.MethodPost, "/verify-proof", strings.NewReader(string(bodyMismatch)))
	reqMismatch.Header.Set(turncap.HeaderName, collabMismatchedTok)
	reqMismatch = reqMismatch.WithContext(middleware.WithBoundTenant(reqMismatch.Context(), middleware.BoundTenant{
		Kind:      "gateway",
		GatewayID: "gw-other",
		OwnerUID:  "other-owner",
	}))
	recMismatch := httptest.NewRecorder()
	strictHandler.ServeHTTP(recMismatch, reqMismatch)
	if recMismatch.Code != http.StatusForbidden {
		t.Fatalf("collaborator on mismatched isolated gateway expected 403, got %d: %s", recMismatch.Code, recMismatch.Body.String())
	}

	// 2. Legacy HMAC proof succeeds during rollout (nil verifier and enforce=false),
	//    while invalid turn token or strict enforcement returns 403.
	ts := strconv.FormatInt(now.UnixMilli(), 10)
	signedBody, _ := json.Marshal(map[string]any{
		"agentId": "octogee-alice-coach",
		"slug":    "alice",
		"project": "demo",
	})
	sig := ComputeProofSignature("octogee-workspace-commit-v1", "fixture-coach", ts, WorkspaceCommitProofPath, string(signedBody))
	legacyPayload, _ := json.Marshal(map[string]any{
		"gatewayId": "gw1",
		"target":    map[string]any{"agentId": "octogee-alice-coach", "slug": "alice", "project": "demo"},
		"proof": map[string]any{
			"timestamp": ts,
			"signature": sig,
			"body":      string(signedBody),
		},
	})
	ownerBoundCtx := middleware.WithBoundTenant(t.Context(), middleware.BoundTenant{
		Kind:      "gateway",
		GatewayID: "gw1",
		OwnerUID:  "owner",
	})

	for name, tv := range map[string]*TurnVerifier{
		"unconfigured": nil,
		"rollout":      strictVerifier.WithEnforce(false),
	} {
		h := NewWorkspaceCommitProofBrokerHandler(AuthBrokersDeps{
			Store:        store,
			TurnVerifier: tv,
			Now:          func() time.Time { return now },
		})
		recOK := httptest.NewRecorder()
		h.ServeHTTP(recOK, httptest.NewRequest(http.MethodPost, "/verify-proof", strings.NewReader(string(legacyPayload))).WithContext(ownerBoundCtx))
		if recOK.Code != http.StatusOK {
			t.Fatalf("%s: legacy HMAC proof expected 200, got %d: %s", name, recOK.Code, recOK.Body.String())
		}

		// Invalid turn token presented alongside legacy proof MUST still fail closed with 403.
		reqBadTok := httptest.NewRequest(http.MethodPost, "/verify-proof", strings.NewReader(string(legacyPayload))).WithContext(ownerBoundCtx)
		reqBadTok.Header.Set(turncap.HeaderName, "v1.invalid.sig")
		recBadTok := httptest.NewRecorder()
		h.ServeHTTP(recBadTok, reqBadTok)
		if recBadTok.Code != http.StatusForbidden {
			t.Fatalf("%s: invalid turn token with legacy proof expected 403, got %d", name, recBadTok.Code)
		}
	}

	// Under strict enforcement, legacy HMAC proof is rejected with 403.
	recStrictLegacy := httptest.NewRecorder()
	strictHandler.ServeHTTP(recStrictLegacy, httptest.NewRequest(http.MethodPost, "/verify-proof", strings.NewReader(string(legacyPayload))).WithContext(ownerBoundCtx))
	if recStrictLegacy.Code != http.StatusForbidden {
		t.Fatalf("strict enforcement legacy HMAC proof expected 403, got %d", recStrictLegacy.Code)
	}
}

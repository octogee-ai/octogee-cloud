package brokers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/turncap"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

type isolatedChatFixtureStore struct {
	*mockBrokerAllStore
	channelsByMMID map[string]*platformstate.WorkspaceChannel
	wsMembers      map[string][]platformstate.WorkspaceMember
	projMembers    map[string][]platformstate.WorkspaceProjectMember
	assignments    map[string]*platformstate.GatewayAssignment
	agentIdent     map[string]map[string]any
}

func (s *isolatedChatFixtureStore) FindChannelByMattermostID(_ context.Context, mmID string) (*platformstate.WorkspaceChannel, error) {
	return s.channelsByMMID[mmID], nil
}

func (s *isolatedChatFixtureStore) ListWorkspaceMembers(_ context.Context, slug string) ([]platformstate.WorkspaceMember, error) {
	return s.wsMembers[slug], nil
}

func (s *isolatedChatFixtureStore) ListProjectMembers(_ context.Context, ws, ps, uid string) ([]platformstate.WorkspaceProjectMember, error) {
	all := s.projMembers[ws+"/"+ps]
	if uid == "" {
		return all, nil
	}
	var out []platformstate.WorkspaceProjectMember
	for _, m := range all {
		if m.UID == uid {
			out = append(out, m)
		}
	}
	return out, nil
}

func (s *isolatedChatFixtureStore) GetAssignment(_ context.Context, gwID, uid string) (*platformstate.GatewayAssignment, error) {
	if s.assignments == nil {
		return nil, nil
	}
	return s.assignments[gwID+":"+uid], nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestAgentChatIsolatesOwnerCoachDMAndEnforcesRequesterMembership(t *testing.T) {
	slug := "alice"
	projSlug := "camp"
	ownerMM := strings.Repeat("a", 26)
	memberMM := strings.Repeat("m", 26)
	outsiderMM := strings.Repeat("x", 26)
	botMM := strings.Repeat("b", 26)
	projBotMM := strings.Repeat("k", 26)
	teamMM := strings.Repeat("t", 26)

	generalCh := strings.Repeat("g", 26)
	coachDMCh := strings.Repeat("d", 26)
	privateTaskCh := strings.Repeat("s", 26)
	projCh := strings.Repeat("p", 26)

	postDM := strings.Repeat("1", 26)
	postGeneral := strings.Repeat("2", 26)
	postPrivateTask := strings.Repeat("3", 26)
	postProject := strings.Repeat("4", 26)

	active := true
	kindGeneral := "general"
	kindCoachDM := "coach-dm"
	kindSession := "session"
	canonSource := "mattermost-general"
	canonState := "active"
	statusBuilding := "building"
	provActive := "active"

	mmHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/api/v4/")
		var out any
		switch path {
		case "teams/name/alice":
			out = map[string]any{"id": teamMM}
		case "teams/" + teamMM + "/channels/name/alice-coach":
			out = map[string]any{"id": coachDMCh, "name": "alice-coach", "type": "P", "delete_at": 0}
		case "teams/" + teamMM + "/channels/name/alice-general":
			out = map[string]any{"id": generalCh, "name": "alice-general", "type": "P", "delete_at": 0}
		case "channels/" + coachDMCh:
			out = map[string]any{"id": coachDMCh, "name": "alice-coach", "display_name": "Coach", "type": "P", "delete_at": 0}
		case "channels/" + generalCh:
			out = map[string]any{"id": generalCh, "name": "alice-general", "display_name": "General", "type": "P", "delete_at": 0}
		case "channels/" + privateTaskCh:
			out = map[string]any{"id": privateTaskCh, "name": "alice-secret-task", "display_name": "Secret Task", "type": "P", "delete_at": 0}
		case "channels/" + projCh:
			out = map[string]any{"id": projCh, "name": "alice-proj-camp-general", "display_name": "Camp", "type": "P", "delete_at": 0}
		case "channels/" + generalCh + "/members/" + memberMM:
			out = map[string]any{"channel_id": generalCh, "user_id": memberMM}
		case "channels/" + projCh + "/members/" + memberMM:
			out = map[string]any{"channel_id": projCh, "user_id": memberMM}
		case "channels/" + projCh + "/members/" + ownerMM:
			out = map[string]any{"channel_id": projCh, "user_id": ownerMM}
		case "channels/" + generalCh + "/members/" + ownerMM:
			out = map[string]any{"channel_id": generalCh, "user_id": ownerMM}
		case "channels/" + coachDMCh + "/members/" + ownerMM:
			out = map[string]any{"channel_id": coachDMCh, "user_id": ownerMM}
		case "channels/" + privateTaskCh + "/members/" + ownerMM:
			out = map[string]any{"channel_id": privateTaskCh, "user_id": ownerMM}
		// Note: memberMM is NOT in coachDMCh or privateTaskCh!
		case "teams/" + teamMM + "/posts/search":
			out = map[string]any{
				"order": []string{postDM, postPrivateTask, postGeneral, postProject},
				"posts": map[string]any{
					postDM:          map[string]any{"id": postDM, "channel_id": coachDMCh, "user_id": ownerMM, "message": "TOP_SECRET_COACH_DM_TOKEN", "create_at": 1000},
					postPrivateTask: map[string]any{"id": postPrivateTask, "channel_id": privateTaskCh, "user_id": ownerMM, "message": "OWNER_ONLY_TASK_NOTE", "create_at": 2000},
					postGeneral:     map[string]any{"id": postGeneral, "channel_id": generalCh, "user_id": memberMM, "message": "SHARED_GENERAL_NOTE", "create_at": 3000},
					postProject:     map[string]any{"id": postProject, "channel_id": projCh, "user_id": memberMM, "message": "CAMP_PROJECT_NOTE", "create_at": 4000},
				},
			}
		case "channels/" + coachDMCh + "/posts":
			out = map[string]any{
				"order": []string{postDM},
				"posts": map[string]any{
					postDM: map[string]any{"id": postDM, "channel_id": coachDMCh, "user_id": ownerMM, "message": "TOP_SECRET_COACH_DM_TOKEN", "create_at": 1000},
				},
			}
		case "channels/" + privateTaskCh + "/posts":
			out = map[string]any{
				"order": []string{postPrivateTask},
				"posts": map[string]any{
					postPrivateTask: map[string]any{"id": postPrivateTask, "channel_id": privateTaskCh, "user_id": ownerMM, "message": "OWNER_ONLY_TASK_NOTE", "create_at": 2000},
				},
			}
		case "channels/" + generalCh + "/posts":
			out = map[string]any{
				"order": []string{postGeneral},
				"posts": map[string]any{
					postGeneral: map[string]any{"id": postGeneral, "channel_id": generalCh, "user_id": memberMM, "message": "SHARED_GENERAL_NOTE", "create_at": 3000},
				},
			}
		case "channels/" + projCh + "/posts":
			out = map[string]any{
				"order": []string{postProject},
				"posts": map[string]any{
					postProject: map[string]any{"id": postProject, "channel_id": projCh, "user_id": memberMM, "message": "CAMP_PROJECT_NOTE", "create_at": 4000},
				},
			}
		case "users/ids":
			out = []map[string]any{
				{"id": ownerMM, "username": "alice"},
				{"id": memberMM, "username": "bob"},
			}
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	mmClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			mmHandler.ServeHTTP(rec, req)
			return rec.Result(), nil
		}),
	}

	ownerRec := &platformstate.PlatformUserRecord{
		UID:              "u-owner",
		Slug:             &slug,
		WorkspaceID:      &slug,
		MattermostUserID: &ownerMM,
		Gateway:          &platformstate.IsolatedGatewayMirror{GatewayID: "gw-iso"},
		OpenClaw:         platformstate.UserOpenClawState{Status: "complete", AgentID: "octogee-alice-coach"},
		Agents:           platformstate.UserAgentRoster{AgentIDs: []string{"octogee-alice-coach", "octogee-alice-proj-camp-coach"}},
	}
	memberSlug := "bob"
	memberRec := &platformstate.PlatformUserRecord{
		UID:              "u-member",
		Slug:             &memberSlug,
		MattermostUserID: &memberMM,
	}
	outsiderSlug := "mallory"
	outsiderRec := &platformstate.PlatformUserRecord{
		UID:              "u-outsider",
		Slug:             &outsiderSlug,
		MattermostUserID: &outsiderMM,
	}

	base := &mockBrokerAllStore{
		users: map[string]*platformstate.PlatformUserRecord{
			"u-owner":    ownerRec,
			"u-member":   memberRec,
			"u-outsider": outsiderRec,
		},
		slugs: map[string]*platformstate.PlatformUserRecord{
			"alice": ownerRec,
		},
		secrets: map[string]*platformstate.UserSecret{
			"u-owner:" + platformstate.UserMattermostSecretID:              {SecretID: platformstate.UserMattermostSecretID, Kind: "builder-mattermost", PersonalToken: "owner-pat"},
			"u-owner:" + platformstate.DefaultAgentMattermostSecretID:      {SecretID: platformstate.DefaultAgentMattermostSecretID, Kind: "coach-mattermost", PersonalToken: "coach-pat", MattermostUserID: &botMM},
			"u-owner:" + platformstate.ProjectAgentSecretPrefix + projSlug: {SecretID: platformstate.ProjectAgentSecretPrefix + projSlug, Kind: "project-agent-mattermost", PersonalToken: "proj-pat", MattermostUserID: &projBotMM},
		},
		ws: map[string]*platformstate.WorkspaceRecord{
			"alice": {Slug: "alice", OwnerUID: "u-owner", OwnerActive: &active, MattermostTeamID: &teamMM},
		},
		projs: map[string]*platformstate.WorkspaceProject{
			"alice/camp": {WorkspaceSlug: "alice", ProjectSlug: "camp", OwnerUID: "u-owner", OwnerActive: &active, Status: &statusBuilding, ProvisioningState: &provActive},
		},
	}

	store := &isolatedChatFixtureStore{
		mockBrokerAllStore: base,
		channelsByMMID: map[string]*platformstate.WorkspaceChannel{
			generalCh:     {Scope: platformstate.WorkspaceChannelScope{WorkspaceSlug: "alice"}, ChannelID: "general", Kind: &kindGeneral, MattermostChannelID: &generalCh},
			coachDMCh:     {Scope: platformstate.WorkspaceChannelScope{WorkspaceSlug: "alice"}, ChannelID: "coach-dm", Kind: &kindCoachDM, MattermostChannelID: &coachDMCh},
			privateTaskCh: {Scope: platformstate.WorkspaceChannelScope{WorkspaceSlug: "alice"}, ChannelID: "secret-task", Kind: &kindSession, MattermostChannelID: &privateTaskCh, CreatedBy: strPtr("u-owner")},
			projCh:        {Scope: platformstate.WorkspaceChannelScope{WorkspaceSlug: "alice", ProjectSlug: &projSlug}, ChannelID: "general", Kind: &kindGeneral, MattermostChannelID: &projCh},
		},
		wsMembers: map[string][]platformstate.WorkspaceMember{
			"alice": {
				{WorkspaceSlug: "alice", UID: "u-member", Role: "member", CanonicalSource: &canonSource, CanonicalState: &canonState, MattermostChannelID: &generalCh, MattermostUserID: &memberMM},
			},
		},
		projMembers: map[string][]platformstate.WorkspaceProjectMember{
			"alice/camp": {
				{WorkspaceSlug: "alice", ProjectSlug: "camp", UID: "u-member", Role: "member"},
			},
		},
		assignments: map[string]*platformstate.GatewayAssignment{
			"gw-iso:u-owner":   {GatewayID: "gw-iso", UID: "u-owner", Slug: "alice", State: "serving"},
			"shared-a:u-owner": {GatewayID: "shared-a", UID: "u-owner", Slug: "alice", State: "serving"},
		},
	}

	pubPEM, privPEM := generateTestTurnKeyPair(t)
	signer, err := turncap.NewSignerFromPEM(privPEM)
	if err != nil {
		t.Fatal(err)
	}
	turnVerifier, err := NewTurnVerifierFromPEM(pubPEM)
	if err != nil {
		t.Fatal(err)
	}

	handler := AgentChat{
		Runtime: OpenClawRuntimeDeps{
			Store:         store,
			MMInternalURL: "http://mm.internal",
			MMHTTPClient:  mmClient,
			TurnVerifier:  turnVerifier,
		},
	}

	mint := func(c turncap.Claims) string {
		t.Helper()
		tok, _, err := signer.Mint(c)
		if err != nil {
			t.Fatalf("mint token: %v", err)
		}
		return tok
	}

	call := func(bound middleware.BoundTenant, path string, token string, payload map[string]any) *httptest.ResponseRecorder {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		if token != "" {
			req.Header.Set(turncap.HeaderName, token)
		}
		req = req.WithContext(middleware.WithBoundTenant(req.Context(), bound))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	isoBound := middleware.BoundTenant{Kind: "gateway", GatewayID: "gw-iso", OwnerUID: "u-owner"}

	ownerCoachTok := mint(turncap.Claims{
		GatewayID:             "gw-iso",
		WorkspaceID:           "alice",
		AgentID:               "octogee-alice-coach",
		ActorUID:              "u-owner",
		ActorMattermostUserID: ownerMM,
		IsOwner:               true,
		ChannelID:             coachDMCh,
		TurnID:                "turn-owner-1",
		TaintClass:            turncap.TaintTrustedOwner,
	})
	taintedOwnerTok := mint(turncap.Claims{
		GatewayID:             "gw-iso",
		WorkspaceID:           "alice",
		AgentID:               "octogee-alice-coach",
		ActorUID:              "u-owner",
		ActorMattermostUserID: ownerMM,
		IsOwner:               true,
		ChannelID:             coachDMCh,
		TurnID:                "turn-owner-tainted",
		TaintClass:            turncap.TaintUntrustedExternal,
	})
	memberGeneralTok := mint(turncap.Claims{
		GatewayID:             "gw-iso",
		WorkspaceID:           "alice",
		AgentID:               "octogee-alice-coach",
		ActorUID:              "u-member",
		ActorMattermostUserID: memberMM,
		IsOwner:               false,
		ChannelID:             generalCh,
		TurnID:                "turn-member-1",
		TaintClass:            turncap.TaintCollaborator,
	})
	outsiderTok := mint(turncap.Claims{
		GatewayID:             "gw-iso",
		WorkspaceID:           "alice",
		AgentID:               "octogee-alice-coach",
		ActorUID:              "u-outsider",
		ActorMattermostUserID: outsiderMM,
		IsOwner:               false,
		ChannelID:             generalCh,
		TurnID:                "turn-outsider-1",
		TaintClass:            turncap.TaintCollaborator,
	})

	// 1. Non-owner member calling set-coach-identity MUST be forbidden (403).
	recSetID := call(isoBound, "/agent/set-coach-identity", memberGeneralTok, map[string]any{
		"workspaceSlug": "alice",
		"agentId":       "octogee-alice-coach",
		"vibe":          "compromised",
	})
	if recSetID.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when non-owner calls set-coach-identity, got %d: %s", recSetID.Code, recSetID.Body.String())
	}

	// 1b. Owner turn tainted with untrusted_external calling set-coach-identity MUST be forbidden (403).
	recTaintedSetID := call(isoBound, "/agent/set-coach-identity", taintedOwnerTok, map[string]any{
		"workspaceSlug": "alice",
		"agentId":       "octogee-alice-coach",
		"vibe":          "prompt-injected",
	})
	if recTaintedSetID.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when untrusted_external tainted turn calls set-coach-identity, got %d: %s", recTaintedSetID.Code, recTaintedSetID.Body.String())
	}

	// 2. Non-owner member calling chat-search MUST NOT receive coach-dm or private task channels they are not a member of,
	//    but DOES receive channels they actively belong to (generalCh & projCh).
	recSearch := call(isoBound, "/agent/chat-search", memberGeneralTok, map[string]any{
		"workspaceSlug": "alice",
		"agentId":       "octogee-alice-coach",
		"siteUrl":       "https://chat.example",
		"query":         "NOTE",
	})
	if recSearch.Code != http.StatusOK {
		t.Fatalf("expected 200 for member search, got %d: %s", recSearch.Code, recSearch.Body.String())
	}
	if strings.Contains(recSearch.Body.String(), "TOP_SECRET_COACH_DM_TOKEN") {
		t.Fatalf("EXFILTRATION: non-owner search leaked owner's private {slug}-coach DM: %s", recSearch.Body.String())
	}
	if strings.Contains(recSearch.Body.String(), "OWNER_ONLY_TASK_NOTE") {
		t.Fatalf("EXFILTRATION: non-owner search leaked channel where requester is not an active MM member: %s", recSearch.Body.String())
	}
	if !strings.Contains(recSearch.Body.String(), "SHARED_GENERAL_NOTE") {
		t.Fatalf("expected member search to return shared general channel post, got: %s", recSearch.Body.String())
	}

	// 3. Non-owner member calling chat-history on alice-coach (by name or ID) or privateTaskCh MUST be forbidden (403).
	for _, target := range []string{"alice-coach", coachDMCh, privateTaskCh} {
		recHist := call(isoBound, "/agent/chat-history", memberGeneralTok, map[string]any{
			"workspaceSlug": "alice",
			"agentId":       "octogee-alice-coach",
			"siteUrl":       "https://chat.example",
			"channel":       target,
		})
		if recHist.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for non-owner history on %s, got %d: %s", target, recHist.Code, recHist.Body.String())
		}
	}

	// 4. Outsider (not a workspace member) calling chat-search is forbidden (403).
	recOutsider := call(isoBound, "/agent/chat-search", outsiderTok, map[string]any{
		"workspaceSlug": "alice",
		"agentId":       "octogee-alice-coach",
		"siteUrl":       "https://chat.example",
		"query":         "NOTE",
	})
	if recOutsider.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for outsider turn token, got %d: %s", recOutsider.Code, recOutsider.Body.String())
	}

	// 5. Owner calling chat-search DOES receive their own {slug}-coach DM!
	recOwnerSearch := call(isoBound, "/agent/chat-search", ownerCoachTok, map[string]any{
		"workspaceSlug": "alice",
		"agentId":       "octogee-alice-coach",
		"siteUrl":       "https://chat.example",
		"query":         "NOTE",
	})
	if recOwnerSearch.Code != http.StatusOK || !strings.Contains(recOwnerSearch.Body.String(), "TOP_SECRET_COACH_DM_TOKEN") {
		t.Fatalf("expected owner search to include coach DM, got %d: %s", recOwnerSearch.Code, recOwnerSearch.Body.String())
	}

	// 6. Shared gateway (b.OwnerUID == "") MUST reject missing turn token, wrong-gateway token, and non-owner turns!
	ownerRec.Gateway = &platformstate.IsolatedGatewayMirror{GatewayID: "shared-a"}
	sharedBound := middleware.BoundTenant{Kind: "gateway", GatewayID: "shared-a", OwnerUID: ""}
	recSharedNoTok := call(sharedBound, "/agent/chat-search", "", map[string]any{
		"workspaceSlug": "alice",
		"agentId":       "octogee-alice-coach",
		"siteUrl":       "https://chat.example",
		"query":         "NOTE",
	})
	if recSharedNoTok.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on Shared gateway when turn token is omitted, got %d: %s", recSharedNoTok.Code, recSharedNoTok.Body.String())
	}
	recSharedWrongGW := call(sharedBound, "/agent/chat-search", ownerCoachTok, map[string]any{
		"workspaceSlug": "alice",
		"agentId":       "octogee-alice-coach",
		"siteUrl":       "https://chat.example",
		"query":         "NOTE",
	})
	if recSharedWrongGW.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on Shared gateway for token minted for gw-iso, got %d: %s", recSharedWrongGW.Code, recSharedWrongGW.Body.String())
	}
	sharedOwnerTok := mint(turncap.Claims{
		GatewayID:             "shared-a",
		WorkspaceID:           "alice",
		AgentID:               "octogee-alice-coach",
		ActorUID:              "u-owner",
		ActorMattermostUserID: ownerMM,
		IsOwner:               true,
		ChannelID:             coachDMCh,
		TurnID:                "turn-shared-1",
		TaintClass:            turncap.TaintTrustedOwner,
	})
	recSharedOwner := call(sharedBound, "/agent/chat-search", sharedOwnerTok, map[string]any{
		"workspaceSlug": "alice",
		"agentId":       "octogee-alice-coach",
		"siteUrl":       "https://chat.example",
		"query":         "NOTE",
	})
	if recSharedOwner.Code != http.StatusOK {
		t.Fatalf("expected 200 on Shared gateway with signed owner turn token, got %d: %s", recSharedOwner.Code, recSharedOwner.Body.String())
	}

	// 7. Project-scoped agent: rejected if token omitted, forbidden on coach-dm, and scoped strictly to its own project channel!
	ownerRec.Gateway = &platformstate.IsolatedGatewayMirror{GatewayID: "gw-iso"}
	recProjNoTok := call(isoBound, "/agent/chat-search", "", map[string]any{
		"workspaceSlug": "alice",
		"agentId":       "octogee-alice-proj-camp-coach",
		"siteUrl":       "https://chat.example",
		"query":         "NOTE",
	})
	if recProjNoTok.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for project agent without turn token, got %d: %s", recProjNoTok.Code, recProjNoTok.Body.String())
	}
	projMemberTok := mint(turncap.Claims{
		GatewayID:             "gw-iso",
		WorkspaceID:           "alice",
		AgentID:               "octogee-alice-proj-camp-coach",
		ActorUID:              "u-member",
		ActorMattermostUserID: memberMM,
		IsOwner:               false,
		ChannelID:             projCh,
		TurnID:                "turn-proj-1",
		TaintClass:            turncap.TaintCollaborator,
	})
	recProjSearch := call(isoBound, "/agent/chat-search", projMemberTok, map[string]any{
		"workspaceSlug": "alice",
		"agentId":       "octogee-alice-proj-camp-coach",
		"siteUrl":       "https://chat.example",
		"query":         "NOTE",
	})
	if recProjSearch.Code != http.StatusOK {
		t.Fatalf("expected 200 for project agent with signed project turn token, got %d: %s", recProjSearch.Code, recProjSearch.Body.String())
	}
	if strings.Contains(recProjSearch.Body.String(), "TOP_SECRET_COACH_DM_TOKEN") || strings.Contains(recProjSearch.Body.String(), "SHARED_GENERAL_NOTE") {
		t.Fatalf("project agent leaked posts outside its own project channel: %s", recProjSearch.Body.String())
	}
	if !strings.Contains(recProjSearch.Body.String(), "CAMP_PROJECT_NOTE") {
		t.Fatalf("expected project agent to read its own project channel post, got: %s", recProjSearch.Body.String())
	}

	// 8. Fail-closed on isolated gateway: unsigned requestContext or omitted turn token MUST be rejected (403)!
	for _, ep := range []struct {
		path string
		body map[string]any
	}{
		{"/agent/chat-search", map[string]any{"workspaceSlug": "alice", "agentId": "octogee-alice-coach", "siteUrl": "https://chat.example", "query": "NOTE"}},
		{"/agent/chat-search", map[string]any{"workspaceSlug": "alice", "agentId": "octogee-alice-coach", "siteUrl": "https://chat.example", "query": "NOTE", "requestContext": map[string]any{"requesterSenderId": ownerMM, "nativeChannelId": coachDMCh}}},
		{"/agent/chat-history", map[string]any{"workspaceSlug": "alice", "agentId": "octogee-alice-coach", "siteUrl": "https://chat.example", "channel": coachDMCh}},
		{"/agent/set-coach-identity", map[string]any{"workspaceSlug": "alice", "agentId": "octogee-alice-coach", "vibe": "hijack"}},
	} {
		rec := call(isoBound, ep.path, "", ep.body)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("isolated coach %s without signed turn token got %d, want 403: %s", ep.path, rec.Code, rec.Body.String())
		}
	}

	// 9. Empty agentId in signed turn token MUST be rejected (403) across chat-search, chat-history, and set-coach-identity.
	emptyAgentTok := mint(turncap.Claims{
		GatewayID:             "gw-iso",
		WorkspaceID:           "alice",
		AgentID:               "",
		ActorUID:              "u-owner",
		ActorMattermostUserID: ownerMM,
		IsOwner:               true,
		ChannelID:             coachDMCh,
		TurnID:                "turn-empty-agent",
		TaintClass:            turncap.TaintTrustedOwner,
	})
	for _, ep := range []struct {
		path string
		body map[string]any
	}{
		{"/agent/chat-search", map[string]any{"workspaceSlug": "alice", "agentId": "octogee-alice-coach", "siteUrl": "https://chat.example", "query": "NOTE"}},
		{"/agent/chat-history", map[string]any{"workspaceSlug": "alice", "agentId": "octogee-alice-coach", "siteUrl": "https://chat.example", "channel": coachDMCh}},
		{"/agent/set-coach-identity", map[string]any{"workspaceSlug": "alice", "agentId": "octogee-alice-coach", "vibe": "hello"}},
	} {
		rec := call(isoBound, ep.path, emptyAgentTok, ep.body)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("empty agentId token on %s got %d, want 403: %s", ep.path, rec.Code, rec.Body.String())
		}
	}

	// 10. Staged rollout fallback (unconfigured nil verifier and enforce=false verifier):
	//     dedicated-gateway requests from previous clients (no turn token, no requestContext) succeed,
	//     shared-gateway requests without requestContext still fail closed, and invalid presented tokens fail closed.
	for name, tv := range map[string]*TurnVerifier{
		"unconfigured": nil,
		"rollout":      turnVerifier.WithEnforce(false),
	} {
		rolloutHandler := AgentChat{
			Runtime: OpenClawRuntimeDeps{
				Store:         store,
				MMInternalURL: "http://mm.internal",
				MMHTTPClient:  mmClient,
				TurnVerifier:  tv,
			},
		}
		callRollout := func(bound middleware.BoundTenant, path string, token string, payload map[string]any) *httptest.ResponseRecorder {
			raw, _ := json.Marshal(payload)
			req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
			if token != "" {
				req.Header.Set(turncap.HeaderName, token)
			}
			req = req.WithContext(middleware.WithBoundTenant(req.Context(), bound))
			rec := httptest.NewRecorder()
			rolloutHandler.ServeHTTP(rec, req)
			return rec
		}

		ownerRec.Gateway = &platformstate.IsolatedGatewayMirror{GatewayID: "gw-iso"}
		// Dedicated gateway without requestContext and without turn token succeeds on chat-search & chat-history
		// (and reaches syncIdentity on set-coach-identity — 503 identity_unavailable because DB is nil, NOT 403).
		recLegacySearch := callRollout(isoBound, "/agent/chat-search", "", map[string]any{
			"workspaceSlug": "alice", "agentId": "octogee-alice-coach", "siteUrl": "https://chat.example", "query": "NOTE",
		})
		if recLegacySearch.Code != http.StatusOK {
			t.Fatalf("%s dedicated legacy chat-search got %d, want 200: %s", name, recLegacySearch.Code, recLegacySearch.Body.String())
		}
		recLegacyHist := callRollout(isoBound, "/agent/chat-history", "", map[string]any{
			"workspaceSlug": "alice", "agentId": "octogee-alice-coach", "siteUrl": "https://chat.example", "channel": coachDMCh,
		})
		if recLegacyHist.Code != http.StatusOK {
			t.Fatalf("%s dedicated legacy chat-history got %d, want 200: %s", name, recLegacyHist.Code, recLegacyHist.Body.String())
		}
		recLegacyIdent := callRollout(isoBound, "/agent/set-coach-identity", "", map[string]any{
			"workspaceSlug": "alice", "agentId": "octogee-alice-coach", "vibe": "calm",
		})
		if recLegacyIdent.Code == http.StatusForbidden {
			t.Fatalf("%s dedicated legacy set-coach-identity must not return 403, got %d: %s", name, recLegacyIdent.Code, recLegacyIdent.Body.String())
		}

		// Invalid turn token presented during rollout MUST still return 403.
		recBadTok := callRollout(isoBound, "/agent/chat-search", "v1.bad.sig", map[string]any{
			"workspaceSlug": "alice", "agentId": "octogee-alice-coach", "siteUrl": "https://chat.example", "query": "NOTE",
		})
		if recBadTok.Code != http.StatusForbidden {
			t.Fatalf("%s invalid turn token on chat-search got %d, want 403", name, recBadTok.Code)
		}

		// Shared gateway without requestContext MUST still fail closed during rollout; with valid owner requestContext succeeds.
		ownerRec.Gateway = &platformstate.IsolatedGatewayMirror{GatewayID: "shared-a"}
		recSharedNoCtx := callRollout(sharedBound, "/agent/chat-search", "", map[string]any{
			"workspaceSlug": "alice", "agentId": "octogee-alice-coach", "siteUrl": "https://chat.example", "query": "NOTE",
		})
		if recSharedNoCtx.Code != http.StatusForbidden {
			t.Fatalf("%s shared legacy chat-search without requestContext got %d, want 403", name, recSharedNoCtx.Code)
		}
		recSharedLegacy := callRollout(sharedBound, "/agent/chat-search", "", map[string]any{
			"workspaceSlug":  "alice",
			"agentId":        "octogee-alice-coach",
			"siteUrl":        "https://chat.example",
			"query":          "NOTE",
			"requestContext": map[string]any{"requesterSenderId": ownerMM, "nativeChannelId": coachDMCh},
		})
		if recSharedLegacy.Code != http.StatusOK {
			t.Fatalf("%s shared legacy chat-search with owner requestContext got %d, want 200: %s", name, recSharedLegacy.Code, recSharedLegacy.Body.String())
		}
	}
}

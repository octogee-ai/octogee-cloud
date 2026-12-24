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

	handler := AgentChat{
		Runtime: OpenClawRuntimeDeps{
			Store:         store,
			MMInternalURL: "http://mm.internal",
			MMHTTPClient:  mmClient,
		},
	}

	call := func(bound middleware.BoundTenant, path string, payload map[string]any) *httptest.ResponseRecorder {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req = req.WithContext(middleware.WithBoundTenant(req.Context(), bound))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	isoBound := middleware.BoundTenant{Kind: "gateway", GatewayID: "gw-iso", OwnerUID: "u-owner"}

	// 1. Non-owner member calling set-coach-identity MUST be forbidden (403).
	recSetID := call(isoBound, "/agent/set-coach-identity", map[string]any{
		"workspaceSlug": "alice",
		"agentId":       "octogee-alice-coach",
		"vibe":          "compromised",
		"requestContext": map[string]any{
			"requesterSenderId": memberMM,
			"nativeChannelId":   generalCh,
			"accountId":         "alice-coach",
		},
	})
	if recSetID.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when non-owner calls set-coach-identity, got %d: %s", recSetID.Code, recSetID.Body.String())
	}

	// 2. Non-owner member calling chat-search MUST NOT receive coach-dm or private task channels they are not a member of,
	//    but DOES receive channels they actively belong to (generalCh & projCh).
	recSearch := call(isoBound, "/agent/chat-search", map[string]any{
		"workspaceSlug": "alice",
		"agentId":       "octogee-alice-coach",
		"siteUrl":       "https://chat.example",
		"query":         "NOTE",
		"requestContext": map[string]any{
			"requesterSenderId": memberMM,
			"nativeChannelId":   generalCh,
			"accountId":         "alice-coach",
		},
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
		recHist := call(isoBound, "/agent/chat-history", map[string]any{
			"workspaceSlug": "alice",
			"agentId":       "octogee-alice-coach",
			"siteUrl":       "https://chat.example",
			"channel":       target,
			"requestContext": map[string]any{
				"requesterSenderId": memberMM,
				"nativeChannelId":   generalCh,
				"accountId":         "alice-coach",
			},
		})
		if recHist.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for non-owner history on %s, got %d: %s", target, recHist.Code, recHist.Body.String())
		}
	}

	// 4. Outsider (not a workspace member) calling chat-search is forbidden (403).
	recOutsider := call(isoBound, "/agent/chat-search", map[string]any{
		"workspaceSlug": "alice",
		"agentId":       "octogee-alice-coach",
		"siteUrl":       "https://chat.example",
		"query":         "NOTE",
		"requestContext": map[string]any{
			"requesterSenderId": outsiderMM,
			"nativeChannelId":   generalCh,
			"accountId":         "alice-coach",
		},
	})
	if recOutsider.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for outsider requesterSenderId, got %d: %s", recOutsider.Code, recOutsider.Body.String())
	}

	// 5. Owner calling chat-search DOES receive their own {slug}-coach DM!
	recOwnerSearch := call(isoBound, "/agent/chat-search", map[string]any{
		"workspaceSlug": "alice",
		"agentId":       "octogee-alice-coach",
		"siteUrl":       "https://chat.example",
		"query":         "NOTE",
		"requestContext": map[string]any{
			"requesterSenderId": ownerMM,
			"nativeChannelId":   coachDMCh,
			"accountId":         "alice-coach",
		},
	})
	if recOwnerSearch.Code != http.StatusOK || !strings.Contains(recOwnerSearch.Body.String(), "TOP_SECRET_COACH_DM_TOKEN") {
		t.Fatalf("expected owner search to include coach DM, got %d: %s", recOwnerSearch.Code, recOwnerSearch.Body.String())
	}

	// 6. Shared gateway (b.OwnerUID == "") MUST reject omitted requestContext and non-owner turns!
	ownerRec.Gateway = &platformstate.IsolatedGatewayMirror{GatewayID: "shared-a"}
	sharedBound := middleware.BoundTenant{Kind: "gateway", GatewayID: "shared-a", OwnerUID: ""}
	recSharedNoCtx := call(sharedBound, "/agent/chat-search", map[string]any{
		"workspaceSlug": "alice",
		"agentId":       "octogee-alice-coach",
		"siteUrl":       "https://chat.example",
		"query":         "NOTE",
	})
	if recSharedNoCtx.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on Shared gateway when requestContext is omitted, got %d: %s", recSharedNoCtx.Code, recSharedNoCtx.Body.String())
	}
	recSharedOwner := call(sharedBound, "/agent/chat-search", map[string]any{
		"workspaceSlug": "alice",
		"agentId":       "octogee-alice-coach",
		"siteUrl":       "https://chat.example",
		"query":         "NOTE",
		"requestContext": map[string]any{
			"requesterSenderId": ownerMM,
			"nativeChannelId":   coachDMCh,
			"accountId":         "alice-coach",
		},
	})
	if recSharedOwner.Code != http.StatusOK {
		t.Fatalf("expected 200 on Shared gateway with attested owner requestContext, got %d: %s", recSharedOwner.Code, recSharedOwner.Body.String())
	}

	// 7. Project-scoped agent: rejected if requestContext omitted, forbidden on coach-dm, and scoped strictly to its own project channel!
	ownerRec.Gateway = &platformstate.IsolatedGatewayMirror{GatewayID: "gw-iso"}
	recProjNoCtx := call(isoBound, "/agent/chat-search", map[string]any{
		"workspaceSlug": "alice",
		"agentId":       "octogee-alice-proj-camp-coach",
		"siteUrl":       "https://chat.example",
		"query":         "NOTE",
	})
	if recProjNoCtx.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for project agent without requestContext, got %d: %s", recProjNoCtx.Code, recProjNoCtx.Body.String())
	}
	recProjSearch := call(isoBound, "/agent/chat-search", map[string]any{
		"workspaceSlug": "alice",
		"agentId":       "octogee-alice-proj-camp-coach",
		"siteUrl":       "https://chat.example",
		"query":         "NOTE",
		"requestContext": map[string]any{
			"requesterSenderId": memberMM,
			"nativeChannelId":   projCh,
			"accountId":         "alice-proj-camp",
		},
	})
	if recProjSearch.Code != http.StatusOK {
		t.Fatalf("expected 200 for project agent with valid project requestContext, got %d: %s", recProjSearch.Code, recProjSearch.Body.String())
	}
	if strings.Contains(recProjSearch.Body.String(), "TOP_SECRET_COACH_DM_TOKEN") || strings.Contains(recProjSearch.Body.String(), "SHARED_GENERAL_NOTE") {
		t.Fatalf("project agent leaked posts outside its own project channel: %s", recProjSearch.Body.String())
	}
	if !strings.Contains(recProjSearch.Body.String(), "CAMP_PROJECT_NOTE") {
		t.Fatalf("expected project agent to read its own project channel post, got: %s", recProjSearch.Body.String())
	}

	// 8. On an isolated gateway with the default coach agent, any present requestContext with a missing, blank,
	//    null, or non-string requesterSenderId MUST be rejected (403) rather than silently treated as an owner turn!
	for name, badCtx := range map[string]any{
		"missing-sender":    map[string]any{"nativeChannelId": generalCh, "accountId": "alice-coach"},
		"blank-sender":      map[string]any{"requesterSenderId": "   ", "nativeChannelId": generalCh},
		"numeric-sender":    map[string]any{"requesterSenderId": 12345, "nativeChannelId": generalCh},
		"empty-context-obj": map[string]any{},
		"null-context":      nil,
	} {
		for _, ep := range []struct {
			path string
			body map[string]any
		}{
			{"/agent/chat-search", map[string]any{"workspaceSlug": "alice", "agentId": "octogee-alice-coach", "siteUrl": "https://chat.example", "query": "NOTE", "requestContext": badCtx}},
			{"/agent/chat-history", map[string]any{"workspaceSlug": "alice", "agentId": "octogee-alice-coach", "siteUrl": "https://chat.example", "channel": coachDMCh, "requestContext": badCtx}},
			{"/agent/set-coach-identity", map[string]any{"workspaceSlug": "alice", "agentId": "octogee-alice-coach", "vibe": "hijack", "requestContext": badCtx}},
		} {
			rec := call(isoBound, ep.path, ep.body)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("isolated coach %s with %s got %d, want 403: %s", ep.path, name, rec.Code, rec.Body.String())
			}
		}
	}

	// 9. A completely omitted requestContext on an isolated gateway with the owner's default coach agent
	//    retains owner authority (e.g. local/Control-UI owner sessions without Mattermost channel origin).
	recIsoOmitted := call(isoBound, "/agent/chat-search", map[string]any{
		"workspaceSlug": "alice",
		"agentId":       "octogee-alice-coach",
		"siteUrl":       "https://chat.example",
		"query":         "NOTE",
	})
	if recIsoOmitted.Code != http.StatusOK || !strings.Contains(recIsoOmitted.Body.String(), "TOP_SECRET_COACH_DM_TOKEN") {
		t.Fatalf("expected isolated owner coach with omitted requestContext to retain owner authority, got %d: %s", recIsoOmitted.Code, recIsoOmitted.Body.String())
	}
}

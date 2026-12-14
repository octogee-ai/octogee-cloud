package internalroutes

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type conversationStore struct {
	*mockPlatformStore
	channel *platformstate.WorkspaceChannel
}

func (s conversationStore) FindChannelByMattermostID(context.Context, string) (*platformstate.WorkspaceChannel, error) {
	return s.channel, nil
}

func TestConversationAuthorization(t *testing.T) {
	channel, caller, agent := strings.Repeat("a", 26), strings.Repeat("b", 26), strings.Repeat("c", 26)
	pid, kind := "app", "general"
	c := &platformstate.WorkspaceChannel{Scope: platformstate.WorkspaceChannelScope{WorkspaceSlug: "alice", ProjectSlug: &pid}, Kind: &kind, ChannelID: "general", MattermostChannelID: &channel}
	s := conversationStore{channel: c, mockPlatformStore: &mockPlatformStore{
		users:   map[string]*platformstate.PlatformUserRecord{"u2": {MattermostUserID: &caller}},
		ws:      map[string]*platformstate.WorkspaceRecord{"alice": {OwnerUID: "u1"}},
		projs:   map[string]*platformstate.WorkspaceProject{"alice/app": {Agent: map[string]any{}}},
		secrets: map[string]*platformstate.UserSecret{"u1:projectAgentMattermost-app": {PersonalToken: "fixture", MattermostUserID: &agent}, "u1:coachMattermost": {MattermostUserID: &agent}, "u2:mattermost": {PersonalToken: "caller"}},
	}}
	member := true
	chat := hosts.NewMattermostChatHost(hosts.ChatHostConfig{BaseURL: "https://chat.test", AdminToken: "admin", HTTPClient: &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer caller" {
			t.Error("wrong caller")
		}
		switch r.URL.Path {
		case "/api/v4/users/me":
			return projectResponse(200, `{"id":"`+caller+`"}`), nil
		case "/api/v4/channels/" + channel + "/members/" + caller:
			if member {
				return projectResponse(200, "{}"), nil
			}
		case "/api/v4/channels/" + channel:
			return projectResponse(200, `{"id":"`+channel+`","type":"P","delete_at":0}`), nil
		}
		return projectResponse(404, "{}"), nil
	})}})
	h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: s, ChatHost: chat})
	check := func(extra string, status int, contains string) {
		t.Helper()
		r := productCall(h, "POST", "/conversations/authorize", `{"uid":"u2","channelId":"`+channel+`","requireActiveLedger":true`+extra+`}`)
		if r.Code != status || !strings.Contains(r.Body.String(), contains) {
			t.Fatalf("%d %s", r.Code, r.Body)
		}
	}
	check("", 200, "octogee-alice-proj-app-coach")
	check(`,"workspaceSlug":"other"`, 404, `"authorized":false`)
	member = false
	check("", 403, "forbidden")
	member = true
	c.Scope.ProjectSlug = nil
	kind = "coach-dm"
	c.ChannelID = kind
	check("", 404, "not_found")
	check(`,"includeDefaultAgentConversation":true`, 200, "octogee-alice-coach")
}

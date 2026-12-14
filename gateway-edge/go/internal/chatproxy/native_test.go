package chatproxy

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
)

func TestNativeIntake(t *testing.T) {
	agent := "octogee-alice-coach"
	channel, peer, coach, root, post := strings.Repeat("a", 26), strings.Repeat("b", 26), strings.Repeat("c", 26), strings.Repeat("d", 26), strings.Repeat("e", 26)
	session := "agent:" + agent + ":mattermost:direct:" + peer + ":thread:" + root
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload fields
		if strings.HasPrefix(r.URL.Path, "/api/v4/") {
			if r.Header.Get("Authorization") != "Bearer fixture-coach" {
				t.Error("wrong Mattermost caller")
			}
		} else if json.NewDecoder(r.Body).Decode(&payload) != nil || payload["gatewayId"] != "gw1" {
			t.Error("wrong gateway")
		}
		var out any
		switch r.URL.Path {
		case "/internal/openclaw/notifications/final-reply":
			if payload["sessionKey"] != session {
				w.WriteHeader(403)
				return
			}
			w.WriteHeader(202)
			return
		case "/internal/openclaw/activity/agent-identity":
			if r.Header.Get(auth.SidecarBrokerTokenHeader) != "sidecar-jwt" {
				w.WriteHeader(403)
				return
			}
			out = fields{"identity": fields{"agentId": agent, "coachMmUserId": coach, "coachToken": "fixture-coach"}}
		case "/internal/openclaw/activity/direct-conversation-target":
			out = fields{"target": fields{"primaryChannelId": channel, "expectedChannelType": "D", "expectedMemberIds": []string{peer, coach}}}
		case "/api/v4/posts/" + post:
			out = fields{"id": post, "channel_id": channel, "user_id": peer, "root_id": root}
		case "/api/v4/posts/" + root:
			out = fields{"id": root, "channel_id": channel, "user_id": peer, "root_id": ""}
		case "/api/v4/channels/" + channel:
			out = fields{"id": channel, "type": "D", "delete_at": 0}
		case "/api/v4/channels/" + channel + "/members":
			out = []fields{{"channel_id": channel, "user_id": coach}, {"channel_id": channel, "user_id": peer}}
		default:
			t.Errorf("unexpected upstream %s", r.URL.Path)
			w.WriteHeader(500)
			return
		}
		json.NewEncoder(w).Encode(out)
	}))
	defer fixture.Close()
	sidecar := sidecarBrokerTokenFile(t)
	getenv := func(k string) string {
		switch k {
		case "OPENCLAW_GATEWAY_TOKEN":
			return "fixture"
		case "OCTOGEE_SIDECAR_BROKER_TOKEN_PATH":
			return sidecar
		}
		return ""
	}
	p := NewChatProxy(ProxyConfig{MMInternalURL: fixture.URL, Getenv: getenv, RuntimeBroker: NewHTTPRuntimeBroker(fixture.URL, "gw1", nil, "", getenv)})
	final := fields{"schemaVersion": 1, "accountId": "alice-coach", "messageId": post, "to": "user:" + peer, "sessionKey": session}
	direct := fields{"agentId": agent, "sessionKey": session, "rootPostId": root, "ownerUserId": peer, "inboundPostId": post}
	for _, tc := range []struct {
		name       string
		path       string
		in, change fields
		status     int
	}{
		{"notify", FinalReplyIntakePath, final, nil, 202}, {"denied", FinalReplyIntakePath, final, fields{"sessionKey": "wrong"}, 403},
		{"unknown field", FinalReplyIntakePath, final, fields{"gatewayId": "other"}, 422},
		{"remote", FinalReplyIntakePath, final, nil, 401}, {"token", FinalReplyIntakePath, final, nil, 401},
		{"direct", DirectActivityTargetPath, direct, nil, 200}, {"root", DirectActivityTargetPath, direct, fields{"rootPostId": post}, 422},
		{"channel", DirectActivityTargetPath, direct, fields{"nativeChannelId": root}, 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := maps.Clone(tc.in)
			maps.Copy(in, tc.change)
			raw, _ := json.Marshal(in)
			req := httptest.NewRequest("POST", tc.path, bytes.NewReader(raw))
			if tc.name != "remote" {
				req.RemoteAddr = "[::ffff:127.0.0.1]:3333"
			}
			if tc.name != "token" {
				req.Header.Set("Authorization", "Bearer fixture")
			}
			w := httptest.NewRecorder()
			if !p.HandleHTTP(w, req) || w.Code != tc.status || w.Code == 200 && !strings.Contains(w.Body.String(), channel) {
				t.Fatalf("%d: %s", w.Code, w.Body)
			}
		})
	}
}
func TestRuntimeScopes(t *testing.T) {
	agent := "octogee-alice-proj-demo-coach"
	channel, root := strings.Repeat("a", 26), strings.Repeat("b", 26)
	session := "agent:" + agent + ":mattermost:group:" + channel
	a := &ActivityConversation{GatewayID: "gw", OwnerUID: "uid", ChannelID: channel, ExpectedAgentID: agent, SessionKey: session}
	out := RedeemedOpenClawWS{ExpectedAgentID: agent, GatewayID: "gw", ActivityConversation: a, VoiceGrant: strings.Repeat("a", 43), VoiceGrantExpiresAt: time.Now().Add(time.Minute).UnixMilli(), VoiceConversation: &VoiceConversationTicket{OwnerUID: "uid", WorkspaceSlug: "alice", ChannelID: channel, ThreadRootPostID: root, SessionKey: session}}
	if !out.validScopes("voice-ws") {
		t.Fatal("voice rejected")
	}
	out.VoiceConversation.WorkspaceSlug = "bob"
	if out.validScopes("voice-ws") {
		t.Fatal("mismatched voice scope")
	}
	a.SessionKey = "agent:" + agent + ":mattermost:direct:" + channel + ":thread:" + root
	if out.validScopes("openclaw-ws") {
		t.Fatal("missing thread")
	}
	a.ThreadRootPostID = root
	if !out.validScopes("openclaw-ws") {
		t.Fatal("thread rejected")
	}
}

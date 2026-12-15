package publicroutes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

type ticketRecordingStore struct {
	*fakePublicStore
	created []platformstate.GatewayTicket
}

func (s *ticketRecordingStore) CreateGatewayTicket(_ context.Context, t platformstate.GatewayTicket) error {
	s.created = append(s.created, t)
	return nil
}

type activityScopeCall struct{ uid, channelID, threadRootPostID string }

type openClawTicketFixture struct {
	store  *ticketRecordingStore
	scope  map[string]any
	calls  []activityScopeCall
	server http.Handler
}

func newOpenClawTicketFixture() *openClawTicketFixture {
	f := &openClawTicketFixture{store: &ticketRecordingStore{fakePublicStore: newFakePublicStore()}}
	f.server = NewOpenClawTicketHandler(MattermostProxyDeps{
		Store:        f.store,
		APIPublicURL: "https://chat-proxy.test.example.com",
		VerifyToken: func(_ context.Context, token string) (middleware.AuthUser, error) {
			uid, ok := strings.CutPrefix(token, "token-")
			if !ok {
				return middleware.AuthUser{}, errors.New("unknown bearer")
			}
			return middleware.AuthUser{UID: uid}, nil
		},
		ActivityScope: func(_ context.Context, uid, channelID, root string) (map[string]any, error) {
			f.calls = append(f.calls, activityScopeCall{uid, channelID, root})
			if f.scope == nil {
				return map[string]any{}, nil
			}
			out := map[string]any{}
			for k, v := range f.scope {
				out[k] = v
			}
			return out, nil
		},
	})
	return f
}

func (f *openClawTicketFixture) post(t *testing.T, bearer, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(http.MethodPost, "/ticket", nil)
	} else {
		req = httptest.NewRequest(http.MethodPost, "/ticket", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	f.server.ServeHTTP(rec, req)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func TestOpenClawTicketRequiresAVerifiedCaller(t *testing.T) {
	for name, bearer := range map[string]string{"no bearer": "", "bearer the identity provider rejects": "not-a-real-token"} {
		f := newOpenClawTicketFixture()
		if rec, _ := f.post(t, bearer, ""); rec.Code != http.StatusUnauthorized || len(f.store.created) != 0 {
			t.Fatalf("%s = %d with %d tickets, want 401 and none", name, rec.Code, len(f.store.created))
		}
	}
}

func TestOpenClawTicketIsAShortLivedTicketForTheCallersOwnGateway(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mirror  string
		gateway string
	}{
		{"caller on a gateway", "gw-walter", "gw-walter"},
		{"caller with no platform record", "", ""},
		{"caller whose mirror is not a gateway id", "../gw", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOpenClawTicketFixture()
			if tc.mirror != "" {
				f.store.users["caller-uid"] = &platformstate.PlatformUserRecord{UID: "caller-uid", Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: tc.mirror}}
			}
			before := time.Now().UnixMilli()
			rec, body := f.post(t, "token-caller-uid", "")
			after := time.Now().UnixMilli()
			if rec.Code != http.StatusOK || body["gatewayId"] != tc.gateway || body["proxyUrl"] != "https://chat-proxy.test.example.com" || len(f.store.created) != 1 {
				t.Fatalf("ticket = %d %v with %d stored", rec.Code, body, len(f.store.created))
			}
			stored := f.store.created[0]
			if stored.TicketID != body["wsTicket"] || stored.UID != "caller-uid" || stored.GatewayID != tc.gateway || stored.Grant["purpose"] != "openclaw-ws" ||
				stored.ExpiresAt < before+29_000 || stored.ExpiresAt > after+31_000 {
				t.Fatalf("stored ticket %+v", stored)
			}
			if len(f.calls) != 0 {
				t.Fatalf("a ticket without a channel resolved an activity scope: %+v", f.calls)
			}
		})
	}

	f := newOpenClawTicketFixture()
	_, first := f.post(t, "token-caller-uid", "")
	_, second := f.post(t, "token-caller-uid", "")
	if first["wsTicket"] == "" || first["wsTicket"] == second["wsTicket"] {
		t.Fatalf("tickets %v and %v are not distinct", first["wsTicket"], second["wsTicket"])
	}
}

func TestOpenClawActivityTicketCarriesOnlyTheServerDerivedScope(t *testing.T) {
	channel, root := strings.Repeat("c", 26), strings.Repeat("r", 26)
	sessionKey := "agent:octogee-alice-proj-web:mattermost:group:" + channel
	scope := map[string]any{"gatewayId": "shared-123456789abc", "ownerUid": "owner", "channelId": channel, "threadRootPostId": root, "expectedAgentId": "octogee-alice-proj-web", "sessionKey": sessionKey}

	for _, tc := range []struct {
		name string
		body string
		call activityScopeCall
	}{
		{"selected thread", `{"channelId":"` + channel + `","threadRootPostId":"` + root + `"}`, activityScopeCall{"member", channel, root}},
		{"channel without a thread", `{"channelId":"` + channel + `"}`, activityScopeCall{"member", channel, ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOpenClawTicketFixture()
			f.scope = scope
			rec, body := f.post(t, "token-member", tc.body)
			if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" || body["gatewayId"] != "shared-123456789abc" || body["sessionKey"] != sessionKey {
				t.Fatalf("activity ticket = %d %v %q", rec.Code, body, rec.Header().Get("Cache-Control"))
			}
			if !reflect.DeepEqual(f.calls, []activityScopeCall{tc.call}) || len(f.store.created) != 1 {
				t.Fatalf("scope calls %+v tickets %d", f.calls, len(f.store.created))
			}
			stored := f.store.created[0]
			wantPayload := map[string]any{"ownerUid": "owner", "channelId": channel, "threadRootPostId": root, "expectedAgentId": "octogee-alice-proj-web", "sessionKey": sessionKey}
			if stored.UID != "member" || stored.GatewayID != "shared-123456789abc" || stored.Grant["purpose"] != "openclaw-ws" || !reflect.DeepEqual(stored.Grant["payload"], wantPayload) {
				t.Fatalf("stored ticket %+v", stored)
			}
		})
	}
}

func TestOpenClawActivityTicketRefusesClientAssignedOrUnauthorizedScope(t *testing.T) {
	channel := strings.Repeat("c", 26)
	for _, tc := range []struct {
		name     string
		body     string
		scope    map[string]any
		status   int
		resolved bool
	}{
		{"malformed channel", `{"channelId":"bad"}`, nil, http.StatusBadRequest, false},
		{"malformed thread root", `{"channelId":"` + channel + `","threadRootPostId":"bad"}`, nil, http.StatusBadRequest, false},
		{"non-string thread root", `{"channelId":"` + channel + `","threadRootPostId":7}`, nil, http.StatusBadRequest, false},
		{"client-assigned agent", `{"channelId":"` + channel + `","expectedAgentId":"other"}`, nil, http.StatusBadRequest, false},
		{"client-assigned session", `{"channelId":"` + channel + `","sessionKey":"forged"}`, nil, http.StatusBadRequest, false},
		{"client-assigned gateway", `{"channelId":"` + channel + `","gatewayId":"foreign"}`, nil, http.StatusBadRequest, false},
		{"malformed JSON", `{"channelId":`, nil, http.StatusBadRequest, false},
		{"removed member", `{"channelId":"` + channel + `"}`, map[string]any{}, http.StatusForbidden, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOpenClawTicketFixture()
			f.scope = tc.scope
			rec, _ := f.post(t, "token-member", tc.body)
			if rec.Code != tc.status || len(f.store.created) != 0 || (len(f.calls) > 0) != tc.resolved {
				t.Fatalf("= %d with %d tickets and %d scope calls, want %d with none", rec.Code, len(f.store.created), len(f.calls), tc.status)
			}
		})
	}
}

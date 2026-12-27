package voice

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
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/publicroutes"
)

type failingFlagProvider struct{}

func (failingFlagProvider) Evaluate(context.Context, publicroutes.FeatureSubject, []publicroutes.FeatureFlagKey) (map[publicroutes.FeatureFlagKey]bool, error) {
	return nil, errors.New("flag service down")
}

type countingVoiceStore struct {
	*fakeVoiceTicketStore
	created []platformstate.GatewayTicket
	refuse  error
}

func (s *countingVoiceStore) CreateGatewayTicket(ctx context.Context, t platformstate.GatewayTicket) error {
	if s.refuse != nil {
		return s.refuse
	}
	s.created = append(s.created, t)
	return s.fakeVoiceTicketStore.CreateGatewayTicket(ctx, t)
}

type voiceResolveCall struct{ uid, channelID, threadRootPostID string }

type voiceRouteFixture struct {
	store    *countingVoiceStore
	policy   *publicroutes.FeaturePolicy
	scope    *VoiceChannelScope
	resolved []voiceResolveCall
	limiter  *middleware.RateLimiter
}

var (
	voiceChannel = strings.Repeat("c", 26)
	voiceRoot    = strings.Repeat("r", 26)
)

func newVoiceRouteFixture() *voiceRouteFixture {
	return &voiceRouteFixture{
		store:  &countingVoiceStore{fakeVoiceTicketStore: newFakeVoiceTicketStore()},
		policy: publicroutes.NewFeaturePolicy(publicroutes.NewStaticFeatureFlagProvider([]publicroutes.FeatureFlagKey{flagVoiceTalk}), time.Second, nil),
		scope: &VoiceChannelScope{GatewayID: "gw-workspace", WorkspaceSlug: "workspace", OwnerUID: "uid-owner", ChannelID: voiceChannel, ThreadRootPostID: voiceRoot,
			SessionKey: "agent:octogee-workspace-coach:mattermost:channel:" + voiceChannel},
	}
}

func (f *voiceRouteFixture) handler() http.Handler {
	resolve := func(_ context.Context, uid, channelID, root string) (*VoiceChannelScope, error) {
		f.resolved = append(f.resolved, voiceResolveCall{uid, channelID, root})
		return f.scope, nil
	}
	return NewPublicVoiceHandler(VoiceRoutesDeps{
		Store:         f.store,
		FeaturePolicy: f.policy,
		APIPublicURL:  "https://api-test.example.com",
		TicketLimiter: f.limiter,
		VerifyToken: func(_ context.Context, token string) (middleware.AuthUser, error) {
			switch token {
			case "parent":
				return middleware.AuthUser{UID: "uid-parent", WorkspaceSlug: "mom"}, nil
			case "admin":
				return middleware.AuthUser{UID: "uid-admin", IsAdmin: true}, nil
			}
			return middleware.AuthUser{}, errors.New("unknown bearer")
		},
		ResolveConversation: resolve,
		ResolveChannel: func(ctx context.Context, uid, channelID string) (*VoiceChannelScope, error) {
			return resolve(ctx, uid, channelID, "")
		},
	})
}

func (f *voiceRouteFixture) do(t *testing.T, bearer, method, target, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, target, nil)
	} else {
		req = httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	rec := httptest.NewRecorder()
	f.handler().ServeHTTP(rec, req)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func TestVoiceTicketMintsOnlyTheServerVerifiedConversation(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		call voiceResolveCall
	}{
		{"selected thread", `{"channelId":"` + voiceChannel + `","threadRootPostId":"` + voiceRoot + `"}`, voiceResolveCall{"uid-parent", voiceChannel, voiceRoot}},
		{"channel voice with the archive thread chosen by the server", `{"channelId":"` + voiceChannel + `"}`, voiceResolveCall{"uid-parent", voiceChannel, ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVoiceRouteFixture()
			rec, body := f.do(t, "parent", http.MethodPost, "/ticket", tc.body)
			if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" || len(f.store.created) != 1 {
				t.Fatalf("ticket = %d %v with %d stored", rec.Code, body, len(f.store.created))
			}
			wantBody := map[string]any{"wsTicket": f.store.created[0].TicketID, "proxyUrl": "https://api-test.example.com", "gatewayId": "gw-workspace", "threadRootPostId": voiceRoot}
			if !reflect.DeepEqual(body, wantBody) || !reflect.DeepEqual(f.resolved, []voiceResolveCall{tc.call}) {
				t.Fatalf("body %v resolved %+v", body, f.resolved)
			}
			stored := f.store.created[0]
			wantPayload := map[string]any{"workspaceSlug": "workspace", "ownerUid": "uid-owner", "channelId": voiceChannel, "threadRootPostId": voiceRoot, "sessionKey": "agent:octogee-workspace-coach:mattermost:channel:" + voiceChannel}
			if stored.UID != "uid-parent" || stored.GatewayID != "gw-workspace" || stored.Grant["purpose"] != "voice-ws" || !reflect.DeepEqual(stored.Grant["payload"], wantPayload) {
				t.Fatalf("stored ticket %+v", stored)
			}
		})
	}
}

func TestVoiceTicketRefusesClientAssignedOrUnauthorizedScope(t *testing.T) {
	for _, tc := range []struct {
		name     string
		body     string
		noScope  bool
		status   int
		errCode  string
		resolved bool
	}{
		{"empty body", `{}`, false, http.StatusBadRequest, "invalid_voice_conversation", false},
		{"malformed channel", `{"channelId":"bad"}`, false, http.StatusBadRequest, "invalid_voice_conversation", false},
		{"malformed thread root", `{"channelId":"` + voiceChannel + `","threadRootPostId":"bad"}`, false, http.StatusBadRequest, "invalid_voice_conversation", false},
		{"client-assigned gateway", `{"channelId":"` + voiceChannel + `","threadRootPostId":"` + voiceRoot + `","gatewayId":"foreign"}`, false, http.StatusBadRequest, "invalid_voice_conversation", false},
		{"client-assigned session", `{"channelId":"` + voiceChannel + `","threadRootPostId":"` + voiceRoot + `","sessionKey":"forged"}`, false, http.StatusBadRequest, "invalid_voice_conversation", false},
		{"conversation the caller cannot reach", `{"channelId":"` + voiceChannel + `","threadRootPostId":"` + voiceRoot + `"}`, true, http.StatusForbidden, "voice_conversation_forbidden", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVoiceRouteFixture()
			if tc.noScope {
				f.scope = nil
			}
			rec, body := f.do(t, "parent", http.MethodPost, "/ticket", tc.body)
			if rec.Code != tc.status || body["error"] != tc.errCode || len(f.store.created) != 0 || (len(f.resolved) > 0) != tc.resolved {
				t.Fatalf("= %d %v with %d tickets and %d resolves", rec.Code, body, len(f.store.created), len(f.resolved))
			}
		})
	}
}

func TestVoiceRoutesFollowTheReleaseFlag(t *testing.T) {
	body := `{"channelId":"` + voiceChannel + `","threadRootPostId":"` + voiceRoot + `"}`
	for _, tc := range []struct {
		name    string
		policy  func() *publicroutes.FeaturePolicy
		bearer  string
		status  int
		errCode string
	}{
		{"flag disabled", func() *publicroutes.FeaturePolicy {
			return publicroutes.NewFeaturePolicy(publicroutes.NewStaticFeatureFlagProvider(nil), time.Second, nil)
		}, "parent", http.StatusForbidden, "voice_talk_disabled"},
		{"flag evaluation unavailable", func() *publicroutes.FeaturePolicy {
			return publicroutes.NewFeaturePolicy(failingFlagProvider{}, time.Second, nil)
		}, "parent", http.StatusServiceUnavailable, "feature_evaluation_unavailable"},
		{"no policy wired", func() *publicroutes.FeaturePolicy { return nil }, "parent", http.StatusForbidden, "voice_talk_disabled"},
		{"admin bypass with the flag disabled", func() *publicroutes.FeaturePolicy {
			return publicroutes.NewFeaturePolicy(publicroutes.NewStaticFeatureFlagProvider(nil), time.Second, nil)
		}, "admin", http.StatusOK, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, route := range []struct{ method, target, body string }{
				{http.MethodPost, "/ticket", body},
				{http.MethodGet, "/context/" + voiceChannel, ""},
			} {
				f := newVoiceRouteFixture()
				f.policy = tc.policy()
				rec, out := f.do(t, tc.bearer, route.method, route.target, route.body)
				if rec.Code != tc.status || tc.errCode != "" && (out["error"] != tc.errCode || len(f.resolved) != 0 || len(f.store.created) != 0) {
					t.Fatalf("%s %s = %d %v with %d resolves and %d tickets", route.method, route.target, rec.Code, out, len(f.resolved), len(f.store.created))
				}
			}
			for _, target := range []string{"/voices", "/preview"} {
				if tc.errCode == "" {
					continue
				}
				f := newVoiceRouteFixture()
				f.policy = tc.policy()
				method := http.MethodGet
				if target == "/preview" {
					method = http.MethodPost
				}
				if rec, out := f.do(t, tc.bearer, method, target, `{"voice":""}`); rec.Code != tc.status || out["error"] != tc.errCode {
					t.Fatalf("%s = %d %v", target, rec.Code, out)
				}
			}
		})
	}
}

func TestVoiceTicketMapsCapsAndQuotasTo429(t *testing.T) {
	body := `{"channelId":"` + voiceChannel + `","threadRootPostId":"` + voiceRoot + `"}`
	for _, tc := range []struct {
		name       string
		refuse     error
		retryAfter string
	}{
		{"live ticket cap", errLimit, ""},
		{"hourly quota", errQuota, "300"},
	} {
		f := newVoiceRouteFixture()
		f.store.refuse = tc.refuse
		rec, _ := f.do(t, "parent", http.MethodPost, "/ticket", body)
		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != tc.retryAfter {
			t.Fatalf("%s = %d Retry-After %q", tc.name, rec.Code, rec.Header().Get("Retry-After"))
		}
	}
}

func TestVoiceTicketBoundsStartupRequestsBeforeResolvingConversations(t *testing.T) {
	f := newVoiceRouteFixture()
	f.limiter = middleware.NewRateLimiter(20, time.Minute, nil, nil)
	body := `{"channelId":"` + voiceChannel + `"}`
	for i := range 20 {
		if rec, out := f.do(t, "parent", http.MethodPost, "/ticket", body); rec.Code != http.StatusOK {
			t.Fatalf("request %d = %d %v", i+1, rec.Code, out)
		}
	}
	if rec, _ := f.do(t, "parent", http.MethodPost, "/ticket", body); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("request 21 = %d, want 429", rec.Code)
	}
	if len(f.resolved) != 20 || len(f.store.created) != 20 {
		t.Fatalf("resolved %d minted %d, want 20 each", len(f.resolved), len(f.store.created))
	}
}

func TestVoiceContextReturnsOnlyTheServingGatewayWithoutMinting(t *testing.T) {
	f := newVoiceRouteFixture()
	f.scope = &VoiceChannelScope{ChannelID: voiceChannel, GatewayID: "gw-project-owner", WorkspaceSlug: "hidden", SessionKey: "hidden"}
	rec, body := f.do(t, "parent", http.MethodGet, "/context/"+voiceChannel, "")
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" || !reflect.DeepEqual(body, map[string]any{"channelId": voiceChannel, "gatewayId": "gw-project-owner"}) {
		t.Fatalf("context = %d %v", rec.Code, body)
	}
	if !reflect.DeepEqual(f.resolved, []voiceResolveCall{{"uid-parent", voiceChannel, ""}}) || len(f.store.created) != 0 {
		t.Fatalf("resolved %+v minted %d", f.resolved, len(f.store.created))
	}
	f.scope = nil
	if rec, _ := f.do(t, "parent", http.MethodGet, "/context/"+voiceChannel, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("context without membership = %d, want 403", rec.Code)
	}
}

func TestVoicePreviewValidatesTheVoiceAndBoundsTheName(t *testing.T) {
	var names []string
	h := NewPublicVoiceHandler(VoiceRoutesDeps{
		FeaturePolicy: newVoiceRouteFixture().policy,
		Catalog:       recordingCatalog{names: &names},
		VerifyToken: func(context.Context, string) (middleware.AuthUser, error) {
			return middleware.AuthUser{UID: "uid-parent"}, nil
		},
	})
	preview := func(body string) int {
		req := httptest.NewRequest(http.MethodPost, "/preview", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer parent")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := preview(`{"voice":"<script>"}`); code != http.StatusBadRequest || len(names) != 0 {
		t.Fatalf("malformed voice = %d after %d previews, want 400 and none", code, len(names))
	}
	if code := preview(`{"voice":"","name":"` + strings.Repeat("x", 200) + `"}`); code != http.StatusOK || len(names) != 1 || len(names[0]) != 60 {
		t.Fatalf("preview = %d names %q", code, names)
	}
}

type recordingCatalog struct{ names *[]string }

func (c recordingCatalog) List(context.Context) (TalkVoiceCatalog, error) {
	return TalkVoiceCatalog{}, nil
}

func (c recordingCatalog) Preview(_ context.Context, _ string, name string) ([]byte, error) {
	*c.names = append(*c.names, name)
	return []byte("RIFFfake"), nil
}

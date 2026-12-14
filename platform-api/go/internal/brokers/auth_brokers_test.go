package brokers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

func userBrokerStore(users ...platformstate.PlatformUserRecord) *mockBrokerAllStore {
	store := &mockBrokerAllStore{users: map[string]*platformstate.PlatformUserRecord{}, ws: map[string]*platformstate.WorkspaceRecord{}}
	for i := range users {
		store.users[users[i].UID] = &users[i]
	}
	return store
}

func userBrokerCall(h http.Handler, uid string) *httptest.ResponseRecorder {
	ctx := middleware.WithBoundTenant(context.Background(), middleware.BoundTenant{Kind: "gateway", GatewayID: "gw1", PodName: "octogee-gateway-gw1-aa", PodUID: "p1"})
	ctx = middleware.WithAuthUser(ctx, middleware.AuthUser{UID: uid})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/authorize", strings.NewReader(`{}`)).WithContext(ctx))
	return rec
}

func userBrokers(store *mockBrokerAllStore) map[string]http.Handler {
	deps := AuthBrokersDeps{Store: store}
	return map[string]http.Handler{
		"workspace-git":           NewWorkspaceGitAuthorizationBrokerHandler(deps),
		"automations":             NewAutomationAuthorizationBrokerHandler(deps),
		"channel-agent-readiness": NewChannelReadinessAuthorizationBrokerHandler(deps),
		"agent-imports":           NewAgentImportBrokerHandler(AgentImportDeps{Store: store}),
	}
}

func TestUserBrokersLimitEachGatewayUserPerMinute(t *testing.T) {
	limits := map[string]int{"workspace-git": 360, "automations": 240, "channel-agent-readiness": 360, "agent-imports": 360}
	for name, h := range userBrokers(userBrokerStore(platformstate.PlatformUserRecord{UID: "u1"}, platformstate.PlatformUserRecord{UID: "u2"})) {
		t.Run(name, func(t *testing.T) {
			for attempt := 1; attempt <= limits[name]; attempt++ {
				if got := userBrokerCall(h, "u1"); got.Code == http.StatusTooManyRequests {
					t.Fatalf("attempt %d was refused: %s", attempt, got.Body.String())
				}
			}
			if got := userBrokerCall(h, "u1"); got.Code != http.StatusTooManyRequests || strings.TrimSpace(got.Body.String()) != `{"error":"rate_limited"}` {
				t.Errorf("attempt %d: status = %d body = %s, want the per-user limit", limits[name]+1, got.Code, got.Body.String())
			}
			if got := userBrokerCall(h, "u2"); got.Code == http.StatusTooManyRequests {
				t.Errorf("another user on the gateway was refused: %s", got.Body.String())
			}
		})
	}
}

func TestWorkspaceGitAndChannelReadinessRequireAnActiveAccount(t *testing.T) {
	suspended := platformstate.PlatformUserRecord{UID: "u1", AccountLifecycle: &platformstate.AccountLifecycle{Status: "suspended"}}
	handlers := userBrokers(userBrokerStore(suspended))
	for _, name := range []string{"workspace-git", "channel-agent-readiness"} {
		for _, uid := range []string{"u1", "unknown"} {
			got := userBrokerCall(handlers[name], uid)
			if got.Code != http.StatusForbidden || strings.TrimSpace(got.Body.String()) != `{"error":"Account is not active"}` {
				t.Errorf("%s for %s: status = %d body = %s, want the inactive account refusal", name, uid, got.Code, got.Body.String())
			}
		}
	}
}

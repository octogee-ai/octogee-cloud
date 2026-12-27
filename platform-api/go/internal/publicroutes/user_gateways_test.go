package publicroutes

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

func TestOpenClawTicketMintIsLimitedPerUserAndGateway(t *testing.T) {
	h := NewUserGatewaysHandler(UserGatewaysDeps{
		Store:       newFakePublicStore(),
		VerifyToken: testVerifier(map[string]middleware.AuthUser{"tok-u1": {UID: "u1"}, "tok-u2": {UID: "u2"}}),
		Now:         func() time.Time { return time.UnixMilli(1_700_000_000_000) },
	})
	mint := func(token, gatewayID string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/gateways/"+gatewayID+"/openclaw-ticket", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	for attempt := 0; attempt < 6; attempt++ {
		if got := mint("tok-u1", "gw-a").Code; got != http.StatusNotFound {
			t.Fatalf("attempt %d: status = %d, want %d", attempt+1, got, http.StatusNotFound)
		}
	}
	limited := mint("tok-u1", "gw-a")
	if limited.Code != http.StatusTooManyRequests || strings.TrimSpace(limited.Body.String()) != `{"error":"ticket-rate-limited","retryable":true}` {
		t.Errorf("attempt 7: status = %d body = %s, want the ticket limit", limited.Code, limited.Body.String())
	}
	if got := mint("tok-u1", "gw-b").Code; got != http.StatusNotFound {
		t.Errorf("same user, another gateway: status = %d, want %d", got, http.StatusNotFound)
	}
	if got := mint("tok-u2", "gw-a").Code; got != http.StatusNotFound {
		t.Errorf("another user, same gateway: status = %d, want %d", got, http.StatusNotFound)
	}
}

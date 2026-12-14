package mobilegateway

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

type anyEnrollmentBroker struct{}

func (anyEnrollmentBroker) Call(_ context.Context, _, id string, _ map[string]any) (*Binding, error) {
	return &Binding{ID: id, UID: "owner", GatewayID: "walter", State: "pending"}, nil
}

func TestMobileSocketCountsCandidatesPerClientBehindTheRouter(t *testing.T) {
	env := map[string]string{"GATEWAY_CLASS": "isolated", "OPENCLAW_CONTROL_IDENTITY": "per-user", "API_PUBLIC_URL": "https://api.example.test"}
	router := ws.NewUpgradeRouter()
	AttachSocket(router, SocketOptions{GatewayID: "walter", Getenv: func(k string) string { return env[k] }, Broker: anyEnrollmentBroker{}, TrustHops: 1})
	upgrade := func(client string, enrollment int) *httptest.ResponseRecorder {
		id := fmt.Sprintf("2b7d671e-180d-4dab-a486-%012d", enrollment)
		r := httptest.NewRequest(http.MethodGet, "/openclaw/mobile/"+id, nil)
		r.RequestURI = "/api/g/walter/openclaw/mobile/" + id
		r.RemoteAddr = "10.0.0.2:4000"
		r.Header.Set("X-Forwarded-For", client)
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Upgrade", "websocket")
		r.Header.Set("Sec-WebSocket-Version", "13")
		r.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
		rec := httptest.NewRecorder()
		router.Dispatch(rec, r)
		return rec
	}
	for i := 0; i < 12; i++ {
		upgrade("203.0.113.1", i)
	}
	if rec := upgrade("203.0.113.1", 12); rec.Header().Get("x-octogee-ws-error") != "MOBILE_LIMITED" {
		t.Fatalf("thirteenth candidate from one client: %d %q", rec.Code, rec.Header().Get("x-octogee-ws-error"))
	}
	if rec := upgrade("198.51.100.7", 13); rec.Header().Get("x-octogee-ws-error") == "MOBILE_LIMITED" {
		t.Fatal("another client behind the same router was limited")
	}
}

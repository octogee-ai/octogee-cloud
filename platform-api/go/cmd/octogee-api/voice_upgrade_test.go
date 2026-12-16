package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/voice"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/ws"
)

func voiceUpgradeServer(t *testing.T, bound *middleware.BoundTenant) *httptest.Server {
	t.Helper()
	noProvider := func(context.Context, string, http.Header) (*ws.Conn, error) {
		return nil, errors.New("no provider in tests")
	}
	mux := &wsUpgradeMux{
		next: http.NotFoundHandler(),
		voiceRelay: voice.NewVoiceRelayUpgradeHandler(voice.VoiceRelayUpgradeDeps{
			Config:    &voice.VoiceRelayConfig{},
			Authorize: authorizeVoiceUpgrade,
			STTDeps:   voice.STTSessionDeps{WSDial: noProvider},
		}),
		openAILive: voice.NewOpenAILiveUpgradeHandler(voice.OpenAILiveDeps{
			APIKey:    "fixture",
			Authorize: authorizeVoiceUpgrade,
			WSDial:    noProvider,
		}),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if bound != nil {
			r = r.WithContext(middleware.WithBoundTenant(r.Context(), *bound))
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func voiceUpgradeStatus(t *testing.T, srv *httptest.Server, path string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	return res.StatusCode
}

func TestVoiceUpgradeRefusesTicketWithoutBoundGateway(t *testing.T) {
	srv := voiceUpgradeServer(t, nil)
	for _, path := range []string{
		"/internal/voice/stt?ticket=fixture-ticket",
		"/internal/voice/stt?gatewayId=gw-1&ticket=fixture-ticket",
		"/internal/voice/openai/live?gatewayId=gw-1&ticket=fixture-ticket",
	} {
		if got := voiceUpgradeStatus(t, srv, path); got != http.StatusForbidden {
			t.Errorf("%s: status = %d, want %d", path, got, http.StatusForbidden)
		}
	}
}

func TestVoiceUpgradeDoesNotServeAPIRelayPath(t *testing.T) {
	bound := &middleware.BoundTenant{Kind: "gateway", GatewayID: "gw-1"}
	for name, srv := range map[string]*httptest.Server{"bound gateway": voiceUpgradeServer(t, bound), "ticket": voiceUpgradeServer(t, nil)} {
		if got := voiceUpgradeStatus(t, srv, "/api/voice/relay?gatewayId=gw-1&ticket=fixture-ticket"); got != http.StatusNotFound {
			t.Errorf("%s: status = %d, want %d", name, got, http.StatusNotFound)
		}
	}
}

func TestVoiceUpgradeAcceptsOnlyTheBoundGateway(t *testing.T) {
	srv := voiceUpgradeServer(t, &middleware.BoundTenant{Kind: "gateway", GatewayID: "gw-1"})
	for _, tc := range []struct {
		path string
		want int
	}{
		{"/internal/voice/stt", http.StatusSwitchingProtocols},
		{"/internal/voice/stt?gatewayId=gw-1", http.StatusSwitchingProtocols},
		{"/internal/voice/stt?gatewayId=gw-2", http.StatusForbidden},
		{"/internal/voice/openai/live?gatewayId=gw-2", http.StatusForbidden},
	} {
		if got := voiceUpgradeStatus(t, srv, tc.path); got != tc.want {
			t.Errorf("%s: status = %d, want %d", tc.path, got, tc.want)
		}
	}
}

func TestVoiceUpgradeRefusesTenantThatIsNotAGateway(t *testing.T) {
	srv := voiceUpgradeServer(t, &middleware.BoundTenant{Kind: "platform", GatewayID: "gw-1"})
	if got := voiceUpgradeStatus(t, srv, "/internal/voice/stt?gatewayId=gw-1"); got != http.StatusForbidden {
		t.Errorf("status = %d, want %d", got, http.StatusForbidden)
	}
}

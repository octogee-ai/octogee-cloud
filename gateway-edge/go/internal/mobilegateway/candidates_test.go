package mobilegateway

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

type holdingBroker struct {
	mu      sync.Mutex
	holding map[string]bool
	arrived chan struct{}
	release chan struct{}
}

func (b *holdingBroker) Call(_ context.Context, _, id string, _ map[string]any) (*Binding, error) {
	b.mu.Lock()
	hold := b.holding[id]
	b.mu.Unlock()
	if hold {
		b.arrived <- struct{}{}
		<-b.release
	}
	return &Binding{ID: id, UID: "owner", GatewayID: "walter", State: "pending"}, nil
}

func candidateRouter(t *testing.T, broker Broker) func(client string, enrollment int) *httptest.ResponseRecorder {
	env := map[string]string{"GATEWAY_CLASS": "isolated", "OPENCLAW_CONTROL_IDENTITY": "per-user", "API_PUBLIC_URL": "https://api.example.test"}
	router := ws.NewUpgradeRouter()
	AttachSocket(router, SocketOptions{GatewayID: "walter", Getenv: func(k string) string { return env[k] }, Broker: broker, TrustHops: 1})
	return func(client string, enrollment int) *httptest.ResponseRecorder {
		id := candidateID(enrollment)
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
}

func candidateID(enrollment int) string {
	return fmt.Sprintf("2b7d671e-180d-4dab-a486-%012d", enrollment)
}

func TestMobileSocketCountsCandidatesPerClientBehindTheRouter(t *testing.T) {
	broker := &holdingBroker{holding: map[string]bool{}, arrived: make(chan struct{}), release: make(chan struct{})}
	for i := 0; i < 12; i++ {
		broker.holding[candidateID(i)] = true
	}
	upgrade := candidateRouter(t, broker)
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) { defer wg.Done(); upgrade("203.0.113.1", i) }(i)
		<-broker.arrived
	}
	defer wg.Wait()
	defer close(broker.release)
	if rec := upgrade("203.0.113.1", 12); rec.Header().Get("x-octogee-ws-error") != "MOBILE_LIMITED" {
		t.Fatalf("thirteenth candidate from one client: %d %q", rec.Code, rec.Header().Get("x-octogee-ws-error"))
	}
	if rec := upgrade("198.51.100.7", 13); rec.Header().Get("x-octogee-ws-error") == "MOBILE_LIMITED" {
		t.Fatal("another client behind the same router was limited")
	}
}

func TestMobileSocketReleasesTheSlotOfAnUpgradeThatFails(t *testing.T) {
	upgrade := candidateRouter(t, &holdingBroker{})
	for i := 0; i < 6; i++ {
		if rec := upgrade("203.0.113.1", 1); rec.Header().Get("x-octogee-ws-error") != "" {
			t.Fatalf("failed upgrade %d refused with %q", i, rec.Header().Get("x-octogee-ws-error"))
		}
	}
	if rec := upgrade("203.0.113.1", 1); rec.Header().Get("x-octogee-ws-error") == "MOBILE_LIMITED" {
		t.Fatal("six failed upgrades held the enrollment's whole cap")
	}
}

func TestMobileSocketAdmitsEstablishedSocketsFromOneAddressAcrossEnrollments(t *testing.T) {
	f := newPairingFixtureChecking(t, time.Minute)
	f.broker.mu.Lock()
	f.broker.anyEnrollment = true
	f.broker.mu.Unlock()
	for i := 0; i < 13; i++ {
		c, resp, err := f.open("/api/g/walter/openclaw/mobile/"+candidateID(i), nil)
		if err != nil {
			t.Fatalf("socket %d from one address refused: %v %v", i+1, err, resp.Header.Get("x-octogee-ws-error"))
		}
		defer c.Close()
		readFrame(t, c)
	}
}

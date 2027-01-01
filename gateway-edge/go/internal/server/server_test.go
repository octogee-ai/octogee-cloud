package server

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawcontrol"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	coreturncap "github.com/octogee-ai/octogee-cloud/core/go/turncap"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/metrics"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/mobilegateway"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/rollroster"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/turncap"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

func TestValidateRequiredEnv(t *testing.T) {
	if missing := ValidateRequiredEnv(func(string) string { return "" }, false); len(missing) != 0 {
		t.Fatalf("expected none in dev, got %v", missing)
	}
	if missing := ValidateRequiredEnv(func(string) string { return "" }, true); len(missing) != 1 || missing[0] != "GCP_PROJECT_ID" {
		t.Fatalf("expected GCP_PROJECT_ID missing, got %v", missing)
	}
	if missing := ValidateRequiredEnv(func(k string) string { return "proj-1" }, true); len(missing) != 0 {
		t.Fatalf("expected none when set, got %v", missing)
	}
}

func TestServerHealthMetricsAndRollRosterGate(t *testing.T) {
	var subMu sync.Mutex
	var pushDocs func([]rollroster.RosterEntry)
	sub := func(onDocs func([]rollroster.RosterEntry), onError func(error)) func() {
		subMu.Lock()
		pushDocs = onDocs
		subMu.Unlock()
		return func() {}
	}
	store := rollroster.NewStore(rollroster.StoreOptions{Subscribe: sub})
	envMap := map[string]string{
		"GATEWAY_ID":          "gw-1",
		"GATEWAY_REVISION_ID": "gw-1-rev-2",
		"PUBLIC_APP_ORIGINS":  "https://app.example.com",
	}
	srv, err := New(Config{
		Getenv:                func(k string) string { return envMap[k] },
		RosterStore:           store,
		DisableBackgroundBoot: true,
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	defer srv.Close()

	recH := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recH, httptest.NewRequest(http.MethodGet, "/health", nil))
	if recH.Code != http.StatusOK || !strings.Contains(recH.Body.String(), `"gateway-edge"`) {
		t.Fatalf("GET /health failed: %d %s", recH.Code, recH.Body.String())
	}
	if recH.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("expected security headers")
	}

	recHZ := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recHZ, httptest.NewRequest(http.MethodGet, "/api/g/gw-1/healthz", nil))
	if recHZ.Code != http.StatusOK || !strings.Contains(recHZ.Body.String(), `"ok"`) {
		t.Fatalf("GET /healthz via chatproxy failed: %d %s", recHZ.Code, recHZ.Body.String())
	}

	recGate := httptest.NewRecorder()
	reqGate := httptest.NewRequest(http.MethodGet, "/api/g/gw-1/computer/egress", nil)
	srv.Handler().ServeHTTP(recGate, reqGate)
	if recGate.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 while roster unloaded, got %d", recGate.Code)
	}

	subMu.Lock()
	fn := pushDocs
	subMu.Unlock()
	fn([]rollroster.RosterEntry{{UID: "uid-1", State: rollroster.StateServing, Epoch: 1}})
	recOpen := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recOpen, httptest.NewRequest(http.MethodGet, "/api/g/gw-1/computer/egress", nil))
	if recOpen.Code != http.StatusUnauthorized {
		t.Fatalf("expected the loaded roster to pass the request to sign-in, got %d %s", recOpen.Code, recOpen.Body.String())
	}

	recM := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recM, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if recM.Code != http.StatusOK || !strings.Contains(recM.Body.String(), "http_requests_total") {
		t.Fatalf("GET /metrics failed: %d %s", recM.Code, recM.Body.String())
	}
}

type stubIDProvider struct{}

func (stubIDProvider) VerifyBearer(_ context.Context, token string) (auth.VerifiedUser, error) {
	switch token {
	case "good-tok":
		return auth.VerifiedUser{UID: "uid-1"}, nil
	case "lookup-unavailable-tok":
		return auth.VerifiedUser{}, errors.New("user identity broker answered HTTP 503")
	}
	return auth.VerifiedUser{}, auth.ErrUserCredentialRejected
}

func (stubIDProvider) LoadUser(_ context.Context, uid string) (map[string]any, error) {
	return map[string]any{"uid": uid}, nil
}

func TestServerWSAndMountedVMRoutesOverPipe(t *testing.T) {
	envMap := map[string]string{
		"GATEWAY_ID":           "gw-vm-1",
		"GATEWAY_CLASS":        "isolated",
		"GATEWAY_RUNTIME_KIND": "gce-vm",
		"INTERNAL_SERVICE_KEY": "internal-secret-value-1234",
		"PUBLIC_APP_ORIGINS":   "https://app.example.com",
	}
	srv, err := New(Config{
		Getenv:                func(k string) string { return envMap[k] },
		IdentityProvider:      stubIDProvider{},
		DisableBackgroundBoot: true,
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	defer srv.Close()

	srv.WSRouter().Add(ws.Route{
		Match: func(p string) bool { return p == "/test/echo" },
		OnUpgrade: func(c *ws.Conn, _ *http.Request, _ string) {
			defer c.Terminate()
			op, msg, err := c.ReadMessage()
			if err == nil {
				_ = c.WriteMessage(op, msg)
			}
		},
	})

	ln := ws.NewPipeListener()
	defer ln.Close()
	httpSrv := &http.Server{Handler: srv.Handler()}
	go httpSrv.Serve(ln)
	defer httpSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	c, _, err := ws.Dial(ctx, "ws://pipe.local/api/g/gw-vm-1/test/echo", ws.DialOptions{DialContext: ln.DialContext})
	if err != nil {
		t.Fatalf("ws dial prefixed route: %v", err)
	}
	defer c.Terminate()
	_ = c.WriteText("ping")
	_, got, err := c.ReadMessage()
	if err != nil || string(got) != "ping" {
		t.Fatalf("unexpected ws echo: %q err=%v", string(got), err)
	}

	req := httptest.NewRequest(http.MethodPost, "/internal/computer/style", strings.NewReader(`{"style":"omarchy"}`))
	req.Header.Set(auth.GatewayInternalKeyHeader, "wrong")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for internal computer auth failure, got %d", rec.Code)
	}
}

func TestServerMountsWave2RoutesAndVoiceEndpoints(t *testing.T) {
	envMap := map[string]string{
		"GATEWAY_ID":                    "gw-wave2",
		"GATEWAY_CLASS":                 "isolated",
		"OPENCLAW_GATEWAY_TOKEN":        "gw-token-secret-value-1234",
		"INTERNAL_SERVICE_KEY":          "internal-secret-value-1234",
		"GATEWAY_AGENT_PROFILE_ENABLED": "true",
		"PUBLIC_APP_ORIGINS":            "https://app.example.com",
	}
	srv, err := New(Config{
		Getenv:                func(k string) string { return envMap[k] },
		IdentityProvider:      stubIDProvider{},
		DisableBackgroundBoot: true,
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	defer srv.Close()

	vReq := httptest.NewRequest(http.MethodPost, "/internal/openclaw/voice/v1/events", strings.NewReader(`{"schemaVersion":1,"agentId":"octogee-alice-coach","kind":"ready","ts":1}`))
	vReq.RemoteAddr = "127.0.0.1:4000"
	vReq.Header.Set("Authorization", "Bearer gw-token-secret-value-1234")
	vRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(vRec, vReq)
	if vRec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on voice event relay, got %d %s", vRec.Code, vRec.Body.String())
	}

	mReq := httptest.NewRequest(http.MethodPost, "/internal/openclaw/voice/v1/migration", strings.NewReader(`{"slug":"alice","operationId":"op-1","phase":"hold"}`))
	mReq.RemoteAddr = "127.0.0.1:4000"
	mReq.Header.Set("Authorization", "Bearer gw-token-secret-value-1234")
	mRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(mRec, mReq)
	if mRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on voice migration hold, got %d %s", mRec.Code, mRec.Body.String())
	}

	bareByosub := httptest.NewRequest(http.MethodPost, "/api/byosub/connect", strings.NewReader(`{}`))
	bareByosub.Header.Set("Authorization", "Bearer good-tok")
	bareRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(bareRec, bareByosub)
	if bareRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on bare /api/byosub/connect, got %d", bareRec.Code)
	}

	autoReq := httptest.NewRequest(http.MethodPost, "/api/g/gw-wave2/automations/rpc", strings.NewReader(`{}`))
	autoReq.Header.Set("Authorization", "Bearer good-tok")
	autoRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(autoRec, autoReq)
	if autoRec.Code != http.StatusBadGateway || !strings.Contains(autoRec.Body.String(), "automation_authorization_unavailable") {
		t.Fatalf("automations/rpc: %d %s", autoRec.Code, autoRec.Body.String())
	}
}

func TestChatModelWithConfiguredBroker(t *testing.T) {
	token := t.TempDir() + "/token"
	if err := os.WriteFile(token, []byte("sidecar"), 0600); err != nil {
		t.Fatal(err)
	}
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != auth.UserIdentityBrokerPath || r.Header.Get(auth.SidecarBrokerTokenHeader) != "sidecar" {
			t.Error("incorrect broker request")
			w.WriteHeader(403)
			return
		}
		if r.Header.Get("Authorization") != "Bearer good" {
			w.WriteHeader(401)
			return
		}
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		_, _ = w.Write([]byte(`{"uid":"user","authTime":1700000000,"user":{"status":"active"}}`))
	}))
	defer broker.Close()
	env := map[string]string{"OPENCLAW_RUNTIME_BROKER_URL": broker.URL, "GATEWAY_ID": "gw-1", "PUBLIC_APP_ORIGINS": "https://example.org", "OCTOGEE_SIDECAR_BROKER_TOKEN_PATH": token}
	srv, err := New(Config{Getenv: func(k string) string { return env[k] }, DisableBackgroundBoot: true})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	for bearer, want := range map[string]int{"bad": 401, "good": 400} {
		r := httptest.NewRequest("GET", "/api/g/gw-1/chat-model", nil)
		r.Header.Set("Authorization", "Bearer "+bearer)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, r)
		if rec.Code != want {
			t.Errorf("got %d %s, want %d", rec.Code, rec.Body, want)
		}
	}
}

func TestIsolatedFlushUsesCurrentFleetClaim(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/credential", []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	var state atomic.Value
	state.Store(`{"state":"unavailable","reason":"retiring","gatewayId":"lin-s-one"}`)
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			t.Error("expected broker POST")
			w.WriteHeader(400)
			return
		}
		var body map[string]any
		if json.NewDecoder(r.Body).Decode(&body) != nil || body["gatewayId"] != "lin-s-one" {
			t.Error("missing gateway binding")
			w.WriteHeader(400)
			return
		}
		switch r.URL.Path {
		case "/internal/fleet/builder-identity":
			io.WriteString(w, `{"identity":`+state.Load().(string)+`}`)
		case "/internal/fleet/uid-for-slug":
			io.WriteString(w, `{"uid":"owner"}`)
		case "/internal/fleet/user-snapshot":
			io.WriteString(w, `{"user":{"uid":"owner","slug":"lin","status":"complete","gatewayId":"lin-s-one","projects":[]}}`)
		case "/internal/fleet/assignment-roster":
			io.WriteString(w, `{"assignments":[{"uid":"owner","epoch":42,"state":"quiescing"}]}`)
		default:
			t.Errorf("unexpected broker path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer broker.Close()
	env := map[string]string{"GATEWAY_CLASS": "isolated", "GATEWAY_PROFILE": "isolated", "GATEWAY_ID": "lin-s-one", "GATEWAY_USER_SLUG": "stale", "CUSTOMERS_DIR": dir, "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": dir + "/credential", "OCTOGEE_API_SA_TOKEN_PATH": dir + "/unused", "FLEET_BROKER_URL": broker.URL, "INTERNAL_SERVICE_KEY": "fixture-internal", "PUBLIC_APP_ORIGINS": "https://example.org"}
	srv, err := New(Config{Getenv: func(k string) string { return env[k] }, DisableBackgroundBoot: true})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	flush := func(slug string, want int) {
		t.Helper()
		req := httptest.NewRequest("POST", "/internal/projects/flush", strings.NewReader(`{"slug":"`+slug+`"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(auth.GatewayInternalKeyHeader, "fixture-internal")
		out := httptest.NewRecorder()
		srv.Handler().ServeHTTP(out, req)
		if out.Code != want {
			t.Errorf("flush %s returned %d, want %d: %s", slug, out.Code, want, out.Body)
		}
	}
	flush("lin", 403)
	state.Store(`{"state":"claimed","gatewayId":"lin-s-one","builderSlug":"lin","ownerUid":"owner","leaseId":null,"generation":null}`)
	flush("lin", 200)
	flush("stale", 403)
	state.Store(`{"state":"claimed","gatewayId":"lin-s-other","builderSlug":"lin","ownerUid":"owner","leaseId":null,"generation":null}`)
	flush("lin", 403)
}

type stubControlBroker struct{}

func (stubControlBroker) Redeem(_ context.Context, _, _, gatewayID, revisionID string) (*openclawcontrol.RedemptionResponse, error) {
	return &openclawcontrol.RedemptionResponse{UID: "owner", GatewayID: gatewayID, WorkspaceSlug: "lin", RevisionID: revisionID, ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}, nil
}

func (stubControlBroker) Authorize(context.Context, string, string, string) (bool, error) {
	return true, nil
}

func TestIsolatedDashboardWritesFollowTheClaimedOwnersAssignment(t *testing.T) {
	credential := t.TempDir() + "/credential"
	if err := os.WriteFile(credential, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	var identity atomic.Value
	identity.Store(`{"state":"unavailable","reason":"retiring","gatewayId":"lin-s-one"}`)
	var identityReads atomic.Int32
	fleet := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/fleet/builder-identity" {
			t.Errorf("unexpected broker path %s", r.URL.Path)
			w.WriteHeader(404)
			return
		}
		identityReads.Add(1)
		io.WriteString(w, `{"identity":`+identity.Load().(string)+`}`)
	}))
	defer fleet.Close()

	openclaw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := ws.Accept(w, r, ws.AcceptOptions{})
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.WriteText(`{"type":"event","event":"connect.challenge","payload":{"nonce":"n1"}}`)
		for {
			_, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			var req struct {
				ID     string `json:"id"`
				Method string `json:"method"`
			}
			_ = json.Unmarshal(data, &req)
			payload := `{"accepted":true}`
			if req.Method == "connect" {
				payload = `{"type":"hello-ok","auth":{"role":"operator","scopes":["operator.admin"]},"features":{"methods":["chat.send"]}}`
			}
			_ = c.WriteText(`{"type":"res","id":"` + req.ID + `","ok":true,"payload":` + payload + `}`)
		}
	}))
	defer openclaw.Close()

	env := map[string]string{
		"GATEWAY_CLASS":                         "isolated",
		"GATEWAY_ID":                            "lin-s-one",
		"GATEWAY_REVISION_ID":                   "lin-s-one",
		"OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": credential,
		"FLEET_BROKER_URL":                      fleet.URL,
		"OPENCLAW_DASHBOARD_BRIDGE_ENABLED":     "true",
		"OPENCLAW_CONTROL_IDENTITY":             "per-user",
		"OPENCLAW_GATEWAY_TOKEN":                "gw-token-secret-value-1234",
		"OPENCLAW_GATEWAY_URL":                  openclaw.URL,
		"INTERNAL_SERVICE_KEY":                  "fixture-internal",
		"APP_URL":                               "https://app.example.org",
		"API_PUBLIC_URL":                        "https://api.example.org",
		"PUBLIC_APP_ORIGINS":                    "https://app.example.org",
	}
	var pushRoster func([]rollroster.RosterEntry)
	srv, err := New(Config{
		Getenv:           func(k string) string { return env[k] },
		IdentityProvider: stubIDProvider{},
		ControlBroker:    stubControlBroker{},
		RosterSubscription: func(onDocs func([]rollroster.RosterEntry), _ func(error)) func() {
			pushRoster = onDocs
			return func() {}
		},
		DisableBackgroundBoot: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	pushRoster([]rollroster.RosterEntry{{UID: "owner", State: rollroster.StateServing, Epoch: 1}})

	launch := httptest.NewRecorder()
	srv.Handler().ServeHTTP(launch, httptest.NewRequest(http.MethodGet, "/api/g/lin-s-one/openclaw/launch/"+strings.Repeat("a", 43), nil))
	if launch.Code != http.StatusSeeOther {
		t.Fatalf("launch returned %d: %s", launch.Code, launch.Body)
	}
	edge := httptest.NewServer(srv.Handler())
	defer edge.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	browser, _, err := ws.Dial(ctx, "ws"+strings.TrimPrefix(edge.URL, "http")+"/api/g/lin-s-one/openclaw", ws.DialOptions{Headers: http.Header{
		"Origin": {"https://api.example.org"},
		"Cookie": {strings.SplitN(launch.Header().Get("Set-Cookie"), ";", 2)[0]},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer browser.Close()
	call := func(id, method string) string {
		t.Helper()
		if err := browser.WriteText(`{"type":"req","id":"` + id + `","method":"` + method + `","params":{}}`); err != nil {
			t.Fatal(err)
		}
		_ = browser.SetReadDeadline(time.Now().Add(3 * time.Second))
		for {
			_, data, err := browser.ReadMessage()
			if err != nil {
				t.Fatalf("%s: %v", id, err)
			}
			var reply struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(data, &reply) == nil && reply.ID == id {
				return string(data)
			}
		}
	}
	if reply := call("connect", "connect"); !strings.Contains(reply, `"ok":true`) {
		t.Fatalf("connect: %s", reply)
	}

	if reply := call("unclaimed", "chat.send"); !strings.Contains(reply, "workspace-not-serving") {
		t.Fatalf("write before the claim: %s", reply)
	}
	identity.Store(`{"state":"claimed","gatewayId":"lin-s-one","builderSlug":"lin","ownerUid":"owner","leaseId":null,"generation":null}`)
	if reply := call("claimed", "chat.send"); !strings.Contains(reply, `"accepted":true`) {
		t.Fatalf("write while serving: %s", reply)
	}
	reads := identityReads.Load()
	if reply := call("again", "chat.send"); !strings.Contains(reply, `"accepted":true`) || identityReads.Load() != reads {
		t.Fatalf("second write read the claim again (%d then %d): %s", reads, identityReads.Load(), reply)
	}
	pushRoster([]rollroster.RosterEntry{{UID: "owner", State: rollroster.StateQuiescing, Epoch: 2}})
	if reply := call("quiescing", "chat.send"); !strings.Contains(reply, "workspace-not-serving") {
		t.Fatalf("write while quiescing: %s", reply)
	}
	pushRoster([]rollroster.RosterEntry{{UID: "someone-else", State: rollroster.StateServing, Epoch: 3}})
	if reply := call("released", "chat.send"); !strings.Contains(reply, "workspace-not-serving") {
		t.Fatalf("write after the owner's assignment left this gateway: %s", reply)
	}
}

func TestEdgeMetricCardinality(t *testing.T) {
	m := metrics.NewEdgeMetrics()
	h := metricsMiddleware(m, http.NotFoundHandler())
	for i := range 100 {
		for _, path := range []string{
			"/api/g/gw-%d/workspace/files/fixture-%[1]d",
			"/api/workspace/files/fixture-%d",
			"/api/g/gw-%d/api/v4/posts/fixture-%[1]d",
			"/api/v4/posts/fixture-%d",
			"/internal/projects/fixture-%d",
			"/api/workspace-fixture-%d",
		} {
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, fmt.Sprintf(path, i), nil))
		}
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(fmt.Sprintf("METHOD%d", i), "/fixture", nil))
	}
	out := m.Registry.Render()
	if strings.Contains(out, "fixture") || strings.Contains(out, "gw-") || strings.Count(out, "http_requests_total{") != 6 || strings.Count(out, "http_request_duration_seconds_count{") != 6 {
		t.Fatal("raw identifiers or extra series in request metrics")
	}
	for _, want := range []string{
		`route="/api/g/:gatewayId/workspace",status="404"} 100`,
		`route="/api/workspace",status="404"} 100`,
		`route="/api/v4",status="404"} 200`,
		`route="/internal/projects",status="404"} 100`,
		`method="GET",route="unmatched",status="404"} 100`,
		`method="OTHER",route="unmatched",status="404"} 100`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s", want)
		}
	}
}

type stubMobileBroker struct{ calls []string }

func (b *stubMobileBroker) Call(_ context.Context, op, id string, _ map[string]any) (*mobilegateway.Binding, error) {
	b.calls = append(b.calls, op)
	return &mobilegateway.Binding{ID: id, UID: "someone-else", GatewayID: "gw-mobile", State: "pending", HTTPTokens: []mobilegateway.HTTPToken{}}, nil
}

func TestServerRoutesMobileSetupAndResourcesToTheMobileGateway(t *testing.T) {
	env := map[string]string{
		"GATEWAY_ID":                        "gw-mobile",
		"GATEWAY_CLASS":                     "isolated",
		"OPENCLAW_CONTROL_IDENTITY":         "per-user",
		"API_PUBLIC_URL":                    "https://api.example.com/",
		"PUBLIC_APP_ORIGINS":                "https://app.example.com",
		"OPENCLAW_DASHBOARD_BRIDGE_ENABLED": "true",
		"OPENCLAW_GATEWAY_TOKEN":            "gw-token-secret-value-1234",
		"INTERNAL_SERVICE_KEY":              "internal-secret-value-1234",
	}
	broker := &stubMobileBroker{}
	srv, err := New(Config{
		Getenv:                func(k string) string { return env[k] },
		IdentityProvider:      stubIDProvider{},
		MobileBroker:          broker,
		DisableBackgroundBoot: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	const path = "/api/g/gw-mobile/openclaw/mobile/2b7d671e-180d-4dab-a486-5224ad783155/setup"

	anon := httptest.NewRecorder()
	srv.Handler().ServeHTTP(anon, httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`)))
	if anon.Code != http.StatusUnauthorized || len(broker.calls) != 0 {
		t.Fatalf("unauthenticated setup: %d %v", anon.Code, broker.calls)
	}

	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer good-tok")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "mobile-setup-forbidden") || len(broker.calls) != 1 {
		t.Fatalf("setup for another user's enrollment: %d %s %v", rec.Code, rec.Body, broker.calls)
	}

	for i := 2; i <= 31; i++ {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer good-tok")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if want := map[bool]int{true: http.StatusTooManyRequests, false: http.StatusForbidden}[i == 31]; rec.Code != want {
			t.Fatalf("setup call %d: %d, want %d", i, rec.Code, want)
		}
	}
	if len(broker.calls) != 30 {
		t.Fatalf("broker reached %d times, want 30", len(broker.calls))
	}

	resource := httptest.NewRecorder()
	srv.Handler().ServeHTTP(resource, httptest.NewRequest(http.MethodGet, strings.TrimSuffix(path, "/setup")+"/plugins/tab/page", nil))
	if resource.Code != http.StatusUnauthorized || len(broker.calls) != 30 {
		t.Fatalf("mobile resource without a credential: %d %v", resource.Code, broker.calls)
	}
}

func TestServerLeavesMobileRoutesUnmountedWithoutTheDashboard(t *testing.T) {
	env := map[string]string{
		"GATEWAY_ID":                "gw-mobile",
		"GATEWAY_CLASS":             "isolated",
		"OPENCLAW_CONTROL_IDENTITY": "per-user",
		"API_PUBLIC_URL":            "https://api.example.com/",
		"PUBLIC_APP_ORIGINS":        "https://app.example.com",
		"OPENCLAW_GATEWAY_TOKEN":    "gw-token-secret-value-1234",
		"INTERNAL_SERVICE_KEY":      "internal-secret-value-1234",
	}
	broker := &stubMobileBroker{}
	srv, err := New(Config{
		Getenv:                func(k string) string { return env[k] },
		IdentityProvider:      stubIDProvider{},
		MobileBroker:          broker,
		DisableBackgroundBoot: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/g/gw-mobile/openclaw/mobile/2b7d671e-180d-4dab-a486-5224ad783155/setup", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer good-tok")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound || len(broker.calls) != 0 {
		t.Fatalf("setup without the dashboard: %d %v", rec.Code, broker.calls)
	}
}

func TestMetricsMiddlewareLetsAStreamedResponseFlushBeforeTheHandlerReturns(t *testing.T) {
	release := make(chan struct{})
	edge := httptest.NewServer(metricsMiddleware(metrics.NewEdgeMetrics(), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "first")
		_ = http.NewResponseController(w).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
		_, _ = io.WriteString(w, "second")
	})))
	t.Cleanup(edge.Close)
	t.Cleanup(func() { close(release) })

	got := make(chan string, 1)
	go func() {
		resp, err := edge.Client().Get(edge.URL + "/api/stream")
		if err != nil {
			got <- err.Error()
			return
		}
		defer resp.Body.Close()
		buf := make([]byte, len("first"))
		_, _ = io.ReadFull(resp.Body, buf)
		got <- string(buf)
	}()
	select {
	case first := <-got:
		if first != "first" {
			t.Fatalf("first bytes = %q", first)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("flushed bytes did not reach the client before the handler returned")
	}
}

func TestServerSharesThePhonesRequestLimitBetweenHTTPAndItsSockets(t *testing.T) {
	env := map[string]string{
		"GATEWAY_ID":                        "gw-mobile",
		"GATEWAY_CLASS":                     "isolated",
		"OPENCLAW_CONTROL_IDENTITY":         "per-user",
		"API_PUBLIC_URL":                    "https://api.example.com/",
		"PUBLIC_APP_ORIGINS":                "https://app.example.com",
		"OPENCLAW_DASHBOARD_BRIDGE_ENABLED": "true",
		"OPENCLAW_GATEWAY_TOKEN":            "gw-token-secret-value-1234",
		"INTERNAL_SERVICE_KEY":              "internal-secret-value-1234",
	}
	getenv := func(k string) string { return env[k] }
	limiter := openclawcontrol.NewMobileResourceLimiter()
	surface, err := openclawcontrol.NewSurface(openclawcontrol.SurfaceOptions{
		GatewayID: "gw-mobile", RevisionID: "gw-mobile", GatewayClass: "isolated",
		APIOrigin: "https://api.example.com", Getenv: getenv, MobileLimiter: limiter,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(Config{
		Getenv:                getenv,
		IdentityProvider:      stubIDProvider{},
		MobileBroker:          &stubMobileBroker{},
		ControlSurface:        surface,
		DisableBackgroundBoot: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	const enrollment = "2b7d671e-180d-4dab-a486-5224ad783155"
	phone := openclawcontrol.ResourceIdentity{UID: "someone-else", GatewayID: "gw-mobile", SessionID: enrollment}
	for i := 0; i < openclawcontrol.MobileMaxInFlight; i++ {
		release, ok := limiter.AcquireRequest(phone)
		if !ok {
			t.Fatalf("request lease %d refused", i)
		}
		defer release()
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/g/gw-mobile/openclaw/mobile/"+enrollment+"/assets/app.js", nil))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("asset with the phone's limit in use: %d", rec.Code)
	}
}

func TestServerDashboardUsesAppURLEnvForFrameAncestors(t *testing.T) {
	env := map[string]string{
		"GATEWAY_ID":                        "gw-dash",
		"GATEWAY_CLASS":                     "isolated",
		"OPENCLAW_CONTROL_IDENTITY":         "per-user",
		"APP_URL":                           "https://app.octogee.com/",
		"API_PUBLIC_URL":                    "https://api.octogee.com/",
		"PUBLIC_APP_ORIGINS":                "https://app.octogee.com",
		"OPENCLAW_DASHBOARD_BRIDGE_ENABLED": "true",
		"OPENCLAW_GATEWAY_TOKEN":            "gw-token-secret-value-1234",
		"INTERNAL_SERVICE_KEY":              "internal-secret-value-1234",
	}
	srv, err := New(Config{
		Getenv:                func(k string) string { return env[k] },
		IdentityProvider:      stubIDProvider{},
		DisableBackgroundBoot: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/g/gw-dash/openclaw/new", nil))
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "frame-ancestors https://app.octogee.com;") {
		t.Fatalf("expected frame-ancestors https://app.octogee.com in CSP, got %q", csp)
	}
}

func TestServerRefusesInvalidTrustProxyHops(t *testing.T) {
	env := map[string]string{
		"GATEWAY_ID":               "gw-hops",
		"PUBLIC_APP_ORIGINS":       "https://app.example.com",
		"OCTOGEE_TRUST_PROXY_HOPS": "-1",
	}
	_, err := New(Config{
		Getenv:                func(k string) string { return env[k] },
		DisableBackgroundBoot: true,
	})
	if err == nil || !strings.Contains(err.Error(), "OCTOGEE_TRUST_PROXY_HOPS must be a non-negative integer") {
		t.Fatalf("expected New to fail on invalid OCTOGEE_TRUST_PROXY_HOPS, got %v", err)
	}
}

func TestServerMountsTurnCapabilityEndpointAndValidatesSigningKey(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, _ := x509.MarshalPKIXPublicKey(pub)
	privDER, _ := x509.MarshalPKCS8PrivateKey(priv)
	pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))
	privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER}))

	// Malformed signing key fails server construction fast.
	if _, err := New(Config{
		Getenv: func(k string) string {
			switch k {
			case "GATEWAY_ID":
				return "gw-cap"
			case "PUBLIC_APP_ORIGINS":
				return "https://app.example.com"
			case "TURN_CAPABILITY_SIGNING_KEY":
				return "not-a-pem-key"
			default:
				return ""
			}
		},
		DisableBackgroundBoot: true,
	}); err == nil {
		t.Fatalf("expected New to fail on invalid TURN_CAPABILITY_SIGNING_KEY")
	}

	env := map[string]string{
		"GATEWAY_ID":                  "gw-cap",
		"PUBLIC_APP_ORIGINS":          "https://app.example.com",
		"OPENCLAW_GATEWAY_TOKEN":      "gw-cap-token-secret",
		"TURN_CAPABILITY_SIGNING_KEY": privPEM,
	}
	signer, err := coreturncap.NewSignerFromPEM(privPEM)
	if err != nil {
		t.Fatal(err)
	}
	reg := turncap.NewRegistry(turncap.RegistryConfig{GatewayID: "gw-cap", Signer: signer})
	chID := strings.Repeat("c", 26)
	if err := reg.RecordTurn(turncap.TurnRecord{
		WorkspaceID: "alice",
		AgentID:     "octogee-alice-coach",
		ActorUID:    "u-owner",
		IsOwner:     true,
		ChannelID:   chID,
		TurnID:      "turn-srv-1",
		TaintClass:  coreturncap.TaintTrustedOwner,
	}); err != nil {
		t.Fatal(err)
	}
	srv, err := New(Config{
		Getenv:                func(k string) string { return env[k] },
		TurnRegistry:          reg,
		DisableBackgroundBoot: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer srv.Close()

	req := httptest.NewRequest(http.MethodPost, "/internal/turn-capability/token", strings.NewReader(`{"agentId":"octogee-alice-coach","channelId":"`+chID+`","turnId":"turn-srv-1"}`))
	req.RemoteAddr = "127.0.0.1:41234"
	req.Header.Set("Authorization", "Bearer gw-cap-token-secret")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on loopback turn capability mint, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Token == "" {
		t.Fatalf("unexpected response: %s", rec.Body.String())
	}
	verifier, err := coreturncap.NewVerifierFromPEM(pubPEM)
	if err != nil {
		t.Fatal(err)
	}
	claims, err := verifier.Verify(resp.Token, "gw-cap")
	if err != nil {
		t.Fatalf("Verify minted token: %v", err)
	}
	if claims.WorkspaceID != "alice" || !claims.IsOwner || claims.TurnID != "turn-srv-1" {
		t.Fatalf("unexpected claims: %+v", claims)
	}
}

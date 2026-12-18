package mobilegateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	mobileBase    = "/api/g/walter/openclaw/mobile/" + enrollmentID
	publicBase    = "/g/walter/openclaw/mobile/" + enrollmentID
	operatorToken = "operator-token"
	deviceKey     = "device-public-key"
)

type resourceBroker struct {
	mu        sync.Mutex
	binding   Binding
	calls     []string
	staleHash bool
}

func (b *resourceBroker) Call(_ context.Context, op, id string, fields map[string]any) (*Binding, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, op)
	if id != b.binding.ID || b.binding.State == "revoked" {
		return nil, errors.New("mobile-broker-404")
	}
	switch op {
	case "revoke":
		b.binding.State = "revoked"
	case "http":
		if b.staleHash {
			out := b.binding
			out.HTTPTokens = []HTTPToken{{Hash: Digest("rotated-token"), Scopes: []string{"operator.read"}, IssuedAtMs: 1}}
			return &out, nil
		}
		known := false
		for _, t := range b.binding.HTTPTokens {
			known = known || t.Hash == fields["tokenHash"]
		}
		if !known || b.binding.State != "active" {
			return nil, errors.New("mobile-broker-403")
		}
	}
	out := b.binding
	return &out, nil
}

func (b *resourceBroker) ops() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.calls...)
}

type upstreamCall struct {
	path   string
	header http.Header
}

type resourceFixture struct {
	t        *testing.T
	broker   *resourceBroker
	env      map[string]string
	paired   map[string]any
	mu       sync.Mutex
	upstream []upstreamCall
	native   *httptest.Server
	block    chan struct{}
	handler  http.Handler
}

func newResourceFixture(t *testing.T) *resourceFixture {
	f := &resourceFixture{
		t: t,
		broker: &resourceBroker{binding: Binding{
			ID: enrollmentID, UID: "owner", GatewayID: "walter", WorkspaceSlug: "walter", State: "active",
			DeviceID: "device-id", PublicKey: deviceKey, NodeTokenIssuedAtMs: 1,
			HTTPTokens: []HTTPToken{{Hash: Digest(operatorToken), Scopes: []string{"operator.read", "operator.write"}, IssuedAtMs: 1}},
		}},
		paired: map[string]any{"deviceId": "device-id", "publicKey": deviceKey, "roles": []any{"node", "operator"},
			"tokens": []any{map[string]any{"role": "node", "createdAtMs": float64(1)}, map[string]any{"role": "operator", "createdAtMs": float64(1)}}},
		block: make(chan struct{}),
	}
	f.native = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.upstream = append(f.upstream, upstreamCall{path: r.URL.RequestURI(), header: r.Header.Clone()})
		f.mu.Unlock()
		switch r.URL.Path {
		case "/g/walter/openclaw/control-ui-config.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"basePath":"/g/walter/openclaw","assistantName":"Coach"}`)
		case "/g/walter/openclaw/chat":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Add("Set-Cookie", "__openclaw_plugin_tab_auth_ab12_tab-1=v; Path=/plugins/tab; HttpOnly")
			w.Header().Add("Set-Cookie", "other=v; Path=/")
			_, _ = io.WriteString(w, `<html><head lang="en"><base href="/elsewhere/"><script src="/g/walter/openclaw/assets/app.js"></script></head><body data-openclaw-control-ui-base-path="/g/walter/openclaw"><link href="/favicon.svg"></body></html>`)
		case "/g/walter/openclaw/assets/stall.js":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("//"))
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				close(f.block)
			case <-time.After(5 * time.Second):
			}
		case "/plugins/upload":
			if _, err := io.ReadAll(r.Body); err != nil {
				close(f.block)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case "/plugins/slow/stream":
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				close(f.block)
			case <-time.After(5 * time.Second):
			}
		default:
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("X-Internal", "secret")
			_, _ = w.Write([]byte{0, 1, 2, 255})
		}
	}))
	t.Cleanup(f.native.Close)
	f.env = map[string]string{
		"GATEWAY_CLASS": "isolated", "OPENCLAW_CONTROL_IDENTITY": "per-user",
		"API_PUBLIC_URL": "https://api.example.test", "OPENCLAW_GATEWAY_URL": f.native.URL,
	}
	f.handler = NewResourceHandler(ResourceOptions{
		GatewayID: "walter",
		Getenv:    func(k string) string { return f.env[k] },
		Broker:    f.broker,
		RPC: func(_ context.Context, method string, _ map[string]any) (json.RawMessage, error) {
			if method != "device.pair.list" {
				return nil, errors.New("unexpected " + method)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			return json.Marshal(map[string]any{"paired": []any{f.paired}})
		},
		AuthorizationInterval: 20 * time.Millisecond,
		IdleTimeout:           100 * time.Millisecond,
	})
	return f
}

func (f *resourceFixture) do(method, path, bearer string, header ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	req.RemoteAddr = "203.0.113.9:5000"
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	return rec
}

func (f *resourceFixture) calls() []upstreamCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]upstreamCall(nil), f.upstream...)
}

func TestResourceProxiesAPhoneControlPageWithItsOperatorIdentity(t *testing.T) {
	f := newResourceFixture(t)
	rec := f.do(http.MethodGet, mobileBase+"/chat", operatorToken, "Cookie", "__openclaw_plugin_tab_auth_ab12_tab-1=v; session=private")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d %s", rec.Code, rec.Body)
	}
	calls := f.calls()
	if len(calls) != 1 || calls[0].path != "/g/walter/openclaw/chat" {
		t.Fatalf("upstream %v", calls)
	}
	h := calls[0].header
	if h.Get("X-Octogee-User") != "owner" || h.Get("Authorization") != "Bearer "+operatorToken || h.Get("X-Openclaw-Scopes") != "operator.read,operator.write" ||
		h.Get("Cookie") != "__openclaw_plugin_tab_auth_ab12_tab-1=v" || h.Get("Origin") != "https://api.example.test" {
		t.Fatalf("upstream headers %v", h)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`<head lang="en"><base href="` + publicBase + `/">`,
		`<script src="` + publicBase + `/assets/app.js">`,
		`data-openclaw-control-ui-base-path="` + publicBase + `"`,
		`<link href="` + publicBase + `/favicon.svg">`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("document %s lacks %s", body, want)
		}
	}
	if strings.Contains(body, "/elsewhere/") {
		t.Fatalf("document kept its own base: %s", body)
	}
	if got := rec.Header().Values("Set-Cookie"); len(got) != 1 || got[0] != "__openclaw_plugin_tab_auth_ab12_tab-1=v; Path="+publicBase+"/plugins/tab; HttpOnly" {
		t.Fatalf("cookies %v", got)
	}
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Referrer-Policy") != "no-referrer" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("security headers %v", rec.Header())
	}
}

func TestResourceServesPublicAssetsAndConfigWithoutACredential(t *testing.T) {
	f := newResourceFixture(t)
	f.broker.binding.State = "pending"
	asset := f.do(http.MethodGet, mobileBase+"/assets/app.js", "")
	if asset.Code != http.StatusOK || asset.Header().Get("X-Internal") != "" || asset.Body.Len() != 4 {
		t.Fatalf("asset %d %v", asset.Code, asset.Header())
	}
	config := f.do(http.MethodGet, mobileBase+"/control-ui-config.json", "")
	var got map[string]any
	if err := json.Unmarshal(config.Body.Bytes(), &got); err != nil || got["basePath"] != publicBase || got["assistantName"] != "Coach" {
		t.Fatalf("config %d %s", config.Code, config.Body)
	}
	for _, c := range f.calls() {
		if c.header.Get("X-Octogee-User") != "" || c.header.Get("Authorization") != "" {
			t.Fatalf("public asset carried identity: %v", c.header)
		}
	}
	if paths := []string{f.calls()[0].path, f.calls()[1].path}; paths[0] != "/g/walter/openclaw/assets/app.js" || paths[1] != "/g/walter/openclaw/control-ui-config.json" {
		t.Fatalf("upstream paths %v", paths)
	}
}

func TestResourceRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		method, path, bearer string
		mutate               func(f *resourceFixture)
		status               int
		revoked              bool
	}{
		"no credential":                   {path: mobileBase + "/plugins/tab/page", status: 401},
		"unknown bearer":                  {path: mobileBase + "/chat", bearer: "someone-elses-token", status: 401},
		"enrollment not active":           {path: mobileBase + "/plugins/tab/page", bearer: operatorToken, mutate: func(f *resourceFixture) { f.broker.binding.State = "awaiting-operator" }, status: 401},
		"revoked enrollment":              {path: mobileBase + "/chat", bearer: operatorToken, mutate: func(f *resourceFixture) { f.broker.binding.State = "revoked" }, status: 401},
		"write without bearer":            {method: http.MethodPost, path: mobileBase + "/assets/app.js", status: 401},
		"native device replaced":          {path: mobileBase + "/plugins/tab/page", bearer: operatorToken, mutate: func(f *resourceFixture) { f.paired["publicKey"] = "another-key" }, status: 401, revoked: true},
		"native token rotated":            {path: mobileBase + "/plugins/tab/page", bearer: operatorToken, mutate: func(f *resourceFixture) { f.paired["tokens"].([]any)[1].(map[string]any)["rotatedAtMs"] = float64(2) }, status: 401, revoked: true},
		"native operator revoked":         {path: mobileBase + "/plugins/tab/page", bearer: operatorToken, mutate: func(f *resourceFixture) { f.paired["roles"] = []any{"node"} }, status: 401, revoked: true},
		"another gateway":                 {path: "/api/g/other/openclaw/mobile/" + enrollmentID + "/chat", bearer: operatorToken, status: 404},
		"unlisted resource":               {path: mobileBase + "/api/sessions", bearer: operatorToken, status: 404},
		"sensitive query":                 {path: mobileBase + "/chat?token=x", bearer: operatorToken, status: 404},
		"unsupported method":              {method: http.MethodDelete, path: mobileBase + "/chat", bearer: operatorToken, status: 404},
		"shared gateway":                  {path: mobileBase + "/chat", bearer: operatorToken, mutate: func(f *resourceFixture) { f.env["GATEWAY_CLASS"] = "shared" }, status: 404},
		"websocket upgrade":               {path: mobileBase + "/", bearer: operatorToken, status: 404},
		"media with unknown query":        {path: mobileBase + "/__openclaw__/assistant-media?source=a&extra=1", bearer: operatorToken, status: 404},
		"media query with a semicolon":    {path: mobileBase + "/__openclaw__/assistant-media?source=a&mediaTicket=v1.abc;token=x", bearer: operatorToken, status: 404},
		"page query with a semicolon":     {path: mobileBase + "/chat?view=a;token=x", bearer: operatorToken, status: 404},
		"malformed query":                 {path: mobileBase + "/chat?view=%zz", bearer: operatorToken, status: 404},
		"read ticket while not active":    {path: mobileBase + "/__openclaw__/assistant-media?source=a&mediaTicket=v1.abc", mutate: func(f *resourceFixture) { f.broker.binding.State = "awaiting-operator" }, status: 401},
		"bearer without a recorded scope": {path: mobileBase + "/plugins/tab/page", bearer: operatorToken, mutate: func(f *resourceFixture) { f.broker.staleHash = true }, status: 401},
	} {
		t.Run(name, func(t *testing.T) {
			f := newResourceFixture(t)
			if tc.mutate != nil {
				tc.mutate(f)
			}
			method := tc.method
			if method == "" {
				method = http.MethodGet
			}
			var rec *httptest.ResponseRecorder
			if name == "websocket upgrade" {
				rec = f.do(method, tc.path, tc.bearer, "Connection", "Upgrade", "Upgrade", "websocket")
			} else {
				rec = f.do(method, tc.path, tc.bearer)
			}
			if rec.Code != tc.status {
				t.Fatalf("status %d, want %d: %s", rec.Code, tc.status, rec.Body)
			}
			if len(f.calls()) != 0 {
				t.Fatalf("reached the gateway: %v", f.calls())
			}
			ops := strings.Join(f.broker.ops(), ",")
			if tc.revoked != strings.Contains(ops, "revoke") {
				t.Fatalf("broker calls %s, revoked want %v", ops, tc.revoked)
			}
		})
	}
}

func TestResourceChecksTheNativePairingForAPrivateResource(t *testing.T) {
	f := newResourceFixture(t)
	rec := f.do(http.MethodGet, mobileBase+"/plugins/tab/page", operatorToken)
	if rec.Code != http.StatusOK || len(f.calls()) != 1 || f.calls()[0].path != "/plugins/tab/page" {
		t.Fatalf("plugin page %d %v", rec.Code, f.calls())
	}
	if ops := strings.Join(f.broker.ops(), ","); ops != "http,http" {
		t.Fatalf("broker calls %s", ops)
	}
}

func TestResourceProxiesAssistantMediaWithItsTicket(t *testing.T) {
	f := newResourceFixture(t)
	path := mobileBase + "/__openclaw__/assistant-media?source=" + url.QueryEscape("file:a.png") + "&mediaTicket=v1.abc"
	rec := f.do(http.MethodGet, path, "")
	if rec.Code != http.StatusOK || len(f.calls()) != 1 || !strings.HasPrefix(f.calls()[0].path, "/g/walter/openclaw/__openclaw__/assistant-media?") {
		t.Fatalf("media %d %v", rec.Code, f.calls())
	}
}

func TestResourceStopsALiveResponseWhenTheEnrollmentIsRevoked(t *testing.T) {
	f := newResourceFixture(t)
	srv := httptest.NewServer(f.handler)
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodGet, srv.URL+mobileBase+"/plugins/slow/stream", nil)
	req.Header.Set("Authorization", "Bearer "+operatorToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	f.broker.mu.Lock()
	f.broker.binding.State = "revoked"
	f.broker.mu.Unlock()
	select {
	case <-f.block:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream response kept running after revocation")
	}
	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Fatal("client response completed normally after revocation")
	}
}

func TestResourceGivesUpOnAStalledResponse(t *testing.T) {
	f := newResourceFixture(t)
	srv := httptest.NewServer(f.handler)
	defer srv.Close()
	resp, err := http.Get(srv.URL + mobileBase + "/assets/stall.js")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	select {
	case <-f.block:
	case <-time.After(3 * time.Second):
		t.Fatal("stalled upstream response kept its request open")
	}
	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Fatal("client response completed normally after the stall")
	}
}

func TestResourceGivesUpOnAStalledUpload(t *testing.T) {
	f := newResourceFixture(t)
	srv := httptest.NewServer(f.handler)
	defer srv.Close()
	body, stall := io.Pipe()
	defer stall.Close()
	go func() { _, _ = stall.Write([]byte("first chunk")) }()
	req, err := http.NewRequest(http.MethodPost, srv.URL+mobileBase+"/plugins/upload", body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+operatorToken)
	go func() {
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	select {
	case <-f.block:
	case <-time.After(3 * time.Second):
		t.Fatal("stalled upload kept its request open")
	}
}

func TestResourceRespectsConfiguredTrustHops(t *testing.T) {
	const xff = "198.51.100.1, 198.51.100.2, 198.51.100.3"
	for _, tc := range []struct {
		name      string
		trustHops int
		envHops   string
		wantXFF   string
	}{
		{name: "trust 1 hop", trustHops: 1, wantXFF: "198.51.100.3"},
		{name: "trust 3 hops", trustHops: 3, wantXFF: "198.51.100.1"},
		{name: "default 2 hops", trustHops: 0, wantXFF: "198.51.100.2"},
		{name: "trust 0 hops from env", trustHops: 0, envHops: "0", wantXFF: "203.0.113.9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newResourceFixture(t)
			if tc.envHops != "" {
				f.env["OCTOGEE_TRUST_PROXY_HOPS"] = tc.envHops
			}
			f.handler = NewResourceHandler(ResourceOptions{
				GatewayID: "walter",
				Getenv:    func(k string) string { return f.env[k] },
				Broker:    f.broker,
				RPC: func(_ context.Context, method string, _ map[string]any) (json.RawMessage, error) {
					if method != "device.pair.list" {
						return nil, errors.New("unexpected " + method)
					}
					return json.Marshal(map[string]any{"paired": []any{f.paired}})
				},
				TrustHops: tc.trustHops,
			})
			rec := f.do(http.MethodGet, mobileBase+"/chat", operatorToken, "X-Forwarded-For", xff)
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d %s", rec.Code, rec.Body)
			}
			calls := f.calls()
			if len(calls) != 1 {
				t.Fatalf("upstream calls = %d, want 1", len(calls))
			}
			if got := calls[0].header.Get("X-Forwarded-For"); got != tc.wantXFF {
				t.Fatalf("upstream X-Forwarded-For = %q, want %q", got, tc.wantXFF)
			}
		})
	}
}

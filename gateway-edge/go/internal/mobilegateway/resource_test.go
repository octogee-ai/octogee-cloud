package mobilegateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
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
	mu      sync.Mutex
	binding Binding
	calls   []string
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

func TestResourceProjectsTheControlPageOntoTheEnrollmentPath(t *testing.T) {
	f := newResourceFixture(t)
	rec := f.do(http.MethodGet, mobileBase+"/chat", "", "Cookie", "__openclaw_plugin_tab_auth_ab12_tab-1=v; session=private")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d %s", rec.Code, rec.Body)
	}
	calls := f.calls()
	if len(calls) != 1 || calls[0].path != "/g/walter/openclaw/chat" {
		t.Fatalf("upstream %v", calls)
	}
	if h := calls[0].header; h.Get("Cookie") != "" || h.Get("X-Octogee-User") != "" || h.Get("Authorization") != "" {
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
		"no credential":            {path: mobileBase + "/plugins/tab/page", status: 401},
		"unknown enrollment":       {path: mobileBase + "/assets/app.js", mutate: func(f *resourceFixture) { f.broker.binding.ID = "other" }, status: 401},
		"revoked enrollment":       {path: mobileBase + "/assets/app.js", mutate: func(f *resourceFixture) { f.broker.binding.State = "revoked" }, status: 401},
		"write to a public asset":  {method: http.MethodPost, path: mobileBase + "/assets/app.js", status: 401},
		"another gateway":          {path: "/api/g/other/openclaw/mobile/" + enrollmentID + "/chat", status: 404},
		"unlisted resource":        {path: mobileBase + "/api/sessions", status: 404},
		"sensitive query":          {path: mobileBase + "/chat?token=x", status: 404},
		"unsupported method":       {method: http.MethodDelete, path: mobileBase + "/chat", status: 404},
		"shared gateway":           {path: mobileBase + "/chat", mutate: func(f *resourceFixture) { f.env["GATEWAY_CLASS"] = "shared" }, status: 404},
		"websocket upgrade":        {path: mobileBase + "/", status: 404},
		"media with unknown query": {path: mobileBase + "/__openclaw__/assistant-media?source=a&extra=1", status: 404},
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

package main

import (
	"encoding/base64"
	"encoding/json"
	"io"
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

type eventTransport func(*http.Request) (*http.Response, error)

func (f eventTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestInternalProductEvents(t *testing.T) {
	base := strings.TrimSuffix(productServiceName, "-product-api")
	for _, ns := range []string{base + "-test", base} {
		t.Run(ns, func(t *testing.T) { checkProductDelivery(t, base, ns) })
	}
}

func checkProductDelivery(t *testing.T, base, ns string) {
	productService := productServiceName + "." + ns + ".svc.cluster.local:3002"
	productURL := "http://" + productService
	const fixtureIP = "34.118.224.2"
	const key = "local-fixture"
	test := productEventPins{testNamespace: base + "-test", testIP: fixtureIP}
	prod := productEventPins{prodIP: "34.118.224.3"}
	valid, wrong := test, prod
	if ns == base {
		valid, wrong = prod, test
	}
	both := test
	both.prodIP = prod.prodIP
	for _, pins := range []productEventPins{
		{}, wrong, both, {testNamespace: ns, testIP: "127.0.0.1"}, {testNamespace: ns, testIP: "192.0.2.1"},
		{testIP: fixtureIP}, {prodIP: "127.0.0.1"}, {prodIP: "192.0.2.1"},
		{prodIP: prod.prodIP, testNamespace: ns}, {prodIP: prod.prodIP, testIP: fixtureIP},
	} {
		if newProductEvents(ns, pins, productURL, key, nil) != nil {
			t.Fatal("accepted invalid service pins")
		}
	}
	for _, tc := range []struct{ namespace, url, key string }{
		{"", productURL, key}, {ns + "-west", productURL, key},
		{ns, "", key}, {ns, productURL, ""}, {ns, productURL + "/path", key},
		{ns, productURL + ".example", key}, {ns, "http://example.test:3002", key},
		{ns, strings.Replace(productURL, ".svc.", "-other.svc.", 1), key},
		{ns, strings.Replace(productURL, ":3002", ":3003", 1), key},
	} {
		if newProductEvents(tc.namespace, valid, tc.url, tc.key, nil) != nil {
			t.Fatal("accepted unapproved event configuration")
		}
	}
	events := newProductEvents(ns, valid, productURL, key, nil)
	if events == nil || events.client.Transport.(*http.Transport).Proxy != nil || events.client.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatal("service transport")
	}
	if events.postObserver("") != nil || events.postObserver("1") != nil || events.postObserver("false") != nil {
		t.Fatal("chat observer requires opt-in")
	}
	type obj = map[string]any
	type delivery struct {
		path    string
		payload obj
	}
	deliveries := make(chan delivery, 6)
	events.client.Transport = eventTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		var data obj
		if err := json.NewDecoder(req.Body).Decode(&data); err != nil {
			return nil, err
		}
		h := req.Header.Get(middleware.VerifiedTenantHeader)
		encoded, err := base64.RawURLEncoding.DecodeString(h)
		if err != nil {
			return nil, err
		}
		var signed middleware.VerifiedTenantPayload
		if err = json.Unmarshal(encoded, &signed); err != nil {
			return nil, err
		}
		expected, sig, err := middleware.SignVerifiedTenantHeaders(middleware.BoundTenant{Kind: "platform", Actor: "octogee-api"}, "POST", req.URL.Path, signed.Iat, key)
		if err != nil || h != expected || sig != req.Header.Get(middleware.VerifiedTenantSigHeader) || req.Header.Get("X-Octogee-Event-Id") == "" || req.Header.Get("Authorization") != "" || req.URL.Host != productService || req.Method != "POST" {
			t.Error("unexpected delivery headers")
		}
		deliveries <- delivery{req.URL.Path, data}
		return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
	})
	slug, mm := "alice", "mm"
	if err := events.provisioned(t.Context(), &platformstate.PlatformUserRecord{UID: "u", Slug: &slug, MattermostUserID: &mm}, true); err != nil {
		t.Fatal(err)
	}
	if err := events.finalReply(t.Context(), "gw", "u", obj{"defaultAgentMmUserId": "a", "channelId": "c", "postId": "p", "message": "fixture", "extra": "omitted"}); err != nil {
		t.Fatal(err)
	}
	if err := events.emitEvent(t.Context(), "connector.disconnected", obj{"uid": "u", "connectorId": "github", "extra": "omitted"}); err != nil {
		t.Fatal(err)
	}
	observer := events.postObserver("true")
	observer(201, []byte("{}"))
	observer(200, []byte(`{"id":"p","channel_id":"c","user_id":"u"}`))
	const created = `{"id":"p","channel_id":"c","user_id":"u","root_id":"r","message":"fixture","type":"","props":{"extra":"omitted"}}`
	proxy := publicroutes.NewMattermostRestProxyHandler(publicroutes.MattermostProxyDeps{
		MMInternalURL: "http://mattermost.test", OnPostCreated: observer,
		HTTPClient: &http.Client{Transport: eventTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 201, Body: io.NopCloser(strings.NewReader(created))}, nil
		})},
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/mm/posts", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer fixture")
	proxy.ServeHTTP(rec, req)
	if rec.Code != 201 || rec.Body.String() != created {
		t.Fatalf("chat response altered %d", rec.Code)
	}
	want := map[string]obj{
		provisionedPath:           {"uid": "u", "slug": slug, "mattermostUserId": mm, "first": true},
		notificationPath:          {"uid": "u", "kind": "final-reply", "signal": obj{"defaultAgentMmUserId": "a", "channelId": "c", "postId": "p", "message": "fixture"}},
		chatPostPath:              {"postId": "p", "channelId": "c", "userId": "u", "rootId": "r", "message": "fixture", "type": ""},
		connectorDisconnectedPath: {"uid": "u", "connectorId": "github"},
	}
	deadline := time.After(3 * time.Second)
	for len(want) > 0 {
		select {
		case got := <-deliveries:
			if !reflect.DeepEqual(got.payload, want[got.path]) {
				t.Errorf("wrong event %s", got.path)
			}
			delete(want, got.path)
		case <-deadline:
			t.Fatal("missing delivery")
		}
	}
}

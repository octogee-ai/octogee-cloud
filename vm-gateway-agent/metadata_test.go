package main

import (
	"context"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestDefaultMetadataHTTPClientAllowsLongPoll(t *testing.T) {
	if defaultMetadataHTTPClient.Timeout != 0 {
		t.Fatalf("defaultMetadataHTTPClient.Timeout = %v, want 0 so preemption long-polls use per-call context timeouts", defaultMetadataHTTPClient.Timeout)
	}
	transport, ok := defaultMetadataHTTPClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("defaultMetadataHTTPClient.Transport = %T, want *http.Transport", defaultMetadataHTTPClient.Transport)
	}
	if transport.ResponseHeaderTimeout != 0 {
		t.Fatalf("ResponseHeaderTimeout = %v, want 0 so 310s preemption long-polls are not cut off", transport.ResponseHeaderTimeout)
	}
	if transport.IdleConnTimeout != 90*time.Second {
		t.Fatalf("IdleConnTimeout = %v, want 90s", transport.IdleConnTimeout)
	}
}

func TestMetadataAccessTokenScopes(t *testing.T) {
	var seenURL string
	var seenFlavor string
	client, _ := newPipeHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenURL = r.URL.String()
		seenFlavor = r.Header.Get("Metadata-Flavor")
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"ya29.fixture","expires_in":3599,"token_type":"Bearer"}`))
	}))

	m := CreateMetadataClient(client)
	tok, err := m.AccessToken(context.Background())
	if err != nil {
		t.Fatalf("AccessToken: %v", err)
	}
	if tok != "ya29.fixture" {
		t.Fatalf("got token %q", tok)
	}
	u, err := url.Parse(seenURL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	if u.Path != "/computeMetadata/v1/instance/service-accounts/default/token" {
		t.Fatalf("unexpected path %q", u.Path)
	}
	gotScopes := strings.Split(u.Query().Get("scopes"), ",")
	if !reflect.DeepEqual(gotScopes, AccessTokenScopes) {
		t.Fatalf("scopes = %v, want %v", gotScopes, AccessTokenScopes)
	}
	if seenFlavor != "Google" {
		t.Fatalf("Metadata-Flavor = %q", seenFlavor)
	}
}

func TestMetadataPreemptedLongPollAndErrors(t *testing.T) {
	answers := []string{"FALSE", "TRUE\n"}
	var calls []struct {
		url    string
		flavor string
	}
	doer := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls = append(calls, struct {
			url    string
			flavor string
		}{req.URL.String(), req.Header.Get("Metadata-Flavor")})
		ans := answers[0]
		answers = answers[1:]
		return textResponse(200, ans), nil
	})
	m := CreateMetadataClient(doer)

	p1, err := m.Preempted(context.Background(), false)
	if err != nil || p1 {
		t.Fatalf("first Preempted: %v, %v", p1, err)
	}
	p2, err := m.Preempted(context.Background(), true)
	if err != nil || !p2 {
		t.Fatalf("second Preempted: %v, %v", p2, err)
	}
	if calls[0].url != MetadataBase+"/instance/preempted" || calls[0].flavor != "Google" {
		t.Fatalf("first call = %+v", calls[0])
	}
	u, _ := url.Parse(calls[1].url)
	if u.Query().Get("wait_for_change") != "true" || u.Query().Get("timeout_sec") != "300" {
		t.Fatalf("second call query = %s", u.RawQuery)
	}

	errDoer := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return textResponse(503, ""), nil
	})
	_, err = CreateMetadataClient(errDoer).Preempted(context.Background(), false)
	if err == nil || !strings.Contains(err.Error(), "metadata instance/preempted: HTTP 503") {
		t.Fatalf("expected 503 error, got %v", err)
	}
}

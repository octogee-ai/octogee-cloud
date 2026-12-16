package giteabroker

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func tokenBroker(t *testing.T, handler http.HandlerFunc) (*Client, *atomic.Int32) {
	t.Helper()
	calls := &atomic.Int32{}
	hc, _ := newPipeClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		handler(w, r)
	}))
	env := map[string]string{"GITEA_ADMIN_BROKER_URL": "http://127.0.0.1:3001"}
	return NewClient(ClientOptions{LookupEnv: func(k string) string { return env[k] }, HTTPClient: hc, Now: func() int64 { return 1000 }}), calls
}

func writeToken(w http.ResponseWriter, token string, scopes ...string) {
	_ = json.NewEncoder(w).Encode(map[string]any{
		"username": "gw-alice", "token": token, "authorizationHeader": "Bearer " + token,
		"remoteBaseUrl": "http://gitea-http.octogee.svc.cluster.local:3000", "expiresAt": 10_000_000.0, "scopes": scopes,
	})
}

func TestGiteaTokenRefusalFailsLoudAndCachesNothing(t *testing.T) {
	client, _ := tokenBroker(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"forbidden"}`))
	})
	if _, err := client.EnsureHTTPToken(context.Background(), "alice", EnsureTokenOptions{}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("err=%v", err)
	}
	if client.CachedHTTPToken("alice") != nil {
		t.Fatal("cached a token after a refusal")
	}
}

func TestGiteaTokenRejectsHeaderInjectionAndNonOriginRemotes(t *testing.T) {
	for _, payload := range []string{
		`{"username":"u","token":"t","authorizationHeader":"Bearer t\r\nX-Injected: 1","remoteBaseUrl":"http://host","expiresAt":1000}`,
		`{"username":"u","token":"t","authorizationHeader":"Bearer t\u0000","remoteBaseUrl":"http://host","expiresAt":1000}`,
		`{"username":"u","token":"t","authorizationHeader":"Bearer t","remoteBaseUrl":"http://host?x=1","expiresAt":1000}`,
		`{"username":"u","token":"t","authorizationHeader":"Bearer t","remoteBaseUrl":"http://user:pw@host","expiresAt":1000}`,
		`{"username":"u","token":"t","authorizationHeader":"Bearer t","remoteBaseUrl":"ftp://host","expiresAt":1000}`,
	} {
		if tok, err := ParseGiteaHTTPToken([]byte(payload)); err == nil {
			t.Errorf("accepted %s as %+v", payload, tok)
		}
	}
}

func TestGiteaTokenIssuedAfterAnUnmountIsNotCachedAgain(t *testing.T) {
	inFlight := make(chan struct{})
	release := make(chan struct{})
	client, _ := tokenBroker(t, func(w http.ResponseWriter, _ *http.Request) {
		close(inFlight)
		<-release
		writeToken(w, "tok-late", "write:repository")
	})
	done := make(chan error, 1)
	go func() {
		_, err := client.EnsureHTTPToken(context.Background(), "alice", EnsureTokenOptions{})
		done <- err
	}()
	<-inFlight
	client.ClearCachedHTTPToken("alice")
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if cached := client.CachedHTTPToken("alice"); cached != nil {
		t.Fatalf("an unmounted user's token was cached again: %+v", cached)
	}
}

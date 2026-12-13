package giteabroker

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func newPipeClient(handler http.Handler) (*http.Client, func()) {
	client := &http.Client{
		Transport: roundTripHandler{handler: handler},
	}
	return client, func() {}
}

type roundTripHandler struct {
	handler http.Handler
}

func (r roundTripHandler) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	r.handler.ServeHTTP(rec, req)
	resp := rec.Result()
	return resp, nil
}

func TestParseAndEnsureHTTPToken(t *testing.T) {
	var calls atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]string
		_ = json.Unmarshal(body, &req)
		switch r.URL.Path {
		case "/internal/gitea/ensure-org":
			w.WriteHeader(http.StatusOK)
		case "/internal/gitea/ensure-system-config-repo":
			w.WriteHeader(http.StatusOK)
		case "/internal/gitea/http-token":
			n := calls.Add(1)
			scopes := []string{"read:repository"}
			if n > 1 {
				scopes = []string{"write:repository"}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"username":            "gw-" + req["slug"],
				"token":               "tok-" + string(rune('0'+n)),
				"authorizationHeader": "Bearer tok-" + string(rune('0'+n)),
				"remoteBaseUrl":       "http://gitea-http.octogee.svc.cluster.local:3000/",
				"expiresAt":           200000.0,
				"scopes":              scopes,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	hc, closeFn := newPipeClient(handler)
	defer closeFn()

	nowMs := int64(1000)
	env := map[string]string{
		"GITEA_ADMIN_BROKER_URL": "http://127.0.0.1:3001",
		"GITEA_URL":              "http://gitea-http.octogee.svc.cluster.local:3000/api/v1",
	}
	client := NewClient(ClientOptions{
		LookupEnv:  func(k string) string { return env[k] },
		HTTPClient: hc,
		Now:        func() int64 { return nowMs },
	})

	ctx := context.Background()
	if err := client.EnsureOwner(ctx, "alice"); err != nil {
		t.Fatalf("EnsureOwner: %v", err)
	}
	if err := client.EnsureSystemConfigRepo(ctx, "alice"); err != nil {
		t.Fatalf("EnsureSystemConfigRepo: %v", err)
	}

	tok1, err := client.EnsureHTTPToken(ctx, "alice", EnsureTokenOptions{})
	if err != nil {
		t.Fatalf("EnsureHTTPToken 1: %v", err)
	}
	if !IsReadOnlyGiteaHTTPToken(tok1) || tok1.RemoteBaseURL != "http://gitea-http.octogee.svc.cluster.local:3000" {
		t.Fatalf("unexpected tok1: %+v", tok1)
	}

	tok2, err := client.EnsureHTTPToken(ctx, "alice", EnsureTokenOptions{})
	if err != nil || tok2.Token != tok1.Token {
		t.Fatalf("expected cached token, got %+v err=%v", tok2, err)
	}

	tok3, err := client.EnsureHTTPToken(ctx, "alice", EnsureTokenOptions{RequireWrite: true})
	if err != nil {
		t.Fatalf("EnsureHTTPToken requireWrite: %v", err)
	}
	if IsReadOnlyGiteaHTTPToken(tok3) || tok3.Token != "tok-2" {
		t.Fatalf("expected refreshed write token, got %+v", tok3)
	}

	nowMs = 196000
	if got := client.CachedHTTPToken("alice"); got != nil {
		t.Fatalf("expected expired cached token to evict, got %+v", got)
	}

	remote, err := GiteaHTTPRemoteURL(func(k string) string { return env[k] }, WorkspaceGiteaOrg("alice"), SystemConfigRepoName())
	if err != nil || remote != "http://gitea-http.octogee.svc.cluster.local:3000/alice/system_config.git" {
		t.Fatalf("remote=%q err=%v", remote, err)
	}
}

func TestParseGiteaHTTPTokenValidation(t *testing.T) {
	badPayloads := []string{
		`[]`,
		`{"username":"u","token":"t","authorizationHeader":"Basic abc","remoteBaseUrl":"http://host/sub","expiresAt":1000}`,
		`{"username":"u\n","token":"t","authorizationHeader":"Basic abc","remoteBaseUrl":"http://host","expiresAt":1000}`,
		`{"username":"u","token":"t","authorizationHeader":"Token abc","remoteBaseUrl":"http://host","expiresAt":1000}`,
	}
	for _, p := range badPayloads {
		if _, err := ParseGiteaHTTPToken([]byte(p)); err == nil {
			t.Fatalf("expected error for payload %s", p)
		}
	}
}

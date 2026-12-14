package publicroutes

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

func TestMattermostBootstrapCORS(t *testing.T) {
	const app = "https://app.example.test"
	const teams = "/api/v4/users/me/teams"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" || r.URL.Path != teams {
			t.Fatal("unexpected upstream request")
		}
		// Mattermost also has CORS enabled for its direct browser clients.
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{
			"Access-Control-Allow-Origin":      {r.Header.Get("Origin")},
			"Access-Control-Allow-Credentials": {"true"},
			"Content-Type":                     {"application/json"},
		}, Body: io.NopCloser(strings.NewReader("[]"))}, nil
	})}
	mux := http.NewServeMux()
	MountClusterRoutes(mux, ClusterMountConfig{MMRestProxyHandler: NewMattermostRestProxyHandler(MattermostProxyDeps{
		MMInternalURL: "https://chat.example.test", HTTPClient: client,
	})})
	handler := server.Wrap(mux, server.Options{AllowedOrigins: []string{app}})
	for _, origin := range []string{app, "https://other.example.test"} {
		req := httptest.NewRequest("GET", teams, nil)
		req.Header.Set("Origin", origin)
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != 200 || w.Body.String() != "[]" || w.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("unexpected upstream response: %d", w.Code)
		}
		for header, expected := range map[string]string{"Access-Control-Allow-Origin": app, "Access-Control-Allow-Credentials": "true"} {
			values := w.Header().Values(header)
			if origin == app && (len(values) != 1 || values[0] != expected) || origin != app && len(values) != 0 {
				t.Errorf("origin %s: unexpected %s %q", origin, header, values)
			}
		}
	}
}

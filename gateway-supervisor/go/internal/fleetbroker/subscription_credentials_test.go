package fleetbroker

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSubscriptionLookupRequiresAuthoritativeEmptyResponse(t *testing.T) {
	for _, tc := range []struct {
		status int
		raw    string
		count  int
	}{
		{200, `{"credentials":[{"provider":"openai","credential":"fixture","secretName":"byosub-test-openai"}]}`, 1},
		{404, `{"error":"not_found"}`, 0},
		{404, "not found", -1}, {404, `{"error":"unavailable"}`, -1},
		{503, `{"error":"not_found"}`, -1}, {200, `{"credentials":[]}`, -1},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "POST" || r.URL.Path != "/internal/byok/byosub-cred" {
				t.Errorf("unexpected route: %s", r.URL.Path)
			}
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.raw)
		}))
		env := map[string]string{"FLEET_BROKER_URL": server.URL, "OCTOGEE_API_SA_TOKEN_PATH": t.TempDir() + "/absent"}
		client := NewClient("gw1", "", ClientOptions{LookupEnv: func(k string) string { return env[k] }})
		result, err := client.FetchSubscriptionCredentials(t.Context(), "octogee-alice-coach")
		server.Close()
		if tc.count < 0 && err == nil || tc.count >= 0 && (err != nil || len(result) != tc.count) {
			t.Fatalf("status=%d count=%d err=%v", tc.status, len(result), err)
		}
	}
}

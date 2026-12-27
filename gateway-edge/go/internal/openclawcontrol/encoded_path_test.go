package openclawcontrol

import (
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
)

func dashboardRequest(t *testing.T, h *assetProxyHarness, requestURI string) *http.Response {
	t.Helper()
	target, err := url.Parse(h.edge.URL)
	if err != nil {
		t.Fatal(err)
	}
	target.Opaque = requestURI
	req := &http.Request{Method: http.MethodGet, URL: target, Header: http.Header{"Cookie": {h.cookie}}, Host: target.Host}
	resp, err := h.edge.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func TestDashboardAllowlistJudgesAndForwardsTheEncodedPath(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	h := startAssetProxy(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.RequestURI)
		mu.Unlock()
		_, _ = w.Write([]byte("ok"))
	}, nil)
	forwarded := []string{
		"/avatar/ops%2Fmain",
		"/__openclaw__/plugin-icon/%40openclaw%2Fdiscord",
		"/__openclaw__/catalog-icon/https%3A%2F%2Fcdn.example.test%2Ficon.svg",
		"/api/users/profile%2Fa%20b/avatar?v=hash%2Fimage",
		"/approve/approval%3A%F0%9F%A6%9E%2Fpercent%25",
		"/chat/octogee-a-coach/" + strings.Repeat("%252e%252e/", 6) + "hooks",
		"/chat/agent%3Amain",
		"/dashboard/agent%3Amain",
		"/settings/agents/agent%3Aone/files",
		"/workboard/city%20scout",
	}
	for _, suffix := range forwarded {
		t.Run("forwards "+suffix, func(t *testing.T) {
			mu.Lock()
			seen = nil
			mu.Unlock()
			resp := dashboardRequest(t, h, "/api/g/gw-1/openclaw"+suffix)
			mu.Lock()
			defer mu.Unlock()
			if resp.StatusCode != http.StatusOK || len(seen) != 1 || seen[0] != "/g/gw-1/openclaw"+suffix {
				t.Fatalf("status %d upstream %q", resp.StatusCode, seen)
			}
		})
	}
	refused := []string{
		"/chat/octogee-a-coach/x%3Ftoken=leak",
		"/chat/octogee-a-coach/%00",
		"/approve/approval%3Aok/extra",
		"/chat/a%00",
		"/chat/a%0d%0a",
		"/chat/a%3Ftoken=x",
		"/workboard/a%23x",
		"/dashboard/a%3Fb",
		"/settings/agents/a/b%0a",
		"/chat/octogee-a-coach/a%23b",
		"/avatar/a%00",
		"/approve/a%0a",
	}
	for _, suffix := range refused {
		t.Run("refuses "+suffix, func(t *testing.T) {
			mu.Lock()
			seen = nil
			mu.Unlock()
			resp := dashboardRequest(t, h, "/api/g/gw-1/openclaw"+suffix)
			mu.Lock()
			defer mu.Unlock()
			if resp.StatusCode != http.StatusNotFound || len(seen) != 0 {
				t.Fatalf("status %d upstream %q", resp.StatusCode, seen)
			}
		})
	}
}

package mobilegateway

import (
	"strings"
	"testing"
)

func TestRouteAcceptsOnlyCanonicalEnrollmentsOnThisGateway(t *testing.T) {
	const id = "2b7d671e-180d-4dab-a486-5224ad783155"
	for url, want := range map[string]string{
		"/g/walter/openclaw/mobile/" + id:                                                    "/",
		"/api/g/walter/openclaw/mobile/" + id + "/__openclaw__/assistant-media?q=1":          "/__openclaw__/assistant-media?q=1",
		"/g/walter/openclaw/mobile/" + id + "?x=1":                                           "/?x=1",
		"/g/walter/openclaw/mobile/" + id + "/__openclaw__/assistant-media?source=a%2Fb.png": "/__openclaw__/assistant-media?source=a%2Fb.png",
	} {
		gotID, got, ok := Route(url, "walter")
		if !ok || gotID != id || got != want {
			t.Fatalf("Route(%q) = %q %q %v, want %q", url, gotID, got, ok, want)
		}
	}
	for _, url := range []string{
		"/g/other/openclaw/mobile/" + id,
		"/g/walter/openclaw/mobile/2B7D671E-180D-4DAB-A486-5224AD783155",
		"/g/walter/openclaw/mobile/2b7d671e-180d-1dab-a486-5224ad783155",
		"/g/walter/openclaw/mobile/" + id + "/../config",
		"/g/walter/openclaw/mobile/" + id + "//outside.example/app.js",
		"/g/walter/openclaw/mobile/" + id + "/\t/outside.example/app.js",
		"/g/walter/openclaw/mobile/" + id + "/a%2fb",
		"/g/walter/openclaw/mobile/" + id + "/a%2e%2e",
		"/g/walter/openclaw/mobile/" + id + "/a\\b",
		"/g/walter/openclaw/mobile/" + id + "/" + strings.Repeat("a", 16400),
	} {
		if _, _, ok := Route(url, "walter"); ok {
			t.Fatalf("Route(%q) accepted", url)
		}
	}
}

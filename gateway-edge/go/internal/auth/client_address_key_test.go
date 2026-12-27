package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestClientAddressKeyGroupsIPv6ByFiftySixBitPrefix(t *testing.T) {
	cases := []struct {
		remote, forwarded string
		hops              int
		want              string
	}{
		{"10.0.0.1:40000", "", 0, "10.0.0.1"},
		{"[2001:db8:1:2ab:1:2:3:4]:40000", "", 0, "2001:db8:1:200::/56"},
		{"[::ffff:10.0.0.1]:40000", "", 0, "10.0.0.1"},
		{"10.0.0.1:40000", "2001:db8:1:2ab::9, 10.0.0.2", 2, "2001:db8:1:200::/56"},
		{"10.0.0.1:40000", "2001:db8:1:2ab::9, 10.0.0.2", 0, "10.0.0.1"},
		{"10.0.0.1:40000", "not-an-address, 10.0.0.2", 2, "not-an-address"},
	}
	for _, tc := range cases {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = tc.remote
		if tc.forwarded != "" {
			r.Header.Set("X-Forwarded-For", tc.forwarded)
		}
		if got := ClientAddressKey(r, tc.hops); got != tc.want {
			t.Errorf("ClientAddressKey(%s, %q, %d) = %q, want %q", tc.remote, tc.forwarded, tc.hops, got, tc.want)
		}
	}
}

func fromAddress(method, path, remoteAddr string) *http.Request {
	r := httptest.NewRequest(method, path, nil)
	r.RemoteAddr = remoteAddr
	return r
}

func TestAuthenticationFailureLimitGroupsIPv6CallersByFiftySixBitPrefix(t *testing.T) {
	h := NewAuthenticationFailureLimit(3, time.Minute, 0).RequireAuthenticatedUID(nil, http.NotFoundHandler())
	status := func(remoteAddr string) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, fromAddress(http.MethodGet, "/api/me", remoteAddr))
		return rec.Code
	}
	for i := range 3 {
		if code := status("[2001:db8:1:200::1]:40000"); code != http.StatusUnauthorized {
			t.Fatalf("failure %d = %d, want 401", i+1, code)
		}
	}
	if code := status("[2001:db8:1:2ff:ffff::9]:40000"); code != http.StatusTooManyRequests {
		t.Fatalf("request from the same /56 = %d, want 429", code)
	}
	if code := status("[2001:db8:1:300::1]:40000"); code != http.StatusUnauthorized {
		t.Fatalf("request from another /56 = %d, want 401", code)
	}
}

func TestDashboardAssetLimiterGroupsIPv6CallersByFiftySixBitPrefix(t *testing.T) {
	h := NewDashboardAssetLimiter(0).Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	const asset = "/api/g/gw-1/openclaw/assets/app.js"
	status := func(remoteAddr string) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, fromAddress(http.MethodGet, asset, remoteAddr))
		return rec.Code
	}
	for i := range 180 {
		if code := status("[2001:db8:1:200::1]:40000"); code != http.StatusOK {
			t.Fatalf("asset %d = %d, want 200", i+1, code)
		}
	}
	if code := status("[2001:db8:1:2ff:ffff::9]:40000"); code != http.StatusTooManyRequests {
		t.Fatalf("asset from the same /56 = %d, want 429", code)
	}
	if code := status("[2001:db8:1:300::1]:40000"); code != http.StatusOK {
		t.Fatalf("asset from another /56 = %d, want 200", code)
	}
}

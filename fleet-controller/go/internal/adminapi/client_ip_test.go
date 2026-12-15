package adminapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestRequestClientIPTrustsTwoProxyHops(t *testing.T) {
	for _, tc := range []struct {
		name      string
		forwarded []string
		want      string
	}{
		{"client seen by the load balancer", []string{"6.6.6.6, 203.0.113.9, 130.211.0.10"}, "203.0.113.9"},
		{"split across header lines", []string{"6.6.6.6", "203.0.113.9, 130.211.0.10"}, "203.0.113.9"},
		{"fewer entries than trusted hops", []string{"198.51.100.7"}, "198.51.100.7"},
		{"no forwarded header", nil, "192.0.2.1"},
		{"blank header", []string{"  "}, "192.0.2.1"},
		{"empty entry at the trusted position", []string{"6.6.6.6, , 130.211.0.10"}, "192.0.2.1"},
		{"padded entry", []string{"6.6.6.6,  203.0.113.9 ,130.211.0.10"}, "203.0.113.9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = "192.0.2.1:4711"
			for _, v := range tc.forwarded {
				req.Header.Add("X-Forwarded-For", v)
			}
			if got := RequestClientIP(req); got != tc.want {
				t.Fatalf("client ip %q, want %q", got, tc.want)
			}
		})
	}
}

func TestClientIPLimitersIgnoreUntrustedForwardedEntries(t *testing.T) {
	now := func() time.Time { return time.UnixMilli(1000) }
	untrusted := func(context.Context, string) (bool, error) { return false, nil }
	for _, tc := range []struct {
		name    string
		limited func(*RateLimiter) http.Handler
	}{
		{"admin pre-auth limiter", func(l *RateLimiter) http.Handler {
			return NewRequireAdminMiddleware(AuthMiddlewareDeps{}, l, nil)(http.NotFoundHandler())
		}},
		{"owner rebuild limiter", func(l *RateLimiter) http.Handler {
			return NewRequireBuilderOwnerRebuild(nil, untrusted, l, nil, nil)(http.NotFoundHandler())
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := tc.limited(NewRateLimiter(1, time.Minute, now))
			send := func(forwarded string) int {
				req := httptest.NewRequest(http.MethodPost, "/", nil)
				req.Header.Set("X-Forwarded-For", forwarded)
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				return rec.Code
			}
			if code := send("6.6.6.6, 203.0.113.9, 130.211.0.10"); code == http.StatusTooManyRequests {
				t.Fatal("first request limited")
			}
			if code := send("7.7.7.7, 203.0.113.9, 130.211.0.10"); code != http.StatusTooManyRequests {
				t.Fatalf("same client with a different leftmost entry got %d, want 429", code)
			}
			if code := send("6.6.6.6, 203.0.113.10, 130.211.0.10"); code == http.StatusTooManyRequests {
				t.Fatal("a different client shares the limit")
			}
		})
	}
}

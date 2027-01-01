package connections

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestConnectCSRFCookieAttrs(t *testing.T) {
	cases := []struct {
		name       string
		target     string
		proto      string
		useTLS     bool
		wantName   string
		wantSecure bool
	}{
		{"plain http localhost", "http://localhost:3001/api/connect/github/auth-url", "", false, connectCSRFCookieLoopback, false},
		{"plain http 127.0.0.1", "http://127.0.0.1:8080/api/connect/github/auth-url", "", false, connectCSRFCookieLoopback, false},
		{"plain http ipv6 loopback", "http://[::1]:8080/api/connect/github/auth-url", "", false, connectCSRFCookieLoopback, false},
		{"https localhost url scheme", "https://localhost:3001/api/connect/github/auth-url", "", false, connectCSRFCookieSecure, true},
		{"localhost forwarded https", "http://localhost:3001/api/connect/github/auth-url", "https", false, connectCSRFCookieSecure, true},
		{"localhost tls", "http://localhost:3001/api/connect/github/auth-url", "", true, connectCSRFCookieSecure, true},
		{"non-loopback plain http stays secure", "http://api.octogee.com/api/connect/github/auth-url", "", false, connectCSRFCookieSecure, true},
		{"lookalike localhost host stays secure", "http://localhost.evil.example/api/connect/github/auth-url", "", false, connectCSRFCookieSecure, true},
		{"relative httptest request stays secure", "/api/connect/github/auth-url", "", false, connectCSRFCookieSecure, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.target, nil)
			if tc.proto != "" {
				req.Header.Set("X-Forwarded-Proto", tc.proto)
			}
			if tc.useTLS {
				req.TLS = &tls.ConnectionState{}
			}
			rec := httptest.NewRecorder()
			setConnectCSRFCookie(rec, req, "nonce-value", connectCSRFMaxAgeSeconds)
			cookies := rec.Result().Cookies()
			if len(cookies) != 1 {
				t.Fatalf("got %d cookies, want 1", len(cookies))
			}
			c := cookies[0]
			if c.Name != tc.wantName || c.Secure != tc.wantSecure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.MaxAge != connectCSRFMaxAgeSeconds {
				t.Fatalf("unexpected cookie %+v", c)
			}
		})
	}
}

func TestOAuthCallbackRejectsMissingOrMismatchedCSRFCookie(t *testing.T) {
	now := time.Unix(1700000000, 0)
	const secret = "test-connect-state-secret"
	const nonce = "csrf-nonce-for-callback-test"
	state := signConnectState(secret, connectState{
		UID:       "u-alice",
		Connector: "github",
		ReturnURL: "/settings",
		Nonce:     "flow-nonce-1",
		CSRFHash:  hashConnectCSRF(nonce),
		ExpiresAt: now.Add(10 * time.Minute).Unix(),
	})
	exchanges := 0
	h := NewHandler(Deps{
		Now: func() time.Time { return now },
		Getenv: func(k string) string {
			switch k {
			case "CONNECT_STATE_SECRET":
				return secret
			case "APP_URL":
				return "https://app.example.org"
			default:
				return ""
			}
		},
		Client: &http.Client{Transport: modelTransport(func(*http.Request) (*http.Response, error) {
			exchanges++
			t.Fatal("provider token exchange must not be called when CSRF check fails")
			return nil, nil
		})},
	})

	cases := []struct {
		name   string
		target string
		cookie *http.Cookie
	}{
		{"missing cookie on https", "https://api.example.org/api/connect/github/callback?code=c1&state=" + url.QueryEscape(state), nil},
		{"mismatched cookie on https", "https://api.example.org/api/connect/github/callback?code=c1&state=" + url.QueryEscape(state), &http.Cookie{Name: connectCSRFCookieSecure, Value: "different-nonce"}},
		{"non-host cookie rejected on https", "https://api.example.org/api/connect/github/callback?code=c1&state=" + url.QueryEscape(state), &http.Cookie{Name: connectCSRFCookieLoopback, Value: nonce}},
		{"oversized cookie rejected", "https://api.example.org/api/connect/github/callback?code=c1&state=" + url.QueryEscape(state), &http.Cookie{Name: connectCSRFCookieSecure, Value: strings.Repeat("a", connectCSRFMaxValueLen+1)}},
		{"missing cookie on plain http loopback", "http://127.0.0.1:3001/api/connect/github/callback?code=c1&state=" + url.QueryEscape(state), nil},
		{"mismatched cookie on plain http loopback", "http://127.0.0.1:3001/api/connect/github/callback?code=c1&state=" + url.QueryEscape(state), &http.Cookie{Name: connectCSRFCookieLoopback, Value: "wrong"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.target, nil)
			if tc.cookie != nil {
				req.AddCookie(tc.cookie)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403: %s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "invalid_csrf") {
				t.Fatalf("body = %s, want invalid_csrf", rec.Body.String())
			}
			if len(rec.Result().Cookies()) != 0 {
				t.Fatalf("expected no Set-Cookie on CSRF rejection, got %+v", rec.Result().Cookies())
			}
		})
	}
	if exchanges != 0 {
		t.Fatalf("exchanges = %d, want 0", exchanges)
	}

	legacyState := signConnectState(secret, connectState{
		UID:       "u-alice",
		Connector: "github",
		ReturnURL: "/settings",
		Nonce:     "flow-nonce-2",
		ExpiresAt: now.Add(10 * time.Minute).Unix(),
	})
	req := httptest.NewRequest(http.MethodGet, "https://api.example.org/api/connect/github/callback?code=c1&state="+url.QueryEscape(legacyState), nil)
	req.AddCookie(&http.Cookie{Name: connectCSRFCookieSecure, Value: nonce})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound || !strings.Contains(rec.Header().Get("Location"), "connect_error=invalid_state") {
		t.Fatalf("legacy state without csrfHash = %d %s, want 302 invalid_state", rec.Code, rec.Header().Get("Location"))
	}
}

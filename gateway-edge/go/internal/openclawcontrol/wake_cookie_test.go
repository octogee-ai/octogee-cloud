package openclawcontrol

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func parseSetCookies(t *testing.T, headers []string) map[string]*http.Cookie {
	t.Helper()
	resp := &http.Response{Header: http.Header{"Set-Cookie": headers}}
	out := make(map[string]*http.Cookie, len(headers))
	for _, c := range resp.Cookies() {
		out[c.Name] = c
	}
	return out
}

func verifyWakeCookieToken(t *testing.T, token string, secret []byte) wakeSessionCookieClaims {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		t.Fatalf("expected 2-part token, got %q", token)
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(parts[0]))
	expectedSig := mac.Sum(nil)
	gotSig, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode sig: %v", err)
	}
	if !hmac.Equal(gotSig, expectedSig) {
		t.Fatalf("HMAC signature mismatch for token %q", token)
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	var claims wakeSessionCookieClaims
	if err := json.Unmarshal(raw, &claims); err != nil {
		t.Fatalf("unmarshal claims: %v", err)
	}
	return claims
}

type wakeCookieRoundTripFunc func(*http.Request) (*http.Response, error)

func (f wakeCookieRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type wakeTestBroker struct {
	resp *RedemptionResponse
}

func (b *wakeTestBroker) Redeem(context.Context, string, string, string, string) (*RedemptionResponse, error) {
	return b.resp, nil
}

func (b *wakeTestBroker) Authorize(context.Context, string, string, string) (bool, error) {
	return true, nil
}

func TestWakeSessionCookieEmittedWhenSecretConfigured(t *testing.T) {
	now := time.Unix(1_798_220_000, 0).UTC()
	absExp := now.Add(45 * time.Minute)
	rawSecret := "wake-hmac-shared-secret-0123456789"

	cases := []struct {
		name           string
		envSecret      string
		expectedSecret []byte
	}{
		{
			name:           "raw secret",
			envSecret:      rawSecret,
			expectedSecret: []byte(rawSecret),
		},
		{
			name:           "base64 prefixed secret",
			envSecret:      "base64:" + base64.StdEncoding.EncodeToString([]byte(rawSecret)),
			expectedSecret: []byte(rawSecret),
		},
		{
			name:           "hex prefixed secret",
			envSecret:      "hex:" + hex.EncodeToString([]byte(rawSecret)),
			expectedSecret: []byte(rawSecret),
		},
		{
			name:           "comma-separated rotation list uses first key",
			envSecret:      rawSecret + ",older-rotated-secret",
			expectedSecret: []byte(rawSecret),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstreamStatus := http.StatusOK
			client := &http.Client{
				Transport: wakeCookieRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: upstreamStatus,
						Header:     http.Header{"Content-Type": {"application/javascript"}},
						Body:       http.NoBody,
					}, nil
				}),
			}
			broker := &wakeTestBroker{
				resp: &RedemptionResponse{
					UID:           "user-alice",
					GatewayID:     "gw-sleep-1",
					WorkspaceSlug: "alice",
					RevisionID:    "gw-sleep-1",
					ExpiresAt:     absExp.UnixMilli(),
				},
			}
			surf, err := NewSurface(SurfaceOptions{
				GatewayID:    "gw-sleep-1",
				RevisionID:   "gw-sleep-1",
				GatewayClass: "isolated",
				AppOrigin:    "https://app.example.com",
				APIOrigin:    "https://api.example.com",
				UpstreamBase: &url.URL{Scheme: "http", Host: "127.0.0.1:18789"},
				Sessions:     NewSessionManager(nil, SessionIdleTimeout, func() time.Time { return now }),
				Broker:       broker,
				Client:       client,
				Getenv: func(k string) string {
					if k == WakeSessionHMACSecretEnvName {
						return tc.envSecret
					}
					return ""
				},
				LoadGatewayToken: func(context.Context, string) (string, error) {
					return "gw-tok", nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			h := surf.HTTPHandler(2)

			assertBothCookies := func(rec *httptest.ResponseRecorder) string {
				t.Helper()
				hdrs := rec.Header().Values("Set-Cookie")
				if len(hdrs) != 2 {
					t.Fatalf("expected 2 Set-Cookie headers, got %d: %v", len(hdrs), hdrs)
				}
				// First Set-Cookie remains __Secure-octogee-openclaw for callers using Header().Get("Set-Cookie").
				if !strings.HasPrefix(hdrs[0], SessionCookieName+"=") {
					t.Fatalf("expected first Set-Cookie to be %s, got %q", SessionCookieName, hdrs[0])
				}
				cookies := parseSetCookies(t, hdrs)
				wake := cookies[WakeSessionCookieName]
				if wake == nil {
					t.Fatalf("missing %s cookie in %v", WakeSessionCookieName, hdrs)
				}
				if wake.Path != "/g/gw-sleep-1" {
					t.Fatalf("wake cookie path = %q, want /g/gw-sleep-1", wake.Path)
				}
				if !wake.HttpOnly || !wake.Secure || wake.SameSite != http.SameSiteLaxMode {
					t.Fatalf("unexpected wake cookie flags: HttpOnly=%v Secure=%v SameSite=%v", wake.HttpOnly, wake.Secure, wake.SameSite)
				}
				if wake.MaxAge != int(absExp.Sub(now)/time.Second) {
					t.Fatalf("wake cookie MaxAge = %d, want %d", wake.MaxAge, int(absExp.Sub(now)/time.Second))
				}
				claims := verifyWakeCookieToken(t, wake.Value, tc.expectedSecret)
				if claims.GatewayID != "gw-sleep-1" || claims.UID != "user-alice" || claims.Exp != absExp.Unix() {
					t.Fatalf("unexpected wake cookie claims: %+v", claims)
				}
				return strings.SplitN(hdrs[0], ";", 2)[0]
			}

			// 1. Launch issues both cookies.
			launchRec := httptest.NewRecorder()
			h.ServeHTTP(launchRec, httptest.NewRequest(http.MethodGet, "/api/g/gw-sleep-1/openclaw/launch/"+strings.Repeat("b", 43), nil))
			if launchRec.Code != http.StatusSeeOther {
				t.Fatalf("launch status = %d, want 303", launchRec.Code)
			}
			sessionPair := assertBothCookies(launchRec)

			// 2. Normal 200 asset proxy touches both cookies.
			upstreamStatus = http.StatusOK
			assetReq := httptest.NewRequest(http.MethodGet, "/api/g/gw-sleep-1/openclaw/assets/app.js", nil)
			assetReq.Header.Set("Cookie", sessionPair)
			assetRec := httptest.NewRecorder()
			h.ServeHTTP(assetRec, assetReq)
			if assetRec.Code != http.StatusOK {
				t.Fatalf("asset status = %d, want 200", assetRec.Code)
			}
			assertBothCookies(assetRec)

			// 3. 206 partial-response rejection path also touches both cookies.
			upstreamStatus = http.StatusPartialContent
			partialReq := httptest.NewRequest(http.MethodGet, "/api/g/gw-sleep-1/openclaw/assets/app.js", nil)
			partialReq.Header.Set("Cookie", sessionPair)
			partialRec := httptest.NewRecorder()
			h.ServeHTTP(partialRec, partialReq)
			if partialRec.Code != http.StatusBadGateway {
				t.Fatalf("partial status = %d, want 502", partialRec.Code)
			}
			assertBothCookies(partialRec)
		})
	}
}

func TestWakeSessionCookieOmittedWhenSecretUnset(t *testing.T) {
	client := &http.Client{
		Transport: wakeCookieRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/javascript"}},
				Body:       http.NoBody,
			}, nil
		}),
	}
	surf, err := NewSurface(SurfaceOptions{
		GatewayID:    "gw-1",
		RevisionID:   "gw-1",
		GatewayClass: "isolated",
		AppOrigin:    "https://app.example.com",
		APIOrigin:    "https://api.example.com",
		UpstreamBase: &url.URL{Scheme: "http", Host: "127.0.0.1:18789"},
		Broker:       &fakeControlBroker{},
		Client:       client,
		Getenv:       func(string) string { return "" },
		LoadGatewayToken: func(context.Context, string) (string, error) {
			return "gw-tok", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	h := surf.HTTPHandler(2)

	launchRec := httptest.NewRecorder()
	h.ServeHTTP(launchRec, httptest.NewRequest(http.MethodGet, "/api/g/gw-1/openclaw/launch/"+strings.Repeat("c", 43), nil))
	if launchRec.Code != http.StatusSeeOther {
		t.Fatalf("launch status = %d, want 303", launchRec.Code)
	}
	if hdrs := launchRec.Header().Values("Set-Cookie"); len(hdrs) != 1 || !strings.HasPrefix(hdrs[0], SessionCookieName+"=") {
		t.Fatalf("expected only %s when secret unset, got %v", SessionCookieName, hdrs)
	}
	sessionPair := strings.SplitN(launchRec.Header().Get("Set-Cookie"), ";", 2)[0]

	assetReq := httptest.NewRequest(http.MethodGet, "/api/g/gw-1/openclaw/assets/app.js", nil)
	assetReq.Header.Set("Cookie", sessionPair)
	assetRec := httptest.NewRecorder()
	h.ServeHTTP(assetRec, assetReq)
	if assetRec.Code != http.StatusOK {
		t.Fatalf("asset status = %d, want 200", assetRec.Code)
	}
	if hdrs := assetRec.Header().Values("Set-Cookie"); len(hdrs) != 1 || !strings.HasPrefix(hdrs[0], SessionCookieName+"=") {
		t.Fatalf("expected only %s on asset proxy when secret unset, got %v", SessionCookieName, hdrs)
	}
}

func TestParseWakeHMACSecretSkipsMalformedPrefixedSecrets(t *testing.T) {
	if got := parseWakeHMACSecret("base64:!!!not-base64!!!"); got != nil {
		t.Fatalf("expected nil for invalid base64 secret, got %q", string(got))
	}
	if got := parseWakeHMACSecret("hex:zzzz"); got != nil {
		t.Fatalf("expected nil for invalid hex secret, got %q", string(got))
	}
	if got := parseWakeHMACSecret("base64:!!!bad!!!,hex:" + hex.EncodeToString([]byte("good-key"))); string(got) != "good-key" {
		t.Fatalf("expected fallback to next valid key in rotation list, got %q", string(got))
	}
}

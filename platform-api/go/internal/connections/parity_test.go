package connections

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func signConnectState(secret string, payload connectState) string {
	raw, _ := json.Marshal(payload)
	body := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = io.WriteString(mac, body)
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return body + "." + sig
}

func TestConnectStateRoundTripAndRejections(t *testing.T) {
	now := time.Unix(1700000000, 0)
	d := Deps{
		Now: func() time.Time { return now },
		Getenv: func(k string) string {
			if k == "CONNECT_STATE_SECRET" {
				return "test-connect-state-secret-for-hmac"
			}
			return ""
		},
	}

	validCSRFHash := hashConnectCSRF("csrf-nonce-fixture")
	valid := signConnectState("test-connect-state-secret-for-hmac", connectState{
		UID:       "u-alice",
		Connector: "github",
		ReturnURL: "/settings/account#connections",
		Nonce:     "nonce-1234567890abcdef",
		CSRFHash:  validCSRFHash,
		ExpiresAt: now.Add(10 * time.Minute).Unix(),
	})
	got, ok := d.readState("github", valid)
	if !ok || got.UID != "u-alice" || got.Connector != "github" || got.ReturnURL != "/settings/account#connections" || got.Nonce != "nonce-1234567890abcdef" || got.CSRFHash != validCSRFHash {
		t.Fatalf("readState roundtrip = (%+v, %v)", got, ok)
	}

	parts := strings.SplitN(valid, ".", 2)
	tamperedRaw, _ := json.Marshal(connectState{
		UID:       "u-attacker",
		Connector: "github",
		ReturnURL: "/settings/account#connections",
		Nonce:     "nonce-1234567890abcdef",
		CSRFHash:  validCSRFHash,
		ExpiresAt: now.Add(10 * time.Minute).Unix(),
	})
	tampered := base64.RawURLEncoding.EncodeToString(tamperedRaw) + "." + parts[1]
	if _, ok := d.readState("github", tampered); ok {
		t.Fatal("accepted tampered uid")
	}
	if _, ok := d.readState("github", parts[0]+".AAAA"); ok {
		t.Fatal("accepted tampered signature")
	}
	if _, ok := d.readState("github", "not-a-state"); ok {
		t.Fatal("accepted malformed state without dot")
	}
	if _, ok := d.readState("github", parts[0]); ok {
		t.Fatal("accepted unsigned legacy state")
	}
	if _, ok := d.readState("google", valid); ok {
		t.Fatal("accepted connector mismatch")
	}

	missingCSRF := signConnectState("test-connect-state-secret-for-hmac", connectState{
		UID:       "u-alice",
		Connector: "github",
		ReturnURL: "/d",
		Nonce:     "n-1",
		ExpiresAt: now.Add(10 * time.Minute).Unix(),
	})
	if _, ok := d.readState("github", missingCSRF); ok {
		t.Fatal("accepted state without csrfHash")
	}

	expired := signConnectState("test-connect-state-secret-for-hmac", connectState{
		UID:       "u-alice",
		Connector: "github",
		ReturnURL: "/d",
		Nonce:     "n-1",
		CSRFHash:  validCSRFHash,
		ExpiresAt: now.Add(-time.Minute).Unix(),
	})
	if _, ok := d.readState("github", expired); ok {
		t.Fatal("accepted expired state")
	}

	wrongSecret := signConnectState("other-secret", connectState{
		UID:       "u-alice",
		Connector: "github",
		ReturnURL: "/d",
		Nonce:     "n-1",
		CSRFHash:  validCSRFHash,
		ExpiresAt: now.Add(10 * time.Minute).Unix(),
	})
	if _, ok := d.readState("github", wrongSecret); ok {
		t.Fatal("accepted state signed with different secret")
	}

	oversized := strings.Repeat("a", 8193) + ".sig"
	if _, ok := d.readState("github", oversized); ok {
		t.Fatal("accepted oversized state")
	}

	noSecret := Deps{Now: func() time.Time { return now }, Getenv: func(string) string { return "" }}
	if _, ok := noSecret.readState("github", valid); ok {
		t.Fatal("accepted state without CONNECT_STATE_SECRET")
	}
}

func TestReturnURL(t *testing.T) {
	d := Deps{Getenv: func(string) string { return "https://app.example.com" }}
	cases := []struct {
		raw  string
		want string
	}{
		{"/@me/account#connections", "https://app.example.com/@me/account#connections"},
		{"/p?tab=files#x", "https://app.example.com/p?tab=files#x"},
		{"/w/me/files", "https://app.example.com/w/me/files"},
		{"https://app.example.com/dashboard", "https://app.example.com/dashboard"},
		{"HTTPS://APP.EXAMPLE.COM/settings", "https://app.example.com/settings"},
		{"//evil.com/x", "https://app.example.com/dashboard"},
		{"//evil.com", "https://app.example.com/dashboard"},
		{"/\\evil.com", "https://app.example.com/dashboard"},
		{"/\\\\evil.com", "https://app.example.com/dashboard"},
		{"https://evil.com/phish", "https://app.example.com/dashboard"},
		{"http://app.example.com/settings", "https://app.example.com/dashboard"},
		{"https://app.example.com@evil.example", "https://app.example.com/dashboard"},
		{"javascript:bad", "https://app.example.com/dashboard"},
		{"/%2Fevil.com", "https://app.example.com/dashboard"},
		{"https://app.example.com:81/settings", "https://app.example.com/dashboard"},
		{"https://app.example.com:81", "https://app.example.com/dashboard"},
	}
	for _, tc := range cases {
		if got := d.returnURL(tc.raw).String(); got != tc.want {
			t.Errorf("returnURL(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestValidateKeyParity(t *testing.T) {
	validAnt := "sk-ant-api03-abcdefghijklmnopqrstuvwxyz0123456789-ABCDEFGHIJKLMNOP"
	validOpenAI := "sk-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	cases := []struct {
		name     string
		provider string
		body     map[string]any
		wantKey  string
		wantErr  bool
	}{
		{"anthropic valid", "anthropic", map[string]any{"apiKey": validAnt}, validAnt, false},
		{"anthropic rejects sk-proj", "anthropic", map[string]any{"apiKey": "sk-proj-abc123def456ghi789jkl012mno345pqr678"}, "", true},
		{"anthropic rejects short", "anthropic", map[string]any{"apiKey": "sk-ant-short"}, "", true},
		{"openai valid", "openai", map[string]any{"apiKey": validOpenAI}, validOpenAI, false},
		{"openai sk-proj", "openai", map[string]any{"apiKey": "sk-proj-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1234"}, "sk-proj-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1234", false},
		{"openai sk-svcacct", "openai", map[string]any{"apiKey": "sk-svcacct-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, "sk-svcacct-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", false},
		{"openai trims whitespace", "openai", map[string]any{"apiKey": "  " + validOpenAI + "  "}, validOpenAI, false},
		{"openai rejects missing sk-", "openai", map[string]any{"apiKey": "not-an-openai-key-format-at-all-just-random"}, "", true},
		{"openai rejects anthropic key", "openai", map[string]any{"apiKey": validAnt}, "", true},
		{"openai rejects short", "openai", map[string]any{"apiKey": "sk-x"}, "", true},
		{"openai rejects inner space", "openai", map[string]any{"apiKey": "sk-aaaaaaaaaaaaaaaaaaaa bb has space ccccccccc"}, "", true},
		{"compat gsk", "openai-compatible", map[string]any{"apiKey": "gsk_abc123XYZ"}, "gsk_abc123XYZ", false},
		{"compat trims", "openai-compatible", map[string]any{"apiKey": "  gsk_xyz  "}, "gsk_xyz", false},
		{"compat empty", "openai-compatible", map[string]any{"apiKey": "   "}, "", true},
		{"compat inner space", "openai-compatible", map[string]any{"apiKey": "valid prefix has space"}, "", true},
		{"invalid baseUrl query", "openai-compatible", map[string]any{"apiKey": "gsk_x", "baseUrl": "https://api.example.com/v1?foo=1"}, "", true},
		{"invalid baseUrl fragment", "openai-compatible", map[string]any{"apiKey": "gsk_x", "baseUrl": "https://api.example.com/v1#frag"}, "", true},
		{"invalid baseUrl userinfo", "openai-compatible", map[string]any{"apiKey": "gsk_x", "baseUrl": "https://user:pass@api.example.com/v1"}, "", true},
		{"compat https baseUrl", "openai-compatible", map[string]any{"apiKey": "gsk_x", "baseUrl": "https://api.example.com/v1"}, "gsk_x", false},
		{"compat plain http baseUrl", "openai-compatible", map[string]any{"apiKey": "gsk_x", "baseUrl": "http://api.example.com/v1"}, "", true},
		{"anthropic with a baseUrl", "anthropic", map[string]any{"apiKey": validAnt, "baseUrl": "https://api.example.com/v1"}, "", true},
		{"openai with a baseUrl", "openai", map[string]any{"apiKey": validOpenAI, "baseUrl": "https://api.example.com/v1"}, "", true},
		{"openrouter with a baseUrl", "openrouter", map[string]any{"apiKey": validOpenAI, "baseUrl": "https://api.example.com/v1"}, "", true},
		{"grok with a baseUrl", "grok", map[string]any{"apiKey": validOpenAI, "baseUrl": "https://api.example.com/v1"}, "", true},
		{"minimax with a baseUrl", "minimax", map[string]any{"apiKey": validOpenAI, "baseUrl": "https://api.example.com/v1"}, "", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key, why := validateKey(tc.provider, tc.body)
			if tc.wantErr {
				if why == "" {
					t.Fatalf("expected error, got key=%q", key)
				}
				return
			}
			if why != "" || key != tc.wantKey {
				t.Fatalf("got (%q, %q), want (%q, \"\")", key, why, tc.wantKey)
			}
		})
	}
}

func TestProbeKeyRoutingAndRedaction(t *testing.T) {
	var lastMethod, lastURL string
	var lastHeaders http.Header
	var nextStatus int
	var nextBody string

	d := Deps{
		Client: &http.Client{Transport: modelTransport(func(r *http.Request) (*http.Response, error) {
			lastMethod = r.Method
			lastURL = r.URL.String()
			lastHeaders = r.Header.Clone()
			return &http.Response{
				StatusCode: nextStatus,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(nextBody)),
			}, nil
		})},
	}

	nextStatus, nextBody = 200, `{"id":"msg_1"}`
	if st, detail := d.probeKey(t.Context(), "anthropic", "sk-ant-xxx", ""); st != 200 || detail != "" || lastMethod != http.MethodPost || lastURL != "https://api.anthropic.com/v1/messages" || lastHeaders.Get("x-api-key") != "sk-ant-xxx" {
		t.Fatalf("anthropic probe = (%d, %q) %s %s", st, detail, lastMethod, lastURL)
	}

	for _, tc := range []struct {
		provider string
		wantURL  string
	}{
		{"openai", "https://api.openai.com/v1/models"},
		{"openrouter", "https://openrouter.ai/api/v1/models"},
		{"grok", "https://api.x.ai/v1/models"},
		{"minimax", "https://api.minimax.io/v1/models"},
	} {
		nextStatus, nextBody = 200, `{"data":[]}`
		if st, detail := d.probeKey(t.Context(), tc.provider, "provider-key", "https://ignored.example.com/v1"); st != 200 || detail != "" || lastMethod != http.MethodGet || lastURL != tc.wantURL || lastHeaders.Get("Authorization") != "Bearer provider-key" {
			t.Fatalf("%s probe = (%d, %q) %s %s", tc.provider, st, detail, lastMethod, lastURL)
		}
	}

	if st, detail := d.probeKey(t.Context(), "openai-compatible", "x", ""); st != 0 || !strings.Contains(detail, "baseUrl") {
		t.Fatalf("missing baseUrl = (%d, %q)", st, detail)
	}

	nextStatus, nextBody = 401, `{"error":{"type":"authentication_error","message":"bad key sk-secret-value"}}`
	if st, detail := d.probeKey(t.Context(), "openai", "sk-secret-value", ""); st != 401 || strings.Contains(detail, "sk-secret-value") || detail != "authentication_error" {
		t.Fatalf("401 redaction = (%d, %q)", st, detail)
	}

	nextStatus, nextBody = 429, `{"error":{"type":"rate_limit_error"}}`
	if st, detail := d.probeKey(t.Context(), "openai", "sk-tok", ""); st != 429 || detail != "rate_limit_error" {
		t.Fatalf("429 classification = (%d, %q)", st, detail)
	}
}

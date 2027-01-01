package connectors

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
)

type fakeStore struct {
	current *platformstate.UserSecret
	race    bool
}

func (s *fakeStore) Get(context.Context, string, string) (*platformstate.UserSecret, error) {
	return s.current, nil
}
func (s *fakeStore) UpdateConnectorTokens(_ context.Context, _ string, original platformstate.UserSecret, access, refresh string, detail map[string]any) error {
	original.EncryptedAccessToken = &access
	original.EncryptedRefreshToken = &refresh
	original.Detail = detail
	s.current = &original
	if s.race {
		return &platformstate.FenceMismatchError{}
	}
	return nil
}

type provider func(*http.Request) (*http.Response, error)

func (p provider) RoundTrip(r *http.Request) (*http.Response, error) { return p(r) }

func TestFreshToken(t *testing.T) {
	enc, err := secretstore.NewRootKeyEncryptor("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=")
	if err != nil {
		t.Fatal(err)
	}
	encrypt := func(value string) *string {
		raw, err := enc.Encrypt(t.Context(), value, "")
		if err != nil {
			t.Fatal(err)
		}
		return &raw
	}
	for _, id := range []string{"google", "github", "microsoft"} {
		t.Run(id, func(t *testing.T) {
			s := &fakeStore{current: &platformstate.UserSecret{SecretID: id, Kind: "connector", EncryptedAccessToken: encrypt("old"), EncryptedRefreshToken: encrypt("refresh+&"), Detail: map[string]any{"test": true, "tokens": map[string]any{"expiresAt": int64(61000)}}}, race: id == "google"}
			calls := 0
			r := Reader{Store: s, Encryptor: enc, Now: func() time.Time { return time.UnixMilli(1000) }, Getenv: func(string) string { return "fixture" }, Client: &http.Client{Transport: provider(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.String() != tokenURLs[id] || r.Method != "POST" || r.FormValue("grant_type") != "refresh_token" || r.FormValue("refresh_token") != "refresh+&" {
					t.Error("wrong provider request")
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"access_token":"new","refresh_token":"rotated","expires_in":3600}`))}, nil
			})}}
			for range 2 {
				value, reason, err := r.ReadFreshToken(t.Context(), "u1", id)
				if value != "new" || reason != "" || err != nil {
					t.Fatalf("failed refresh: %s %v", reason, err)
				}
			}
			refreshAAD, err := ConnectorRefreshTokenAAD("u1", id)
			if err != nil {
				t.Fatal(err)
			}
			refresh, err := DecryptConnectorSecret(t.Context(), enc, *s.current.EncryptedRefreshToken, refreshAAD)
			if err != nil || refresh != "rotated" || calls != 1 || s.current.Detail["test"] != true {
				t.Error("refresh output lost or duplicated")
			}
			s.current.Detail["tokens"] = map[string]any{"expiresAt": 1}
			s.current.EncryptedRefreshToken = nil
			if value, reason, err := r.ReadFreshToken(t.Context(), "u1", id); value != "" || reason != "reauth_required" || err != nil {
				t.Error("stale credential was not rejected")
			}
		})
	}
}

func TestRevokeForDeletion(t *testing.T) {
	enc, err := secretstore.NewRootKeyEncryptor("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=")
	if err != nil {
		t.Fatal(err)
	}
	refresh, err := enc.Encrypt(t.Context(), "fixture refresh", "")
	if err != nil {
		t.Fatal(err)
	}
	store := &fakeStore{current: &platformstate.UserSecret{Kind: "connector", EncryptedRefreshToken: &refresh}}
	calls := 0
	reader := &Reader{Store: store, Encryptor: enc, Client: &http.Client{Transport: provider(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.String() != "https://oauth2.googleapis.com/revoke" || r.Method != "POST" || r.FormValue("token") != "fixture refresh" {
			t.Fatal("unexpected provider revoke")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}}
	if err := reader.RevokeForDeletion(t.Context(), "u1"); err != nil {
		t.Fatal(err)
	}
	store.current = nil
	if err := reader.RevokeForDeletion(t.Context(), "u1"); err != nil || calls != 1 {
		t.Fatal(calls, err)
	}
}

func TestConnectorTokenAADBindingAndLegacyV1Fallback(t *testing.T) {
	enc, err := secretstore.NewRootKeyEncryptor("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=")
	if err != nil {
		t.Fatal(err)
	}
	// Legacy v1 ciphertexts (encrypted with empty context) must still decrypt cleanly and upgrade to v2 AAD on refresh.
	legacyAccess, err := enc.Encrypt(t.Context(), "legacy-access", "")
	if err != nil {
		t.Fatal(err)
	}
	legacyRefresh, err := enc.Encrypt(t.Context(), "legacy-refresh", "")
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeStore{
		current: &platformstate.UserSecret{
			SecretID:              "github",
			Kind:                  "connector",
			EncryptedAccessToken:  &legacyAccess,
			EncryptedRefreshToken: &legacyRefresh,
			Detail:                map[string]any{"tokens": map[string]any{"expiresAt": int64(200000)}},
		},
	}
	r := Reader{
		Store:     s,
		Encryptor: enc,
		Now:       func() time.Time { return time.UnixMilli(1000) },
		Getenv:    func(string) string { return "fixture" },
		Client: &http.Client{Transport: provider(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"v2-access","refresh_token":"v2-refresh","expires_in":3600}`)),
			}, nil
		})},
	}

	// 1. Fresh legacy v1 access token decrypts seamlessly.
	val, reason, err := r.ReadFreshToken(t.Context(), "u1", "github")
	if err != nil || reason != "" || val != "legacy-access" {
		t.Fatalf("legacy v1 fresh read failed: val=%q reason=%q err=%v", val, reason, err)
	}

	// 2. By default (OCTOGEE_CONNECTOR_TOKEN_AAD_WRITE unset), refreshed tokens write aes256gcm:v2: per-user/connector/column AAD.
	rDefault := Reader{
		Store:     s,
		Encryptor: enc,
		Now:       r.Now,
		Client:    r.Client,
		Getenv: func(k string) string {
			if k == "OCTOGEE_CONNECTOR_TOKEN_AAD_WRITE" {
				return ""
			}
			return "fixture"
		},
	}
	s.current.Detail["tokens"] = map[string]any{"expiresAt": int64(1000)}
	val, reason, err = rDefault.ReadFreshToken(t.Context(), "u1", "github")
	if err != nil || reason != "" || val != "v2-access" {
		t.Fatalf("default AAD-enabled refresh failed: val=%q reason=%q err=%v", val, reason, err)
	}
	if !strings.HasPrefix(*s.current.EncryptedAccessToken, "aes256gcm:v2:") || !strings.HasPrefix(*s.current.EncryptedRefreshToken, "aes256gcm:v2:") {
		t.Fatalf("expected default writes (unset env) to write aes256gcm:v2:, got access=%q refresh=%q", *s.current.EncryptedAccessToken, *s.current.EncryptedRefreshToken)
	}

	// 3. Explicit OCTOGEE_CONNECTOR_TOKEN_AAD_WRITE=false keeps refreshed tokens at aes256gcm:v1: for rollback compatibility.
	rV1 := Reader{
		Store:     s,
		Encryptor: enc,
		Now:       r.Now,
		Client:    r.Client,
		Getenv: func(k string) string {
			if k == "OCTOGEE_CONNECTOR_TOKEN_AAD_WRITE" {
				return "false"
			}
			return "fixture"
		},
	}
	s.current.Detail["tokens"] = map[string]any{"expiresAt": int64(1000)}
	val, reason, err = rV1.ReadFreshToken(t.Context(), "u1", "github")
	if err != nil || reason != "" || val != "v2-access" {
		t.Fatalf("explicit rollback-safe refresh failed: val=%q reason=%q err=%v", val, reason, err)
	}
	if !strings.HasPrefix(*s.current.EncryptedAccessToken, "aes256gcm:v1:") || !strings.HasPrefix(*s.current.EncryptedRefreshToken, "aes256gcm:v1:") {
		t.Fatalf("expected OCTOGEE_CONNECTOR_TOKEN_AAD_WRITE=false to write aes256gcm:v1:, got access=%q refresh=%q", *s.current.EncryptedAccessToken, *s.current.EncryptedRefreshToken)
	}
	if oldPodPlain, err := enc.Decrypt(t.Context(), *s.current.EncryptedAccessToken, ""); err != nil || oldPodPlain != "v2-access" {
		t.Fatalf("expected previous-release pod (empty context) to decrypt explicit v1 write: %q %v", oldPodPlain, err)
	}

	// 4. Explicit OCTOGEE_CONNECTOR_TOKEN_AAD_WRITE=true writes aes256gcm:v2: per-user/connector/column AAD.
	rAAD := Reader{
		Store:     s,
		Encryptor: enc,
		Now:       r.Now,
		Client:    r.Client,
		Getenv: func(k string) string {
			if k == "OCTOGEE_CONNECTOR_TOKEN_AAD_WRITE" {
				return "true"
			}
			return "fixture"
		},
	}
	s.current.Detail["tokens"] = map[string]any{"expiresAt": int64(1000)}
	val, reason, err = rAAD.ReadFreshToken(t.Context(), "u1", "github")
	if err != nil || reason != "" || val != "v2-access" {
		t.Fatalf("AAD-enabled refresh failed: val=%q reason=%q err=%v", val, reason, err)
	}
	if !strings.HasPrefix(*s.current.EncryptedAccessToken, "aes256gcm:v2:") || !strings.HasPrefix(*s.current.EncryptedRefreshToken, "aes256gcm:v2:") {
		t.Fatalf("expected OCTOGEE_CONNECTOR_TOKEN_AAD_WRITE=true to write aes256gcm:v2:, got access=%q refresh=%q", *s.current.EncryptedAccessToken, *s.current.EncryptedRefreshToken)
	}

	// 5. Context-aware reader (even with write flag off!) reads v2 tokens for the right user/column and rejects swaps!
	s.current.Detail["tokens"] = map[string]any{"expiresAt": int64(200000)}
	if got, reason, err := rV1.ReadFreshToken(t.Context(), "u1", "github"); err != nil || reason != "" || got != "v2-access" {
		t.Fatalf("expected v2 reader (with write flag off) to decrypt valid v2 ciphertext: got=%q reason=%q err=%v", got, reason, err)
	}
	if _, _, err := rV1.ReadFreshToken(t.Context(), "u2", "github"); err == nil {
		t.Fatal("expected cross-user AAD mismatch error when reading u1's connector token as u2")
	}
	swapped := *s.current.EncryptedRefreshToken
	s.current.EncryptedAccessToken = &swapped
	if _, _, err := rV1.ReadFreshToken(t.Context(), "u1", "github"); err == nil {
		t.Fatal("expected cross-column AAD mismatch error when refresh_token ciphertext is swapped into access_token")
	}

	// 6. Verify explicit false (case-insensitive with whitespace) disables AAD write while unset/empty enables it.
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"", true},
		{"   ", true},
		{"true", true},
		{"TRUE", true},
		{"false", false},
		{" FALSE ", false},
	} {
		got := ConnectorTokenAADWriteEnabled(func(string) string { return tc.raw })
		if got != tc.want {
			t.Errorf("ConnectorTokenAADWriteEnabled(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}

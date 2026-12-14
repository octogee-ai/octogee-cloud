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
			refresh, err := enc.Decrypt(t.Context(), *s.current.EncryptedRefreshToken, "")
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

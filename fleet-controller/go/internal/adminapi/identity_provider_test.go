package adminapi

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/k8sauth"
)

const (
	testIssuer   = "https://issuer.example"
	testAudience = "admin-ui"
)

type testKeySet struct {
	keys    []map[string]any
	control string
	status  int
	reads   int
}

func (k *testKeySet) client() *http.Client {
	return &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		k.reads++
		body, _ := json.Marshal(map[string]any{"keys": k.keys})
		status := k.status
		if status == 0 {
			status = http.StatusOK
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Cache-Control": {k.control}}, Body: io.NopCloser(bytes.NewReader(body))}, nil
	})}
}

func newTestRSAKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func rsaJWK(kid string, key *rsa.PrivateKey) map[string]any {
	return map[string]any{
		"kty": "RSA", "kid": kid, "alg": "RS256", "use": "sig",
		"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
	}
}

func signTestES256JWT(t *testing.T, key *ecdsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	header, _ := json.Marshal(map[string]any{"alg": "ES256", "kid": kid})
	payload, _ := json.Marshal(claims)
	input := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	sum := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, key, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func claimsWith(base, change map[string]any) map[string]any {
	out := maps.Clone(base)
	for name, value := range change {
		if value == nil {
			delete(out, name)
			continue
		}
		out[name] = value
	}
	return out
}

func TestOIDCSignInAcceptsOnlyCurrentTokensOfItsIssuerAndAudience(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	trusted, foreign := newTestRSAKey(t), newTestRSAKey(t)
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keys := &testKeySet{control: "max-age=300", keys: []map[string]any{
		rsaJWK("rsa", trusted),
		{
			"kty": "EC", "crv": "P-256", "kid": "ec", "use": "sig",
			"x": base64.RawURLEncoding.EncodeToString(ec.X.FillBytes(make([]byte, 32))),
			"y": base64.RawURLEncoding.EncodeToString(ec.Y.FillBytes(make([]byte, 32))),
		},
		claimsWith(rsaJWK("encryption", trusted), map[string]any{"use": "enc"}),
	}}
	provider, err := NewJWKSOIDCIdentityProvider(JWKSOIDCOptions{
		Issuer: testIssuer, Audience: testAudience, JWKSURI: testIssuer + "/jwks.json",
		HTTPClient: keys.client(), Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	valid := map[string]any{
		"iss": testIssuer, "aud": testAudience, "sub": "u1", "exp": now.Add(time.Hour).Unix(),
		"email": " Owner@Example.com ", "email_verified": true,
	}
	good := signTestRS256JWT(t, trusted, "rsa", valid)
	parts := strings.Split(good, ".")
	otherPayload, _ := json.Marshal(claimsWith(valid, map[string]any{"sub": "u2"}))
	unsigned := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	symmetric := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","kid":"rsa"}`))
	with := func(change map[string]any) string {
		return signTestRS256JWT(t, trusted, "rsa", claimsWith(valid, change))
	}

	for _, tc := range []struct {
		name  string
		token string
		want  *VerifiedIdentity
	}{
		{"RS256 with a verified email", good, &VerifiedIdentity{OwnerID: "u1", Email: "owner@example.com"}},
		{"ES256 with several audiences", signTestES256JWT(t, ec, "ec", claimsWith(valid, map[string]any{"aud": []string{"other", testAudience}})), &VerifiedIdentity{OwnerID: "u1", Email: "owner@example.com"}},
		{"an unverified email is left out", with(map[string]any{"email_verified": false}), &VerifiedIdentity{OwnerID: "u1"}},
		{"an email nobody vouches for is left out", with(map[string]any{"email_verified": nil}), &VerifiedIdentity{OwnerID: "u1"}},
		{"another issuer", with(map[string]any{"iss": "https://elsewhere.example"}), nil},
		{"another audience", with(map[string]any{"aud": "other"}), nil},
		{"no audience", with(map[string]any{"aud": nil}), nil},
		{"an audience list without this one", with(map[string]any{"aud": []string{"other"}}), nil},
		{"expired at this instant", with(map[string]any{"exp": now.Unix()}), nil},
		{"no expiry", with(map[string]any{"exp": nil}), nil},
		{"an expiry that is not a number", with(map[string]any{"exp": "9999999999"}), nil},
		{"not valid yet", with(map[string]any{"nbf": now.Add(time.Minute).Unix()}), nil},
		{"no subject", with(map[string]any{"sub": nil}), nil},
		{"a blank subject", with(map[string]any{"sub": "  "}), nil},
		{"signed by another key", signTestRS256JWT(t, foreign, "rsa", valid), nil},
		{"signed by a key published for encryption", signTestRS256JWT(t, trusted, "encryption", valid), nil},
		{"changed after it was signed", parts[0] + "." + base64.RawURLEncoding.EncodeToString(otherPayload) + "." + parts[2], nil},
		{"alg none", unsigned + "." + parts[1] + ".AA", nil},
		{"a symmetric algorithm", symmetric + "." + parts[1] + "." + parts[2], nil},
		{"no signature", parts[0] + "." + parts[1] + ".", nil},
		{"not a token", "not-a-token", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := provider.VerifyBearer(context.Background(), tc.token)
			if tc.want == nil {
				if err == nil || got != (VerifiedIdentity{}) {
					t.Fatalf("accepted as %+v", got)
				}
				return
			}
			if err != nil || got != *tc.want {
				t.Fatalf("got %+v, %v; want %+v", got, err, *tc.want)
			}
		})
	}
}

func TestGoogleSignInMakesOnlyListedVerifiedEmailsOperators(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	key := newTestRSAKey(t)
	keys := &testKeySet{control: "max-age=300", keys: []map[string]any{rsaJWK("g", key)}}
	provider, err := IdentityFromEnvironment(map[string]string{
		"FLEET_GOOGLE_CLIENT_ID": "client", "FLEET_OPERATOR_EMAILS": " Owner@Example.com , second@example.com ",
	}, keys.client(), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	valid := map[string]any{
		"iss": "https://accounts.google.com", "aud": "client", "sub": "1", "exp": now.Add(time.Hour).Unix(),
		"email": "OWNER@example.com", "email_verified": true,
	}
	for _, tc := range []struct {
		name   string
		change map[string]any
		want   *VerifiedIdentity
	}{
		{"listed, in another case", nil, &VerifiedIdentity{OwnerID: "owner@example.com", Email: "owner@example.com", Operator: true, OperatorOnly: true}},
		{"Google's short issuer", map[string]any{"iss": "accounts.google.com"}, &VerifiedIdentity{OwnerID: "owner@example.com", Email: "owner@example.com", Operator: true, OperatorOnly: true}},
		{"not listed", map[string]any{"email": "guest@example.com"}, &VerifiedIdentity{OwnerID: "guest@example.com", Email: "guest@example.com", OperatorOnly: true}},
		{"listed but not verified", map[string]any{"email_verified": false}, nil},
		{"verified said as text", map[string]any{"email_verified": "true"}, nil},
		{"no email", map[string]any{"email": nil}, nil},
		{"another client", map[string]any{"aud": "other"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := provider.VerifyBearer(context.Background(), signTestRS256JWT(t, key, "g", claimsWith(valid, tc.change)))
			if tc.want == nil {
				if err == nil {
					t.Fatalf("accepted as %+v", got)
				}
				return
			}
			if err != nil || got != *tc.want {
				t.Fatalf("got %+v, %v; want %+v", got, err, *tc.want)
			}
		})
	}
}

func TestOIDCSignInFollowsKeyRotationWithoutLettingUnknownKeysDriveFetches(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	first, second := newTestRSAKey(t), newTestRSAKey(t)
	keys := &testKeySet{control: "public, max-age=3600", keys: []map[string]any{rsaJWK("first", first)}}
	provider, err := NewJWKSOIDCIdentityProvider(JWKSOIDCOptions{
		Issuer: testIssuer, Audience: testAudience, JWKSURI: testIssuer + "/jwks.json",
		HTTPClient: keys.client(), Now: func() time.Time { return now }, ForcedRefreshCooldown: 30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	claims := map[string]any{"iss": testIssuer, "aud": testAudience, "sub": "u1", "exp": now.Add(48 * time.Hour).Unix()}
	verify := func(token string, accepted bool, reads int) {
		t.Helper()
		if _, err := provider.VerifyBearer(context.Background(), token); (err == nil) != accepted {
			t.Fatalf("accepted=%v, error %v", err == nil, err)
		}
		if keys.reads != reads {
			t.Fatalf("read the key set %d times, want %d", keys.reads, reads)
		}
	}
	old, rotated := signTestRS256JWT(t, first, "first", claims), signTestRS256JWT(t, second, "second", claims)
	verify(old, true, 1)
	verify(old, true, 1)

	keys.keys = []map[string]any{rsaJWK("second", second)}
	for range 5 {
		verify(rotated, false, 1)
	}
	now = now.Add(30 * time.Second)
	verify(rotated, true, 2)
	verify(old, false, 2)

	now = now.Add(time.Hour)
	keys.status = http.StatusServiceUnavailable
	verify(rotated, false, 3)
	keys.status = http.StatusOK
	verify(rotated, true, 4)
}

func TestSignInSettingsRefusePartialOrUnsafeConfiguration(t *testing.T) {
	oidc := map[string]string{"FLEET_OIDC_ISSUER": testIssuer, "FLEET_OIDC_AUDIENCE": testAudience, "FLEET_OIDC_JWKS_URI": testIssuer + "/jwks.json"}
	google := map[string]string{"FLEET_GOOGLE_CLIENT_ID": "client", "FLEET_OPERATOR_EMAILS": "owner@example.com"}
	_, operatorKey := generateTestOperatorKeys(t)
	set := func(base map[string]string, name, value string) map[string]string {
		out := maps.Clone(base)
		out[name] = value
		return out
	}
	for _, tc := range []struct {
		name    string
		env     map[string]string
		issuers []string
	}{
		{"nothing", map[string]string{}, nil},
		{"a public key that is no key", map[string]string{"FLEET_OPERATOR_PUBLIC_KEY": "nonsense"}, nil},
		{"Google without operators", set(google, "FLEET_OPERATOR_EMAILS", " , "), nil},
		{"operators without Google", set(google, "FLEET_GOOGLE_CLIENT_ID", ""), nil},
		{"OIDC without an issuer", set(oidc, "FLEET_OIDC_ISSUER", ""), nil},
		{"OIDC without an audience", set(oidc, "FLEET_OIDC_AUDIENCE", " "), nil},
		{"OIDC without keys", set(oidc, "FLEET_OIDC_JWKS_URI", ""), nil},
		{"keys over plain http", set(oidc, "FLEET_OIDC_JWKS_URI", "http://issuer.example/jwks.json"), nil},
		{"keys from a loopback look-alike", set(oidc, "FLEET_OIDC_JWKS_URI", "http://localhost.example/jwks.json"), nil},
		{"keys from a file", set(oidc, "FLEET_OIDC_JWKS_URI", "file:///etc/jwks.json"), nil},
		{"operator key", map[string]string{"FLEET_OPERATOR_PUBLIC_KEY": operatorKey}, []string{k8sauth.OperatorKeyIssuer}},
		{"Google", google, []string{"accounts.google.com", "https://accounts.google.com"}},
		{"OIDC", oidc, []string{testIssuer}},
		{"OIDC with loopback keys", set(oidc, "FLEET_OIDC_JWKS_URI", "http://127.0.0.1:8080/jwks.json"), []string{testIssuer}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider, err := IdentityFromEnvironment(tc.env, nil, nil)
			if tc.issuers == nil {
				if err == nil {
					t.Fatalf("accepted issuers %v", provider.Issuers())
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := slices.Sorted(slices.Values(provider.Issuers())); !slices.Equal(got, tc.issuers) {
				t.Fatalf("issuers = %v, want %v", got, tc.issuers)
			}
		})
	}
}

func TestCombinedSignInAsksOnlyTheProviderOfTheTokensIssuer(t *testing.T) {
	token := func(claims map[string]any) string {
		raw, _ := json.Marshal(claims)
		return "h." + base64.RawURLEncoding.EncodeToString(raw) + ".s"
	}
	provider := func(issuer string, err error) IdentityProvider {
		return IdentityProviderFunc{IssuerList: []string{issuer}, Fn: func(context.Context, string) (VerifiedIdentity, error) {
			return VerifiedIdentity{OwnerID: issuer}, err
		}}
	}
	rejected := errors.New("signature rejected")
	combined, err := CombineIdentityProviders(provider("a", nil), provider("b", rejected))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := combined.VerifyBearer(context.Background(), token(map[string]any{"iss": "a"})); err != nil || got.OwnerID != "a" {
		t.Fatalf("got %+v, %v", got, err)
	}
	if _, err := combined.VerifyBearer(context.Background(), token(map[string]any{"iss": "b"})); !errors.Is(err, rejected) {
		t.Fatalf("a refusal by the token's own provider was not final: %v", err)
	}
	for _, bearer := range []string{token(map[string]any{"iss": "c"}), token(map[string]any{}), token(map[string]any{"iss": 1}), "opaque", "h.!.s"} {
		if got, err := combined.VerifyBearer(context.Background(), bearer); err == nil {
			t.Fatalf("accepted %q as %+v", bearer, got)
		}
	}
	if _, err := CombineIdentityProviders(); err == nil {
		t.Fatal("ran without any provider")
	}
}

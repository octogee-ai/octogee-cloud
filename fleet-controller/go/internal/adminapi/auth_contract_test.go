package adminapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/k8sauth"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type recordingUserLookup struct {
	users map[string]*platformstate.PlatformUserRecord
	err   error
	reads int
}

func (l *recordingUserLookup) GetUserRecord(_ context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	l.reads++
	return l.users[uid], l.err
}

func stubIdentity(ident VerifiedIdentity, err error) IdentityProvider {
	return IdentityProviderFunc{Fn: func(context.Context, string) (VerifiedIdentity, error) { return ident, err }}
}

func TestAdminAuthRefusals(t *testing.T) {
	admin := "admin"
	for _, tc := range []struct {
		name      string
		header    string
		identity  IdentityProvider
		lookupErr error
		want      int
		wantReads int
	}{
		{"non-bearer credential", "Basic YWRtaW4=", stubIdentity(VerifiedIdentity{OwnerID: "admin-uid"}, nil), nil, http.StatusUnauthorized, 0},
		{"unverifiable token", "Bearer forged", stubIdentity(VerifiedIdentity{}, errors.New("bad signature")), nil, http.StatusUnauthorized, 0},
		{"operator-only provider without operator", "Bearer t", stubIdentity(VerifiedIdentity{OwnerID: "admin-uid", OperatorOnly: true}, nil), nil, http.StatusForbidden, 0},
		{"verified identity with no account", "Bearer t", stubIdentity(VerifiedIdentity{OwnerID: "stranger"}, nil), nil, http.StatusForbidden, 1},
		{"role lookup failure", "Bearer t", stubIdentity(VerifiedIdentity{OwnerID: "admin-uid"}, nil), errors.New("database unavailable"), http.StatusInternalServerError, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookup := &recordingUserLookup{users: map[string]*platformstate.PlatformUserRecord{"admin-uid": {UID: "admin-uid", Role: &admin}}, err: tc.lookupErr}
			reached := false
			mw := NewRequireAdminMiddleware(AuthMiddlewareDeps{Identity: tc.identity, UserLookup: lookup}, nil, nil)
			h := mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
			req := httptest.NewRequest(http.MethodGet, "/gateways", nil)
			req.Header.Set("Authorization", tc.header)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want || reached || lookup.reads != tc.wantReads {
				t.Fatalf("status %d reached %t reads %d, want %d with %d reads", rec.Code, reached, lookup.reads, tc.want, tc.wantReads)
			}
		})
	}
}

func TestAdminAuthRejectsInternalServiceKey(t *testing.T) {
	fixtureKey := t.Name()
	lookup := &recordingUserLookup{}
	reached := false
	mw := NewRequireAdminMiddleware(AuthMiddlewareDeps{
		InternalServiceKey: fixtureKey,
		Identity:           stubIdentity(VerifiedIdentity{}, errors.New("bad token")),
		UserLookup:         lookup,
	}, nil, nil)
	h := mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))

	for _, tc := range []struct {
		name string
		auth string
	}{
		{"internal key only", ""},
		{"internal key with invalid bearer", "Bearer invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/gateways", nil)
			req.Header.Set("X-Internal-Service-Key", fixtureKey)
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized || reached || lookup.reads != 0 {
				t.Fatalf("status %d reached %t reads %d, want 401 with 0 reads", rec.Code, reached, lookup.reads)
			}
		})
	}
}

func TestBuilderOwnerRebuildRefusals(t *testing.T) {
	owner := VerifiedIdentity{OwnerID: "actual-owner"}
	trusted := func(context.Context, string) (bool, error) { return true, nil }
	for _, tc := range []struct {
		name     string
		service  string
		owner    string
		identity VerifiedIdentity
		review   func(context.Context, string) (bool, error)
		want     int
	}{
		{"missing owner credential", "projected", "", owner, trusted, http.StatusUnauthorized},
		{"service review unavailable", "projected", "Bearer user", owner, func(context.Context, string) (bool, error) { return false, errors.New("apiserver down") }, http.StatusServiceUnavailable},
		{"operator credential", "projected", "Bearer user", VerifiedIdentity{OwnerID: "ops@example.com", Operator: true}, trusted, http.StatusForbidden},
		{"operator-only provider", "projected", "Bearer user", VerifiedIdentity{OwnerID: "ops@example.com", OperatorOnly: true}, trusted, http.StatusForbidden},
		{"verified owner", "projected", "Bearer user", owner, trusted, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var actor ActorInfo
			mw := NewRequireBuilderOwnerRebuild(stubIdentity(tc.identity, nil), tc.review, nil, nil, nil)
			h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				actor, _ = ActorFromRequest(r)
				w.WriteHeader(http.StatusOK)
			}))
			req := httptest.NewRequest(http.MethodPost, "/prepare", nil)
			req.Header.Set("X-Octogee-Owner-Rebuild-Service", tc.service)
			if tc.owner != "" {
				req.Header.Set("Authorization", tc.owner)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status %d want %d", rec.Code, tc.want)
			}
			if tc.want == http.StatusOK && (actor.UID != "actual-owner" || actor.IsAdmin) {
				t.Fatalf("owner rebuild actor %+v", actor)
			}
		})
	}
}

func TestBuilderOwnerProductReview(t *testing.T) {
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte("reviewer"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		username  string
		audiences []any
		want      bool
	}{
		{"product service account", "system:serviceaccount:octogee:octogee-product-api", []any{builderOwnerRebuildAudience}, true},
		{"other namespace", "system:serviceaccount:other:octogee-product-api", []any{builderOwnerRebuildAudience}, false},
		{"other audience", "system:serviceaccount:octogee:octogee-product-api", []any{"octogee-api"}, false},
		{"other service account", "system:serviceaccount:octogee:gateway", []any{builderOwnerRebuildAudience}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reviewer := k8sauth.NewKubernetesTokenReviewer(k8sauth.KubernetesTokenReviewerOptions{
				Audience:          builderOwnerRebuildAudience,
				ReviewerTokenPath: tokenPath,
				Transport: func(context.Context, k8sauth.TokenReviewHTTPRequest) (k8sauth.TokenReviewHTTPResponse, error) {
					return k8sauth.TokenReviewHTTPResponse{Status: 201, Body: map[string]any{"status": map[string]any{
						"authenticated": true, "audiences": tc.audiences, "user": map[string]any{"username": tc.username},
					}}}, nil
				},
			})
			got, err := NewBuilderOwnerProductReview("octogee", reviewer)(context.Background(), "projected")
			if err != nil || got != tc.want {
				t.Fatalf("review %t err %v, want %t", got, err, tc.want)
			}
		})
	}
	if _, err := NewBuilderOwnerProductReview("octogee", nil)(context.Background(), "projected"); err == nil {
		t.Fatal("missing reviewer must not trust the Product credential")
	}
}

func TestAdminCORSAllowsLocalOriginsOnlyWhenTurnedOnAndExact(t *testing.T) {
	for _, tc := range []struct {
		local   bool
		origin  string
		allowed bool
	}{
		{true, "http://localhost:4322", true},
		{false, "http://localhost:4322", false},
		{true, "https://localhost:4322", false},
		{true, "http://127.0.0.1:4322", false},
		{true, "http://localhost.example.com:80", false},
	} {
		h := CORSMiddleware([]string{"https://app.example.com"}, tc.local, http.NotFoundHandler())
		req := httptest.NewRequest(http.MethodOptions, "/api/admin/gateways", nil)
		req.Header.Set("Origin", tc.origin)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		want := ""
		if tc.allowed {
			want = tc.origin
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != want {
			t.Errorf("local origins %t, origin %s: allows %q", tc.local, tc.origin, got)
		}
	}
}

func TestAdminCORSAllowsFirebaseAppCheckHeader(t *testing.T) {
	h := CORSMiddleware([]string{"https://app.example.com"}, false, http.NotFoundHandler())
	req := httptest.NewRequest(http.MethodOptions, "/api/admin/gateways", nil)
	req.Header.Set("Origin", "https://app.example.com")
	req.Header.Set("Access-Control-Request-Method", http.MethodGet)
	req.Header.Set("Access-Control-Request-Headers", "authorization,content-type,x-firebase-appcheck")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d, want 204", rec.Code)
	}
	allowHeaders := rec.Header().Get("Access-Control-Allow-Headers")
	if !strings.Contains(allowHeaders, "X-Firebase-AppCheck") {
		t.Fatalf("Access-Control-Allow-Headers missing X-Firebase-AppCheck: %q", allowHeaders)
	}
}

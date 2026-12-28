package middleware

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func signingFixture(t *testing.T) (*httptest.Server, *atomic.Int32, func(map[string]any) []string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	var fetches atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("unexpected bearer on key lookup")
		}
		fetches.Add(1)
		w.Header().Set("Cache-Control", "public, max-age=60")
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []jwk{{Kid: "k", Kty: "RSA", Alg: "RS256", Use: "sig", N: enc(key.N.Bytes()), E: "AQAB"}}})
	}))
	t.Cleanup(srv.Close)
	return srv, &fetches, func(claims map[string]any) []string {
		t.Helper()
		header := enc([]byte(`{"alg":"RS256","kid":"k"}`))
		body, _ := json.Marshal(claims)
		parts := []string{header, enc(body), ""}
		digest := sha256.Sum256([]byte(header + "." + parts[1]))
		sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
		if err != nil {
			t.Fatal(err)
		}
		parts[2] = enc(sig)
		return parts
	}
}

func activeUserLookup(uid string) func(context.Context, string) (*platformstate.PlatformUserRecord, error) {
	slug := "ws-" + uid
	return func(_ context.Context, requested string) (*platformstate.PlatformUserRecord, error) {
		if requested != uid {
			return nil, nil
		}
		return &platformstate.PlatformUserRecord{
			UID:  uid,
			Slug: &slug,
		}, nil
	}
}

func TestConfiguredUserIdentity(t *testing.T) {
	srv, fetches, sign := signingFixture(t)
	now := time.Now()
	verifier, err := NewUserVerifier(UserVerifierOptions{
		Issuer:     "https://issuer.example.test",
		Audience:   "audience",
		JWKSURI:    srv.URL,
		HTTPClient: srv.Client(),
		Clock:      func() time.Time { return now },
		LookupUser: activeUserLookup("fixture"),
	})
	if err != nil {
		t.Fatalf("NewUserVerifier failed: %v", err)
	}

	nowUnix := now.Unix()
	for _, tc := range []struct {
		name    string
		changes map[string]any
		valid   bool
	}{
		{"matching", nil, true},
		{"audiences", map[string]any{"aud": []string{"another", "audience"}}, true},
		{"wrong issuer", map[string]any{"iss": "other"}, false},
		{"wrong audience", map[string]any{"aud": "other"}, false},
		{"expired", map[string]any{"exp": nowUnix - 10}, false},
		{"not yet valid", map[string]any{"nbf": nowUnix + 60}, false},
		{"missing identity", map[string]any{"sub": ""}, false},
	} {
		claims := map[string]any{
			"iss":       "https://issuer.example.test",
			"aud":       "audience",
			"sub":       "fixture",
			"exp":       nowUnix + 900,
			"auth_time": nowUnix,
			"email":     "fixture@example.test",
			"admin":     true,
		}
		for k, value := range tc.changes {
			claims[k] = value
		}
		token := strings.Join(sign(claims), ".")
		user, vErr := verifier(t.Context(), token)
		if tc.valid != (vErr == nil) || tc.valid && (user.UID != "fixture" || user.Email != "" || user.IsAdmin || user.AuthTime == nil || *user.AuthTime != nowUnix) {
			t.Fatalf("%s verification failure user=%+v err=%v", tc.name, user, vErr)
		}
	}
	if fetches.Load() != 1 {
		t.Fatalf("JWKS calls: %d", fetches.Load())
	}
	t.Setenv("USER_IDENTITY_VERIFY_URL", "")
	t.Setenv("USER_OIDC_ISSUER", "https://issuer.example.test")
	t.Setenv("USER_OIDC_AUDIENCE", "")
	if _, err := UserVerifierFromEnv(nil); err == nil {
		t.Error("partial OIDC configuration accepted")
	}
}

func TestPluggableRevocationCheckerAndCaching(t *testing.T) {
	srv, _, sign := signingFixture(t)
	now := time.Unix(1_700_000_100, 0)

	var calls atomic.Int32
	var currentStatus RevocationStatus
	var currentErr error

	inner := RevocationCheckerFunc(func(_ context.Context, rawToken, subject string) (RevocationStatus, error) {
		calls.Add(1)
		if rawToken == "" || subject != "uid-123" {
			return RevocationStatus{}, ErrIdentityService
		}
		return currentStatus, currentErr
	})
	cached := NewCachedRevocationChecker(inner, CachedRevocationOptions{
		TTL:        15 * time.Second,
		MaxEntries: 8,
		Now:        func() time.Time { return now },
	})

	verifier, err := NewUserVerifier(UserVerifierOptions{
		Issuer:            "https://idp.example.test",
		Audience:          "aud-1",
		JWKSURI:           srv.URL,
		HTTPClient:        srv.Client(),
		Clock:             func() time.Time { return now },
		RevocationChecker: cached,
		LookupUser:        activeUserLookup("uid-123"),
	})
	if err != nil {
		t.Fatalf("NewUserVerifier failed: %v", err)
	}

	makeToken := func(iat, authTime int64) string {
		return strings.Join(sign(map[string]any{
			"iss":       "https://idp.example.test",
			"aud":       "aud-1",
			"sub":       "uid-123",
			"iat":       iat,
			"auth_time": authTime,
			"exp":       now.Unix() + 900,
		}), ".")
	}

	// 1. Valid subject: first call checks revocation, second within TTL hits cache.
	currentStatus = RevocationStatus{ValidSince: 1_700_000_050}
	fresh := makeToken(now.Unix()-10, now.Unix()-10)
	if u, err := verifier(t.Context(), fresh); err != nil || u.UID != "uid-123" {
		t.Fatalf("expected valid token to pass, got user=%+v err=%v", u, err)
	}
	if _, err := verifier(t.Context(), fresh); err != nil || calls.Load() != 1 {
		t.Fatalf("expected cached revocation hit (calls=%d), err=%v", calls.Load(), err)
	}

	// 2. Older token minted before validSince is rejected immediately using cached status.
	old := makeToken(1_700_000_040, 1_700_000_040)
	if _, err := verifier(t.Context(), old); err == nil || errors.Is(err, ErrIdentityService) {
		t.Fatalf("expected revoked token to fail with credential error, got %v", err)
	}

	// 3. Advance past TTL and revoke all prior tokens.
	now = now.Add(20 * time.Second)
	currentStatus = RevocationStatus{ValidSince: 1_700_000_110}
	if _, err := verifier(t.Context(), fresh); err == nil || errors.Is(err, ErrIdentityService) {
		t.Fatalf("expected post-revocation token to fail with credential error, got %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected revocation re-check after TTL, calls=%d", calls.Load())
	}

	// 4. Disabled subject rejected even for a brand-new token.
	now = now.Add(20 * time.Second)
	currentStatus = RevocationStatus{Disabled: true}
	newer := makeToken(now.Unix()-1, now.Unix()-1)
	if _, err := verifier(t.Context(), newer); err == nil || errors.Is(err, ErrIdentityService) {
		t.Fatalf("expected disabled subject to fail with credential error, got %v", err)
	}

	// 5. Upstream error fails closed and is NOT cached.
	now = now.Add(20 * time.Second)
	currentStatus = RevocationStatus{}
	currentErr = ErrIdentityService
	if _, err := verifier(t.Context(), newer); !errors.Is(err, ErrIdentityService) {
		t.Fatalf("expected fail-closed ErrIdentityService, got %v", err)
	}
	currentErr = nil
	if _, err := verifier(t.Context(), newer); err != nil {
		t.Fatalf("expected recovery without stale error cache, got %v", err)
	}
}

func TestHTTPRevocationCheckerGenericJSON(t *testing.T) {
	var statusCode atomic.Int32
	statusCode.Store(http.StatusOK)
	var responseBody atomic.Value
	responseBody.Store(`{"subject":"uid-42","disabled":false,"validSince":1700000050}`)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("Authorization") != "Bearer svc-token" {
			t.Errorf("unexpected authorization header %q", r.Header.Get("Authorization"))
		}
		var reqBody struct {
			Token   string `json:"token"`
			Subject string `json:"subject"`
		}
		if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil || reqBody.Token == "" || reqBody.Subject == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		code := int(statusCode.Load())
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		if code == http.StatusOK {
			_, _ = w.Write([]byte(responseBody.Load().(string)))
		}
	}))
	t.Cleanup(srv.Close)

	checker, err := NewHTTPRevocationChecker(srv.URL, srv.Client(), func(context.Context) (string, error) {
		return "svc-token", nil
	})
	if err != nil {
		t.Fatalf("NewHTTPRevocationChecker failed: %v", err)
	}

	// Numeric validSince
	st, err := checker.Check(t.Context(), "raw.jwt.token", "uid-42")
	if err != nil || st.Disabled || st.ValidSince != 1_700_000_050 {
		t.Fatalf("unexpected status=%+v err=%v", st, err)
	}

	// String validSince
	responseBody.Store(`{"disabled":true,"validSince":"1700000099"}`)
	st, err = checker.Check(t.Context(), "raw.jwt.token", "uid-42")
	if err != nil || !st.Disabled || st.ValidSince != 1_700_000_099 {
		t.Fatalf("unexpected string-validSince status=%+v err=%v", st, err)
	}

	// Empty JSON object {} must fail closed (missing required disabled field)
	responseBody.Store(`{}`)
	if _, err := checker.Check(t.Context(), "raw.jwt.token", "uid-42"); !errors.Is(err, ErrIdentityService) {
		t.Fatalf("expected ErrIdentityService on empty JSON {}, got %v", err)
	}

	// Unknown fields (e.g. legacy Identity Toolkit {users:[...]}) must fail closed
	responseBody.Store(`{"users":[{"localId":"uid-42","disabled":false}]}`)
	if _, err := checker.Check(t.Context(), "raw.jwt.token", "uid-42"); !errors.Is(err, ErrIdentityService) {
		t.Fatalf("expected ErrIdentityService on unknown fields, got %v", err)
	}

	// Trailing garbage after first JSON object must fail closed
	responseBody.Store(`{"disabled":false}{"extra":1}`)
	if _, err := checker.Check(t.Context(), "raw.jwt.token", "uid-42"); !errors.Is(err, ErrIdentityService) {
		t.Fatalf("expected ErrIdentityService on trailing JSON, got %v", err)
	}

	// Mismatched subject fails closed with ErrIdentityService
	responseBody.Store(`{"subject":"other-user","disabled":false}`)
	if _, err := checker.Check(t.Context(), "raw.jwt.token", "uid-42"); !errors.Is(err, ErrIdentityService) {
		t.Fatalf("expected ErrIdentityService on mismatched subject, got %v", err)
	}

	// 404 returns credential error
	statusCode.Store(http.StatusNotFound)
	if _, err := checker.Check(t.Context(), "raw.jwt.token", "uid-42"); err == nil || errors.Is(err, ErrIdentityService) {
		t.Fatalf("expected credential error on 404, got %v", err)
	}

	// 503 fails closed with ErrIdentityService
	statusCode.Store(http.StatusServiceUnavailable)
	if _, err := checker.Check(t.Context(), "raw.jwt.token", "uid-42"); !errors.Is(err, ErrIdentityService) {
		t.Fatalf("expected ErrIdentityService on 503, got %v", err)
	}
}

func TestGoogleIdentityToolkitRevocationCheckerAndBoundedCache(t *testing.T) {
	now := time.Unix(1_700_000_100, 0)
	var responseLocalID string
	var validSince string
	var disabled bool
	lookupStatus := http.StatusOK

	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			if r.URL.String() != "https://identity.example.test/v1/accounts:lookup" {
				rec.WriteHeader(http.StatusNotFound)
				return rec.Result(), nil
			}
			if r.Header.Get("Authorization") != "Bearer gcp-access-tok" {
				t.Errorf("missing bearer token on accounts:lookup: %q", r.Header.Get("Authorization"))
			}
			if lookupStatus != http.StatusOK {
				rec.WriteHeader(lookupStatus)
				return rec.Result(), nil
			}
			rec.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(rec).Encode(map[string]any{
				"users": []map[string]any{
					{"localId": responseLocalID, "validSince": validSince, "disabled": disabled},
				},
			})
			return rec.Result(), nil
		}),
	}

	gitChecker, err := NewGoogleIdentityToolkitRevocationChecker(
		"https://identity.example.test/v1/accounts:lookup",
		client,
		func(context.Context) (string, error) { return "gcp-access-tok", nil },
	)
	if err != nil {
		t.Fatalf("NewGoogleIdentityToolkitRevocationChecker failed: %v", err)
	}
	cached := NewCachedRevocationChecker(gitChecker, CachedRevocationOptions{
		TTL:        15 * time.Second,
		MaxEntries: 4,
		Now:        func() time.Time { return now },
	})

	// Mismatched localId fails closed and is not cached.
	responseLocalID = "other-user"
	if _, err := cached.Check(t.Context(), "tok", "expected-user"); !errors.Is(err, ErrIdentityService) {
		t.Fatalf("expected ErrIdentityService on mismatched localId, got %v", err)
	}
	if cached.Len() != 0 {
		t.Fatalf("mismatched localId response must not be cached, len=%d", cached.Len())
	}

	// Evict past maxEntries and confirm both map length and backing slice remain bounded.
	validSince = "1700000050"
	for i := range 25 {
		uid := "uid-" + string(rune('a'+i))
		responseLocalID = uid
		st, cErr := cached.Check(t.Context(), "tok-"+uid, uid)
		if cErr != nil || st.ValidSince != 1_700_000_050 {
			t.Fatalf("check %s failed: st=%+v err=%v", uid, st, cErr)
		}
	}
	cached.mu.Lock()
	cacheLen := len(cached.entries)
	orderLen := len(cached.order)
	orderCap := cap(cached.order)
	cached.mu.Unlock()
	if cacheLen > 4 || orderLen > 4 || orderCap > 16 {
		t.Fatalf("revocation cache unbounded: cacheLen=%d orderLen=%d orderCap=%d", cacheLen, orderLen, orderCap)
	}

	// 503 fails closed with ErrIdentityService.
	now = now.Add(20 * time.Second)
	lookupStatus = http.StatusServiceUnavailable
	if _, err := cached.Check(t.Context(), "tok-a", "uid-a"); !errors.Is(err, ErrIdentityService) {
		t.Fatalf("expected fail-closed ErrIdentityService on 503, got %v", err)
	}

	// End-to-end disabled=true through NewUserVerifier rejects token as credential error.
	lookupStatus = http.StatusOK
	disabled = true
	validSince = ""
	responseLocalID = "uid-disabled"
	jwksSrv, _, sign := signingFixture(t)
	verifier, err := NewUserVerifier(UserVerifierOptions{
		Issuer:            "https://securetoken.google.com/example-project",
		Audience:          "example-project",
		JWKSURI:           jwksSrv.URL,
		HTTPClient:        jwksSrv.Client(),
		Clock:             func() time.Time { return now },
		RevocationChecker: gitChecker,
		LookupUser:        activeUserLookup("uid-disabled"),
	})
	if err != nil {
		t.Fatalf("NewUserVerifier failed: %v", err)
	}
	tok := strings.Join(sign(map[string]any{
		"iss": "https://securetoken.google.com/example-project",
		"aud": "example-project",
		"sub": "uid-disabled",
		"iat": now.Unix() - 5,
		"exp": now.Unix() + 900,
	}), ".")
	if _, err := verifier(t.Context(), tok); err == nil || errors.Is(err, ErrIdentityService) {
		t.Fatalf("expected disabled Google Identity Toolkit user to fail with credential error, got %v", err)
	}
}

func TestCachedRevocationCheckerPreventsStaleOverwriteAndCoalesces(t *testing.T) {
	// 1. Concurrent cache misses for the same (subject, token) coalesce deterministically.
	t.Run("coalesces concurrent cache misses deterministically", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var calls atomic.Int32
			release := make(chan struct{})
			leaderInUpstream := make(chan struct{})
			cached := NewCachedRevocationChecker(
				RevocationCheckerFunc(func(_ context.Context, _, _ string) (RevocationStatus, error) {
					if calls.Add(1) == 1 {
						close(leaderInUpstream)
					}
					<-release
					return RevocationStatus{ValidSince: 1_700_000_050}, nil
				}),
				CachedRevocationOptions{TTL: 15 * time.Second, MaxEntries: 8},
			)

			var wg sync.WaitGroup
			results := make([]RevocationStatus, 4)
			errs := make([]error, 4)
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[0], errs[0] = cached.Check(t.Context(), "tok-same", "uid-coalesce")
			}()
			// Deterministic barrier: leader has registered in-flight and entered upstream check.
			<-leaderInUpstream

			for i := 1; i < 4; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					results[idx], errs[idx] = cached.Check(t.Context(), "tok-same", "uid-coalesce")
				}(i)
			}
			// Wait until all 3 followers are durably blocked on the shared in-flight call.
			synctest.Wait()
			close(release)
			wg.Wait()

			if calls.Load() != 1 {
				t.Fatalf("expected 1 coalesced upstream call, got %d", calls.Load())
			}
			for i := range 4 {
				if errs[i] != nil || results[i].ValidSince != 1_700_000_050 {
					t.Fatalf("caller %d got status=%+v err=%v", i, results[i], errs[i])
				}
			}
		})
	})

	// 2. Distinct tokens for the same subject do NOT share token-specific errors.
	t.Run("isolates rejected token error from concurrent valid token for same subject", func(t *testing.T) {
		badStarted := make(chan struct{})
		releaseBad := make(chan struct{})
		cached := NewCachedRevocationChecker(
			RevocationCheckerFunc(func(_ context.Context, rawToken, _ string) (RevocationStatus, error) {
				if rawToken == "bad-token" {
					close(badStarted)
					<-releaseBad
					return RevocationStatus{}, errUserCredential
				}
				return RevocationStatus{Disabled: false, ValidSince: 1_700_000_010}, nil
			}),
			CachedRevocationOptions{TTL: 15 * time.Second, MaxEntries: 8},
		)

		badErrCh := make(chan error, 1)
		go func() {
			_, err := cached.Check(t.Context(), "bad-token", "uid-shared")
			badErrCh <- err
		}()
		<-badStarted

		st, err := cached.Check(t.Context(), "good-token", "uid-shared")
		if err != nil || st.ValidSince != 1_700_000_010 {
			t.Fatalf("expected valid token to succeed independently, got st=%+v err=%v", st, err)
		}
		close(releaseBad)
		if badErr := <-badErrCh; !errors.Is(badErr, errUserCredential) {
			t.Fatalf("expected bad token to fail with errUserCredential, got %v", badErr)
		}
	})

	// 3. Canceled leader does NOT abort a healthy follower sharing the same in-flight lookup.
	t.Run("canceled leader does not abort follower", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			inUpstream := make(chan struct{})
			releaseUpstream := make(chan struct{})
			cached := NewCachedRevocationChecker(
				RevocationCheckerFunc(func(ctx context.Context, _, _ string) (RevocationStatus, error) {
					close(inUpstream)
					select {
					case <-releaseUpstream:
						return RevocationStatus{ValidSince: 1_700_000_077}, nil
					case <-ctx.Done():
						return RevocationStatus{}, ctx.Err()
					}
				}),
				CachedRevocationOptions{TTL: 15 * time.Second, MaxEntries: 8},
			)

			leaderCtx, cancelLeader := context.WithCancel(t.Context())
			leaderErrCh := make(chan error, 1)
			go func() {
				_, err := cached.Check(leaderCtx, "tok-shared", "uid-cancel-leader")
				leaderErrCh <- err
			}()
			<-inUpstream

			followerResCh := make(chan RevocationStatus, 1)
			followerErrCh := make(chan error, 1)
			go func() {
				st, err := cached.Check(t.Context(), "tok-shared", "uid-cancel-leader")
				followerResCh <- st
				followerErrCh <- err
			}()
			// Wait until follower is durably blocked on the shared in-flight call.
			synctest.Wait()

			// Cancel the leader while upstream is still blocked; upstream must NOT be canceled.
			cancelLeader()
			if lErr := <-leaderErrCh; !errors.Is(lErr, ErrIdentityService) {
				t.Fatalf("expected canceled leader to get ErrIdentityService, got %v", lErr)
			}
			close(releaseUpstream)
			if fErr := <-followerErrCh; fErr != nil {
				t.Fatalf("expected healthy follower to succeed despite leader cancel, got %v", fErr)
			}
			if fRes := <-followerResCh; fRes.ValidSince != 1_700_000_077 {
				t.Fatalf("unexpected follower result %+v", fRes)
			}
		})
	})

	// 4. Canceled waiter returns ErrIdentityService (fail closed as 503).
	t.Run("canceled waiter returns ErrIdentityService", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			inUpstream := make(chan struct{})
			releaseUpstream := make(chan struct{})
			cached := NewCachedRevocationChecker(
				RevocationCheckerFunc(func(_ context.Context, _, _ string) (RevocationStatus, error) {
					close(inUpstream)
					<-releaseUpstream
					return RevocationStatus{}, nil
				}),
				CachedRevocationOptions{TTL: 15 * time.Second, MaxEntries: 8},
			)

			leaderDone := make(chan struct{})
			go func() {
				_, _ = cached.Check(t.Context(), "tok-waiter", "uid-waiter")
				close(leaderDone)
			}()
			<-inUpstream

			waiterCtx, cancelWaiter := context.WithCancel(t.Context())
			waiterErrCh := make(chan error, 1)
			go func() {
				_, err := cached.Check(waiterCtx, "tok-waiter", "uid-waiter")
				waiterErrCh <- err
			}()
			// Wait until waiter is durably blocked on the in-flight call, then cancel it.
			synctest.Wait()
			cancelWaiter()
			if err := <-waiterErrCh; !errors.Is(err, ErrIdentityService) {
				t.Fatalf("expected ErrIdentityService on canceled waiter, got %v", err)
			}
			close(releaseUpstream)
			<-leaderDone
		})
	})

	// 4b. Pre-canceled context on a cache miss returns ErrIdentityService without invoking inner.Check.
	t.Run("pre-canceled context skips upstream call", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var calls atomic.Int32
			cached := NewCachedRevocationChecker(
				RevocationCheckerFunc(func(_ context.Context, _, _ string) (RevocationStatus, error) {
					calls.Add(1)
					return RevocationStatus{}, nil
				}),
				CachedRevocationOptions{TTL: 15 * time.Second, MaxEntries: 8},
			)

			canceledCtx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err := cached.Check(canceledCtx, "tok-canceled", "uid-canceled"); !errors.Is(err, ErrIdentityService) {
				t.Fatalf("expected ErrIdentityService on pre-canceled context, got %v", err)
			}
			synctest.Wait()
			if calls.Load() != 0 {
				t.Fatalf("expected inner.Check not to be invoked for pre-canceled context, got %d calls", calls.Load())
			}
		})
	})

	// 5. Slower pre-revocation lookup finishing after a newer post-revocation lookup
	// must NOT overwrite the newer cached revocation state.
	t.Run("stale slow lookup never overwrites newer revocation", func(t *testing.T) {
		var clockMu sync.Mutex
		now := time.Unix(1_700_000_100, 0)
		getNow := func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}
		advance := func(d time.Duration) {
			clockMu.Lock()
			now = now.Add(d)
			clockMu.Unlock()
		}

		var calls atomic.Int32
		slowStarted := make(chan struct{})
		releaseSlow := make(chan struct{})

		cached := NewCachedRevocationChecker(
			RevocationCheckerFunc(func(_ context.Context, _, _ string) (RevocationStatus, error) {
				n := calls.Add(1)
				if n == 1 {
					close(slowStarted)
					<-releaseSlow
					return RevocationStatus{Disabled: false}, nil
				}
				return RevocationStatus{Disabled: true, ValidSince: 1_700_000_120}, nil
			}),
			CachedRevocationOptions{TTL: 15 * time.Second, MaxEntries: 8, Now: getNow},
		)

		slowDone := make(chan RevocationStatus, 1)
		go func() {
			st, err := cached.Check(t.Context(), "tok-1", "uid-race")
			if err != nil {
				t.Errorf("slow check error: %v", err)
			}
			slowDone <- st
		}()
		<-slowStarted

		// Advance clock past TTL so a newer lookup starts concurrently and completes first.
		advance(20 * time.Second)
		fastStatus, err := cached.Check(t.Context(), "tok-2", "uid-race")
		if err != nil || !fastStatus.Disabled {
			t.Fatalf("expected fast post-revocation check to return disabled=true, got %+v err=%v", fastStatus, err)
		}

		// Now release the stale slow pre-revocation lookup.
		close(releaseSlow)
		slowStatus := <-slowDone
		if !slowStatus.Disabled {
			t.Fatalf("expected stale slow lookup to observe newer cached disabled=true, got %+v", slowStatus)
		}

		// Subsequent cache hit must STILL return disabled=true.
		subsequent, err := cached.Check(t.Context(), "tok-3", "uid-race")
		if err != nil || !subsequent.Disabled || subsequent.ValidSince != 1_700_000_120 {
			t.Fatalf("expected cached revocation to remain intact, got %+v err=%v", subsequent, err)
		}
	})
}

func TestUserVerifierFromEnvRevocationConfiguration(t *testing.T) {
	t.Setenv("USER_IDENTITY_VERIFY_URL", "")
	t.Setenv("USER_OIDC_ISSUER", "https://issuer.example.test")
	t.Setenv("USER_OIDC_AUDIENCE", "aud-1")
	t.Setenv("USER_OIDC_JWKS_URI", "https://jwks.example.test/keys")
	t.Setenv("USER_OIDC_CHECK_REVOKED", "")
	t.Setenv("USER_OIDC_REVOCATION_PROVIDER", "")
	t.Setenv("FIREBASE_AUTH_EMULATOR_HOST", "")

	// Non-Google issuer without revocation provider is unaffected by FIREBASE_AUTH_EMULATOR_HOST.
	t.Setenv("FIREBASE_AUTH_EMULATOR_HOST", "127.0.0.1:9099")
	t.Setenv("USER_OIDC_REVOCATION_URL", "")
	if v, err := newUserVerifierFromEnv(nil); err != nil || v.revocationChecker != nil {
		t.Fatalf("expected non-Google issuer with no revocation provider to pass despite emulator env, v=%+v err=%v", v, err)
	}
	t.Setenv("FIREBASE_AUTH_EMULATOR_HOST", "")

	// Legacy explicit USER_OIDC_REVOCATION_URL with empty USER_OIDC_REVOCATION_PROVIDER defaults
	// to google-identity-toolkit for backwards compatibility during rolling upgrades.
	t.Setenv("USER_OIDC_REVOCATION_URL", "https://identity.example.test/v1/revocation")
	legacyURLV, err := newUserVerifierFromEnv(nil)
	if err != nil {
		t.Fatalf("expected legacy USER_OIDC_REVOCATION_URL with empty provider to default to google-identity-toolkit, got %v", err)
	}
	legacyURLCached, ok := legacyURLV.revocationChecker.(*CachedRevocationChecker)
	if !ok {
		t.Fatalf("expected CachedRevocationChecker for legacy revocation URL, got %T", legacyURLV.revocationChecker)
	}
	if _, ok := legacyURLCached.inner.(*GoogleIdentityToolkitRevocationChecker); !ok {
		t.Fatalf("expected GoogleIdentityToolkitRevocationChecker for legacy revocation URL, got %T", legacyURLCached.inner)
	}

	// Provider=http without URL must fail closed.
	t.Setenv("USER_OIDC_REVOCATION_PROVIDER", "http")
	t.Setenv("USER_OIDC_REVOCATION_URL", "")
	if _, err := UserVerifierFromEnv(nil); err == nil {
		t.Fatal("expected USER_OIDC_REVOCATION_PROVIDER=http without USER_OIDC_REVOCATION_URL to be rejected")
	}

	for _, bad := range []string{
		"http://insecure.example.test/revocation",
		"https://user:pass@example.test/revocation",
		"https:///missing-host",
		"://not-a-url",
	} {
		t.Setenv("USER_OIDC_REVOCATION_URL", bad)
		if _, err := UserVerifierFromEnv(nil); err == nil {
			t.Errorf("expected invalid USER_OIDC_REVOCATION_URL %q to be rejected", bad)
		}
	}

	t.Setenv("USER_OIDC_REVOCATION_URL", "https://identity.example.test/v1/revocation")
	if _, err := UserVerifierFromEnv(nil); err != nil {
		t.Fatalf("expected valid https USER_OIDC_REVOCATION_URL with provider=http to pass, got %v", err)
	}

	// Opt-in Google Identity Toolkit provider works with default or explicit URL.
	t.Setenv("USER_OIDC_REVOCATION_URL", "")
	t.Setenv("USER_OIDC_REVOCATION_PROVIDER", "google-identity-toolkit")
	if _, err := UserVerifierFromEnv(nil); err != nil {
		t.Fatalf("expected explicit google-identity-toolkit provider to pass, got %v", err)
	}

	// Unknown provider fails closed.
	t.Setenv("USER_OIDC_REVOCATION_PROVIDER", "unknown-provider")
	if _, err := UserVerifierFromEnv(nil); err == nil {
		t.Fatal("expected unknown USER_OIDC_REVOCATION_PROVIDER to fail")
	}

	// Legacy Google Secure Token issuer without USER_OIDC_REVOCATION_PROVIDER defaults to
	// google-identity-toolkit to preserve backwards compatibility during rolling upgrades.
	t.Setenv("USER_OIDC_REVOCATION_PROVIDER", "")
	t.Setenv("USER_OIDC_REVOCATION_URL", "")
	t.Setenv("USER_OIDC_CHECK_REVOKED", "")
	t.Setenv("USER_OIDC_ISSUER", "https://securetoken.google.com/example-project")
	t.Setenv("FIREBASE_AUTH_EMULATOR_HOST", "")
	legacyV, err := newUserVerifierFromEnv(nil)
	if err != nil {
		t.Fatalf("expected legacy securetoken issuer without USER_OIDC_REVOCATION_PROVIDER to default to google-identity-toolkit, got %v", err)
	}
	legacyCached, ok := legacyV.revocationChecker.(*CachedRevocationChecker)
	if !ok {
		t.Fatalf("expected CachedRevocationChecker for legacy securetoken issuer, got %T", legacyV.revocationChecker)
	}
	if _, ok := legacyCached.inner.(*GoogleIdentityToolkitRevocationChecker); !ok {
		t.Fatalf("expected GoogleIdentityToolkitRevocationChecker for legacy securetoken issuer, got %T", legacyCached.inner)
	}

	// Google Secure Token issuer with FIREBASE_AUTH_EMULATOR_HOST and no explicit URL must fail closed
	// (never silently hit production Google Identity Toolkit).
	t.Setenv("FIREBASE_AUTH_EMULATOR_HOST", "127.0.0.1:9099")
	if _, err := UserVerifierFromEnv(nil); err == nil {
		t.Fatal("expected securetoken issuer with FIREBASE_AUTH_EMULATOR_HOST and no explicit URL to fail closed")
	}

	// Explicit USER_OIDC_CHECK_REVOKED=false allows opt-out cleanly with nil revocation checker.
	t.Setenv("USER_OIDC_CHECK_REVOKED", "false")
	v, err := newUserVerifierFromEnv(nil)
	if err != nil {
		t.Fatalf("expected securetoken issuer with USER_OIDC_CHECK_REVOKED=false to pass, got %v", err)
	}
	if v.revocationChecker != nil {
		t.Fatal("expected nil revocation checker when USER_OIDC_CHECK_REVOKED=false")
	}

	// Explicit USER_OIDC_REVOCATION_PROVIDER=google-identity-toolkit with FIREBASE_AUTH_EMULATOR_HOST
	// and no explicit URL must fail closed (never silently hit production Google Identity Toolkit).
	t.Setenv("USER_OIDC_CHECK_REVOKED", "")
	t.Setenv("USER_OIDC_REVOCATION_PROVIDER", "google-identity-toolkit")
	t.Setenv("USER_OIDC_REVOCATION_URL", "")
	if _, err := newUserVerifierFromEnv(nil); err == nil {
		t.Fatal("expected FIREBASE_AUTH_EMULATOR_HOST without explicit USER_OIDC_REVOCATION_URL to fail closed")
	}

	// Explicit USER_OIDC_REVOCATION_PROVIDER=google-identity-toolkit without emulator enables revocation cleanly.
	t.Setenv("FIREBASE_AUTH_EMULATOR_HOST", "")
	v, err = newUserVerifierFromEnv(nil)
	if err != nil || v.revocationChecker == nil {
		t.Fatalf("expected google-identity-toolkit revocation checker, v=%+v err=%v", v, err)
	}

	// Custom USER_OIDC_REVOCATION_URL with google-identity-toolkit must NOT attach GCE metadata bearer token.
	var sawAuthHeader atomic.Value
	customSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuthHeader.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"users": []map[string]any{{"localId": "uid-custom", "disabled": false}},
		})
	}))
	t.Cleanup(customSrv.Close)

	t.Setenv("USER_OIDC_REVOCATION_PROVIDER", "google-identity-toolkit")
	t.Setenv("USER_OIDC_REVOCATION_URL", customSrv.URL)
	customV, err := newUserVerifierFromEnv(nil)
	if err != nil {
		t.Fatalf("expected custom google-identity-toolkit URL to pass, got %v", err)
	}
	cachedChecker, ok := customV.revocationChecker.(*CachedRevocationChecker)
	if !ok {
		t.Fatalf("expected CachedRevocationChecker, got %T", customV.revocationChecker)
	}
	gitInner, ok := cachedChecker.inner.(*GoogleIdentityToolkitRevocationChecker)
	if !ok {
		t.Fatalf("expected GoogleIdentityToolkitRevocationChecker, got %T", cachedChecker.inner)
	}
	if gitInner.tokenSource != nil {
		t.Fatal("expected nil tokenSource for custom google-identity-toolkit revocation URL")
	}
	gitInner.client = customSrv.Client()
	if _, err := gitInner.Check(t.Context(), "tok", "uid-custom"); err != nil {
		t.Fatalf("custom google-identity-toolkit check failed: %v", err)
	}
	if got, _ := sawAuthHeader.Load().(string); got != "" {
		t.Fatalf("expected no Authorization header on custom google-identity-toolkit URL, got %q", got)
	}
}

func TestSubscriptionRoutesRequireBoundGateway(t *testing.T) {
	h := NewTenantEnforcementMiddleware(TenantEnforcementOptions{ProductRoutes: ProductTenantRoutes{TenantBoundAPIRoutes: SubscriptionRoutes()}, ReadFlowGateway: func(context.Context, string) (string, error) { return "gw", nil }}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	for _, path := range SubscriptionRoutes() {
		body := `{"gatewayId":"gw"}`
		if strings.HasSuffix(path, "capture") {
			body = `{"flowId":"flow"}`
		}
		for _, tc := range []struct {
			bound string
			want  int
		}{{"", 403}, {"other", 403}, {"gw", 204}} {
			req := httptest.NewRequest("POST", path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			if tc.bound != "" {
				req = req.WithContext(WithBoundTenant(req.Context(), BoundTenant{Kind: "gateway", GatewayID: tc.bound}))
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Errorf("%s %s got %d %s", path, tc.bound, rec.Code, rec.Body)
			}
		}
	}
}

func TestRejectsNonJWTMattermostPATBypass(t *testing.T) {
	jwksSrv, _, sign := signingFixture(t)
	now := time.Now()

	var mmCalls atomic.Int32
	mmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mmCalls.Add(1)
		if r.URL.Path == "/api/v4/users/me" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"mm-user-1","delete_at":0}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer mmSrv.Close()

	verifier, err := NewUserVerifier(UserVerifierOptions{
		Issuer:      "https://issuer.example.test",
		Audience:    "audience",
		JWKSURI:     jwksSrv.URL,
		ChatBaseURL: mmSrv.URL,
		HTTPClient:  jwksSrv.Client(),
		Clock:       func() time.Time { return now },
		LookupUser:  activeUserLookup("fixture"),
	})
	if err != nil {
		t.Fatalf("NewUserVerifier failed: %v", err)
	}

	protected := RequireAuthenticatedUser(verifier, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Non-JWT Mattermost PAT must be rejected 401 without ever calling Mattermost /api/v4/users/me.
	req := httptest.NewRequest(http.MethodGet, "/api/test", nil)
	req.Header.Set("Authorization", "Bearer mm-pat-secret-token")
	rec := httptest.NewRecorder()
	protected.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for non-JWT Mattermost PAT, got %d (%s)", rec.Code, rec.Body.String())
	}
	if mmCalls.Load() != 0 {
		t.Fatalf("expected 0 calls to Mattermost /api/v4/users/me, got %d", mmCalls.Load())
	}

	// Valid OIDC JWT continues to pass.
	jwtTok := strings.Join(sign(map[string]any{
		"iss":       "https://issuer.example.test",
		"aud":       "audience",
		"sub":       "fixture",
		"exp":       now.Unix() + 900,
		"auth_time": now.Unix(),
	}), ".")
	req2 := httptest.NewRequest(http.MethodGet, "/api/test", nil)
	req2.Header.Set("Authorization", "Bearer "+jwtTok)
	rec2 := httptest.NewRecorder()
	protected.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid OIDC JWT, got %d (%s)", rec2.Code, rec2.Body.String())
	}
}

func TestGoogleIdentityToolkitProjectScopedEndpointAndHeader(t *testing.T) {
	wantURL := "https://identitytoolkit.googleapis.com/v1/projects/my-firebase-project/accounts:lookup"

	runCheck := func(t *testing.T, opts ...UserVerifierOption) (string, string, bool) {
		t.Helper()
		v, err := newUserVerifierFromEnv(nil, opts...)
		if err != nil {
			t.Fatalf("newUserVerifierFromEnv failed: %v", err)
		}
		cached, ok := v.revocationChecker.(*CachedRevocationChecker)
		if !ok {
			t.Fatalf("expected CachedRevocationChecker, got %T", v.revocationChecker)
		}
		gitInner, ok := cached.inner.(*GoogleIdentityToolkitRevocationChecker)
		if !ok {
			t.Fatalf("expected GoogleIdentityToolkitRevocationChecker, got %T", cached.inner)
		}
		if gitInner.endpoint != wantURL {
			t.Fatalf("endpoint = %q, want %q", gitInner.endpoint, wantURL)
		}

		var (
			gotURL            string
			gotUserProject    string
			hasUserProjectHdr bool
		)
		gitInner.tokenSource = func(context.Context) (string, error) { return "gcp-tok", nil }
		gitInner.client = &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				gotURL = r.URL.String()
				gotUserProject = r.Header.Get("X-Goog-User-Project")
				_, hasUserProjectHdr = r.Header["X-Goog-User-Project"]
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(rec).Encode(map[string]any{
					"users": []map[string]any{{"localId": "u-1", "disabled": false}},
				})
				return rec.Result(), nil
			}),
		}

		if _, err := gitInner.Check(t.Context(), "raw-jwt", "u-1"); err != nil {
			t.Fatalf("Check failed: %v", err)
		}
		return gotURL, gotUserProject, hasUserProjectHdr
	}

	t.Setenv("USER_IDENTITY_VERIFY_URL", "")
	t.Setenv("USER_OIDC_ISSUER", "https://securetoken.google.com/my-firebase-project")
	t.Setenv("USER_OIDC_AUDIENCE", "my-firebase-project")
	t.Setenv("USER_OIDC_JWKS_URI", "https://jwks.example.test/keys")
	t.Setenv("USER_OIDC_CHECK_REVOKED", "")
	t.Setenv("USER_OIDC_REVOCATION_PROVIDER", "")
	t.Setenv("USER_OIDC_REVOCATION_URL", "")
	t.Setenv("FIREBASE_AUTH_EMULATOR_HOST", "")
	t.Setenv("FIREBASE_QUOTA_PROJECT", "")

	t.Run("omits X-Goog-User-Project by default when quota project is unset", func(t *testing.T) {
		gotURL, gotUserProject, hasHdr := runCheck(t)
		if gotURL != wantURL {
			t.Fatalf("request URL = %q, want %q", gotURL, wantURL)
		}
		if hasHdr || gotUserProject != "" {
			t.Fatalf("expected X-Goog-User-Project omitted by default, got present=%v value=%q", hasHdr, gotUserProject)
		}
	})

	t.Run("sends X-Goog-User-Project when FIREBASE_QUOTA_PROJECT is set", func(t *testing.T) {
		t.Setenv("FIREBASE_QUOTA_PROJECT", "my-quota-project")
		gotURL, gotUserProject, hasHdr := runCheck(t)
		if gotURL != wantURL {
			t.Fatalf("request URL = %q, want %q", gotURL, wantURL)
		}
		if !hasHdr || gotUserProject != "my-quota-project" {
			t.Fatalf("X-Goog-User-Project present=%v value=%q, want %q", hasHdr, gotUserProject, "my-quota-project")
		}
	})

	t.Run("sends X-Goog-User-Project when WithQuotaProject option is configured", func(t *testing.T) {
		t.Setenv("FIREBASE_QUOTA_PROJECT", "")
		gotURL, gotUserProject, hasHdr := runCheck(t, WithQuotaProject("opt-quota-project"))
		if gotURL != wantURL {
			t.Fatalf("request URL = %q, want %q", gotURL, wantURL)
		}
		if !hasHdr || gotUserProject != "opt-quota-project" {
			t.Fatalf("X-Goog-User-Project present=%v value=%q, want %q", hasHdr, gotUserProject, "opt-quota-project")
		}
	})

	t.Run("explicit empty WithQuotaProject suppresses FIREBASE_QUOTA_PROJECT env", func(t *testing.T) {
		t.Setenv("FIREBASE_QUOTA_PROJECT", "env-quota-project")
		gotURL, gotUserProject, hasHdr := runCheck(t, WithQuotaProject(""))
		if gotURL != wantURL {
			t.Fatalf("request URL = %q, want %q", gotURL, wantURL)
		}
		if hasHdr || gotUserProject != "" {
			t.Fatalf("expected explicit WithQuotaProject(\"\") to suppress env quota project, got present=%v value=%q", hasHdr, gotUserProject)
		}
	})
}

func TestUserVerifierFromEnvInvokesOnAccountRevoked(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	jwksBody, err := json.Marshal(map[string]any{
		"keys": []jwk{{Kid: "k1", Kty: "RSA", Alg: "RS256", Use: "sig", N: enc(key.N.Bytes()), E: "AQAB"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	sign := func(claims map[string]any) string {
		t.Helper()
		header := enc([]byte(`{"alg":"RS256","kid":"k1"}`))
		body, _ := json.Marshal(claims)
		payload := enc(body)
		digest := sha256.Sum256([]byte(header + "." + payload))
		sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
		if err != nil {
			t.Fatal(err)
		}
		return header + "." + payload + "." + enc(sig)
	}

	now := time.Unix(1_700_000_500, 0)
	const (
		jwksURL       = "https://jwks.example.test/keys"
		revocationURL = "https://identity.example.test/v1/revocation"
	)

	t.Setenv("USER_IDENTITY_VERIFY_URL", "")
	t.Setenv("USER_OIDC_ISSUER", "https://issuer.example.test")
	t.Setenv("USER_OIDC_AUDIENCE", "aud-1")
	t.Setenv("USER_OIDC_JWKS_URI", jwksURL)
	t.Setenv("USER_OIDC_CHECK_REVOKED", "")
	t.Setenv("USER_OIDC_REVOCATION_PROVIDER", "http")
	t.Setenv("USER_OIDC_REVOCATION_URL", revocationURL)
	t.Setenv("FIREBASE_AUTH_EMULATOR_HOST", "")

	revocationBySub := map[string]RevocationStatus{
		"u-active":    {Disabled: false},
		"u-disabled":  {Disabled: true},
		"u-revoked":   {Disabled: false, ValidSince: now.Unix() - 10},
		"u-suspended": {Disabled: false},
	}

	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			switch r.URL.String() {
			case jwksURL:
				rec.Header().Set("Content-Type", "application/json")
				rec.Header().Set("Cache-Control", "public, max-age=60")
				_, _ = rec.Write(jwksBody)
				return rec.Result(), nil
			case revocationURL:
				var req struct {
					Subject string `json:"subject"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				st := revocationBySub[req.Subject]
				rec.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(rec).Encode(st)
				return rec.Result(), nil
			default:
				rec.WriteHeader(http.StatusNotFound)
				return rec.Result(), nil
			}
		}),
	}

	var evictedMu sync.Mutex
	var evicted []string
	verifier, err := UserVerifierFromEnv(
		nil,
		WithOnAccountRevoked(func(_ context.Context, uid string) {
			evictedMu.Lock()
			evicted = append(evicted, uid)
			evictedMu.Unlock()
		}),
		func(o *UserVerifierOptions) {
			o.HTTPClient = httpClient
			o.Clock = func() time.Time { return now }
			o.LookupUser = func(_ context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
				if uid == "u-suspended" {
					return &platformstate.PlatformUserRecord{
						UID:              uid,
						AccountLifecycle: &platformstate.AccountLifecycle{Status: "suspended"},
					}, nil
				}
				return &platformstate.PlatformUserRecord{UID: uid}, nil
			}
		},
	)
	if err != nil {
		t.Fatalf("UserVerifierFromEnv failed: %v", err)
	}

	// Active user succeeds without triggering revocation callback.
	activeTok := sign(map[string]any{
		"iss":            "https://issuer.example.test",
		"aud":            "aud-1",
		"sub":            "u-active",
		"email_verified": true,
		"iat":            now.Unix() - 5,
		"exp":            now.Unix() + 600,
	})
	if user, err := verifier(t.Context(), activeTok); err != nil || user.UID != "u-active" {
		t.Fatalf("expected active user to pass, got user=%+v err=%v", user, err)
	}

	// Disabled user triggers OnAccountRevoked.
	disabledTok := sign(map[string]any{
		"iss":            "https://issuer.example.test",
		"aud":            "aud-1",
		"sub":            "u-disabled",
		"email_verified": true,
		"iat":            now.Unix() - 5,
		"exp":            now.Unix() + 600,
	})
	if _, err := verifier(t.Context(), disabledTok); err == nil {
		t.Fatal("expected disabled user token to fail")
	}

	// Token issued before validSince triggers OnAccountRevoked.
	revokedTok := sign(map[string]any{
		"iss":            "https://issuer.example.test",
		"aud":            "aud-1",
		"sub":            "u-revoked",
		"email_verified": true,
		"iat":            now.Unix() - 60,
		"exp":            now.Unix() + 600,
	})
	if _, err := verifier(t.Context(), revokedTok); err == nil {
		t.Fatal("expected revoked token to fail")
	}

	// Suspended user in store triggers OnAccountRevoked.
	suspendedTok := sign(map[string]any{
		"iss":            "https://issuer.example.test",
		"aud":            "aud-1",
		"sub":            "u-suspended",
		"email_verified": true,
		"iat":            now.Unix() - 5,
		"exp":            now.Unix() + 600,
	})
	if _, err := verifier(t.Context(), suspendedTok); err == nil {
		t.Fatal("expected suspended user token to fail")
	}

	evictedMu.Lock()
	defer evictedMu.Unlock()
	want := []string{"u-disabled", "u-revoked", "u-suspended"}
	if len(evicted) != len(want) {
		t.Fatalf("evicted=%v, want %v", evicted, want)
	}
	for i := range want {
		if evicted[i] != want[i] {
			t.Fatalf("evicted[%d]=%q, want %q (all=%v)", i, evicted[i], want[i], evicted)
		}
	}
}

func chatSessionFixture(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	accounts := map[string]string{
		"Bearer session-lin":      `{"id":"chat-lin","delete_at":0}`,
		"Bearer session-closed":   `{"id":"chat-closed","delete_at":0}`,
		"Bearer session-stranger": `{"id":"chat-stranger","delete_at":0}`,
		"Bearer session-deleted":  `{"id":"chat-lin","delete_at":1700000000000}`,
	}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if outage, failing := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer chat-answers-"); failing {
			if status, err := strconv.Atoi(outage); err == nil {
				w.WriteHeader(status)
			}
			_, _ = w.Write([]byte("<html>bad gateway</html>"))
			return
		}
		account, known := accounts[r.Header.Get("Authorization")]
		if r.URL.Path != "/api/v4/users/me" || !known {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(account))
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func chatUserLookup(_ context.Context, chatUserID string) (*platformstate.PlatformUserRecord, error) {
	slug, role := "ws-lin", "admin"
	switch chatUserID {
	case "chat-lin":
		return &platformstate.PlatformUserRecord{UID: "lin", Slug: &slug, Role: &role}, nil
	case "chat-closed":
		return &platformstate.PlatformUserRecord{UID: "closed", AccountLifecycle: &platformstate.AccountLifecycle{Status: "deactivated"}}, nil
	}
	return nil, nil
}

func bearerStatus(verifier TokenVerifier, token string) int {
	protected := RequireAuthenticatedUser(verifier, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodGet, "/api/test", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	protected.ServeHTTP(rec, req)
	return rec.Code
}

func TestChatSessionIdentifiesTheUserWhenNoOIDCIssuerIsConfigured(t *testing.T) {
	chat, calls := chatSessionFixture(t)
	var revoked []string
	verifier, err := NewUserVerifier(UserVerifierOptions{
		ChatBaseURL:      chat.URL + "/",
		LookupChatUser:   chatUserLookup,
		OnAccountRevoked: func(_ context.Context, uid string) { revoked = append(revoked, uid) },
	})
	if err != nil {
		t.Fatalf("NewUserVerifier failed: %v", err)
	}

	user, err := verifier(context.Background(), "session-lin")
	if err != nil {
		t.Fatalf("chat session was refused: %v", err)
	}
	if want := (AuthUser{UID: "lin", WorkspaceSlug: "ws-lin", IsAdmin: true}); user != want {
		t.Fatalf("chat session identified %+v, want %+v", user, want)
	}

	for _, token := range []string{"session-closed", "session-stranger", "session-deleted", "not-a-session", "three.part.token"} {
		if got := bearerStatus(verifier, token); got != http.StatusUnauthorized {
			t.Errorf("%s: got HTTP %d, want 401", token, got)
		}
	}
	if len(revoked) != 1 || revoked[0] != "closed" {
		t.Fatalf("account revocation was reported for %v, want only the closed platform account", revoked)
	}

	asked := calls.Load()
	for _, token := range []string{"session-lin\r\nX-Other: 1", "session lin", "session-lin\x00"} {
		if _, err := verifier(context.Background(), token); !errors.Is(err, errUserCredential) {
			t.Errorf("%q: got %v, want a refused credential", token, err)
		}
	}
	if calls.Load() != asked {
		t.Error("the chat host was asked about a token that cannot be a bearer credential")
	}

	for _, token := range []string{"chat-answers-429", "chat-answers-500", "chat-answers-503", "chat-answers-an-error-page"} {
		if got := bearerStatus(verifier, token); got != http.StatusServiceUnavailable {
			t.Errorf("%s: got HTTP %d, want 503 so the caller can retry", token, got)
		}
	}

	chat.Close()
	if got := bearerStatus(verifier, "session-lin"); got != http.StatusServiceUnavailable {
		t.Fatalf("an unreachable chat host answered HTTP %d, want 503", got)
	}
}

func TestUserVerifierFromEnvUsesTheChatHostOnlyWithoutAnOIDCIssuer(t *testing.T) {
	chat, calls := chatSessionFixture(t)
	withChatLookup := func(o *UserVerifierOptions) { o.LookupChatUser = chatUserLookup }
	for _, name := range []string{"USER_IDENTITY_VERIFY_URL", "USER_OIDC_ISSUER", "USER_OIDC_AUDIENCE", "USER_OIDC_JWKS_URI"} {
		t.Setenv(name, "")
	}
	t.Setenv("USER_OIDC_CHECK_REVOKED", "false")
	t.Setenv("MM_INTERNAL_URL", chat.URL)

	verifier, err := UserVerifierFromEnv(nil, withChatLookup)
	if err != nil {
		t.Fatalf("UserVerifierFromEnv failed: %v", err)
	}
	if user, err := verifier(context.Background(), "session-lin"); err != nil || user.UID != "lin" {
		t.Fatalf("without an OIDC issuer the chat session gave %+v, %v", user, err)
	}

	t.Setenv("USER_OIDC_ISSUER", "https://issuer.example.test")
	t.Setenv("USER_OIDC_AUDIENCE", "audience")
	t.Setenv("USER_OIDC_JWKS_URI", "https://issuer.example.test/keys")
	verifier, err = UserVerifierFromEnv(nil, withChatLookup)
	if err != nil {
		t.Fatalf("UserVerifierFromEnv with an OIDC issuer failed: %v", err)
	}
	before := calls.Load()
	if got := bearerStatus(verifier, "session-lin"); got != http.StatusUnauthorized {
		t.Fatalf("with an OIDC issuer the chat session answered HTTP %d, want 401", got)
	}
	if calls.Load() != before {
		t.Fatal("with an OIDC issuer the chat host was still asked about the token")
	}
}

func TestChatSessionIsNeverVouchedForByARedirectTarget(t *testing.T) {
	var targetCalls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chat-lin","delete_at":0}`))
	}))
	defer target.Close()
	chat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusFound)
	}))
	defer chat.Close()

	verifier, err := NewUserVerifier(UserVerifierOptions{
		ChatBaseURL:    chat.URL,
		LookupChatUser: chatUserLookup,
		HTTPClient:     &http.Client{},
	})
	if err != nil {
		t.Fatalf("NewUserVerifier failed: %v", err)
	}
	if user, err := verifier(context.Background(), "anything"); err == nil {
		t.Fatalf("a redirect target signed the caller in as %+v", user)
	}
	if got := bearerStatus(verifier, "anything"); got != http.StatusServiceUnavailable {
		t.Fatalf("a redirecting chat host answered HTTP %d, want 503", got)
	}
	if targetCalls.Load() != 0 {
		t.Fatalf("the redirect target was asked %d times, want 0", targetCalls.Load())
	}
}

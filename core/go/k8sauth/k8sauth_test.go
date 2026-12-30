package k8sauth

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	goldenEd25519PubPEM  = "-----BEGIN PUBLIC KEY-----\nMCowBQYDK2VwAyEAmFTWd82rQP3ZvulIoUYrrn8ncjJyp2Ka8mrKk1TSps0=\n-----END PUBLIC KEY-----\n"
	goldenEd25519PrivPEM = "-----BEGIN PRIVATE KEY-----\nMC4CAQAwBQYDK2VwBCIEILL2SDmYBv4fKVBVQu+Ns97SyNLq7teWzjaV8lOqppQc\n-----END PRIVATE KEY-----\n"
	goldenOperatorToken  = "eyJhbGciOiJFZERTQSIsInR5cCI6IkpXVCJ9.eyJpc3MiOiJvY3RvZ2VlLW9wZXJhdG9yLWtleSIsInN1YiI6ImFkYSIsImlhdCI6MTgwMDAwMDAwMCwiZXhwIjoxODAwMDAwNjAwLCJhdWQiOiJwcm9kIn0.s7a3Dngm8jF2eOO78CU-ucICT-spZmEkpVzFAAlhu1515BZodf3lP3VCeTlRmiKB0-d26DiAXrPUMx4N0P-gAg"
)

func TestIsWellFormedServiceAccountJWT(t *testing.T) {
	valid := strings.Repeat("a", 16) + "." + strings.Repeat("b", 16) + "." + strings.Repeat("c", 16)
	if !IsWellFormedServiceAccountJWT(valid) {
		t.Fatalf("expected valid JWT to pass")
	}
	if IsWellFormedServiceAccountJWT("short.jwt.tok") {
		t.Fatalf("expected short JWT to fail")
	}
	if IsWellFormedServiceAccountJWT(strings.Repeat("a", 20) + "." + strings.Repeat("b", 20)) {
		t.Fatalf("expected 2-segment token to fail")
	}
	if IsWellFormedServiceAccountJWT(strings.Repeat("a", 20) + ".b$c." + strings.Repeat("c", 20)) {
		t.Fatalf("expected invalid characters to fail")
	}
}

func TestOperatorTokenGoldenAndValidation(t *testing.T) {
	pubKey, err := ParseOperatorPublicKey(goldenEd25519PubPEM)
	if err != nil {
		t.Fatalf("ParseOperatorPublicKey: %v", err)
	}
	now := time.UnixMilli(1_800_000_000_000)

	sub, err := VerifyOperatorToken(goldenOperatorToken, pubKey, now, VerifyOperatorTokenOptions{Audience: "prod"})
	if err != nil || sub != "ada" {
		t.Fatalf("golden token verification failed: sub=%q err=%v", sub, err)
	}

	aud := "prod"
	signed, err := SignOperatorToken(SignOperatorTokenOptions{
		PrivateKeyPEM: goldenEd25519PrivPEM,
		Subject:       "ada",
		Audience:      &aud,
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("SignOperatorToken: %v", err)
	}
	if signed != goldenOperatorToken {
		t.Fatalf("expected bit-for-bit identical token:\ngot:  %s\nwant: %s", signed, goldenOperatorToken)
	}

	if _, err := VerifyOperatorToken(goldenOperatorToken, pubKey, now, VerifyOperatorTokenOptions{Audience: "other"}); err == nil {
		t.Fatalf("expected audience mismatch error")
	}
	if _, err := VerifyOperatorToken(goldenOperatorToken, pubKey, now, VerifyOperatorTokenOptions{Env: map[string]string{}}); err == nil {
		t.Fatalf("expected unconfigured audience error")
	}
	unbound, err := SignOperatorToken(SignOperatorTokenOptions{
		PrivateKeyPEM: goldenEd25519PrivPEM,
		Subject:       "ada",
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("SignOperatorToken unbound: %v", err)
	}
	if _, err := VerifyOperatorToken(unbound, pubKey, now, VerifyOperatorTokenOptions{Env: map[string]string{}}); err == nil {
		t.Fatalf("expected fail-closed error on unconfigured audience")
	}
	sub, err = VerifyOperatorToken(unbound, pubKey, now, VerifyOperatorTokenOptions{AllowUnboundAudience: true, Env: map[string]string{}})
	if err != nil || sub != "ada" {
		t.Fatalf("expected unbound verification with AllowUnboundAudience, got sub=%q err=%v", sub, err)
	}
	if _, err := VerifyOperatorToken(goldenOperatorToken, pubKey, now.Add(601*time.Second), VerifyOperatorTokenOptions{Audience: "prod"}); err == nil {
		t.Fatalf("expected expired token error")
	}
}

func TestKubernetesTokenReviewerCacheAndParsing(t *testing.T) {
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "token")
	caPath := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(tokenPath, []byte("reviewer-token-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(caPath, []byte("ca-pem-content"), 0o600); err != nil {
		t.Fatal(err)
	}

	var calls int
	var lastReq TokenReviewHTTPRequest
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

	reviewer := NewKubernetesTokenReviewer(KubernetesTokenReviewerOptions{
		APIHost:           "kubernetes.local",
		APIPort:           "6443",
		ReviewerTokenPath: tokenPath,
		CAPath:            caPath,
		CacheTTL:          30 * time.Second,
		CacheMaxEntries:   2,
		Now:               func() time.Time { return now },
		Transport: func(_ context.Context, req TokenReviewHTTPRequest) (TokenReviewHTTPResponse, error) {
			calls++
			lastReq = req
			return TokenReviewHTTPResponse{
				Status: 200,
				Body: map[string]any{
					"status": map[string]any{
						"authenticated": true,
						"audiences":     []any{"octogee-api"},
						"user": map[string]any{
							"username": "system:serviceaccount:octogee-ns:octogee-gw-alice",
							"extra": map[string]any{
								"authentication.kubernetes.io/pod-name": []any{"gw-alice-0"},
								"authentication.kubernetes.io/pod-uid":  []any{"pod-uid-1"},
							},
						},
					},
				},
			}, nil
		},
	})

	res, err := reviewer.Review(context.Background(), "caller-jwt-1")
	if err != nil {
		t.Fatalf("Review 1: %v", err)
	}
	if !res.Authenticated || res.Namespace != "octogee-ns" || res.SAName != "octogee-gw-alice" || res.PodName != "gw-alice-0" || res.PodUID != "pod-uid-1" {
		t.Fatalf("unexpected review result: %+v", res)
	}
	if lastReq.URL != "https://kubernetes.local:6443/apis/authentication.k8s.io/v1/tokenreviews" || lastReq.BearerToken != "reviewer-token-1" || lastReq.CAPEM != "ca-pem-content" {
		t.Fatalf("unexpected transport request: %+v", lastReq)
	}

	_, err = reviewer.Review(context.Background(), "caller-jwt-1")
	if err != nil {
		t.Fatalf("Review 2 (cached): %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected 1 transport call with cache hit, got %d", calls)
	}

	if err := os.WriteFile(tokenPath, []byte("reviewer-token-2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = reviewer.Review(context.Background(), "caller-jwt-1", ReviewOptions{Fresh: true})
	if err != nil {
		t.Fatalf("Review 3 (fresh): %v", err)
	}
	if calls != 2 || lastReq.BearerToken != "reviewer-token-2" {
		t.Fatalf("expected fresh read of reviewer token, calls=%d bearer=%q", calls, lastReq.BearerToken)
	}

	now = now.Add(31 * time.Second)
	_, err = reviewer.Review(context.Background(), "caller-jwt-1")
	if err != nil || calls != 3 {
		t.Fatalf("expected cache expiry after TTL, calls=%d err=%v", calls, err)
	}
}

func TestInternalClientHeadersAndNoRedirect(t *testing.T) {
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "sa-token")
	if err := os.WriteFile(tokenPath, []byte("projected-sa-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var gotHeader string
	var gotInternalKey string
	var gotAuth string

	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotHeader = req.Header.Get(K8sSATokenHeader)
		gotInternalKey = req.Header.Get(InternalServiceKeyHeader)
		gotAuth = req.Header.Get("Authorization")
		if req.URL.Path == "/redirect" {
			rec := httptest.NewRecorder()
			rec.Header().Set("Location", "https://evil.example/steal")
			rec.WriteHeader(http.StatusFound)
			return rec.Result(), nil
		}
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusOK)
		_, _ = rec.WriteString("ok")
		return rec.Result(), nil
	})

	client := NewInternalClient(InternalClientOptions{
		TokenPath:          tokenPath,
		InternalServiceKey: "secret-loopback-key",
		SetAuthorization:   true,
		Transport:          rt,
	})

	req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:8080/health", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(InternalServiceKeyHeader, "caller-spoofed")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do loopback: %v", err)
	}
	_ = resp.Body.Close()
	if gotHeader != "projected-sa-token" || gotInternalKey != "secret-loopback-key" || gotAuth != "Bearer projected-sa-token" {
		t.Fatalf("unexpected headers: sa=%q key=%q auth=%q", gotHeader, gotInternalKey, gotAuth)
	}

	remoteReq, err := http.NewRequest(http.MethodGet, "https://api.example/data", nil)
	if err != nil {
		t.Fatal(err)
	}
	remoteReq.Header.Set(InternalServiceKeyHeader, "caller-spoofed")
	resp, err = client.Do(remoteReq)
	if err != nil {
		t.Fatalf("client.Do remote: %v", err)
	}
	_ = resp.Body.Close()
	if gotInternalKey != "" {
		t.Fatalf("expected internal service key stripped for non-loopback, got %q", gotInternalKey)
	}

	redirReq, err := http.NewRequest(http.MethodGet, "https://api.example/redirect", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Do(redirReq); err == nil {
		t.Fatalf("expected redirect to be refused")
	}

	credPath := filepath.Join(dir, "cred-token")
	if err := os.WriteFile(credPath, []byte("cred-tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hdrs, err := GatewayCredentialHeaders(credPath)
	if err != nil || hdrs.Get(GatewayCredentialTokenHeader) != "cred-tok" {
		t.Fatalf("GatewayCredentialHeaders: hdrs=%v err=%v", hdrs, err)
	}

	pipeTransport := &http.Transport{
		DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			c1, c2 := net.Pipe()
			go func() {
				defer c2.Close()
				req, rerr := http.ReadRequest(bufio.NewReader(c2))
				if rerr != nil {
					return
				}
				rec := httptest.NewRecorder()
				rec.Header().Set("X-Got-SA", req.Header.Get(K8sSATokenHeader))
				rec.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(rec, "piped")
				_ = rec.Result().Write(c2)
			}()
			return c1, nil
		},
	}
	pipeClient := NewInternalClient(InternalClientOptions{
		TokenPath: tokenPath,
		Transport: pipeTransport,
	})
	pipeReq, err := http.NewRequest(http.MethodGet, "http://internal.local/ping", nil)
	if err != nil {
		t.Fatal(err)
	}
	pipeResp, err := pipeClient.Do(pipeReq)
	if err != nil {
		t.Fatalf("pipeClient.Do: %v", err)
	}
	defer pipeResp.Body.Close()
	if pipeResp.Header.Get("X-Got-SA") != "projected-sa-token" {
		t.Fatalf("expected SA header over net.Pipe, got %q", pipeResp.Header.Get("X-Got-SA"))
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestKubernetesTokenReviewerCoalescesConcurrentIdenticalTokens(t *testing.T) {
	dir := t.TempDir()
	tokPath := filepath.Join(dir, "reviewer-tok")
	caPath := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(tokPath, []byte("reviewer-bearer"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(caPath, []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once

	reviewer := NewKubernetesTokenReviewer(KubernetesTokenReviewerOptions{
		ReviewerTokenPath: tokPath,
		CAPath:            caPath,
		Transport: func(_ context.Context, _ TokenReviewHTTPRequest) (TokenReviewHTTPResponse, error) {
			calls.Add(1)
			once.Do(func() { close(started) })
			<-release
			return TokenReviewHTTPResponse{
				Status: http.StatusOK,
				Body: map[string]any{
					"status": map[string]any{
						"authenticated": true,
						"audiences":     []any{TenantBindingAudience},
						"user": map[string]any{
							"username": "system:serviceaccount:octogee:octogee-gw-gw1",
						},
					},
				},
			}, nil
		},
	})

	jwt := strings.Repeat("a", 20) + "." + strings.Repeat("b", 20) + "." + strings.Repeat("c", 20)
	const n = 20
	var wg sync.WaitGroup
	results := make(chan ReviewResult, n)
	errs := make(chan error, n)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := reviewer.Review(t.Context(), jwt)
			results <- res
			errs <- err
		}()
	}
	<-started
	close(release)
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Review error: %v", err)
		}
	}
	for res := range results {
		if !res.Authenticated || res.SAName != "octogee-gw-gw1" {
			t.Fatalf("unexpected concurrent ReviewResult: %+v", res)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected 20 concurrent Review calls to coalesce into 1 TokenReview RPC, got %d", got)
	}
}

func TestKubernetesTokenReviewerAtomicCachePublishAndFlightRemoval(t *testing.T) {
	dir := t.TempDir()
	tokPath := filepath.Join(dir, "reviewer-tok")
	caPath := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(tokPath, []byte("reviewer-bearer"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(caPath, []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}

	t0 := time.Unix(1_800_000_000, 0).UTC()
	var calls atomic.Int32
	var transport1Done atomic.Bool
	var hookFired atomic.Bool

	fresh2Done := make(chan struct{})
	var fresh2Res ReviewResult
	var fresh2Err error

	var reviewer *KubernetesTokenReviewer
	jwt := strings.Repeat("d", 20) + "." + strings.Repeat("e", 20) + "." + strings.Repeat("f", 20)

	reviewer = NewKubernetesTokenReviewer(KubernetesTokenReviewerOptions{
		ReviewerTokenPath: tokPath,
		CAPath:            caPath,
		Now: func() time.Time {
			if transport1Done.Load() && hookFired.CompareAndSwap(false, true) {
				entered := make(chan struct{})
				go func() {
					defer close(fresh2Done)
					close(entered)
					fresh2Res, fresh2Err = reviewer.Review(t.Context(), jwt, ReviewOptions{Fresh: true})
				}()
				<-entered
				for range 2000 {
					runtime.Gosched()
				}
			}
			return t0
		},
		Transport: func(_ context.Context, _ TokenReviewHTTPRequest) (TokenReviewHTTPResponse, error) {
			n := calls.Add(1)
			if n == 1 {
				defer transport1Done.Store(true)
			}
			return TokenReviewHTTPResponse{
				Status: http.StatusOK,
				Body: map[string]any{
					"status": map[string]any{
						"authenticated": true,
						"audiences":     []any{TenantBindingAudience},
						"user": map[string]any{
							"username": "system:serviceaccount:octogee:octogee-gw-call-" + strconv.Itoa(int(n)),
						},
					},
				},
			}, nil
		},
	})

	res1, err := reviewer.Review(t.Context(), jwt, ReviewOptions{Fresh: true})
	if err != nil {
		t.Fatalf("initial Fresh Review error: %v", err)
	}
	if !res1.Authenticated || res1.SAName != "octogee-gw-call-1" {
		t.Fatalf("unexpected initial Fresh ReviewResult: %+v", res1)
	}

	<-fresh2Done
	if fresh2Err != nil {
		t.Fatalf("concurrent Fresh Review error: %v", fresh2Err)
	}
	if !fresh2Res.Authenticated || fresh2Res.SAName != "octogee-gw-call-2" {
		t.Fatalf("expected Fresh caller arriving during Flight 1 cache publication not to join finishing Flight 1, got %+v (calls=%d)", fresh2Res, calls.Load())
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("expected 2 distinct TokenReview RPCs, got %d", got)
	}

	// Subsequent non-fresh Review must hit the populated cache from Flight 2 with 0 extra RPCs.
	cachedRes, err := reviewer.Review(t.Context(), jwt)
	if err != nil {
		t.Fatalf("cached Review error: %v", err)
	}
	if !cachedRes.Authenticated || cachedRes.SAName != "octogee-gw-call-2" {
		t.Fatalf("expected cache to hold call-2 result, got %+v", cachedRes)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("expected cached Review to hit cache (2 total RPCs), got %d", got)
	}
}

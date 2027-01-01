package control

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/broker"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/pgstore"
)

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }

type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn, 16), closed: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, errors.New("closed")
	}
}

func (l *pipeListener) Close() error {
	select {
	case <-l.closed:
	default:
		close(l.closed)
	}
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

func newPipeTLSClient(t *testing.T, handler http.Handler) (*http.Client, func()) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		DNSNames:     []string{"k8s.pipe"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}
	parsedCert, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(parsedCert)

	srv := &http.Server{
		Handler:   handler,
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
	}
	rawLn := newPipeListener()
	ln := tls.NewListener(rawLn, srv.TLSConfig)
	go func() { _ = srv.Serve(ln) }()
	cli := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				c1, c2 := net.Pipe()
				select {
				case rawLn.conns <- c2:
					return c1, nil
				case <-rawLn.closed:
					_ = c1.Close()
					_ = c2.Close()
					return nil, errors.New("closed")
				case <-ctx.Done():
					_ = c1.Close()
					_ = c2.Close()
					return nil, ctx.Err()
				}
			},
		},
	}
	return cli, func() { _ = srv.Close(); _ = rawLn.Close() }
}

func fakeJWT(parts ...string) string {
	return parts[0] + "." + parts[1] + "." + parts[2]
}

func signOperatorJWT(t *testing.T, priv ed25519.PrivateKey, claims map[string]any) string {
	t.Helper()
	hdrJSON, _ := json.Marshal(map[string]any{"alg": "EdDSA", "typ": "JWT"})
	clJSON, _ := json.Marshal(claims)
	hEnc := base64.RawURLEncoding.EncodeToString(hdrJSON)
	cEnc := base64.RawURLEncoding.EncodeToString(clJSON)
	signingInput := hEnc + "." + cEnc
	sig := ed25519.Sign(priv, []byte(signingInput))
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestControlAuthAndOperatorJWT(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	spki, _ := x509.MarshalPKIXPublicKey(pub)
	pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: spki}))

	var reviewCalls atomic.Int32
	ledger := pgstore.NewInMemoryUsageLedger()
	nowMs := int64(1700000000000)

	env := map[string]string{
		"K8S_NAMESPACE":                   "octogee",
		"LLM_BROKER_OPERATOR_PUBLIC_KEY":  pubPEM,
		"FLEET_OPERATOR_TOKEN_AUDIENCE":   "octogee-control",
		"LLM_BROKER_CONTROL_BEARER_TOKEN": "static-control-secret",
	}
	validSATok := fakeJWT("eyJhbGciOiJSUzI1NiJ9", "eyJpc3MiOiJrdWJlcm5ldGVzIn0", "sig_valid_token_0001")
	wrongSATok := fakeJWT("eyJhbGciOiJSUzI1NiJ9", "eyJpc3MiOiJrdWJlcm5ldGVzIn0", "sig_wrong_sa_0000001")
	h := NewHandler(RouterDeps{
		Ledger: ledger,
		Rails:  broker.PlatformRailRegistry(),
		Getenv: func(k string) string { return env[k] },
		Now:    func() int64 { return nowMs },
		Reviewer: func(_ context.Context, tok string) (ServiceAccountReview, error) {
			reviewCalls.Add(1)
			if tok == validSATok {
				return ServiceAccountReview{
					Authenticated: true,
					Namespace:     "octogee",
					SAName:        "octogee-api",
					Audiences:     []string{"octogee-api"},
				}, nil
			}
			if tok == wrongSATok {
				return ServiceAccountReview{
					Authenticated: true,
					Namespace:     "octogee",
					SAName:        "untrusted-sa",
					Audiences:     []string{"octogee-api"},
				}, nil
			}
			return ServiceAccountReview{Authenticated: false}, nil
		},
	})

	req := httptest.NewRequest(http.MethodGet, "/v1/usage/events", nil)
	req.Header.Set(K8sSATokenHeader, "not-a-jwt")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || reviewCalls.Load() != 0 {
		t.Fatalf("expected 401 fast-fail without calling reviewer, got status=%d calls=%d", rec.Code, reviewCalls.Load())
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/usage/events", nil)
	req.Header.Set(K8sSATokenHeader, wrongSATok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for untrusted SA, got %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/usage/events", nil)
	req.Header.Set(K8sSATokenHeader, validSATok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for allowed SA, got %d (%s)", rec.Code, rec.Body.String())
	}

	iat := nowMs / 1000
	opTok := signOperatorJWT(t, priv, map[string]any{
		"iss": operatorKeyIssuer,
		"sub": "operator:chris",
		"aud": "octogee-control",
		"iat": iat,
		"exp": iat + 300,
	})
	req = httptest.NewRequest(http.MethodGet, "/v1/usage/events", nil)
	req.Header.Set("Authorization", "Bearer "+opTok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid operator JWT, got %d (%s)", rec.Code, rec.Body.String())
	}

	wrongIssuerTok := signOperatorJWT(t, priv, map[string]any{
		"iss": "other",
		"sub": "operator:chris",
		"aud": "octogee-control",
		"iat": iat,
		"exp": iat + 300,
	})
	req = httptest.NewRequest(http.MethodGet, "/v1/usage/events", nil)
	req.Header.Set("Authorization", "Bearer "+wrongIssuerTok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for non-operator issuer, got %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/usage/events", nil)
	req.Header.Set("Authorization", "Bearer static-control-secret")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for static bearer token, got %d", rec.Code)
	}
}

func TestInClusterServiceAccountReviewerOverPipeAndCache(t *testing.T) {
	tmpDir := t.TempDir()
	tokPath := filepath.Join(tmpDir, "token")
	if err := os.WriteFile(tokPath, []byte("reviewer-sa-jwt\n"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}

	var calls atomic.Int32
	cli, cleanup := newPipeTLSClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/apis/authentication.k8s.io/v1/tokenreviews" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer reviewer-sa-jwt" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var tr map[string]any
		_ = json.Unmarshal(body, &tr)
		spec, _ := tr["spec"].(map[string]any)
		if spec["token"] == "h.p.s" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": map[string]any{
					"authenticated": true,
					"audiences":     []string{"octogee-api"},
					"user": map[string]any{
						"username": "system:serviceaccount:octogee:octogee-api",
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": map[string]any{"authenticated": false}})
	}))
	defer cleanup()

	var nowMs atomic.Int64
	nowMs.Store(1000)
	env := map[string]string{
		"KUBERNETES_SERVICE_HOST": "k8s.pipe",
		"KUBERNETES_SERVICE_PORT": "443",
		"K8S_REVIEWER_TOKEN_PATH": tokPath,
	}
	reviewer := NewInClusterServiceAccountReviewer(func(k string) string { return env[k] }, "octogee-api", nowMs.Load, cli)

	res1, err := reviewer(context.Background(), "h.p.s")
	if err != nil || !res1.Authenticated || res1.Namespace != "octogee" || res1.SAName != "octogee-api" {
		t.Fatalf("unexpected review1: %+v, err=%v", res1, err)
	}
	res2, err := reviewer(context.Background(), "h.p.s")
	if err != nil || !res2.Authenticated || calls.Load() != 1 {
		t.Fatalf("expected cached review reuse (1 call), got calls=%d err=%v", calls.Load(), err)
	}
}

func TestInClusterServiceAccountReviewerReusesConnectionsUntilTheCAChanges(t *testing.T) {
	var newConns atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": map[string]any{
				"authenticated": true,
				"user":          map[string]any{"username": "system:serviceaccount:octogee:octogee-api"},
			},
		})
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.StartTLS()
	defer srv.Close()

	tmpDir := t.TempDir()
	tokPath := filepath.Join(tmpDir, "token")
	caPath := filepath.Join(tmpDir, "ca.crt")
	if err := os.WriteFile(tokPath, []byte("reviewer-sa-jwt"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	serverCA := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(caPath, serverCA, 0o600); err != nil {
		t.Fatalf("write CA file: %v", err)
	}
	host, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	env := map[string]string{
		"KUBERNETES_SERVICE_HOST": host,
		"KUBERNETES_SERVICE_PORT": port,
		"K8S_REVIEWER_TOKEN_PATH": tokPath,
		"K8S_REVIEWER_CA_PATH":    caPath,
	}
	reviewer := NewInClusterServiceAccountReviewer(func(k string) string { return env[k] }, "octogee-api", func() int64 { return 1000 }, nil)

	for _, token := range []string{"a.b.c", "d.e.f", "g.h.i"} {
		if res, err := reviewer(context.Background(), token); err != nil || !res.Authenticated {
			t.Fatalf("review %s: %+v, err=%v", token, res, err)
		}
	}
	if got := newConns.Load(); got != 1 {
		t.Fatalf("expected one connection across reviews, got %d", got)
	}

	if err := os.WriteFile(caPath, append(append([]byte{}, serverCA...), serverCA...), 0o600); err != nil {
		t.Fatalf("rewrite CA file: %v", err)
	}
	if res, err := reviewer(context.Background(), "j.k.l"); err != nil || !res.Authenticated {
		t.Fatalf("review after CA change: %+v, err=%v", res, err)
	}
	if got := newConns.Load(); got != 2 {
		t.Fatalf("expected a new connection after the CA changed, got %d", got)
	}

	srv.CloseClientConnections()
	if res, err := reviewer(context.Background(), "m.n.o"); err != nil || !res.Authenticated {
		t.Fatalf("review after the server closed the idle connection: %+v, err=%v", res, err)
	}
	if got := newConns.Load(); got != 3 {
		t.Fatalf("expected a new connection after the server closed the idle one, got %d", got)
	}
}

func TestTokenReviewClientExpiresIdleConnectionsAndBypassesProxies(t *testing.T) {
	tr, ok := newTokenReviewClient("").Transport.(*http.Transport)
	if !ok || tr.IdleConnTimeout <= 0 || tr.IdleConnTimeout > 90*time.Second {
		t.Fatalf("expected a bounded idle connection timeout, got %+v", tr)
	}
	if tr.Proxy != nil {
		t.Fatal("expected TokenReview requests to bypass environment proxies")
	}
}

func TestControlRoutesGrantsBudgetsBalanceAndUsage(t *testing.T) {
	ledger := pgstore.NewInMemoryUsageLedger()
	nowMs := int64(1700000000000)
	var invalidated []string

	env := map[string]string{"LLM_BROKER_CONTROL_BEARER_TOKEN": "ctrl"}
	h := NewHandler(RouterDeps{
		Ledger: ledger,
		Rails:  broker.PlatformRailRegistry(),
		Getenv: func(k string) string { return env[k] },
		Now:    func() int64 { return nowMs },
		OnGrantChanged: func(uid string) {
			invalidated = append(invalidated, uid)
		},
	})

	doReq := func(method, path string, body any) *httptest.ResponseRecorder {
		var rBody io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rBody = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, path, rBody)
		req.Header.Set("Authorization", "Bearer ctrl")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	putBad := doReq(http.MethodPut, "/v1/owners/u1/grant", map[string]any{
		"rail":   "funded_budget",
		"limits": map[string]any{},
		"policy": map[string]any{},
	})
	if putBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when fundedBudget missing, got %d", putBad.Code)
	}

	putOK := doReq(http.MethodPut, "/v1/owners/u1/grant", map[string]any{
		"rail": "funded_budget",
		"limits": map[string]any{
			"spendWindowUsd":    5,
			"spendWeekUsd":      10,
			"requestsPerMinute": 30,
		},
		"policy": map[string]any{
			"freeTier":      false,
			"houseFallback": true,
		},
		"fundedBudget": map[string]any{
			"ledgerKey":     "starter-u1",
			"ownerUid":      "u1",
			"capUsd":        2.5,
			"hardCapUsd":    5.0,
			"expiresAtMs":   nowMs + 86400000,
			"ledgerBinding": map[string]any{"grantId": "g-1"},
			"unlockSchedule": []any{
				map[string]any{"atMs": nowMs, "capUsd": 2.5},
				map[string]any{"atMs": nowMs + 10000, "capUsd": 5.0},
			},
		},
		"priceMultiplier":    1.25,
		"webPriceMultiplier": nil,
	})
	if putOK.Code != http.StatusOK {
		t.Fatalf("PUT grant failed: %d %s", putOK.Code, putOK.Body.String())
	}
	if len(invalidated) != 1 || invalidated[0] != "u1" {
		t.Fatalf("expected OnGrantChanged(u1), got %v", invalidated)
	}

	getOK := doReq(http.MethodGet, "/v1/owners/u1/grant", nil)
	if getOK.Code != http.StatusOK {
		t.Fatalf("GET grant failed: %d", getOK.Code)
	}

	adjOK := doReq(http.MethodPost, "/v1/owners/u1/balance/adjust", map[string]any{
		"deltaUsd":       3.0,
		"idempotencyKey": "k-1",
	})
	if adjOK.Code != http.StatusOK {
		t.Fatalf("adjust balance failed: %d %s", adjOK.Code, adjOK.Body.String())
	}
	var adjRes model.AdjustBalanceResult
	_ = json.Unmarshal(adjOK.Body.Bytes(), &adjRes)
	if !adjRes.Applied || adjRes.BalanceUsd != 3.0 {
		t.Fatalf("unexpected adjust result: %+v", adjRes)
	}
	adjReplay := doReq(http.MethodPost, "/v1/owners/u1/balance/adjust", map[string]any{
		"deltaUsd":       3.0,
		"idempotencyKey": "k-1",
	})
	if adjReplay.Code != http.StatusOK {
		t.Fatalf("adjust replay failed: %d", adjReplay.Code)
	}
	_ = json.Unmarshal(adjReplay.Body.Bytes(), &adjRes)
	if adjRes.Applied || adjRes.BalanceUsd != 3.0 {
		t.Fatalf("expected replay applied=false: %+v", adjRes)
	}

	fbPut := doReq(http.MethodPut, "/v1/owners/u1/funded-budgets/starter-u1", map[string]any{
		"binding":     map[string]any{"grantId": "g-1"},
		"expiresAtMs": nowMs + 86400000,
	})
	if fbPut.Code != http.StatusOK {
		t.Fatalf("PUT funded-budget failed: %d %s", fbPut.Code, fbPut.Body.String())
	}
	fbConflict := doReq(http.MethodPut, "/v1/owners/u2/funded-budgets/starter-u1", map[string]any{
		"binding":     map[string]any{"grantId": "g-1"},
		"expiresAtMs": nowMs + 86400000,
	})
	if fbConflict.Code != http.StatusConflict {
		t.Fatalf("expected 409 funded-budget conflict, got %d", fbConflict.Code)
	}
	fbGet := doReq(http.MethodGet, "/v1/owners/u1/funded-budgets/starter-u1", nil)
	if fbGet.Code != http.StatusOK {
		t.Fatalf("GET funded-budget failed: %d", fbGet.Code)
	}

	_, _ = ledger.Record(context.Background(), model.ModelBrokerUsageLedgerEntry{
		EventID:     "ev-ctrl-1",
		OwnerKey:    "u1",
		CreatedAt:   nowMs,
		ExpiresAt:   nowMs + 86400000,
		TotalTokens: 40,
		CostUsd:     0.25,
		ChargeUsd:   0.25,
		Event: map[string]any{
			"requestId":   "req-ctrl-1",
			"model":       "claude-haiku-4-5",
			"totalTokens": 40,
			"costUsd":     0.25,
			"chargeUsd":   0.25,
		},
	})

	sum := doReq(http.MethodGet, "/v1/owners/u1/usage/summary", nil)
	if sum.Code != http.StatusOK {
		t.Fatalf("usage summary failed: %d", sum.Code)
	}
	badEvents := doReq(http.MethodGet, "/v1/usage/events?afterSeq=-1", nil)
	if badEvents.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on negative afterSeq, got %d", badEvents.Code)
	}
	evList := doReq(http.MethodGet, "/v1/usage/events?afterSeq=0&limit=10", nil)
	if evList.Code != http.StatusOK {
		t.Fatalf("list usage events failed: %d", evList.Code)
	}

	delOK := doReq(http.MethodDelete, "/v1/owners/u1/grant", nil)
	if delOK.Code != http.StatusNoContent {
		t.Fatalf("DELETE grant failed: %d", delOK.Code)
	}
	getMissing := doReq(http.MethodGet, "/v1/owners/u1/grant", nil)
	if getMissing.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete grant, got %d", getMissing.Code)
	}
}

type controlLogEntry struct {
	level  string
	msg    string
	fields map[string]any
}

type recordingControlLogger struct {
	entries []controlLogEntry
}

func (l *recordingControlLogger) Info(msg string, fields map[string]any) {
	cp := make(map[string]any, len(fields))
	for k, v := range fields {
		cp[k] = v
	}
	l.entries = append(l.entries, controlLogEntry{level: "info", msg: msg, fields: cp})
}

func (l *recordingControlLogger) Error(msg string, fields map[string]any) {
	cp := make(map[string]any, len(fields))
	for k, v := range fields {
		cp[k] = v
	}
	l.entries = append(l.entries, controlLogEntry{level: "error", msg: msg, fields: cp})
}

func TestControlFinancialMutationRBACAndAudit(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	spki, _ := x509.MarshalPKIXPublicKey(pub)
	pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: spki}))

	nowMs := int64(1700000000000)
	ledger := pgstore.NewInMemoryUsageLedger()
	logger := &recordingControlLogger{}

	saTokens := map[string]string{
		fakeJWT("eyJhbGciOiJSUzI1NiJ9", "eyJpc3MiOiJrdWJlcm5ldGVzIn0", "sig_cron_00000000001"): "octogee-cron",
		fakeJWT("eyJhbGciOiJSUzI1NiJ9", "eyJpc3MiOiJrdWJlcm5ldGVzIn0", "sig_readonly_0000001"): "octogee-readonly",
		fakeJWT("eyJhbGciOiJSUzI1NiJ9", "eyJpc3MiOiJrdWJlcm5ldGVzIn0", "sig_api_000000000001"): "octogee-api",
		fakeJWT("eyJhbGciOiJSUzI1NiJ9", "eyJpc3MiOiJrdWJlcm5ldGVzIn0", "sig_product_api_0001"): "billing-api",
		fakeJWT("eyJhbGciOiJSUzI1NiJ9", "eyJpc3MiOiJrdWJlcm5ldGVzIn0", "sig_product_ctrl_001"): "billing-worker",
		fakeJWT("eyJhbGciOiJSUzI1NiJ9", "eyJpc3MiOiJrdWJlcm5ldGVzIn0", "sig_glm_ctrl_0000001"): "octogee-glm-controller",
	}
	tokenForSA := func(sa string) string {
		for tok, name := range saTokens {
			if name == sa {
				return tok
			}
		}
		t.Fatalf("missing token for SA %q", sa)
		return ""
	}

	env := map[string]string{
		"K8S_NAMESPACE":                    "octogee",
		"LLM_BROKER_CONTROL_FINANCIAL_SAS": "octogee-api,billing-api,billing-worker,octogee-glm-controller",
		"LLM_BROKER_CONTROL_ALLOWED_SAS":   "octogee-api,billing-api,billing-worker,octogee-glm-controller,octogee-cron,octogee-readonly",
		"LLM_BROKER_OPERATOR_PUBLIC_KEY":   pubPEM,
		"FLEET_OPERATOR_TOKEN_AUDIENCE":    "octogee-control",
		"LLM_BROKER_CONTROL_BEARER_TOKEN":  "static-control-secret",
	}
	deps := RouterDeps{
		Ledger: ledger,
		Rails:  broker.PlatformRailRegistry(),
		Getenv: func(k string) string { return env[k] },
		Now:    func() int64 { return nowMs },
		Logger: logger,
		Reviewer: func(_ context.Context, tok string) (ServiceAccountReview, error) {
			if sa, ok := saTokens[tok]; ok {
				return ServiceAccountReview{
					Authenticated: true,
					Namespace:     "octogee",
					SAName:        sa,
					Audiences:     []string{"octogee-api"},
				}, nil
			}
			return ServiceAccountReview{Authenticated: false}, nil
		},
	}
	h := NewHandler(deps)
	// The complete default writer set must stay independent of deployment readers.
	defaults := deps
	defaults.Getenv = func(k string) string {
		if k == "LLM_BROKER_CONTROL_FINANCIAL_SAS" {
			return ""
		}
		return env[k]
	}
	wantDefault := map[string]struct{}{"octogee-api": {}, "octogee-glm-controller": {}}
	if writers := newControlAuthConfig(defaults).financialSAs; !maps.Equal(writers, wantDefault) {
		t.Fatalf("unexpected default writers: %v", writers)
	}
	// Membership in only one list never grants mutation rights.
	for _, tc := range []struct {
		sa, allowed, writers string
		read, write          bool
	}{
		{"octogee-api", "", "", true, true},
		{"octogee-glm-controller", "", "", true, true},
		{"octogee-cron", "", "", true, false},
		{"billing-api", "billing-api,billing-worker", "", true, false},
		{"billing-worker", "billing-api,billing-worker", "", true, false},
		{"octogee-api", "", " , ", true, false},
		{"octogee-glm-controller", "", "  ", true, false},
		{"octogee-api", "octogee-api,billing-api", "billing-api", true, false},
		{"billing-api", "octogee-api,billing-api", "billing-api", true, true},
		{"billing-api", "octogee-api", "billing-api", false, false},
	} {
		cfg := deps
		cfg.Getenv = func(k string) string {
			switch k {
			case "LLM_BROKER_CONTROL_ALLOWED_SAS":
				return tc.allowed
			case "LLM_BROKER_CONTROL_FINANCIAL_SAS":
				return tc.writers
			}
			return env[k]
		}
		req := httptest.NewRequest(http.MethodGet, "/v1/owners/u1/balance", nil)
		req.Header.Set(K8sSATokenHeader, tokenForSA(tc.sa))
		principal, _, _, ok := newControlAuthConfig(cfg).authenticate(req)
		if ok != tc.read || principal.canMutateFinancial != tc.write {
			t.Errorf("%+v: read=%v write=%v", tc, ok, principal.canMutateFinancial)
		}
	}

	doSAReq := func(sa, method, path string, body any) *httptest.ResponseRecorder {
		var rBody io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rBody = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, path, rBody)
		req.Header.Set(K8sSATokenHeader, tokenForSA(sa))
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	doBearerReq := func(bearer, method, path string, body any) *httptest.ResponseRecorder {
		var rBody io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rBody = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, path, rBody)
		req.Header.Set("Authorization", "Bearer "+bearer)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Read-only SAs including octogee-cron keep read access but are denied all financial mutations.
	for _, sa := range []string{"octogee-cron", "octogee-readonly"} {
		for _, path := range []string{"/v1/usage/events", "/v1/owners/u1/usage/summary", "/v1/owners/u1/balance"} {
			if rec := doSAReq(sa, http.MethodGet, path, nil); rec.Code != http.StatusOK {
				t.Fatalf("%s GET %s: got %d (%s), want 200", sa, path, rec.Code, rec.Body.String())
			}
		}
		mutations := []struct {
			method string
			path   string
			body   any
		}{
			{http.MethodPost, "/v1/owners/u1/balance/adjust", map[string]any{"idempotencyKey": "k-" + sa, "deltaUsd": 100.0}},
			{http.MethodPut, "/v1/owners/u1/grant", map[string]any{"rail": "operator", "limits": map[string]any{}, "policy": map[string]any{}}},
			{http.MethodDelete, "/v1/owners/u1/grant", nil},
			{http.MethodPut, "/v1/owners/u1/funded-budgets/fb-" + sa, map[string]any{"binding": map[string]any{"grantId": "g-1"}, "expiresAtMs": nowMs + 60000}},
		}
		for _, m := range mutations {
			rec := doSAReq(sa, m.method, m.path, m.body)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s %s %s: got %d (%s), want 403", sa, m.method, m.path, rec.Code, rec.Body.String())
			}
		}
	}
	if len(logger.entries) != 0 {
		t.Fatalf("expected no audit log entries for rejected mutations, got %+v", logger.entries)
	}

	// Legitimate writer SAs can mutate and produce structured audit logs.
	wantLogs := []struct {
		actor  string
		owner  string
		action string
	}{}
	for i, sa := range []string{"octogee-api", "billing-api", "billing-worker", "octogee-glm-controller"} {
		rec := doSAReq(sa, http.MethodPost, "/v1/owners/u1/balance/adjust", map[string]any{
			"idempotencyKey": sa + "-k1",
			"deltaUsd":       float64(i + 1),
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("%s balance adjust: got %d (%s), want 200", sa, rec.Code, rec.Body.String())
		}
		wantLogs = append(wantLogs, struct {
			actor  string
			owner  string
			action string
		}{actor: "system:serviceaccount:octogee:" + sa, owner: "u1", action: "adjust_balance"})
	}

	// Operator JWT records sub as actor on grant, funded-budget, and delete mutations.
	iat := nowMs / 1000
	opTok := signOperatorJWT(t, priv, map[string]any{
		"iss": operatorKeyIssuer,
		"sub": "operator:chris",
		"aud": "octogee-control",
		"iat": iat,
		"exp": iat + 300,
	})
	if rec := doBearerReq(opTok, http.MethodPut, "/v1/owners/u2/grant", map[string]any{"rail": "operator", "limits": map[string]any{}, "policy": map[string]any{}}); rec.Code != http.StatusOK {
		t.Fatalf("operator PUT grant: got %d (%s)", rec.Code, rec.Body.String())
	}
	wantLogs = append(wantLogs, struct {
		actor  string
		owner  string
		action string
	}{actor: "operator:chris", owner: "u2", action: "put_grant"})

	if rec := doBearerReq(opTok, http.MethodPut, "/v1/owners/u2/funded-budgets/fb-op", map[string]any{"binding": map[string]any{"grantId": "g-op"}, "expiresAtMs": nowMs + 60000}); rec.Code != http.StatusOK {
		t.Fatalf("operator PUT funded-budget: got %d (%s)", rec.Code, rec.Body.String())
	}
	wantLogs = append(wantLogs, struct {
		actor  string
		owner  string
		action string
	}{actor: "operator:chris", owner: "u2", action: "put_funded_budget"})

	if rec := doBearerReq(opTok, http.MethodDelete, "/v1/owners/u2/grant", nil); rec.Code != http.StatusNoContent {
		t.Fatalf("operator DELETE grant: got %d (%s)", rec.Code, rec.Body.String())
	}
	wantLogs = append(wantLogs, struct {
		actor  string
		owner  string
		action string
	}{actor: "operator:chris", owner: "u2", action: "delete_grant"})

	if rec := doBearerReq("static-control-secret", http.MethodPost, "/v1/owners/u3/balance/adjust", map[string]any{"idempotencyKey": "static-k1", "deltaUsd": 2.0}); rec.Code != http.StatusOK {
		t.Fatalf("static bearer adjust: got %d (%s)", rec.Code, rec.Body.String())
	}
	wantLogs = append(wantLogs, struct {
		actor  string
		owner  string
		action string
	}{actor: "static-bearer", owner: "u3", action: "adjust_balance"})

	if len(logger.entries) != len(wantLogs) {
		t.Fatalf("got %d audit log entries, want %d: %+v", len(logger.entries), len(wantLogs), logger.entries)
	}
	for i, want := range wantLogs {
		entry := logger.entries[i]
		if entry.level != "info" || entry.fields["actorDigest"] != auditDigest(want.actor) || entry.fields["ownerDigest"] != auditDigest(want.owner) || entry.fields["action"] != want.action {
			t.Errorf("audit log[%d]: got %+v, want actorDigest=%q ownerDigest=%q action=%q", i, entry, auditDigest(want.actor), auditDigest(want.owner), want.action)
		}
	}
}

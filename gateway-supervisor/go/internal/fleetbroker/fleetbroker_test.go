package fleetbroker

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{
		conns:  make(chan net.Conn, 8),
		closed: make(chan struct{}),
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr {
	return &net.UnixAddr{Name: "pipe", Net: "pipe"}
}

func (l *pipeListener) DialContext(_ context.Context, _, _ string) (net.Conn, error) {
	c, s := net.Pipe()
	select {
	case l.conns <- s:
		return c, nil
	case <-l.closed:
		_ = c.Close()
		_ = s.Close()
		return nil, net.ErrClosed
	}
}

func TestInternalFetchHeadersAndLoopbackGuard(t *testing.T) {
	dir := t.TempDir()
	saPath := filepath.Join(dir, "sa-token")
	if err := os.WriteFile(saPath, []byte("ksa-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	pl := newPipeListener()
	var seenHeaders http.Header
	var seenPath string
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seenHeaders = r.Header.Clone()
			seenPath = r.URL.Path
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}),
	}
	go func() { _ = srv.Serve(pl) }()
	defer func() {
		_ = srv.Close()
		_ = pl.Close()
	}()

	httpClient := &http.Client{Transport: &http.Transport{DialContext: pl.DialContext}}
	env := map[string]string{
		"OCTOGEE_API_SA_TOKEN_PATH": saPath,
		"INTERNAL_SERVICE_KEY":      "internal-secret",
	}

	resp, err := InternalFetch(context.Background(), FetchOptions{
		Method:     http.MethodGet,
		URL:        "http://127.0.0.1:3001/internal/connectors/github/materialize",
		Headers:    map[string]string{InternalServiceKeyHeader: "spoofed"},
		LookupEnv:  func(k string) string { return env[k] },
		HTTPClient: httpClient,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if seenPath != "/internal/connectors/github/materialize" {
		t.Fatalf("path = %s", seenPath)
	}
	if seenHeaders.Get(K8sSATokenHeader) != "ksa-secret" {
		t.Fatalf("sa token = %q", seenHeaders.Get(K8sSATokenHeader))
	}
	if seenHeaders.Get(InternalServiceKeyHeader) != "internal-secret" {
		t.Fatalf("internal key = %q", seenHeaders.Get(InternalServiceKeyHeader))
	}

	resp2, err := InternalFetch(context.Background(), FetchOptions{
		Method:     http.MethodGet,
		URL:        "http://api.github.com/user",
		Headers:    map[string]string{InternalServiceKeyHeader: "spoofed"},
		LookupEnv:  func(k string) string { return env[k] },
		HTTPClient: httpClient,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp2.Body.Close()
	if seenHeaders.Get(InternalServiceKeyHeader) != "" {
		t.Fatalf("expected internal key stripped on non-loopback origin, got %q", seenHeaders.Get(InternalServiceKeyHeader))
	}

	if err := os.Remove(saPath); err != nil {
		t.Fatal(err)
	}
	_, err = InternalFetch(context.Background(), FetchOptions{
		Method:                http.MethodGet,
		URL:                   "http://127.0.0.1:3001/x",
		RequireProjectedToken: true,
		LookupEnv:             func(k string) string { return env[k] },
		HTTPClient:            httpClient,
	})
	if err == nil || err.Error() != "projected service-account token unavailable" {
		t.Fatalf("expected missing token error, got %v", err)
	}
}

func TestInternalFetchDisallowRedirects(t *testing.T) {
	pl := newPipeListener()
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://127.0.0.1:3001/other", http.StatusFound)
		}),
	}
	go func() { _ = srv.Serve(pl) }()
	defer func() {
		_ = srv.Close()
		_ = pl.Close()
	}()

	httpClient := &http.Client{Transport: &http.Transport{DialContext: pl.DialContext}}
	_, err := InternalFetch(context.Background(), FetchOptions{
		URL:               "http://127.0.0.1:3001/start",
		DisallowRedirects: true,
		LookupEnv:         func(string) string { return "" },
		HTTPClient:        httpClient,
	})
	if err == nil {
		t.Fatal("expected redirect error")
	}
}

func TestFleetBrokerClientMethodsAndDenials(t *testing.T) {
	dir := t.TempDir()
	credPath := filepath.Join(dir, "cred")
	if err := os.WriteFile(credPath, []byte("cred-tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	pl := newPipeListener()
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			switch r.URL.Path {
			case "/internal/fleet/builder-identity":
				if r.Header.Get(GatewayCredentialTokenHeader) != "cred-tok" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				if body["nativeBoot"] != true {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"identity":{"gatewayId":"gw-alice","state":"claimed","ownerUid":"uid-alice","builderSlug":"alice","leaseId":"l1","generation":2,"bootMode":"prelaunch"}}`))
			case "/internal/fleet/assignment-roster":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"assignments":[{"uid":"uid-alice","state":"serving","epoch":0}]}`))
			case "/internal/fleet/npm-registry-credentials":
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":"forbidden: ` + RetiredVMBindingDenialReason + `"}`))
			case "/internal/fleet/uid-for-slug":
				if body["slug"] == "missing" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_, _ = w.Write([]byte(`{"uid":"uid-alice"}`))
			case "/internal/fleet/set-toolchain-status":
				if body["uid"] != "uid-alice" || body["status"] != "ready" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}),
	}
	go func() { _ = srv.Serve(pl) }()
	defer func() {
		_ = srv.Close()
		_ = pl.Close()
	}()

	env := map[string]string{
		"FLEET_BROKER_URL":                      "http://pipe",
		"OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": credPath,
	}
	client := NewClient("gw-alice", "", ClientOptions{
		LookupEnv:  func(k string) string { return env[k] },
		HTTPClient: &http.Client{Transport: &http.Transport{DialContext: pl.DialContext}},
	})

	id, err := client.BuilderIdentity(context.Background(), BuilderIdentityOptions{NativeBoot: true})
	if err != nil || id.BuilderSlug != "alice" || id.BootMode != "prelaunch" {
		t.Fatalf("BuilderIdentity = %+v, %v", id, err)
	}

	roster, err := client.AssignmentRoster(context.Background())
	if err != nil || len(roster) != 1 || roster[0].UID != "uid-alice" || roster[0].State != "serving" || roster[0].Epoch != 0 {
		t.Fatalf("AssignmentRoster = %+v, %v", roster, err)
	}

	_, err = client.NPMRegistryCredentials(context.Background(), "alice")
	if !IsRetiredVMBindingDenial(err) {
		t.Fatalf("expected IsRetiredVMBindingDenial, got %v", err)
	}
	if strings.Contains(err.Error(), RetiredVMBindingDenialReason) {
		t.Fatalf("expected error body redacted on npm-registry-credentials: %s", err.Error())
	}

	uid, err := client.UIDForSlug(context.Background(), "missing")
	if err != nil || uid != "" {
		t.Fatalf("UIDForSlug missing = %q, %v", uid, err)
	}
	uid, err = client.UIDForSlug(context.Background(), "alice")
	if err != nil || uid != "uid-alice" {
		t.Fatalf("UIDForSlug alice = %q, %v", uid, err)
	}
	if err := client.SetToolchainStatus(context.Background(), "uid-alice", "ready"); err != nil {
		t.Fatalf("SetToolchainStatus: %v", err)
	}

	mismatchErr := &HTTPError{
		Message:      "forbidden",
		Status:       http.StatusForbidden,
		DenialReason: GatewayBindingMismatchReason,
	}
	if !IsGatewayBindingMismatch(mismatchErr) || IsGatewayBindingMismatch(errors.New("other")) {
		t.Fatal("IsGatewayBindingMismatch failed")
	}
	if !IsNotFound(&HTTPError{Status: http.StatusNotFound}) || IsNotFound(mismatchErr) {
		t.Fatal("IsNotFound failed")
	}
}

func TestFleetBrokerWave3Methods(t *testing.T) {
	dir := t.TempDir()
	credPath := filepath.Join(dir, "cred")
	if err := os.WriteFile(credPath, []byte("cred-tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	pl := newPipeListener()
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/internal/fleet/assigned-users":
				if body["completeOnly"] != false || body["gatewayId"] != "gw-alice" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				_, _ = w.Write([]byte(`{"users":[{"uid":"u1","slug":"alice","contextTemplateKey":"default","planInputs":{},"persona":null}]}`))
			case "/internal/fleet/openclaw-boot/claim":
				_, _ = w.Write([]byte(`{"action":"doctor","sourceDoctor":{"requestId":"req-1","agentIds":["octogee-alice-coach"],"postgresAgentStores":[{"agentId":"octogee-alice-coach","storeId":"s1","schema":"sch1"}],"schedulerStateRecovery":true}}`))
			case "/internal/fleet/openclaw-boot/doctor-current":
				w.WriteHeader(http.StatusNoContent)
			case "/internal/fleet/openclaw-boot/doctor-complete":
				w.WriteHeader(http.StatusNoContent)
			case "/internal/fleet/openclaw-boot/healthy":
				w.WriteHeader(http.StatusNoContent)
			case "/internal/fleet/blob/materialization/manifest/read-url":
				_, _ = w.Write([]byte(`{"url":"https://signed.test/manifest","method":"GET","gcsPath":"customers/alice/projects/app/.files/manifest.json","expiresAt":"2026-12-13T00:00:00Z"}`))
			case "/internal/fleet/blob/materialization/read-url":
				_, _ = w.Write([]byte(`{"download":{"url":"https://signed.test/blob","method":"GET","gcsPath":"customers/alice/projects/app/a.png","expiresAt":"2026-12-13T00:00:00Z"},"generation":"17","size":3,"md5Hash":"kAFQmDzST7DWlj99KOF/cg=="}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}),
	}
	go func() { _ = srv.Serve(pl) }()
	defer func() {
		_ = srv.Close()
		_ = pl.Close()
	}()

	env := map[string]string{
		"FLEET_BROKER_URL":                      "http://pipe",
		"OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": credPath,
	}
	client := NewClient("gw-alice", "rev-1", ClientOptions{
		LookupEnv:  func(k string) string { return env[k] },
		HTTPClient: &http.Client{Transport: &http.Transport{DialContext: pl.DialContext}},
	})

	users, err := client.AssignedUsers(context.Background(), false)
	if err != nil || len(users) != 1 || users[0].Slug != "alice" {
		t.Fatalf("AssignedUsers = %+v, %v", users, err)
	}

	claim, err := client.ClaimOpenClawBoot(context.Background(), OpenClawBootClaimInput{
		ReleaseKey:    "rel-1",
		OpenClawBuild: strings.Repeat("a", 40),
	})
	if err != nil || claim.Action != "doctor" || claim.SourceDoctor == nil || !claim.SourceDoctor.SchedulerStateRecovery {
		t.Fatalf("ClaimOpenClawBoot = %+v, %v", claim, err)
	}
	if err := client.AssertOpenClawDoctor(context.Background(), OpenClawDoctorAssertInput{ReleaseKey: "rel-1", RequestID: "req-1"}); err != nil {
		t.Fatalf("AssertOpenClawDoctor: %v", err)
	}
	if err := client.CompleteOpenClawDoctor(context.Background(), OpenClawDoctorCompleteInput{
		ReleaseKey:       "rel-1",
		RequestID:        "req-1",
		VerifiedAgentIDs: []string{"octogee-alice-coach"},
	}); err != nil {
		t.Fatalf("CompleteOpenClawDoctor: %v", err)
	}
	if err := client.CompleteOpenClawBoot(context.Background(), OpenClawBootClaimInput{ReleaseKey: "rel-1"}); err != nil {
		t.Fatalf("CompleteOpenClawBoot: %v", err)
	}

	manifestURL, err := client.WorkspaceManifestReadURL(context.Background(), "alice", "app")
	if err != nil || manifestURL.URL != "https://signed.test/manifest" {
		t.Fatalf("WorkspaceManifestReadURL = %+v, %v", manifestURL, err)
	}
	blobURL, err := client.BlobMaterializationReadURL(context.Background(), BlobMaterializationReadInput{
		Slug: "alice", Path: "projects/app/a.png", Size: 3,
	})
	if err != nil || blobURL.Generation != "17" || blobURL.Size != 3 {
		t.Fatalf("BlobMaterializationReadURL = %+v, %v", blobURL, err)
	}
}

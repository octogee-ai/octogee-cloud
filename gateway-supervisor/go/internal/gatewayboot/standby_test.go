package gatewayboot

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/fleethttpauth"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/homearchive"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/surgeopenclaw"
)

type pipeAddr string

func (a pipeAddr) Network() string { return "pipe" }
func (a pipeAddr) String() string  { return string(a) }

type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{
		conns:  make(chan net.Conn, 16),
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

func (l *pipeListener) Addr() net.Addr { return pipeAddr("standby-pipe") }

func (l *pipeListener) DialContext(_ context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-l.closed:
		_ = client.Close()
		_ = server.Close()
		return nil, net.ErrClosed
	}
}

type testRoundTripper func(*http.Request) (*http.Response, error)

func (f testRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func generateTestEd25519KeyPair(t *testing.T) (string, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})), priv
}

func TestStandbyClaimHealthAuthSnapshotExtractAndEnvHandoff(t *testing.T) {
	pubPEM, priv := generateTestEd25519KeyPair(t)

	// Build a valid tar.zst home snapshot containing a .sqlite file and a user file.
	srcHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(srcHome, ".openclaw", "state"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcHome, ".openclaw", "state", "openclaw.sqlite"), []byte("fresh-sqlite-db"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcHome, "workspace.txt"), []byte("restored-from-gcs"), 0o600); err != nil {
		t.Fatal(err)
	}
	var snapBuf bytes.Buffer
	if _, err := homearchive.ArchiveHome(context.Background(), srcHome, &snapBuf); err != nil {
		t.Fatalf("ArchiveHome: %v", err)
	}

	// Build a malicious traversal archive to verify claim rejects it.
	var badSnapBuf bytes.Buffer
	zw, _ := zstd.NewWriter(&badSnapBuf)
	tw := tar.NewWriter(zw)
	badBody := []byte("escaped")
	_ = tw.WriteHeader(&tar.Header{Name: "../outside.txt", Mode: 0o600, Size: int64(len(badBody)), Typeflag: tar.TypeReg})
	_, _ = tw.Write(badBody)
	_ = tw.Close()
	_ = zw.Close()

	// Seed standby pod home with stale sqlite -wal and -shm files.
	standbyParent := t.TempDir()
	standbyHome := filepath.Join(standbyParent, "home")
	standbyOpenClaw := filepath.Join(standbyHome, ".openclaw")
	if err := os.MkdirAll(filepath.Join(standbyOpenClaw, "state"), 0o755); err != nil {
		t.Fatal(err)
	}
	staleWal := filepath.Join(standbyOpenClaw, "state", "openclaw.sqlite-wal")
	staleShm := filepath.Join(standbyOpenClaw, "state", "openclaw.sqlite-shm")
	if err := os.WriteFile(staleWal, []byte("stale-wal"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staleShm, []byte("stale-shm"), 0o600); err != nil {
		t.Fatal(err)
	}

	ln := newPipeListener()
	defer ln.Close()

	deps := NewDefaultBootDeps()
	deps.Env = map[string]string{
		"HOME":                        standbyHome,
		"OPENCLAW_DIR":                standbyOpenClaw,
		"POD_UID":                     "pod-uid-claimed-new",
		"OCTOGEE_WARM_STANDBY":        "true",
		"FLEET_CONTROLLER_PUBLIC_KEY": pubPEM,
		"EXISTING_SECRET":             "keep-me",
	}
	deps.Paths = NewDefaultBootPaths(deps.Env)
	deps.Paths.OpenClawDir = standbyOpenClaw
	deps.Paths.HomeDir = standbyHome
	deps.Paths.OpenClawBinary = filepath.Join(standbyParent, "nonexistent-openclaw")
	deps.Log = func(string) {}

	downloadClient := &http.Client{
		Transport: testRoundTripper(func(r *http.Request) (*http.Response, error) {
			if strings.Contains(r.URL.Path, "evil") {
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(badSnapBuf.Bytes()))}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(snapBuf.Bytes()))}, nil
		}),
	}

	ready := make(chan struct{})
	type result struct {
		env     map[string]string
		claimed bool
		err     error
	}
	done := make(chan result, 1)
	go func() {
		env, claimed, err := RunStandbyClaim(context.Background(), deps, StandbyClaimOptions{
			ListenFn:   func(string, string) (net.Listener, error) { return ln, nil },
			HTTPClient: downloadClient,
			Ready:      ready,
		})
		done <- result{env: env, claimed: claimed, err: err}
	}()

	<-ready
	client := &http.Client{Transport: &http.Transport{DialContext: ln.DialContext, DisableKeepAlives: true}}

	// 1. /health returns 200 {"status":"standby","warmStandby":true}
	resp, err := client.Get("http://standby.local/health")
	if err != nil {
		t.Fatalf("GET /health: %v", err)
	}
	var healthDoc map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&healthDoc)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || healthDoc["status"] != "standby" || healthDoc["warmStandby"] != true {
		t.Fatalf("unexpected /health: status=%d doc=%+v", resp.StatusCode, healthDoc)
	}

	// 2. /startup-ready and /surge-ready return 200 OK
	srResp, err := client.Get("http://standby.local/startup-ready")
	if err != nil {
		t.Fatalf("GET /startup-ready: %v", err)
	}
	srResp.Body.Close()
	if srResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /startup-ready = %d, want 200", srResp.StatusCode)
	}

	surgeResp, err := client.Get("http://standby.local/surge-ready")
	if err != nil {
		t.Fatalf("GET /surge-ready: %v", err)
	}
	var surgeDoc map[string]any
	_ = json.NewDecoder(surgeResp.Body).Decode(&surgeDoc)
	surgeResp.Body.Close()
	if surgeResp.StatusCode != http.StatusOK || surgeDoc["ready"] != true || surgeDoc["status"] != "standby" || surgeDoc["warmStandby"] != true {
		t.Fatalf("unexpected /surge-ready: status=%d doc=%+v", surgeResp.StatusCode, surgeDoc)
	}

	// 3. Unsigned claim is rejected with 401.
	claimBody := `{"gatewayId":"gw-alice","revisionId":"rev-7","ownerUid":"uid-alice","builderSlug":"alice","openclawGatewayToken":"tok-abc","agentStoreDsn":"postgres://db","mmInteractionsCallbackBaseUrl":"https://cb.example","snapshotDownloadUrl":"https://storage.googleapis.com/test-bucket/good.tar.zst"}`
	unsignedResp, err := client.Post("http://standby.local"+StandbyClaimPath, "application/json", strings.NewReader(claimBody))
	if err != nil {
		t.Fatalf("unsigned claim: %v", err)
	}
	unsignedResp.Body.Close()
	if unsignedResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unsigned claim status = %d, want 401", unsignedResp.StatusCode)
	}

	// 4. Signed claim pointing to a path-traversal archive fails and does NOT claim the pod.
	evilBody := `{"gatewayId":"gw-alice","revisionId":"rev-7","ownerUid":"uid-alice","builderSlug":"alice","openclawGatewayToken":"tok-abc","snapshotDownloadUrl":"https://storage.googleapis.com/test-bucket/evil.tar.zst"}`
	evilReq, _ := http.NewRequest(http.MethodPost, "http://standby.local"+StandbyClaimPath, strings.NewReader(evilBody))
	evilReq.Header.Set("Content-Type", "application/json")
	evilReq.Header.Set(fleethttpauth.SignatureHeader, fleethttpauth.SignFleetHTTPRequest(priv, fleethttpauth.FleetHTTPRequest{
		Method:  http.MethodPost,
		Path:    StandbyClaimPath,
		JobID:   fleethttpauth.ClaimJobID("gw-alice"),
		RawBody: evilBody,
	}, time.Now().UnixMilli()))
	evilResp, err := client.Do(evilReq)
	if err != nil {
		t.Fatalf("evil claim: %v", err)
	}
	evilResp.Body.Close()
	if evilResp.StatusCode < 400 {
		t.Fatalf("expected traversal snapshot claim to fail, got %d", evilResp.StatusCode)
	}
	if _, statErr := os.Lstat(filepath.Join(standbyParent, "outside.txt")); !os.IsNotExist(statErr) {
		t.Fatal("path traversal file escaped standby home!")
	}

	// 5. Valid signed claim succeeds, extracts snapshot, removes stale WAL/SHM, and exits standby with claimed env.
	goodReq, _ := http.NewRequest(http.MethodPost, "http://standby.local"+StandbyClaimPath, strings.NewReader(claimBody))
	goodReq.Header.Set("Content-Type", "application/json")
	goodReq.Header.Set(fleethttpauth.SignatureHeader, fleethttpauth.SignFleetHTTPRequest(priv, fleethttpauth.FleetHTTPRequest{
		Method:  http.MethodPost,
		Path:    StandbyClaimPath,
		JobID:   fleethttpauth.ClaimJobID("gw-alice"),
		RawBody: claimBody,
	}, time.Now().UnixMilli()))
	goodResp, err := client.Do(goodReq)
	if err != nil {
		t.Fatalf("valid claim: %v", err)
	}
	var claimRespDoc map[string]any
	_ = json.NewDecoder(goodResp.Body).Decode(&claimRespDoc)
	goodResp.Body.Close()
	if goodResp.StatusCode != http.StatusOK || claimRespDoc["ok"] != true {
		t.Fatalf("valid claim = %d %+v, want 200 ok:true", goodResp.StatusCode, claimRespDoc)
	}

	select {
	case res := <-done:
		if res.err != nil || !res.claimed {
			t.Fatalf("RunStandbyClaim returned claimed=%v err=%v", res.claimed, res.err)
		}
		if res.env["GATEWAY_ID"] != "gw-alice" ||
			res.env["GATEWAY_REVISION_ID"] != "rev-7" ||
			res.env["GATEWAY_CLASS"] != "isolated" ||
			res.env["OPENCLAW_GATEWAY_TOKEN"] != "tok-abc" ||
			res.env["OPENCLAW_AGENT_STORE_DSN"] != "postgres://db" ||
			res.env["MM_INTERACTIONS_CALLBACK_BASE_URL"] != "https://cb.example" ||
			res.env["OCTOGEE_BUILDER_UID"] != "uid-alice" ||
			res.env["OCTOGEE_BUILDER_SLUG"] != "alice" ||
			res.env["EXISTING_SECRET"] != "keep-me" {
			t.Fatalf("unexpected claimed env: %+v", res.env)
		}
		if _, stillWarm := res.env["OCTOGEE_WARM_STANDBY"]; stillWarm {
			t.Fatal("expected OCTOGEE_WARM_STANDBY cleared from claimed env")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for RunStandbyClaim to hand off")
	}

	// Verify snapshot contents extracted and stale -wal/-shm cleaned up.
	wsBytes, err := os.ReadFile(filepath.Join(standbyHome, "workspace.txt"))
	if err != nil || string(wsBytes) != "restored-from-gcs" {
		t.Fatalf("workspace.txt = %q err=%v", string(wsBytes), err)
	}
	dbBytes, err := os.ReadFile(filepath.Join(standbyOpenClaw, "state", "openclaw.sqlite"))
	if err != nil || string(dbBytes) != "fresh-sqlite-db" {
		t.Fatalf("openclaw.sqlite = %q err=%v", string(dbBytes), err)
	}
	for _, stale := range []string{staleWal, staleShm} {
		if _, err := os.Lstat(stale); !os.IsNotExist(err) {
			t.Fatalf("expected stale journal %s removed, err=%v", stale, err)
		}
	}
	released, err := surgeopenclaw.NewReadinessGate(standbyOpenClaw, "pod-uid-claimed-new").Released()
	if err != nil || !released {
		t.Fatalf("expected surge readiness gate released for claimed pod UID, released=%v err=%v", released, err)
	}
}

func TestStandbyClaimSingleFlightAndConflict(t *testing.T) {
	pubPEM, priv := generateTestEd25519KeyPair(t)
	homeDir := t.TempDir()

	var snapBuf bytes.Buffer
	if _, err := homearchive.ArchiveHome(context.Background(), t.TempDir(), &snapBuf); err != nil {
		t.Fatal(err)
	}

	downloadStarted := make(chan struct{})
	releaseDownload := make(chan struct{})
	var downloadCount int
	var dlMu sync.Mutex

	downloadClient := &http.Client{
		Transport: testRoundTripper(func(r *http.Request) (*http.Response, error) {
			dlMu.Lock()
			downloadCount++
			dlMu.Unlock()
			select {
			case <-downloadStarted:
			default:
				close(downloadStarted)
			}
			<-releaseDownload
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(snapBuf.Bytes()))}, nil
		}),
	}

	ln := newPipeListener()
	defer ln.Close()
	deps := NewDefaultBootDeps()
	deps.Env = map[string]string{
		"HOME":                        homeDir,
		"OPENCLAW_DIR":                filepath.Join(homeDir, ".openclaw"),
		"OCTOGEE_WARM_STANDBY":        "true",
		"FLEET_CONTROLLER_PUBLIC_KEY": pubPEM,
	}
	deps.Paths = NewDefaultBootPaths(deps.Env)
	deps.Paths.OpenClawDir = filepath.Join(homeDir, ".openclaw")
	deps.Paths.HomeDir = homeDir
	deps.Paths.OpenClawBinary = filepath.Join(homeDir, "missing-openclaw")
	deps.Log = func(string) {}

	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, _, err := RunStandbyClaim(context.Background(), deps, StandbyClaimOptions{
			ListenFn:   func(string, string) (net.Listener, error) { return ln, nil },
			HTTPClient: downloadClient,
			Ready:      ready,
		})
		done <- err
	}()
	<-ready

	client := &http.Client{Transport: &http.Transport{DialContext: ln.DialContext, DisableKeepAlives: true}}
	sendSigned := func(gwID string) (*http.Response, error) {
		body := `{"gatewayId":"` + gwID + `","revisionId":"rev-1","openclawGatewayToken":"tok-1","snapshotDownloadUrl":"https://storage.googleapis.com/test-bucket/s.tar.zst"}`
		req, _ := http.NewRequest(http.MethodPost, "http://standby.local"+StandbyClaimPath, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(fleethttpauth.SignatureHeader, fleethttpauth.SignFleetHTTPRequest(priv, fleethttpauth.FleetHTTPRequest{
			Method:  http.MethodPost,
			Path:    StandbyClaimPath,
			JobID:   fleethttpauth.ClaimJobID(gwID),
			RawBody: body,
		}, time.Now().UnixMilli()))
		return client.Do(req)
	}

	firstDone := make(chan int, 1)
	go func() {
		resp, err := sendSigned("gw-one")
		if err != nil {
			firstDone <- 0
			return
		}
		resp.Body.Close()
		firstDone <- resp.StatusCode
	}()

	<-downloadStarted

	// Concurrent claim for a DIFFERENT gatewayId must get 409 Conflict immediately.
	conflictResp, err := sendSigned("gw-two")
	if err != nil {
		t.Fatalf("conflict claim: %v", err)
	}
	conflictResp.Body.Close()
	if conflictResp.StatusCode != http.StatusConflict {
		t.Fatalf("conflicting claim status = %d, want 409", conflictResp.StatusCode)
	}

	// Concurrent duplicate claim for the SAME gatewayId joins single-flight and gets 200 OK.
	dupDone := make(chan int, 1)
	go func() {
		resp, err := sendSigned("gw-one")
		if err != nil {
			dupDone <- 0
			return
		}
		resp.Body.Close()
		dupDone <- resp.StatusCode
	}()

	time.Sleep(20 * time.Millisecond)
	close(releaseDownload)

	if code := <-firstDone; code != http.StatusOK {
		t.Fatalf("first claim status = %d, want 200", code)
	}
	if code := <-dupDone; code != http.StatusOK {
		t.Fatalf("duplicate same-gateway claim status = %d, want 200", code)
	}
	if err := <-done; err != nil {
		t.Fatalf("RunStandbyClaim error: %v", err)
	}
	dlMu.Lock()
	defer dlMu.Unlock()
	if downloadCount != 1 {
		t.Fatalf("expected single-flight snapshot download count = 1, got %d", downloadCount)
	}
}

func TestStandbyClaimFailedSnapshotLeavesHomePristineForNextGateway(t *testing.T) {
	pubPEM, priv := generateTestEd25519KeyPair(t)
	homeDir := t.TempDir()

	// Gateway A's archive writes a private file BEFORE hitting a traversal entry.
	var partialBadBuf bytes.Buffer
	zw, _ := zstd.NewWriter(&partialBadBuf)
	tw := tar.NewWriter(zw)
	secret := []byte("gateway-a-private-secret")
	_ = tw.WriteHeader(&tar.Header{Name: "workspace/", Mode: 0o755, Typeflag: tar.TypeDir})
	_ = tw.WriteHeader(&tar.Header{Name: "workspace/secret-a.txt", Mode: 0o600, Size: int64(len(secret)), Typeflag: tar.TypeReg})
	_, _ = tw.Write(secret)
	bad := []byte("escape")
	_ = tw.WriteHeader(&tar.Header{Name: "../outside.txt", Mode: 0o600, Size: int64(len(bad)), Typeflag: tar.TypeReg})
	_, _ = tw.Write(bad)
	_ = tw.Close()
	_ = zw.Close()

	// Gateway B's archive is clean.
	srcB := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcB, "hello-b.txt"), []byte("gateway-b"), 0o600); err != nil {
		t.Fatal(err)
	}
	var goodBBuf bytes.Buffer
	if _, err := homearchive.ArchiveHome(context.Background(), srcB, &goodBBuf); err != nil {
		t.Fatal(err)
	}

	downloadClient := &http.Client{
		Transport: testRoundTripper(func(r *http.Request) (*http.Response, error) {
			if strings.Contains(r.URL.Path, "gw-a") {
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(partialBadBuf.Bytes()))}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(goodBBuf.Bytes()))}, nil
		}),
	}

	ln := newPipeListener()
	defer ln.Close()
	deps := NewDefaultBootDeps()
	deps.Env = map[string]string{
		"HOME":                        homeDir,
		"OPENCLAW_DIR":                filepath.Join(homeDir, ".openclaw"),
		"OCTOGEE_WARM_STANDBY":        "true",
		"FLEET_CONTROLLER_PUBLIC_KEY": pubPEM,
	}
	deps.Paths = NewDefaultBootPaths(deps.Env)
	deps.Paths.OpenClawDir = filepath.Join(homeDir, ".openclaw")
	deps.Paths.HomeDir = homeDir
	deps.Paths.OpenClawBinary = filepath.Join(homeDir, "missing-openclaw")
	deps.Log = func(string) {}

	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, _, err := RunStandbyClaim(context.Background(), deps, StandbyClaimOptions{
			ListenFn:   func(string, string) (net.Listener, error) { return ln, nil },
			HTTPClient: downloadClient,
			Ready:      ready,
		})
		done <- err
	}()
	<-ready

	client := &http.Client{Transport: &http.Transport{DialContext: ln.DialContext, DisableKeepAlives: true}}
	send := func(gwID, objPath string) int {
		t.Helper()
		body := `{"gatewayId":"` + gwID + `","revisionId":"rev-1","openclawGatewayToken":"tok-` + gwID + `","snapshotDownloadUrl":"https://storage.googleapis.com/test-bucket/` + objPath + `"}`
		req, _ := http.NewRequest(http.MethodPost, "http://standby.local"+StandbyClaimPath, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(fleethttpauth.SignatureHeader, fleethttpauth.SignFleetHTTPRequest(priv, fleethttpauth.FleetHTTPRequest{
			Method:  http.MethodPost,
			Path:    StandbyClaimPath,
			JobID:   fleethttpauth.ClaimJobID(gwID),
			RawBody: body,
		}, time.Now().UnixMilli()))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("claim %s: %v", gwID, err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	if code := send("gw-a", "gw-a.tar.zst"); code != http.StatusBadGateway {
		t.Fatalf("gateway A failed archive status = %d, want 502", code)
	}
	if _, err := os.Lstat(filepath.Join(homeDir, "workspace", "secret-a.txt")); !os.IsNotExist(err) {
		t.Fatalf("gateway A private file leaked into homeDir after failed restore: err=%v", err)
	}
	entries, err := os.ReadDir(homeDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), standbyStagingPrefix) {
			t.Fatalf("staging directory was not cleaned up: %s", e.Name())
		}
	}

	if code := send("gw-b", "gw-b.tar.zst"); code != http.StatusOK {
		t.Fatalf("gateway B claim status = %d, want 200", code)
	}
	if err := <-done; err != nil {
		t.Fatalf("RunStandbyClaim error: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(homeDir, "workspace", "secret-a.txt")); !os.IsNotExist(err) {
		t.Fatalf("gateway B sees gateway A secret file!")
	}
	gotB, err := os.ReadFile(filepath.Join(homeDir, "hello-b.txt"))
	if err != nil || string(gotB) != "gateway-b" {
		t.Fatalf("hello-b.txt = %q err=%v", string(gotB), err)
	}
}

func TestStandbyClaimDigestConflictAndCallerCancelResilience(t *testing.T) {
	pubPEM, priv := generateTestEd25519KeyPair(t)
	homeDir := t.TempDir()

	var snapBuf bytes.Buffer
	if _, err := homearchive.ArchiveHome(context.Background(), t.TempDir(), &snapBuf); err != nil {
		t.Fatal(err)
	}

	downloadStarted := make(chan struct{})
	releaseDownload := make(chan struct{})
	downloadClient := &http.Client{
		Transport: testRoundTripper(func(r *http.Request) (*http.Response, error) {
			select {
			case <-downloadStarted:
			default:
				close(downloadStarted)
			}
			<-releaseDownload
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(snapBuf.Bytes()))}, nil
		}),
	}

	ln := newPipeListener()
	defer ln.Close()
	deps := NewDefaultBootDeps()
	deps.Env = map[string]string{
		"HOME":                        homeDir,
		"OPENCLAW_DIR":                filepath.Join(homeDir, ".openclaw"),
		"OCTOGEE_WARM_STANDBY":        "true",
		"FLEET_CONTROLLER_PUBLIC_KEY": pubPEM,
	}
	deps.Paths = NewDefaultBootPaths(deps.Env)
	deps.Paths.OpenClawDir = filepath.Join(homeDir, ".openclaw")
	deps.Paths.HomeDir = homeDir
	deps.Paths.OpenClawBinary = filepath.Join(homeDir, "missing-openclaw")
	deps.Log = func(string) {}

	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, _, err := RunStandbyClaim(context.Background(), deps, StandbyClaimOptions{
			ListenFn:   func(string, string) (net.Listener, error) { return ln, nil },
			HTTPClient: downloadClient,
			Ready:      ready,
		})
		done <- err
	}()
	<-ready

	client := &http.Client{Transport: &http.Transport{DialContext: ln.DialContext, DisableKeepAlives: true}}
	makeReq := func(ctx context.Context, body, gwID string) *http.Request {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://standby.local"+StandbyClaimPath, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(fleethttpauth.SignatureHeader, fleethttpauth.SignFleetHTTPRequest(priv, fleethttpauth.FleetHTTPRequest{
			Method:  http.MethodPost,
			Path:    StandbyClaimPath,
			JobID:   fleethttpauth.ClaimJobID(gwID),
			RawBody: body,
		}, time.Now().UnixMilli()))
		return req
	}

	// Caller 1 starts the claim with a cancellable request context.
	caller1Ctx, cancelCaller1 := context.WithCancel(context.Background())
	body1 := `{"gatewayId":"gw-same","revisionId":"rev-1","openclawGatewayToken":"tok-1","snapshotDownloadUrl":"https://storage.googleapis.com/test-bucket/s.tar.zst?X-Goog-Signature=sig1"}`
	caller1Done := make(chan struct{})
	go func() {
		defer close(caller1Done)
		resp, err := client.Do(makeReq(caller1Ctx, body1, "gw-same"))
		if err == nil {
			resp.Body.Close()
		}
	}()

	<-downloadStarted

	// Same gatewayId with a DIFFERENT revisionId must return 409 Conflict immediately.
	diffRevBody := `{"gatewayId":"gw-same","revisionId":"rev-2","openclawGatewayToken":"tok-1","snapshotDownloadUrl":"https://storage.googleapis.com/test-bucket/s.tar.zst?X-Goog-Signature=sig1"}`
	diffRevResp, err := client.Do(makeReq(context.Background(), diffRevBody, "gw-same"))
	if err != nil {
		t.Fatal(err)
	}
	diffRevResp.Body.Close()
	if diffRevResp.StatusCode != http.StatusConflict {
		t.Fatalf("same gatewayId different revisionId status = %d, want 409", diffRevResp.StatusCode)
	}

	// Same gatewayId with a DIFFERENT token must return 409 Conflict immediately.
	diffTokBody := `{"gatewayId":"gw-same","revisionId":"rev-1","openclawGatewayToken":"tok-other","snapshotDownloadUrl":"https://storage.googleapis.com/test-bucket/s.tar.zst?X-Goog-Signature=sig1"}`
	diffTokResp, err := client.Do(makeReq(context.Background(), diffTokBody, "gw-same"))
	if err != nil {
		t.Fatal(err)
	}
	diffTokResp.Body.Close()
	if diffTokResp.StatusCode != http.StatusConflict {
		t.Fatalf("same gatewayId different token status = %d, want 409", diffTokResp.StatusCode)
	}

	// Coalesced caller 2 sends the same claim with a re-signed query string.
	body2 := `{"gatewayId":"gw-same","revisionId":"rev-1","openclawGatewayToken":"tok-1","snapshotDownloadUrl":"https://storage.googleapis.com/test-bucket/s.tar.zst?X-Goog-Signature=sig2"}`
	caller2Status := make(chan int, 1)
	go func() {
		resp, err := client.Do(makeReq(context.Background(), body2, "gw-same"))
		if err != nil {
			caller2Status <- 0
			return
		}
		resp.Body.Close()
		caller2Status <- resp.StatusCode
	}()

	// Wait briefly for caller 2 to attach, then cancel caller 1's HTTP context.
	time.Sleep(25 * time.Millisecond)
	cancelCaller1()
	<-caller1Done

	// Release the download; restore context is tied to standby lifecycle, so caller 2 gets 200 OK.
	close(releaseDownload)
	if code := <-caller2Status; code != http.StatusOK {
		t.Fatalf("coalesced caller 2 after caller 1 cancel status = %d, want 200", code)
	}
	if err := <-done; err != nil {
		t.Fatalf("RunStandbyClaim error: %v", err)
	}
}

func TestStandbyClaimRejectsInvalidIdentifiersAndPreservesProtectedEnv(t *testing.T) {
	pubPEM, priv := generateTestEd25519KeyPair(t)
	homeDir := t.TempDir()
	ln := newPipeListener()
	defer ln.Close()

	deps := NewDefaultBootDeps()
	deps.Env = map[string]string{
		"HOME":                        homeDir,
		"PATH":                        "/usr/bin:/bin",
		"CLAUDE_BIN":                  "/usr/local/bin/claude",
		"CLAUDE_CONFIG_DIR":           filepath.Join(homeDir, ".claude"),
		"OPENCLAW_DIR":                filepath.Join(homeDir, ".openclaw"),
		"OCTOGEE_WARM_STANDBY":        "true",
		"FLEET_CONTROLLER_PUBLIC_KEY": pubPEM,
	}
	deps.Paths = NewDefaultBootPaths(deps.Env)
	deps.Paths.OpenClawDir = filepath.Join(homeDir, ".openclaw")
	deps.Paths.HomeDir = homeDir
	deps.Paths.OpenClawBinary = filepath.Join(homeDir, "missing-openclaw")
	deps.Log = func(string) {}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, _, err := RunStandbyClaim(ctx, deps, StandbyClaimOptions{
			ListenFn: func(string, string) (net.Listener, error) { return ln, nil },
			Ready:    ready,
		})
		done <- err
	}()
	<-ready

	client := &http.Client{Transport: &http.Transport{DialContext: ln.DialContext, DisableKeepAlives: true}}
	for _, tc := range []struct {
		name string
		body string
	}{
		{"traversal-gateway-id", `{"gatewayId":"../evil","openclawGatewayToken":"tok"}`},
		{"slash-revision-id", `{"gatewayId":"gw-ok","revisionId":"rev/1","openclawGatewayToken":"tok"}`},
		{"space-builder-slug", `{"gatewayId":"gw-ok","builderSlug":"bad slug","openclawGatewayToken":"tok"}`},
	} {
		req, _ := http.NewRequest(http.MethodPost, "http://standby.local"+StandbyClaimPath, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(fleethttpauth.SignatureHeader, fleethttpauth.SignFleetHTTPRequest(priv, fleethttpauth.FleetHTTPRequest{
			Method:  http.MethodPost,
			Path:    StandbyClaimPath,
			JobID:   fleethttpauth.ClaimJobID("gw-ok"),
			RawBody: tc.body,
		}, time.Now().UnixMilli()))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s status = %d, want 400", tc.name, resp.StatusCode)
		}
	}

	built := buildClaimedEnv(deps.Env, StandbyClaimRequest{
		GatewayID:            "gw-ok",
		RevisionID:           "rev-1",
		BuilderSlug:          "alice",
		OpenClawGatewayToken: "tok",
	})
	if built["HOME"] != homeDir || built["PATH"] != "/usr/bin:/bin" || built["CLAUDE_BIN"] != "/usr/local/bin/claude" {
		t.Fatalf("protected env keys altered: %+v", built)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("RunStandbyClaim shutdown error: %v", err)
	}
}

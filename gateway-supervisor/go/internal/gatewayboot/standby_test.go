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
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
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

type standbyRun struct {
	client *http.Client
	priv   ed25519.PrivateKey
	env    map[string]string
	done   <-chan standbyResult
}

type standbyResult struct {
	env     map[string]string
	claimed bool
	err     error
}

func standbySnapshot(t *testing.T, files map[string]string) []byte {
	t.Helper()
	home := t.TempDir()
	for name, content := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(home, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var archive bytes.Buffer
	if _, err := homearchive.ArchiveHome(t.Context(), home, &archive); err != nil {
		t.Fatal(err)
	}
	return archive.Bytes()
}

// escapingSnapshot holds the given files and then one that climbs out of the home.
func escapingSnapshot(t *testing.T, files ...tar.Header) []byte {
	t.Helper()
	var archive bytes.Buffer
	zw, err := zstd.NewWriter(&archive)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(zw)
	for _, header := range append(files, tar.Header{Name: "../outside.txt", Mode: 0o600, Typeflag: tar.TypeReg}) {
		body := []byte("private")
		if header.Typeflag == tar.TypeDir {
			body = nil
		}
		header.Size = int64(len(body))
		if err := tw.WriteHeader(&header); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(tw.Close(), zw.Close()); err != nil {
		t.Fatal(err)
	}
	return archive.Bytes()
}

// startStandby waits for a claim on an in-memory listener. download answers
// each snapshot request with the archive it returns; without it the claim has
// no HTTP client of its own.
func startStandby(t *testing.T, ctx context.Context, homeDir string, env map[string]string, download func(*http.Request) []byte) *standbyRun {
	t.Helper()
	pubPEM, priv := generateTestEd25519KeyPair(t)
	ln := newPipeListener()
	t.Cleanup(func() { _ = ln.Close() })
	deps := NewDefaultBootDeps()
	deps.Env = map[string]string{
		"HOME":                        homeDir,
		"OPENCLAW_DIR":                filepath.Join(homeDir, ".openclaw"),
		"OCTOGEE_WARM_STANDBY":        "true",
		"FLEET_CONTROLLER_PUBLIC_KEY": pubPEM,
	}
	maps.Copy(deps.Env, env)
	deps.Paths = NewDefaultBootPaths(deps.Env)
	deps.Paths.OpenClawDir = filepath.Join(homeDir, ".openclaw")
	deps.Paths.HomeDir = homeDir
	deps.Paths.OpenClawBinary = filepath.Join(homeDir, "missing-openclaw")
	deps.Log = func(string) {}

	var downloads *http.Client
	if download != nil {
		downloads = &http.Client{Transport: testRoundTripper(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(download(r)))}, nil
		})}
	}
	ready, done := make(chan struct{}), make(chan standbyResult, 1)
	go func() {
		env, claimed, err := RunStandbyClaim(ctx, deps, StandbyClaimOptions{
			ListenFn:   func(string, string) (net.Listener, error) { return ln, nil },
			HTTPClient: downloads,
			Ready:      ready,
		})
		done <- standbyResult{env, claimed, err}
	}()
	<-ready
	return &standbyRun{
		client: &http.Client{Transport: &http.Transport{DialContext: ln.DialContext, DisableKeepAlives: true}},
		priv:   priv, env: deps.Env, done: done,
	}
}

func (s *standbyRun) get(t *testing.T, path string) (int, map[string]any) {
	t.Helper()
	resp, err := s.client.Get("http://standby.local" + path)
	if err != nil {
		t.Fatal(err)
	}
	return readStandbyReply(t, resp)
}

// claim signs the body for gatewayID and returns the status, or 0 when the request failed.
func (s *standbyRun) claim(ctx context.Context, gatewayID, body string) int {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://standby.local"+StandbyClaimPath, strings.NewReader(body))
	if err != nil {
		return 0
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(fleethttpauth.SignatureHeader, fleethttpauth.SignFleetHTTPRequest(s.priv, fleethttpauth.FleetHTTPRequest{
		Method:  http.MethodPost,
		Path:    StandbyClaimPath,
		JobID:   fleethttpauth.ClaimJobID(gatewayID),
		RawBody: body,
	}, time.Now().UnixMilli()))
	resp, err := s.client.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	var reply map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil || (reply["ok"] == true) != (resp.StatusCode == http.StatusOK) {
		return 0
	}
	return resp.StatusCode
}

func readStandbyReply(t *testing.T, resp *http.Response) (int, map[string]any) {
	t.Helper()
	defer resp.Body.Close()
	var reply map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, reply
}

func wantStandbyFile(t *testing.T, path, want string) {
	t.Helper()
	if got, err := os.ReadFile(path); err != nil || string(got) != want {
		t.Errorf("%s = %q, %v, want %q", path, got, err, want)
	}
}

func wantNoStandbyFile(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Errorf("%s exists (%v)", path, err)
	}
}

func TestStandbyClaimHealthAuthSnapshotExtractAndEnvHandoff(t *testing.T) {
	good := standbySnapshot(t, map[string]string{".openclaw/state/openclaw.sqlite": "fresh-sqlite-db", "workspace.txt": "restored-from-gcs"})
	evil := escapingSnapshot(t)
	parent := t.TempDir()
	home := filepath.Join(parent, "home")
	openClaw := filepath.Join(home, ".openclaw")
	state := filepath.Join(openClaw, "state")
	if err := os.MkdirAll(state, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, stale := range []string{"openclaw.sqlite-wal", "openclaw.sqlite-shm"} {
		if err := os.WriteFile(filepath.Join(state, stale), []byte("stale"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	standby := startStandby(t, t.Context(), home, map[string]string{"POD_UID": "pod-uid-claimed-new", "EXISTING_SECRET": "keep-me"}, func(r *http.Request) []byte {
		if strings.Contains(r.URL.Path, "evil") {
			return evil
		}
		return good
	})

	for path, want := range map[string]map[string]any{
		"/health":        {"status": "standby", "warmStandby": true},
		"/startup-ready": {"ready": true, "status": "standby", "warmStandby": true},
		"/surge-ready":   {"ready": true, "status": "standby", "warmStandby": true},
	} {
		if status, reply := standby.get(t, path); status != http.StatusOK || !reflect.DeepEqual(reply, want) {
			t.Errorf("%s = %d %v, want 200 %v", path, status, reply, want)
		}
	}

	body := `{"gatewayId":"gw-alice","revisionId":"rev-7","ownerUid":"uid-alice","builderSlug":"alice","openclawGatewayToken":"tok-abc","agentStoreDsn":"postgres://db","mmInteractionsCallbackBaseUrl":"https://cb.example","snapshotDownloadUrl":"https://storage.googleapis.com/test-bucket/good.tar.zst"}`
	unsigned, err := standby.client.Post("http://standby.local"+StandbyClaimPath, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := readStandbyReply(t, unsigned); status != http.StatusUnauthorized {
		t.Fatalf("unsigned claim = %d, want 401", status)
	}
	if status := standby.claim(t.Context(), "gw-alice", strings.Replace(body, "good.tar", "evil.tar", 1)); status != http.StatusBadGateway {
		t.Fatalf("claim with an escaping snapshot = %d, want 502", status)
	}
	wantNoStandbyFile(t, filepath.Join(parent, "outside.txt"))
	if status := standby.claim(t.Context(), "gw-alice", body); status != http.StatusOK {
		t.Fatalf("claim = %d, want 200", status)
	}

	got := <-standby.done
	if got.err != nil || !got.claimed {
		t.Fatalf("standby ended with claimed=%v, %v", got.claimed, got.err)
	}
	want := maps.Clone(standby.env)
	delete(want, "OCTOGEE_WARM_STANDBY")
	maps.Copy(want, map[string]string{
		"GATEWAY_ID": "gw-alice", "GATEWAY_REVISION_ID": "rev-7", "GATEWAY_CLASS": "isolated",
		"OPENCLAW_GATEWAY_TOKEN": "tok-abc", "OPENCLAW_AGENT_STORE_DSN": "postgres://db",
		"MM_INTERACTIONS_CALLBACK_BASE_URL": "https://cb.example", "OCTOGEE_BUILDER_UID": "uid-alice", "OCTOGEE_BUILDER_SLUG": "alice",
	})
	if !maps.Equal(got.env, want) {
		t.Fatalf("claimed env = %v, want %v", got.env, want)
	}
	wantStandbyFile(t, filepath.Join(home, "workspace.txt"), "restored-from-gcs")
	wantStandbyFile(t, filepath.Join(state, "openclaw.sqlite"), "fresh-sqlite-db")
	wantNoStandbyFile(t, filepath.Join(state, "openclaw.sqlite-wal"))
	wantNoStandbyFile(t, filepath.Join(state, "openclaw.sqlite-shm"))
	if released, err := surgeopenclaw.NewReadinessGate(openClaw, "pod-uid-claimed-new").Released(); err != nil || !released {
		t.Fatalf("readiness released = %v, %v, want it released for the claimed pod", released, err)
	}
}

// While one claim restores its snapshot, the same claim waits for it, any
// other claim is refused, and the first caller hanging up stops nothing.
func TestStandbyClaimIsSharedByTheSameClaimOnly(t *testing.T) {
	snapshot := standbySnapshot(t, nil)
	for _, firstHangsUp := range []bool{false, true} {
		t.Run(fmt.Sprintf("first caller hangs up=%v", firstHangsUp), func(t *testing.T) {
			home := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				started, release := make(chan struct{}), make(chan struct{})
				var downloads atomic.Int32
				standby := startStandby(t, t.Context(), home, nil, func(*http.Request) []byte {
					if downloads.Add(1) == 1 {
						close(started)
					}
					<-release
					return snapshot
				})
				claim := func(ctx context.Context, gateway, revision, token, signature string) <-chan int {
					status := make(chan int, 1)
					go func() {
						status <- standby.claim(ctx, gateway, `{"gatewayId":"`+gateway+`","revisionId":"`+revision+`","openclawGatewayToken":"`+token+`","snapshotDownloadUrl":"https://storage.googleapis.com/test-bucket/s.tar.zst?X-Goog-Signature=`+signature+`"}`)
					}()
					return status
				}
				firstCtx, hangUp := context.WithCancel(t.Context())
				defer hangUp()
				first := claim(firstCtx, "gw-one", "rev-1", "tok-1", "sig1")
				<-started
				for name, status := range map[string]<-chan int{
					"another gateway":  claim(t.Context(), "gw-two", "rev-1", "tok-1", "sig1"),
					"another revision": claim(t.Context(), "gw-one", "rev-2", "tok-1", "sig1"),
					"another token":    claim(t.Context(), "gw-one", "rev-1", "tok-2", "sig1"),
				} {
					if got := <-status; got != http.StatusConflict {
						t.Errorf("%s = %d, want 409", name, got)
					}
				}
				same := claim(t.Context(), "gw-one", "rev-1", "tok-1", "sig1")
				signedAgain := claim(t.Context(), "gw-one", "rev-1", "tok-1", "sig2")
				synctest.Wait()
				if firstHangsUp {
					hangUp()
					if got := <-first; got != 0 {
						t.Errorf("the caller that hung up got %d", got)
					}
				}
				close(release)
				if !firstHangsUp {
					if got := <-first; got != http.StatusOK {
						t.Errorf("the first claim = %d, want 200", got)
					}
				}
				if a, b := <-same, <-signedAgain; a != http.StatusOK || b != http.StatusOK {
					t.Errorf("the waiting claims = %d and %d, want 200", a, b)
				}
				if got := <-standby.done; got.err != nil || !got.claimed || got.env["GATEWAY_ID"] != "gw-one" {
					t.Errorf("standby ended with %+v", got)
				}
				if got := downloads.Load(); got != 1 {
					t.Errorf("downloaded the snapshot %d times, want once", got)
				}
			})
		})
	}
}

func TestStandbyClaimFailedSnapshotLeavesHomePristineForNextGateway(t *testing.T) {
	// The first archive writes a private file before the entry that is refused.
	broken := escapingSnapshot(t, tar.Header{Name: "workspace/", Mode: 0o755, Typeflag: tar.TypeDir}, tar.Header{Name: "workspace/secret-a.txt", Mode: 0o600, Typeflag: tar.TypeReg})
	good := standbySnapshot(t, map[string]string{"hello-b.txt": "gateway-b"})
	home := t.TempDir()
	standby := startStandby(t, t.Context(), home, nil, func(r *http.Request) []byte {
		if strings.Contains(r.URL.Path, "gw-a") {
			return broken
		}
		return good
	})
	claim := func(gateway string) int {
		return standby.claim(t.Context(), gateway, `{"gatewayId":"`+gateway+`","revisionId":"rev-1","openclawGatewayToken":"tok-`+gateway+`","snapshotDownloadUrl":"https://storage.googleapis.com/test-bucket/`+gateway+`.tar.zst"}`)
	}
	if status := claim("gw-a"); status != http.StatusBadGateway {
		t.Fatalf("claim with a broken archive = %d, want 502", status)
	}
	wantNoStandbyFile(t, filepath.Join(home, "workspace", "secret-a.txt"))
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), standbyStagingPrefix) {
			t.Fatalf("staging directory %s was left behind", entry.Name())
		}
	}
	if status := claim("gw-b"); status != http.StatusOK {
		t.Fatalf("the next claim = %d, want 200", status)
	}
	if got := <-standby.done; got.err != nil {
		t.Fatal(got.err)
	}
	wantNoStandbyFile(t, filepath.Join(home, "workspace", "secret-a.txt"))
	wantStandbyFile(t, filepath.Join(home, "hello-b.txt"), "gateway-b")
}

func TestStandbyClaimRejectsInvalidIdentifiersAndPreservesProtectedEnv(t *testing.T) {
	for name, download := range map[string]func(*http.Request) []byte{
		"own HTTP client": func(*http.Request) []byte { return nil },
		"no HTTP client":  nil,
	} {
		t.Run(name, func(t *testing.T) { testStandbyRejectsInvalidIdentifiers(t, download) })
	}
}

func testStandbyRejectsInvalidIdentifiers(t *testing.T, download func(*http.Request) []byte) {
	home := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	standby := startStandby(t, ctx, home, map[string]string{
		"PATH": "/usr/bin:/bin", "CLAUDE_BIN": "/usr/local/bin/claude", "CLAUDE_CONFIG_DIR": filepath.Join(home, ".claude"),
	}, download)
	for name, body := range map[string]string{
		"traversal in the gateway": `{"gatewayId":"../evil","openclawGatewayToken":"tok"}`,
		"slash in the revision":    `{"gatewayId":"gw-ok","revisionId":"rev/1","openclawGatewayToken":"tok"}`,
		"space in the slug":        `{"gatewayId":"gw-ok","builderSlug":"bad slug","openclawGatewayToken":"tok"}`,
		"no token":                 `{"gatewayId":"gw-ok"}`,
		"no gateway":               `{"openclawGatewayToken":"tok"}`,
		"no JSON":                  `{`,
		"too large":                `{"gatewayId":"gw-ok","openclawGatewayToken":"` + strings.Repeat("x", maxStandbyClaimBytes) + `"}`,
	} {
		if status := standby.claim(t.Context(), "gw-ok", body); status != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", name, status)
		}
	}

	built := buildClaimedEnv(standby.env, StandbyClaimRequest{GatewayID: "gw-ok", OpenClawGatewayToken: "tok"})
	for key, want := range map[string]string{
		"HOME": home, "PATH": "/usr/bin:/bin", "CLAUDE_BIN": "/usr/local/bin/claude", "GATEWAY_REVISION_ID": "gw-ok",
	} {
		if built[key] != want {
			t.Errorf("%s = %q, want %q", key, built[key], want)
		}
	}

	cancel()
	if got := <-standby.done; got.err != nil || got.claimed {
		t.Fatalf("standby stopped with %+v, want no claim and no error", got)
	}
}

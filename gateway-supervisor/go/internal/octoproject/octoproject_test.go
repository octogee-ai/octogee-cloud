package octoproject

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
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

func TestOctoProjectRestoreSuccessAndGuards(t *testing.T) {
	openclawDir := t.TempDir()
	customersDir := filepath.Join(openclawDir, "customers")
	projectDir := filepath.Join(customersDir, "alice", "projects", "app")
	metaDir := filepath.Join(openclawDir, "git-metadata", "alice", "projects", "app.git")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, ".git"), []byte("gitdir: "+metaDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	claimBytes, _ := json.Marshal(identity.UserClaimRecord{
		SchemaVersion: 1,
		GatewayID:     "gw-alice",
		OwnerUID:      "uid-1",
		BuilderSlug:   "alice",
		ClaimedAt:     time.Now().UnixMilli(),
	})
	if err := os.WriteFile(identity.UserClaimPath(openclawDir), claimBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	credPath := filepath.Join(openclawDir, "cred")
	if err := os.WriteFile(credPath, []byte("cred-tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	body := []byte("abc")
	bodySha := sha256.Sum256(body)
	shaHex := hex.EncodeToString(bodySha[:])
	manifestJSON := `{"images/a.png":{"type":"blob","gcsPath":"customers/alice/projects/app/.objects/` + shaHex + `","size":3,"mimeType":"image/png","uploadedAt":"2026-10-07T00:00:00Z","sha256":"` + shaHex + `"}}`

	pl := newPipeListener()
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/internal/fleet/blob/materialization/manifest/read-url":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"url":"http://pipe/signed/manifest","method":"GET","gcsPath":"customers/alice/projects/app/.files/manifest.json","expiresAt":"2026-12-13T00:00:00Z"}`))
			case "/signed/manifest":
				w.Header().Set("x-goog-generation", "23")
				_, _ = w.Write([]byte(manifestJSON))
			case "/internal/fleet/blob/materialization/read-url":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"download":{"url":"http://pipe/signed/blob","method":"GET","gcsPath":"customers/alice/projects/app/.objects/` + shaHex + `","expiresAt":"2026-12-13T00:00:00Z"},"generation":"17","size":3,"md5Hash":"kAFQmDzST7DWlj99KOF/cg=="}`))
			case "/signed/blob":
				w.Header().Set("x-goog-generation", "17")
				_, _ = w.Write(body)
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
		"OPENCLAW_DIR":                          openclawDir,
		"CUSTOMERS_DIR":                         customersDir,
		"GATEWAY_ID":                            "gw-alice",
		"FLEET_BROKER_URL":                      "http://pipe",
		"OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": credPath,
	}
	httpClient := &http.Client{Transport: &http.Transport{DialContext: pl.DialContext}}

	var stdout, stderr bytes.Buffer
	code := RunWithIO(context.Background(), []string{"restore", "app", "images/a.png"}, Options{
		LookupEnv:  func(k string) string { return env[k] },
		HTTPClient: httpClient,
		Stdout:     &stdout,
		Stderr:     &stderr,
	})
	if code != 0 || stdout.String() != "Restored 1 assets (3 bytes). Existing local files retained.\n" {
		t.Fatalf("restore failed: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	got, err := os.ReadFile(filepath.Join(projectDir, "images", "a.png"))
	if err != nil || string(got) != "abc" {
		t.Fatalf("restored file = %q err=%v", got, err)
	}

	if err := os.WriteFile(filepath.Join(projectDir, "images", "a.png"), []byte("local edits"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	code = RunWithIO(context.Background(), []string{"restore", "app", "images/a.png"}, Options{
		LookupEnv:  func(k string) string { return env[k] },
		HTTPClient: httpClient,
		Stdout:     &stdout,
		Stderr:     &stderr,
	})
	if code != 0 || stdout.String() != "Restored 0 assets (0 bytes). Existing local files retained.\n" {
		t.Fatalf("preserve existing failed: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	got, _ = os.ReadFile(filepath.Join(projectDir, "images", "a.png"))
	if string(got) != "local edits" {
		t.Fatalf("local edits overwritten: %q", got)
	}

	stdout.Reset()
	stderr.Reset()
	code = RunWithIO(context.Background(), []string{"restore", "app", "../escape"}, Options{
		LookupEnv:  func(k string) string { return env[k] },
		HTTPClient: httpClient,
		Stdout:     &stdout,
		Stderr:     &stderr,
	})
	if code != 1 || !strings.Contains(stderr.String(), "not in the project manifest") {
		t.Fatalf("traversal path check: code=%d stderr=%q", code, stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = RunWithIO(context.Background(), []string{"badcmd", "app"}, Options{
		LookupEnv:  func(k string) string { return env[k] },
		HTTPClient: httpClient,
		Stdout:     &stdout,
		Stderr:     &stderr,
	})
	if code != 1 || !strings.Contains(stderr.String(), octoProjectUsage) {
		t.Fatalf("usage check: code=%d stderr=%q", code, stderr.String())
	}
}

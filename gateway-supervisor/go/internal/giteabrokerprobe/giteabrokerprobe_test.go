package giteabrokerprobe

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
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

func TestProbeSuccessAndHTTPFlow(t *testing.T) {
	dir := t.TempDir()
	saPath := filepath.Join(dir, "sa-token")
	credPath := filepath.Join(dir, "cred-token")
	if err := os.WriteFile(saPath, []byte("ksa-tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credPath, []byte("cred-tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	pl := newPipeListener()
	var gotGiteaSAToken string
	var gotQuery string
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/internal/fleet/assigned-users":
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				if body["gatewayId"] != "operator-alice" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				_, _ = w.Write([]byte(`{"users":[{"uid":"u1","slug":"alice","contextTemplateKey":"default","planInputs":{},"persona":null},{"uid":"u2","slug":"bob","contextTemplateKey":"default","planInputs":{},"persona":null}]}`))
			case "/internal/gitea/repo-exists":
				gotGiteaSAToken = r.Header.Get(fleetbroker.K8sSATokenHeader)
				gotQuery = r.URL.RawQuery
				_, _ = w.Write([]byte(`{"exists":true}`))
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
		"GATEWAY_ID":                            "operator-alice",
		"GITEA_ADMIN_BROKER_URL":                "http://pipe",
		"FLEET_BROKER_URL":                      "http://pipe",
		"OCTOGEE_API_SA_TOKEN_PATH":             saPath,
		"OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": credPath,
	}
	var stdout, stderr bytes.Buffer
	code := RunWithIO(context.Background(), Options{
		LookupEnv:  func(k string) string { return env[k] },
		HTTPClient: &http.Client{Transport: &http.Transport{DialContext: pl.DialContext}},
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("code=%d stderr=%q", code, stderr.String())
	}
	if stdout.String() != "Gitea broker read succeeded for alice; workspace repo present\n" {
		t.Fatalf("stdout=%q", stdout.String())
	}
	if gotGiteaSAToken != "ksa-tok" {
		t.Fatalf("gotGiteaSAToken=%q", gotGiteaSAToken)
	}
	if gotQuery != "org=alice&repo=workspace" {
		t.Fatalf("gotQuery=%q", gotQuery)
	}
}

func TestProbeAbsentRepoAndErrors(t *testing.T) {
	pl := newPipeListener()
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/internal/gitea/repo-exists":
				_, _ = w.Write([]byte(`{"exists":false}`))
			default:
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("boom"))
			}
		}),
	}
	go func() { _ = srv.Serve(pl) }()
	defer func() {
		_ = srv.Close()
		_ = pl.Close()
	}()

	env := map[string]string{
		"GATEWAY_ID":             "gw-1",
		"GITEA_ADMIN_BROKER_URL": "http://pipe",
	}
	var stdout, stderr bytes.Buffer
	code := RunWithIO(context.Background(), Options{
		LookupEnv:  func(k string) string { return env[k] },
		HTTPClient: &http.Client{Transport: &http.Transport{DialContext: pl.DialContext}},
		CreateClient: func(string) BrokerClient {
			return stubClient{users: []fleetbroker.AssignedUserSnapshot{{Slug: "alice"}}}
		},
	}, &stdout, &stderr)
	if code != 0 || stdout.String() != "Gitea broker read succeeded for alice; workspace repo absent\n" {
		t.Fatalf("absent repo failed: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	envLegacy := map[string]string{
		"GATEWAY_ID":             "operator-alice",
		"GITEA_ADMIN_BROKER_URL": "http://pipe",
		"GIT_API_TOKEN":          "legacy-admin-token",
	}
	code = RunWithIO(context.Background(), Options{
		LookupEnv: func(k string) string { return envLegacy[k] },
		CreateClient: func(string) BrokerClient {
			t.Fatal("CreateClient must not be called when GIT_API_TOKEN is present")
			return nil
		},
	}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "[gitea-broker-probe] legacy GIT_API_TOKEN must not be present in the gateway container") {
		t.Fatalf("legacy token check: code=%d stderr=%q", code, stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = RunWithIO(context.Background(), Options{
		LookupEnv: func(k string) string { return env[k] },
		CreateClient: func(string) BrokerClient {
			return stubClient{users: nil}
		},
	}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "gateway gw-1 has no assigned tenant for the Gitea broker probe") {
		t.Fatalf("no tenant check: code=%d stderr=%q", code, stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = RunWithIO(context.Background(), Options{
		LookupEnv: func(string) string { return "" },
	}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "GITEA_ADMIN_BROKER_URL is required") {
		t.Fatalf("missing url check: code=%d stderr=%q", code, stderr.String())
	}
}

type stubClient struct {
	users []fleetbroker.AssignedUserSnapshot
	err   error
}

func (s stubClient) AssignedUsers(context.Context, bool) ([]fleetbroker.AssignedUserSnapshot, error) {
	return s.users, s.err
}

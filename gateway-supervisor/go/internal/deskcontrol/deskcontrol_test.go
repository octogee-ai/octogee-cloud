package deskcontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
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

func TestArgParsing(t *testing.T) {
	cmd, err := ParseOctoDeskArgs([]string{"note", "  Deploying the site.  "})
	if err != nil || cmd.Path != "/desk/note" || cmd.Body["note"] != "Deploying the site." {
		t.Fatalf("ParseOctoDeskArgs = %+v, %v", cmd, err)
	}
	cmd, err = ParseOctoDesktopStyleArgs([]string{"familiar"})
	if err != nil || cmd.Path != "/style" || cmd.Body["style"] != "familiar" {
		t.Fatalf("ParseOctoDesktopStyleArgs = %+v, %v", cmd, err)
	}
	for _, bad := range [][]string{{}, {"note"}, {"note", ""}, {"note", "   "}, {"note", "a", "b"}, {"say", "hi"}, {"note", strings.Repeat("x", 501)}} {
		if _, err := ParseOctoDeskArgs(bad); err == nil || err.Error() != OctoDeskUsage {
			t.Fatalf("bad desk args %v: err=%v", bad, err)
		}
	}
	for _, bad := range [][]string{{}, {"mac"}, {"familiar", "--accent", "#0ea5e9"}, {"familiar", "omarchy"}, {"status"}} {
		if _, err := ParseOctoDesktopStyleArgs(bad); err == nil || err.Error() != OctoDesktopStyleUsage {
			t.Fatalf("bad style args %v: err=%v", bad, err)
		}
	}
}

type failTransport struct{}

func (failTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("ECONNREFUSED")
}

func TestRunDeskCLI(t *testing.T) {
	dir := t.TempDir()
	tokFile := filepath.Join(dir, "tok")
	if err := os.WriteFile(tokFile, []byte("gateway-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	pl := newPipeListener()
	var seenPath, seenToken string
	var seenBody map[string]string
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seenPath = r.URL.Path
			seenToken = r.Header.Get("x-k8s-sa-token")
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &seenBody)
			w.Header().Set("content-type", "application/json")
			switch r.URL.Path {
			case "/internal/computer/desk/note":
				if seenBody["note"] == "unavailable" {
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"error":"computer_unavailable"}`))
					return
				}
				_, _ = w.Write([]byte(`{"note":"Deploying."}`))
			case "/internal/computer/style":
				if seenBody["style"] == "familiar" {
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte(`{"error":"octo-desktop-style: could not update shell.json"}`))
					return
				}
				_, _ = w.Write([]byte(`{"style":"omarchy","accent":null}`))
			}
		}),
	}
	go func() { _ = srv.Serve(pl) }()
	defer func() {
		_ = srv.Close()
		_ = pl.Close()
	}()

	env := map[string]string{
		"GATEWAY_EDGE_INTERNAL_URL": "http://pipe/",
		"OCTOGEE_API_SA_TOKEN_PATH": tokFile,
	}
	client := &http.Client{Transport: &http.Transport{DialContext: pl.DialContext}}

	var out, errBuf bytes.Buffer
	code := RunDeskCLI(context.Background(), "octo-desk", []string{"note", "Deploying."}, Options{
		LookupEnv:  func(k string) string { return env[k] },
		HTTPClient: client,
		Stdout:     &out,
		Stderr:     &errBuf,
	})
	if code != 0 || out.String() != "Desk note updated.\n" || seenPath != "/internal/computer/desk/note" || seenToken != "gateway-token" {
		t.Fatalf("octo-desk note: code=%d out=%q err=%q path=%q tok=%q", code, out.String(), errBuf.String(), seenPath, seenToken)
	}

	out.Reset()
	errBuf.Reset()
	code = RunDeskCLI(context.Background(), "octo-desktop-style", []string{"omarchy"}, Options{
		LookupEnv:  func(k string) string { return env[k] },
		HTTPClient: client,
		Stdout:     &out,
		Stderr:     &errBuf,
	})
	if code != 0 || out.String() != "Desktop style set to omarchy.\n" {
		t.Fatalf("octo-desktop-style: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	code = RunDeskCLI(context.Background(), "octo-desk", []string{"note"}, Options{
		Stdout: &out,
		Stderr: &errBuf,
	})
	if code != 2 || errBuf.String() != OctoDeskUsage+"\n" {
		t.Fatalf("bad args: code=%d err=%q", code, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	code = RunDeskCLI(context.Background(), "octo-desk", []string{"note", "unavailable"}, Options{
		LookupEnv:  func(k string) string { return env[k] },
		HTTPClient: client,
		Stdout:     &out,
		Stderr:     &errBuf,
	})
	if code != 1 || errBuf.String() != "This workspace has no VM, so there is no Desk to change.\n" {
		t.Fatalf("unavailable: code=%d err=%q", code, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	code = RunDeskCLI(context.Background(), "octo-desktop-style", []string{"familiar"}, Options{
		LookupEnv:  func(k string) string { return env[k] },
		HTTPClient: client,
		Stdout:     &out,
		Stderr:     &errBuf,
	})
	if code != 1 || errBuf.String() != "octo-desktop-style failed (HTTP 500): octo-desktop-style: could not update shell.json\n" {
		t.Fatalf("500: code=%d err=%q", code, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	code = RunDeskCLI(context.Background(), "octo-desk", []string{"note", "hi"}, Options{
		LookupEnv:  func(k string) string { return map[string]string{"OCTOGEE_API_SA_TOKEN_PATH": tokFile}[k] },
		HTTPClient: &http.Client{Transport: failTransport{}},
		Stdout:     &out,
		Stderr:     &errBuf,
	})
	if code != 1 || !strings.Contains(errBuf.String(), "octo-desk could not reach this gateway's edge at http://127.0.0.1:3001:") {
		t.Fatalf("dead edge: code=%d err=%q", code, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	code = RunDeskCLI(context.Background(), "octo-desk", []string{"note", "hi"}, Options{
		LookupEnv: func(k string) string { return map[string]string{"OCTOGEE_API_SA_TOKEN_PATH": "/missing"}[k] },
		ReadFile:  func(p string) ([]byte, error) { return nil, errors.New("ENOENT: " + p) },
		Stdout:    &out,
		Stderr:    &errBuf,
	})
	if code != 1 || errBuf.String() != "octo-desk could not read this gateway's credential at /missing: ENOENT: /missing\n" {
		t.Fatalf("missing token: code=%d err=%q", code, errBuf.String())
	}
}

package vmroutes

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
)

const (
	sudoTestGateway = "gw-vm-1"
	sudoTestToken   = "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ1aWQtMSJ9.c2lnbmF0dXJl"
)

type grantSocket struct {
	path     string
	requests chan string
}

func startGrantSocket(t *testing.T, answer string) grantSocket {
	t.Helper()
	dir, err := os.MkdirTemp("", "sudo")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := grantSocket{path: filepath.Join(dir, "grant.sock"), requests: make(chan string, 4)}
	ln, err := net.Listen("unix", sock.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				buf := make([]byte, 64*1024)
				n, err := conn.Read(buf)
				if err != nil {
					return
				}
				if answer != "" {
					_, _ = io.WriteString(conn, answer)
				}
				rest, _ := io.ReadAll(conn)
				sock.requests <- string(buf[:n]) + string(rest)
			}()
		}
	}()
	return sock
}

type sudoCall struct {
	method, path  string
	gatewayID     string
	authorization string
	runtimeKind   string
	access        NativeAdminAccessOutcome
	accessErr     error
	socketPath    string
}

func (c sudoCall) do(t *testing.T) (int, map[string]any) {
	t.Helper()
	env := map[string]string{
		"GATEWAY_ID":           sudoTestGateway,
		"GATEWAY_CLASS":        "isolated",
		"GATEWAY_RUNTIME_KIND": c.runtimeKind,
	}
	router := NewVMSudoRouter(SudoRouterOptions{
		SocketPath: c.socketPath,
		Timeout:    200 * time.Millisecond,
		Getenv:     func(k string) string { return env[k] },
		ResolveAccess: func(context.Context, string, string) (NativeAdminAccessOutcome, error) {
			return c.access, c.accessErr
		},
		AuthMW: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(auth.WithAuthenticatedUser(r.Context(), "uid-1", nil)))
			})
		},
		Log: func(msg string, meta map[string]any) {
			if raw, _ := json.Marshal(meta); strings.Contains(msg+string(raw), sudoTestToken) {
				t.Errorf("token logged: %s %s", msg, raw)
			}
		},
	})
	req := httptest.NewRequest(c.method, c.path, nil)
	req.Header.Set("Authorization", c.authorization)
	rec := httptest.NewRecorder()
	router.Handler(func(*http.Request) string { return c.gatewayID }).ServeHTTP(rec, req)
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	if strings.Contains(rec.Body.String(), sudoTestToken) {
		t.Errorf("token in response: %s", rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response %d %q: %v", rec.Code, rec.Body.String(), err)
	}
	return rec.Code, body
}

func controllingCall(method, path, socketPath string) sudoCall {
	return sudoCall{
		method:        method,
		path:          path,
		gatewayID:     sudoTestGateway,
		authorization: "Bearer " + sudoTestToken,
		runtimeKind:   "gce-vm",
		access:        NativeAdminAccessOutcome{Kind: "allowed", GatewayID: sudoTestGateway, WorkspaceSlug: "ws-1", CanControl: true},
		socketPath:    socketPath,
	}
}

func TestVMSudoCarriesOneRequestToTheGrantSocket(t *testing.T) {
	type route struct{ method, path, wire string }
	status := route{http.MethodGet, "/sudo", "STATUS\n"}
	authorize := route{http.MethodPost, "/sudo/authorize", "AUTHORIZE " + sudoTestToken + "\n"}
	failure := func(code string) map[string]any { return map[string]any{"error": code} }

	for _, tc := range []struct {
		name   string
		route  route
		answer string
		status int
		body   map[string]any
	}{
		{"status without a grant", status, `{"passwordless": false, "grantedUntil": 0}` + "\n", 200, map[string]any{"passwordless": false, "grantedUntilMs": nil}},
		{"status with a grant", status, `{"passwordless": false, "grantedUntil": 1798480800}` + "\n", 200, map[string]any{"passwordless": false, "grantedUntilMs": 1798480800000.0}},
		{"status with passwordless sudo", status, `{"passwordless": true, "grantedUntil": 0}` + "\n", 200, map[string]any{"passwordless": true, "grantedUntilMs": nil}},
		{"status incomplete answer", status, "{}\n", 503, failure("sudo_unavailable")},
		{"authorized", authorize, `{"grantedUntil": 1798480800}` + "\n", 200, map[string]any{"grantedUntilMs": 1798480800000.0}},
		{"old sign-in", authorize, `{"error": "sign_in_not_recent"}` + "\n", 403, failure("sign_in_not_recent")},
		{"another user", authorize, `{"error": "not_authorized"}` + "\n", 403, failure("not_authorized")},
		{"invalid token", authorize, `{"error": "invalid_token"}` + "\n", 400, failure("invalid_token")},
		{"platform unavailable", authorize, `{"error": "unavailable"}` + "\n", 503, failure("sudo_unavailable")},
		{"request not understood", authorize, `{"error": "invalid_request"}` + "\n", 503, failure("sudo_unavailable")},
		{"answer without a grant", authorize, "{}\n", 503, failure("sudo_unavailable")},
		{"malformed answer", authorize, "Traceback (most recent call last):\n", 503, failure("sudo_unavailable")},
		{"status never answered", status, "", 503, failure("sudo_unavailable")},
		{"authorize never answered", authorize, "", 503, failure("sudo_unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sock := startGrantSocket(t, tc.answer)
			started := time.Now()
			code, body := controllingCall(tc.route.method, tc.route.path, sock.path).do(t)
			if elapsed := time.Since(started); elapsed > 5*time.Second {
				t.Fatalf("answered after %s", elapsed)
			}
			if code != tc.status || !reflect.DeepEqual(body, tc.body) {
				t.Fatalf("got %d %v, want %d %v", code, body, tc.status, tc.body)
			}
			select {
			case got := <-sock.requests:
				if got != tc.route.wire {
					t.Fatalf("socket received %q, want %q", got, tc.route.wire)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("socket connection was not closed")
			}
		})
	}
}

func TestVMSudoWithoutAGrantSocketIsUnavailable(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "grant.sock")
	for _, call := range []sudoCall{
		controllingCall(http.MethodGet, "/sudo", missing),
		controllingCall(http.MethodPost, "/sudo/authorize", missing),
	} {
		if code, body := call.do(t); code != 503 || body["error"] != "sudo_unavailable" {
			t.Fatalf("%s %s: %d %v, want 503 sudo_unavailable", call.method, call.path, code, body)
		}
	}
}

func TestVMSudoRefusalsNeverReachTheGrantSocket(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*sudoCall)
		status int
		code   string
	}{
		{"another gateway", func(c *sudoCall) { c.gatewayID = "gw-vm-2" }, 404, "computer_unavailable"},
		{"no gateway", func(c *sudoCall) { c.gatewayID = "" }, 404, "computer_unavailable"},
		{"gateway without a VM", func(c *sudoCall) { c.runtimeKind = "cluster" }, 404, "computer_unavailable"},
		{"member without control", func(c *sudoCall) { c.access.CanControl = false }, 403, "forbidden"},
		{"not a member", func(c *sudoCall) { c.access = NativeAdminAccessOutcome{Kind: "forbidden"} }, 403, "forbidden"},
		{"signed out", func(c *sudoCall) { c.access = NativeAdminAccessOutcome{Kind: "unauthenticated"} }, 401, "forbidden"},
		{"access lookup down", func(c *sudoCall) { c.accessErr = errors.New("broker unavailable") }, 503, "sudo_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sock := startGrantSocket(t, `{"passwordless": true, "grantedUntil": 1798480800}`+"\n")
			for _, call := range []sudoCall{
				controllingCall(http.MethodGet, "/sudo", sock.path),
				controllingCall(http.MethodPost, "/sudo/authorize", sock.path),
			} {
				tc.change(&call)
				if code, body := call.do(t); code != tc.status || body["error"] != tc.code {
					t.Fatalf("%s %s: %d %v, want %d %s", call.method, call.path, code, body, tc.status, tc.code)
				}
			}
			select {
			case got := <-sock.requests:
				t.Fatalf("socket received %q", got)
			case <-time.After(50 * time.Millisecond):
			}
		})
	}
}

func TestVMSudoRejectsATokenThatIsNotOneWord(t *testing.T) {
	sock := startGrantSocket(t, `{"grantedUntil": 1798480800}`+"\n")
	for _, authorization := range []string{"Bearer ", "Bearer " + sudoTestToken + "\nSTATUS", "Bearer " + strings.Repeat("a", 40_000)} {
		call := controllingCall(http.MethodPost, "/sudo/authorize", sock.path)
		call.authorization = authorization
		if code, body := call.do(t); code != 400 || body["error"] != "invalid_token" {
			t.Fatalf("authorization of %d bytes: %d %v, want 400 invalid_token", len(authorization), code, body)
		}
	}
	select {
	case got := <-sock.requests:
		t.Fatalf("socket received %d bytes", len(got))
	case <-time.After(50 * time.Millisecond):
	}
}

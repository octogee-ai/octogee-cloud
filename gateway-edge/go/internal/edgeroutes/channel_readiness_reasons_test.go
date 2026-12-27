package edgeroutes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

const readinessReasonChannel = "abcdefghijklmnopqrstuvwxyz"

func readinessReasonHandler(authErr, readErr error) http.Handler {
	return NewChannelAgentReadinessHandler(ChannelAgentReadinessConfig{
		LocalGatewayID: func() string { return "gateway-alice" },
		Authorize: func(context.Context, string, string, string) (ChannelReadinessAuthOutcome, error) {
			if authErr != nil {
				return ChannelReadinessAuthOutcome{}, authErr
			}
			return ChannelReadinessAuthOutcome{Kind: "authorized", Authorization: &ChannelReadinessScope{
				GatewayID: "gateway-alice", ChannelID: readinessReasonChannel, WorkspaceID: "alice",
				AgentID: "octogee-alice-coach", AgentMMUserID: readinessReasonChannel, PeerKind: "group",
			}}, nil
		},
		Read: func(context.Context, ChannelReadinessScope) (bool, error) { return false, readErr },
	})
}

func readinessFailure(t *testing.T, h http.Handler) map[string]string {
	t.Helper()
	req := WithGatewayID(httptest.NewRequest(http.MethodGet, "/"+readinessReasonChannel, nil), "gateway-alice")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503: %s", rec.Code, rec.Body.String())
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body
}

func TestChannelReadinessNamesPlatformOutageWhenAuthorizationFails(t *testing.T) {
	body := readinessFailure(t, readinessReasonHandler(errors.New("upstream closed"), nil))
	if body["error"] != "Agent readiness unavailable" || body["reason"] != "platform-unavailable" || len(body) != 2 {
		t.Fatalf("body %v", body)
	}
}

func TestChannelReadinessNamesWhyTheAgentIsUnavailable(t *testing.T) {
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED}}
	reset := &net.OpError{Op: "read", Net: "tcp", Err: &os.SyscallError{Syscall: "read", Err: syscall.ECONNRESET}}
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"superseded publication", &openclawrpc.WireError{Code: openclawrpc.ErrCodeRPCError, Message: "prepared model runtime publication was superseded for /home/node/.openclaw/agents/x/agent"}, "agent-repair-required"},
		{"doctor fix", &openclawrpc.WireError{Code: openclawrpc.ErrCodeRPCError, Message: `Sessions remain unavailable. Stop the Gateway, run "openclaw doctor --fix" to inspect and repair this agent database, and restart.`}, "agent-repair-required"},
		{"agent database", errors.New("Agent Database locked"), "agent-repair-required"},
		{"node refused", errors.New("connect ECONNREFUSED 127.0.0.1:18789"), "agent-starting"},
		{"refused", fmt.Errorf("open: %w", refused), "agent-starting"},
		{"reset", reset, "agent-starting"},
		{"deadline", fmt.Errorf("dial: %w", context.DeadlineExceeded), "agent-starting"},
		{"rpc timeout", &openclawrpc.WireError{Code: openclawrpc.ErrCodeTimeout, Message: "rpc-timeout after 5s (config.get)"}, "agent-starting"},
		{"timed out", errors.New("rpc timed out after 1200ms"), "agent-starting"},
		{"identities", errors.New("OpenClaw workspace identities are not initialized for this boot"), "agent-starting"},
		{"starting", errors.New("Gateway is Starting"), "agent-starting"},
		{"forbidden", &openclawrpc.WireError{Code: openclawrpc.ErrCodeRPCError, Message: "forbidden"}, "unavailable"},
		{"closed", errors.New("upstream closed"), "unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := readinessFailure(t, readinessReasonHandler(nil, tc.err))
			if body["error"] != "Agent readiness unavailable" || body["reason"] != tc.want || len(body) != 2 {
				t.Fatalf("body %v, want reason %q", body, tc.want)
			}
		})
	}
}

func TestChannelReadinessUpstreamDialErrors(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
		want  string
	}{
		{"refused", syscall.ECONNREFUSED, "agent-starting"},
		{"reset", syscall.ECONNRESET, "agent-starting"},
		{"deadline", context.DeadlineExceeded, "agent-starting"},
		{"cancelled", context.Canceled, "unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dialErr := &net.OpError{Op: "dial", Net: "tcp", Err: tc.cause}
			_, _, err := openclawrpc.OpenUpstream(t.Context(), openclawrpc.UpstreamParams{
				URL:         "ws://gateway.invalid",
				DialContext: func(context.Context, string, string) (net.Conn, error) { return nil, dialErr },
			})
			if got := readinessFailure(t, readinessReasonHandler(nil, err))["reason"]; got != tc.want {
				t.Errorf("reason = %s, want %s", got, tc.want)
			}
			if !errors.Is(err, tc.cause) {
				t.Errorf("connection cause lost: %v", err)
			}
			want := &openclawrpc.WireError{Code: openclawrpc.ErrCodeConnectFailed, Message: dialErr.Error()}
			before, _ := json.Marshal(want)
			after, marshalErr := json.Marshal(err)
			if marshalErr != nil || string(after) != string(before) || err.Error() != want.Error() {
				t.Fatalf("wire error changed: %v %s", err, after)
			}
		})
	}
}

type readinessResetConn struct{ net.Conn }

func (c readinessResetConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if err != nil {
		return n, syscall.ECONNRESET
	}
	return n, nil
}

func TestChannelReadinessResetDuringRPC(t *testing.T) {
	client, peer := net.Pipe()
	defer client.Close()
	defer peer.Close()
	rpc := openclawrpc.AttachUpstreamRPCClient(ws.NewConn(readinessResetConn{client}, false, 0), 2*time.Second)
	defer rpc.Close()
	go func() {
		_, _, _ = ws.NewConn(peer, true, 0).ReadMessage()
		_ = peer.Close()
	}()
	_, err := rpc.Call(t.Context(), "config.get", map[string]any{})
	if !errors.Is(err, syscall.ECONNRESET) || err.Error() != "connect-failed: upstream-ws-closed" {
		t.Fatalf("reset during read: %v", err)
	}
	if got := readinessFailure(t, readinessReasonHandler(nil, err))["reason"]; got != "agent-starting" {
		t.Errorf("reason = %s", got)
	}
}

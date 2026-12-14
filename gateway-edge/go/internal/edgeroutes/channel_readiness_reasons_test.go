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

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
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

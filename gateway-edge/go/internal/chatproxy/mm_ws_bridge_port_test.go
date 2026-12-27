package chatproxy

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/rollroster"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

type mmFrame struct {
	op   ws.Opcode
	data string
}

type mmBridgeHarness struct {
	mu       sync.Mutex
	dials    int
	verdicts int
	received []mmFrame
	arrived  chan struct{}
	order    []string
}

func (h *mmBridgeHarness) note(step string) {
	h.mu.Lock()
	h.order = append(h.order, step)
	h.mu.Unlock()
}

func (h *mmBridgeHarness) dialCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.dials
}

func openMMBridge(t *testing.T, deps MMWSProxyDeps) (*ws.Conn, *mmBridgeHarness) {
	t.Helper()
	h := &mmBridgeHarness{arrived: make(chan struct{}, 64)}
	upLn := ws.NewPipeListener()
	t.Cleanup(func() { _ = upLn.Close() })
	upSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := ws.Accept(w, r, ws.AcceptOptions{})
		if err != nil {
			return
		}
		defer c.Close()
		go func() { _ = c.WriteText(`{"event":"hello","data":{}}`) }()
		for {
			op, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			h.mu.Lock()
			h.received = append(h.received, mmFrame{op, string(data)})
			h.mu.Unlock()
			h.arrived <- struct{}{}
		}
	})}
	go func() { _ = upSrv.Serve(upLn) }()
	t.Cleanup(func() { _ = upSrv.Close() })
	deps.MMInternalWSURL = "ws://mm.internal/api/v4/websocket"
	deps.OpenUpstream = func(ctx context.Context, url string) (*ws.Conn, error) {
		h.mu.Lock()
		h.dials++
		h.mu.Unlock()
		h.note("dial")
		c, _, err := ws.Dial(ctx, url, ws.DialOptions{DialContext: upLn.DialContext})
		return c, err
	}
	if verdict := deps.RosterVerdict; verdict != nil {
		deps.RosterVerdict = func(ctx context.Context, id string) (rollroster.Verdict, error) {
			v, err := verdict(ctx, id)
			h.mu.Lock()
			h.verdicts++
			h.mu.Unlock()
			h.note("verdict")
			return v, err
		}
	}
	browserLn := ws.NewPipeListener()
	t.Cleanup(func() { _ = browserLn.Close() })
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := ws.Accept(w, r, ws.AcceptOptions{})
		if err != nil {
			return
		}
		AttachMMWSBridge(deps, c)
	})}
	go func() { _ = srv.Serve(browserLn) }()
	t.Cleanup(func() { _ = srv.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	client, _, err := ws.Dial(ctx, "ws://pipe.local/api/v4/websocket", ws.DialOptions{DialContext: browserLn.DialContext})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	return client, h
}

func resolveKnownToken(_ context.Context, token string) (string, error) {
	if token == "tok-alice" {
		return "mm-alice", nil
	}
	return "", errors.New("unknown token")
}

const aliceChallenge = `{"seq":1,"action":"authentication_challenge","data":{"token":"tok-alice"}}`

func expectReconnectClose(t *testing.T, client *ws.Conn, reason string) {
	t.Helper()
	for {
		_, data, err := client.ReadMessage()
		if err == nil {
			if strings.Contains(string(data), "hello") {
				t.Fatalf("the upstream was reached: %s", data)
			}
			continue
		}
		var closed *ws.CloseError
		if !errors.As(err, &closed) || closed.Code != MMWSReconnectCloseCode || closed.Reason != reason {
			t.Fatalf("expected close %q, got %v", reason, err)
		}
		return
	}
}

func TestMattermostSocketAdmitsOnlyAfterTheRosterVerdictAllowsTheUser(t *testing.T) {
	for _, tc := range []struct {
		name    string
		verdict rollroster.Verdict
		err     error
		reason  string
	}{
		{"a moving user", rollroster.Verdict{Reason: "customer-quiescing"}, nil, "gateway_revision_unavailable:customer-quiescing"},
		{"an unmapped identity", rollroster.Verdict{Reason: "identity-unmapped"}, nil, "gateway_revision_unavailable:identity-unmapped"},
		{"a roster that is loading", rollroster.Verdict{Reason: "roster-loading"}, nil, "gateway_revision_unavailable:roster-loading"},
		{"a failed verdict", rollroster.Verdict{Allow: true}, errors.New("lookup failed"), "gateway_revision_unavailable:roster-verdict-failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, h := openMMBridge(t, MMWSProxyDeps{
				ResolveMMUserID: resolveKnownToken,
				RosterVerdict:   func(context.Context, string) (rollroster.Verdict, error) { return tc.verdict, tc.err },
			})
			_ = client.WriteText(aliceChallenge)
			expectReconnectClose(t, client, tc.reason)
			if h.dialCount() != 0 {
				t.Fatal("dialed the chat server before a refusing verdict")
			}
		})
	}

	var seen string
	client, h := openMMBridge(t, MMWSProxyDeps{
		ResolveMMUserID: resolveKnownToken,
		RosterVerdict: func(_ context.Context, id string) (rollroster.Verdict, error) {
			seen = id
			time.Sleep(20 * time.Millisecond)
			return rollroster.Verdict{Allow: true}, nil
		},
	})
	_ = client.WriteText(aliceChallenge)
	<-h.arrived
	h.mu.Lock()
	defer h.mu.Unlock()
	if seen != "mm-alice" || strings.Join(h.order, ",") != "verdict,dial" {
		t.Fatalf("verdict for %q, order %v", seen, h.order)
	}
}

func TestMattermostSocketBoundsEverythingBeforeAdmission(t *testing.T) {
	t.Run("a hung identity lookup", func(t *testing.T) {
		client, h := openMMBridge(t, MMWSProxyDeps{
			AdmissionDeadline: 50 * time.Millisecond,
			ResolveMMUserID: func(ctx context.Context, _ string) (string, error) {
				<-ctx.Done()
				return "", ctx.Err()
			},
			RosterVerdict: func(context.Context, string) (rollroster.Verdict, error) { return rollroster.Verdict{Allow: true}, nil },
		})
		_ = client.WriteText(aliceChallenge)
		expectReconnectClose(t, client, "admission_deadline_exceeded")
		if h.dialCount() != 0 {
			t.Fatal("dialed after a hung lookup")
		}
	})
	t.Run("a hung verdict", func(t *testing.T) {
		client, h := openMMBridge(t, MMWSProxyDeps{
			AdmissionDeadline: 50 * time.Millisecond,
			ResolveMMUserID:   resolveKnownToken,
			RosterVerdict: func(ctx context.Context, _ string) (rollroster.Verdict, error) {
				<-ctx.Done()
				return rollroster.Verdict{Allow: true}, nil
			},
		})
		_ = client.WriteText(aliceChallenge)
		expectReconnectClose(t, client, "admission_deadline_exceeded")
		if h.dialCount() != 0 {
			t.Fatal("dialed after a hung verdict")
		}
	})
	t.Run("no authentication challenge", func(t *testing.T) {
		client, h := openMMBridge(t, MMWSProxyDeps{PreAuthDeadline: 50 * time.Millisecond, ResolveMMUserID: resolveKnownToken})
		_ = client.WriteText(`{"seq":1,"action":"user_typing"}`)
		expectReconnectClose(t, client, "auth_deadline_exceeded")
		if h.dialCount() != 0 {
			t.Fatal("dialed without a challenge")
		}
	})
	t.Run("too many frames", func(t *testing.T) {
		client, h := openMMBridge(t, MMWSProxyDeps{MaxPreAuthFrames: 3, ResolveMMUserID: resolveKnownToken})
		for i := 0; i < 4; i++ {
			_ = client.WriteText(`{"seq":1,"action":"user_typing"}`)
		}
		expectReconnectClose(t, client, "preauth_frame_cap_exceeded")
		if h.dialCount() != 0 {
			t.Fatal("dialed past the frame cap")
		}
	})
	t.Run("too many bytes", func(t *testing.T) {
		client, h := openMMBridge(t, MMWSProxyDeps{MaxPreAuthBytes: 1024, ResolveMMUserID: resolveKnownToken})
		_ = client.WriteText(`{"pad":"` + strings.Repeat("x", 2048) + `"}`)
		expectReconnectClose(t, client, "preauth_byte_cap_exceeded")
		if h.dialCount() != 0 {
			t.Fatal("dialed past the byte cap")
		}
	})
}

func TestMattermostSocketFlushesBufferedFramesInOrderAndKeepsTheirOpcodes(t *testing.T) {
	gate := make(chan struct{})
	client, h := openMMBridge(t, MMWSProxyDeps{
		ResolveMMUserID: resolveKnownToken,
		RosterVerdict: func(context.Context, string) (rollroster.Verdict, error) {
			<-gate
			return rollroster.Verdict{Allow: true}, nil
		},
	})
	_ = client.WriteText(`{"seq":0,"action":"user_typing"}`)
	_ = client.WriteText(aliceChallenge)
	_ = client.WriteBinary([]byte{0x01, 0x02})
	close(gate)
	for i := 0; i < 3; i++ {
		<-h.arrived
	}
	_, data, err := client.ReadMessage()
	if err != nil || !strings.Contains(string(data), "hello") {
		t.Fatalf("%s %v", data, err)
	}
	_ = client.WriteBinary([]byte{0x03})
	<-h.arrived
	h.mu.Lock()
	defer h.mu.Unlock()
	want := []mmFrame{{ws.OpcodeText, `{"seq":0,"action":"user_typing"}`}, {ws.OpcodeText, aliceChallenge}, {ws.OpcodeBinary, "\x01\x02"}, {ws.OpcodeBinary, "\x03"}}
	if len(h.received) != len(want) {
		t.Fatalf("%v", h.received)
	}
	for i := range want {
		if h.received[i] != want[i] {
			t.Fatalf("frame %d: %v, want %v", i, h.received[i], want[i])
		}
	}
}

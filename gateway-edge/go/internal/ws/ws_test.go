package ws

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestWebSocketRoundTripFragmentationAndBridge(t *testing.T) {
	ln := NewPipeListener()
	defer ln.Close()

	router := NewUpgradeRouter()
	router.Add(Route{
		Match: func(p string) bool { return p == "/echo" },
		AllowOrigin: func(origin string, has bool) bool {
			return has && origin == "https://app.example.com"
		},
		OnUpgrade: func(conn *Conn, r *http.Request, ticket string) {
			defer conn.Close()
			for {
				op, data, err := conn.ReadMessage()
				if err != nil {
					return
				}
				if err := conn.WriteMessage(op, data); err != nil {
					return
				}
			}
		},
	})

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !router.Dispatch(w, r) {
				http.NotFound(w, r)
			}
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	badHdr := http.Header{"Origin": []string{"https://evil.example.com"}}
	_, resp, err := Dial(ctx, "ws://pipe.local/echo", DialOptions{
		Headers:     badHdr,
		DialContext: ln.DialContext,
	})
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for bad origin, got err=%v resp=%v", err, resp)
	}

	hdr := http.Header{"Origin": []string{"https://app.example.com"}}
	client, resp, err := Dial(ctx, "ws://pipe.local/echo", DialOptions{
		Headers:     hdr,
		DialContext: ln.DialContext,
	})
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer client.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("expected 101, got %d", resp.StatusCode)
	}

	if err := client.WriteText("hello"); err != nil {
		t.Fatalf("write text: %v", err)
	}
	op, got, err := client.ReadMessage()
	if err != nil || op != OpcodeText || string(got) != "hello" {
		t.Fatalf("unexpected echo: op=%d data=%q err=%v", op, got, err)
	}

	big := bytes.Repeat([]byte("A"), 70000)
	if err := client.WriteBinary(big); err != nil {
		t.Fatalf("write big binary: %v", err)
	}
	op, got, err = client.ReadMessage()
	if err != nil || op != OpcodeBinary || !bytes.Equal(got, big) {
		t.Fatalf("unexpected big binary: len=%d err=%v", len(got), err)
	}
}

func TestUpgradeRouterAuthErrorHeaders(t *testing.T) {
	ln := NewPipeListener()
	defer ln.Close()

	router := NewUpgradeRouter()
	router.Add(Route{
		Match: func(p string) bool { return strings.HasPrefix(p, "/ws/") },
		ExtractTicket: func(p string) (string, bool) {
			t := strings.TrimPrefix(p, "/ws/")
			return t, t != ""
		},
		Authorize: func(r *http.Request) error {
			return &AuthorizeError{StatusCode: http.StatusUnauthorized, ErrorCode: "POLICY_DENIED"}
		},
	})

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !router.Dispatch(w, r) {
				http.NotFound(w, r)
			}
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, resp, err := Dial(ctx, "ws://pipe.local/ws/abc", DialOptions{DialContext: ln.DialContext})
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401, got err=%v resp=%v", err, resp)
	}
	if resp.Header.Get("x-octogee-ws-error") != "POLICY_DENIED" {
		t.Fatalf("expected POLICY_DENIED header, got %q", resp.Header.Get("x-octogee-ws-error"))
	}
}

type discardConn struct{ net.Conn }

func (discardConn) Write(p []byte) (int, error) { return len(p), nil }

func TestClientWriteOfSmallFrameAllocatesNothing(t *testing.T) {
	if !allocationCountsAreExact {
		t.Skip("the race detector adds allocations of its own")
	}
	c := NewConn(discardConn{}, false, 0)
	payload := bytes.Repeat([]byte{'x'}, 512)
	allocs := testing.AllocsPerRun(100, func() {
		if err := c.WriteBinary(payload); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("client frame write allocated %.0f times, want 0", allocs)
	}
}

package ws

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestAcceptKeyRFC6455Vector(t *testing.T) {
	got := AcceptKey("dGhlIHNhbXBsZSBub25jZQ==")
	want := "s3pPLMBiTxaQ9kYGzzhZRbK+xOo="
	if got != want {
		t.Fatalf("AcceptKey = %q, want %q", got, want)
	}
}

func TestDialAndUpgradeOverNetPipe(t *testing.T) {
	clientRaw, serverRaw := net.Pipe()
	defer clientRaw.Close()
	defer serverRaw.Close()

	serverErr := make(chan error, 1)
	go func() {
		br := bufio.NewReader(serverRaw)
		req, err := http.ReadRequest(br)
		if err != nil {
			serverErr <- err
			return
		}
		rec := &pipeHijackWriter{
			ResponseRecorder: httptest.NewRecorder(),
			conn:             serverRaw,
			br:               br,
		}
		conn, err := Upgrade(rec, req, DefaultMaxPayload)
		if err != nil {
			serverErr <- err
			return
		}
		defer conn.Close()
		op, msg, err := conn.ReadMessage()
		if err != nil {
			serverErr <- err
			return
		}
		if op != OpText || string(msg) != "hello" {
			serverErr <- errors.New("unexpected text message")
			return
		}
		if err := conn.WriteBinary([]byte{1, 2, 3, 4}); err != nil {
			serverErr <- err
			return
		}
		_, _, err = conn.ReadMessage()
		var ce *CloseError
		if !errors.As(err, &ce) || ce.Code != 1000 {
			serverErr <- err
			return
		}
		serverErr <- nil
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	clientConn, err := Dial(ctx, "ws://pipe.local/ws/test", DialOptions{
		Dial: func(context.Context, string, string) (net.Conn, error) {
			return clientRaw, nil
		},
	})
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer clientConn.Close()

	if err := clientConn.WriteText([]byte("hello")); err != nil {
		t.Fatalf("WriteText failed: %v", err)
	}
	op, bin, err := clientConn.ReadMessage()
	if err != nil {
		t.Fatalf("ReadMessage failed: %v", err)
	}
	if op != OpBinary || !bytes.Equal(bin, []byte{1, 2, 3, 4}) {
		t.Fatalf("unexpected binary frame: op=%d data=%v", op, bin)
	}
	if err := clientConn.WriteClose(1000, "done"); err != nil {
		t.Fatalf("WriteClose failed: %v", err)
	}
	if err := <-serverErr; err != nil {
		t.Fatalf("server error: %v", err)
	}
}

func TestPingPongAndMaxPayload(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	srv := NewConn(c1, true, 16)
	cli := NewConn(c2, false, 16)

	ponged := make(chan struct{}, 1)
	srv.SetOnPong(func() {
		select {
		case ponged <- struct{}{}:
		default:
		}
	})

	cliPonged := make(chan struct{}, 1)
	cli.SetOnPong(func() {
		select {
		case cliPonged <- struct{}{}:
		default:
		}
	})

	done := make(chan error, 1)
	go func() {
		_, _, err := srv.ReadMessage()
		done <- err
	}()

	cliDone := make(chan error, 1)
	go func() {
		_, _, err := cli.ReadMessage()
		cliDone <- err
	}()

	if err := cli.WritePing([]byte("hi")); err != nil {
		t.Fatalf("WritePing: %v", err)
	}
	select {
	case <-cliPonged:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for client pong")
	}

	if err := srv.WritePing([]byte("ping")); err != nil {
		t.Fatalf("srv WritePing: %v", err)
	}
	select {
	case <-ponged:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for pong callback")
	}

	if err := cli.WriteBinary(make([]byte, 32)); err != nil {
		t.Fatalf("cli WriteBinary oversize: %v", err)
	}
	err := <-done
	var ce *CloseError
	if !errors.As(err, &ce) || ce.Code != 1009 {
		t.Fatalf("expected 1009 close error for oversize payload, got %v", err)
	}
	select {
	case <-cliDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for cli ReadMessage to see close")
	}
}

type pipeHijackWriter struct {
	*httptest.ResponseRecorder
	conn net.Conn
	br   *bufio.Reader
}

func (p *pipeHijackWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return p.conn, bufio.NewReadWriter(p.br, bufio.NewWriter(p.conn)), nil
}

func TestWriteCloseReappliesDeadlineAfterInterruptingStalledWriter(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	// Never read from c2 so every write on c1 blocks until its write deadline fires.
	conn := NewConn(c1, true, DefaultMaxPayload)

	writeDone := make(chan error, 1)
	go func() {
		writeDone <- conn.WriteText(bytes.Repeat([]byte("a"), 32*1024))
	}()

	// Allow the writer goroutine to acquire writeMu and block on the unread pipe.
	time.Sleep(30 * time.Millisecond)

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- conn.WriteClose(1001, "shutting down")
	}()

	timeout := closeWriteTimeout*2 + 2*time.Second
	select {
	case err := <-writeDone:
		if err == nil {
			t.Fatal("expected stalled WriteText to fail when interrupted by WriteClose")
		}
	case <-time.After(timeout):
		t.Fatalf("stalled WriteText did not unblock within %v", timeout)
	}

	select {
	case <-closeDone:
	case <-time.After(timeout):
		t.Fatalf("WriteClose hung on stalled peer after writer cleared deadline (exceeded %v)", timeout)
	}
}

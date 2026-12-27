package ws

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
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

type recordingDeadlineConn struct {
	net.Conn
	mu           sync.Mutex
	deadlines    []time.Time
	onFirstWrite func()
	wroteOnce    bool
}

func (r *recordingDeadlineConn) SetWriteDeadline(t time.Time) error {
	r.mu.Lock()
	r.deadlines = append(r.deadlines, t)
	r.mu.Unlock()
	return r.Conn.SetWriteDeadline(t)
}

func (r *recordingDeadlineConn) Write(p []byte) (int, error) {
	r.mu.Lock()
	fn := r.onFirstWrite
	first := !r.wroteOnce
	if first {
		r.wroteOnce = true
	}
	r.mu.Unlock()
	if first && fn != nil {
		fn()
	}
	return r.Conn.Write(p)
}

func TestWriteFramePreservesCallerWriteDeadlineAndRespectsClosingCap(t *testing.T) {
	t.Run("preserves caller SetWriteDeadline across WriteText", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		rec := &recordingDeadlineConn{Conn: c1}
		srv := NewConn(rec, true, DefaultMaxPayload)
		cli := NewConn(c2, false, DefaultMaxPayload)

		readDone := make(chan error, 1)
		go func() {
			_, _, err := cli.ReadMessage()
			readDone <- err
		}()

		callerDeadline := time.Now().Add(5 * time.Second).Truncate(time.Millisecond)
		if err := srv.SetWriteDeadline(callerDeadline); err != nil {
			t.Fatalf("SetWriteDeadline: %v", err)
		}
		if err := srv.WriteText([]byte("hello")); err != nil {
			t.Fatalf("WriteText: %v", err)
		}
		if err := <-readDone; err != nil {
			t.Fatalf("ReadMessage: %v", err)
		}

		rec.mu.Lock()
		defer rec.mu.Unlock()
		if len(rec.deadlines) < 3 {
			t.Fatalf("expected >= 3 SetWriteDeadline calls, got %v", rec.deadlines)
		}
		// Final restored deadline must equal callerDeadline (never cleared to zero).
		if got := rec.deadlines[len(rec.deadlines)-1]; !got.Equal(callerDeadline) {
			t.Fatalf("restored deadline = %v, want callerDeadline %v", got, callerDeadline)
		}
		// Active write deadline must honor callerDeadline since it is earlier than defaultWriteTimeout (15s).
		if got := rec.deadlines[1]; !got.Equal(callerDeadline) {
			t.Fatalf("write deadline = %v, want earlier callerDeadline %v", got, callerDeadline)
		}
	})

	t.Run("writer cannot extend deadline past closeWriteTimeout once WriteClose starts", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		inWrite := make(chan struct{})
		rec := &recordingDeadlineConn{
			Conn: c1,
			onFirstWrite: func() {
				close(inWrite)
			},
		}
		conn := NewConn(rec, true, DefaultMaxPayload)

		writeDone := make(chan error, 1)
		go func() {
			writeDone <- conn.WriteText(bytes.Repeat([]byte("z"), 32*1024))
		}()
		<-inWrite

		closeStarted := time.Now()
		closeDone := make(chan error, 1)
		go func() {
			closeDone <- conn.WriteClose(1001, "bye")
		}()

		timeout := closeWriteTimeout*2 + 2*time.Second
		select {
		case <-writeDone:
		case <-time.After(timeout):
			t.Fatalf("stalled WriteText did not exit within %v", timeout)
		}
		select {
		case <-closeDone:
		case <-time.After(timeout):
			t.Fatalf("WriteClose did not exit within %v", timeout)
		}

		// After closeStarted, no SetWriteDeadline call may be zero or exceed closeWriteTimeout + generous slack.
		maxAllowed := closeStarted.Add(closeWriteTimeout*2 + time.Second)
		rec.mu.Lock()
		defer rec.mu.Unlock()
		// Skip the initial writeFrame deadline (index 0); every subsequent deadline happens during/after close.
		for i := 1; i < len(rec.deadlines); i++ {
			d := rec.deadlines[i]
			if d.IsZero() || d.After(maxAllowed) {
				t.Fatalf("deadline[%d] = %v extended beyond close cap %v (all=%v)", i, d, maxAllowed, rec.deadlines)
			}
		}
	})

	t.Run("clearing caller deadline mid-write preserves activeFrameDeadline", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		inWrite := make(chan struct{})
		rec := &recordingDeadlineConn{
			Conn:         c1,
			onFirstWrite: func() { close(inWrite) },
		}
		conn := NewConn(rec, true, DefaultMaxPayload)

		writeDone := make(chan error, 1)
		go func() {
			writeDone <- conn.WriteText(bytes.Repeat([]byte("m"), 32*1024))
		}()
		<-inWrite

		// Clearing userWriteDeadline while writeFrame is active must keep activeFrameDeadline intact.
		if err := conn.SetWriteDeadline(time.Time{}); err != nil {
			t.Fatalf("SetWriteDeadline(zero): %v", err)
		}
		rec.mu.Lock()
		if len(rec.deadlines) < 2 {
			rec.mu.Unlock()
			t.Fatalf("expected >= 2 SetWriteDeadline calls, got %v", rec.deadlines)
		}
		midWriteDeadline := rec.deadlines[len(rec.deadlines)-1]
		rec.mu.Unlock()
		if midWriteDeadline.IsZero() {
			t.Fatalf("SetWriteDeadline(zero) during active write cleared socket deadline to zero: %v", rec.deadlines)
		}

		// Close pipe so the blocked writer exits promptly.
		_ = c2.Close()
		<-writeDone
	})

	t.Run("WriteClose never extends a shorter caller write deadline", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		rec := &recordingDeadlineConn{Conn: c1}
		conn := NewConn(rec, true, DefaultMaxPayload)

		shortDeadline := time.Now().Add(120 * time.Millisecond).Truncate(time.Millisecond)
		if err := conn.SetWriteDeadline(shortDeadline); err != nil {
			t.Fatalf("SetWriteDeadline: %v", err)
		}

		// Peer never reads; WriteClose must honor shortDeadline (< closeWriteTimeout) at both assignments.
		_ = conn.WriteClose(1000, "tight budget")

		rec.mu.Lock()
		defer rec.mu.Unlock()
		if len(rec.deadlines) < 3 {
			t.Fatalf("expected >= 3 SetWriteDeadline calls, got %v", rec.deadlines)
		}
		for i, d := range rec.deadlines {
			if d.IsZero() || d.After(shortDeadline) {
				t.Fatalf("deadline[%d] = %v extended past caller shortDeadline %v (all=%v)", i, d, shortDeadline, rec.deadlines)
			}
		}
	})
}

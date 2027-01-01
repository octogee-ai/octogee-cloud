package ws

import (
	"errors"
	"os"
	"testing"
	"time"
)

func TestReadDeadlineLeavesTheConnectionOpen(t *testing.T) {
	accepted := make(chan *Conn, 1)
	client, _, err := Dial(t.Context(), serveWS(t, func(c *Conn) { accepted <- c }), DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server := <-accepted
	defer server.Close()
	tracker := NewConnTracker()
	tracker.Track(server)
	released := make(chan uint16, 1)
	server.OnClose(func(code uint16, _ string) { released <- code })

	_ = server.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
	if _, _, err := server.ReadMessage(); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("read past its deadline returned %v", err)
	}
	if tracker.Active() != 1 || len(released) != 0 || server.IsClosed() {
		t.Fatalf("a passed deadline released the connection: %d tracked, closed %v", tracker.Active(), server.IsClosed())
	}

	bound := time.Now().Add(5 * time.Second)
	_ = server.SetReadDeadline(bound)
	_ = client.SetReadDeadline(bound)
	if err := client.WriteText("still here"); err != nil {
		t.Fatal(err)
	}
	if _, got, err := server.ReadMessage(); err != nil || string(got) != "still here" {
		t.Fatalf("server read %q, %v after the deadline", got, err)
	}
	if err := server.WriteText("so am I"); err != nil {
		t.Fatal(err)
	}
	if _, got, err := client.ReadMessage(); err != nil || string(got) != "so am I" {
		t.Fatalf("client's first message was %q, %v", got, err)
	}

	_ = server.WriteClose(CloseNormalClosure, "done")
	if code := <-released; code != CloseNormalClosure || tracker.Active() != 0 {
		t.Fatalf("explicit close released with code %d, %d still tracked", code, tracker.Active())
	}
}

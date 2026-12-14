package ws

import (
	"errors"
	"net"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCloseReasonIsCutToControlFramePayloadWithoutSplittingACharacter(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	srv := NewConn(c1, true, 1024)
	cli := NewConn(c2, false, 1024)
	go func() { _ = srv.WriteClose(CloseNormalClosure, strings.Repeat("a", 122)+"é") }()
	_, _, err := cli.ReadMessage()
	var closed *CloseError
	if !errors.As(err, &closed) || closed.Reason != strings.Repeat("a", 122) || !utf8.ValidString(closed.Reason) {
		t.Fatalf("ReadMessage err=%v, want a close reason of 122 ASCII bytes", err)
	}
}

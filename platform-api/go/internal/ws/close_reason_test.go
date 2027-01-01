package ws

import (
	"errors"
	"net"
	"strings"
	"testing"
)

func TestCloseReasonIsCutToControlFramePayloadWithoutSplittingACharacter(t *testing.T) {
	a := func(n int) string { return strings.Repeat("a", n) }
	for name, tc := range map[string]struct{ sent, want string }{
		"fills the frame":                   {a(123), a(123)},
		"one byte too long":                 {a(124), a(123)},
		"ends in a character that fits":     {a(121) + "é", a(121) + "é"},
		"ends in a character that is split": {a(122) + "é", a(122)},
	} {
		t.Run(name, func(t *testing.T) {
			c1, c2 := net.Pipe()
			defer c1.Close()
			defer c2.Close()
			srv := NewConn(c1, true, 1024)
			cli := NewConn(c2, false, 1024)
			go func() { _ = srv.WriteClose(1000, tc.sent) }()
			_, _, err := cli.ReadMessage()
			var closed *CloseError
			if !errors.As(err, &closed) || closed.Code != 1000 || closed.Reason != tc.want {
				t.Fatalf("ReadMessage err=%v, want close 1000 with a reason of %d bytes", err, len(tc.want))
			}
		})
	}
}

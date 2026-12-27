package ws

import (
	"encoding/binary"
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

func TestEmptyCloseFrameNeverEchoesReservedStatusCode(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	srv := NewConn(c1, true, 1024)
	cli := NewConn(c2, false, 1024)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, _ = srv.ReadMessage()
	}()

	// Client sends a legal RFC 6455 empty close frame (no status code).
	if err := cli.writeFrame(OpcodeClose, true, nil); err != nil {
		t.Fatalf("write empty close: %v", err)
	}
	fin, op, payload, err := cli.readRawFrame()
	if err != nil {
		t.Fatalf("read echoed close frame: %v", err)
	}
	if !fin || op != OpcodeClose || len(payload) != 0 {
		t.Fatalf("echoed close frame fin=%v op=%d payload=%x, want empty close frame", fin, op, payload)
	}
	<-done
}

func TestIsReservedWireCloseCode(t *testing.T) {
	reserved := []uint16{0, 999, 1004, CloseNoStatusReceived, CloseAbnormalClosure, 1015, 1016, 2000, 2999, 5000, 65535}
	for _, code := range reserved {
		if !isReservedWireCloseCode(code) {
			t.Errorf("isReservedWireCloseCode(%d) = false, want true", code)
		}
	}
	valid := []uint16{
		CloseNormalClosure, CloseGoingAway, CloseProtocolError, CloseUnsupportedData,
		1007, ClosePolicyViolation, CloseMessageTooBig, 1010, CloseInternalServerErr,
		1012, CloseTryAgainLater, 1014,
		3000, 3999, 4000, 4999,
	}
	for _, code := range valid {
		if isReservedWireCloseCode(code) {
			t.Errorf("isReservedWireCloseCode(%d) = true, want false", code)
		}
	}
}

func TestWriteCloseNeverEmitsReservedOrOutOfRangeCodes(t *testing.T) {
	for _, code := range []uint16{999, 1004, 1005, 1006, 1015, 1016, 2999, 5000, 65535} {
		c1, c2 := net.Pipe()
		srv := NewConn(c1, true, 1024)
		cli := NewConn(c2, false, 1024)
		go func() {
			_ = srv.WriteClose(code, "disallowed")
		}()
		fin, op, payload, err := cli.readRawFrame()
		_ = c1.Close()
		_ = c2.Close()
		if err != nil {
			t.Fatalf("code=%d: read close frame: %v", code, err)
		}
		if !fin || op != OpcodeClose || len(payload) != 0 {
			t.Fatalf("code=%d: got fin=%v op=%d payload=%x, want empty close frame", code, fin, op, payload)
		}
	}
}

func TestMalformedOneByteClosePayloadReturnsProtocolError(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	srv := NewConn(c1, true, 1024)
	cli := NewConn(c2, false, 1024)

	errCh := make(chan error, 1)
	go func() {
		_, _, err := srv.ReadMessage()
		errCh <- err
	}()

	// RFC 6455 section 5.5.1: a 1-byte close frame body is malformed.
	if err := cli.writeFrame(OpcodeClose, true, []byte{0x03}); err != nil {
		t.Fatalf("write 1-byte close: %v", err)
	}
	fin, op, payload, err := cli.readRawFrame()
	if err != nil {
		t.Fatalf("read server close frame: %v", err)
	}
	if !fin || op != OpcodeClose || len(payload) < 2 {
		t.Fatalf("server close frame fin=%v op=%d payload=%x, want close with 1002", fin, op, payload)
	}
	if gotCode := binary.BigEndian.Uint16(payload[:2]); gotCode != CloseProtocolError {
		t.Fatalf("server close code = %d, want %d", gotCode, CloseProtocolError)
	}
	readErr := <-errCh
	if !errors.Is(readErr, ErrProtocol) {
		t.Fatalf("ReadMessage err = %v, want ErrProtocol", readErr)
	}
}

func TestIncomingReservedWireCloseCodeReturnsProtocolError(t *testing.T) {
	for _, badCode := range []uint16{999, 1004, CloseNoStatusReceived, CloseAbnormalClosure, 1015, 1016, 2999, 5000} {
		c1, c2 := net.Pipe()
		srv := NewConn(c1, true, 1024)
		cli := NewConn(c2, false, 1024)

		errCh := make(chan error, 1)
		go func() {
			_, _, err := srv.ReadMessage()
			errCh <- err
		}()

		var raw [2]byte
		binary.BigEndian.PutUint16(raw[:], badCode)
		if err := cli.writeFrame(OpcodeClose, true, raw[:]); err != nil {
			_ = c1.Close()
			_ = c2.Close()
			t.Fatalf("code=%d: write close: %v", badCode, err)
		}
		fin, op, payload, err := cli.readRawFrame()
		_ = c1.Close()
		_ = c2.Close()
		if err != nil {
			t.Fatalf("code=%d: read server close frame: %v", badCode, err)
		}
		if !fin || op != OpcodeClose || len(payload) < 2 {
			t.Fatalf("code=%d: server close frame fin=%v op=%d payload=%x, want close with 1002", badCode, fin, op, payload)
		}
		if gotCode := binary.BigEndian.Uint16(payload[:2]); gotCode != CloseProtocolError {
			t.Fatalf("code=%d: server close code = %d, want %d", badCode, gotCode, CloseProtocolError)
		}
		readErr := <-errCh
		if !errors.Is(readErr, ErrProtocol) {
			t.Fatalf("code=%d: ReadMessage err = %v, want ErrProtocol", badCode, readErr)
		}
	}
}

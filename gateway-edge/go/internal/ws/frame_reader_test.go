package ws

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"
)

type scriptedConn struct {
	net.Conn
	in     *bytes.Reader
	out    bytes.Buffer
	closed bool
}

func (c *scriptedConn) Read(p []byte) (int, error)       { return c.in.Read(p) }
func (c *scriptedConn) Write(p []byte) (int, error)      { return c.out.Write(p) }
func (c *scriptedConn) SetWriteDeadline(time.Time) error { return nil }
func (c *scriptedConn) Close() error                     { c.closed = true; return nil }

var testMask = [4]byte{0x11, 0x22, 0x44, 0x88}

func masked(header []byte, payload []byte) []byte {
	wire := slices.Clone(header)
	wire[1] |= 0x80
	wire = append(wire, testMask[:]...)
	for i, b := range payload {
		wire = append(wire, b^testMask[i%4])
	}
	return wire
}

func TestFrameLengthEncodings(t *testing.T) {
	for _, tc := range []struct {
		size   int
		header []byte
	}{
		{0, []byte{0x82, 0}},
		{1, []byte{0x82, 1}},
		{125, []byte{0x82, 125}},
		{126, []byte{0x82, 126, 0x00, 0x7e}},
		{65535, []byte{0x82, 126, 0xff, 0xff}},
		{65536, []byte{0x82, 127, 0, 0, 0, 0, 0, 1, 0, 0}},
	} {
		payload := make([]byte, tc.size)
		for i := range payload {
			payload[i] = byte(i % 251)
		}
		bare := append(slices.Clone(tc.header), payload...)
		for _, side := range []struct {
			name     string
			isServer bool
			wire     []byte
			next     []byte
		}{
			{"masked, read by the server", true, masked(tc.header, payload), masked([]byte{0x81, 4}, []byte("next"))},
			{"unmasked, read by the client", false, bare, []byte("\x81\x04next")},
		} {
			t.Run(fmt.Sprintf("%d %s", tc.size, side.name), func(t *testing.T) {
				c := NewConn(&scriptedConn{in: bytes.NewReader(append(side.wire, side.next...))}, side.isServer, 65536)
				if op, got, err := c.ReadMessage(); err != nil || op != OpcodeBinary || !bytes.Equal(got, payload) {
					t.Fatalf("op %d, %d bytes, %v", op, len(got), err)
				}
				if op, got, err := c.ReadMessage(); err != nil || op != OpcodeText || string(got) != "next" {
					t.Fatalf("following frame: op %d, %q, %v", op, got, err)
				}
			})
		}
		t.Run(fmt.Sprintf("%d written by the server", tc.size), func(t *testing.T) {
			conn := &scriptedConn{}
			if err := NewConn(conn, true, 0).WriteBinary(payload); err != nil || !bytes.Equal(conn.out.Bytes(), bare) {
				t.Fatalf("wrote %d bytes, want %d: %v", conn.out.Len(), len(bare), err)
			}
		})
	}
}

func TestFrameSequences(t *testing.T) {
	const limit = 8
	frame := func(first byte, payload string) []byte {
		return masked([]byte{first, byte(len(payload))}, []byte(payload))
	}
	closing := func(code uint16, reason string) string {
		return string([]byte{0x88, byte(2 + len(reason)), byte(code >> 8), byte(code)}) + reason
	}
	const (
		text, textStart         = 0x81, 0x01
		binary, binaryStart     = 0x82, 0x02
		more, last              = 0x00, 0x80
		ping, pong, pingPartial = 0x89, 0x8a, 0x09
	)
	for _, tc := range []struct {
		name   string
		frames [][]byte
		op     Opcode
		want   string
		err    error
		reply  string
	}{
		{name: "two fragments", frames: [][]byte{frame(textStart, "ab"), frame(last, "cd")}, op: OpcodeText, want: "abcd"},
		{name: "many fragments keep the first opcode", frames: [][]byte{frame(binaryStart, "a"), frame(more, ""), frame(more, "b"), frame(last, "c")}, op: OpcodeBinary, want: "abc"},
		{name: "fragments up to the limit", frames: [][]byte{frame(textStart, "1234"), frame(last, "5678")}, op: OpcodeText, want: "12345678"},
		{name: "control frames between fragments", frames: [][]byte{frame(textStart, "ab"), frame(ping, "hi"), frame(pong, "x"), frame(last, "cd")}, op: OpcodeText, want: "abcd", reply: "\x8a\x02hi"},
		{name: "single frame at the limit", frames: [][]byte{frame(binary, "12345678")}, op: OpcodeBinary, want: "12345678"},
		{name: "single frame over the limit", frames: [][]byte{frame(binary, "123456789")}, err: ErrMessageTooBig, reply: closing(1009, "message too large")},
		{name: "fragments over the limit", frames: [][]byte{frame(textStart, "1234"), frame(more, "5678"), frame(last, "9")}, err: ErrMessageTooBig, reply: closing(1009, "message too large")},
		{name: "length no message can have", frames: [][]byte{{binary, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}}, err: ErrMessageTooBig, reply: closing(1009, "message too large")},
		{name: "continuation without a start", frames: [][]byte{frame(last, "ab")}, err: ErrProtocol, reply: closing(1002, "unexpected continuation")},
		{name: "new message inside a fragmented one", frames: [][]byte{frame(textStart, "ab"), frame(text, "cd")}, err: ErrProtocol, reply: closing(1002, "expected continuation")},
		{name: "unknown data opcode", frames: [][]byte{frame(0x83, "ab")}, err: ErrProtocol, reply: closing(1002, "unknown opcode")},
		{name: "unknown control opcode", frames: [][]byte{frame(0x8b, "ab")}, err: ErrProtocol, reply: closing(1002, "unknown opcode")},
		{name: "fragmented ping", frames: [][]byte{frame(pingPartial, "ab")}, err: ErrProtocol, reply: closing(1002, "protocol error")},
		{name: "ping longer than 125 bytes", frames: [][]byte{masked([]byte{ping, 126, 0, 126}, make([]byte, 126))}, err: ErrProtocol, reply: closing(1002, "protocol error")},
		{name: "reserved bit", frames: [][]byte{frame(text|0x40, "ab")}, err: ErrProtocol, reply: closing(1002, "protocol error")},
		{name: "unmasked frame from a client", frames: [][]byte{[]byte("\x81\x02ab")}, err: ErrProtocol, reply: closing(1002, "protocol error")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := &scriptedConn{in: bytes.NewReader(slices.Concat(tc.frames...))}
			op, got, err := NewConn(conn, true, limit).ReadMessage()
			if !errors.Is(err, tc.err) || op != tc.op || string(got) != tc.want {
				t.Fatalf("op %d, %q, %v; want op %d, %q, %v", op, got, err, tc.op, tc.want, tc.err)
			}
			if conn.out.String() != tc.reply || conn.closed != strings.HasPrefix(tc.reply, "\x88") {
				t.Fatalf("replied %q, want %q; closed %v", conn.out.String(), tc.reply, conn.closed)
			}
		})
	}
	t.Run("masked frame from a server", func(t *testing.T) {
		conn := &scriptedConn{in: bytes.NewReader(frame(text, "ab"))}
		if _, got, err := NewConn(conn, false, limit).ReadMessage(); !errors.Is(err, ErrProtocol) {
			t.Fatalf("read %q, %v", got, err)
		}
	})
}

func TestTruncatedFrameNeverYieldsAMessage(t *testing.T) {
	whole := append(masked([]byte{0x01, 2}, []byte("ab")), masked([]byte{0x80, 126, 0, 126}, make([]byte, 126))...)
	for size := range len(whole) {
		op, got, err := NewConn(&scriptedConn{in: bytes.NewReader(whole[:size])}, true, 0).ReadMessage()
		if (err != io.EOF && err != io.ErrUnexpectedEOF) || op != 0 || got != nil {
			t.Fatalf("cut at %d of %d: op %d, %d bytes, %v", size, len(whole), op, len(got), err)
		}
	}
	if _, got, err := NewConn(&scriptedConn{in: bytes.NewReader(whole)}, true, 0).ReadMessage(); err != nil || len(got) != 128 {
		t.Fatalf("whole message: %d bytes, %v", len(got), err)
	}
}

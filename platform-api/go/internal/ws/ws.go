package ws

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	OpContinuation byte = 0x0
	OpText         byte = 0x1
	OpBinary       byte = 0x2
	OpClose        byte = 0x8
	OpPing         byte = 0x9
	OpPong         byte = 0xA

	wsAcceptGUID        = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	DefaultMaxPayload   = int64(1024 * 1024)
	maxControlPayload   = 125
	defaultWriteTimeout = 15 * time.Second
	closeWriteTimeout   = 2 * time.Second
)

type CloseError struct {
	Code   int
	Reason string
}

func (e *CloseError) Error() string {
	if e.Reason == "" {
		return fmt.Sprintf("websocket closed (%d)", e.Code)
	}
	return fmt.Sprintf("websocket closed (%d): %s", e.Code, e.Reason)
}

type Conn struct {
	raw                 net.Conn
	br                  *bufio.Reader
	bw                  *bufio.Writer
	isServer            bool
	maxPayload          int64
	writeMu             sync.Mutex
	deadlineMu          sync.Mutex
	userWriteDeadline   time.Time
	activeFrameDeadline time.Time
	closing             bool
	closeDeadline       time.Time
	closed              atomic.Bool
	onPing              func()
	onPong              func()
}

func NewConn(raw net.Conn, isServer bool, maxPayload int64) *Conn {
	if maxPayload <= 0 {
		maxPayload = DefaultMaxPayload
	}
	return &Conn{
		raw:        raw,
		br:         bufio.NewReaderSize(raw, 8192),
		bw:         bufio.NewWriterSize(raw, 8192),
		isServer:   isServer,
		maxPayload: maxPayload,
	}
}

func (c *Conn) SetOnPing(fn func()) {
	c.onPing = fn
}

func (c *Conn) SetOnPong(fn func()) {
	c.onPong = fn
}

func (c *Conn) SetReadDeadline(t time.Time) error {
	return c.raw.SetReadDeadline(t)
}

func earlierDeadline(a, b time.Time) time.Time {
	if a.IsZero() {
		return b
	}
	if b.IsZero() {
		return a
	}
	if a.Before(b) {
		return a
	}
	return b
}

func (c *Conn) applyEffectiveWriteDeadlineLocked() error {
	d := earlierDeadline(c.userWriteDeadline, c.activeFrameDeadline)
	d = earlierDeadline(d, c.closeDeadline)
	return c.raw.SetWriteDeadline(d)
}

func (c *Conn) SetWriteDeadline(t time.Time) error {
	c.deadlineMu.Lock()
	c.userWriteDeadline = t
	err := c.applyEffectiveWriteDeadlineLocked()
	c.deadlineMu.Unlock()
	return err
}

func (c *Conn) IsClosed() bool {
	return c.closed.Load()
}

func AcceptKey(key string) string {
	sum := sha1.Sum([]byte(key + wsAcceptGUID))
	return base64.StdEncoding.EncodeToString(sum[:])
}

func headerContainsToken(h http.Header, name, token string) bool {
	for _, val := range h.Values(name) {
		for _, part := range strings.Split(val, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

func Upgrade(w http.ResponseWriter, r *http.Request, maxPayload int64) (*Conn, error) {
	if r.Method != http.MethodGet {
		return nil, errors.New("websocket upgrade requires GET")
	}
	if !headerContainsToken(r.Header, "Connection", "upgrade") || !strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") {
		return nil, errors.New("missing websocket upgrade headers")
	}
	if strings.TrimSpace(r.Header.Get("Sec-WebSocket-Version")) != "13" {
		return nil, errors.New("unsupported websocket version")
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		return nil, errors.New("missing Sec-WebSocket-Key")
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		return nil, errors.New("response writer does not support hijacking")
	}
	nc, rw, err := hijacker.Hijack()
	if err != nil {
		return nil, err
	}
	accept := AcceptKey(key)
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
	if _, err := rw.WriteString(resp); err != nil {
		_ = nc.Close()
		return nil, err
	}
	if err := rw.Flush(); err != nil {
		_ = nc.Close()
		return nil, err
	}
	if maxPayload <= 0 {
		maxPayload = DefaultMaxPayload
	}
	return &Conn{
		raw:        nc,
		br:         rw.Reader,
		bw:         rw.Writer,
		isServer:   true,
		maxPayload: maxPayload,
	}, nil
}

func RejectHTTP(w http.ResponseWriter, status int, text string) {
	w.Header().Set("Connection", "close")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, text)
}

type DialOptions struct {
	Headers    http.Header
	Dial       func(ctx context.Context, network, addr string) (net.Conn, error)
	TLSConfig  *tls.Config
	MaxPayload int64
}

func Dial(ctx context.Context, rawURL string, opts DialOptions) (*Conn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	var isTLS bool
	switch strings.ToLower(u.Scheme) {
	case "wss", "https":
		isTLS = true
	case "ws", "http":
		isTLS = false
	default:
		return nil, fmt.Errorf("unsupported websocket scheme %q", u.Scheme)
	}
	host := u.Host
	if !strings.Contains(host, ":") {
		if isTLS {
			host += ":443"
		} else {
			host += ":80"
		}
	}
	dialFn := opts.Dial
	if dialFn == nil {
		var d net.Dialer
		dialFn = d.DialContext
	}
	nc, err := dialFn(ctx, "tcp", host)
	if err != nil {
		return nil, err
	}
	if isTLS {
		tlsCfg := opts.TLSConfig
		if tlsCfg == nil {
			tlsCfg = &tls.Config{MinVersion: tls.VersionTLS12}
		} else {
			tlsCfg = tlsCfg.Clone()
		}
		if tlsCfg.ServerName == "" {
			tlsCfg.ServerName = u.Hostname()
		}
		if tlsCfg.RootCAs == nil {
			if tr, ok := http.DefaultTransport.(*http.Transport); ok && tr.TLSClientConfig != nil && tr.TLSClientConfig.RootCAs != nil {
				tlsCfg.RootCAs = tr.TLSClientConfig.RootCAs
			}
		}
		tlsConn := tls.Client(nc, tlsCfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = nc.Close()
			return nil, err
		}
		nc = tlsConn
	}

	if deadline, ok := ctx.Deadline(); ok {
		_ = nc.SetDeadline(deadline)
		defer func() { _ = nc.SetDeadline(time.Time{}) }()
	}

	var keyRaw [16]byte
	if _, err := rand.Read(keyRaw[:]); err != nil {
		_ = nc.Close()
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(keyRaw[:])
	path := u.RequestURI()
	if path == "" {
		path = "/"
	}

	var reqBuf bytes.Buffer
	fmt.Fprintf(&reqBuf, "GET %s HTTP/1.1\r\n", path)
	fmt.Fprintf(&reqBuf, "Host: %s\r\n", u.Host)
	reqBuf.WriteString("Upgrade: websocket\r\n")
	reqBuf.WriteString("Connection: Upgrade\r\n")
	fmt.Fprintf(&reqBuf, "Sec-WebSocket-Key: %s\r\n", key)
	reqBuf.WriteString("Sec-WebSocket-Version: 13\r\n")
	for k, vals := range opts.Headers {
		if strings.ContainsAny(k, "\r\n") {
			_ = nc.Close()
			return nil, errors.New("websocket handshake invalid header name")
		}
		lower := strings.ToLower(k)
		if lower == "host" || lower == "upgrade" || lower == "connection" || lower == "sec-websocket-key" || lower == "sec-websocket-version" {
			continue
		}
		for _, v := range vals {
			if strings.ContainsAny(v, "\r\n") {
				_ = nc.Close()
				return nil, errors.New("websocket handshake invalid header value")
			}
			fmt.Fprintf(&reqBuf, "%s: %s\r\n", k, v)
		}
	}
	reqBuf.WriteString("\r\n")

	if _, err := nc.Write(reqBuf.Bytes()); err != nil {
		_ = nc.Close()
		return nil, err
	}

	br := bufio.NewReaderSize(nc, 8192)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = nc.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = resp.Body.Close()
		_ = nc.Close()
		return nil, fmt.Errorf("websocket handshake failed: HTTP %d", resp.StatusCode)
	}
	if resp.Header.Get("Sec-WebSocket-Accept") != AcceptKey(key) {
		_ = resp.Body.Close()
		_ = nc.Close()
		return nil, errors.New("websocket handshake invalid Sec-WebSocket-Accept")
	}
	maxPayload := opts.MaxPayload
	if maxPayload <= 0 {
		maxPayload = DefaultMaxPayload
	}
	return &Conn{
		raw:        nc,
		br:         br,
		bw:         bufio.NewWriterSize(nc, 8192),
		isServer:   false,
		maxPayload: maxPayload,
	}, nil
}

func (c *Conn) readFrame() (fin bool, opcode byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
		return false, 0, nil, err
	}
	fin = (hdr[0] & 0x80) != 0
	if (hdr[0] & 0x70) != 0 {
		return false, 0, nil, &CloseError{Code: 1002, Reason: "reserved bits set"}
	}
	opcode = hdr[0] & 0x0F
	masked := (hdr[1] & 0x80) != 0
	if c.isServer && !masked {
		return false, 0, nil, &CloseError{Code: 1002, Reason: "client frame must be masked"}
	}
	if !c.isServer && masked {
		return false, 0, nil, &CloseError{Code: 1002, Reason: "server frame must not be masked"}
	}

	length := int64(hdr[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = int64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		uLen := binary.BigEndian.Uint64(ext[:])
		if uLen > uint64(1<<62) {
			return false, 0, nil, &CloseError{Code: 1009, Reason: "frame too large"}
		}
		length = int64(uLen)
	}

	if opcode >= 0x8 {
		if !fin || length > maxControlPayload {
			return false, 0, nil, &CloseError{Code: 1002, Reason: "invalid control frame"}
		}
	} else if c.maxPayload > 0 && length > c.maxPayload {
		return false, 0, nil, &CloseError{Code: 1009, Reason: "payload too large"}
	}

	var maskKey [4]byte
	if masked {
		if _, err := io.ReadFull(c.br, maskKey[:]); err != nil {
			return false, 0, nil, err
		}
	}

	if length > 0 {
		payload = make([]byte, length)
		if _, err := io.ReadFull(c.br, payload); err != nil {
			return false, 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= maskKey[i%4]
			}
		}
	}
	return fin, opcode, payload, nil
}

func (c *Conn) ReadMessage() (byte, []byte, error) {
	var msgOpcode byte
	var msgBuf []byte
	inFrag := false

	for {
		fin, opcode, payload, err := c.readFrame()
		if err != nil {
			if ce, ok := err.(*CloseError); ok {
				_ = c.WriteClose(ce.Code, ce.Reason)
			}
			return 0, nil, err
		}

		switch opcode {
		case OpPing:
			if c.onPing != nil {
				c.onPing()
			}
			_ = c.writeFrame(OpPong, payload)
			continue
		case OpPong:
			if c.onPong != nil {
				c.onPong()
			}
			continue
		case OpClose:
			code := 1000
			reason := ""
			if len(payload) >= 2 {
				code = int(binary.BigEndian.Uint16(payload[:2]))
				if len(payload) > 2 {
					reason = string(payload[2:])
				}
			}
			if !c.closed.Swap(true) {
				_ = c.writeCloseFrame(code, reason)
				_ = c.raw.Close()
			}
			return 0, nil, &CloseError{Code: code, Reason: reason}
		case OpText, OpBinary:
			if inFrag {
				_ = c.WriteClose(1002, "unexpected data frame during fragmentation")
				return 0, nil, &CloseError{Code: 1002, Reason: "unexpected data frame during fragmentation"}
			}
			if fin {
				return opcode, payload, nil
			}
			msgOpcode = opcode
			msgBuf = append(msgBuf[:0], payload...)
			inFrag = true
		case OpContinuation:
			if !inFrag {
				_ = c.WriteClose(1002, "unexpected continuation frame")
				return 0, nil, &CloseError{Code: 1002, Reason: "unexpected continuation frame"}
			}
			if c.maxPayload > 0 && int64(len(msgBuf))+int64(len(payload)) > c.maxPayload {
				_ = c.WriteClose(1009, "payload too large")
				return 0, nil, &CloseError{Code: 1009, Reason: "payload too large"}
			}
			msgBuf = append(msgBuf, payload...)
			if fin {
				return msgOpcode, msgBuf, nil
			}
		default:
			_ = c.WriteClose(1002, "unsupported opcode")
			return 0, nil, &CloseError{Code: 1002, Reason: "unsupported opcode"}
		}
	}
}

func (c *Conn) writeFrame(opcode byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed.Load() {
		return net.ErrClosed
	}
	c.deadlineMu.Lock()
	if c.closing {
		c.deadlineMu.Unlock()
		return net.ErrClosed
	}
	c.activeFrameDeadline = time.Now().Add(defaultWriteTimeout)
	_ = c.applyEffectiveWriteDeadlineLocked()
	c.deadlineMu.Unlock()

	err := c.writeFrameLocked(opcode, payload)

	c.deadlineMu.Lock()
	c.activeFrameDeadline = time.Time{}
	_ = c.applyEffectiveWriteDeadlineLocked()
	c.deadlineMu.Unlock()
	return err
}

func (c *Conn) writeFrameLocked(opcode byte, payload []byte) error {
	var hdr [14]byte
	hdr[0] = 0x80 | (opcode & 0x0F)
	n := len(payload)
	idx := 2
	maskBit := byte(0)
	if !c.isServer {
		maskBit = 0x80
	}
	switch {
	case n < 126:
		hdr[1] = maskBit | byte(n)
	case n <= 65535:
		hdr[1] = maskBit | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		idx = 4
	default:
		hdr[1] = maskBit | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		idx = 10
	}

	var maskKey [4]byte
	if !c.isServer {
		if _, err := rand.Read(maskKey[:]); err != nil {
			return err
		}
		copy(hdr[idx:idx+4], maskKey[:])
		idx += 4
	}

	if _, err := c.bw.Write(hdr[:idx]); err != nil {
		return err
	}
	if n > 0 {
		if !c.isServer {
			masked := make([]byte, n)
			for i, b := range payload {
				masked[i] = b ^ maskKey[i%4]
			}
			if _, err := c.bw.Write(masked); err != nil {
				return err
			}
		} else {
			if _, err := c.bw.Write(payload); err != nil {
				return err
			}
		}
	}
	return c.bw.Flush()
}

func (c *Conn) WriteText(payload []byte) error {
	return c.writeFrame(OpText, payload)
}

func (c *Conn) WriteBinary(payload []byte) error {
	return c.writeFrame(OpBinary, payload)
}

func (c *Conn) WritePing(payload []byte) error {
	if len(payload) > maxControlPayload {
		payload = payload[:maxControlPayload]
	}
	return c.writeFrame(OpPing, payload)
}

func (c *Conn) writeCloseFrame(code int, reason string) error {
	// Record closing state and shorten the write deadline under deadlineMu
	// before acquiring writeMu so a stalled or racing writer cannot extend the
	// deadline past shutdown or deadlock close, while never extending a shorter
	// caller-configured userWriteDeadline.
	c.deadlineMu.Lock()
	c.closing = true
	c.closeDeadline = time.Now().Add(closeWriteTimeout)
	_ = c.applyEffectiveWriteDeadlineLocked()
	c.deadlineMu.Unlock()

	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	c.deadlineMu.Lock()
	c.closeDeadline = time.Now().Add(closeWriteTimeout)
	_ = c.applyEffectiveWriteDeadlineLocked()
	c.deadlineMu.Unlock()
	if len(reason) > maxControlPayload-2 {
		cut := maxControlPayload - 2
		for !utf8.RuneStart(reason[cut]) {
			cut--
		}
		reason = reason[:cut]
	}
	buf := make([]byte, 2, maxControlPayload)
	binary.BigEndian.PutUint16(buf, uint16(code))
	buf = append(buf, reason...)
	return c.writeFrameLocked(OpClose, buf)
}

func (c *Conn) WriteClose(code int, reason string) error {
	if c.closed.Swap(true) {
		return nil
	}
	err := c.writeCloseFrame(code, reason)
	_ = c.raw.Close()
	return err
}

func (c *Conn) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	return c.raw.Close()
}

package ws

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type Opcode byte

const (
	OpcodeContinuation Opcode = 0x0
	OpcodeText         Opcode = 0x1
	OpcodeBinary       Opcode = 0x2
	OpcodeClose        Opcode = 0x8
	OpcodePing         Opcode = 0x9
	OpcodePong         Opcode = 0xA
)

const (
	CloseNormalClosure     uint16 = 1000
	CloseGoingAway         uint16 = 1001
	CloseProtocolError     uint16 = 1002
	CloseUnsupportedData   uint16 = 1003
	CloseNoStatusReceived  uint16 = 1005
	CloseAbnormalClosure   uint16 = 1006
	ClosePolicyViolation   uint16 = 1008
	CloseMessageTooBig     uint16 = 1009
	CloseInternalServerErr uint16 = 1011
	CloseTryAgainLater     uint16 = 1013
	DefaultMaxPayloadBytes int64  = 1 << 20
	wsGUID                        = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
)

var (
	ErrClosed         = errors.New("websocket closed")
	ErrMessageTooBig  = errors.New("websocket message too big")
	ErrProtocol       = errors.New("websocket protocol error")
	ErrInvalidUpgrade = errors.New("invalid websocket upgrade request")
)

type CloseError struct {
	Code   uint16
	Reason string
}

func (e *CloseError) Error() string {
	if e.Reason == "" {
		return fmt.Sprintf("websocket closed (%d)", e.Code)
	}
	return fmt.Sprintf("websocket closed (%d): %s", e.Code, e.Reason)
}

type Conn struct {
	conn       net.Conn
	br         *bufio.Reader
	bw         *bufio.Writer
	isServer   bool
	maxPayload int64
	writeMu    sync.Mutex
	closeMu    sync.Mutex
	closed     bool
	closeSent  bool
	onClose    func(code uint16, reason string)
	closeHooks []func(code uint16, reason string)
	closeCode  uint16
	closeMsg   string
}

func newConn(c net.Conn, br *bufio.Reader, bw *bufio.Writer, isServer bool, maxPayload int64) *Conn {
	if maxPayload <= 0 {
		maxPayload = DefaultMaxPayloadBytes
	}
	if br == nil {
		br = bufio.NewReader(c)
	}
	if bw == nil {
		bw = bufio.NewWriter(c)
	}
	return &Conn{
		conn:       c,
		br:         br,
		bw:         bw,
		isServer:   isServer,
		maxPayload: maxPayload,
	}
}

func NewConn(c net.Conn, isServer bool, maxPayload int64) *Conn {
	return newConn(c, nil, nil, isServer, maxPayload)
}

func (c *Conn) SetMaxPayload(max int64) {
	if max > 0 {
		c.maxPayload = max
	}
}

func (c *Conn) NetConn() net.Conn {
	return c.conn
}

func (c *Conn) SetReadDeadline(t time.Time) error {
	return c.conn.SetReadDeadline(t)
}

func (c *Conn) SetWriteDeadline(t time.Time) error {
	return c.conn.SetWriteDeadline(t)
}

func (c *Conn) IsClosed() bool {
	c.closeMu.Lock()
	defer c.closeMu.Unlock()
	return c.closed
}

func (c *Conn) OnClose(fn func(code uint16, reason string)) {
	c.closeMu.Lock()
	c.onClose = fn
	c.closeMu.Unlock()
}

func (c *Conn) addCloseHook(fn func(code uint16, reason string)) bool {
	c.closeMu.Lock()
	if c.closed {
		c.closeMu.Unlock()
		return false
	}
	c.closeHooks = append(c.closeHooks, fn)
	c.closeMu.Unlock()
	return true
}

func (c *Conn) AddCloseHook(fn func()) {
	if fn == nil {
		return
	}
	if !c.addCloseHook(func(uint16, string) { fn() }) {
		fn()
	}
}

func ComputeAcceptKey(key string) string {
	h := sha1.New()
	_, _ = io.WriteString(h, key)
	_, _ = io.WriteString(h, wsGUID)
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

type AcceptOptions struct {
	MaxPayloadBytes int64
	Subprotocol     string
}

func headerContainsToken(header http.Header, name, token string) bool {
	for _, v := range header.Values(name) {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

func ValidateUpgradeRequest(r *http.Request) (string, error) {
	if r.Method != http.MethodGet {
		return "", ErrInvalidUpgrade
	}
	if !headerContainsToken(r.Header, "Connection", "upgrade") {
		return "", ErrInvalidUpgrade
	}
	if !strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") {
		return "", ErrInvalidUpgrade
	}
	if strings.TrimSpace(r.Header.Get("Sec-WebSocket-Version")) != "13" {
		return "", ErrInvalidUpgrade
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	decoded, err := base64.StdEncoding.DecodeString(key)
	if err != nil || len(decoded) != 16 {
		return "", ErrInvalidUpgrade
	}
	return key, nil
}

func Accept(w http.ResponseWriter, r *http.Request, opts AcceptOptions) (*Conn, error) {
	key, err := ValidateUpgradeRequest(r)
	if err != nil {
		return nil, err
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, errors.New("response writer does not support hijacking")
	}
	netConn, rw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	acceptKey := ComputeAcceptKey(key)
	var resp strings.Builder
	resp.WriteString("HTTP/1.1 101 Switching Protocols\r\n")
	resp.WriteString("Upgrade: websocket\r\n")
	resp.WriteString("Connection: Upgrade\r\n")
	resp.WriteString("Sec-WebSocket-Accept: ")
	resp.WriteString(acceptKey)
	resp.WriteString("\r\n")
	if opts.Subprotocol != "" {
		resp.WriteString("Sec-WebSocket-Protocol: ")
		resp.WriteString(opts.Subprotocol)
		resp.WriteString("\r\n")
	}
	resp.WriteString("\r\n")
	if _, err := rw.WriteString(resp.String()); err != nil {
		_ = netConn.Close()
		return nil, err
	}
	if err := rw.Flush(); err != nil {
		_ = netConn.Close()
		return nil, err
	}
	return newConn(netConn, rw.Reader, rw.Writer, true, opts.MaxPayloadBytes), nil
}

type DialOptions struct {
	Headers          http.Header
	MaxPayloadBytes  int64
	HandshakeTimeout time.Duration
	DialContext      func(ctx context.Context, network, addr string) (net.Conn, error)
	TLSConfig        *tls.Config
}

func Dial(ctx context.Context, rawURL string, opts DialOptions) (*Conn, *http.Response, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, nil, err
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "ws" && scheme != "wss" {
		return nil, nil, fmt.Errorf("unsupported websocket scheme %q", u.Scheme)
	}
	host := u.Host
	if !strings.Contains(host, ":") {
		if scheme == "wss" {
			host += ":443"
		} else {
			host += ":80"
		}
	}
	dialCtx := ctx
	if opts.HandshakeTimeout > 0 {
		var cancel context.CancelFunc
		dialCtx, cancel = context.WithTimeout(ctx, opts.HandshakeTimeout)
		defer cancel()
	}
	dialer := opts.DialContext
	if dialer == nil {
		var nd net.Dialer
		dialer = nd.DialContext
	}
	netConn, err := dialer(dialCtx, "tcp", host)
	if err != nil {
		return nil, nil, err
	}
	if scheme == "wss" {
		cfg := opts.TLSConfig
		if cfg == nil {
			cfg = &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12}
		} else {
			cfg = cfg.Clone()
			if cfg.ServerName == "" {
				cfg.ServerName = u.Hostname()
			}
		}
		tlsConn := tls.Client(netConn, cfg)
		if err := tlsConn.HandshakeContext(dialCtx); err != nil {
			_ = netConn.Close()
			return nil, nil, err
		}
		netConn = tlsConn
	}
	if deadline, ok := dialCtx.Deadline(); ok {
		_ = netConn.SetDeadline(deadline)
	}
	var keyBytes [16]byte
	if _, err := rand.Read(keyBytes[:]); err != nil {
		_ = netConn.Close()
		return nil, nil, err
	}
	wsKey := base64.StdEncoding.EncodeToString(keyBytes[:])
	reqPath := u.RequestURI()
	if reqPath == "" {
		reqPath = "/"
	}
	var reqBuf bytes.Buffer
	fmt.Fprintf(&reqBuf, "GET %s HTTP/1.1\r\n", reqPath)
	fmt.Fprintf(&reqBuf, "Host: %s\r\n", u.Host)
	reqBuf.WriteString("Upgrade: websocket\r\n")
	reqBuf.WriteString("Connection: Upgrade\r\n")
	fmt.Fprintf(&reqBuf, "Sec-WebSocket-Key: %s\r\n", wsKey)
	reqBuf.WriteString("Sec-WebSocket-Version: 13\r\n")
	for k, vals := range opts.Headers {
		lower := strings.ToLower(k)
		if lower == "host" || lower == "upgrade" || lower == "connection" || lower == "sec-websocket-key" || lower == "sec-websocket-version" {
			continue
		}
		for _, v := range vals {
			fmt.Fprintf(&reqBuf, "%s: %s\r\n", k, v)
		}
	}
	reqBuf.WriteString("\r\n")
	if _, err := netConn.Write(reqBuf.Bytes()); err != nil {
		_ = netConn.Close()
		return nil, nil, err
	}
	br := bufio.NewReader(netConn)
	dummyReq := &http.Request{Method: http.MethodGet, URL: u}
	resp, err := http.ReadResponse(br, dummyReq)
	if err != nil {
		_ = netConn.Close()
		return nil, nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = netConn.Close()
		return nil, resp, fmt.Errorf("unexpected websocket handshake status %d", resp.StatusCode)
	}
	expectedAccept := ComputeAcceptKey(wsKey)
	gotAccept := strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Accept"))
	if subtle.ConstantTimeCompare([]byte(gotAccept), []byte(expectedAccept)) != 1 {
		_ = netConn.Close()
		return nil, resp, fmt.Errorf("invalid Sec-WebSocket-Accept")
	}
	_ = netConn.SetDeadline(time.Time{})
	return newConn(netConn, br, nil, false, opts.MaxPayloadBytes), resp, nil
}

func (c *Conn) writeFrame(opcode Opcode, fin bool, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.IsClosed() {
		return ErrClosed
	}
	var hdr [14]byte
	b0 := byte(opcode & 0x0f)
	if fin {
		b0 |= 0x80
	}
	hdr[0] = b0
	n := len(payload)
	idx := 2
	var b1 byte
	if !c.isServer {
		b1 = 0x80
	}
	switch {
	case n < 126:
		b1 |= byte(n)
		hdr[1] = b1
	case n <= 65535:
		b1 |= 126
		hdr[1] = b1
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		idx = 4
	default:
		b1 |= 127
		hdr[1] = b1
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		idx = 10
	}
	var mask [4]byte
	if !c.isServer {
		if _, err := rand.Read(mask[:]); err != nil {
			return err
		}
		copy(hdr[idx:idx+4], mask[:])
		idx += 4
	}
	if _, err := c.bw.Write(append(c.bw.AvailableBuffer(), hdr[:idx]...)); err != nil {
		return err
	}
	if n > 0 {
		if c.isServer {
			if _, err := c.bw.Write(payload); err != nil {
				return err
			}
		} else {
			if err := c.writeMasked(payload, mask); err != nil {
				return err
			}
		}
	}
	return c.bw.Flush()
}

func (c *Conn) writeMasked(payload []byte, mask [4]byte) error {
	masked := c.bw.AvailableBuffer()
	if cap(masked) < len(payload) {
		masked = make([]byte, len(payload))
	}
	masked = masked[:len(payload)]
	for i, b := range payload {
		masked[i] = b ^ mask[i&3]
	}
	_, err := c.bw.Write(masked)
	return err
}

func (c *Conn) WriteMessage(op Opcode, data []byte) error {
	return c.writeFrame(op, true, data)
}

func (c *Conn) WriteText(text string) error {
	return c.writeFrame(OpcodeText, true, []byte(text))
}

func (c *Conn) WriteBinary(data []byte) error {
	return c.writeFrame(OpcodeBinary, true, data)
}

func (c *Conn) WritePing(data []byte) error {
	if len(data) > 125 {
		data = data[:125]
	}
	return c.writeFrame(OpcodePing, true, data)
}

func (c *Conn) WritePong(data []byte) error {
	if len(data) > 125 {
		data = data[:125]
	}
	return c.writeFrame(OpcodePong, true, data)
}

func isReservedWireCloseCode(code uint16) bool {
	return code < 1000 ||
		code == 1004 ||
		code == CloseNoStatusReceived ||
		code == CloseAbnormalClosure ||
		code == 1015 ||
		(code >= 1016 && code <= 2999) ||
		code >= 5000
}

func (c *Conn) WriteClose(code uint16, reason string) error {
	c.closeMu.Lock()
	alreadySent := c.closeSent
	c.closeSent = true
	c.closeMu.Unlock()
	if alreadySent {
		return nil
	}
	var buf []byte
	if code != 0 && !isReservedWireCloseCode(code) {
		if len(reason) > 123 {
			cut := 123
			for !utf8.RuneStart(reason[cut]) {
				cut--
			}
			reason = reason[:cut]
		}
		buf = make([]byte, 2+len(reason))
		binary.BigEndian.PutUint16(buf[:2], code)
		copy(buf[2:], reason)
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
	err := c.writeFrame(OpcodeClose, true, buf)
	c.markClosed(code, reason)
	_ = c.conn.Close()
	return err
}

func (c *Conn) Close() error {
	return c.WriteClose(CloseNormalClosure, "")
}

func (c *Conn) Terminate() {
	c.markClosed(CloseAbnormalClosure, "")
	_ = c.conn.Close()
}

func (c *Conn) markClosed(code uint16, reason string) {
	c.closeMu.Lock()
	if c.closed {
		c.closeMu.Unlock()
		return
	}
	c.closed = true
	c.closeCode = code
	c.closeMsg = reason
	fn := c.onClose
	hooks := c.closeHooks
	c.closeHooks = nil
	c.closeMu.Unlock()
	if fn != nil {
		fn(code, reason)
	}
	for _, hook := range hooks {
		if hook != nil {
			hook(code, reason)
		}
	}
}

func (c *Conn) readRawFrame() (fin bool, op Opcode, payload []byte, err error) {
	var hdr [2]byte
	if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
		return false, 0, nil, err
	}
	fin = (hdr[0] & 0x80) != 0
	rsv := hdr[0] & 0x70
	if rsv != 0 {
		return false, 0, nil, ErrProtocol
	}
	op = Opcode(hdr[0] & 0x0f)
	masked := (hdr[1] & 0x80) != 0
	if c.isServer && !masked {
		return false, 0, nil, ErrProtocol
	}
	if !c.isServer && masked {
		return false, 0, nil, ErrProtocol
	}
	plen := int64(hdr[1] & 0x7f)
	switch plen {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		plen = int64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		u := binary.BigEndian.Uint64(ext[:])
		if u > uint64(1<<62) {
			return false, 0, nil, ErrMessageTooBig
		}
		plen = int64(u)
	}
	if op >= 0x8 && (!fin || plen > 125) {
		return false, 0, nil, ErrProtocol
	}
	if plen > c.maxPayload {
		return false, 0, nil, ErrMessageTooBig
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(c.br, mask[:]); err != nil {
			return false, 0, nil, err
		}
	}
	if plen > 0 {
		payload = make([]byte, plen)
		if _, err := io.ReadFull(c.br, payload); err != nil {
			return false, 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= mask[i&3]
			}
		}
	}
	return fin, op, payload, nil
}

func (c *Conn) ReadMessage() (Opcode, []byte, error) {
	var msgOp Opcode
	var msgBuf bytes.Buffer
	inFrag := false
	for {
		fin, op, payload, err := c.readRawFrame()
		if err != nil {
			switch {
			case errors.Is(err, ErrProtocol):
				_ = c.WriteClose(CloseProtocolError, "protocol error")
			case errors.Is(err, ErrMessageTooBig):
				_ = c.WriteClose(CloseMessageTooBig, "message too large")
			case !errors.Is(err, os.ErrDeadlineExceeded):
				c.Terminate()
			}
			return 0, nil, err
		}
		switch op {
		case OpcodePing:
			_ = c.WritePong(payload)
			continue
		case OpcodePong:
			continue
		case OpcodeClose:
			if len(payload) == 1 {
				_ = c.WriteClose(CloseProtocolError, "invalid close frame")
				c.markClosed(CloseProtocolError, "invalid close frame")
				return 0, nil, ErrProtocol
			}
			code := CloseNoStatusReceived
			reason := ""
			if len(payload) >= 2 {
				code = binary.BigEndian.Uint16(payload[:2])
				if isReservedWireCloseCode(code) {
					_ = c.WriteClose(CloseProtocolError, "invalid close code")
					c.markClosed(CloseProtocolError, "invalid close code")
					return 0, nil, ErrProtocol
				}
				reason = string(payload[2:])
			}
			_ = c.WriteClose(code, reason)
			c.markClosed(code, reason)
			return OpcodeClose, nil, &CloseError{Code: code, Reason: reason}
		case OpcodeContinuation:
			if !inFrag {
				_ = c.WriteClose(CloseProtocolError, "unexpected continuation")
				return 0, nil, ErrProtocol
			}
			if int64(msgBuf.Len())+int64(len(payload)) > c.maxPayload {
				_ = c.WriteClose(CloseMessageTooBig, "message too large")
				return 0, nil, ErrMessageTooBig
			}
			msgBuf.Write(payload)
			if fin {
				return msgOp, msgBuf.Bytes(), nil
			}
		case OpcodeText, OpcodeBinary:
			if inFrag {
				_ = c.WriteClose(CloseProtocolError, "expected continuation")
				return 0, nil, ErrProtocol
			}
			if fin {
				return op, payload, nil
			}
			inFrag = true
			msgOp = op
			msgBuf.Write(payload)
		default:
			_ = c.WriteClose(CloseProtocolError, "unknown opcode")
			return 0, nil, ErrProtocol
		}
	}
}

func Bridge(a, b *Conn) {
	var once sync.Once
	teardown := func() {
		once.Do(func() {
			a.Terminate()
			b.Terminate()
		})
	}
	pump := func(src, dst *Conn) {
		defer teardown()
		for {
			op, data, err := src.ReadMessage()
			if err != nil {
				var ce *CloseError
				if errors.As(err, &ce) && ce.Code != CloseNoStatusReceived {
					_ = dst.WriteClose(ce.Code, ce.Reason)
				}
				return
			}
			if err := dst.WriteMessage(op, data); err != nil {
				return
			}
		}
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		pump(a, b)
	}()
	go func() {
		defer wg.Done()
		pump(b, a)
	}()
	wg.Wait()
}

type BinaryStream struct {
	ws  *Conn
	buf []byte
	mu  sync.Mutex
}

func NewBinaryStream(c *Conn) *BinaryStream {
	return &BinaryStream{ws: c}
}

func (s *BinaryStream) Read(p []byte) (int, error) {
	s.mu.Lock()
	if len(s.buf) > 0 {
		n := copy(p, s.buf)
		s.buf = s.buf[n:]
		s.mu.Unlock()
		return n, nil
	}
	s.mu.Unlock()
	for {
		op, data, err := s.ws.ReadMessage()
		if err != nil {
			var ce *CloseError
			if errors.As(err, &ce) {
				return 0, io.EOF
			}
			return 0, err
		}
		if op == OpcodeText || op == OpcodeBinary {
			if len(data) == 0 {
				continue
			}
			n := copy(p, data)
			if n < len(data) {
				s.mu.Lock()
				s.buf = append(s.buf[:0], data[n:]...)
				s.mu.Unlock()
			}
			return n, nil
		}
	}
}

func (s *BinaryStream) Write(p []byte) (int, error) {
	if err := s.ws.WriteBinary(p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (s *BinaryStream) Close() error {
	return s.ws.Close()
}

type AuthorizeError struct {
	StatusCode int
	ErrorCode  string
}

func (e *AuthorizeError) Error() string {
	return fmt.Sprintf("WebSocket authorization failed (%s)", e.ErrorCode)
}

var safeWsErrorCodeRe = regexp.MustCompile(`^[A-Z0-9_]{1,128}$`)

func safeWsErrorCode(v string) string {
	if safeWsErrorCodeRe.MatchString(v) {
		return v
	}
	return "UPGRADE_AUTHORIZATION_FAILED"
}

type Route struct {
	Match            func(pathname string) bool
	ExtractTicket    func(pathname string) (string, bool)
	AllowOrigin      func(origin string, hasOrigin bool) bool
	RequireHeaderKey string
	RequireHeaderVal string
	MaxPayloadBytes  int64
	Authorize        func(r *http.Request) error
	OnUpgrade        func(conn *Conn, r *http.Request, ticket string)
	OnAcceptFailed   func(r *http.Request)
}

type ConnTracker struct {
	mu    sync.Mutex
	conns map[*Conn]struct{}
	wg    sync.WaitGroup
}

func NewConnTracker() *ConnTracker {
	return &ConnTracker{conns: make(map[*Conn]struct{})}
}

func (t *ConnTracker) Track(c *Conn) {
	if t == nil || c == nil {
		return
	}
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			t.mu.Lock()
			if _, ok := t.conns[c]; ok {
				delete(t.conns, c)
				t.wg.Done()
			}
			t.mu.Unlock()
		})
	}
	t.mu.Lock()
	if _, exists := t.conns[c]; exists {
		t.mu.Unlock()
		return
	}
	t.conns[c] = struct{}{}
	t.wg.Add(1)
	t.mu.Unlock()
	if !c.addCloseHook(func(uint16, string) { release() }) {
		release()
	}
}

func (t *ConnTracker) Active() int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.conns)
}

func (t *ConnTracker) Drain(ctx context.Context, reason string) int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	snapshot := make([]*Conn, 0, len(t.conns))
	for c := range t.conns {
		snapshot = append(snapshot, c)
	}
	t.mu.Unlock()

	for _, c := range snapshot {
		go func(conn *Conn) {
			_ = conn.WriteClose(CloseGoingAway, reason)
		}(c)
	}

	done := make(chan struct{})
	go func() {
		t.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-ctx.Done():
		t.mu.Lock()
		remaining := make([]*Conn, 0, len(t.conns))
		for c := range t.conns {
			remaining = append(remaining, c)
		}
		t.mu.Unlock()
		for _, c := range remaining {
			c.Terminate()
		}
		<-done
	}
	return len(snapshot)
}

type UpgradeRouter struct {
	mu       sync.RWMutex
	routes   []Route
	tracker  *ConnTracker
	onAccept func(pathname string, conn *Conn)
}

func NewUpgradeRouter() *UpgradeRouter {
	return &UpgradeRouter{}
}

func (u *UpgradeRouter) SetTracker(t *ConnTracker) {
	u.mu.Lock()
	u.tracker = t
	u.mu.Unlock()
}

func (u *UpgradeRouter) SetOnAccept(fn func(pathname string, conn *Conn)) {
	u.mu.Lock()
	u.onAccept = fn
	u.mu.Unlock()
}

func (u *UpgradeRouter) Add(route Route) {
	u.mu.Lock()
	u.routes = append(u.routes, route)
	u.mu.Unlock()
}

func (u *UpgradeRouter) Dispatch(w http.ResponseWriter, r *http.Request) bool {
	pathname := r.URL.Path
	u.mu.RLock()
	var matched *Route
	for i := range u.routes {
		if u.routes[i].Match(pathname) {
			rt := u.routes[i]
			matched = &rt
			break
		}
	}
	u.mu.RUnlock()
	if matched == nil {
		return false
	}

	var ticket string
	if matched.ExtractTicket != nil {
		t, ok := matched.ExtractTicket(pathname)
		if !ok {
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return true
		}
		ticket = t
	}
	if matched.AllowOrigin != nil {
		origin := r.Header.Get("Origin")
		if !matched.AllowOrigin(origin, origin != "") {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return true
		}
	}
	if matched.RequireHeaderKey != "" {
		got := r.Header.Get(matched.RequireHeaderKey)
		if subtle.ConstantTimeCompare([]byte(got), []byte(matched.RequireHeaderVal)) != 1 {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return true
		}
	}
	if matched.Authorize != nil {
		if err := matched.Authorize(r); err != nil {
			var authErr *AuthorizeError
			if errors.As(err, &authErr) {
				w.Header().Set("x-octogee-ws-error", safeWsErrorCode(authErr.ErrorCode))
				status := authErr.StatusCode
				if status == 0 {
					status = http.StatusUnauthorized
				}
				w.WriteHeader(status)
				return true
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
	}

	maxPayload := matched.MaxPayloadBytes
	if maxPayload <= 0 {
		maxPayload = DefaultMaxPayloadBytes
	}
	conn, err := Accept(w, r, AcceptOptions{MaxPayloadBytes: maxPayload})
	if err != nil {
		if matched.OnAcceptFailed != nil {
			matched.OnAcceptFailed(r)
		}
		return true
	}
	u.mu.RLock()
	tracker := u.tracker
	onAccept := u.onAccept
	u.mu.RUnlock()
	if tracker != nil {
		tracker.Track(conn)
	}
	if onAccept != nil {
		onAccept(pathname, conn)
	}
	if matched.OnUpgrade != nil {
		go matched.OnUpgrade(conn, r, ticket)
	}
	return true
}

type PipeAddr string

func (a PipeAddr) Network() string { return "pipe" }
func (a PipeAddr) String() string  { return string(a) }

type PipeListener struct {
	ch   chan net.Conn
	done chan struct{}
	once sync.Once
	addr PipeAddr
}

func NewPipeListener() *PipeListener {
	return &PipeListener{
		ch:   make(chan net.Conn, 16),
		done: make(chan struct{}),
		addr: PipeAddr("pipe:0"),
	}
}

func (l *PipeListener) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	c1, c2 := net.Pipe()
	select {
	case <-l.done:
		_ = c1.Close()
		_ = c2.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = c1.Close()
		_ = c2.Close()
		return nil, ctx.Err()
	case l.ch <- c1:
		return c2, nil
	}
}

func (l *PipeListener) Accept() (net.Conn, error) {
	select {
	case <-l.done:
		return nil, net.ErrClosed
	case c := <-l.ch:
		return c, nil
	}
}

func (l *PipeListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *PipeListener) Addr() net.Addr {
	return l.addr
}

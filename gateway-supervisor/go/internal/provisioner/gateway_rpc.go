package provisioner

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

const (
	OpenClawProtocolVersion            = 4
	OpenClawControlUIClientID          = "openclaw-control-ui"
	OpenClawProvisionerServiceIdentity = "svc:octogee-provisioner"
	OpenClawProxyUserHeader            = "x-octogee-user"
	OpenClawProxyAttestationHeader     = "x-octogee-proxy"
	OpenClawProxyAttestationValue      = "1"
	DefaultGatewayPort                 = "18789"
	DefaultConnectTimeout              = 30 * time.Second
	DefaultCallTimeout                 = 30 * time.Second
	wakeProbeTimeout                   = 1500 * time.Millisecond
	channelStopSettleTimeout           = 15 * time.Second
	channelStopSettlePoll              = 500 * time.Millisecond
	FleetControllerMutationCallTimeout = 120 * time.Second
	ConfigReloadDeadline               = 60 * time.Second
	RecoveryRestartReason              = "octogee.recovery-restart-required"
	RecoveryRestartInterval            = 10 * time.Minute
	wsRFC6455GUID                      = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	maxWSFrameSize                     = 16 << 20
)

var (
	agentNotFoundRe             = regexp.MustCompile(`^agent "[^"]*" not found$`)
	agentDeletionPendingRe      = regexp.MustCompile(`^agent "([^"]*)" deletion cleanup is still pending$`)
	gatewayRestartRequiredRe    = regexp.MustCompile(`recovery restart is required|\(applied-restart-required\)`)
	agentDeletionDrainingRe     = regexp.MustCompile(`(?i)timed out waiting for agent "[^"]+" (?:to drain|deletion preparation)`)
	systemConfigMutationDelays  = []time.Duration{250 * time.Millisecond, 750 * time.Millisecond, 1500 * time.Millisecond, 2500 * time.Millisecond, 3000 * time.Millisecond}
	allowedScheduleTransferCron = map[string]bool{
		"cron.list":        true,
		"cron.add":         true,
		"cron.remove":      true,
		"cron.scratch.get": true,
		"cron.scratch.set": true,
		"cron.update":      true,
	}
)

type OpenclawWireError struct {
	replyLost  bool // frame sent but no gateway response observed
	Code       string
	Message    string
	ServerCode string
	Details    any
}

func (e *OpenclawWireError) Error() string {
	return e.Message
}

func IsAgentAlreadyExistsRPCError(err error, agentID string) bool {
	var wire *OpenclawWireError
	return errors.As(err, &wire) && wire.Code == "rpc-error" && wire.Message == fmt.Sprintf(`agent %q already exists`, agentID)
}

func IsAgentDeletionPendingRPCError(err error, agentID string) bool {
	var wire *OpenclawWireError
	if !errors.As(err, &wire) || wire.Code != "rpc-error" {
		return false
	}
	m := agentDeletionPendingRe.FindStringSubmatch(wire.Message)
	return len(m) == 2 && m[1] == agentID
}

func IsAgentNotFoundRPCError(err error) bool {
	var wire *OpenclawWireError
	return errors.As(err, &wire) && wire.Code == "rpc-error" && agentNotFoundRe.MatchString(wire.Message)
}

func IsGatewayRestartRequiredRPCError(err error) bool {
	var wire *OpenclawWireError
	return errors.As(err, &wire) && wire.Code == "rpc-error" && wire.ServerCode == "UNAVAILABLE" && gatewayRestartRequiredRe.MatchString(wire.Message)
}

func IsAgentDeletionDrainingRPCError(err error) bool {
	var wire *OpenclawWireError
	return errors.As(err, &wire) && wire.Code == "rpc-error" && wire.ServerCode == "UNAVAILABLE" && agentDeletionDrainingRe.MatchString(wire.Message)
}

type DeviceIdentity struct {
	DeviceID      string `json:"deviceId"`
	PublicKeyPEM  string `json:"publicKeyPem"`
	PrivateKeyPEM string `json:"privateKeyPem"`
}

type storedDeviceIdentity struct {
	Version       int    `json:"version"`
	DeviceID      string `json:"deviceId"`
	PublicKeyPEM  string `json:"publicKeyPem"`
	PrivateKeyPEM string `json:"privateKeyPem"`
	CreatedAtMs   int64  `json:"createdAtMs"`
}

func ResolveDefaultIdentityPath(lookup func(string) string) string {
	if lookup == nil {
		lookup = os.Getenv
	}
	if override := strings.TrimSpace(lookup("OCTOGEE_PROVISIONER_IDENTITY_PATH")); override != "" {
		return override
	}
	home := strings.TrimSpace(lookup("HOME"))
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home == "" {
		home = "/home/node"
	}
	return filepath.Join(home, ".octogee", "provisioner", "device.json")
}

func GenerateDeviceIdentity() (DeviceIdentity, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return DeviceIdentity{}, err
	}
	spki, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return DeviceIdentity{}, err
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return DeviceIdentity{}, err
	}
	pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: spki}))
	privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}))
	sum := sha256.Sum256(pub)
	return DeviceIdentity{
		DeviceID:      hex.EncodeToString(sum[:]),
		PublicKeyPEM:  pubPEM,
		PrivateKeyPEM: privPEM,
	}, nil
}

func LoadOrCreateDeviceIdentity(filePath string) (DeviceIdentity, error) {
	if raw, err := os.ReadFile(filePath); err == nil {
		var stored storedDeviceIdentity
		if json.Unmarshal(raw, &stored) == nil &&
			stored.Version == 1 &&
			stored.DeviceID != "" &&
			stored.PublicKeyPEM != "" &&
			stored.PrivateKeyPEM != "" {
			return DeviceIdentity{
				DeviceID:      stored.DeviceID,
				PublicKeyPEM:  stored.PublicKeyPEM,
				PrivateKeyPEM: stored.PrivateKeyPEM,
			}, nil
		}
	}
	created, err := GenerateDeviceIdentity()
	if err != nil {
		return DeviceIdentity{}, err
	}
	if err := os.MkdirAll(filepath.Dir(filePath), 0o700); err != nil {
		return DeviceIdentity{}, err
	}
	stored := storedDeviceIdentity{
		Version:       1,
		DeviceID:      created.DeviceID,
		PublicKeyPEM:  created.PublicKeyPEM,
		PrivateKeyPEM: created.PrivateKeyPEM,
		CreatedAtMs:   time.Now().UnixMilli(),
	}
	encoded, err := json.MarshalIndent(stored, "", "  ")
	if err != nil {
		return DeviceIdentity{}, err
	}
	encoded = append(encoded, '\n')
	if err := atomicfile.WriteFileStrictAtomically(filePath, encoded, 0o600); err != nil {
		return DeviceIdentity{}, err
	}
	_ = os.Chmod(filePath, 0o600)
	return created, nil
}

func parseEd25519PrivateKeyPEM(privPEM string) (ed25519.PrivateKey, error) {
	block, _ := pem.Decode([]byte(privPEM))
	if block == nil {
		return nil, errors.New("invalid private key PEM")
	}
	keyAny, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	priv, ok := keyAny.(ed25519.PrivateKey)
	if !ok {
		return nil, errors.New("private key is not Ed25519")
	}
	return priv, nil
}

func normalizeDeviceMetadataForAuth(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return ""
	}
	return strings.ToLower(trimmed)
}

func SignConnectDevice(id DeviceIdentity, clientID, clientMode, role string, scopes []string, nonce, token, platform, deviceFamily string, signedAtMs int64) (map[string]any, error) {
	pub, err := ParseEd25519PublicKey(id.PublicKeyPEM)
	if err != nil {
		return nil, err
	}
	priv, err := parseEd25519PrivateKeyPEM(id.PrivateKeyPEM)
	if err != nil {
		return nil, err
	}
	payload := strings.Join([]string{
		"v3",
		id.DeviceID,
		clientID,
		clientMode,
		role,
		strings.Join(scopes, ","),
		strconv.FormatInt(signedAtMs, 10),
		token,
		nonce,
		normalizeDeviceMetadataForAuth(platform),
		normalizeDeviceMetadataForAuth(deviceFamily),
	}, "|")
	sig := ed25519.Sign(priv, []byte(payload))
	return map[string]any{
		"id":        id.DeviceID,
		"publicKey": base64.RawURLEncoding.EncodeToString(pub),
		"signature": base64.RawURLEncoding.EncodeToString(sig),
		"signedAt":  signedAtMs,
		"nonce":     nonce,
	}, nil
}

type wsWireFrame struct {
	Type    string `json:"type"`
	ID      string `json:"id,omitempty"`
	Method  string `json:"method,omitempty"`
	Params  any    `json:"params,omitempty"`
	OK      *bool  `json:"ok,omitempty"`
	Payload any    `json:"payload,omitempty"`
	Event   string `json:"event,omitempty"`
	Error   *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Details any    `json:"details"`
	} `json:"error,omitempty"`
}

type wsClientConn struct {
	conn      net.Conn
	br        *bufio.Reader
	writeMu   sync.Mutex
	mu        sync.Mutex
	closed    bool
	closeErr  error
	pending   map[string]chan wsWireFrame
	challenge chan string
	events    map[chan wsWireFrame]struct{}
	closeCh   chan struct{}
}

func dialWebSocket(ctx context.Context, rawURL string, headers map[string]string, dialFn func(context.Context, string, string) (net.Conn, error)) (*wsClientConn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, &OpenclawWireError{Code: "connect-failed", Message: fmt.Sprintf("invalid gateway URL: %v", err)}
	}
	host := u.Host
	if host == "" {
		host = "127.0.0.1:" + DefaultGatewayPort
	}
	if _, _, err := net.SplitHostPort(host); err != nil {
		if u.Scheme == "wss" {
			host = net.JoinHostPort(host, "443")
		} else {
			host = net.JoinHostPort(host, "80")
		}
	}
	if dialFn == nil {
		var d net.Dialer
		dialFn = d.DialContext
	}
	conn, err := dialFn(ctx, "tcp", host)
	if err != nil {
		return nil, &OpenclawWireError{Code: "connect-failed", Message: fmt.Sprintf("WS open failed: %v", err)}
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	var keyBytes [16]byte
	if _, err := rand.Read(keyBytes[:]); err != nil {
		_ = conn.Close()
		return nil, &OpenclawWireError{Code: "connect-failed", Message: err.Error()}
	}
	wsKey := base64.StdEncoding.EncodeToString(keyBytes[:])
	reqPath := u.RequestURI()
	if reqPath == "" {
		reqPath = "/"
	}
	var reqBuf strings.Builder
	fmt.Fprintf(&reqBuf, "GET %s HTTP/1.1\r\n", reqPath)
	fmt.Fprintf(&reqBuf, "Host: %s\r\n", u.Host)
	reqBuf.WriteString("Upgrade: websocket\r\n")
	reqBuf.WriteString("Connection: Upgrade\r\n")
	fmt.Fprintf(&reqBuf, "Sec-WebSocket-Key: %s\r\n", wsKey)
	reqBuf.WriteString("Sec-WebSocket-Version: 13\r\n")
	for k, v := range headers {
		fmt.Fprintf(&reqBuf, "%s: %s\r\n", textproto.CanonicalMIMEHeaderKey(k), strings.ReplaceAll(strings.ReplaceAll(v, "\r", ""), "\n", ""))
	}
	reqBuf.WriteString("\r\n")
	if _, err := io.WriteString(conn, reqBuf.String()); err != nil {
		_ = conn.Close()
		return nil, &OpenclawWireError{Code: "connect-failed", Message: fmt.Sprintf("WS handshake write failed: %v", err)}
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = conn.Close()
		return nil, &OpenclawWireError{Code: "connect-failed", Message: fmt.Sprintf("WS handshake read failed: %v", err)}
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = conn.Close()
		return nil, &OpenclawWireError{Code: "connect-failed", Message: fmt.Sprintf("WS handshake HTTP %d", resp.StatusCode)}
	}
	h := sha1.Sum([]byte(wsKey + wsRFC6455GUID))
	expectedAccept := base64.StdEncoding.EncodeToString(h[:])
	if !strings.EqualFold(strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Accept")), expectedAccept) && resp.Header.Get("Sec-WebSocket-Accept") != "" {
		_ = conn.Close()
		return nil, &OpenclawWireError{Code: "connect-failed", Message: "WS Sec-WebSocket-Accept mismatch"}
	}
	_ = conn.SetDeadline(time.Time{})

	c := &wsClientConn{
		conn:      conn,
		br:        br,
		pending:   make(map[string]chan wsWireFrame),
		challenge: make(chan string, 1),
		events:    make(map[chan wsWireFrame]struct{}),
		closeCh:   make(chan struct{}),
	}
	go c.readLoop()
	return c, nil
}

func (c *wsClientConn) writeFrame(opcode byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return errors.New("websocket closed")
	}

	var header [14]byte
	header[0] = 0x80 | opcode
	n := len(payload)
	hdrLen := 2
	switch {
	case n < 126:
		header[1] = 0x80 | byte(n)
	case n <= 65535:
		header[1] = 0x80 | 126
		binary.BigEndian.PutUint16(header[2:4], uint16(n))
		hdrLen = 4
	default:
		header[1] = 0x80 | 127
		binary.BigEndian.PutUint64(header[2:10], uint64(n))
		hdrLen = 10
	}
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	copy(header[hdrLen:hdrLen+4], mask[:])
	hdrLen += 4

	masked := make([]byte, n)
	for i := 0; i < n; i++ {
		masked[i] = payload[i] ^ mask[i&3]
	}
	if _, err := c.conn.Write(header[:hdrLen]); err != nil {
		return err
	}
	if n > 0 {
		if _, err := c.conn.Write(masked); err != nil {
			return err
		}
	}
	return nil
}

func (c *wsClientConn) readRawFrame() (fin bool, opcode byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err = io.ReadFull(c.br, hdr[:]); err != nil {
		return false, 0, nil, err
	}
	fin = (hdr[0] & 0x80) != 0
	opcode = hdr[0] & 0x0f
	masked := (hdr[1] & 0x80) != 0
	length := uint64(hdr[1] & 0x7f)
	if length == 126 {
		var ext [2]byte
		if _, err = io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	} else if length == 127 {
		var ext [8]byte
		if _, err = io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	if length > maxWSFrameSize {
		return false, 0, nil, fmt.Errorf("websocket frame too large: %d", length)
	}
	var maskKey [4]byte
	if masked {
		if _, err = io.ReadFull(c.br, maskKey[:]); err != nil {
			return false, 0, nil, err
		}
	}
	payload = make([]byte, int(length))
	if length > 0 {
		if _, err = io.ReadFull(c.br, payload); err != nil {
			return false, 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= maskKey[i&3]
			}
		}
	}
	return fin, opcode, payload, nil
}

func (c *wsClientConn) readLoop() {
	var fragBuf []byte
	var fragOpcode byte
	var exitErr error
	defer func() {
		c.mu.Lock()
		c.closed = true
		c.closeErr = exitErr
		for id, ch := range c.pending {
			close(ch)
			delete(c.pending, id)
		}
		for ch := range c.events {
			close(ch)
			delete(c.events, ch)
		}
		c.mu.Unlock()
		close(c.closeCh)
		_ = c.conn.Close()
	}()

	for {
		fin, opcode, payload, err := c.readRawFrame()
		if err != nil {
			exitErr = err
			return
		}
		switch opcode {
		case 0x8:
			return
		case 0x9:
			_ = c.writeFrame(0xA, payload)
			continue
		case 0xA:
			continue
		case 0x0:
			if fragOpcode == 0 {
				exitErr = errors.New("unexpected continuation frame")
				return
			}
			fragBuf = append(fragBuf, payload...)
			if len(fragBuf) > maxWSFrameSize {
				exitErr = errors.New("fragmented frame exceeded max size")
				return
			}
			if !fin {
				continue
			}
			payload = fragBuf
			fragBuf = nil
			fragOpcode = 0
		case 0x1, 0x2:
			if !fin {
				fragOpcode = opcode
				fragBuf = append([]byte(nil), payload...)
				continue
			}
		default:
			continue
		}

		var frame wsWireFrame
		if json.Unmarshal(payload, &frame) != nil {
			continue
		}
		if frame.Type == "res" && frame.ID != "" && frame.OK != nil {
			c.mu.Lock()
			ch, ok := c.pending[frame.ID]
			if ok {
				delete(c.pending, frame.ID)
			}
			c.mu.Unlock()
			if ok {
				ch <- frame
				close(ch)
			}
			continue
		}
		if frame.Type == "event" {
			if frame.Event == "connect.challenge" {
				if p, ok := frame.Payload.(map[string]any); ok {
					if nonce, ok := p["nonce"].(string); ok && nonce != "" {
						select {
						case c.challenge <- nonce:
						default:
						}
					}
				}
			}
			c.mu.Lock()
			for ch := range c.events {
				select {
				case ch <- frame:
				default:
				}
			}
			c.mu.Unlock()
		}
	}
}

func (c *wsClientConn) waitChallenge(ctx context.Context) (string, error) {
	select {
	case nonce := <-c.challenge:
		if nonce == "" {
			return "", &OpenclawWireError{Code: "invalid-response", Message: "connect.challenge event has no string nonce"}
		}
		return nonce, nil
	case <-c.closeCh:
		return "", &OpenclawWireError{Code: "connect-failed", Message: "socket closed before connect.challenge arrived"}
	case <-ctx.Done():
		return "", &OpenclawWireError{Code: "connect-failed", Message: "connect.challenge not received before deadline"}
	}
}

func (c *wsClientConn) subscribeEvents() (<-chan wsWireFrame, func()) {
	ch := make(chan wsWireFrame, 32)
	c.mu.Lock()
	if !c.closed {
		c.events[ch] = struct{}{}
	} else {
		close(ch)
	}
	c.mu.Unlock()
	return ch, func() {
		c.mu.Lock()
		delete(c.events, ch)
		c.mu.Unlock()
	}
}

func (c *wsClientConn) request(ctx context.Context, method string, params any, mapConnectErrors bool) (any, error) {
	id := randomUUID()
	ch := make(chan wsWireFrame, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, &OpenclawWireError{Code: "connect-failed", Message: fmt.Sprintf("socket closed before %s response", method)}
	}
	c.pending[id] = ch
	c.mu.Unlock()

	rawReq, err := json.Marshal(map[string]any{
		"type":   "req",
		"id":     id,
		"method": method,
		"params": params,
	})
	if err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, err
	}
	if err := c.writeFrame(0x1, rawReq); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, &OpenclawWireError{Code: "connect-failed", Message: fmt.Sprintf("socket write failed during %s: %v", method, err)}
	}

	select {
	case frame, ok := <-ch:
		if !ok {
			return nil, &OpenclawWireError{replyLost: true, Code: "connect-failed", Message: fmt.Sprintf("socket closed before %s response", method)}
		}
		if frame.OK != nil && *frame.OK {
			return frame.Payload, nil
		}
		serverCode := "UNKNOWN"
		errMsg := "gateway error"
		var details any
		if frame.Error != nil {
			if frame.Error.Code != "" {
				serverCode = frame.Error.Code
			}
			if frame.Error.Message != "" {
				errMsg = frame.Error.Message
			}
			details = frame.Error.Details
		}
		code := "rpc-error"
		if mapConnectErrors {
			code = "auth-failed"
		}
		return nil, &OpenclawWireError{
			Code:       code,
			Message:    errMsg,
			ServerCode: serverCode,
			Details:    details,
		}
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, &OpenclawWireError{replyLost: true, Code: "timeout", Message: fmt.Sprintf("%s response timed out", method)}
	}
}

func (c *wsClientConn) close() {
	c.mu.Lock()
	already := c.closed
	c.closed = true
	c.mu.Unlock()
	if !already {
		_ = c.writeFrame(0x8, nil)
		_ = c.conn.Close()
	}
}

func (c *wsClientConn) isOpen() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.closed
}

func randomUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

type ConfigGetResult struct {
	Config             any
	Hash               string
	ConfigRevisionHash string
	AppliedConfigHash  string
}

type ConfigPatchResult struct {
	OK         bool
	Noop       bool
	Path       string
	Config     any
	Hash       string
	Superseded bool
}

type DegradedSecretOwner struct {
	OwnerKind        string   `json:"ownerKind"`
	OwnerID          string   `json:"ownerId"`
	State            string   `json:"state"`
	DegradationState string   `json:"degradationState,omitempty"`
	Paths            []string `json:"paths"`
	Reason           string   `json:"reason"`
}

type SecretsReloadResult struct {
	WarningCount int  `json:"warningCount,omitempty"`
	OK           bool `json:"ok"`
}

type GatewaySessionSummary struct {
	Key            string `json:"key"`
	AgentID        string `json:"agentId,omitempty"`
	HasActiveRun   bool   `json:"hasActiveRun,omitempty"`
	Status         string `json:"status,omitempty"`
	UpdatedAt      int64  `json:"updatedAt,omitempty"`
	LastActivityAt int64  `json:"lastActivityAt,omitempty"`
}

type GatewaySessionsListResult struct {
	Sessions   []GatewaySessionSummary `json:"sessions"`
	HasMore    bool                    `json:"hasMore,omitempty"`
	NextOffset *int                    `json:"nextOffset,omitempty"`
}

type GatewayTerminalSummary struct {
	SessionID string `json:"sessionId"`
	ID        string `json:"id,omitempty"`
	AgentID   string `json:"agentId,omitempty"`
	Owner     string `json:"owner,omitempty"`
	Status    string `json:"status,omitempty"`
	Kind      string `json:"kind,omitempty"`
	Exited    bool   `json:"exited,omitempty"`
}

type GatewaySuspension struct {
	Status       string `json:"status"`
	SuspensionID string `json:"suspensionId"`
	ExpiresAtMs  int64  `json:"expiresAtMs"`
}

type MattermostSuspendResult struct {
	Suspended              bool              `json:"suspended"`
	SuspendedAtMs          int64             `json:"suspendedAtMs"`
	LastSeenPostByChannel  map[string]string `json:"lastSeenPostByChannel"`
	ActiveExternalChannels []string          `json:"activeExternalChannels"`
}

type MattermostResumeParams struct {
	SinceMs               int64             `json:"sinceMs"`
	LastSeenPostByChannel map[string]string `json:"lastSeenPostByChannel"`
	ImmediateReconnect    bool              `json:"immediateReconnect"`
}

type MattermostResumeResult struct {
	Resumed         bool  `json:"resumed"`
	ReconnectedMs   int64 `json:"reconnectedMs"`
	ChannelsChecked int   `json:"channelsChecked"`
	ReplayedEvents  int   `json:"replayedEvents"`
}

type DatabaseSuspendResult struct {
	Suspended            bool `json:"suspended"`
	WalCheckpointed      bool `json:"walCheckpointed"`
	AdvisoryLockReleased bool `json:"advisoryLockReleased"`
}

type DatabaseResumeResult struct {
	Resumed              bool `json:"resumed"`
	AdvisoryLockAcquired bool `json:"advisoryLockAcquired"`
}

type CronReconcileResult struct {
	Reconciled          bool   `json:"reconciled"`
	DueJobsEnqueued     int    `json:"dueJobsEnqueued"`
	NextScheduledWakeAt *int64 `json:"nextScheduledWakeAt"`
}

type CronAddResult struct {
	ID      string
	Created bool
	Raw     map[string]any
}

type GatewayRetainedAgentSpec struct {
	AgentID   string `json:"agentId"`
	Name      string `json:"name"`
	Workspace string `json:"workspace"`
	StoreID   string `json:"storeId"`
	Schema    string `json:"schema"`
}

type GatewayRPCClient interface {
	ConfigGet(ctx context.Context) (ConfigGetResult, error)
	ConfigApply(ctx context.Context, config any, baseHash string) (ConfigPatchResult, error)
	ConfigPatch(ctx context.Context, patch any, baseHash string, replacePaths []string) (ConfigPatchResult, error)
	ConfigPatchAndWaitForChange(ctx context.Context, patch any, baseHash string, replacePaths []string) (ConfigPatchResult, error)
	ChannelsStatus(ctx context.Context) (any, error)
	MattermostStatus(ctx context.Context) (any, error)
	ChannelsStatusConnectionGeneration() int64
	ChannelsStop(ctx context.Context, channel, accountID string) error
	ChannelsStart(ctx context.Context, channel, accountID string) (bool, error)
	SecretsReload(ctx context.Context) (SecretsReloadResult, error)
	BrokerProfilesMaterialize(ctx context.Context, agentIDs []string) error
	DegradedSecretsStatus(ctx context.Context) ([]DegradedSecretOwner, error)
	GatewayRestartRequest(ctx context.Context, reason string, skipDeferral bool) (map[string]any, error)
	ActiveSessions(ctx context.Context, agentID string) ([]GatewaySessionSummary, error)
	TerminalList(ctx context.Context) ([]GatewayTerminalSummary, error)
	GatewaySuspendPrepare(ctx context.Context, requestID string) (GatewaySuspension, error)
	GatewaySuspendStatus(ctx context.Context, suspensionID string) (GatewaySuspension, error)
	GatewaySuspendResume(ctx context.Context, suspensionID string) error
	ChannelsMattermostSuspend(ctx context.Context) (MattermostSuspendResult, error)
	ChannelsMattermostResume(ctx context.Context, params MattermostResumeParams) (MattermostResumeResult, error)
	DatabaseSuspend(ctx context.Context, checkpointWal bool) (DatabaseSuspendResult, error)
	DatabaseResume(ctx context.Context) (DatabaseResumeResult, error)
	CronReconcileAfterSleep(ctx context.Context, sleptAtMs, wokeAtMs int64) (CronReconcileResult, error)
	SessionsReset(ctx context.Context, key, agentID, reason string) error
	SessionsAbort(ctx context.Context, key, agentID string) error
	SchedulerMigration(ctx context.Context, params map[string]any) (map[string]any, error)
	CronRequest(ctx context.Context, method string, params map[string]any) (any, error)
	CronJobCount(ctx context.Context, agentID string, includeDisabled bool) (int, error)
	CronAdd(ctx context.Context, spec map[string]any) (CronAddResult, error)
	WatchScheduleInventory(ctx context.Context, onChange func(event string)) error
	AgentsCreate(ctx context.Context, params map[string]any) (string, error)
	AgentsDelete(ctx context.Context, agentID string, deleteFiles bool) error
	AgentsDetach(ctx context.Context, agentID string) error
	AgentsDetachMany(ctx context.Context, agentIDs []string) error
	AgentsRestoreMany(ctx context.Context, agents []GatewayRetainedAgentSpec) ([]map[string]any, error)
	IsGatewayUp(ctx context.Context, timeout time.Duration) bool
	Close() error
}

type GatewayRPCOptions struct {
	URL                             string
	Token                           string
	DeviceToken                     string
	OpenClawConfigPath              string
	AllowLegacyGatewayTokenFallback bool
	ConnectTimeout                  time.Duration
	CallTimeout                     time.Duration
	Identity                        *DeviceIdentity
	Scopes                          []string
	LookupEnv                       func(string) string
	DialContext                     func(context.Context, string, string) (net.Conn, error)
	Log                             func(string)
}

type wsGatewayRPCClient struct {
	url            string
	token          string
	deviceToken    string
	proxyIdentity  map[string]string
	proxyErr       error
	connectTimeout time.Duration
	callTimeout    time.Duration
	scopes         []string
	dialFn         func(context.Context, string, string) (net.Conn, error)
	logFn          func(string)

	idMu        sync.Mutex
	identity    *DeviceIdentity
	lookupEnv   func(string) string
	restartMu   sync.Mutex
	lastRestart time.Time

	statusMu     sync.Mutex
	statusConn   *wsClientConn
	statusGen    int64
	statusClosed bool
	statusWaitMu sync.Mutex

	rpcMu            sync.Mutex
	rpcConn          *wsClientConn
	rpcClosed        bool
	rpcDialMu        sync.Mutex
	secretsReloadSem chan struct{}
	reloadUnsettled  bool // protected by secretsReloadSem across connections
}

func inPodProxyClientAddress() (string, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return "", err
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipNet, ok := a.(*net.IPNet); ok {
				if ip4 := ipNet.IP.To4(); ip4 != nil && !ip4.IsLoopback() {
					return ip4.String(), nil
				}
			}
		}
	}
	return "", errors.New("per-user service RPC requires a non-loopback IPv4 address")
}

func readTokenFromOpenClawJson(configPath string, lookup func(string) string) string {
	resolved := strings.TrimSpace(configPath)
	if resolved == "" {
		resolved = strings.TrimSpace(lookup("OPENCLAW_CONFIG_PATH"))
	}
	if resolved == "" {
		home := strings.TrimSpace(lookup("HOME"))
		if home == "" {
			home = "/home/node"
		}
		resolved = filepath.Join(home, ".openclaw", "openclaw.json")
	}
	raw, err := os.ReadFile(resolved)
	if err != nil {
		return ""
	}
	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil || doc == nil {
		return ""
	}
	gw, _ := doc["gateway"].(map[string]any)
	auth, _ := gw["auth"].(map[string]any)
	tok, _ := auth["token"].(string)
	return tok
}

// Match shared/types/openclaw-proxy-identity.ts. The WebSocket still
// connects locally. Isolated gateways admit only the public API origin.
func provisionerProxyHeaders(lookup func(string) string, address func() (string, error)) (map[string]string, error) {
	invalid := errors.New("per-user proxy authentication requires API_PUBLIC_URL to be an HTTP(S) origin")
	raw := strings.TrimSpace(lookup("API_PUBLIC_URL"))
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Hostname() == "" ||
		(u.EscapedPath() != "" && u.EscapedPath() != "/") || u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") {
		return nil, invalid
	}
	host := strings.ToLower(u.Hostname())
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil {
			return nil, invalid
		}
		if !(u.Scheme == "https" && n == 443 || u.Scheme == "http" && n == 80) {
			host += ":" + strconv.FormatUint(n, 10)
		}
	}
	ip, err := address()
	if err != nil {
		return nil, err
	}
	return map[string]string{
		OpenClawProxyUserHeader:        OpenClawProvisionerServiceIdentity,
		OpenClawProxyAttestationHeader: OpenClawProxyAttestationValue,
		"x-forwarded-for":              ip,
		"x-forwarded-proto":            "https",
		"origin":                       u.Scheme + "://" + host,
	}, nil
}

func NewGatewayRPCClient(opts GatewayRPCOptions) GatewayRPCClient {
	return newGatewayRPCClient(opts, inPodProxyClientAddress)
}

func newGatewayRPCClient(opts GatewayRPCOptions, address func() (string, error)) GatewayRPCClient {
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	urlVal := strings.TrimSpace(opts.URL)
	if urlVal == "" {
		port := strings.TrimSpace(lookup("OPENCLAW_GATEWAY_PORT"))
		if port == "" {
			port = strings.TrimSpace(lookup("GATEWAY_PORT"))
		}
		if port == "" {
			port = DefaultGatewayPort
		}
		urlVal = "ws://127.0.0.1:" + port
	}
	connectTimeout := opts.ConnectTimeout
	if connectTimeout <= 0 {
		connectTimeout = DefaultConnectTimeout
	}
	callTimeout := opts.CallTimeout
	if callTimeout <= 0 {
		callTimeout = DefaultCallTimeout
	}
	scopes := opts.Scopes
	if len(scopes) == 0 {
		scopes = []string{"operator.admin"}
	}
	logFn := opts.Log
	if logFn == nil {
		logFn = func(string) {}
	}
	var token, deviceToken string
	var proxyIdentity map[string]string
	var proxyErr error
	if opts.DeviceToken != "" {
		deviceToken = opts.DeviceToken
	} else if opts.Token != "" {
		token = opts.Token
	} else if opts.AllowLegacyGatewayTokenFallback {
		if strings.TrimSpace(lookup("OPENCLAW_CONTROL_IDENTITY")) == "per-user" {
			proxyIdentity, proxyErr = provisionerProxyHeaders(lookup, address)
		} else {
			if envTok := lookup("OPENCLAW_GATEWAY_TOKEN"); envTok != "" {
				token = envTok
			} else {
				token = readTokenFromOpenClawJson(opts.OpenClawConfigPath, lookup)
			}
		}
	}
	return &wsGatewayRPCClient{
		url:              urlVal,
		token:            token,
		deviceToken:      deviceToken,
		proxyIdentity:    proxyIdentity,
		proxyErr:         proxyErr,
		connectTimeout:   connectTimeout,
		callTimeout:      callTimeout,
		scopes:           scopes,
		dialFn:           opts.DialContext,
		logFn:            logFn,
		identity:         opts.Identity,
		lookupEnv:        lookup,
		secretsReloadSem: make(chan struct{}, 1),
	}
}

func (w *wsGatewayRPCClient) resolveIdentity() (DeviceIdentity, error) {
	w.idMu.Lock()
	defer w.idMu.Unlock()
	if w.identity != nil {
		return *w.identity, nil
	}
	id, err := LoadOrCreateDeviceIdentity(ResolveDefaultIdentityPath(w.lookupEnv))
	if err != nil {
		return DeviceIdentity{}, err
	}
	w.identity = &id
	return id, nil
}

func (w *wsGatewayRPCClient) openAndConnect(ctx context.Context) (*wsClientConn, error) {
	return w.connectGateway(ctx, false)
}

func (w *wsGatewayRPCClient) connectGateway(ctx context.Context, oneShot bool) (*wsClientConn, error) {
	if w.proxyErr != nil {
		return nil, &OpenclawWireError{Code: "connect-failed", Message: w.proxyErr.Error()}
	}
	if w.proxyIdentity != nil {
		if err := assertWorkspaceIdentityReady(w.lookupEnv); err != nil {
			return nil, &OpenclawWireError{Code: "connect-failed", Message: err.Error()}
		}
	}
	connCtx, cancel := context.WithTimeout(ctx, w.connectTimeout)
	defer cancel()
	conn, err := dialWebSocket(connCtx, w.url, w.proxyIdentity, w.dialFn)
	if err != nil {
		return nil, err
	}
	if oneShot {
		// A blocked WebSocket write cannot observe ctx.Done(). Closing the
		// private socket also bounds writes during authentication and shutdown.
		context.AfterFunc(ctx, func() { _ = conn.conn.Close() })
	}
	nonce, err := conn.waitChallenge(connCtx)
	if err != nil {
		conn.close()
		return nil, err
	}
	var connectParams map[string]any
	if w.proxyIdentity != nil {
		connectParams = map[string]any{
			"minProtocol": OpenClawProtocolVersion,
			"maxProtocol": OpenClawProtocolVersion,
			"client": map[string]any{
				"id":          OpenClawControlUIClientID,
				"displayName": "octogee-provisioner",
				"version":     "1.0.0",
				"platform":    runtime.GOOS,
				"mode":        "backend",
			},
			"role": "operator",
		}
	} else {
		id, idErr := w.resolveIdentity()
		if idErr != nil {
			conn.close()
			return nil, &OpenclawWireError{Code: "connect-failed", Message: idErr.Error()}
		}
		tok := w.deviceToken
		if tok == "" {
			tok = w.token
		}
		device, signErr := SignConnectDevice(id, "gateway-client", "backend", "operator", w.scopes, nonce, tok, runtime.GOOS, "", time.Now().UnixMilli())
		if signErr != nil {
			conn.close()
			return nil, &OpenclawWireError{Code: "connect-failed", Message: signErr.Error()}
		}
		connectParams = map[string]any{
			"minProtocol": OpenClawProtocolVersion,
			"maxProtocol": OpenClawProtocolVersion,
			"client": map[string]any{
				"id":          "gateway-client",
				"displayName": "octogee-provisioner",
				"version":     "1.0.0",
				"platform":    runtime.GOOS,
				"mode":        "backend",
			},
			"role":   "operator",
			"scopes": w.scopes,
			"device": device,
		}
		if w.deviceToken != "" {
			connectParams["auth"] = map[string]any{"deviceToken": w.deviceToken}
		} else if w.token != "" {
			connectParams["auth"] = map[string]any{"token": w.token}
		}
	}
	reply, err := conn.request(connCtx, "connect", connectParams, true)
	if err != nil {
		conn.close()
		return nil, err
	}
	hello, _ := reply.(map[string]any)
	if hello["protocol"] != float64(OpenClawProtocolVersion) {
		conn.close()
		return nil, &OpenclawWireError{Code: "connect-failed", Message: "unexpected gateway protocol"}
	}
	return conn, nil
}

func assertWorkspaceIdentityReady(lookup func(string) string) error {
	if !identity.WorkspaceIdentityReady(lookup) {
		return errors.New("OpenClaw workspace identities are not initialized for this boot")
	}
	openclawDir := sysconfig.OpenClawDir(lookup)
	gatewayID := strings.TrimSpace(lookup("GATEWAY_ID"))
	claim, err := identity.ReadUserClaim(openclawDir, gatewayID)
	if err != nil || claim == nil || !identity.IsUserOwnerUID(claim.OwnerUID) {
		return errors.New("per-user workspace identity is unavailable")
	}
	return nil
}

func (w *wsGatewayRPCClient) acquireRPCConn(ctx context.Context) (*wsClientConn, bool, error) {
	w.rpcMu.Lock()
	if w.rpcClosed {
		w.rpcMu.Unlock()
		return nil, false, &OpenclawWireError{Code: "connect-failed", Message: "gateway RPC client is closed"}
	}
	if conn := w.rpcConn; conn != nil && conn.isOpen() {
		w.rpcMu.Unlock()
		return conn, true, nil
	}
	w.rpcMu.Unlock()

	w.rpcDialMu.Lock()
	defer w.rpcDialMu.Unlock()

	w.rpcMu.Lock()
	if w.rpcClosed {
		w.rpcMu.Unlock()
		return nil, false, &OpenclawWireError{Code: "connect-failed", Message: "gateway RPC client is closed"}
	}
	if conn := w.rpcConn; conn != nil && conn.isOpen() {
		w.rpcMu.Unlock()
		return conn, true, nil
	}
	w.rpcMu.Unlock()

	opened, err := w.openAndConnect(ctx)
	if err != nil {
		return nil, false, err
	}

	w.rpcMu.Lock()
	if w.rpcClosed {
		w.rpcMu.Unlock()
		opened.close()
		return nil, false, &OpenclawWireError{Code: "connect-failed", Message: "gateway RPC client closed while connecting"}
	}
	w.rpcConn = opened
	w.rpcMu.Unlock()
	return opened, false, nil
}

func (w *wsGatewayRPCClient) evictRPCConn(conn *wsClientConn) {
	w.rpcMu.Lock()
	if w.rpcConn == conn {
		w.rpcConn = nil
	}
	w.rpcMu.Unlock()
	conn.close()
}

func (w *wsGatewayRPCClient) call(ctx context.Context, method string, params any, timeout time.Duration) (any, error) {
	if timeout <= 0 {
		timeout = w.callTimeout
	}
	deadline := time.Now().Add(timeout)
	callCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	var res any
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		conn, reused, connErr := w.acquireRPCConn(callCtx)
		if connErr != nil {
			return nil, connErr
		}
		if method == "secrets.reload" {
			res, err = w.requestReload(callCtx, conn, deadline)
		} else {
			res, err = conn.request(callCtx, method, params, false)
		}
		if err == nil {
			return res, nil
		}
		var wire *OpenclawWireError
		isWire := errors.As(err, &wire)
		if !isWire || wire.Code != "rpc-error" {
			isConnectFailed := isWire && wire.Code == "connect-failed"
			if isConnectFailed || (isWire && wire.Code == "timeout" && ctx.Err() == nil) {
				w.evictRPCConn(conn)
			}
			if reused && isConnectFailed && attempt == 0 && callCtx.Err() == nil {
				continue
			}
		}
		break
	}
	if err != nil && method != "gateway.restart.request" && IsGatewayRestartRequiredRPCError(err) {
		w.maybeRequestRecoveryRestart(ctx, method)
	}
	return res, err
}

func (w *wsGatewayRPCClient) maybeRequestRecoveryRestart(ctx context.Context, method string) {
	w.restartMu.Lock()
	if !w.lastRestart.IsZero() && time.Since(w.lastRestart) < RecoveryRestartInterval {
		w.restartMu.Unlock()
		return
	}
	w.lastRestart = time.Now()
	w.restartMu.Unlock()
	res, err := w.GatewayRestartRequest(ctx, RecoveryRestartReason, false)
	if err != nil {
		w.logFn(fmt.Sprintf("[gateway-rpc] %s needs a Gateway recovery restart — restart request failed: %v", method, err))
		return
	}
	w.logFn(fmt.Sprintf("[gateway-rpc] %s needs a Gateway recovery restart — restart %v", method, res["status"]))
}

func parseConfigGetResult(payload any) (ConfigGetResult, error) {
	m, ok := payload.(map[string]any)
	if !ok || m == nil {
		return ConfigGetResult{}, &OpenclawWireError{Code: "invalid-response", Message: "config.get returned non-object payload"}
	}
	hash, _ := m["hash"].(string)
	if hash == "" {
		return ConfigGetResult{}, &OpenclawWireError{Code: "invalid-response", Message: "config.get payload missing hash"}
	}
	revHash, _ := m["configRevisionHash"].(string)
	if revHash == "" {
		return ConfigGetResult{}, &OpenclawWireError{Code: "invalid-response", Message: "config.get payload missing configRevisionHash"}
	}
	applied := ""
	if rawApplied, exists := m["appliedConfigHash"]; exists && rawApplied != nil {
		s, ok := rawApplied.(string)
		if !ok || s == "" {
			return ConfigGetResult{}, &OpenclawWireError{Code: "invalid-response", Message: "config.get payload has invalid appliedConfigHash"}
		}
		applied = s
	}
	return ConfigGetResult{
		Config:             m["config"],
		Hash:               hash,
		ConfigRevisionHash: revHash,
		AppliedConfigHash:  applied,
	}, nil
}

func mapWriteConfigError(err error) error {
	var wire *OpenclawWireError
	if errors.As(err, &wire) && wire.Code == "rpc-error" {
		low := strings.ToLower(wire.Message)
		if strings.Contains(low, "config changed since last load") || strings.Contains(low, "base hash") {
			return &OpenclawWireError{Code: "hash-mismatch", Message: wire.Message, ServerCode: wire.ServerCode, Details: wire.Details}
		}
		if strings.Contains(low, "invalid config") {
			return &OpenclawWireError{Code: "invalid-patch", Message: wire.Message, ServerCode: wire.ServerCode, Details: wire.Details}
		}
	}
	return err
}

func writeConfigRPC(ctx context.Context, callFn func(context.Context, string, any) (any, error), method string, config any, baseHash string, replacePaths []string) (ConfigPatchResult, error) {
	rawBytes, err := json.Marshal(config)
	if err != nil {
		return ConfigPatchResult{}, err
	}
	params := map[string]any{
		"raw":      string(rawBytes),
		"baseHash": baseHash,
	}
	if len(replacePaths) > 0 {
		params["replacePaths"] = replacePaths
	}
	payload, err := callFn(ctx, method, params)
	if err != nil {
		return ConfigPatchResult{}, mapWriteConfigError(err)
	}
	m, ok := payload.(map[string]any)
	if !ok || m == nil {
		return ConfigPatchResult{}, &OpenclawWireError{Code: "invalid-response", Message: fmt.Sprintf("%s returned non-object payload", method)}
	}
	if okVal, _ := m["ok"].(bool); !okVal {
		return ConfigPatchResult{}, &OpenclawWireError{Code: "invalid-response", Message: fmt.Sprintf("%s payload missing ok: true", method)}
	}
	noopVal, _ := m["noop"].(bool)
	pathVal, _ := m["path"].(string)
	hashVal, _ := m["hash"].(string)
	return ConfigPatchResult{
		OK:     true,
		Noop:   noopVal,
		Path:   pathVal,
		Config: m["config"],
		Hash:   hashVal,
	}, nil
}

func (w *wsGatewayRPCClient) ConfigGet(ctx context.Context) (ConfigGetResult, error) {
	payload, err := w.call(ctx, "config.get", map[string]any{}, 0)
	if err != nil {
		return ConfigGetResult{}, err
	}
	return parseConfigGetResult(payload)
}

func (w *wsGatewayRPCClient) ConfigApply(ctx context.Context, config any, baseHash string) (ConfigPatchResult, error) {
	return writeConfigRPC(ctx, func(c context.Context, m string, p any) (any, error) { return w.call(c, m, p, 0) }, "config.apply", config, baseHash, nil)
}

func (w *wsGatewayRPCClient) ConfigPatch(ctx context.Context, patch any, baseHash string, replacePaths []string) (ConfigPatchResult, error) {
	return writeConfigRPC(ctx, func(c context.Context, m string, p any) (any, error) { return w.call(c, m, p, 0) }, "config.patch", patch, baseHash, replacePaths)
}

func (w *wsGatewayRPCClient) ConfigPatchAndWaitForChange(ctx context.Context, patch any, baseHash string, replacePaths []string) (ConfigPatchResult, error) {
	callCtx, cancel := context.WithTimeout(ctx, w.callTimeout)
	defer cancel()
	conn, err := w.openAndConnect(callCtx)
	if err != nil {
		return ConfigPatchResult{}, err
	}
	defer conn.close()
	events, unsub := conn.subscribeEvents()
	defer unsub()

	callOnConn := func(c context.Context, method string, params any) (any, error) {
		return conn.request(c, method, params, false)
	}
	res, err := writeConfigRPC(callCtx, callOnConn, "config.patch", patch, baseHash, replacePaths)
	if err != nil {
		if IsGatewayRestartRequiredRPCError(err) {
			w.maybeRequestRecoveryRestart(ctx, "config.patch")
		}
		return ConfigPatchResult{}, err
	}
	if res.Noop {
		return res, nil
	}
	if res.Hash == "" {
		return ConfigPatchResult{}, &OpenclawWireError{Code: "invalid-response", Message: "config.patch payload missing hash required for applied revision confirmation"}
	}
	for {
		curPayload, err := conn.request(callCtx, "config.get", map[string]any{}, false)
		if err != nil {
			return ConfigPatchResult{}, err
		}
		current, err := parseConfigGetResult(curPayload)
		if err != nil {
			return ConfigPatchResult{}, err
		}
		if current.Hash != res.Hash {
			return ConfigPatchResult{}, &OpenclawWireError{Code: "hash-mismatch", Message: "config changed before confirming the accepted revision was applied"}
		}
		if current.AppliedConfigHash == current.ConfigRevisionHash {
			return res, nil
		}
		waitTimer := time.NewTimer(1 * time.Second)
	waitLoop:
		for {
			select {
			case <-callCtx.Done():
				waitTimer.Stop()
				return ConfigPatchResult{}, &OpenclawWireError{Code: "timeout", Message: "config.patch applied revision timed out"}
			case <-waitTimer.C:
				break waitLoop
			case ev, ok := <-events:
				if !ok {
					waitTimer.Stop()
					return ConfigPatchResult{}, &OpenclawWireError{Code: "connect-failed", Message: "socket closed before config revision was applied"}
				}
				if ev.Event == "config.changed" {
					if pm, ok := ev.Payload.(map[string]any); ok {
						if h, _ := pm["hash"].(string); h == res.Hash {
							waitTimer.Stop()
							break waitLoop
						}
					}
				}
			}
		}
	}
}

func (w *wsGatewayRPCClient) ChannelsStatus(ctx context.Context) (any, error) {
	w.statusWaitMu.Lock()
	defer w.statusWaitMu.Unlock()
	w.statusMu.Lock()
	if w.statusClosed {
		w.statusMu.Unlock()
		return nil, &OpenclawWireError{Code: "connect-failed", Message: "gateway RPC client is closed"}
	}
	conn := w.statusConn
	w.statusMu.Unlock()

	if conn == nil || !conn.isOpen() {
		opened, err := w.openAndConnect(ctx)
		if err != nil {
			return nil, err
		}
		w.statusMu.Lock()
		if w.statusClosed {
			w.statusMu.Unlock()
			opened.close()
			return nil, &OpenclawWireError{Code: "connect-failed", Message: "gateway RPC client closed while connecting"}
		}
		w.statusConn = opened
		w.statusGen++
		conn = opened
		w.statusMu.Unlock()
	}

	callCtx, cancel := context.WithTimeout(ctx, w.callTimeout)
	defer cancel()
	res, err := conn.request(callCtx, "channels.status", map[string]any{}, false)
	if err != nil {
		var wire *OpenclawWireError
		if !errors.As(err, &wire) || wire.Code != "rpc-error" {
			w.statusMu.Lock()
			if w.statusConn == conn {
				w.statusConn = nil
			}
			w.statusMu.Unlock()
			conn.close()
		}
		return nil, err
	}
	return res, nil
}

// MattermostStatus runs only for wake readiness. Give it a private socket
// so a delayed probe cannot queue behind, block or evict required status RPCs.
func (w *wsGatewayRPCClient) MattermostStatus(ctx context.Context) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w.statusMu.Lock()
	closed := w.statusClosed
	w.statusMu.Unlock()
	if closed {
		return nil, &OpenclawWireError{Code: "connect-failed", Message: "gateway RPC client is closed"}
	}
	probeCtx, cancel := context.WithTimeout(ctx, min(w.callTimeout, wakeProbeTimeout))
	defer cancel()
	conn, err := w.connectGateway(probeCtx, true)
	if err != nil {
		return nil, err
	}
	defer conn.close()
	return conn.request(probeCtx, "channels.status", map[string]any{"channel": "mattermost"}, false)
}

func (w *wsGatewayRPCClient) ChannelsStatusConnectionGeneration() int64 {
	w.statusMu.Lock()
	defer w.statusMu.Unlock()
	return w.statusGen
}

func (w *wsGatewayRPCClient) ChannelsStop(ctx context.Context, channel, accountID string) error {
	payload, err := w.call(ctx, "channels.stop", map[string]any{"channel": channel, "accountId": accountID}, 0)
	if err != nil {
		return err
	}
	m, ok := payload.(map[string]any)
	if !ok || m["stopped"] != true {
		return &OpenclawWireError{Code: "invalid-response", Message: "channels.stop payload missing stopped: true"}
	}
	return nil
}

func (w *wsGatewayRPCClient) ChannelsStart(ctx context.Context, channel, accountID string) (bool, error) {
	settle, cancel := context.WithTimeout(ctx, channelStopSettleTimeout)
	defer cancel()
	for {
		started, stopping, err := w.startChannel(ctx, channel, accountID)
		if err != nil || !stopping {
			return started, err
		}
		if err := sleepCtx(settle, channelStopSettlePoll); err != nil {
			return false, fmt.Errorf("channel %s/%s is still stopping: %w", channel, accountID, err)
		}
	}
}

func (w *wsGatewayRPCClient) startChannel(ctx context.Context, channel, accountID string) (started, stopping bool, err error) {
	payload, err := w.call(ctx, "channels.start", map[string]any{"channel": channel, "accountId": accountID}, 0)
	if err != nil {
		return false, false, err
	}
	m, ok := payload.(map[string]any)
	if !ok {
		return false, false, &OpenclawWireError{Code: "invalid-response", Message: "channels.start returned non-object payload"}
	}
	started, ok = m["started"].(bool)
	if !ok {
		return false, false, &OpenclawWireError{Code: "invalid-response", Message: "channels.start payload missing boolean started"}
	}
	return started, asMap(m["outcome"])["reason"] == "stop-in-flight", nil
}

func (w *wsGatewayRPCClient) BrokerProfilesMaterialize(ctx context.Context, agentIDs []string) error {
	payload, err := w.call(ctx, "octogee.brokerProfiles.materialize", map[string]any{"agentIds": agentIDs}, 0)
	if err != nil {
		return err
	}
	if asMap(payload)["ok"] != true {
		return &OpenclawWireError{Code: "invalid-response", Message: "broker profile materialization was not acknowledged"}
	}
	return nil
}

func (w *wsGatewayRPCClient) SecretsReload(ctx context.Context) (SecretsReloadResult, error) {
	// OpenClaw joins overlapping reloads onto the first snapshot. A caller
	// that just wrote profiles needs a fresh snapshot even if the previous
	// caller stopped waiting before the gateway replied.
	select {
	case w.secretsReloadSem <- struct{}{}:
	case <-ctx.Done():
		return SecretsReloadResult{}, ctx.Err()
	}
	type result struct {
		value SecretsReloadResult
		err   error
	}
	done := make(chan result, 1)
	go func() {
		defer func() { <-w.secretsReloadSem }()
		if ctx.Err() != nil {
			return
		}
		// Keep the slot until the RPC settles under its own call timeout.
		value, err := w.reloadSecrets(ctx)
		done <- result{value, err}
	}()
	select {
	case r := <-done:
		return r.value, r.err
	case <-ctx.Done():
		return SecretsReloadResult{}, ctx.Err()
	}
}

// requestReload runs under secretsReloadSem. A lost response can leave the
// server reloading. The next success may have joined that older snapshot.
func (w *wsGatewayRPCClient) requestReload(ctx context.Context, conn *wsClientConn, deadline time.Time) (any, error) {
	// A dispatched reload outlives its caller, but not the RPC budget.
	wireCtx, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	defer cancel()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		payload, err := conn.request(wireCtx, "secrets.reload", map[string]any{}, false)
		if err != nil {
			var wire *OpenclawWireError
			if errors.As(err, &wire) && wire.replyLost {
				w.reloadUnsettled = true
			}
			return nil, err
		}
		if !w.reloadUnsettled {
			return payload, nil
		}
		w.reloadUnsettled = false
	}
}

func (w *wsGatewayRPCClient) reloadSecrets(ctx context.Context) (SecretsReloadResult, error) {
	payload, err := w.call(ctx, "secrets.reload", map[string]any{}, 0)
	if err != nil {
		return SecretsReloadResult{}, err
	}
	m, ok := payload.(map[string]any)
	if !ok || m == nil {
		return SecretsReloadResult{}, &OpenclawWireError{Code: "invalid-response", Message: "secrets.reload returned non-object payload"}
	}
	okVal, hasOK := m["ok"].(bool)
	if _, rawOKExists := m["ok"]; rawOKExists && !hasOK {
		return SecretsReloadResult{}, &OpenclawWireError{Code: "invalid-response", Message: "secrets.reload payload ok must be boolean"}
	}
	wc := 0
	if rawWC, exists := m["warningCount"]; exists {
		n, okNum := jsonNumberFloat(rawWC)
		if !okNum {
			return SecretsReloadResult{}, &OpenclawWireError{Code: "invalid-response", Message: "secrets.reload warningCount must be a number"}
		}
		wc = int(n)
	}
	return SecretsReloadResult{OK: okVal, WarningCount: wc}, nil
}

func (w *wsGatewayRPCClient) DegradedSecretsStatus(ctx context.Context) ([]DegradedSecretOwner, error) {
	payload, err := w.call(ctx, "status", map[string]any{"includeChannelSummary": false}, 0)
	if err != nil {
		return nil, err
	}
	m, ok := payload.(map[string]any)
	if !ok || m == nil {
		return nil, &OpenclawWireError{Code: "invalid-response", Message: "status payload missing object"}
	}
	rawOwners, ok := m["degradedSecretOwners"].([]any)
	if !ok {
		return nil, &OpenclawWireError{Code: "invalid-response", Message: "status payload missing valid degradedSecretOwners"}
	}
	out := make([]DegradedSecretOwner, 0, len(rawOwners))
	for _, raw := range rawOwners {
		om, ok := raw.(map[string]any)
		if !ok || om == nil {
			return nil, &OpenclawWireError{Code: "invalid-response", Message: "status payload missing valid degradedSecretOwners"}
		}
		kind, ok1 := om["ownerKind"].(string)
		oid, ok2 := om["ownerId"].(string)
		state, ok3 := om["state"].(string)
		reason, ok4 := om["reason"].(string)
		rawPaths, ok5 := om["paths"].([]any)
		if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || state != "unavailable" {
			return nil, &OpenclawWireError{Code: "invalid-response", Message: "status payload missing valid degradedSecretOwners"}
		}
		degState, _ := om["degradationState"].(string)
		paths := make([]string, 0, len(rawPaths))
		for _, p := range rawPaths {
			ps, ok := p.(string)
			if !ok {
				return nil, &OpenclawWireError{Code: "invalid-response", Message: "status payload missing valid degradedSecretOwners"}
			}
			paths = append(paths, ps)
		}
		out = append(out, DegradedSecretOwner{
			OwnerKind:        kind,
			OwnerID:          oid,
			State:            state,
			DegradationState: degState,
			Paths:            paths,
			Reason:           reason,
		})
	}
	return out, nil
}

func (w *wsGatewayRPCClient) GatewayRestartRequest(ctx context.Context, reason string, skipDeferral bool) (map[string]any, error) {
	params := map[string]any{"reason": reason}
	if skipDeferral {
		params["skipDeferral"] = true
	}
	payload, err := w.call(ctx, "gateway.restart.request", params, 0)
	if err != nil {
		return nil, err
	}
	m, ok := payload.(map[string]any)
	if !ok || m == nil || m["ok"] != true {
		return nil, &OpenclawWireError{Code: "invalid-response", Message: "gateway.restart.request returned malformed acknowledgement"}
	}
	return m, nil
}

func (w *wsGatewayRPCClient) ActiveSessions(ctx context.Context, agentID string) ([]GatewaySessionSummary, error) {
	params := map[string]any{
		"activeOnly":     true,
		"archived":       "all",
		"includeGlobal":  true,
		"includeUnknown": true,
	}
	if agentID != "" {
		params["agentId"] = agentID
	}
	payload, err := w.call(ctx, "sessions.list", params, 0)
	if err != nil {
		return nil, err
	}
	rawBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	var res GatewaySessionsListResult
	if err := json.Unmarshal(rawBytes, &res); err != nil || res.Sessions == nil {
		return nil, &OpenclawWireError{Code: "invalid-response", Message: "sessions.list returned invalid payload"}
	}
	return res.Sessions, nil
}

func (w *wsGatewayRPCClient) TerminalList(ctx context.Context) ([]GatewayTerminalSummary, error) {
	payload, err := w.call(ctx, "terminal.list", map[string]any{}, 0)
	if err != nil {
		return nil, err
	}
	rawBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	var wrapped struct {
		Sessions  []GatewayTerminalSummary `json:"sessions"`
		Terminals []GatewayTerminalSummary `json:"terminals"`
	}
	if err := json.Unmarshal(rawBytes, &wrapped); err == nil {
		if wrapped.Sessions != nil {
			return wrapped.Sessions, nil
		}
		if wrapped.Terminals != nil {
			return wrapped.Terminals, nil
		}
	}
	var direct []GatewayTerminalSummary
	if err := json.Unmarshal(rawBytes, &direct); err == nil {
		return direct, nil
	}
	return nil, &OpenclawWireError{Code: "invalid-response", Message: "terminal.list returned invalid payload"}
}

func (w *wsGatewayRPCClient) gatewaySuspension(ctx context.Context, method string, params map[string]any) (GatewaySuspension, error) {
	payload, err := w.call(ctx, method, params, 0)
	if err != nil {
		return GatewaySuspension{}, err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return GatewaySuspension{}, err
	}
	var result GatewaySuspension
	if json.Unmarshal(raw, &result) != nil || result.Status == "" {
		return result, &OpenclawWireError{Code: "invalid-response", Message: method + " returned invalid payload"}
	}
	return result, nil
}

func (w *wsGatewayRPCClient) GatewaySuspendPrepare(ctx context.Context, requestID string) (GatewaySuspension, error) {
	// OpenClaw's drain mode waits for writes but allows active turns.
	return w.gatewaySuspension(ctx, "gateway.suspend.prepare", map[string]any{
		"requestId": requestID, "terminalPolicy": "preserve", "drain": false,
	})
}

func (w *wsGatewayRPCClient) GatewaySuspendStatus(ctx context.Context, suspensionID string) (GatewaySuspension, error) {
	return w.gatewaySuspension(ctx, "gateway.suspend.status", map[string]any{"suspensionId": suspensionID})
}

func (w *wsGatewayRPCClient) GatewaySuspendResume(ctx context.Context, suspensionID string) error {
	payload, err := w.call(ctx, "gateway.suspend.resume", map[string]any{"suspensionId": suspensionID}, 0)
	if err != nil {
		return err
	}
	// A lease may already have expired while the host slept.
	if res := asMap(payload); res["ok"] != true || res["status"] != "running" {
		return &OpenclawWireError{Code: "invalid-response", Message: "gateway.suspend.resume did not confirm admission"}
	}
	return nil
}

func (w *wsGatewayRPCClient) ChannelsMattermostSuspend(ctx context.Context) (MattermostSuspendResult, error) {
	payload, err := w.call(ctx, "channels.mattermost.suspend", map[string]any{}, 0)
	if err != nil {
		return MattermostSuspendResult{}, err
	}
	rawBytes, err := json.Marshal(payload)
	if err != nil {
		return MattermostSuspendResult{}, err
	}
	var res MattermostSuspendResult
	if err := json.Unmarshal(rawBytes, &res); err != nil {
		return MattermostSuspendResult{}, &OpenclawWireError{Code: "invalid-response", Message: "channels.mattermost.suspend returned invalid payload"}
	}
	if res.LastSeenPostByChannel == nil {
		res.LastSeenPostByChannel = map[string]string{}
	}
	return res, nil
}

func (w *wsGatewayRPCClient) ChannelsMattermostResume(ctx context.Context, params MattermostResumeParams) (MattermostResumeResult, error) {
	lastSeen := params.LastSeenPostByChannel
	if lastSeen == nil {
		lastSeen = map[string]string{}
	}
	payload, err := w.call(ctx, "channels.mattermost.resume", map[string]any{
		"sinceMs":               params.SinceMs,
		"lastSeenPostByChannel": lastSeen,
		"immediateReconnect":    params.ImmediateReconnect,
	}, 0)
	if err != nil {
		return MattermostResumeResult{}, err
	}
	rawBytes, err := json.Marshal(payload)
	if err != nil {
		return MattermostResumeResult{}, err
	}
	var res MattermostResumeResult
	if err := json.Unmarshal(rawBytes, &res); err != nil {
		return MattermostResumeResult{}, &OpenclawWireError{Code: "invalid-response", Message: "channels.mattermost.resume returned invalid payload"}
	}
	return res, nil
}

func (w *wsGatewayRPCClient) DatabaseSuspend(ctx context.Context, checkpointWal bool) (DatabaseSuspendResult, error) {
	payload, err := w.call(ctx, "database.suspend", map[string]any{
		"checkpointWal": checkpointWal,
	}, 0)
	if err != nil {
		return DatabaseSuspendResult{}, err
	}
	rawBytes, err := json.Marshal(payload)
	if err != nil {
		return DatabaseSuspendResult{}, err
	}
	var res DatabaseSuspendResult
	if err := json.Unmarshal(rawBytes, &res); err != nil {
		return DatabaseSuspendResult{}, &OpenclawWireError{Code: "invalid-response", Message: "database.suspend returned invalid payload"}
	}
	return res, nil
}

func (w *wsGatewayRPCClient) DatabaseResume(ctx context.Context) (DatabaseResumeResult, error) {
	payload, err := w.call(ctx, "database.resume", map[string]any{}, 0)
	if err != nil {
		return DatabaseResumeResult{}, err
	}
	rawBytes, err := json.Marshal(payload)
	if err != nil {
		return DatabaseResumeResult{}, err
	}
	var res DatabaseResumeResult
	if err := json.Unmarshal(rawBytes, &res); err != nil {
		return DatabaseResumeResult{}, &OpenclawWireError{Code: "invalid-response", Message: "database.resume returned invalid payload"}
	}
	return res, nil
}

func (w *wsGatewayRPCClient) CronReconcileAfterSleep(ctx context.Context, sleptAtMs, wokeAtMs int64) (CronReconcileResult, error) {
	payload, err := w.call(ctx, "cron.reconcileAfterSleep", map[string]any{
		"sleptAtMs": sleptAtMs,
		"wokeAtMs":  wokeAtMs,
	}, 0)
	if err != nil {
		return CronReconcileResult{}, err
	}
	rawBytes, err := json.Marshal(payload)
	if err != nil {
		return CronReconcileResult{}, err
	}
	var res CronReconcileResult
	if err := json.Unmarshal(rawBytes, &res); err != nil {
		return CronReconcileResult{}, &OpenclawWireError{Code: "invalid-response", Message: "cron.reconcileAfterSleep returned invalid payload"}
	}
	return res, nil
}

func (w *wsGatewayRPCClient) SessionsReset(ctx context.Context, key, agentID, reason string) error {
	payload, err := w.call(ctx, "sessions.reset", map[string]any{
		"key":     key,
		"agentId": agentID,
		"reason":  reason,
	}, 0)
	if err != nil {
		return err
	}
	m, ok := payload.(map[string]any)
	if !ok || m["ok"] != true {
		return &OpenclawWireError{Code: "invalid-response", Message: "sessions.reset payload missing ok: true"}
	}
	return nil
}

func (w *wsGatewayRPCClient) SessionsAbort(ctx context.Context, key, agentID string) error {
	payload, err := w.call(ctx, "sessions.abort", map[string]any{
		"key":         key,
		"agentId":     agentID,
		"clearQueued": true,
	}, 0)
	if err != nil {
		return err
	}
	m, ok := payload.(map[string]any)
	if !ok || m["ok"] != true {
		return &OpenclawWireError{Code: "invalid-response", Message: "sessions.abort payload missing ok: true"}
	}
	return nil
}

func (w *wsGatewayRPCClient) SchedulerMigration(ctx context.Context, params map[string]any) (map[string]any, error) {
	payload, err := w.call(ctx, "cron.migration", params, 0)
	if err != nil {
		return nil, err
	}
	m, ok := payload.(map[string]any)
	if !ok || m == nil {
		return nil, &OpenclawWireError{Code: "invalid-response", Message: "cron.migration returned non-object payload"}
	}
	return m, nil
}

func (w *wsGatewayRPCClient) CronRequest(ctx context.Context, method string, params map[string]any) (any, error) {
	if !allowedScheduleTransferCron[method] {
		return nil, fmt.Errorf("cronRequest does not allow %s", method)
	}
	return w.call(ctx, method, params, 0)
}

func (w *wsGatewayRPCClient) CronJobCount(ctx context.Context, agentID string, includeDisabled bool) (int, error) {
	enabled := "enabled"
	if includeDisabled {
		enabled = "all"
	}
	payload, err := w.call(ctx, "cron.list", map[string]any{
		"agentId": agentID,
		"enabled": enabled,
		"compact": true,
		"limit":   1,
	}, 0)
	if err != nil {
		return 0, err
	}
	m, ok := payload.(map[string]any)
	if !ok || m == nil {
		return 0, &OpenclawWireError{Code: "invalid-response", Message: "cron.list returned non-object"}
	}
	n, ok := jsonNumberFloat(m["total"])
	if !ok || n < 0 {
		return 0, &OpenclawWireError{Code: "invalid-response", Message: "cron.list payload missing nonnegative total"}
	}
	return int(n), nil
}

func (w *wsGatewayRPCClient) CronAdd(ctx context.Context, spec map[string]any) (CronAddResult, error) {
	payload, err := w.call(ctx, "cron.add", spec, 0)
	if err != nil {
		return CronAddResult{}, err
	}
	m, ok := payload.(map[string]any)
	if !ok || m == nil {
		return CronAddResult{}, &OpenclawWireError{Code: "invalid-response", Message: "cron.add returned non-object payload"}
	}
	created, hasCreated := m["created"].(bool)
	job := m
	if hasCreated {
		if j, ok := m["job"].(map[string]any); ok {
			job = j
		}
	}
	id, _ := job["id"].(string)
	if id == "" {
		return CronAddResult{}, &OpenclawWireError{Code: "invalid-response", Message: "cron.add payload missing string id"}
	}
	return CronAddResult{ID: id, Created: created, Raw: m}, nil
}

func (w *wsGatewayRPCClient) WatchScheduleInventory(ctx context.Context, onChange func(event string)) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	conn, err := w.openAndConnect(ctx)
	if err != nil {
		return err
	}
	defer conn.close()
	events, unsub := conn.subscribeEvents()
	defer unsub()
	onChange("connected")
	for {
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-events:
			if !ok {
				return nil
			}
			if ev.Event == "cron.inventory.changed" || ev.Event == "config.changed" {
				onChange(ev.Event)
			}
		}
	}
}

func (w *wsGatewayRPCClient) AgentsCreate(ctx context.Context, params map[string]any) (string, error) {
	payload, err := w.call(ctx, "agents.create", params, 0)
	if err != nil {
		return "", err
	}
	m, ok := payload.(map[string]any)
	if !ok || m == nil || m["ok"] != true {
		return "", &OpenclawWireError{Code: "invalid-response", Message: "agents.create payload missing ok: true"}
	}
	agentID, _ := m["agentId"].(string)
	if agentID == "" {
		return "", &OpenclawWireError{Code: "invalid-response", Message: "agents.create payload missing string agentId"}
	}
	return agentID, nil
}

func (w *wsGatewayRPCClient) AgentsDelete(ctx context.Context, agentID string, deleteFiles bool) error {
	payload, err := w.call(ctx, "agents.delete", map[string]any{
		"agentId":     agentID,
		"deleteFiles": deleteFiles,
	}, 0)
	if err != nil {
		return err
	}
	m, ok := payload.(map[string]any)
	if !ok || m == nil || m["ok"] != true {
		return &OpenclawWireError{Code: "invalid-response", Message: "agents.delete payload missing ok: true"}
	}
	return nil
}

// A detached agent keeps its store: the receipt must report nothing removed.
func confirmsDetach(receipt map[string]any, agentID string) bool {
	purgeFailed, reported := receipt["purgeFailed"]
	failed, listsFailed := receipt["failed"].([]any)
	removed, listsRemoved := receipt["removed"].([]any)
	return receipt["ok"] == true && receipt["agentId"] == agentID &&
		(!reported || purgeFailed == false) &&
		listsFailed && len(failed) == 0 && listsRemoved && len(removed) == 0
}

func (w *wsGatewayRPCClient) AgentsDetach(ctx context.Context, agentID string) error {
	payload, err := w.call(ctx, "agents.detach", map[string]any{"agentId": agentID}, 0)
	if err != nil {
		return err
	}
	if receipt, _ := payload.(map[string]any); !confirmsDetach(receipt, agentID) {
		return &OpenclawWireError{Code: "invalid-response", Message: "agents.detach did not confirm completed store-preserving cleanup"}
	}
	return nil
}

func (w *wsGatewayRPCClient) AgentsDetachMany(ctx context.Context, agentIDs []string) error {
	payload, err := w.call(ctx, "agents.detachMany", map[string]any{"agentIds": agentIDs}, 0)
	if err != nil {
		return err
	}
	m, ok := payload.(map[string]any)
	if !ok || m == nil || m["ok"] != true {
		return &OpenclawWireError{Code: "invalid-response", Message: "agents.detachMany payload missing ok: true"}
	}
	results, ok := m["results"].([]any)
	if !ok || len(results) != len(agentIDs) {
		return &OpenclawWireError{Code: "invalid-response", Message: "agents.detachMany did not confirm every agent"}
	}
	for i, item := range results {
		if receipt, _ := item.(map[string]any); !confirmsDetach(receipt, agentIDs[i]) {
			return &OpenclawWireError{Code: "invalid-response", Message: "agents.detachMany did not confirm completed store-preserving cleanup for every agent"}
		}
	}
	return nil
}

func (w *wsGatewayRPCClient) AgentsRestoreMany(ctx context.Context, agents []GatewayRetainedAgentSpec) ([]map[string]any, error) {
	payload, err := w.call(ctx, "agents.restoreMany", map[string]any{"agents": agents}, 120*time.Second)
	if err != nil {
		return nil, err
	}
	m, ok := payload.(map[string]any)
	if !ok || m == nil || m["ok"] != true || m["reloadApplied"] != true {
		return nil, &OpenclawWireError{Code: "invalid-response", Message: "agents.restoreMany did not acknowledge retained roster"}
	}
	rawList, ok := m["agents"].([]any)
	if !ok || len(rawList) != len(agents) {
		return nil, &OpenclawWireError{Code: "invalid-response", Message: "agents.restoreMany receipt length mismatch"}
	}
	pending := slices.Clone(agents)
	out := make([]map[string]any, 0, len(rawList))
	for _, entry := range rawList {
		receipt, _ := entry.(map[string]any)
		i := slices.IndexFunc(pending, func(agent GatewayRetainedAgentSpec) bool {
			return receipt["agentId"] == agent.AgentID && receipt["name"] == agent.Name && receipt["workspace"] == agent.Workspace &&
				receipt["storeId"] == agent.StoreID && receipt["schema"] == agent.Schema
		})
		if i < 0 {
			return nil, &OpenclawWireError{Code: "invalid-response", Message: "agents.restoreMany did not acknowledge the exact retained roster"}
		}
		pending = slices.Delete(pending, i, i+1)
		out = append(out, receipt)
	}
	return out, nil
}

func (w *wsGatewayRPCClient) IsGatewayUp(ctx context.Context, timeout time.Duration) bool {
	if timeout <= 0 {
		timeout = w.connectTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, err := w.openAndConnect(probeCtx)
	if err != nil {
		return false
	}
	conn.close()
	return true
}

func (w *wsGatewayRPCClient) Close() error {
	w.statusMu.Lock()
	w.statusClosed = true
	conn := w.statusConn
	w.statusConn = nil
	w.statusMu.Unlock()
	if conn != nil {
		conn.close()
	}

	w.rpcMu.Lock()
	w.rpcClosed = true
	rpcConn := w.rpcConn
	w.rpcConn = nil
	w.rpcMu.Unlock()
	if rpcConn != nil {
		rpcConn.close()
	}
	return nil
}

type systemConfigMutationGatedRPC struct {
	GatewayRPCClient
	openclawDir string
}

func WrapSystemConfigMutationGatedRPC(inner GatewayRPCClient, openclawDir string) GatewayRPCClient {
	return &systemConfigMutationGatedRPC{
		GatewayRPCClient: inner,
		openclawDir:      openclawDir,
	}
}

func (s *systemConfigMutationGatedRPC) acquireLease(ctx context.Context) (*sysconfiglease.SyncLease, error) {
	lease, err := sysconfiglease.AcquireSyncLease(sysconfiglease.SyncLeaseOptions{OpenClawDir: s.openclawDir})
	if err != nil {
		return nil, err
	}
	for _, delay := range systemConfigMutationDelays {
		if lease != nil {
			return lease, nil
		}
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
		lease, err = sysconfiglease.AcquireSyncLease(sysconfiglease.SyncLeaseOptions{OpenClawDir: s.openclawDir})
		if err != nil {
			return nil, err
		}
	}
	if lease == nil {
		return nil, errors.New("system config mutation unavailable: writer-lock-busy")
	}
	return lease, nil
}

func (s *systemConfigMutationGatedRPC) ConfigApply(ctx context.Context, config any, baseHash string) (ConfigPatchResult, error) {
	lease, err := s.acquireLease(ctx)
	if err != nil {
		return ConfigPatchResult{}, err
	}
	defer func() { _ = lease.Release() }()
	return s.GatewayRPCClient.ConfigApply(ctx, config, baseHash)
}

func (s *systemConfigMutationGatedRPC) ConfigPatch(ctx context.Context, patch any, baseHash string, replacePaths []string) (ConfigPatchResult, error) {
	lease, err := s.acquireLease(ctx)
	if err != nil {
		return ConfigPatchResult{}, err
	}
	defer func() { _ = lease.Release() }()
	return s.GatewayRPCClient.ConfigPatch(ctx, patch, baseHash, replacePaths)
}

func (s *systemConfigMutationGatedRPC) ConfigPatchAndWaitForChange(ctx context.Context, patch any, baseHash string, replacePaths []string) (ConfigPatchResult, error) {
	lease, err := s.acquireLease(ctx)
	if err != nil {
		return ConfigPatchResult{}, err
	}
	defer func() { _ = lease.Release() }()
	return s.GatewayRPCClient.ConfigPatchAndWaitForChange(ctx, patch, baseHash, replacePaths)
}

func CreateFleetControllerMutationGatedRPC(openclawDir string, opts GatewayRPCOptions) GatewayRPCClient {
	if opts.ConnectTimeout == 0 {
		opts.ConnectTimeout = ConfigReloadDeadline
	}
	if opts.CallTimeout == 0 {
		opts.CallTimeout = FleetControllerMutationCallTimeout
	}
	opts.AllowLegacyGatewayTokenFallback = true
	return WrapSystemConfigMutationGatedRPC(NewGatewayRPCClient(opts), openclawDir)
}

var validChannelIDRe = regexp.MustCompile(`^[a-z0-9]{26}$`)

func DefaultAgentAutomationDefinition(slug, coachChannelID string) (map[string]any, error) {
	if !validChannelIDRe.MatchString(coachChannelID) {
		return nil, fmt.Errorf("agent automation for %s requires its workspace private agent channel ID", slug)
	}
	agentID := "octogee-" + slug + "-coach"
	return map[string]any{
		"declarationKey": fmt.Sprintf("octogee:coach-monitor:%s", agentID),
		"name":           fmt.Sprintf("Proactive check (%s)", agentID),
		"agentId":        agentID,
		"enabled":        true,
		"schedule":       map[string]any{"kind": "every", "everyMs": 30 * 60 * 1000},
		"sessionTarget":  fmt.Sprintf("session:agent:%s:main", agentID),
		"sessionKey":     fmt.Sprintf("agent:%s:main", agentID),
		"wakeMode":       "now",
		"idleOnly":       true,
		"payload": map[string]any{
			"kind":               "agentTurn",
			"message":            "Review your automation scratch checklist and relevant session context. Do not infer or repeat old tasks from prior conversations. Take useful action only when needed. Use NO_REPLY when there is nothing to tell the user.",
			"skipIfScratchEmpty": true,
		},
		"delivery": map[string]any{
			"mode":      "announce",
			"channel":   "mattermost",
			"accountId": slug + "-coach",
			"to":        "channel:" + coachChannelID,
		},
	}, nil
}

func ProvisionDefaultAgentAutomation(ctx context.Context, rpc GatewayRPCClient, slug, coachChannelID string) (CronAddResult, error) {
	spec, err := DefaultAgentAutomationDefinition(slug, coachChannelID)
	if err != nil {
		return CronAddResult{}, err
	}
	job, err := rpc.CronAdd(ctx, spec)
	if err != nil {
		return CronAddResult{}, err
	}
	written, err := rpc.CronRequest(ctx, "cron.scratch.set", map[string]any{
		"id":               job.ID,
		"content":          "",
		"expectedRevision": 0,
	})
	if err != nil {
		return CronAddResult{}, err
	}
	wm, _ := written.(map[string]any)
	if wm != nil && wm["ok"] == true {
		return job, nil
	}
	if !job.Created && wm != nil && wm["ok"] == false && wm["reason"] == "revision-conflict" {
		return job, nil
	}
	return CronAddResult{}, &OpenclawWireError{Code: "invalid-response", Message: fmt.Sprintf("cron.scratch.set did not seed an empty scratch for %s", job.ID)}
}

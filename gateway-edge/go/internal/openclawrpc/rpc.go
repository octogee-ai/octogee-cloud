package openclawrpc

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

const (
	OpenClawProtocolVersion        = 4
	GatewayTokenPlaceholder        = "placeholder-awaiting-gateway-boot"
	DefaultOpenClawDeviceTokenPath = "/var/run/octogee/openclaw-device-auth/token"
	DefaultConnectTimeout          = 30 * time.Second
	DefaultCallTimeout             = 30 * time.Second
	OpenClawProxyUserHeader        = "x-octogee-user"
	OpenClawProxyAttestHeader      = "x-octogee-proxy"
	OpenClawProxyAttestValue       = "1"
	OpenClawControlUIClientID      = "openclaw-control-ui"
	OpenClawControlUIClientMode    = "ui"
	OpenClawEdgeServiceIdentity    = "svc:gateway-edge"
)

var FullOperatorScopes = []string{
	"operator.admin",
	"operator.read",
	"operator.write",
	"operator.approvals",
	"operator.questions",
	"operator.pairing",
}

var FullAccessDeviceScopes = []string{
	"operator.admin",
	"operator.approvals",
	"operator.questions",
	"operator.read",
	"operator.talk.secrets",
	"operator.write",
}

type WireErrorCode string

const (
	ErrCodeConnectFailed   WireErrorCode = "connect-failed"
	ErrCodeAuthFailed      WireErrorCode = "auth-failed"
	ErrCodeHashMismatch    WireErrorCode = "hash-mismatch"
	ErrCodeInvalidPatch    WireErrorCode = "invalid-patch"
	ErrCodeTimeout         WireErrorCode = "timeout"
	ErrCodeInvalidResponse WireErrorCode = "invalid-response"
	ErrCodeRPCError        WireErrorCode = "rpc-error"
)

type WireError struct {
	Code    WireErrorCode
	Message string
	Details map[string]any
	cause   error // Preserve local transport errors without exposing them on the wire.
}

func (e *WireError) Unwrap() error { return e.cause }

func (e *WireError) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

type DeviceIdentity struct {
	DeviceID      string
	PublicKeyPEM  string
	PrivateKeyPEM string
}

func rawEd25519PublicKey(pub ed25519.PublicKey) []byte {
	return []byte(pub)
}

func fingerprintPublicKey(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(rawEd25519PublicKey(pub))
	return hex.EncodeToString(sum[:])
}

func identityFromEd25519(priv ed25519.PrivateKey) (DeviceIdentity, error) {
	pub := priv.Public().(ed25519.PublicKey)
	pubDER, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return DeviceIdentity{}, err
	}
	privDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return DeviceIdentity{}, err
	}
	pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))
	privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER}))
	return DeviceIdentity{
		DeviceID:      fingerprintPublicKey(pub),
		PublicKeyPEM:  pubPEM,
		PrivateKeyPEM: privPEM,
	}, nil
}

func GenerateIdentity() (DeviceIdentity, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return DeviceIdentity{}, err
	}
	return identityFromEd25519(priv)
}

var (
	defaultIdentityMu sync.Mutex
	defaultIdentity   *DeviceIdentity
)

func DefaultDeviceIdentity() (DeviceIdentity, error) {
	defaultIdentityMu.Lock()
	defer defaultIdentityMu.Unlock()
	if defaultIdentity != nil {
		return *defaultIdentity, nil
	}
	id, err := GenerateIdentity()
	if err != nil {
		return DeviceIdentity{}, err
	}
	defaultIdentity = &id
	return id, nil
}

func DeriveDeviceIdentity(secret []byte, subject string) (DeviceIdentity, error) {
	if len(secret) == 0 {
		return DeviceIdentity{}, errors.New("device identity derivation requires a non-empty secret")
	}
	if strings.TrimSpace(subject) == "" {
		return DeviceIdentity{}, errors.New("device identity derivation requires a subject")
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(subject))
	seed := mac.Sum(nil)
	priv := ed25519.NewKeyFromSeed(seed)
	return identityFromEd25519(priv)
}

func PublicKeyRawBase64URLFromPEM(pubPEM string) (string, error) {
	block, _ := pem.Decode([]byte(pubPEM))
	if block == nil {
		return "", errors.New("invalid public key PEM")
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return "", err
	}
	ed, ok := pub.(ed25519.PublicKey)
	if !ok {
		return "", errors.New("expected Ed25519 public key")
	}
	return base64.RawURLEncoding.EncodeToString(ed), nil
}

type DeviceAuthPayloadV3Params struct {
	DeviceID     string
	ClientID     string
	ClientMode   string
	Role         string
	Scopes       []string
	SignedAtMs   int64
	Token        string
	Nonce        string
	Platform     string
	DeviceFamily string
}

func normalizeDeviceMeta(v string) string {
	return strings.ToLower(strings.TrimSpace(v))
}

func BuildDeviceAuthPayloadV3(p DeviceAuthPayloadV3Params) string {
	return strings.Join([]string{
		"v3",
		p.DeviceID,
		p.ClientID,
		p.ClientMode,
		p.Role,
		strings.Join(p.Scopes, ","),
		strconv.FormatInt(p.SignedAtMs, 10),
		p.Token,
		p.Nonce,
		normalizeDeviceMeta(p.Platform),
		normalizeDeviceMeta(p.DeviceFamily),
	}, "|")
}

func SignDevicePayload(privPEM, payload string) (string, error) {
	block, _ := pem.Decode([]byte(privPEM))
	if block == nil {
		return "", errors.New("invalid private key PEM")
	}
	privAny, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return "", err
	}
	priv, ok := privAny.(ed25519.PrivateKey)
	if !ok {
		return "", errors.New("expected Ed25519 private key")
	}
	sig := ed25519.Sign(priv, []byte(payload))
	return base64.RawURLEncoding.EncodeToString(sig), nil
}

type SignedDevicePayload struct {
	ID        string `json:"id"`
	PublicKey string `json:"publicKey"`
	Signature string `json:"signature"`
	SignedAt  int64  `json:"signedAt"`
	Nonce     string `json:"nonce"`
}

type SignConnectDeviceParams struct {
	Identity     DeviceIdentity
	ClientID     string
	ClientMode   string
	Role         string
	Scopes       []string
	Nonce        string
	Token        string
	Platform     string
	DeviceFamily string
	SignedAtMs   int64
}

func SignConnectDevice(p SignConnectDeviceParams) (SignedDevicePayload, error) {
	signedAt := p.SignedAtMs
	if signedAt == 0 {
		signedAt = time.Now().UnixMilli()
	}
	payload := BuildDeviceAuthPayloadV3(DeviceAuthPayloadV3Params{
		DeviceID:     p.Identity.DeviceID,
		ClientID:     p.ClientID,
		ClientMode:   p.ClientMode,
		Role:         p.Role,
		Scopes:       p.Scopes,
		SignedAtMs:   signedAt,
		Token:        p.Token,
		Nonce:        p.Nonce,
		Platform:     p.Platform,
		DeviceFamily: p.DeviceFamily,
	})
	pubB64, err := PublicKeyRawBase64URLFromPEM(p.Identity.PublicKeyPEM)
	if err != nil {
		return SignedDevicePayload{}, err
	}
	sig, err := SignDevicePayload(p.Identity.PrivateKeyPEM, payload)
	if err != nil {
		return SignedDevicePayload{}, err
	}
	return SignedDevicePayload{
		ID:        p.Identity.DeviceID,
		PublicKey: pubB64,
		Signature: sig,
		SignedAt:  signedAt,
		Nonce:     p.Nonce,
	}, nil
}

func OpenClawDeviceSubject(gatewayID, uid string) string {
	return "octogee-openclaw-device:v3:" + gatewayID + ":" + uid
}

func IsPerUserControlIdentity(getenv func(string) string) bool {
	if getenv == nil {
		getenv = os.Getenv
	}
	return strings.TrimSpace(getenv("OPENCLAW_CONTROL_IDENTITY")) == "per-user"
}

func OpenClawProxyOrigin(getenv func(string) string) (string, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	raw := strings.TrimSpace(getenv("API_PUBLIC_URL"))
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.Host == "" {
		return "", errors.New("per-user proxy authentication requires API_PUBLIC_URL to be an HTTP(S) origin")
	}
	return u.Scheme + "://" + u.Host, nil
}

func OpenClawProxyIdentityHeaders(user, clientAddress, forwardedProto, forwardedHost string) (http.Header, error) {
	u := strings.TrimSpace(user)
	if u == "" || len(u) > 256 || strings.ContainsAny(u, "\r\n") {
		return nil, errors.New("proxy identity user must be a single non-empty header line")
	}
	if forwardedProto == "" {
		forwardedProto = "https"
	}
	h := make(http.Header)
	h.Set(OpenClawProxyUserHeader, u)
	h.Set(OpenClawProxyAttestHeader, OpenClawProxyAttestValue)
	if clientAddress != "" {
		h.Set("X-Forwarded-For", clientAddress)
	}
	h.Set("X-Forwarded-Proto", forwardedProto)
	if forwardedHost != "" {
		h.Set("X-Forwarded-Host", forwardedHost)
	}
	return h, nil
}

type AuthSource string

const (
	AuthSourceDeviceTokenFile AuthSource = "device-token-file"
	AuthSourceLegacyToken     AuthSource = "legacy-token"
	AuthSourceTrustedProxy    AuthSource = "trusted-proxy"
)

type GatewayOpenClawAuth struct {
	Source      AuthSource
	Token       string
	DeviceToken string
}

type TokenCache struct {
	mu      sync.Mutex
	now     func() time.Time
	entries map[string]cachedTokenEntry
}

type cachedTokenEntry struct {
	token       string
	fetchedAtMs int64
}

func NewTokenCache() *TokenCache {
	return NewTokenCacheWithNow(nil)
}

func NewTokenCacheWithNow(now func() time.Time) *TokenCache {
	if now == nil {
		now = time.Now
	}
	return &TokenCache{
		now:     now,
		entries: make(map[string]cachedTokenEntry),
	}
}

func (c *TokenCache) nowMs() int64 {
	if c.now != nil {
		return c.now().UnixMilli()
	}
	return time.Now().UnixMilli()
}

func (c *TokenCache) Get(gatewayID string) (string, bool) {
	if c == nil {
		return "", false
	}
	nowMs := c.nowMs()
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[gatewayID]
	if !ok || nowMs < e.fetchedAtMs || nowMs-e.fetchedAtMs >= int64((30*time.Second)/time.Millisecond) {
		delete(c.entries, gatewayID)
		return "", false
	}
	return e.token, true
}

func (c *TokenCache) Set(gatewayID, token string) {
	if c == nil {
		return
	}
	nowMs := c.nowMs()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= 128 {
		for k := range c.entries {
			delete(c.entries, k)
			break
		}
	}
	c.entries[gatewayID] = cachedTokenEntry{token: token, fetchedAtMs: nowMs}
}

func (c *TokenCache) Invalidate(gatewayID string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	delete(c.entries, gatewayID)
	c.mu.Unlock()
}

func (c *TokenCache) Flush() {
	if c == nil {
		return
	}
	c.mu.Lock()
	clear(c.entries)
	c.mu.Unlock()
}

type GatewayTokenOptions struct {
	GatewayID           string
	ProjectID           string
	SkipCache           bool
	AllowLegacyFallback bool
	DeviceTokenPath     string
	Cache               *TokenCache
	SecretFetcher       func(ctx context.Context, secretName string) (string, error)
	Getenv              func(string) string
}

func resolveDeviceTokenPath(override string, getenv func(string) string) string {
	if override != "" {
		return override
	}
	if getenv != nil {
		if v := strings.TrimSpace(getenv("OPENCLAW_GATEWAY_DEVICE_TOKEN_PATH")); v != "" {
			return v
		}
	}
	return DefaultOpenClawDeviceTokenPath
}

func FetchGatewayToken(ctx context.Context, opts GatewayTokenOptions) (string, error) {
	if !auth.IsValidGatewayID(opts.GatewayID) {
		return "", &WireError{Code: ErrCodeInvalidResponse, Message: fmt.Sprintf("invalid gatewayId %q", opts.GatewayID)}
	}
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	projectID := opts.ProjectID
	if projectID == "" {
		projectID = getenv("GCP_PROJECT_ID")
	}
	if projectID == "" {
		projectID = getenv("GOOGLE_CLOUD_PROJECT")
	}
	envToken := getenv("OPENCLAW_GATEWAY_TOKEN")
	if getenv("GATEWAY_ID") == opts.GatewayID && envToken != "" {
		return envToken, nil
	}
	if projectID == "" {
		if envToken != "" {
			return envToken, nil
		}
		return "", errors.New("GCP_PROJECT_ID unset and OPENCLAW_GATEWAY_TOKEN unset")
	}
	if !opts.SkipCache {
		if tok, ok := opts.Cache.Get(opts.GatewayID); ok {
			return tok, nil
		}
	}
	if opts.SecretFetcher == nil {
		if envToken != "" {
			return envToken, nil
		}
		return "", errors.New("secret fetcher unavailable")
	}
	secretName := fmt.Sprintf("projects/%s/secrets/gateway-auth-token-%s/versions/latest", projectID, opts.GatewayID)
	tok, err := opts.SecretFetcher(ctx, secretName)
	if err != nil {
		if envToken != "" {
			return envToken, nil
		}
		return "", err
	}
	if strings.TrimSpace(tok) == "" || tok == GatewayTokenPlaceholder {
		return "", fmt.Errorf("secret %s returned empty or placeholder token", secretName)
	}
	opts.Cache.Set(opts.GatewayID, tok)
	return tok, nil
}

func FetchGatewayAuth(ctx context.Context, opts GatewayTokenOptions) (GatewayOpenClawAuth, error) {
	if !auth.IsValidGatewayID(opts.GatewayID) {
		return GatewayOpenClawAuth{}, &WireError{Code: ErrCodeInvalidResponse, Message: "invalid gatewayId"}
	}
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	if IsPerUserControlIdentity(getenv) && getenv("GATEWAY_ID") == opts.GatewayID {
		return GatewayOpenClawAuth{Source: AuthSourceTrustedProxy}, nil
	}
	devPath := resolveDeviceTokenPath(opts.DeviceTokenPath, getenv)
	if b, err := os.ReadFile(devPath); err == nil {
		if tok := strings.TrimSpace(string(b)); tok != "" {
			return GatewayOpenClawAuth{Source: AuthSourceDeviceTokenFile, DeviceToken: tok}, nil
		}
	}
	if !opts.AllowLegacyFallback {
		return GatewayOpenClawAuth{}, fmt.Errorf("openclaw device token unavailable at %s and legacy fallback disabled", devPath)
	}
	tok, err := FetchGatewayToken(ctx, opts)
	if err != nil {
		return GatewayOpenClawAuth{}, err
	}
	return GatewayOpenClawAuth{Source: AuthSourceLegacyToken, Token: tok}, nil
}

func PersistGatewayDeviceToken(token, deviceTokenPath string, getenv func(string) string) error {
	tok := strings.TrimSpace(token)
	if tok == "" {
		return nil
	}
	p := resolveDeviceTokenPath(deviceTokenPath, getenv)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(tok+"\n"), 0o600)
}

func ClearGatewayDeviceToken(deviceTokenPath string, getenv func(string) string) {
	p := resolveDeviceTokenPath(deviceTokenPath, getenv)
	_ = os.Remove(p)
}

type UpstreamParams struct {
	URL            string
	Token          string
	BootstrapToken string
	DeviceToken    string
	ProxyHeaders   http.Header
	// Only a native workspace user supplies a device on a proxy connection.
	// The service proxy also has an Identity, but does not use it here.
	nativeProxyDevice *DeviceIdentity
	Identity          DeviceIdentity
	Scopes            []string
	Caps              []string
	Timeout           time.Duration
	DialContext       func(ctx context.Context, network, addr string) (net.Conn, error)
	OnDeviceToken     func(deviceToken, role string, scopes []string) error
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

type wireEnvelope struct {
	Type    string          `json:"type"`
	ID      string          `json:"id"`
	Method  string          `json:"method"`
	Event   string          `json:"event"`
	OK      bool            `json:"ok"`
	Payload json.RawMessage `json:"payload"`
	Error   *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Details any    `json:"details"`
	} `json:"error"`
}

func OpenUpstream(ctx context.Context, p UpstreamParams) (*ws.Conn, json.RawMessage, error) {
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = DefaultConnectTimeout
	}
	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	wsURL := p.URL
	if strings.HasPrefix(wsURL, "https:") {
		wsURL = "wss:" + strings.TrimPrefix(wsURL, "https:")
	} else if strings.HasPrefix(wsURL, "http:") {
		wsURL = "ws:" + strings.TrimPrefix(wsURL, "http:")
	}
	conn, _, err := ws.Dial(dialCtx, wsURL, ws.DialOptions{
		Headers:          p.ProxyHeaders,
		HandshakeTimeout: timeout,
		DialContext:      p.DialContext,
		MaxPayloadBytes:  25 * 1024 * 1024,
	})
	if err != nil {
		return nil, nil, &WireError{Code: ErrCodeConnectFailed, Message: err.Error(), cause: err}
	}
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	var nonce string
	for {
		op, data, err := conn.ReadMessage()
		if err != nil {
			conn.Terminate()
			return nil, nil, &WireError{Code: ErrCodeConnectFailed, Message: "socket closed before connect.challenge arrived", cause: err}
		}
		if op != ws.OpcodeText {
			continue
		}
		var env wireEnvelope
		if json.Unmarshal(data, &env) == nil && env.Type == "event" && env.Event == "connect.challenge" {
			var ch struct {
				Nonce string `json:"nonce"`
			}
			if json.Unmarshal(env.Payload, &ch) == nil && ch.Nonce != "" {
				nonce = ch.Nonce
				break
			}
			conn.Terminate()
			return nil, nil, &WireError{Code: ErrCodeInvalidResponse, Message: "connect.challenge event has no string nonce"}
		}
	}

	scopes := p.Scopes
	if len(scopes) == 0 {
		scopes = FullOperatorScopes
	}
	var params map[string]any
	if p.ProxyHeaders != nil {
		params = map[string]any{
			"minProtocol": OpenClawProtocolVersion,
			"maxProtocol": OpenClawProtocolVersion,
			"client": map[string]any{
				"id":          OpenClawControlUIClientID,
				"displayName": "octogee-chat-proxy",
				"version":     "1.0.0",
				"platform":    runtime.GOOS,
				"mode":        "backend",
			},
			"role": "operator",
		}
		if p.nativeProxyDevice != nil {
			signed, err := SignConnectDevice(SignConnectDeviceParams{
				Identity: *p.nativeProxyDevice, ClientID: OpenClawControlUIClientID,
				ClientMode: "backend", Role: "operator", Scopes: scopes,
				Nonce: nonce, Platform: runtime.GOOS,
			})
			if err != nil {
				conn.Terminate()
				return nil, nil, &WireError{Code: ErrCodeConnectFailed, Message: err.Error()}
			}
			params["scopes"] = scopes
			params["device"] = signed
		}
	} else {
		tok := p.DeviceToken
		if tok == "" {
			tok = p.BootstrapToken
		}
		if tok == "" {
			tok = p.Token
		}
		signed, err := SignConnectDevice(SignConnectDeviceParams{
			Identity:   p.Identity,
			ClientID:   "gateway-client",
			ClientMode: "backend",
			Role:       "operator",
			Scopes:     scopes,
			Nonce:      nonce,
			Token:      tok,
			Platform:   runtime.GOOS,
		})
		if err != nil {
			conn.Terminate()
			return nil, nil, &WireError{Code: ErrCodeConnectFailed, Message: err.Error()}
		}
		var authObj map[string]any
		switch {
		case p.DeviceToken != "":
			authObj = map[string]any{"deviceToken": p.DeviceToken}
		case p.BootstrapToken != "":
			authObj = map[string]any{"bootstrapToken": p.BootstrapToken}
		case p.Token != "":
			authObj = map[string]any{"token": p.Token}
		}
		params = map[string]any{
			"minProtocol": OpenClawProtocolVersion,
			"maxProtocol": OpenClawProtocolVersion,
			"client": map[string]any{
				"id":          "gateway-client",
				"displayName": "octogee-chat-proxy",
				"version":     "1.0.0",
				"platform":    runtime.GOOS,
				"mode":        "backend",
			},
			"role":   "operator",
			"scopes": scopes,
			"device": signed,
		}
		if authObj != nil {
			params["auth"] = authObj
		}
	}
	if len(p.Caps) > 0 {
		params["caps"] = p.Caps
	}

	reqID := newUUID()
	reqBytes, _ := json.Marshal(map[string]any{
		"type":   "req",
		"id":     reqID,
		"method": "connect",
		"params": params,
	})
	if err := conn.WriteText(string(reqBytes)); err != nil {
		conn.Terminate()
		return nil, nil, &WireError{Code: ErrCodeConnectFailed, Message: err.Error(), cause: err}
	}
	for {
		op, data, err := conn.ReadMessage()
		if err != nil {
			conn.Terminate()
			return nil, nil, &WireError{Code: ErrCodeConnectFailed, Message: "socket closed before connect response", cause: err}
		}
		if op != ws.OpcodeText {
			continue
		}
		var env wireEnvelope
		if json.Unmarshal(data, &env) == nil && env.Type == "res" && env.ID == reqID {
			if !env.OK {
				conn.Terminate()
				msg := "gateway error"
				code := "UNKNOWN"
				var details any
				if env.Error != nil {
					if env.Error.Message != "" {
						msg = env.Error.Message
					}
					if env.Error.Code != "" {
						code = env.Error.Code
					}
					details = env.Error.Details
				}
				return nil, nil, &WireError{
					Code:    ErrCodeAuthFailed,
					Message: msg,
					Details: map[string]any{"serverCode": code, "details": details},
				}
			}
			_ = conn.SetReadDeadline(time.Time{})
			if p.OnDeviceToken != nil {
				var hello struct {
					Auth *struct {
						DeviceToken string   `json:"deviceToken"`
						Role        string   `json:"role"`
						Scopes      []string `json:"scopes"`
					} `json:"auth"`
				}
				if json.Unmarshal(env.Payload, &hello) == nil && hello.Auth != nil && strings.TrimSpace(hello.Auth.DeviceToken) != "" {
					if err := p.OnDeviceToken(hello.Auth.DeviceToken, hello.Auth.Role, hello.Auth.Scopes); err != nil {
						conn.Terminate()
						return nil, nil, err
					}
				}
			}
			return conn, env.Payload, nil
		}
	}
}

var (
	agentNotFoundRe        = regexp.MustCompile(`^agent "[^"]*" not found$`)
	agentAlreadyExistsRe   = regexp.MustCompile(`^agent "[^"]*" already exists$`)
	agentDeletionPendingRe = regexp.MustCompile(`^agent "([^"]*)" deletion cleanup is still pending$`)
	gatewayRestartReqRe    = regexp.MustCompile(`recovery restart is required|\(applied-restart-required\)`)
	agentDeletionDrainRe   = regexp.MustCompile(`(?i)timed out waiting for agent "[^"]+" (?:to drain|deletion preparation)`)
)

func IsAgentAlreadyExistsRPCError(err error) bool {
	var we *WireError
	return errors.As(err, &we) && we.Code == ErrCodeRPCError && agentAlreadyExistsRe.MatchString(we.Message)
}

func IsAgentDeletionPendingRPCError(err error, agentID string) bool {
	var we *WireError
	if !errors.As(err, &we) || we.Code != ErrCodeRPCError {
		return false
	}
	m := agentDeletionPendingRe.FindStringSubmatch(we.Message)
	return len(m) == 2 && m[1] == agentID
}

func IsAgentNotFoundRPCError(err error) bool {
	var we *WireError
	return errors.As(err, &we) && we.Code == ErrCodeRPCError && agentNotFoundRe.MatchString(we.Message)
}

func IsGatewayRestartRequiredRPCError(err error) bool {
	var we *WireError
	if !errors.As(err, &we) || we.Code != ErrCodeRPCError {
		return false
	}
	sc, _ := we.Details["serverCode"].(string)
	return sc == "UNAVAILABLE" && gatewayRestartReqRe.MatchString(we.Message)
}

func IsAgentDeletionDrainingRPCError(err error) bool {
	var we *WireError
	if !errors.As(err, &we) || we.Code != ErrCodeRPCError {
		return false
	}
	sc, _ := we.Details["serverCode"].(string)
	return sc == "UNAVAILABLE" && agentDeletionDrainRe.MatchString(we.Message)
}

type UpstreamCallResult struct {
	OK     bool
	Result json.RawMessage
	Reason string
	Error  *UpstreamRPCError
	cause  error
}

type UpstreamRPCError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Details any    `json:"details,omitempty"`
}

type pendingCall struct {
	ch chan UpstreamCallResult
}

type MultiplexClient struct {
	mu          sync.Mutex
	conn        *ws.Conn
	connecting  chan struct{}
	closed      bool
	gen         int64
	pending     map[string]*pendingCall
	eventSubMu  sync.Mutex
	eventSubs   map[int64]func(event string, payload json.RawMessage)
	nextSubID   int64
	dial        func(ctx context.Context) (*ws.Conn, error)
	callTimeout time.Duration
}

type MultiplexClientOptions struct {
	Dial        func(ctx context.Context) (*ws.Conn, error)
	CallTimeout time.Duration
}

func NewMultiplexClient(opts MultiplexClientOptions) *MultiplexClient {
	timeout := opts.CallTimeout
	if timeout <= 0 {
		timeout = DefaultCallTimeout
	}
	return &MultiplexClient{
		pending:     make(map[string]*pendingCall),
		eventSubs:   make(map[int64]func(event string, payload json.RawMessage)),
		dial:        opts.Dial,
		callTimeout: timeout,
	}
}

func AttachUpstreamRPCClient(conn *ws.Conn, timeout time.Duration) *MultiplexClient {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	mc := &MultiplexClient{
		conn:        conn,
		pending:     make(map[string]*pendingCall),
		eventSubs:   make(map[int64]func(event string, payload json.RawMessage)),
		callTimeout: timeout,
	}
	go mc.readLoop(conn)
	return mc
}

func (m *MultiplexClient) SubscribeEvents(fn func(event string, payload json.RawMessage)) func() {
	m.eventSubMu.Lock()
	m.nextSubID++
	id := m.nextSubID
	m.eventSubs[id] = fn
	m.eventSubMu.Unlock()
	return func() {
		m.eventSubMu.Lock()
		delete(m.eventSubs, id)
		m.eventSubMu.Unlock()
	}
}

func (m *MultiplexClient) ConnectionGeneration() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.gen
}

func (m *MultiplexClient) getConn(ctx context.Context) (*ws.Conn, error) {
	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, &WireError{Code: ErrCodeConnectFailed, Message: "client closed"}
		}
		if m.conn != nil && !m.conn.IsClosed() {
			c := m.conn
			m.mu.Unlock()
			return c, nil
		}
		if m.connecting != nil {
			wait := m.connecting
			m.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, &WireError{Code: ErrCodeTimeout, Message: ctx.Err().Error()}
			}
		}
		if m.dial == nil {
			m.mu.Unlock()
			return nil, &WireError{Code: ErrCodeConnectFailed, Message: "no upstream connection"}
		}
		wait := make(chan struct{})
		m.connecting = wait
		m.mu.Unlock()

		c, err := m.dial(ctx)

		m.mu.Lock()
		if m.connecting == wait {
			m.connecting = nil
			close(wait)
		}
		if err != nil {
			m.mu.Unlock()
			return nil, err
		}
		if m.closed {
			m.mu.Unlock()
			c.Terminate()
			return nil, &WireError{Code: ErrCodeConnectFailed, Message: "client closed while connecting"}
		}
		m.conn = c
		m.gen++
		m.mu.Unlock()
		go m.readLoop(c)
		return c, nil
	}
}

func (m *MultiplexClient) readLoop(c *ws.Conn) {
	var readErr error
	defer func() {
		m.mu.Lock()
		if m.conn == c {
			m.conn = nil
		}
		pending := m.pending
		m.pending = make(map[string]*pendingCall)
		m.mu.Unlock()
		for _, p := range pending {
			select {
			case p.ch <- UpstreamCallResult{OK: false, Reason: "upstream-ws-closed", cause: readErr}:
			default:
			}
		}
	}()

	for {
		op, data, err := c.ReadMessage()
		if err != nil {
			readErr = err
			return
		}
		if op != ws.OpcodeText {
			continue
		}
		var env wireEnvelope
		if json.Unmarshal(data, &env) != nil {
			continue
		}
		if env.Type == "event" {
			m.eventSubMu.Lock()
			subs := make([]func(string, json.RawMessage), 0, len(m.eventSubs))
			for _, fn := range m.eventSubs {
				subs = append(subs, fn)
			}
			m.eventSubMu.Unlock()
			for _, fn := range subs {
				fn(env.Event, env.Payload)
			}
			continue
		}
		if env.Type != "res" || env.ID == "" {
			continue
		}
		m.mu.Lock()
		p := m.pending[env.ID]
		if p != nil {
			delete(m.pending, env.ID)
		}
		m.mu.Unlock()
		if p == nil {
			continue
		}
		if env.OK {
			select {
			case p.ch <- UpstreamCallResult{OK: true, Result: env.Payload}:
			default:
			}
		} else {
			reason := "rpc error"
			var rpcErr *UpstreamRPCError
			if env.Error != nil {
				if env.Error.Message != "" {
					reason = env.Error.Message
				}
				if env.Error.Code != "" && env.Error.Message != "" {
					rpcErr = &UpstreamRPCError{
						Code:    env.Error.Code,
						Message: env.Error.Message,
						Details: env.Error.Details,
					}
				}
			}
			select {
			case p.ch <- UpstreamCallResult{OK: false, Reason: reason, Error: rpcErr}:
			default:
			}
		}
	}
}

func (m *MultiplexClient) CallRaw(ctx context.Context, method string, params any, timeoutOverride ...time.Duration) UpstreamCallResult {
	timeout := m.callTimeout
	if len(timeoutOverride) > 0 && timeoutOverride[0] > 0 {
		timeout = timeoutOverride[0]
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	c, err := m.getConn(callCtx)
	if err != nil {
		return UpstreamCallResult{OK: false, Reason: err.Error(), cause: err}
	}
	id := newUUID()
	pc := &pendingCall{ch: make(chan UpstreamCallResult, 1)}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return UpstreamCallResult{OK: false, Reason: "client-disposed"}
	}
	m.pending[id] = pc
	m.mu.Unlock()

	reqBytes, _ := json.Marshal(map[string]any{
		"type":   "req",
		"id":     id,
		"method": method,
		"params": params,
	})
	if err := c.WriteText(string(reqBytes)); err != nil {
		m.mu.Lock()
		delete(m.pending, id)
		m.mu.Unlock()
		return UpstreamCallResult{OK: false, Reason: "rpc-send-failed: " + err.Error(), cause: err}
	}

	select {
	case res := <-pc.ch:
		return res
	case <-callCtx.Done():
		m.mu.Lock()
		delete(m.pending, id)
		m.mu.Unlock()
		return UpstreamCallResult{OK: false, Reason: fmt.Sprintf("rpc-timeout after %s (%s)", timeout, method)}
	}
}

func (m *MultiplexClient) Call(ctx context.Context, method string, params any, timeoutOverride ...time.Duration) (json.RawMessage, error) {
	res := m.CallRaw(ctx, method, params, timeoutOverride...)
	if res.OK {
		return res.Result, nil
	}
	if res.Error != nil {
		return nil, &WireError{
			Code:    ErrCodeRPCError,
			Message: res.Error.Message,
			Details: map[string]any{"serverCode": res.Error.Code, "details": res.Error.Details},
		}
	}
	if strings.HasPrefix(res.Reason, "rpc-timeout") {
		return nil, &WireError{Code: ErrCodeTimeout, Message: res.Reason}
	}
	return nil, &WireError{Code: ErrCodeConnectFailed, Message: res.Reason, cause: res.cause}
}

func (m *MultiplexClient) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	c := m.conn
	m.conn = nil
	pending := m.pending
	m.pending = make(map[string]*pendingCall)
	m.mu.Unlock()
	for _, p := range pending {
		select {
		case p.ch <- UpstreamCallResult{OK: false, Reason: "client-disposed"}:
		default:
		}
	}
	if c != nil {
		_ = c.Close()
	}
}

type ConfigGetResult struct {
	Config             any     `json:"config"`
	Hash               string  `json:"hash"`
	ConfigRevisionHash string  `json:"configRevisionHash"`
	AppliedConfigHash  *string `json:"appliedConfigHash"`
}

type ConfigPatchResult struct {
	OK     bool   `json:"ok"`
	Noop   bool   `json:"noop,omitempty"`
	Path   string `json:"path,omitempty"`
	Config any    `json:"config,omitempty"`
	Hash   string `json:"hash,omitempty"`
}

func (m *MultiplexClient) ConfigGet(ctx context.Context) (ConfigGetResult, error) {
	raw, err := m.Call(ctx, "config.get", map[string]any{})
	if err != nil {
		return ConfigGetResult{}, err
	}
	var res ConfigGetResult
	if err := json.Unmarshal(raw, &res); err != nil || res.Hash == "" || res.ConfigRevisionHash == "" {
		return ConfigGetResult{}, &WireError{Code: ErrCodeInvalidResponse, Message: "config.get returned invalid payload"}
	}
	return res, nil
}

func (m *MultiplexClient) writeConfig(ctx context.Context, method string, config any, baseHash string, replacePaths []string) (ConfigPatchResult, error) {
	rawCfg, err := json.Marshal(config)
	if err != nil {
		return ConfigPatchResult{}, err
	}
	params := map[string]any{
		"raw":      string(rawCfg),
		"baseHash": baseHash,
	}
	if len(replacePaths) > 0 {
		params["replacePaths"] = replacePaths
	}
	raw, err := m.Call(ctx, method, params)
	if err != nil {
		var we *WireError
		if errors.As(err, &we) && we.Code == ErrCodeRPCError {
			low := strings.ToLower(we.Message)
			if strings.Contains(low, "config changed since last load") || strings.Contains(low, "base hash") {
				return ConfigPatchResult{}, &WireError{Code: ErrCodeHashMismatch, Message: we.Message, Details: we.Details}
			}
			if strings.Contains(low, "invalid config") {
				return ConfigPatchResult{}, &WireError{Code: ErrCodeInvalidPatch, Message: we.Message, Details: we.Details}
			}
		}
		return ConfigPatchResult{}, err
	}
	var res ConfigPatchResult
	if err := json.Unmarshal(raw, &res); err != nil || !res.OK {
		return ConfigPatchResult{}, &WireError{Code: ErrCodeInvalidResponse, Message: method + " missing ok: true"}
	}
	return res, nil
}

func (m *MultiplexClient) ConfigApply(ctx context.Context, config any, baseHash string) (ConfigPatchResult, error) {
	return m.writeConfig(ctx, "config.apply", config, baseHash, nil)
}

func (m *MultiplexClient) ConfigPatch(ctx context.Context, patch any, baseHash string, replacePaths ...string) (ConfigPatchResult, error) {
	return m.writeConfig(ctx, "config.patch", patch, baseHash, replacePaths)
}

func (m *MultiplexClient) ConfigPatchAndWaitForChange(ctx context.Context, patch any, baseHash string, replacePaths ...string) (ConfigPatchResult, error) {
	changed := make(chan string, 16)
	unsub := m.SubscribeEvents(func(event string, payload json.RawMessage) {
		if event != "config.changed" {
			return
		}
		var p struct {
			Hash string `json:"hash"`
		}
		if json.Unmarshal(payload, &p) == nil && p.Hash != "" {
			select {
			case changed <- p.Hash:
			default:
			}
		}
	})
	defer unsub()

	res, err := m.ConfigPatch(ctx, patch, baseHash, replacePaths...)
	if err != nil || res.Noop {
		return res, err
	}
	if res.Hash == "" {
		return ConfigPatchResult{}, &WireError{Code: ErrCodeInvalidResponse, Message: "config.patch payload missing hash"}
	}
	for {
		cur, err := m.ConfigGet(ctx)
		if err != nil {
			return ConfigPatchResult{}, err
		}
		if cur.Hash != res.Hash {
			return ConfigPatchResult{}, &WireError{Code: ErrCodeHashMismatch, Message: "config changed before confirming applied revision"}
		}
		if cur.AppliedConfigHash != nil && *cur.AppliedConfigHash == cur.ConfigRevisionHash {
			return res, nil
		}
		select {
		case <-ctx.Done():
			return ConfigPatchResult{}, &WireError{Code: ErrCodeTimeout, Message: ctx.Err().Error()}
		case h := <-changed:
			if h == res.Hash {
				continue
			}
		case <-time.After(time.Second):
		}
	}
}

func (m *MultiplexClient) ChannelsStatus(ctx context.Context) (json.RawMessage, error) {
	return m.Call(ctx, "channels.status", map[string]any{})
}

func (m *MultiplexClient) ChannelsStop(ctx context.Context, channel, accountID string) (json.RawMessage, error) {
	return m.Call(ctx, "channels.stop", map[string]any{"channel": channel, "accountId": accountID})
}

func (m *MultiplexClient) ChannelsStart(ctx context.Context, channel, accountID string) (json.RawMessage, error) {
	return m.Call(ctx, "channels.start", map[string]any{"channel": channel, "accountId": accountID})
}

func (m *MultiplexClient) SecretsReload(ctx context.Context) (json.RawMessage, error) {
	return m.Call(ctx, "secrets.reload", map[string]any{})
}

func (m *MultiplexClient) ModelsAuthRefresh(ctx context.Context, agentID string) (json.RawMessage, error) {
	return m.Call(ctx, "models.authRefresh", map[string]any{"agentId": agentID})
}

func (m *MultiplexClient) SessionsList(ctx context.Context, params map[string]any) (json.RawMessage, error) {
	return m.Call(ctx, "sessions.list", params)
}

func (m *MultiplexClient) SessionsReset(ctx context.Context, key, agentID, reason string) (json.RawMessage, error) {
	return m.Call(ctx, "sessions.reset", map[string]any{"key": key, "agentId": agentID, "reason": reason})
}

func (m *MultiplexClient) SessionsAbort(ctx context.Context, key, agentID string) (json.RawMessage, error) {
	return m.Call(ctx, "sessions.abort", map[string]any{"key": key, "agentId": agentID, "clearQueued": true})
}

func (m *MultiplexClient) ToolsCatalog(ctx context.Context, agentID string, timeout ...time.Duration) (json.RawMessage, error) {
	return m.Call(ctx, "tools.catalog", map[string]any{"agentId": agentID, "includePlugins": true}, timeout...)
}

func (m *MultiplexClient) AgentsCreate(ctx context.Context, params map[string]any) (json.RawMessage, error) {
	return m.Call(ctx, "agents.create", params)
}

func (m *MultiplexClient) AgentsDelete(ctx context.Context, agentID string, deleteFiles bool) (json.RawMessage, error) {
	return m.Call(ctx, "agents.delete", map[string]any{"agentId": agentID, "deleteFiles": deleteFiles})
}

func (m *MultiplexClient) IsGatewayUp(ctx context.Context, timeout time.Duration) bool {
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	c, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, err := m.Call(c, "status", map[string]any{}, timeout)
	return err == nil
}

func parseSetupBootstrapToken(payload json.RawMessage, expectedURL string) (string, error) {
	var res struct {
		SetupCode   string `json:"setupCode"`
		Access      string `json:"access"`
		ExpiresAtMs *int64 `json:"expiresAtMs"`
	}
	if err := json.Unmarshal(payload, &res); err != nil {
		return "", &WireError{Code: ErrCodeInvalidResponse, Message: "device.pair.setupCode returned invalid payload"}
	}
	if res.Access != "full" {
		return "", &WireError{Code: ErrCodeInvalidResponse, Message: "device.pair.setupCode did not grant full access"}
	}
	nowMs := time.Now().UnixMilli()
	if res.ExpiresAtMs != nil && *res.ExpiresAtMs <= nowMs {
		return "", &WireError{Code: ErrCodeInvalidResponse, Message: "device.pair.setupCode returned an expired setup"}
	}
	raw, err := base64.RawURLEncoding.DecodeString(res.SetupCode)
	if err != nil {
		return "", &WireError{Code: ErrCodeInvalidResponse, Message: "device.pair.setupCode returned an invalid code"}
	}
	var setup struct {
		URL            string `json:"url"`
		BootstrapToken string `json:"bootstrapToken"`
		ExpiresAtMs    *int64 `json:"expiresAtMs"`
	}
	if err := json.Unmarshal(raw, &setup); err != nil || setup.URL != expectedURL || strings.TrimSpace(setup.BootstrapToken) == "" {
		return "", &WireError{Code: ErrCodeInvalidResponse, Message: "device.pair.setupCode returned mismatched setup payload"}
	}
	if setup.ExpiresAtMs != nil && *setup.ExpiresAtMs <= nowMs {
		return "", &WireError{Code: ErrCodeInvalidResponse, Message: "device.pair.setupCode returned an expired code"}
	}
	return strings.TrimSpace(setup.BootstrapToken), nil
}

func loopbackPairingURL(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", &WireError{Code: ErrCodeConnectFailed, Message: "OpenClaw pairing URL is invalid"}
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	loopback := host == "localhost" || host == "::1" || host == "[::1]" || strings.HasPrefix(host, "127.")
	if !loopback || u.User != nil {
		return "", &WireError{Code: ErrCodeConnectFailed, Message: "device bootstrap requires credential-free loopback URL"}
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	}
	if u.Scheme != "ws" && u.Scheme != "wss" {
		return "", &WireError{Code: ErrCodeConnectFailed, Message: "device bootstrap requires HTTP or WS URL"}
	}
	u.RawQuery = ""
	u.Fragment = ""
	p := strings.TrimSuffix(u.Path, "/")
	return u.Scheme + "://" + u.Host + p, nil
}

type AuthenticatedUpstreamOptions struct {
	GatewayID       string
	URL             string
	PairingURL      string
	Timeout         time.Duration
	DeviceTokenPath string
	Cache           *TokenCache
	Identity        DeviceIdentity
	ServiceClientIP string
	DialContext     func(ctx context.Context, network, addr string) (net.Conn, error)
	Getenv          func(string) string
}

func OpenUpstreamWithGatewayAuth(ctx context.Context, opts AuthenticatedUpstreamOptions, gwAuth GatewayOpenClawAuth) (*ws.Conn, error) {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	if gwAuth.Source == AuthSourceTrustedProxy {
		origin, err := OpenClawProxyOrigin(getenv)
		if err != nil {
			return nil, &WireError{Code: ErrCodeAuthFailed, Message: err.Error()}
		}
		if opts.ServiceClientIP == "" {
			return nil, &WireError{Code: ErrCodeAuthFailed, Message: "service identity upstream requires a non-loopback IPv4 address"}
		}
		hdr, err := OpenClawProxyIdentityHeaders(OpenClawEdgeServiceIdentity, opts.ServiceClientIP, "https", "")
		if err != nil {
			return nil, &WireError{Code: ErrCodeAuthFailed, Message: err.Error()}
		}
		hdr.Set("Origin", origin)
		c, _, err := OpenUpstream(ctx, UpstreamParams{
			URL:          opts.URL,
			ProxyHeaders: hdr,
			Identity:     opts.Identity,
			Timeout:      opts.Timeout,
			DialContext:  opts.DialContext,
		})
		return c, err
	}
	persist := func(dt, _ string, _ []string) error {
		return PersistGatewayDeviceToken(dt, opts.DeviceTokenPath, getenv)
	}
	if gwAuth.Source != AuthSourceLegacyToken {
		c, _, err := OpenUpstream(ctx, UpstreamParams{
			URL:           opts.URL,
			DeviceToken:   gwAuth.DeviceToken,
			Identity:      opts.Identity,
			Scopes:        FullAccessDeviceScopes,
			Timeout:       opts.Timeout,
			DialContext:   opts.DialContext,
			OnDeviceToken: persist,
		})
		return c, err
	}

	pairURL := opts.PairingURL
	if pairURL == "" {
		pairURL = opts.URL
	}
	issued := false
	enrollConn, _, err := OpenUpstream(ctx, UpstreamParams{
		URL:         pairURL,
		Token:       gwAuth.Token,
		Identity:    opts.Identity,
		Timeout:     opts.Timeout,
		DialContext: opts.DialContext,
		OnDeviceToken: func(dt, _ string, _ []string) error {
			if err := persist(dt, "", nil); err != nil {
				return err
			}
			issued = true
			return nil
		},
	})
	if err != nil {
		return nil, err
	}
	if issued {
		return enrollConn, nil
	}
	pubURL, err := loopbackPairingURL(pairURL)
	if err != nil {
		enrollConn.Terminate()
		return nil, err
	}
	rpc := AttachUpstreamRPCClient(enrollConn, opts.Timeout)
	res := rpc.CallRaw(ctx, "device.pair.setupCode", map[string]any{"publicUrl": pubURL, "includeQr": false})
	rpc.Close()
	enrollConn.Terminate()
	if !res.OK {
		return nil, &WireError{Code: ErrCodeRPCError, Message: res.Reason}
	}
	bootstrapTok, err := parseSetupBootstrapToken(res.Result, pubURL)
	if err != nil {
		return nil, err
	}
	issuedPaired := false
	pairedConn, _, err := OpenUpstream(ctx, UpstreamParams{
		URL:            pairURL,
		BootstrapToken: bootstrapTok,
		Identity:       opts.Identity,
		Scopes:         FullAccessDeviceScopes,
		Timeout:        opts.Timeout,
		DialContext:    opts.DialContext,
		OnDeviceToken: func(dt, _ string, _ []string) error {
			if err := persist(dt, "", nil); err != nil {
				return err
			}
			issuedPaired = true
			return nil
		},
	})
	if err != nil {
		return nil, err
	}
	if !issuedPaired {
		pairedConn.Terminate()
		return nil, &WireError{Code: ErrCodeInvalidResponse, Message: "bootstrap pairing completed without issuing a device token"}
	}
	return pairedConn, nil
}

func OpenAuthenticatedUpstream(ctx context.Context, opts AuthenticatedUpstreamOptions) (*ws.Conn, error) {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	initial, err := FetchGatewayAuth(ctx, GatewayTokenOptions{
		GatewayID:           opts.GatewayID,
		AllowLegacyFallback: true,
		DeviceTokenPath:     opts.DeviceTokenPath,
		Cache:               opts.Cache,
		Getenv:              getenv,
	})
	if err != nil {
		return nil, err
	}
	c, err := OpenUpstreamWithGatewayAuth(ctx, opts, initial)
	if err == nil {
		return c, nil
	}
	var we *WireError
	if !errors.As(err, &we) || we.Code != ErrCodeAuthFailed {
		return nil, err
	}
	if initial.Source == AuthSourceLegacyToken {
		opts.Cache.Invalidate(opts.GatewayID)
	} else if initial.Source == AuthSourceDeviceTokenFile {
		ClearGatewayDeviceToken(opts.DeviceTokenPath, getenv)
	}
	fresh, err := FetchGatewayAuth(ctx, GatewayTokenOptions{
		GatewayID:           opts.GatewayID,
		AllowLegacyFallback: true,
		SkipCache:           true,
		DeviceTokenPath:     opts.DeviceTokenPath,
		Cache:               opts.Cache,
		Getenv:              getenv,
	})
	if err != nil {
		return nil, err
	}
	return OpenUpstreamWithGatewayAuth(ctx, opts, fresh)
}

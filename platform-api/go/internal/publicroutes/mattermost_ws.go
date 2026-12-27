package publicroutes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/ws"
)

const (
	MattermostWSPath                     = "/api/v4/websocket"
	defaultMMWSDialTimeout               = 10 * time.Second
	defaultMMWSMaxConnsPerIP             = 24
	defaultMMWSMaxConns                  = 1024
	DefaultMattermostWSUpgradeRateLimit  = 60
	DefaultMattermostWSUpgradeRateWindow = time.Minute
	defaultMMWSInitialAuthTimeout        = 15 * time.Second
	defaultMMWSReadIdle                  = 90 * time.Second
	defaultMMWSPingInterval              = 30 * time.Second
	defaultMMWSWriteTimeout              = 10 * time.Second
	wsCloseGoingAway                     = 1001
	wsClosePolicyViolation               = 1008

	authStatePending  int32 = 0
	authStateAuthed   int32 = 1
	authStateTimedOut int32 = 2
)

var mmWSLocalhostOriginRe = regexp.MustCompile(`^http://localhost:\d+$`)

type MattermostWSDeps struct {
	MMInternalURL           string
	AllowedOrigins          []string
	AllowLocalOrigins       bool
	Getenv                  func(string) string
	DialContext             func(ctx context.Context, network, addr string) (net.Conn, error)
	ShutdownCtx             context.Context
	MaxPayloadBytes         int64
	MaxConnections          int
	MaxConnsPerIP           int
	UpgradeLimiter          *middleware.RateLimiter
	InitialAuthTimeout      time.Duration
	PreAuthDeadline         time.Duration
	ReadIdleTimeout         time.Duration
	IdleTimeout             time.Duration
	PingInterval            time.Duration
	WriteTimeout            time.Duration
	UpstreamDialTimeout     time.Duration
	VerifyToken             middleware.TokenVerifier
	RequireUpgradeAuth      bool
	Store                   MattermostUserStore
	VerifyAuthChallenge     func(ctx context.Context, token string) error
	VerifyAuthChallengeUser func(ctx context.Context, token string) (string, error)
	Logger                  *servicelogger.Logger
}

type MattermostWSProxy struct {
	mmWSURL                 string
	allowed                 map[string]struct{}
	allowLocal              func() bool
	dialContext             func(ctx context.Context, network, addr string) (net.Conn, error)
	maxPayload              int64
	maxConnections          int
	maxConnsPerIP           int
	upgradeLimiter          *middleware.RateLimiter
	initialAuthTimeout      time.Duration
	pingInterval            time.Duration
	readIdleTimeout         time.Duration
	writeTimeout            time.Duration
	dialTimeout             time.Duration
	verifyToken             middleware.TokenVerifier
	requireUpgradeAuth      bool
	store                   MattermostUserStore
	verifyAuthChallenge     func(ctx context.Context, token string) error
	verifyAuthChallengeUser func(ctx context.Context, token string) (string, error)
	logger                  *servicelogger.Logger

	ctx    context.Context
	cancel context.CancelFunc

	mu          sync.Mutex
	activeConns int
	activePerIP map[string]int
	closed      bool
	wg          sync.WaitGroup
}

func parsePositiveIntEnv(getenv func(string) string, key string, fallback int) int {
	if getenv == nil {
		return fallback
	}
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return fallback
	}
	return n
}

func parseBareOrigin(entry string) (string, bool) {
	trimmed := strings.TrimSpace(entry)
	if trimmed == "" {
		return "", false
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return "", false
	}
	origin := u.Scheme + "://" + u.Host
	allowedProto := u.Scheme == "https" || (u.Scheme == "http" && u.Hostname() == "localhost")
	if !allowedProto || origin != trimmed {
		return "", false
	}
	return origin, true
}

func parsePublicAppOrigins(raw string) map[string]struct{} {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
	allowed := make(map[string]struct{}, len(fields))
	for _, entry := range fields {
		if origin, ok := parseBareOrigin(entry); ok {
			allowed[origin] = struct{}{}
		}
	}
	return allowed
}

func IsAllowedMattermostWSOrigin(origin string, allowed map[string]struct{}, allowLocal bool) bool {
	trimmed := strings.TrimSpace(origin)
	if trimmed == "" {
		return false
	}
	if _, ok := allowed[trimmed]; ok {
		return true
	}
	return allowLocal && mmWSLocalhostOriginRe.MatchString(trimmed)
}

func buildMattermostWSURL(mmInternalURL string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(mmInternalURL), "/")
	if trimmed == "" {
		return "", errors.New("MM_INTERNAL_URL is empty")
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return "", errors.New("MM_INTERNAL_URL is invalid")
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("unsupported Mattermost URL scheme %q", u.Scheme)
	}
	u.Path = strings.TrimRight(u.Path, "/") + MattermostWSPath
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

func NewMattermostWSProxy(deps MattermostWSDeps) *MattermostWSProxy {
	getenv := deps.Getenv
	if getenv == nil && deps.AllowedOrigins == nil {
		getenv = os.Getenv
	}
	allowed := make(map[string]struct{})
	if len(deps.AllowedOrigins) > 0 {
		for _, entry := range deps.AllowedOrigins {
			if origin, ok := parseBareOrigin(entry); ok {
				allowed[origin] = struct{}{}
			}
		}
	} else if getenv != nil {
		allowed = parsePublicAppOrigins(getenv("PUBLIC_APP_ORIGINS"))
	}

	mmInternal := strings.TrimSpace(deps.MMInternalURL)
	if mmInternal == "" && getenv != nil {
		mmInternal = strings.TrimSpace(getenv("MM_INTERNAL_URL"))
	}
	mmWSURL, err := buildMattermostWSURL(mmInternal)
	if err != nil {
		mmWSURL = ""
	}

	maxPayload := deps.MaxPayloadBytes
	if maxPayload <= 0 {
		maxPayload = ws.DefaultMaxPayload
	}
	maxConns := deps.MaxConnections
	if maxConns <= 0 {
		maxConns = parsePositiveIntEnv(getenv, "MM_WS_MAX_TOTAL_CONNS", defaultMMWSMaxConns)
	}
	maxConnsPerIP := deps.MaxConnsPerIP
	if maxConnsPerIP <= 0 {
		maxConnsPerIP = parsePositiveIntEnv(getenv, "MM_WS_MAX_CONNS_PER_IP", defaultMMWSMaxConnsPerIP)
	}
	upgradeLimiter := deps.UpgradeLimiter
	if upgradeLimiter == nil {
		rateLimit := parsePositiveIntEnv(getenv, "MM_WS_UPGRADE_RATE_LIMIT", DefaultMattermostWSUpgradeRateLimit)
		upgradeLimiter = middleware.NewRateLimiter(rateLimit, DefaultMattermostWSUpgradeRateWindow, nil, deps.Logger)
	}

	initialAuthTimeout := deps.InitialAuthTimeout
	if initialAuthTimeout <= 0 {
		initialAuthTimeout = deps.PreAuthDeadline
	}
	if initialAuthTimeout <= 0 {
		initialAuthTimeout = defaultMMWSInitialAuthTimeout
	}
	readIdle := deps.ReadIdleTimeout
	if readIdle <= 0 {
		readIdle = deps.IdleTimeout
	}
	if readIdle <= 0 {
		readIdle = defaultMMWSReadIdle
	}
	pingInterval := deps.PingInterval
	if pingInterval <= 0 {
		pingInterval = defaultMMWSPingInterval
	}
	// Keepalive pings must fire strictly faster than readIdle so quiet,
	// responsive peers refresh their read deadline before timing out.
	if pingInterval >= readIdle {
		pingInterval = readIdle / 3
		if pingInterval <= 0 {
			pingInterval = max(readIdle/2, time.Nanosecond)
		}
	}
	writeTimeout := deps.WriteTimeout
	if writeTimeout <= 0 {
		writeTimeout = defaultMMWSWriteTimeout
	}
	dialTimeout := deps.UpstreamDialTimeout
	if dialTimeout <= 0 {
		dialTimeout = defaultMMWSDialTimeout
	}
	parentCtx := deps.ShutdownCtx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithCancel(parentCtx)

	return &MattermostWSProxy{
		mmWSURL: mmWSURL,
		allowed: allowed,
		allowLocal: func() bool {
			return deps.AllowLocalOrigins || (getenv != nil && getenv("OCTOGEE_ALLOW_LOCAL_ORIGINS") == "true")
		},
		dialContext:             deps.DialContext,
		maxPayload:              maxPayload,
		maxConnections:          maxConns,
		maxConnsPerIP:           maxConnsPerIP,
		upgradeLimiter:          upgradeLimiter,
		initialAuthTimeout:      initialAuthTimeout,
		pingInterval:            pingInterval,
		readIdleTimeout:         readIdle,
		writeTimeout:            writeTimeout,
		dialTimeout:             dialTimeout,
		verifyToken:             deps.VerifyToken,
		requireUpgradeAuth:      deps.RequireUpgradeAuth,
		store:                   deps.Store,
		verifyAuthChallenge:     deps.VerifyAuthChallenge,
		verifyAuthChallengeUser: deps.VerifyAuthChallengeUser,
		logger:                  deps.Logger,
		ctx:                     ctx,
		cancel:                  cancel,
		activePerIP:             make(map[string]int),
	}
}

func (p *MattermostWSProxy) Close() {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	p.cancel()
	p.wg.Wait()
}

func mattermostWSClientKey(r *http.Request) string {
	key := middleware.ClientAddressKey(r)
	if key == "" {
		return "unknown"
	}
	return key
}

func extractBearerTokenFromHeader(r *http.Request) (string, bool) {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if auth == "" {
		return "", false
	}
	parts := strings.SplitN(auth, " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "bearer") {
		return "", true
	}
	return strings.TrimSpace(parts[1]), true
}

func extractUpstreamAuthHeaders(r *http.Request) http.Header {
	var headers http.Header
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		if parts := strings.SplitN(auth, " ", 2); len(parts) == 2 && strings.EqualFold(parts[0], "bearer") {
			if tok := strings.TrimSpace(parts[1]); tok != "" && !strings.ContainsAny(tok, "\r\n") {
				headers = make(http.Header, 2)
				headers.Set("Authorization", "Bearer "+tok)
			}
		}
	}
	if cookie, err := r.Cookie("MMAUTHTOKEN"); err == nil {
		if val := strings.TrimSpace(cookie.Value); val != "" && !strings.ContainsAny(val, "\r\n;") {
			if headers == nil {
				headers = make(http.Header, 1)
			}
			headers.Set("Cookie", "MMAUTHTOKEN="+val)
		}
	}
	return headers
}

func (p *MattermostWSProxy) releaseConn(clientKey string) {
	p.mu.Lock()
	if p.activeConns > 0 {
		p.activeConns--
	}
	if count := p.activePerIP[clientKey]; count <= 1 {
		delete(p.activePerIP, clientKey)
	} else {
		p.activePerIP[clientKey] = count - 1
	}
	p.mu.Unlock()
	p.wg.Done()
}

func (p *MattermostWSProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		ws.RejectHTTP(w, http.StatusMethodNotAllowed, "Method Not Allowed")
		return
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if !IsAllowedMattermostWSOrigin(origin, p.allowed, p.allowLocal()) {
		if p.logger != nil {
			p.logger.Warn("[mm-ws-proxy] rejected origin", servicelogger.Fields{
				"origin": origin,
				"path":   r.URL.Path,
			})
		}
		ws.RejectHTTP(w, http.StatusForbidden, "Forbidden")
		return
	}
	if p.mmWSURL == "" {
		if p.logger != nil {
			p.logger.Error("[mm-ws-proxy] MM_INTERNAL_URL misconfigured")
		}
		ws.RejectHTTP(w, http.StatusBadGateway, "Chat service misconfigured")
		return
	}

	var upgradeUser middleware.AuthUser
	upgradeAuthed := false
	if p.requireUpgradeAuth && (p.verifyToken == nil || p.store == nil || p.verifyAuthChallengeUser == nil) {
		ws.RejectHTTP(w, http.StatusServiceUnavailable, "Authentication unavailable")
		return
	}
	if p.verifyToken != nil {
		bearerTok, hasAuth := extractBearerTokenFromHeader(r)
		if hasAuth || p.requireUpgradeAuth {
			if bearerTok == "" {
				ws.RejectHTTP(w, http.StatusUnauthorized, "Unauthorized")
				return
			}
			authUser, err := p.verifyToken(r.Context(), bearerTok)
			if err != nil {
				if errors.Is(err, middleware.ErrIdentityService) {
					ws.RejectHTTP(w, http.StatusServiceUnavailable, "Authentication unavailable")
					return
				}
				ws.RejectHTTP(w, http.StatusUnauthorized, "Unauthorized")
				return
			}
			if strings.TrimSpace(authUser.UID) == "" {
				ws.RejectHTTP(w, http.StatusUnauthorized, "Unauthorized")
				return
			}
			if p.store == nil || p.verifyAuthChallengeUser == nil {
				ws.RejectHTTP(w, http.StatusServiceUnavailable, "Authentication unavailable")
				return
			}
			rec, err := p.store.GetUser(r.Context(), authUser.UID)
			if err != nil {
				ws.RejectHTTP(w, http.StatusServiceUnavailable, "Authentication unavailable")
				return
			}
			if rec == nil || !UserAllowsInteractive(rec) {
				ws.RejectHTTP(w, http.StatusForbidden, "Forbidden")
				return
			}
			if strings.TrimSpace(rec.UID) != "" {
				authUser.UID = rec.UID
			}
			upgradeUser = authUser
			upgradeAuthed = true
		}
	}

	p.mu.Lock()
	if p.closed || p.ctx.Err() != nil {
		p.mu.Unlock()
		ws.RejectHTTP(w, http.StatusServiceUnavailable, "Service Unavailable")
		return
	}
	p.mu.Unlock()

	clientKey := mattermostWSClientKey(r)
	if allowed, _, retryAfter, firstOver := p.upgradeLimiter.Allow("mm-ws:" + clientKey); !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		if firstOver && p.logger != nil {
			p.logger.Warn("[mm-ws-proxy] rejected upgrade over per-IP rate limit", servicelogger.Fields{
				"client": clientKey,
				"path":   r.URL.Path,
			})
		}
		ws.RejectHTTP(w, http.StatusTooManyRequests, "Too Many Requests")
		return
	}

	p.mu.Lock()
	if p.closed || p.ctx.Err() != nil {
		p.mu.Unlock()
		ws.RejectHTTP(w, http.StatusServiceUnavailable, "Service Unavailable")
		return
	}
	if p.activeConns >= p.maxConnections {
		active := p.activeConns
		p.mu.Unlock()
		if p.logger != nil {
			p.logger.Warn("[mm-ws-proxy] rejected upgrade over global connection cap", servicelogger.Fields{
				"active": active,
				"limit":  p.maxConnections,
			})
		}
		ws.RejectHTTP(w, http.StatusServiceUnavailable, "Too Many WebSocket Connections")
		return
	}
	if p.activePerIP[clientKey] >= p.maxConnsPerIP {
		active := p.activePerIP[clientKey]
		p.mu.Unlock()
		if p.logger != nil {
			p.logger.Warn("[mm-ws-proxy] rejected upgrade over per-IP connection cap", servicelogger.Fields{
				"client": clientKey,
				"active": active,
				"limit":  p.maxConnsPerIP,
			})
		}
		ws.RejectHTTP(w, http.StatusTooManyRequests, "Too Many Requests")
		return
	}
	p.activeConns++
	p.activePerIP[clientKey]++
	p.wg.Add(1)
	p.mu.Unlock()

	var upstreamHeaders http.Header
	if !p.hasChallengeVerifier() {
		upstreamHeaders = extractUpstreamAuthHeaders(r)
	}
	browser, err := ws.Upgrade(w, r, p.maxPayload)
	if err != nil {
		p.releaseConn(clientKey)
		ws.RejectHTTP(w, http.StatusBadRequest, "Bad Request")
		return
	}
	go p.runBridge(browser, clientKey, upstreamHeaders, upgradeAuthed, upgradeUser.UID)
}

func relayCloseCode(code int) int {
	if code >= 1000 && code <= 4999 && code != 1004 && code != 1005 && code != 1006 && code != 1015 {
		return code
	}
	return wsCloseGoingAway
}

func writeRelayedFrame(dst *ws.Conn, op byte, data []byte, writeTimeout time.Duration) error {
	if writeTimeout > 0 {
		_ = dst.SetWriteDeadline(time.Now().Add(writeTimeout))
	}
	if op == ws.OpBinary {
		return dst.WriteBinary(data)
	}
	return dst.WriteText(data)
}

func isMattermostHelloFrame(op byte, data []byte) bool {
	if op != ws.OpText || len(data) == 0 {
		return false
	}
	var env struct {
		Event string `json:"event"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return false
	}
	return env.Event == "hello"
}

func isTimeoutError(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func skipJSONValue(dec *json.Decoder) error {
	var raw json.RawMessage
	return dec.Decode(&raw)
}

func parseStrictMattermostDataToken(dec *json.Decoder) (string, error) {
	tok, err := dec.Token()
	if err != nil {
		return "", err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return "", errors.New("challenge data must be a JSON object")
	}
	seenKeys := make(map[string]struct{})
	var (
		hasExactToken bool
		tokenVal      string
	)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return "", err
		}
		key, ok := keyTok.(string)
		if !ok {
			return "", errors.New("expected JSON object key")
		}
		lowerKey := strings.ToLower(key)
		if _, dup := seenKeys[lowerKey]; dup {
			return "", errors.New("duplicate or case-colliding key in challenge data")
		}
		seenKeys[lowerKey] = struct{}{}

		if lowerKey == "token" {
			if key != "token" {
				return "", errors.New("non-canonical token key")
			}
			valTok, err := dec.Token()
			if err != nil {
				return "", err
			}
			s, ok := valTok.(string)
			if !ok {
				return "", errors.New("challenge token must be a string")
			}
			if s == "" || strings.TrimSpace(s) != s || strings.IndexFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
				return "", errors.New("invalid challenge token")
			}
			hasExactToken = true
			tokenVal = s
			continue
		}
		if err := skipJSONValue(dec); err != nil {
			return "", err
		}
	}
	endTok, err := dec.Token()
	if err != nil {
		return "", err
	}
	if d, ok := endTok.(json.Delim); !ok || d != '}' {
		return "", errors.New("unterminated challenge data object")
	}
	if !hasExactToken || tokenVal == "" {
		return "", errors.New("missing challenge token")
	}
	return tokenVal, nil
}

// parseStrictMattermostClientFrame validates a browser->Mattermost frame whenever challenge
// verification is enabled. Binary frames (Mattermost accepts msgpack binary challenges),
// malformed JSON, trailing bytes after the first JSON value, and duplicate or mixed-case
// action/data/token keys are rejected so no unverified challenge can slip through to upstream.
func parseStrictMattermostClientFrame(op byte, data []byte) (string, bool, error) {
	if op != ws.OpText {
		return "", false, errors.New("non-text client frame not allowed")
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return "", false, errors.New("empty client frame")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return "", false, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return "", false, errors.New("client frame must be a JSON object")
	}

	seenKeys := make(map[string]struct{})
	var (
		action  string
		hasData bool
		rawData json.RawMessage
	)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return "", false, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return "", false, errors.New("expected JSON object key")
		}
		lowerKey := strings.ToLower(key)
		if _, dup := seenKeys[lowerKey]; dup {
			return "", false, errors.New("duplicate or case-colliding key in client frame")
		}
		seenKeys[lowerKey] = struct{}{}

		switch lowerKey {
		case "action":
			if key != "action" {
				return "", false, errors.New("non-canonical action key")
			}
			valTok, err := dec.Token()
			if err != nil {
				return "", false, err
			}
			s, ok := valTok.(string)
			if !ok {
				return "", false, errors.New("action must be a string")
			}
			action = s
		case "data":
			if key != "data" {
				return "", false, errors.New("non-canonical data key")
			}
			if err := dec.Decode(&rawData); err != nil {
				return "", false, err
			}
			hasData = true
		default:
			if err := skipJSONValue(dec); err != nil {
				return "", false, err
			}
		}
	}
	endTok, err := dec.Token()
	if err != nil {
		return "", false, err
	}
	if d, ok := endTok.(json.Delim); !ok || d != '}' {
		return "", false, errors.New("unterminated JSON object")
	}
	if _, err := dec.Token(); err != io.EOF {
		return "", false, errors.New("trailing data after JSON object")
	}

	if !strings.EqualFold(strings.TrimSpace(action), "authentication_challenge") {
		return "", false, nil
	}
	if !hasData || len(rawData) == 0 {
		return "", true, errors.New("missing challenge data")
	}
	dataDec := json.NewDecoder(bytes.NewReader(rawData))
	token, err := parseStrictMattermostDataToken(dataDec)
	if err != nil {
		return "", true, err
	}
	if _, err := dataDec.Token(); err != io.EOF {
		return "", true, errors.New("trailing data in challenge data")
	}
	return token, true, nil
}

func (p *MattermostWSProxy) hasChallengeVerifier() bool {
	return p.verifyAuthChallenge != nil || p.verifyAuthChallengeUser != nil
}

type mmWSDeferredCacheCommitKey struct{}
type mmWSResolvedChallengeUIDKey struct{}

func (p *MattermostWSProxy) checkChallenge(ctx context.Context, token, expectedUID string) (string, error) {
	return p.checkChallengeBound(ctx, token, expectedUID, nil, strings.TrimSpace(expectedUID) != "")
}

func (p *MattermostWSProxy) checkChallengeBound(ctx context.Context, token, expectedUID string, expectedTokenHash *[sha256.Size]byte, fromUpgrade bool) (string, error) {
	hasExpected := strings.TrimSpace(expectedUID) != ""
	if fromUpgrade && hasExpected && p.verifyAuthChallengeUser == nil {
		return "", errors.New("challenge user verifier required for authenticated connection")
	}
	if !hasExpected && expectedTokenHash != nil {
		tokHash := sha256.Sum256([]byte(token))
		if subtle.ConstantTimeCompare(tokHash[:], expectedTokenHash[:]) != 1 {
			return "", errors.New("challenge token mismatch")
		}
	}
	var (
		verifiedUID string
		commitCache func() bool
	)
	if p.verifyAuthChallengeUser != nil {
		verifyCtx := context.WithValue(ctx, mmWSDeferredCacheCommitKey{}, &commitCache)
		uid, err := p.verifyAuthChallengeUser(verifyCtx, token)
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(uid) == "" {
			return "", errors.New("missing verified challenge user")
		}
		if hasExpected && uid != expectedUID {
			return "", errors.New("challenge identity mismatch")
		}
		verifiedUID = uid
	}
	if p.verifyAuthChallenge != nil {
		var challengeUID string
		verifyCtx := context.WithValue(ctx, mmWSResolvedChallengeUIDKey{}, &challengeUID)
		if p.verifyAuthChallengeUser == nil {
			verifyCtx = context.WithValue(verifyCtx, mmWSDeferredCacheCommitKey{}, &commitCache)
		}
		if err := p.verifyAuthChallenge(verifyCtx, token); err != nil {
			return "", err
		}
		if strings.TrimSpace(challengeUID) != "" {
			if hasExpected && challengeUID != expectedUID {
				return "", errors.New("challenge identity mismatch")
			}
			if verifiedUID != "" && challengeUID != verifiedUID {
				return "", errors.New("challenge identity mismatch")
			}
			if verifiedUID == "" {
				verifiedUID = challengeUID
			}
		} else if hasExpected && verifiedUID == "" {
			return "", errors.New("challenge identity mismatch")
		}
	} else if hasExpected && verifiedUID == "" {
		return "", errors.New("challenge user verifier required for authenticated connection")
	}
	if commitCache != nil && !commitCache() {
		return "", errors.New("account inactive")
	}
	return verifiedUID, nil
}

func (p *MattermostWSProxy) runBridge(browser *ws.Conn, clientKey string, upstreamHeaders http.Header, upgradeAuthed bool, upgradeUID string) {
	defer p.releaseConn(clientKey)

	bridgeCtx, cancelBridge := context.WithCancel(p.ctx)
	defer cancelBridge()

	var (
		mu        sync.Mutex
		upstream  *ws.Conn
		closed    bool
		authState atomic.Int32
	)
	if upgradeAuthed {
		authState.Store(authStateAuthed)
	}
	isAuthed := func() bool {
		return authState.Load() == authStateAuthed
	}

	closeBoth := func(browserCode int, browserReason string, upstreamCode int, upstreamReason string) {
		mu.Lock()
		if closed {
			mu.Unlock()
			return
		}
		closed = true
		up := upstream
		mu.Unlock()

		cancelBridge()
		if browserCode > 0 {
			_ = browser.SetWriteDeadline(time.Now().Add(p.writeTimeout))
			_ = browser.WriteClose(relayCloseCode(browserCode), browserReason)
		}
		_ = browser.Close()
		if up != nil {
			if upstreamCode > 0 {
				_ = up.SetWriteDeadline(time.Now().Add(p.writeTimeout))
				_ = up.WriteClose(relayCloseCode(upstreamCode), upstreamReason)
			}
			_ = up.Close()
		}
	}

	stopShutdown := context.AfterFunc(p.ctx, func() {
		closeBoth(wsCloseGoingAway, "server shutting down", wsCloseGoingAway, "server shutting down")
	})
	defer stopShutdown()
	defer closeBoth(0, "", 0, "")

	refreshBrowserDeadline := func() {
		if isAuthed() {
			_ = browser.SetReadDeadline(time.Now().Add(p.readIdleTimeout))
		}
	}
	browser.SetOnPong(refreshBrowserDeadline)
	browser.SetOnPing(refreshBrowserDeadline)

	var authTimer *time.Timer
	if !isAuthed() {
		_ = browser.SetReadDeadline(time.Now().Add(p.initialAuthTimeout))
		authTimer = time.AfterFunc(p.initialAuthTimeout, func() {
			if authState.CompareAndSwap(authStatePending, authStateTimedOut) {
				closeBoth(wsClosePolicyViolation, "auth_timeout", wsCloseGoingAway, "auth_timeout")
			}
		})
		defer authTimer.Stop()
	} else {
		_ = browser.SetReadDeadline(time.Now().Add(p.readIdleTimeout))
	}

	var (
		pendingOp            byte
		pendingData          []byte
		hasPendingFrame      bool
		expectedTokenHash    [sha256.Size]byte
		hasExpectedTokenHash bool
	)
	expectedUID := upgradeUID
	if strings.TrimSpace(expectedUID) == "" {
		expectedUID = ""
	}
	bindChallengeIdentity := func(token, verifiedUID string) {
		if expectedUID == "" && verifiedUID != "" {
			expectedUID = verifiedUID
		} else if expectedUID == "" && !hasExpectedTokenHash {
			expectedTokenHash = sha256.Sum256([]byte(token))
			hasExpectedTokenHash = true
		}
	}

	if p.hasChallengeVerifier() && !upgradeAuthed {
		op, data, rerr := browser.ReadMessage()
		if rerr != nil {
			var ce *ws.CloseError
			if errors.As(rerr, &ce) {
				closeBoth(0, "", 0, "")
				return
			}
			if isTimeoutError(rerr) {
				closeBoth(wsClosePolicyViolation, "auth_timeout", 0, "")
				return
			}
			closeBoth(wsClosePolicyViolation, "authentication_required", 0, "")
			return
		}
		token, isChallenge, pErr := parseStrictMattermostClientFrame(op, data)
		if pErr != nil || !isChallenge || token == "" {
			closeBoth(wsClosePolicyViolation, "authentication_required", 0, "")
			return
		}
		authCtx, cancelAuth := context.WithTimeout(bridgeCtx, p.initialAuthTimeout)
		verifiedUID, aErr := p.checkChallengeBound(authCtx, token, expectedUID, nil, false)
		cancelAuth()
		if aErr != nil {
			closeBoth(wsClosePolicyViolation, "unauthorized", 0, "")
			return
		}
		bindChallengeIdentity(token, verifiedUID)
		if !authState.CompareAndSwap(authStatePending, authStateAuthed) {
			closeBoth(wsClosePolicyViolation, "auth_timeout", 0, "")
			return
		}
		if authTimer != nil {
			authTimer.Stop()
		}
		if bridgeCtx.Err() != nil {
			return
		}
		pendingOp = op
		pendingData = data
		hasPendingFrame = true
	}

	if p.hasChallengeVerifier() {
		// Never forward unverified Authorization or Cookie auth headers to Mattermost
		// when challenge verification governs upstream authentication.
		upstreamHeaders = nil
	}

	dialCtx, cancelDial := context.WithTimeout(bridgeCtx, p.dialTimeout)
	up, err := ws.Dial(dialCtx, p.mmWSURL, ws.DialOptions{
		Headers:    upstreamHeaders,
		Dial:       p.dialContext,
		MaxPayload: p.maxPayload,
	})
	cancelDial()
	if err != nil {
		if p.logger != nil && bridgeCtx.Err() == nil {
			p.logger.Warn("[mm-ws-proxy] upstream dial failed", servicelogger.Fields{"error": err.Error()})
		}
		closeBoth(wsCloseGoingAway, "upstream_dial_failed", 0, "")
		return
	}

	initialUpDeadline := p.readIdleTimeout
	if p.initialAuthTimeout > initialUpDeadline {
		initialUpDeadline = p.initialAuthTimeout
	}
	refreshUpstreamDeadline := func() {
		d := p.readIdleTimeout
		if !isAuthed() && initialUpDeadline > d {
			d = initialUpDeadline
		}
		_ = up.SetReadDeadline(time.Now().Add(d))
	}
	up.SetOnPong(refreshUpstreamDeadline)
	up.SetOnPing(refreshUpstreamDeadline)
	_ = up.SetReadDeadline(time.Now().Add(initialUpDeadline))

	mu.Lock()
	if closed {
		mu.Unlock()
		_ = up.WriteClose(wsCloseGoingAway, "server shutting down")
		_ = up.Close()
		return
	}
	upstream = up
	mu.Unlock()

	if isAuthed() {
		_ = browser.SetReadDeadline(time.Now().Add(p.readIdleTimeout))
		_ = up.SetReadDeadline(time.Now().Add(p.readIdleTimeout))
	}
	if hasPendingFrame {
		if werr := writeRelayedFrame(up, pendingOp, pendingData, p.writeTimeout); werr != nil {
			closeBoth(wsCloseGoingAway, "upstream_closed", 0, "")
			return
		}
	}

	pingDone := make(chan struct{})
	go func() {
		defer close(pingDone)
		ticker := time.NewTicker(p.pingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-bridgeCtx.Done():
				return
			case <-ticker.C:
				if !isAuthed() {
					continue
				}
				_ = up.SetWriteDeadline(time.Now().Add(p.writeTimeout))
				if err := up.WritePing(nil); err != nil {
					closeBoth(wsCloseGoingAway, "upstream_ping_failed", 0, "")
					return
				}
				_ = browser.SetWriteDeadline(time.Now().Add(p.writeTimeout))
				if err := browser.WritePing(nil); err != nil {
					closeBoth(0, "", wsCloseGoingAway, "browser_ping_failed")
					return
				}
			}
		}
	}()

	upDone := make(chan struct{})
	go func() {
		defer close(upDone)
		for {
			op, data, rerr := up.ReadMessage()
			if rerr != nil {
				var ce *ws.CloseError
				if errors.As(rerr, &ce) {
					closeBoth(ce.Code, ce.Reason, 0, "")
				} else {
					closeBoth(wsCloseGoingAway, "upstream_closed", 0, "")
				}
				return
			}
			refreshUpstreamDeadline()
			if authState.Load() == authStatePending && isMattermostHelloFrame(op, data) {
				if authState.CompareAndSwap(authStatePending, authStateAuthed) {
					if authTimer != nil {
						authTimer.Stop()
					}
					deadline := time.Now().Add(p.readIdleTimeout)
					_ = browser.SetReadDeadline(deadline)
					_ = up.SetReadDeadline(deadline)
				}
			}
			if werr := writeRelayedFrame(browser, op, data, p.writeTimeout); werr != nil {
				closeBoth(0, "", wsCloseGoingAway, "downstream_closed")
				return
			}
		}
	}()

	for {
		op, data, rerr := browser.ReadMessage()
		if rerr != nil {
			var ce *ws.CloseError
			if errors.As(rerr, &ce) {
				closeBoth(0, "", ce.Code, ce.Reason)
			} else if isTimeoutError(rerr) {
				if authState.CompareAndSwap(authStatePending, authStateTimedOut) || authState.Load() == authStateTimedOut {
					closeBoth(wsClosePolicyViolation, "auth_timeout", wsCloseGoingAway, "auth_timeout")
				} else {
					closeBoth(0, "", wsCloseGoingAway, "browser_idle_timeout")
				}
			} else {
				closeBoth(0, "", wsCloseGoingAway, "browser_closed")
			}
			break
		}
		if isAuthed() {
			refreshBrowserDeadline()
		}
		if p.hasChallengeVerifier() || strings.TrimSpace(expectedUID) != "" {
			token, isChallenge, pErr := parseStrictMattermostClientFrame(op, data)
			if pErr != nil {
				closeBoth(wsClosePolicyViolation, "invalid_frame", wsCloseGoingAway, "invalid_frame")
				break
			}
			if isChallenge {
				if token == "" {
					closeBoth(wsClosePolicyViolation, "unauthorized", wsCloseGoingAway, "unauthorized")
					break
				}
				authCtx, cancelAuth := context.WithTimeout(bridgeCtx, p.initialAuthTimeout)
				var tokenHashPtr *[sha256.Size]byte
				if hasExpectedTokenHash {
					tokenHashPtr = &expectedTokenHash
				}
				verifiedUID, aErr := p.checkChallengeBound(authCtx, token, expectedUID, tokenHashPtr, upgradeAuthed)
				cancelAuth()
				if aErr != nil {
					closeBoth(wsClosePolicyViolation, "unauthorized", wsCloseGoingAway, "unauthorized")
					break
				}
				bindChallengeIdentity(token, verifiedUID)
				if isAuthed() {
					refreshBrowserDeadline()
				}
			}
		}
		if werr := writeRelayedFrame(up, op, data, p.writeTimeout); werr != nil {
			closeBoth(wsCloseGoingAway, "upstream_closed", 0, "")
			break
		}
	}

	<-upDone
	<-pingDone
}

// MattermostUserStore resolves user lifecycle state for Mattermost WebSocket connections.
type MattermostUserStore interface {
	GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error)
}

// MattermostChallengeStore resolves users for Mattermost WebSocket authentication challenges.
type MattermostChallengeStore interface {
	MattermostUserStore
	FindUserByMattermostUserID(ctx context.Context, mmUserID string) (*platformstate.PlatformUserRecord, error)
}

// NewMattermostWSChallengeUserVerifier verifies that a Mattermost WS authentication_challenge
// token belongs to an active, non-suspended Octogee user and returns that user's Octogee UID.
func NewMattermostWSChallengeUserVerifier(mmInternalURL string, cache *MMCredsCache, store MattermostChallengeStore, client *http.Client) func(ctx context.Context, token string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(mmInternalURL), "/")
	if client == nil {
		client = &http.Client{
			Timeout: 5 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	return func(ctx context.Context, token string) (string, error) {
		token = strings.TrimSpace(token)
		if token == "" || store == nil {
			return "", errors.New("missing token or store")
		}
		if base == "" {
			return "", errors.New("mattermost URL misconfigured")
		}
		var snapSeq, tokSnapSeq uint64
		if cache != nil {
			snapSeq = cache.InvalidationSeq()
			tokSnapSeq = snapSeq
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v4/users/me", nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := client.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		var me struct {
			ID      string `json:"id"`
			Deleted int64  `json:"delete_at"`
		}
		if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&me) != nil || strings.TrimSpace(me.ID) == "" || me.Deleted != 0 {
			if cache != nil && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || (resp.StatusCode == http.StatusOK && me.Deleted != 0)) {
				cache.InvalidateToken(token)
			}
			return "", errors.New("invalid mattermost token")
		}
		mmUserID := strings.TrimSpace(me.ID)
		if cache != nil {
			if uid, cachedMMUserID, ok := cache.LookupByToken(token); ok {
				if strings.TrimSpace(cachedMMUserID) == mmUserID {
					rec, err := store.GetUser(ctx, uid)
					if err != nil {
						return "", err
					}
					if rec != nil && rec.MattermostUserID != nil && strings.TrimSpace(*rec.MattermostUserID) == mmUserID {
						if !UserAllowsInteractive(rec) {
							cache.Invalidate(uid)
							if strings.TrimSpace(rec.UID) != "" && rec.UID != uid {
								cache.Invalidate(rec.UID)
							}
							return "", errors.New("account inactive")
						}
						resolvedUID := uid
						if strings.TrimSpace(rec.UID) != "" {
							resolvedUID = rec.UID
						}
						checkUnchanged := func() bool {
							if cache.IsInvalidatedSince(uid, snapSeq) {
								return false
							}
							if resolvedUID != uid && cache.IsInvalidatedSince(resolvedUID, snapSeq) {
								return false
							}
							if cache.IsTokenInvalidatedSince(token, snapSeq) {
								return false
							}
							return true
						}
						if !checkUnchanged() {
							return "", errors.New("account inactive")
						}
						if slot, ok := ctx.Value(mmWSDeferredCacheCommitKey{}).(*func() bool); ok && slot != nil {
							*slot = checkUnchanged
						}
						return resolvedUID, nil
					}
				}
				tokSnapSeq, _ = cache.EvictStaleToken(uid, token, tokSnapSeq)
			}
		}
		rec, err := store.FindUserByMattermostUserID(ctx, mmUserID)
		if err != nil {
			return "", err
		}
		if rec == nil || strings.TrimSpace(rec.UID) == "" {
			return "", errors.New("account inactive")
		}
		if !UserAllowsInteractive(rec) || rec.MattermostUserID == nil || strings.TrimSpace(*rec.MattermostUserID) != mmUserID {
			if cache != nil {
				cache.Invalidate(rec.UID)
			}
			return "", errors.New("account inactive")
		}
		resolvedUID := rec.UID
		if cache != nil {
			commit := func() bool {
				return cache.SetIfUnchangedSince(resolvedUID, token, mmUserID, snapSeq, tokSnapSeq)
			}
			if slot, ok := ctx.Value(mmWSDeferredCacheCommitKey{}).(*func() bool); ok && slot != nil {
				*slot = commit
			} else if !commit() {
				return "", errors.New("account inactive")
			}
		}
		return resolvedUID, nil
	}
}

// NewMattermostWSChallengeVerifier verifies that a Mattermost WS authentication_challenge
// token belongs to an active, non-suspended Octogee user before allowing upstream relay.
func NewMattermostWSChallengeVerifier(mmInternalURL string, cache *MMCredsCache, store MattermostChallengeStore, client *http.Client) func(ctx context.Context, token string) error {
	verifyUser := NewMattermostWSChallengeUserVerifier(mmInternalURL, cache, store, client)
	return func(ctx context.Context, token string) error {
		uid, err := verifyUser(ctx, token)
		if err != nil {
			return err
		}
		if slot, ok := ctx.Value(mmWSResolvedChallengeUIDKey{}).(*string); ok && slot != nil {
			*slot = uid
		}
		return nil
	}
}

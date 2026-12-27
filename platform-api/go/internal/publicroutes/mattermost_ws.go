package publicroutes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	wsCloseGoingAway                     = 1001
	wsClosePolicyViolation               = 1008

	authStatePending  int32 = 0
	authStateAuthed   int32 = 1
	authStateTimedOut int32 = 2
)

var mmWSLocalhostOriginRe = regexp.MustCompile(`^http://localhost:\d+$`)

type MattermostWSDeps struct {
	MMInternalURL       string
	AllowedOrigins      []string
	AllowLocalOrigins   bool
	Getenv              func(string) string
	DialContext         func(ctx context.Context, network, addr string) (net.Conn, error)
	ShutdownCtx         context.Context
	MaxPayloadBytes     int64
	MaxConnections      int
	MaxConnsPerIP       int
	UpgradeLimiter      *middleware.RateLimiter
	InitialAuthTimeout  time.Duration
	PingInterval        time.Duration
	ReadIdleTimeout     time.Duration
	UpstreamDialTimeout time.Duration
	Logger              *servicelogger.Logger
}

type MattermostWSProxy struct {
	mmWSURL            string
	allowed            map[string]struct{}
	allowLocal         func() bool
	dialContext        func(ctx context.Context, network, addr string) (net.Conn, error)
	maxPayload         int64
	maxConnections     int
	maxConnsPerIP      int
	upgradeLimiter     *middleware.RateLimiter
	initialAuthTimeout time.Duration
	pingInterval       time.Duration
	readIdleTimeout    time.Duration
	dialTimeout        time.Duration
	logger             *servicelogger.Logger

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
		initialAuthTimeout = defaultMMWSInitialAuthTimeout
	}
	readIdle := deps.ReadIdleTimeout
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
		dialContext:        deps.DialContext,
		maxPayload:         maxPayload,
		maxConnections:     maxConns,
		maxConnsPerIP:      maxConnsPerIP,
		upgradeLimiter:     upgradeLimiter,
		initialAuthTimeout: initialAuthTimeout,
		pingInterval:       pingInterval,
		readIdleTimeout:    readIdle,
		dialTimeout:        dialTimeout,
		logger:             deps.Logger,
		ctx:                ctx,
		cancel:             cancel,
		activePerIP:        make(map[string]int),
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

	upstreamHeaders := extractUpstreamAuthHeaders(r)
	browser, err := ws.Upgrade(w, r, p.maxPayload)
	if err != nil {
		p.releaseConn(clientKey)
		ws.RejectHTTP(w, http.StatusBadRequest, "Bad Request")
		return
	}
	go p.runBridge(browser, clientKey, upstreamHeaders)
}

func relayCloseCode(code int) int {
	if code >= 1000 && code <= 4999 && code != 1004 && code != 1005 && code != 1006 && code != 1015 {
		return code
	}
	return wsCloseGoingAway
}

func writeRelayedFrame(dst *ws.Conn, op byte, data []byte) error {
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

func (p *MattermostWSProxy) runBridge(browser *ws.Conn, clientKey string, upstreamHeaders http.Header) {
	defer p.releaseConn(clientKey)

	bridgeCtx, cancelBridge := context.WithCancel(p.ctx)
	defer cancelBridge()

	var (
		mu        sync.Mutex
		upstream  *ws.Conn
		closed    bool
		authState atomic.Int32
	)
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
		if browserCode == 0 {
			_ = browser.Close()
		}
		if up != nil && upstreamCode == 0 {
			_ = up.Close()
		}
		if browserCode > 0 {
			_ = browser.WriteClose(relayCloseCode(browserCode), browserReason)
			_ = browser.Close()
		}
		if up != nil && upstreamCode > 0 {
			_ = up.WriteClose(relayCloseCode(upstreamCode), upstreamReason)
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
	_ = browser.SetReadDeadline(time.Now().Add(p.initialAuthTimeout))

	authTimer := time.AfterFunc(p.initialAuthTimeout, func() {
		if authState.CompareAndSwap(authStatePending, authStateTimedOut) {
			closeBoth(wsClosePolicyViolation, "auth_timeout", wsCloseGoingAway, "auth_timeout")
		}
	})
	defer authTimer.Stop()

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

	refreshUpstreamDeadline := func() {
		_ = up.SetReadDeadline(time.Now().Add(p.readIdleTimeout))
	}
	up.SetOnPong(refreshUpstreamDeadline)
	up.SetOnPing(refreshUpstreamDeadline)
	initialUpDeadline := p.readIdleTimeout
	if p.initialAuthTimeout > initialUpDeadline {
		initialUpDeadline = p.initialAuthTimeout
	}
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
				if err := up.WritePing(nil); err != nil {
					closeBoth(wsCloseGoingAway, "upstream_ping_failed", 0, "")
					return
				}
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
					authTimer.Stop()
					deadline := time.Now().Add(p.readIdleTimeout)
					_ = browser.SetReadDeadline(deadline)
					_ = up.SetReadDeadline(deadline)
				}
			}
			if werr := writeRelayedFrame(browser, op, data); werr != nil {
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
		if werr := writeRelayedFrame(up, op, data); werr != nil {
			closeBoth(wsCloseGoingAway, "upstream_closed", 0, "")
			break
		}
	}

	<-upDone
	<-pingDone
}

package publicroutes

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/ws"
)

const (
	MattermostWSPath        = "/api/v4/websocket"
	defaultMMWSDialTimeout  = 10 * time.Second
	defaultMMWSMaxConns     = 2048
	defaultMMWSPingInterval = 30 * time.Second
	defaultMMWSReadIdle     = 90 * time.Second
	wsCloseGoingAway        = 1001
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
	PingInterval        time.Duration
	ReadIdleTimeout     time.Duration
	UpstreamDialTimeout time.Duration
	Logger              *servicelogger.Logger
}

type MattermostWSProxy struct {
	mmWSURL         string
	allowed         map[string]struct{}
	allowLocal      func() bool
	dialContext     func(ctx context.Context, network, addr string) (net.Conn, error)
	maxPayload      int64
	maxConnections  int
	pingInterval    time.Duration
	readIdleTimeout time.Duration
	dialTimeout     time.Duration
	logger          *servicelogger.Logger

	ctx    context.Context
	cancel context.CancelFunc

	mu          sync.Mutex
	activeConns int
	closed      bool
	wg          sync.WaitGroup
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
		maxConns = defaultMMWSMaxConns
	}
	pingInterval := deps.PingInterval
	if pingInterval <= 0 {
		pingInterval = defaultMMWSPingInterval
	}
	readIdle := deps.ReadIdleTimeout
	if readIdle <= 0 {
		readIdle = defaultMMWSReadIdle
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
		dialContext:     deps.DialContext,
		maxPayload:      maxPayload,
		maxConnections:  maxConns,
		pingInterval:    pingInterval,
		readIdleTimeout: readIdle,
		dialTimeout:     dialTimeout,
		logger:          deps.Logger,
		ctx:             ctx,
		cancel:          cancel,
	}
}

func (p *MattermostWSProxy) Close() {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	p.cancel()
	p.wg.Wait()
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
	if p.activeConns >= p.maxConnections {
		p.mu.Unlock()
		ws.RejectHTTP(w, http.StatusServiceUnavailable, "Too Many WebSocket Connections")
		return
	}
	p.activeConns++
	p.wg.Add(1)
	p.mu.Unlock()

	browser, err := ws.Upgrade(w, r, p.maxPayload)
	if err != nil {
		p.mu.Lock()
		p.activeConns--
		p.mu.Unlock()
		p.wg.Done()
		ws.RejectHTTP(w, http.StatusBadRequest, "Bad Request")
		return
	}
	go p.runBridge(browser)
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

func (p *MattermostWSProxy) runBridge(browser *ws.Conn) {
	defer func() {
		p.mu.Lock()
		p.activeConns--
		p.mu.Unlock()
		p.wg.Done()
	}()

	var (
		mu       sync.Mutex
		upstream *ws.Conn
		closed   bool
	)
	bridgeDone := make(chan struct{})
	var stopPingOnce sync.Once
	stopPing := func() { stopPingOnce.Do(func() { close(bridgeDone) }) }
	defer stopPing()

	closeBoth := func(browserCode int, browserReason string, upstreamCode int, upstreamReason string) {
		mu.Lock()
		if closed {
			mu.Unlock()
			return
		}
		closed = true
		up := upstream
		mu.Unlock()

		if browserCode > 0 {
			_ = browser.WriteClose(relayCloseCode(browserCode), browserReason)
		}
		_ = browser.Close()
		if up != nil {
			if upstreamCode > 0 {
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

	dialCtx, cancelDial := context.WithTimeout(p.ctx, p.dialTimeout)
	up, err := ws.Dial(dialCtx, p.mmWSURL, ws.DialOptions{
		Dial:       p.dialContext,
		MaxPayload: p.maxPayload,
	})
	cancelDial()
	if err != nil {
		if p.logger != nil {
			p.logger.Warn("[mm-ws-proxy] upstream dial failed", servicelogger.Fields{"error": err.Error()})
		}
		closeBoth(wsCloseGoingAway, "upstream_dial_failed", 0, "")
		return
	}

	mu.Lock()
	if closed {
		mu.Unlock()
		_ = up.WriteClose(wsCloseGoingAway, "server shutting down")
		_ = up.Close()
		return
	}
	upstream = up
	mu.Unlock()

	refreshReadDeadline := func(c *ws.Conn) {
		if p.readIdleTimeout > 0 {
			_ = c.SetReadDeadline(time.Now().Add(p.readIdleTimeout))
		}
	}
	browser.SetOnPong(func() { refreshReadDeadline(browser) })
	up.SetOnPong(func() { refreshReadDeadline(up) })
	refreshReadDeadline(browser)
	refreshReadDeadline(up)

	pingDone := make(chan struct{})
	go func() {
		defer close(pingDone)
		ticker := time.NewTicker(p.pingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-bridgeDone:
				return
			case <-p.ctx.Done():
				return
			case <-ticker.C:
				if err := browser.WritePing(nil); err != nil {
					closeBoth(wsCloseGoingAway, "ping_failed", wsCloseGoingAway, "downstream_closed")
					return
				}
				if err := up.WritePing(nil); err != nil {
					closeBoth(wsCloseGoingAway, "upstream_closed", wsCloseGoingAway, "ping_failed")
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
			refreshReadDeadline(up)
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
			} else {
				closeBoth(0, "", wsCloseGoingAway, "browser_closed")
			}
			break
		}
		refreshReadDeadline(browser)
		if werr := writeRelayedFrame(up, op, data); werr != nil {
			closeBoth(wsCloseGoingAway, "upstream_closed", 0, "")
			break
		}
	}

	<-upDone
	closeBoth(0, "", 0, "")
	stopPing()
	<-pingDone
}

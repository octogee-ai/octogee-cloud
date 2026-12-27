package openclawcontrol

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/jstext"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/logging"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/metrics"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/rollroster"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

const (
	SessionCookieName            = "__Secure-octogee-openclaw"
	WakeSessionCookieName        = "octogee_gw_session"
	WakeSessionHMACSecretEnvName = "SLEEP_WAKE_AUTH_HMAC_SECRET"
	SessionIdleTimeout           = 15 * time.Minute
	MaxBrowserWSFrameBytes       = 1_048_576
	MaxUpstreamWSFrameBytes      = 25 * 1024 * 1024
	DefaultHTTPTimeout           = 15 * time.Second
	DefaultRPCTimeout            = 15 * time.Second
	DefaultMutationRPCTimeout    = 30 * time.Second
	DefaultLongRunningTimeout    = 60 * time.Second
	DefaultAuthInterval          = 10 * time.Second
	DefaultMaxSockets            = 2
	MobileMaxSockets             = 6
	MobileMaxInFlight            = 8
	DefaultMaxDesktopStreams     = 8
	DefaultMaxInFlight           = 64
	DefaultMutationLimit         = 30
	DefaultMutationWindow        = 60 * time.Second
	DashboardErrorEvent          = "octogee-openclaw-dashboard-error"
	CapabilityHeartbeatFile      = "dashboard_bridge.capability.json"
	CapabilityProtocol           = "openclaw-dashboard-bridge"
	CapabilityProtocolVersion    = 1
)

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

type Session struct {
	SessionID         string
	UID               string
	GatewayID         string
	WorkspaceSlug     string
	RevisionID        string
	IdleExpiresAt     time.Time
	AbsoluteExpiresAt time.Time
}

type storedSession struct {
	SID              string `json:"sid"`
	UID              string `json:"uid"`
	GID              string `json:"gid"`
	WID              string `json:"wid"`
	RID              string `json:"rid"`
	AbsMs            int64  `json:"abs"`
	lastActivityAtMs int64
}

type SessionManager struct {
	mu       sync.Mutex
	key      []byte
	now      func() time.Time
	idle     time.Duration
	sessions map[string]*storedSession
}

func NewSessionManager(key []byte, idle time.Duration, now func() time.Time) *SessionManager {
	if len(key) < 32 {
		key = make([]byte, 32)
		_, _ = rand.Read(key)
	}
	if idle <= 0 {
		idle = SessionIdleTimeout
	}
	if now == nil {
		now = time.Now
	}
	return &SessionManager{
		key:      append([]byte(nil), key...),
		now:      now,
		idle:     idle,
		sessions: make(map[string]*storedSession),
	}
}

func (m *SessionManager) Issue(sessionID, uid, gatewayID, workspaceSlug, revisionID string, absExpiresAt time.Time) (Session, string, error) {
	nowMs := m.now().UnixMilli()
	absMs := absExpiresAt.UnixMilli()
	if absMs <= nowMs {
		return Session{}, "", errors.New("absolute expiry must be in the future")
	}
	st := &storedSession{
		SID:              sessionID,
		UID:              uid,
		GID:              gatewayID,
		WID:              workspaceSlug,
		RID:              revisionID,
		AbsMs:            absMs,
		lastActivityAtMs: nowMs,
	}
	m.mu.Lock()
	m.sessions[sessionID] = st
	sess := m.projectLocked(st)
	cookie := m.cookieForLocked(st, nowMs)
	m.mu.Unlock()
	return sess, cookie, nil
}

func (m *SessionManager) Verify(cookieHeader, gatewayID, revisionID string) (Session, bool) {
	tok := extractCookie(cookieHeader, SessionCookieName)
	if tok == "" {
		return Session{}, false
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return Session{}, false
	}
	mac := hmac.New(sha256.New, m.key)
	mac.Write([]byte(parts[0]))
	expected := mac.Sum(nil)
	provided, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || !hmac.Equal(provided, expected) {
		return Session{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return Session{}, false
	}
	var payload storedSession
	if err := json.Unmarshal(raw, &payload); err != nil {
		return Session{}, false
	}
	if payload.SID == "" || payload.UID == "" || payload.GID != gatewayID || payload.WID == "" || payload.RID != revisionID {
		return Session{}, false
	}
	nowMs := m.now().UnixMilli()
	idleMs := m.idle.Milliseconds()
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.sessions[payload.SID]
	if st == nil || st.UID != payload.UID || st.GID != payload.GID || st.WID != payload.WID || st.RID != payload.RID || st.AbsMs != payload.AbsMs {
		return Session{}, false
	}
	if st.AbsMs <= nowMs || st.lastActivityAtMs+idleMs <= nowMs {
		delete(m.sessions, st.SID)
		return Session{}, false
	}
	return m.projectLocked(st), true
}

func (m *SessionManager) TouchSession(sess Session) (Session, string, bool) {
	nowMs := m.now().UnixMilli()
	idleMs := m.idle.Milliseconds()
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.sessions[sess.SessionID]
	if st == nil || st.UID != sess.UID || st.GID != sess.GatewayID || st.WID != sess.WorkspaceSlug || st.RID != sess.RevisionID || st.AbsMs != sess.AbsoluteExpiresAt.UnixMilli() {
		return Session{}, "", false
	}
	if st.AbsMs <= nowMs || st.lastActivityAtMs+idleMs <= nowMs {
		delete(m.sessions, st.SID)
		return Session{}, "", false
	}
	st.lastActivityAtMs = nowMs
	return m.projectLocked(st), m.cookieForLocked(st, nowMs), true
}

func (m *SessionManager) Revoke(sessionID string) {
	m.mu.Lock()
	delete(m.sessions, sessionID)
	m.mu.Unlock()
}

func (m *SessionManager) PruneExpired() {
	if m == nil {
		return
	}
	nowMs := m.now().UnixMilli()
	idleMs := m.idle.Milliseconds()
	m.mu.Lock()
	for sid, st := range m.sessions {
		if st.AbsMs <= nowMs || st.lastActivityAtMs+idleMs <= nowMs {
			delete(m.sessions, sid)
		}
	}
	m.mu.Unlock()
}

func (m *SessionManager) projectLocked(st *storedSession) Session {
	idleExpMs := st.lastActivityAtMs + m.idle.Milliseconds()
	if st.AbsMs < idleExpMs {
		idleExpMs = st.AbsMs
	}
	return Session{
		SessionID:         st.SID,
		UID:               st.UID,
		GatewayID:         st.GID,
		WorkspaceSlug:     st.WID,
		RevisionID:        st.RID,
		IdleExpiresAt:     time.UnixMilli(idleExpMs),
		AbsoluteExpiresAt: time.UnixMilli(st.AbsMs),
	}
}

func (m *SessionManager) cookieForLocked(st *storedSession, nowMs int64) string {
	raw, _ := json.Marshal(st)
	body := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, m.key)
	mac.Write([]byte(body))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	maxAge := int((st.AbsMs - nowMs) / 1000)
	if maxAge < 1 {
		maxAge = 1
	}
	return fmt.Sprintf("%s=%s.%s; Path=/g/%s/openclaw; HttpOnly; Secure; SameSite=None; Partitioned; Max-Age=%d",
		SessionCookieName, body, sig, st.GID, maxAge)
}

func extractCookie(header, name string) string {
	for _, part := range strings.Split(header, ";") {
		idx := strings.IndexByte(part, '=')
		if idx < 0 {
			continue
		}
		if strings.TrimSpace(part[:idx]) == name {
			return strings.TrimSpace(part[idx+1:])
		}
	}
	return ""
}

type ResourceIdentity struct {
	UID       string
	GatewayID string
	SessionID string
}

type limiterEntry struct {
	sockets                 int
	desktopStreams          int
	inFlight                int
	mutationCount           int
	mutationWindowStartedMs int64
}

type ResourceLimiter struct {
	mu             sync.Mutex
	entries        map[string]*limiterEntry
	maxSockets     int
	maxDesktop     int
	maxInFlight    int
	mutationLimit  int
	mutationWindow time.Duration
	now            func() time.Time
}

func NewResourceLimiter() *ResourceLimiter {
	return &ResourceLimiter{
		entries:        make(map[string]*limiterEntry),
		maxSockets:     DefaultMaxSockets,
		maxDesktop:     DefaultMaxDesktopStreams,
		maxInFlight:    DefaultMaxInFlight,
		mutationLimit:  DefaultMutationLimit,
		mutationWindow: DefaultMutationWindow,
		now:            time.Now,
	}
}

func NewMobileResourceLimiter() *ResourceLimiter {
	l := NewResourceLimiter()
	l.maxSockets = MobileMaxSockets
	l.maxInFlight = MobileMaxInFlight
	return l
}

func (s *Surface) MobileLimiter() *ResourceLimiter {
	return s.mobileLimiter
}

func (s *Surface) FlushCaches() {
	if s == nil {
		return
	}
	if s.opts.AuthCache != nil {
		s.opts.AuthCache.Flush()
	}
	if s.opts.DesktopTickets != nil {
		s.opts.DesktopTickets.Flush()
	}
	if s.opts.Sessions != nil {
		s.opts.Sessions.PruneExpired()
	}
}

func (l *ResourceLimiter) key(id ResourceIdentity) string {
	return id.UID + "\x00" + id.GatewayID + "\x00" + id.SessionID
}

func (l *ResourceLimiter) entryLocked(k string) *limiterEntry {
	e := l.entries[k]
	if e == nil {
		e = &limiterEntry{mutationWindowStartedMs: l.now().UnixMilli()}
		l.entries[k] = e
	}
	return e
}

func (l *ResourceLimiter) cleanupLocked(k string, e *limiterEntry) {
	if e.sockets == 0 && e.desktopStreams == 0 && e.inFlight == 0 && e.mutationCount == 0 {
		delete(l.entries, k)
	}
}

func (l *ResourceLimiter) AcquireSocket(id ResourceIdentity) (func(), bool) {
	k := l.key(id)
	l.mu.Lock()
	e := l.entryLocked(k)
	if e.sockets >= l.maxSockets {
		l.mu.Unlock()
		return nil, false
	}
	e.sockets++
	l.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			if cur := l.entries[k]; cur != nil && cur.sockets > 0 {
				cur.sockets--
				l.cleanupLocked(k, cur)
			}
			l.mu.Unlock()
		})
	}, true
}

func (l *ResourceLimiter) AcquireDesktopStream(id ResourceIdentity) (func(), bool) {
	k := l.key(id)
	l.mu.Lock()
	e := l.entryLocked(k)
	if e.desktopStreams >= l.maxDesktop {
		l.mu.Unlock()
		return nil, false
	}
	e.desktopStreams++
	l.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			if cur := l.entries[k]; cur != nil && cur.desktopStreams > 0 {
				cur.desktopStreams--
				l.cleanupLocked(k, cur)
			}
			l.mu.Unlock()
		})
	}, true
}

func (l *ResourceLimiter) AcquireRequest(id ResourceIdentity) (func(), bool) {
	k := l.key(id)
	l.mu.Lock()
	e := l.entryLocked(k)
	if e.inFlight >= l.maxInFlight {
		l.mu.Unlock()
		return nil, false
	}
	e.inFlight++
	l.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			if cur := l.entries[k]; cur != nil && cur.inFlight > 0 {
				cur.inFlight--
				l.cleanupLocked(k, cur)
			}
			l.mu.Unlock()
		})
	}, true
}

func (l *ResourceLimiter) ConsumeMutation(id ResourceIdentity) bool {
	k := l.key(id)
	nowMs := l.now().UnixMilli()
	winMs := l.mutationWindow.Milliseconds()
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.entryLocked(k)
	if nowMs >= e.mutationWindowStartedMs+winMs || nowMs < e.mutationWindowStartedMs {
		e.mutationWindowStartedMs = nowMs
		e.mutationCount = 0
	}
	if e.mutationCount >= l.mutationLimit {
		return false
	}
	e.mutationCount++
	return true
}

type DesktopObserverTicket struct {
	SessionID   string
	GatewayID   string
	RevisionID  string
	Path        string
	ExpiresAtMs int64
}

type DesktopObserverTickets struct {
	mu      sync.Mutex
	now     func() time.Time
	pending map[string]DesktopObserverTicket
}

var desktopWsPathRe = regexp.MustCompile(`^/desktop/observe\?token=[A-Za-z0-9_-]+$`)

func NewDesktopObserverTickets(now func() time.Time) *DesktopObserverTickets {
	if now == nil {
		now = time.Now
	}
	return &DesktopObserverTickets{
		now:     now,
		pending: make(map[string]DesktopObserverTicket),
	}
}

func (d *DesktopObserverTickets) sweepLocked(nowMs int64) {
	for tok, t := range d.pending {
		if t.ExpiresAtMs <= nowMs {
			delete(d.pending, tok)
		}
	}
}

func (d *DesktopObserverTickets) Flush() {
	if d == nil {
		return
	}
	d.mu.Lock()
	clear(d.pending)
	d.mu.Unlock()
}

func (d *DesktopObserverTickets) Project(frame map[string]any, sess Session) (map[string]any, error) {
	if typ, _ := frame["type"].(string); typ != "res" {
		return frame, nil
	}
	if ok, _ := frame["ok"].(bool); !ok {
		return frame, nil
	}
	payload, _ := frame["payload"].(map[string]any)
	if payload == nil {
		return nil, errors.New("invalid desktop observer response")
	}
	transport, _ := payload["transport"].(string)
	wsPath, _ := payload["wsPath"].(string)
	expMs, okExp := payload["expiresAtMs"].(float64)
	if transport != "rfb" || !desktopWsPathRe.MatchString(wsPath) || !okExp {
		return nil, errors.New("OpenClaw returned an invalid desktop observer response")
	}
	nowMs := d.now().UnixMilli()
	d.mu.Lock()
	d.sweepLocked(nowMs)
	if len(d.pending) >= 128 {
		d.mu.Unlock()
		return nil, errors.New("too many unclaimed desktop observers")
	}
	tok := newUUID()
	exp := int64(expMs)
	maxExp := nowMs + int64((30*time.Second)/time.Millisecond)
	if maxExp < exp {
		exp = maxExp
	}
	d.pending[tok] = DesktopObserverTicket{
		SessionID:   sess.SessionID,
		GatewayID:   sess.GatewayID,
		RevisionID:  sess.RevisionID,
		Path:        wsPath,
		ExpiresAtMs: exp,
	}
	d.mu.Unlock()
	out := cloneMap(frame)
	outPayload := cloneMap(payload)
	outPayload["wsPath"] = fmt.Sprintf("/g/%s/openclaw/desktop/observe?token=%s", sess.GatewayID, tok)
	out["payload"] = outPayload
	return out, nil
}

func (d *DesktopObserverTickets) Redeem(token string, sess Session) (string, bool) {
	nowMs := d.now().UnixMilli()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sweepLocked(nowMs)
	t, ok := d.pending[token]
	if !ok || t.SessionID != sess.SessionID || t.GatewayID != sess.GatewayID || t.RevisionID != sess.RevisionID {
		return "", false
	}
	delete(d.pending, token)
	return t.Path, true
}

func BridgeDesktopObserver(
	browser *ws.Conn,
	upstreamURL string,
	dialCtx func(ctx context.Context, network, addr string) (net.Conn, error),
	authorize func(context.Context) bool,
	touch func() bool,
	release func(),
	authInterval time.Duration,
) {
	defer release()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dialContext, dialCancel := context.WithTimeout(ctx, 10*time.Second)
	upstream, _, err := ws.Dial(dialContext, upstreamURL, ws.DialOptions{
		HandshakeTimeout: 10 * time.Second,
		MaxPayloadBytes:  16 * 1024 * 1024,
		DialContext:      dialCtx,
	})
	dialCancel()
	if err != nil {
		browser.Terminate()
		return
	}
	defer upstream.Terminate()

	if authInterval > 0 && authorize != nil {
		go func() {
			ticker := time.NewTicker(authInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if !authorize(ctx) {
						cancel()
						browser.Terminate()
						upstream.Terminate()
						return
					}
				}
			}
		}()
	}

	bStream := ws.NewBinaryStream(browser)
	uStream := ws.NewBinaryStream(upstream)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		defer cancel()
		buf := make([]byte, 32*1024)
		for {
			n, err := bStream.Read(buf)
			if n > 0 {
				if touch != nil && !touch() {
					return
				}
				if _, werr := uStream.Write(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		defer cancel()
		_, _ = io.Copy(bStream, uStream)
	}()
	wg.Wait()
}

type RedemptionResponse struct {
	UID           string `json:"uid"`
	GatewayID     string `json:"gatewayId"`
	WorkspaceSlug string `json:"workspaceSlug"`
	RevisionID    string `json:"revisionId"`
	ExpiresAt     int64  `json:"expiresAt"`
}

type Broker interface {
	Redeem(ctx context.Context, ticket, sessionID, gatewayID, revisionID string) (*RedemptionResponse, error)
	Authorize(ctx context.Context, sessionID, gatewayID, revisionID string) (bool, error)
}

type BrokerError struct {
	Kind    string
	Message string
}

func (e *BrokerError) Error() string {
	return e.Message
}

type HTTPBroker struct {
	baseURL   string
	client    *http.Client
	tokenPath string
	getenv    func(string) string
}

func NewHTTPBroker(baseURL string, client *http.Client, tokenPath string, getenv func(string) string) *HTTPBroker {
	if getenv == nil {
		getenv = os.Getenv
	}
	return &HTTPBroker{
		baseURL:   strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		client:    client,
		tokenPath: tokenPath,
		getenv:    getenv,
	}
}

func (b *HTTPBroker) post(ctx context.Context, reqPath string, body map[string]any) (*http.Response, error) {
	raw, _ := json.Marshal(body)
	hdr := make(http.Header)
	hdr.Set("Content-Type", "application/json")
	// InternalFetch bounds the entire exchange including response reads.
	resp, err := auth.InternalFetch(ctx, http.MethodPost, b.baseURL+reqPath, hdr, raw, auth.InternalFetchOptions{
		Client:    b.client,
		TokenPath: b.tokenPath,
		Timeout:   5 * time.Second,
		Getenv:    b.getenv,
	})
	if err != nil {
		kind := "unavailable"
		if errors.Is(err, context.DeadlineExceeded) {
			kind = "timeout"
		}
		return nil, &BrokerError{Kind: kind, Message: err.Error()}
	}
	return resp, nil
}

func (b *HTTPBroker) Redeem(ctx context.Context, ticket, sessionID, gatewayID, revisionID string) (*RedemptionResponse, error) {
	resp, err := b.post(ctx, "/internal/openclaw-control/redeem", map[string]any{
		"gatewayId":  gatewayID,
		"revisionId": revisionID,
		"sessionId":  sessionID,
		"ticket":     ticket,
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &BrokerError{Kind: "unavailable", Message: fmt.Sprintf("broker returned %d", resp.StatusCode)}
	}
	var out RedemptionResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return nil, &BrokerError{Kind: "unavailable", Message: "invalid redeem JSON"}
	}
	if out.UID == "" || out.GatewayID == "" || out.WorkspaceSlug == "" || out.RevisionID == "" || out.ExpiresAt <= 0 {
		return nil, &BrokerError{Kind: "unavailable", Message: "incomplete redeem response"}
	}
	return &out, nil
}

func (b *HTTPBroker) Authorize(ctx context.Context, sessionID, gatewayID, revisionID string) (bool, error) {
	resp, err := b.post(ctx, "/internal/openclaw-control/authorize", map[string]any{
		"gatewayId":  gatewayID,
		"revisionId": revisionID,
		"sessionId":  sessionID,
	})
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode != http.StatusNoContent {
		return false, &BrokerError{Kind: "unavailable", Message: fmt.Sprintf("authorize broker returned %d", resp.StatusCode)}
	}
	return true, nil
}

type AuthorizationCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	now     func() time.Time
	broker  Broker
	entries map[string]int64
}

func NewAuthorizationCache(broker Broker, ttl time.Duration) *AuthorizationCache {
	if ttl <= 0 {
		ttl = 10 * time.Second
	}
	return &AuthorizationCache{
		ttl:     ttl,
		now:     time.Now,
		broker:  broker,
		entries: make(map[string]int64),
	}
}

func (c *AuthorizationCache) Flush() {
	if c == nil {
		return
	}
	c.mu.Lock()
	clear(c.entries)
	c.mu.Unlock()
}

func (c *AuthorizationCache) Authorize(ctx context.Context, sessionID, gatewayID, revisionID string, forceRefresh bool) (bool, error) {
	key := gatewayID + "\x00" + revisionID + "\x00" + sessionID
	nowMs := c.now().UnixMilli()
	c.mu.Lock()
	for k, expMs := range c.entries {
		if expMs <= nowMs {
			delete(c.entries, k)
		}
	}
	if !forceRefresh {
		if expMs, ok := c.entries[key]; ok && expMs > nowMs {
			c.mu.Unlock()
			return true, nil
		}
	}
	c.mu.Unlock()

	allowed, err := c.broker.Authorize(ctx, sessionID, gatewayID, revisionID)
	c.mu.Lock()
	if err != nil || !allowed {
		delete(c.entries, key)
	} else {
		c.entries[key] = c.now().UnixMilli() + c.ttl.Milliseconds()
	}
	c.mu.Unlock()
	return allowed, err
}

type WorkspaceServingState string

const (
	ServingStateServing       WorkspaceServingState = "serving"
	ServingStateNotServing    WorkspaceServingState = "not-serving"
	ServingStateRosterLoading WorkspaceServingState = "roster-loading"
)

type WorkspaceServingResolver func() WorkspaceServingState

func WorkspaceServingDenial(state WorkspaceServingState) string {
	switch state {
	case ServingStateServing:
		return ""
	case ServingStateRosterLoading:
		return "roster-loading"
	default:
		return "workspace-not-serving"
	}
}

func NewWorkspaceServingResolver(gatewayClass string, claimedOwnerUID func() string, store *rollroster.Store) WorkspaceServingResolver {
	if gatewayClass == "shared" {
		return func() WorkspaceServingState { return ServingStateServing }
	}
	return func() WorkspaceServingState {
		uid := ""
		if claimedOwnerUID != nil {
			uid = claimedOwnerUID()
		}
		if uid == "" {
			return ServingStateNotServing
		}
		if store == nil || !store.Loaded() {
			return ServingStateRosterLoading
		}
		e, ok := store.Get(uid)
		if !ok || e.State != rollroster.StateServing {
			return ServingStateNotServing
		}
		return ServingStateServing
	}
}

var (
	dashboardRoutes = map[string]bool{
		"/activity": true, "/agents": true, "/ai-agents": true, "/apps": true, "/appearance": true,
		"/automation": true, "/automations": true, "/channels": true, "/chat": true, "/communications": true,
		"/config": true, "/cron": true, "/custodian": true, "/dashboard": true, "/dashboards": true,
		"/debug": true, "/dreaming": true, "/dreams": true, "/infrastructure": true, "/instances": true,
		"/logs": true, "/lobsterdex": true, "/mcp": true, "/memory-import": true, "/model-providers": true,
		"/model-setup": true, "/new": true, "/nodes": true, "/overview": true, "/plugin": true,
		"/portals": true, "/profile": true, "/sessions": true,
		"/settings/about": true, "/settings/advanced": true, "/settings/agents": true, "/settings/approvals": true,
		"/settings/ai-agents": true, "/settings/appearance": true, "/settings/automation": true,
		"/settings/channels": true, "/settings/cloud-workers": true, "/settings/communications": true,
		"/settings/connection": true, "/settings/devices": true, "/settings/general": true,
		"/settings/infrastructure": true, "/settings/labs": true, "/settings/lobsterdex": true,
		"/settings/mcp": true, "/settings/memory": true, "/settings/memory-import": true,
		"/settings/model-providers": true, "/settings/model-setup": true, "/settings/notifications": true,
		"/settings/plugins": true, "/settings/profile": true, "/settings/secrets": true,
		"/settings/security": true, "/settings/sessions": true, "/settings/talk": true,
		"/settings/updates": true, "/settings/worktrees": true, "/skills": true, "/skills/workshop": true,
		"/tasks": true, "/usage": true, "/workboard": true, "/worktrees": true,
	}
	dashboardRootAssets = map[string]bool{
		"/apple-touch-icon.png": true, "/favicon-32.png": true, "/favicon.ico": true,
		"/favicon.svg": true, "/manifest.webmanifest": true, "/sw.js": true,
	}
	dashboardStaticExts = map[string]bool{
		".css": true, ".gif": true, ".ico": true, ".jpeg": true, ".jpg": true,
		".js": true, ".json": true, ".map": true, ".png": true, ".svg": true,
		".txt": true, ".wasm": true, ".webmanifest": true, ".webp": true,
	}
	dashboardFontExts  = map[string]bool{".css": true, ".woff2": true}
	allowedReqHeaders  = map[string]bool{"accept": true, "accept-language": true, "cache-control": true, "content-type": true, "if-match": true, "if-modified-since": true, "if-none-match": true, "if-unmodified-since": true, "pragma": true}
	allowedRespHeaders = map[string]bool{"cache-control": true, "content-security-policy": true, "content-disposition": true, "content-language": true, "content-length": true, "content-type": true, "etag": true, "last-modified": true, "vary": true}
	sensitiveParamRe   = regexp.MustCompile(`(?i)(?:token|ticket|secret|session|auth|key)`)
	sessionSelectorRe  = regexp.MustCompile(`^[A-Za-z0-9:_-]{1,256}$`)
	assetSegmentRe     = regexp.MustCompile(`^[A-Za-z0-9@+._-]+$`)
	providerIconRe     = regexp.MustCompile(`^/provider-icons/ProviderIcon-[A-Za-z0-9_-]+\.svg$`)
	artworkRe          = regexp.MustCompile(`^/(?:plugin-art|community-art)/[A-Za-z0-9_-]+\.webp$`)
	themeRe            = regexp.MustCompile(`^/themes/[A-Za-z0-9_-]+\.css$`)
	controlResPathRe   = regexp.MustCompile(`^/(?:avatar|__openclaw__/(?:catalog-icon|channel-avatar|link-favicon|plugin-icon|workspace-icon))/([^/]+)$`)
	userAvatarPathRe   = regexp.MustCompile(`^/api/users/([^/]+)/avatar$`)
	dynamicChatDashRe  = regexp.MustCompile(`(?i)^/(?:chat|dashboard)/([A-Za-z0-9][A-Za-z0-9._~:%-]{0,511})$`)
	dynamicAgentSetRe  = regexp.MustCompile(`(?i)^/settings/agents/([A-Za-z0-9][A-Za-z0-9._~:%-]{0,511})(?:/([A-Za-z0-9][A-Za-z0-9._~:%-]{0,511}))?$`)
	dynamicWorkboardRe = regexp.MustCompile(`(?i)^/workboard/([A-Za-z0-9][A-Za-z0-9._~:%-]{0,511})$`)
	dynamicMemoryRe    = regexp.MustCompile(`(?i)^/settings/memory/(?:memories|dreams|settings)$`)
	sessionRouteRe     = regexp.MustCompile(`^/(?:chat|dashboard)/([A-Za-z0-9][A-Za-z0-9._~-]{0,511})/(.+)$`)
	sessionSegmentRe   = regexp.MustCompile(`^[A-Za-z0-9._~:%-]{1,512}$`)
	launchTicketRe     = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	dotOrSlashEscapeRe = regexp.MustCompile(`(?i)%(?:2e|5c)`)
	slashEscapeRe      = regexp.MustCompile(`(?i)%2f`)
)

func OpenClawControlUpstreamBase(getenv func(string) string) (*url.URL, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	raw := strings.TrimSpace(getenv("OPENCLAW_GATEWAY_URL"))
	if raw == "" {
		raw = "http://127.0.0.1:18789"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("OpenClaw Dashboard upstream must be a bare HTTP loopback origin")
	}
	h := strings.ToLower(u.Hostname())
	ip := net.ParseIP(strings.Trim(h, "[]"))
	loopback := h == "localhost" || h == "::1" || (ip != nil && ip.To4() != nil && strings.HasPrefix(h, "127."))
	if !loopback {
		return nil, errors.New("OpenClaw Dashboard upstream must use a loopback address")
	}
	return u, nil
}

func OpenClawControlUpstreamPath(originalURL, gatewayID string) (string, error) {
	rawPath := strings.SplitN(originalURL, "?", 2)[0]
	if !strings.HasPrefix(rawPath, "/") || strings.Contains(rawPath, "\\") || strings.Contains(rawPath, "..") || dotOrSlashEscapeRe.MatchString(rawPath) {
		return "", errors.New("OpenClaw Dashboard request path is outside its base path")
	}
	u, err := url.Parse(originalURL)
	if err != nil {
		return "", errors.New("invalid dashboard URL")
	}
	encoded := u.EscapedPath()
	for k, vals := range u.Query() {
		if strings.HasSuffix(encoded, "/openclaw/chat") && k == "session" && len(vals) == 1 && sessionSelectorRe.MatchString(vals[0]) {
			continue
		}
		if sensitiveParamRe.MatchString(k) {
			return "", errors.New("OpenClaw Dashboard request contains a sensitive query parameter")
		}
	}
	publicBase := "/api/g/" + gatewayID + "/openclaw"
	strippedBase := "/openclaw"
	var inboundBase string
	if encoded == publicBase || strings.HasPrefix(encoded, publicBase+"/") {
		inboundBase = publicBase
	} else if encoded == strippedBase || strings.HasPrefix(encoded, strippedBase+"/") {
		inboundBase = strippedBase
	}
	if inboundBase == "" {
		return "", errors.New("OpenClaw Dashboard request path is outside its base path")
	}
	suffix := encoded[len(inboundBase):]
	if slashEscapeRe.MatchString(rawPath) && !isControlResourceOrApproval(suffix) {
		return "", errors.New("OpenClaw Dashboard request path is outside its base path")
	}
	if u.RawQuery != "" {
		return "/g/" + gatewayID + "/openclaw" + suffix + "?" + u.RawQuery, nil
	}
	return "/g/" + gatewayID + "/openclaw" + suffix, nil
}

func isControlResourceOrApproval(suffix string) bool {
	if suffix == "" {
		suffix = "/"
	}
	if m := controlResPathRe.FindStringSubmatch(suffix); len(m) == 2 {
		if dec, err := url.PathUnescape(m[1]); err == nil && dec != "" && !strings.ContainsFunc(dec, unicode.IsControl) {
			return true
		}
	}
	if m := userAvatarPathRe.FindStringSubmatch(suffix); len(m) == 2 {
		if dec, err := url.PathUnescape(m[1]); err == nil && dec != "" && !strings.ContainsFunc(dec, unicode.IsControl) {
			return true
		}
	}
	if strings.HasPrefix(suffix, "/approve/") {
		enc := suffix[len("/approve/"):]
		if enc != "" && !strings.Contains(enc, "/") && len(enc) <= 4096 {
			if dec, err := url.PathUnescape(enc); err == nil && dec != "" && dec != "." && dec != ".." && !strings.ContainsFunc(dec, unicode.IsControl) {
				return true
			}
		}
	}
	return false
}

func safeRouteSegments(segs []string) bool {
	for _, seg := range segs {
		if !sessionSegmentRe.MatchString(seg) {
			return false
		}
		dec, err := url.PathUnescape(seg)
		if err != nil || strings.ContainsAny(dec, "/\\?#") || strings.ContainsFunc(dec, unicode.IsControl) {
			return false
		}
	}
	return true
}

func IsDashboardBundledAsset(route string) bool {
	if dashboardRootAssets[route] {
		return true
	}
	if strings.HasPrefix(route, "/assets/") {
		rel := route[len("/assets/"):]
		if rel == "" {
			return false
		}
		for _, seg := range strings.Split(rel, "/") {
			if !assetSegmentRe.MatchString(seg) {
				return false
			}
		}
		return dashboardStaticExts[strings.ToLower(path.Ext(rel))]
	}
	if strings.HasPrefix(route, "/fonts/") {
		fn := route[len("/fonts/"):]
		return assetSegmentRe.MatchString(fn) && dashboardFontExts[strings.ToLower(path.Ext(fn))]
	}
	return providerIconRe.MatchString(route) || artworkRe.MatchString(route) || themeRe.MatchString(route)
}

func IsOpenClawControlHTTPResource(originalURL, gatewayID string) bool {
	if _, err := OpenClawControlUpstreamPath(originalURL, gatewayID); err != nil {
		return false
	}
	u, _ := url.Parse(originalURL)
	encoded := u.EscapedPath()
	publicBase := "/api/g/" + gatewayID + "/openclaw"
	inboundBase := "/openclaw"
	if encoded == publicBase || strings.HasPrefix(encoded, publicBase+"/") {
		inboundBase = publicBase
	}
	route := encoded[len(inboundBase):]
	if route == "" {
		route = "/"
	}
	if len(route) > 1 && strings.HasSuffix(route, "/") {
		route = route[:len(route)-1]
	}
	if route == "/" || route == "/control-ui-config.json" || dashboardRoutes[strings.ToLower(route)] {
		return true
	}
	for _, re := range []*regexp.Regexp{dynamicChatDashRe, dynamicAgentSetRe, dynamicWorkboardRe} {
		if m := re.FindStringSubmatch(route); m != nil {
			return safeRouteSegments(slices.DeleteFunc(m[1:], func(seg string) bool { return seg == "" }))
		}
	}
	if dynamicMemoryRe.MatchString(route) || strings.ToLower(route) == "/settings/plugins/discover" {
		return true
	}
	if m := sessionRouteRe.FindStringSubmatch(route); len(m) == 3 {
		segs := strings.Split(m[2], "/")
		if len(segs) > 0 && segs[0] == "~key" {
			segs = segs[1:]
		}
		if len(segs) > 0 && safeRouteSegments(segs) {
			return true
		}
	}
	if IsDashboardBundledAsset(route) || isControlResourceOrApproval(route) {
		return true
	}
	if encoded[len(inboundBase):] == "/__openclaw__/assistant-media" {
		q := u.Query()
		sources := q["source"]
		return len(q) == 1 && len(sources) == 1 && len(sources[0]) > 0 && jstext.Length(sources[0]) <= 8192
	}
	return false
}

func setDashboardSecurityHeaders(w http.ResponseWriter, frameAncestor string, upstreamCSPs ...string) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	var policies []string
	for _, upstreamCSP := range upstreamCSPs {
		if strings.TrimSpace(upstreamCSP) == "" {
			continue
		}
		parts := strings.Split(upstreamCSP, ";")
		var out []string
		found := false
		for _, p := range parts {
			t := strings.TrimSpace(p)
			if t == "" {
				continue
			}
			if strings.HasPrefix(strings.ToLower(t), "frame-ancestors") {
				out = append(out, "frame-ancestors "+frameAncestor)
				found = true
			} else {
				out = append(out, t)
			}
		}
		if !found {
			out = append(out, "frame-ancestors "+frameAncestor)
		}
		policies = append(policies, strings.Join(out, "; "))
	}
	if len(policies) == 0 {
		policies = []string{"default-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors " + frameAncestor + "; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; font-src 'self' data:; connect-src 'self'; manifest-src 'self'; worker-src 'self' blob:"}
	}
	h.Del("Content-Security-Policy")
	for _, csp := range policies {
		h.Add("Content-Security-Policy", csp)
	}
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Cross-Origin-Resource-Policy", "cross-origin")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Del("X-Frame-Options")
}

func isDashboardNavigation(r *http.Request) bool {
	dest := strings.ToLower(r.Header.Get("Sec-Fetch-Dest"))
	if dest == "document" || dest == "iframe" {
		return true
	}
	return strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html")
}

func writeDashboardFailure(w http.ResponseWriter, r *http.Request, frameAncestor string, status int, body map[string]any) {
	setDashboardSecurityHeaders(w, frameAncestor, "")
	if isDashboardNavigation(r) {
		targetOriginJSON, _ := json.Marshal(frameAncestor)
		eventTypeJSON, _ := json.Marshal(DashboardErrorEvent)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>OpenClaw Dashboard</title><style>html,body{height:100%%;padding:0}body{display:grid;place-items:center;background:#f8fafc;color:#1e293b;font:14px system-ui,sans-serif}.card{max-width:24rem;padding:1.5rem;border:1px solid #e2e8f0;border-radius:.75rem;background:#fff;text-align:center}h1{font-size:1rem}p{color:#64748b}</style></head><body><main class="card"><h1>OpenClaw Dashboard</h1><p>The secure Dashboard could not load. Return to Octogee and try again.</p></main><script>window.parent.postMessage({type:%s},%s)</script></body></html>`, eventTypeJSON, targetOriginJSON)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

type SurfaceOptions struct {
	GatewayID               string
	RevisionID              string
	GatewayClass            string
	AppOrigin               string
	APIOrigin               string
	UpstreamBase            *url.URL
	Sessions                *SessionManager
	Broker                  Broker
	AuthCache               *AuthorizationCache
	Limiter                 *ResourceLimiter
	MobileLimiter           *ResourceLimiter
	DesktopTickets          *DesktopObserverTickets
	WorkspaceServing        WorkspaceServingResolver
	LoadGatewayToken        func(ctx context.Context, gatewayID string) (string, error)
	HTTPTimeout             time.Duration
	RPCTimeout              time.Duration
	MobileWriteTimeout      time.Duration
	AuthInterval            time.Duration
	Metrics                 *metrics.EdgeMetrics
	Logger                  *logging.Logger
	Client                  *http.Client
	DialContext             func(ctx context.Context, network, addr string) (net.Conn, error)
	Getenv                  func(string) string
	TrustHops               int
	SleepWakeAuthHMACSecret []byte
}

type Surface struct {
	opts           SurfaceOptions
	mobileLimiter  *ResourceLimiter
	metricID       map[string]string
	navLimiter     *auth.RateLimiter
	wakeHMACSecret []byte
}

func NewSurface(opts SurfaceOptions) (*Surface, error) {
	if opts.Getenv == nil {
		opts.Getenv = os.Getenv
	}
	if opts.GatewayID == "" {
		opts.GatewayID = strings.TrimSpace(opts.Getenv("GATEWAY_ID"))
	}
	if opts.RevisionID == "" {
		opts.RevisionID = strings.TrimSpace(opts.Getenv("GATEWAY_REVISION_ID"))
	}
	if opts.GatewayClass == "" {
		if auth.IsIsolatedGatewayClassValue(opts.Getenv("GATEWAY_CLASS")) && auth.IsIsolatedGatewayClassValue(opts.Getenv("GATEWAY_PROFILE")) {
			opts.GatewayClass = "isolated"
		} else {
			opts.GatewayClass = "shared"
		}
	}
	if opts.UpstreamBase == nil {
		b, err := OpenClawControlUpstreamBase(opts.Getenv)
		if err != nil {
			return nil, err
		}
		opts.UpstreamBase = b
	}
	if opts.Sessions == nil {
		opts.Sessions = NewSessionManager(nil, 0, nil)
	}
	if opts.Limiter == nil {
		opts.Limiter = NewResourceLimiter()
	}
	if opts.DesktopTickets == nil {
		opts.DesktopTickets = NewDesktopObserverTickets(nil)
	}
	if opts.AuthCache == nil && opts.Broker != nil {
		opts.AuthCache = NewAuthorizationCache(opts.Broker, 0)
	}
	if opts.WorkspaceServing == nil {
		opts.WorkspaceServing = func() WorkspaceServingState { return ServingStateServing }
	}
	if opts.HTTPTimeout <= 0 {
		opts.HTTPTimeout = DefaultHTTPTimeout
	}
	if opts.MobileWriteTimeout <= 0 {
		opts.MobileWriteTimeout = 10 * time.Second
	}
	if opts.RPCTimeout <= 0 {
		opts.RPCTimeout = DefaultRPCTimeout
	}
	if opts.AuthInterval <= 0 {
		opts.AuthInterval = DefaultAuthInterval
	}
	if opts.Client == nil {
		opts.Client = &http.Client{}
	}
	if opts.Logger == nil {
		opts.Logger = logging.NewServiceLogger("gateway-edge")
	}
	if opts.LoadGatewayToken == nil {
		opts.LoadGatewayToken = func(ctx context.Context, gatewayID string) (string, error) {
			return openclawrpc.FetchGatewayToken(ctx, openclawrpc.GatewayTokenOptions{
				GatewayID: gatewayID,
				Getenv:    opts.Getenv,
			})
		}
	}
	if opts.MobileLimiter == nil {
		opts.MobileLimiter = NewMobileResourceLimiter()
	}
	if opts.TrustHops <= 0 {
		if raw := strings.TrimSpace(opts.Getenv("OCTOGEE_TRUST_PROXY_HOPS")); raw != "" {
			if hops, err := auth.TrustProxyHopsFromEnv(raw); err == nil {
				opts.TrustHops = hops
			} else {
				opts.TrustHops = 2
			}
		} else {
			opts.TrustHops = 2
		}
	}
	var wakeSecret []byte
	if len(opts.SleepWakeAuthHMACSecret) > 0 {
		wakeSecret = append([]byte(nil), opts.SleepWakeAuthHMACSecret...)
	} else if raw := opts.Getenv(WakeSessionHMACSecretEnvName); strings.TrimSpace(raw) != "" {
		wakeSecret = parseWakeHMACSecret(raw)
	}
	return &Surface{
		opts:          opts,
		mobileLimiter: opts.MobileLimiter,
		metricID: map[string]string{
			"gateway_id":    opts.GatewayID,
			"revision_id":   opts.RevisionID,
			"gateway_class": opts.GatewayClass,
		},
		navLimiter:     auth.NewRateLimiter(240, time.Minute),
		wakeHMACSecret: wakeSecret,
	}, nil
}

type wakeSessionCookieClaims struct {
	GatewayID string `json:"gatewayId"`
	UID       string `json:"uid"`
	Exp       int64  `json:"exp"`
}

func parseWakeHMACSecret(raw string) []byte {
	for _, part := range strings.Split(raw, ",") {
		s := strings.TrimSpace(part)
		if s == "" {
			continue
		}
		if b64, ok := strings.CutPrefix(s, "base64:"); ok {
			if dec, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64)); err == nil && len(dec) > 0 {
				return dec
			}
			continue
		}
		if hx, ok := strings.CutPrefix(s, "hex:"); ok {
			if dec, err := hex.DecodeString(strings.TrimSpace(hx)); err == nil && len(dec) > 0 {
				return dec
			}
			continue
		}
		return []byte(s)
	}
	return nil
}

func (s *Surface) wakeSessionCookie(sess Session) string {
	if len(s.wakeHMACSecret) == 0 || sess.GatewayID == "" || sess.UID == "" || sess.AbsoluteExpiresAt.IsZero() {
		return ""
	}
	now := time.Now()
	if s.opts.Sessions != nil && s.opts.Sessions.now != nil {
		now = s.opts.Sessions.now()
	}
	if !sess.AbsoluteExpiresAt.After(now) {
		return ""
	}
	exp := sess.AbsoluteExpiresAt.Unix()
	if exp <= now.Unix() {
		exp = (sess.AbsoluteExpiresAt.UnixMilli() + 999) / 1000
	}
	raw, err := json.Marshal(wakeSessionCookieClaims{
		GatewayID: sess.GatewayID,
		UID:       sess.UID,
		Exp:       exp,
	})
	if err != nil {
		return ""
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, s.wakeHMACSecret)
	mac.Write([]byte(payload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	maxAge := int(sess.AbsoluteExpiresAt.Sub(now) / time.Second)
	if maxAge < 1 {
		maxAge = 1
	}
	return fmt.Sprintf("%s=%s.%s; Path=/g/%s; HttpOnly; Secure; SameSite=Lax; Max-Age=%d",
		WakeSessionCookieName, payload, sig, sess.GatewayID, maxAge)
}

func (s *Surface) writeSessionCookies(w http.ResponseWriter, sessionCookie string, sess Session) {
	w.Header().Set("Set-Cookie", sessionCookie)
	if wakeCookie := s.wakeSessionCookie(sess); wakeCookie != "" {
		w.Header().Add("Set-Cookie", wakeCookie)
	}
}

func (s *Surface) recordHTTP(kind, outcome string, dur time.Duration) {
	if s.opts.Metrics == nil {
		return
	}
	lbl := map[string]string{
		"gateway_id":    s.metricID["gateway_id"],
		"revision_id":   s.metricID["revision_id"],
		"gateway_class": s.metricID["gateway_class"],
		"kind":          kind,
		"outcome":       outcome,
	}
	s.opts.Metrics.DashboardHTTPTotal.Inc(lbl)
	s.opts.Metrics.DashboardHTTPDuration.Observe(lbl, dur.Seconds())
}

func (s *Surface) recordSession(op, outcome string) {
	if s.opts.Metrics == nil {
		return
	}
	s.opts.Metrics.DashboardSessionTotal.Inc(map[string]string{
		"gateway_id":    s.metricID["gateway_id"],
		"revision_id":   s.metricID["revision_id"],
		"gateway_class": s.metricID["gateway_class"],
		"operation":     op,
		"outcome":       outcome,
	})
}

func (s *Surface) recordWS(event, outcome string) {
	if s.opts.Metrics == nil {
		return
	}
	s.opts.Metrics.DashboardWSTotal.Inc(map[string]string{
		"gateway_id":    s.metricID["gateway_id"],
		"revision_id":   s.metricID["revision_id"],
		"gateway_class": s.metricID["gateway_class"],
		"event":         event,
		"outcome":       outcome,
	})
}

func (s *Surface) recordRPC(cat RpcCategory, outcome string) {
	if s.opts.Metrics == nil {
		return
	}
	s.opts.Metrics.DashboardRPCTotal.Inc(map[string]string{
		"gateway_id":    s.metricID["gateway_id"],
		"revision_id":   s.metricID["revision_id"],
		"gateway_class": s.metricID["gateway_class"],
		"category":      string(cat),
		"outcome":       outcome,
	})
}

func (s *Surface) recordPolicy(reason string) {
	if s.opts.Metrics == nil {
		return
	}
	s.opts.Metrics.DashboardPolicyTotal.Inc(map[string]string{
		"gateway_id":    s.metricID["gateway_id"],
		"revision_id":   s.metricID["revision_id"],
		"gateway_class": s.metricID["gateway_class"],
		"reason":        strings.ReplaceAll(reason, "-", "_"),
	})
}

func (s *Surface) upstreamOrigin() string {
	origin := strings.TrimSpace(s.opts.APIOrigin)
	if origin == "" {
		origin, _ = openclawrpc.OpenClawProxyOrigin(s.opts.Getenv)
	}
	return origin
}

func (s *Surface) HTTPHandler(trustHops int) http.Handler {
	if trustHops < 0 {
		trustHops = s.opts.TrustHops
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.opts.GatewayClass != "isolated" {
			writeDashboardFailure(w, r, s.opts.AppOrigin, http.StatusForbidden, map[string]any{"error": "control-ui-isolated-only"})
			return
		}
		if !auth.IsDashboardAssetRequest(r.Method, r.URL.Path) {
			if !s.navLimiter.Allow(auth.ClientAddressKey(r, trustHops)) {
				auth.WriteJSONError(w, http.StatusTooManyRequests, "Too many requests, please try again later.")
				return
			}
		}
		gwID := extractGatewayIDFromPath(r.URL.Path)
		prefix := "/api/g/" + gwID + "/openclaw"
		if gwID == "" || !strings.HasPrefix(r.URL.Path, prefix) {
			writeDashboardFailure(w, r, s.opts.AppOrigin, http.StatusUnauthorized, map[string]any{"error": "dashboard-session-invalid", "relaunch": true})
			return
		}
		rest := r.URL.Path[len(prefix):]
		if r.Method == http.MethodGet && strings.HasPrefix(rest, "/launch/") {
			s.handleLaunch(w, r, gwID, rest[len("/launch/"):])
			return
		}
		s.handleAssetProxy(w, r, gwID, trustHops)
	})
}

func extractGatewayIDFromPath(p string) string {
	if !strings.HasPrefix(p, "/api/g/") {
		return ""
	}
	rest := p[len("/api/g/"):]
	idx := strings.IndexByte(rest, '/')
	if idx <= 0 {
		return ""
	}
	return rest[:idx]
}

func (s *Surface) handleLaunch(w http.ResponseWriter, r *http.Request, gwID, ticket string) {
	started := time.Now()
	outcome := "error"
	defer func() { s.recordHTTP("launch", outcome, time.Since(started)) }()

	if gwID != s.opts.GatewayID || !launchTicketRe.MatchString(ticket) {
		outcome = "policy_denied"
		writeDashboardFailure(w, r, s.opts.AppOrigin, http.StatusUnauthorized, map[string]any{"error": "dashboard-session-invalid", "relaunch": true})
		return
	}
	q := r.URL.Query()
	page := ""
	if len(q) == 0 {
		page = "new"
	} else if len(q) == 1 && q.Get("page") == "talk-settings" {
		page = "settings/talk"
	} else {
		outcome = "policy_denied"
		setDashboardSecurityHeaders(w, s.opts.AppOrigin, "")
		auth.WriteJSONError(w, http.StatusBadRequest, "invalid-dashboard-page")
		return
	}
	if s.opts.Broker == nil {
		outcome = "broker_unavailable"
		writeDashboardFailure(w, r, s.opts.AppOrigin, http.StatusServiceUnavailable, map[string]any{"error": "openclaw-broker-unavailable", "retryable": true})
		return
	}
	sessID := newUUID()
	redeemed, err := s.opts.Broker.Redeem(r.Context(), ticket, sessID, gwID, s.opts.RevisionID)
	if err != nil {
		var be *BrokerError
		if errors.As(err, &be) && be.Kind == "timeout" {
			outcome = "broker_timeout"
			s.recordSession("redeem", outcome)
			writeDashboardFailure(w, r, s.opts.AppOrigin, http.StatusGatewayTimeout, map[string]any{"error": "openclaw-broker-timeout", "retryable": true})
			return
		}
		outcome = "broker_unavailable"
		s.recordSession("redeem", outcome)
		writeDashboardFailure(w, r, s.opts.AppOrigin, http.StatusServiceUnavailable, map[string]any{"error": "openclaw-broker-unavailable", "retryable": true})
		return
	}
	if redeemed == nil || redeemed.GatewayID != gwID || redeemed.RevisionID != s.opts.RevisionID {
		outcome = "policy_denied"
		s.recordSession("redeem", "denied")
		writeDashboardFailure(w, r, s.opts.AppOrigin, http.StatusUnauthorized, map[string]any{"error": "dashboard-session-invalid", "relaunch": true})
		return
	}
	s.recordSession("redeem", "ok")
	sess, cookie, err := s.opts.Sessions.Issue(sessID, redeemed.UID, gwID, redeemed.WorkspaceSlug, s.opts.RevisionID, time.UnixMilli(redeemed.ExpiresAt))
	if err != nil {
		writeDashboardFailure(w, r, s.opts.AppOrigin, http.StatusUnauthorized, map[string]any{"error": "dashboard-session-invalid", "relaunch": true})
		return
	}
	setDashboardSecurityHeaders(w, s.opts.AppOrigin, "")
	s.writeSessionCookies(w, cookie, sess)
	w.Header().Set("Location", fmt.Sprintf("/g/%s/openclaw/%s", gwID, page))
	outcome = "ok"
	w.WriteHeader(http.StatusSeeOther)
}

func (s *Surface) handleAssetProxy(w http.ResponseWriter, r *http.Request, gwID string, trustHops int) {
	started := time.Now()
	outcome := "error"
	defer func() { s.recordHTTP("asset", outcome, time.Since(started)) }()

	if gwID != s.opts.GatewayID || s.opts.RevisionID == "" {
		outcome = "policy_denied"
		writeDashboardFailure(w, r, s.opts.AppOrigin, http.StatusUnauthorized, map[string]any{"error": "dashboard-session-invalid", "relaunch": true})
		return
	}
	sess, ok := s.opts.Sessions.Verify(r.Header.Get("Cookie"), gwID, s.opts.RevisionID)
	if !ok {
		outcome = "policy_denied"
		s.recordSession("authorize", "denied")
		writeDashboardFailure(w, r, s.opts.AppOrigin, http.StatusUnauthorized, map[string]any{"error": "dashboard-session-invalid", "relaunch": true})
		return
	}
	allowed, err := s.opts.AuthCache.Authorize(r.Context(), sess.SessionID, gwID, s.opts.RevisionID, false)
	if err != nil {
		var be *BrokerError
		if errors.As(err, &be) && be.Kind == "timeout" {
			outcome = "broker_timeout"
			s.recordSession("authorize", outcome)
			writeDashboardFailure(w, r, s.opts.AppOrigin, http.StatusGatewayTimeout, map[string]any{"error": "openclaw-broker-timeout", "retryable": true})
			return
		}
		outcome = "broker_unavailable"
		s.recordSession("authorize", outcome)
		writeDashboardFailure(w, r, s.opts.AppOrigin, http.StatusServiceUnavailable, map[string]any{"error": "openclaw-broker-unavailable", "retryable": true})
		return
	}
	if !allowed {
		outcome = "policy_denied"
		s.recordSession("authorize", "denied")
		s.opts.Sessions.Revoke(sess.SessionID)
		writeDashboardFailure(w, r, s.opts.AppOrigin, http.StatusUnauthorized, map[string]any{"error": "dashboard-session-invalid", "relaunch": true})
		return
	}
	s.recordSession("authorize", "ok")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		setDashboardSecurityHeaders(w, s.opts.AppOrigin, "")
		w.Header().Set("Allow", "GET, HEAD")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = w.Write([]byte(`{"error":"method-not-allowed"}`))
		return
	}
	rawURL := r.URL.RequestURI()
	if !IsOpenClawControlHTTPResource(rawURL, gwID) {
		setDashboardSecurityHeaders(w, s.opts.AppOrigin, "")
		auth.WriteJSONError(w, http.StatusNotFound, "dashboard-resource-not-found")
		return
	}
	touchedSess, touchedCookie, ok := s.opts.Sessions.TouchSession(sess)
	if !ok {
		outcome = "policy_denied"
		writeDashboardFailure(w, r, s.opts.AppOrigin, http.StatusUnauthorized, map[string]any{"error": "dashboard-session-invalid", "relaunch": true})
		return
	}
	upPath, err := OpenClawControlUpstreamPath(rawURL, gwID)
	if err != nil {
		setDashboardSecurityHeaders(w, s.opts.AppOrigin, "")
		auth.WriteJSONError(w, http.StatusNotFound, "dashboard-resource-not-found")
		return
	}
	perUser := openclawrpc.IsPerUserControlIdentity(s.opts.Getenv)
	var gwToken string
	if !perUser {
		gwToken, err = s.opts.LoadGatewayToken(r.Context(), gwID)
		if err != nil {
			outcome = "upstream_unavailable"
			writeDashboardFailure(w, r, s.opts.AppOrigin, http.StatusBadGateway, map[string]any{"error": "openclaw-upstream-unavailable", "retryable": true})
			return
		}
	}

	reqCtx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)
	idle := time.AfterFunc(s.opts.HTTPTimeout, func() { cancel(errUpstreamIdle) })
	defer idle.Stop()
	upReq, err := http.NewRequestWithContext(reqCtx, r.Method, s.opts.UpstreamBase.String()+upPath, nil)
	if err != nil {
		outcome = "upstream_unavailable"
		writeDashboardFailure(w, r, s.opts.AppOrigin, http.StatusBadGateway, map[string]any{"error": "openclaw-upstream-unavailable", "retryable": true})
		return
	}
	for k, vals := range r.Header {
		low := strings.ToLower(k)
		if allowedReqHeaders[low] && low != openclawrpc.OpenClawProxyUserHeader && low != openclawrpc.OpenClawProxyAttestHeader {
			for _, v := range vals {
				upReq.Header.Add(k, v)
			}
		}
	}
	upReq.Host = s.opts.UpstreamBase.Host
	if origin := s.upstreamOrigin(); origin != "" {
		upReq.Header.Set("Origin", origin)
	}
	upReq.Header.Set("Accept-Encoding", "identity")
	if perUser {
		hdr, err := openclawrpc.OpenClawProxyIdentityHeaders(sess.UID, auth.ClientIP(r, trustHops), "https", "")
		if err != nil {
			s.opts.Logger.Warn("OpenClaw asset proxy identity headers invalid", logging.Fields{
				"gatewayId": gwID,
				"error":     err.Error(),
			})
			outcome = "upstream_unavailable"
			writeDashboardFailure(w, r, s.opts.AppOrigin, http.StatusBadGateway, map[string]any{"error": "openclaw-upstream-unavailable", "retryable": false})
			return
		}
		for k, vals := range hdr {
			for _, v := range vals {
				upReq.Header.Set(k, v)
			}
		}
	} else {
		upReq.Header.Set("Authorization", "Bearer "+gwToken)
	}

	upResp, err := s.opts.Client.Do(upReq)
	if err != nil {
		if errors.Is(context.Cause(reqCtx), errUpstreamIdle) {
			outcome = "upstream_timeout"
			writeDashboardFailure(w, r, s.opts.AppOrigin, http.StatusGatewayTimeout, map[string]any{"error": "openclaw-upstream-timeout", "retryable": true})
			return
		}
		outcome = "upstream_unavailable"
		writeDashboardFailure(w, r, s.opts.AppOrigin, http.StatusBadGateway, map[string]any{"error": "openclaw-upstream-unavailable", "retryable": true})
		return
	}
	defer upResp.Body.Close()
	if upResp.StatusCode == http.StatusPartialContent {
		outcome = "upstream_unavailable"
		s.writeSessionCookies(w, touchedCookie, touchedSess)
		writeDashboardFailure(w, r, s.opts.AppOrigin, http.StatusBadGateway, map[string]any{"error": "openclaw-partial-response-rejected"})
		return
	}

	idle.Reset(s.opts.HTTPTimeout)
	var upstreamCSPs []string
	for k, vals := range upResp.Header {
		low := strings.ToLower(k)
		if !allowedRespHeaders[low] {
			continue
		}
		if low == "content-security-policy" {
			for _, v := range vals {
				if gwToken != "" {
					v = strings.ReplaceAll(v, gwToken, strings.Repeat("*", len(gwToken)))
				}
				upstreamCSPs = append(upstreamCSPs, v)
			}
			continue
		}
		w.Header().Del(k)
		for _, v := range vals {
			if gwToken != "" {
				v = strings.ReplaceAll(v, gwToken, strings.Repeat("*", len(gwToken)))
			}
			w.Header().Add(k, v)
		}
	}
	if _, ok := w.Header()["Content-Type"]; !ok {
		w.Header()["Content-Type"] = nil
	}
	setDashboardSecurityHeaders(w, s.opts.AppOrigin, upstreamCSPs...)
	s.writeSessionCookies(w, touchedCookie, touchedSess)
	if upResp.StatusCode < 500 {
		outcome = "ok"
	} else {
		outcome = "upstream_unavailable"
	}
	w.WriteHeader(upResp.StatusCode)
	if err := streamScrubbed(w, upResp.Body, gwToken, func() { idle.Reset(s.opts.HTTPTimeout) }); err != nil {
		outcome = "upstream_unavailable"
		if errors.Is(context.Cause(reqCtx), errUpstreamIdle) {
			outcome = "upstream_timeout"
		}
		panic(http.ErrAbortHandler)
	}
}

var errUpstreamIdle = errors.New("openclaw upstream idle")

func streamScrubbed(w http.ResponseWriter, body io.Reader, credential string, progressed func()) error {
	flusher := http.NewResponseController(w)
	out := io.Writer(w)
	var scrubber *credentialScrubber
	if credential != "" {
		scrubber = &credentialScrubber{w: w, needle: []byte(credential)}
		out = scrubber
	}
	buf := make([]byte, 32<<10)
	for {
		n, readErr := body.Read(buf)
		if n > 0 {
			progressed()
			if _, err := out.Write(buf[:n]); err != nil {
				return err
			}
			_ = flusher.Flush()
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return readErr
		}
	}
	if scrubber != nil {
		return scrubber.Close()
	}
	return nil
}

type credentialScrubber struct {
	w       io.Writer
	needle  []byte
	pending []byte
}

func (c *credentialScrubber) Write(p []byte) (int, error) {
	c.pending = append(c.pending, p...)
	c.scrub()
	safe := len(c.pending) - (len(c.needle) - 1)
	if safe <= 0 {
		return len(p), nil
	}
	if _, err := c.w.Write(c.pending[:safe]); err != nil {
		return 0, err
	}
	c.pending = append(c.pending[:0], c.pending[safe:]...)
	return len(p), nil
}

func (c *credentialScrubber) Close() error {
	c.scrub()
	_, err := c.w.Write(c.pending)
	c.pending = c.pending[:0]
	return err
}

func (c *credentialScrubber) scrub() {
	for from := 0; ; {
		i := bytes.Index(c.pending[from:], c.needle)
		if i < 0 {
			return
		}
		start := from + i
		for j := range c.needle {
			c.pending[start+j] = '*'
		}
		from = start + len(c.needle)
	}
}

func (s *Surface) AttachWSRoutes(router *ws.UpgradeRouter) {
	router.Add(ws.Route{
		Match: func(p string) bool {
			return p == "/openclaw" || p == "/openclaw/desktop/observe"
		},
		ExtractTicket: func(p string) (string, bool) {
			if p == "/openclaw/desktop/observe" {
				return p, true
			}
			up, err := OpenClawControlUpstreamPath(p, s.opts.GatewayID)
			if err != nil {
				return "", false
			}
			return up, true
		},
		AllowOrigin: func(origin string, has bool) bool {
			want := s.upstreamOrigin()
			return has && want != "" && origin == want
		},
		MaxPayloadBytes: MaxBrowserWSFrameBytes,
		Authorize: func(r *http.Request) error {
			if s.opts.GatewayClass != "isolated" {
				return &ws.AuthorizeError{StatusCode: http.StatusUnauthorized, ErrorCode: "POLICY_DENIED"}
			}
			sess, ok := s.opts.Sessions.Verify(r.Header.Get("Cookie"), s.opts.GatewayID, s.opts.RevisionID)
			if !ok {
				s.recordSession("authorize", "policy_denied")
				return &ws.AuthorizeError{StatusCode: http.StatusUnauthorized, ErrorCode: "POLICY_DENIED"}
			}
			allowed, err := s.opts.AuthCache.Authorize(r.Context(), sess.SessionID, s.opts.GatewayID, s.opts.RevisionID, true)
			if err != nil {
				var be *BrokerError
				if errors.As(err, &be) && be.Kind == "timeout" {
					s.recordSession("authorize", "broker_timeout")
					return &ws.AuthorizeError{StatusCode: http.StatusGatewayTimeout, ErrorCode: "OPENCLAW_BROKER_TIMEOUT"}
				}
				s.recordSession("authorize", "broker_unavailable")
				return &ws.AuthorizeError{StatusCode: http.StatusServiceUnavailable, ErrorCode: "OPENCLAW_BROKER_UNAVAILABLE"}
			}
			if !allowed {
				s.recordSession("authorize", "policy_denied")
				return &ws.AuthorizeError{StatusCode: http.StatusUnauthorized, ErrorCode: "POLICY_DENIED"}
			}
			s.recordSession("authorize", "ok")
			return nil
		},
		OnUpgrade: func(browser *ws.Conn, r *http.Request, ticket string) {
			sess, ok := s.opts.Sessions.Verify(r.Header.Get("Cookie"), s.opts.GatewayID, s.opts.RevisionID)
			if !ok || ticket == "" {
				_ = browser.WriteClose(ws.ClosePolicyViolation, "dashboard-session-invalid")
				return
			}
			id := ResourceIdentity{UID: sess.UID, GatewayID: s.opts.GatewayID, SessionID: sess.SessionID}
			if ticket == "/openclaw/desktop/observe" {
				release, ok := s.opts.Limiter.AcquireDesktopStream(id)
				if !ok {
					_ = browser.WriteClose(ws.CloseTryAgainLater, "desktop-stream-limit")
					return
				}
				q := r.URL.Query()
				upPath, okTicket := s.opts.DesktopTickets.Redeem(q.Get("token"), sess)
				if !okTicket || len(q) != 1 {
					release()
					_ = browser.WriteClose(ws.ClosePolicyViolation, "desktop-ticket-invalid")
					return
				}
				upURL := strings.Replace(s.opts.UpstreamBase.String(), "http", "ws", 1) + upPath
				BridgeDesktopObserver(
					browser,
					upURL,
					s.opts.DialContext,
					func(ctx context.Context) bool {
						if _, ok := s.opts.Sessions.Verify(r.Header.Get("Cookie"), s.opts.GatewayID, s.opts.RevisionID); !ok {
							return false
						}
						allowed, err := s.opts.AuthCache.Authorize(ctx, sess.SessionID, s.opts.GatewayID, s.opts.RevisionID, true)
						return err == nil && allowed
					},
					func() bool {
						_, _, ok := s.opts.Sessions.TouchSession(sess)
						return ok
					},
					release,
					s.opts.AuthInterval,
				)
				return
			}
			release, ok := s.opts.Limiter.AcquireSocket(id)
			if !ok {
				_ = browser.WriteClose(ws.CloseTryAgainLater, "dashboard-socket-limit")
				return
			}
			s.bridgeControlSocket(browser, r, ticket, sess, release, nil)
		},
	})
}

type MobileTransport interface {
	Role() string
	PrepareConnect(ctx context.Context, frame map[string]any, nonce string) (string, error)
	AcceptFrame(ctx context.Context, frame map[string]any) (map[string]any, error)
	Authorize(ctx context.Context) error
	PrepareRequest(ctx context.Context, frame map[string]any) (map[string]any, error)
	ObserveRequest(frame map[string]any) error
	ProjectFrame(frame map[string]any) map[string]any
	BasePath() string
}

func (s *Surface) BridgeMobileSocket(browser *ws.Conn, r *http.Request, sess Session, mobile MobileTransport) {
	release, ok := s.mobileLimiter.AcquireSocket(ResourceIdentity{UID: sess.UID, GatewayID: sess.GatewayID, SessionID: sess.SessionID})
	if !ok {
		_ = browser.WriteClose(ws.ClosePolicyViolation, "mobile-limited")
		return
	}
	s.bridgeControlSocket(browser, r, "/", sess, release, mobile)
}

func (s *Surface) projectDesktopObserver(id string, frame map[string]any, sess Session) map[string]any {
	projected, err := s.opts.DesktopTickets.Project(frame, sess)
	if err != nil {
		return map[string]any{
			"type": "res",
			"id":   id,
			"ok":   false,
			"error": map[string]any{
				"code":    "UNAVAILABLE",
				"message": "Desktop observer could not be attached",
			},
		}
	}
	return projected
}

func mobileDesktopPath(frame map[string]any, dashboardBase, mobileBase string) map[string]any {
	payload, _ := frame["payload"].(map[string]any)
	path, _ := payload["wsPath"].(string)
	if !strings.HasPrefix(path, dashboardBase+"/desktop/observe?") {
		return frame
	}
	payload["wsPath"] = mobileBase + strings.TrimPrefix(path, dashboardBase)
	return frame
}

func (s *Surface) BridgeMobileDesktop(browser *ws.Conn, sess Session, upstreamPath string, authorize func(context.Context) bool) {
	release, ok := s.mobileLimiter.AcquireSocket(ResourceIdentity{UID: sess.UID, GatewayID: sess.GatewayID, SessionID: sess.SessionID})
	if !ok {
		_ = browser.WriteClose(ws.ClosePolicyViolation, "mobile-limited")
		return
	}
	u, err := url.Parse(upstreamPath)
	var path string
	if err == nil && u.Path == "/desktop/observe" {
		if q, qerr := url.ParseQuery(u.RawQuery); qerr == nil && len(q) == 1 && len(q["token"]) == 1 {
			path, ok = s.opts.DesktopTickets.Redeem(q.Get("token"), sess)
		} else {
			ok = false
		}
	} else {
		ok = false
	}
	if !ok {
		release()
		_ = browser.WriteClose(ws.ClosePolicyViolation, "invalid-mobile-auxiliary")
		return
	}
	upURL := strings.Replace(s.opts.UpstreamBase.String(), "http", "ws", 1) + path
	BridgeDesktopObserver(browser, upURL, s.opts.DialContext, authorize, nil, release, s.opts.AuthInterval)
}

type pendingControlRPC struct {
	history       *dashboardHistoryRequest
	cancelRestore context.CancelFunc
	category      RpcCategory
	method        string
	internal      bool
	proposed      map[string]any
	leaseRelease  func()
	mutationLease *MutationLease
	timer         *time.Timer
}

func rpcDeadlineFor(cat RpcCategory, method string, override time.Duration) time.Duration {
	if override > 0 {
		return override
	}
	if method == "browser.request" || method == "config.apply" {
		return DefaultLongRunningTimeout
	}
	if cat == CategoryConfigMutation || cat == CategoryApprovalMutation || cat == CategoryToolsInvoke {
		return DefaultMutationRPCTimeout
	}
	return DefaultRPCTimeout
}

func (s *Surface) bridgeControlSocket(browser *ws.Conn, r *http.Request, requestPath string, sess Session, socketRelease func(), mobile MobileTransport) {
	limiter := s.opts.Limiter
	if mobile != nil {
		limiter = s.mobileLimiter
	}
	perUser := openclawrpc.IsPerUserControlIdentity(s.opts.Getenv)
	var gwToken string
	if !perUser {
		tok, err := s.opts.LoadGatewayToken(context.Background(), sess.GatewayID)
		if err != nil {
			socketRelease()
			browser.Terminate()
			return
		}
		gwToken = tok
	}
	upURL := strings.Replace(s.opts.UpstreamBase.String(), "http", "ws", 1) + requestPath
	var hdr http.Header
	if perUser {
		h, err := openclawrpc.OpenClawProxyIdentityHeaders(sess.UID, auth.ClientIP(r, s.opts.TrustHops), "https", "")
		if err != nil {
			s.opts.Logger.Warn("OpenClaw control WS proxy identity headers invalid", logging.Fields{
				"gatewayId": sess.GatewayID,
				"error":     err.Error(),
			})
			s.recordWS("connect", "error")
			socketRelease()
			_ = browser.WriteClose(ws.CloseInternalServerErr, "proxy-identity-unavailable")
			return
		}
		hdr = h
	}
	if origin := s.upstreamOrigin(); origin != "" {
		if hdr == nil {
			hdr = make(http.Header)
		}
		hdr.Set("Origin", origin)
	}
	dialCtx, dialCancel := context.WithTimeout(context.Background(), 10*time.Second)
	upstream, _, err := ws.Dial(dialCtx, upURL, ws.DialOptions{
		Headers:         hdr,
		MaxPayloadBytes: MaxUpstreamWSFrameBytes,
		DialContext:     s.opts.DialContext,
	})
	dialCancel()
	if err != nil {
		s.recordWS("connect", "error")
		socketRelease()
		browser.Terminate()
		return
	}
	s.recordWS("open", "ok")

	resID := ResourceIdentity{UID: sess.UID, GatewayID: sess.GatewayID, SessionID: sess.SessionID}
	var (
		mu              sync.Mutex
		closing         bool
		nonce           string
		bufferedConnect map[string]any
		connectSent     bool
		installed       map[string]bool
		nativeAdmin     bool
		currentConfig   *ConfigSnapshot
		pending         = make(map[string]*pendingControlRPC)
		timedOut        = make(map[string]*MutationLease)
		retainedLeases  []*MutationLease
	)

	closeBoth := func(reason string) {
		mu.Lock()
		if closing {
			mu.Unlock()
			return
		}
		closing = true
		for id, ml := range timedOut {
			delete(timedOut, id)
			if ml != nil {
				retainedLeases = append(retainedLeases, ml)
			}
		}
		for id, pr := range pending {
			delete(pending, id)
			if pr.timer != nil {
				pr.timer.Stop()
			}
			pr.leaseRelease()
			if pr.mutationLease != nil {
				retainedLeases = append(retainedLeases, pr.mutationLease)
			}
		}
		_ = retainedLeases
		mu.Unlock()

		socketRelease()
		code := ws.CloseInternalServerErr
		if reason == "session-expired" || reason == "capability-revoked" || reason == "invalid-dashboard-frame" || reason == "protocol-invalid" || reason == "mobile-connect-rejected" {
			code = ws.ClosePolicyViolation
		}
		_ = browser.WriteClose(code, reason)
		upstream.Terminate()
		s.recordWS("close", reason)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		ticker := time.NewTicker(s.opts.AuthInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if mobile != nil {
					if err := mobile.Authorize(ctx); err != nil {
						closeBoth("capability-revoked")
						return
					}
					continue
				}
				if _, ok := s.opts.Sessions.Verify(r.Header.Get("Cookie"), sess.GatewayID, sess.RevisionID); !ok {
					closeBoth("session-expired")
					return
				}
				allowed, err := s.opts.AuthCache.Authorize(ctx, sess.SessionID, sess.GatewayID, sess.RevisionID, true)
				if err != nil {
					closeBoth("broker-unavailable")
					return
				}
				if !allowed {
					s.opts.Sessions.Revoke(sess.SessionID)
					closeBoth("capability-revoked")
					return
				}
			}
		}
	}()

	connectIdent := ConnectIdentity{Mode: "shared-operator", GatewayToken: gwToken}
	if perUser {
		secret := strings.TrimSpace(s.opts.Getenv("OPENCLAW_GATEWAY_TOKEN"))
		dev, err := openclawrpc.DeriveDeviceIdentity([]byte(secret), openclawrpc.OpenClawDeviceSubject(sess.GatewayID, sess.UID))
		if err == nil {
			connectIdent = ConnectIdentity{Mode: "per-user", Device: dev, Scopes: openclawrpc.FullOperatorScopes}
		}
	}

	forwardConnect := func(frame map[string]any, n string) {
		leaseRel, ok := limiter.AcquireRequest(resID)
		if !ok {
			id, _ := frame["id"].(string)
			_ = browser.WriteText(PolicyErrorJSON(id, "inflight-limited"))
			return
		}
		var rewritten string
		if mobile != nil {
			prepared, err := mobile.PrepareConnect(ctx, frame, n)
			if err != nil {
				leaseRel()
				id, _ := frame["id"].(string)
				_ = browser.WriteText(MobileConnectRejectedJSON(id))
				closeBoth("mobile-connect-rejected")
				return
			}
			rewritten, ok = prepared, true
		} else {
			rewritten, ok = RewriteTrustedConnect(frame, n, connectIdent, runtime.GOOS)
		}
		if !ok {
			leaseRel()
			id, _ := frame["id"].(string)
			_ = browser.WriteText(PolicyErrorJSON(id, "invalid-frame"))
			return
		}
		id, _ := frame["id"].(string)
		mu.Lock()
		connectSent = true
		pending[id] = &pendingControlRPC{category: CategoryUnknown, method: "connect", leaseRelease: leaseRel}
		mu.Unlock()
		if err := upstream.WriteText(rewritten); err != nil {
			closeBoth("upstream-unavailable")
		}
	}

	var wg sync.WaitGroup
	wg.Add(2)
	var restoring bool
	var history dashboardHistory
	dashboardBroker, _ := s.opts.Broker.(*HTTPBroker)
	if !perUser || mobile != nil || dashboardBroker != nil && !dashboardMMOrigin.MatchString(strings.TrimSpace(dashboardBroker.getenv("MM_INTERNAL_URL"))) {
		dashboardBroker = nil
	}

	go func() {
		defer wg.Done()
		defer cancel()
		var labelsAfter time.Time
		for {
			op, data, err := upstream.ReadMessage()
			if err != nil {
				closeBoth("upstream-closed")
				return
			}
			if op != ws.OpcodeText {
				continue
			}
			var frame map[string]any
			if json.Unmarshal(data, &frame) != nil || frame == nil {
				closeBoth("protocol-invalid")
				return
			}
			n := ChallengeNonce(frame)
			var flushFrame map[string]any
			mu.Lock()
			if n != "" {
				nonce = n
				if bufferedConnect != nil && !connectSent {
					flushFrame = bufferedConnect
					bufferedConnect = nil
				}
			}
			mu.Unlock()
			if flushFrame != nil {
				forwardConnect(flushFrame, n)
			}

			typ, _ := frame["type"].(string)
			id, _ := frame["id"].(string)
			if typ == "res" && id == "" {
				closeBoth("protocol-invalid")
				return
			}
			if mobile != nil && n == "" {
				mu.Lock()
				_, answersPending := pending[id]
				admitted := installed != nil || (typ == "res" && answersPending)
				mu.Unlock()
				if !admitted {
					continue
				}
			}

			var req *pendingControlRPC
			if typ == "res" {
				mu.Lock()
				if ml, quarantined := timedOut[id]; quarantined {
					delete(timedOut, id)
					mu.Unlock()
					if ml != nil {
						_ = ml.Release()
					}
					if mobile != nil {
						if _, err := mobile.AcceptFrame(ctx, frame); err != nil {
							closeBoth("transport-rejected")
							return
						}
					}
					continue
				}
				req = pending[id]
				if req != nil && req.cancelRestore != nil {
					mu.Unlock()
					continue
				}
				if req != nil && req.history != nil && req.history.older && frame["ok"] == true {
					if restoring {
						frame = historyFailure(id)
					} else {
						restoring = true
						restoreCtx, cancelRestore := context.WithCancel(ctx)
						req.cancelRestore = cancelRestore
						mu.Unlock()
						wg.Go(func() {
							page := history.restore(restoreCtx, dashboardBroker, sess, req.history, frame)
							cancelRestore()
							mu.Lock()
							restoring = false
							if pending[id] != req {
								mu.Unlock()
								return
							}
							delete(pending, id)
							mu.Unlock()
							req.timer.Stop()
							req.leaseRelease()
							if err := browser.WriteText(SanitizeServerFrame(page, []string{gwToken})); err != nil {
								closeBoth("browser-closed")
							}
						})
						continue
					}
				}
				if req != nil {
					delete(pending, id)
				}
				mu.Unlock()
				if req != nil {
					if req.timer != nil {
						req.timer.Stop()
					}
					req.leaseRelease()
					if req.mutationLease != nil {
						_ = req.mutationLease.Release()
					}
				}
			}

			if methods := InstalledMethodsFromHello(frame); methods != nil && mobile == nil {
				mu.Lock()
				installed = methods
				mu.Unlock()
			}
			if req != nil && req.method == "connect" {
				admin := NativeAdminFromConnectResponse(frame)
				mu.Lock()
				nativeAdmin = admin
				mu.Unlock()
			}
			if dashboardBroker != nil && req != nil {
				if req.method == "sessions.list" && !time.Now().Before(labelsAfter) && !dashboardBroker.refreshDashboardRows(ctx, sess, dashboardChannelRows(frame)) {
					labelsAfter = time.Now().Add(dashboardLabelCooldown)
				}
				if req.history != nil && !req.history.older && frame["ok"] == true {
					payload, _ := frame["payload"].(map[string]any)
					history.attach(req.history, payload)
				}
			}
			if req != nil {
				if snap := ConfigSnapshotFromGetResponse(frame, req.method); snap != nil {
					mu.Lock()
					currentConfig = snap
					mu.Unlock()
				}
				if req.proposed != nil {
					if okRes, _ := frame["ok"].(bool); okRes {
						mu.Lock()
						hash := ""
						if currentConfig != nil {
							hash = currentConfig.Hash
						}
						currentConfig = &ConfigSnapshot{Raw: req.proposed, Hash: hash}
						mu.Unlock()
					}
				}
				if req.internal {
					continue
				}
			}

			outFrame := frame
			if mobile != nil {
				if n == "" {
					accepted, err := mobile.AcceptFrame(ctx, frame)
					if err != nil {
						closeBoth("transport-rejected")
						return
					}
					outFrame = accepted
					if methods := InstalledMethodsFromHello(accepted); methods != nil {
						mu.Lock()
						installed = methods
						mu.Unlock()
					}
				}
				if req != nil && req.method == "desktop.observe" {
					outFrame = mobileDesktopPath(s.projectDesktopObserver(id, outFrame, sess), "/g/"+sess.GatewayID+"/openclaw", mobile.BasePath())
				}
				raw, _ := json.Marshal(mobile.ProjectFrame(outFrame))
				_ = browser.SetWriteDeadline(time.Now().Add(s.opts.MobileWriteTimeout))
				if err := browser.WriteText(string(raw)); err != nil {
					closeBoth("mobile-buffer-limited")
					return
				}
				_ = browser.SetWriteDeadline(time.Time{})
				continue
			}
			if req != nil && req.method == "desktop.observe" {
				outFrame = s.projectDesktopObserver(id, frame, sess)
			}
			if err := browser.WriteText(SanitizeServerFrame(outFrame, []string{gwToken})); err != nil {
				closeBoth("browser-closed")
				return
			}
		}
	}()

	go func() {
		defer wg.Done()
		defer cancel()
		for {
			op, data, err := browser.ReadMessage()
			if err != nil {
				closeBoth("browser-closed")
				return
			}
			limit := MaxBrowserWSFrameBytes
			if mobile != nil {
				mu.Lock()
				if installed != nil && mobile.Role() == "node" {
					limit = MaxUpstreamWSFrameBytes
				}
				mu.Unlock()
			} else if _, _, ok := s.opts.Sessions.TouchSession(sess); !ok {
				closeBoth("invalid-dashboard-frame")
				return
			}
			if op == ws.OpcodeBinary || len(data) > limit {
				closeBoth("invalid-dashboard-frame")
				return
			}
			if mobile != nil && mobile.Role() == "node" && limit == MaxUpstreamWSFrameBytes {
				if err := upstream.WriteText(string(data)); err != nil {
					closeBoth("upstream-unavailable")
					return
				}
				continue
			}
			var frame map[string]any
			if json.Unmarshal(data, &frame) != nil || frame == nil {
				_ = browser.WriteText(PolicyErrorJSON("", "invalid-frame"))
				continue
			}
			id, okID := frame["id"].(string)
			method, okMethod := frame["method"].(string)
			if !okID || !okMethod {
				_ = browser.WriteText(PolicyErrorJSON(id, "invalid-frame"))
				continue
			}
			mu.Lock()
			_, isQuarantined := timedOut[id]
			_, isPending := pending[id]
			n := nonce
			inst := installed
			admin := nativeAdmin
			curCfg := currentConfig
			cSent := connectSent
			hasBuf := bufferedConnect != nil
			mu.Unlock()

			if isQuarantined {
				_ = browser.WriteText(PolicyErrorJSON(id, "request-id-quarantined"))
				s.recordPolicy("request-id-quarantined")
				continue
			}
			if isPending {
				_ = browser.WriteText(PolicyErrorJSON(id, "request-id-pending"))
				continue
			}
			if method == "connect" {
				if cSent || hasBuf || inst != nil {
					_ = browser.WriteText(PolicyErrorJSON(id, "connect-state"))
					continue
				}
				if n == "" {
					mu.Lock()
					bufferedConnect = frame
					mu.Unlock()
					continue
				}
				forwardConnect(frame, n)
				continue
			}
			if inst == nil {
				_ = browser.WriteText(PolicyErrorJSON(id, "connect-state"))
				continue
			}
			cat := RpcCategoryOf(method)
			if cat != CategoryRead && cat != CategoryApprovalRead {
				if denial := WorkspaceServingDenial(s.opts.WorkspaceServing()); denial != "" {
					_ = browser.WriteText(PolicyErrorJSON(id, denial))
					s.recordPolicy(denial)
					continue
				}
			}
			var dec RpcDecision
			if perUser && cat != CategoryConfigMutation {
				dec = RpcDecision{Allowed: true, Category: cat, Outbound: frame}
			} else {
				openclawDir := strings.TrimSpace(s.opts.Getenv("OPENCLAW_DIR"))
				frozen := false
				if openclawDir != "" {
					_, err := os.Stat(filepath.Join(openclawDir, "system_config.freeze.json"))
					frozen = err == nil
				}
				dec = EvaluateOpenClawControlRPC(frame, RpcPolicyContext{
					InstalledMethods: inst,
					InvariantEnv:     s.opts.Getenv,
					CurrentConfig:    curCfg,
					ConfigFrozen:     frozen,
				}, !perUser || admin)
			}
			if !dec.Allowed {
				_ = browser.WriteText(PolicyErrorJSON(id, dec.Reason))
				s.recordRPC(dec.Category, "denied")
				s.recordPolicy(dec.Reason)
				continue
			}
			if mobile != nil {
				prepared, err := mobile.PrepareRequest(ctx, dec.Outbound)
				if err != nil {
					_ = browser.WriteText(PolicyErrorJSON(id, "mobile-request-rejected"))
					continue
				}
				dec.Outbound = prepared
			}
			if IsMutationCategory(dec.Category) && !limiter.ConsumeMutation(resID) {
				_ = browser.WriteText(PolicyErrorJSON(id, "rate-limited"))
				s.recordRPC(dec.Category, "rate_limited")
				s.recordPolicy("rate-limited")
				continue
			}
			leaseRel, ok := limiter.AcquireRequest(resID)
			if !ok {
				_ = browser.WriteText(PolicyErrorJSON(id, "inflight-limited"))
				s.recordRPC(dec.Category, "rate_limited")
				s.recordPolicy("inflight-limited")
				continue
			}
			var mutLease *MutationLease
			if dec.Category == CategoryConfigMutation {
				if openclawDir := strings.TrimSpace(s.opts.Getenv("OPENCLAW_DIR")); openclawDir != "" {
					ml, acquired, err := AcquireSystemConfigMutationLease(openclawDir, nil)
					if err != nil {
						leaseRel()
						closeBoth("rpc-forward-failed")
						return
					}
					if !acquired {
						leaseRel()
						_ = browser.WriteText(PolicyErrorJSON(id, "config-writer-busy"))
						s.recordPolicy("config-writer-busy")
						continue
					}
					mutLease = ml
				}
			}
			deadline := rpcDeadlineFor(dec.Category, method, s.opts.RPCTimeout)
			pr := &pendingControlRPC{
				category:      dec.Category,
				method:        method,
				proposed:      dec.ProposedConfig,
				leaseRelease:  leaseRel,
				mutationLease: mutLease,
			}
			if dashboardBroker != nil {
				var allowed bool
				pr.history, allowed = history.prepare(method, dec.Outbound)
				if !allowed {
					leaseRel()
					_ = browser.WriteText(PolicyErrorJSON(id, "invalid-history-cursor"))
					continue
				}
			}
			pr.timer = time.AfterFunc(deadline, func() {
				mu.Lock()
				cur := pending[id]
				if cur != pr {
					mu.Unlock()
					return
				}
				delete(pending, id)
				if pr.cancelRestore != nil {
					pr.cancelRestore()
				} else {
					timedOut[id] = pr.mutationLease
				}
				mu.Unlock()
				pr.leaseRelease()
				_ = browser.WriteText(TimeoutErrorJSON(id))
				s.recordRPC(pr.category, "timeout")
			})
			mu.Lock()
			pending[id] = pr
			mu.Unlock()
			if mobile != nil {
				if err := mobile.ObserveRequest(dec.Outbound); err != nil {
					closeBoth("transport-rejected")
					return
				}
			}
			outboundBytes, _ := json.Marshal(dec.Outbound)
			if err := upstream.WriteText(string(outboundBytes)); err != nil {
				closeBoth("upstream-unavailable")
				return
			}
			s.recordRPC(dec.Category, "ok")
		}
	}()
	wg.Wait()
}

type CapabilityHeartbeat struct {
	mu          sync.Mutex
	openclawDir string
	revID       string
	instID      string
	target      string
	tmp         string
	stopOnce    sync.Once
	stopCh      chan struct{}
	doneCh      chan struct{}
}

func PublishCapabilityOnce(getenv func(string) string, instID string) error {
	if getenv == nil {
		getenv = os.Getenv
	}
	openclawDir := strings.TrimSpace(getenv("OPENCLAW_DIR"))
	revID := strings.TrimSpace(getenv("GATEWAY_REVISION_ID"))
	if openclawDir == "" || revID == "" {
		return errors.New("OPENCLAW_DIR and GATEWAY_REVISION_ID are required for dashboard capability heartbeat")
	}
	if instID == "" {
		instID = newUUID()
	}
	target := filepath.Join(openclawDir, CapabilityHeartbeatFile)
	tmp := target + "." + instID + ".tmp"
	return publishCapabilityFile(openclawDir, revID, instID, target, tmp)
}

func publishCapabilityFile(openclawDir, revID, instID, target, tmp string) error {
	statusRaw, err := os.ReadFile(filepath.Join(openclawDir, "system_config.status.json"))
	if err != nil {
		return err
	}
	var st struct {
		OpenClawVersion string `json:"openclawVersion"`
		OpenClawForkSHA string `json:"openclawForkSha"`
	}
	if err := json.Unmarshal(statusRaw, &st); err != nil || strings.TrimSpace(st.OpenClawVersion) == "" || strings.TrimSpace(st.OpenClawForkSHA) == "" {
		return errors.New("OpenClaw runtime identity status is unavailable")
	}
	if err := os.MkdirAll(openclawDir, 0o755); err != nil {
		return err
	}
	payload, _ := json.Marshal(map[string]any{
		"protocol":        CapabilityProtocol,
		"version":         CapabilityProtocolVersion,
		"revisionId":      revID,
		"openclawVersion": strings.TrimSpace(st.OpenClawVersion),
		"openclawForkSha": strings.TrimSpace(st.OpenClawForkSHA),
		"instanceId":      instID,
		"observedAt":      time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
	})
	if err := os.WriteFile(tmp, append(payload, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, target)
}

func (h *CapabilityHeartbeat) RefreshNow() error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return publishCapabilityFile(h.openclawDir, h.revID, h.instID, h.target, h.tmp)
}

func (h *CapabilityHeartbeat) Stop() {
	if h == nil {
		return
	}
	h.stopOnce.Do(func() {
		close(h.stopCh)
		<-h.doneCh
		h.mu.Lock()
		defer h.mu.Unlock()
		if raw, err := os.ReadFile(h.target); err == nil {
			var cur struct {
				InstanceID string `json:"instanceId"`
			}
			if json.Unmarshal(raw, &cur) == nil && cur.InstanceID == h.instID {
				_ = os.Remove(h.target)
			}
		}
		_ = os.Remove(h.tmp)
	})
}

func NewCapabilityHeartbeat(getenv func(string) string, interval time.Duration, logErr func(error)) (*CapabilityHeartbeat, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if getenv("OPENCLAW_DASHBOARD_BRIDGE_ENABLED") != "true" {
		return nil, nil
	}
	openclawDir := strings.TrimSpace(getenv("OPENCLAW_DIR"))
	revID := strings.TrimSpace(getenv("GATEWAY_REVISION_ID"))
	if openclawDir == "" || revID == "" {
		return nil, errors.New("OPENCLAW_DIR and GATEWAY_REVISION_ID are required for dashboard capability heartbeat")
	}
	if interval <= 0 {
		interval = 5 * time.Second
	}
	instID := newUUID()
	target := filepath.Join(openclawDir, CapabilityHeartbeatFile)
	tmp := target + "." + instID + ".tmp"
	_ = os.Remove(target)

	hb := &CapabilityHeartbeat{
		openclawDir: openclawDir,
		revID:       revID,
		instID:      instID,
		target:      target,
		tmp:         tmp,
		stopCh:      make(chan struct{}),
		doneCh:      make(chan struct{}),
	}
	if err := hb.RefreshNow(); err != nil && logErr != nil {
		logErr(err)
	}
	go func() {
		defer close(hb.doneCh)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-hb.stopCh:
				return
			case <-t.C:
				if err := hb.RefreshNow(); err != nil && logErr != nil {
					logErr(err)
				}
			}
		}
	}()
	return hb, nil
}

func StartCapabilityHeartbeat(getenv func(string) string, interval time.Duration, logErr func(error)) (func(), error) {
	hb, err := NewCapabilityHeartbeat(getenv, interval, logErr)
	if err != nil {
		return nil, err
	}
	if hb == nil {
		return func() {}, nil
	}
	return hb.Stop, nil
}

func MobileConnectRejectedJSON(id string) string {
	raw, _ := json.Marshal(map[string]any{"type": "res", "id": id, "ok": false, "error": map[string]any{
		"code": "INVALID_REQUEST", "message": "Mobile connection rejected. Create a new QR if setup was interrupted.",
		"details": map[string]any{"code": "AUTH_BOOTSTRAP_TOKEN_INVALID"},
	}})
	return string(raw)
}

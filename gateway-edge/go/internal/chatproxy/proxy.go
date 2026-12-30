package chatproxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/logging"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/metrics"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/rollroster"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/turncap"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

const (
	FinalReplyIntakePath     = "/internal/openclaw/notifications/v1/final-reply"
	VoiceEventRelayPath      = "/internal/openclaw/voice/v1/events"
	VoiceMigrationPath       = "/internal/openclaw/voice/v1/migration"
	ActivityIntakePath       = "/internal/openclaw/activity/v1/events"
	NativeTurnPath           = "/internal/openclaw/activity/v1/native-turn"
	DirectActivityTargetPath = "/internal/openclaw/activity/v1/direct-target"
	DefaultWSTicketTTL       = 30 * time.Second
	MMWSReconnectCloseCode   = 1001
	PreAuthDeadline          = 10 * time.Second
	MaxPreAuthFrames         = 64
	MaxPreAuthBytes          = 1_048_576
	AdmissionDeadline        = 5 * time.Second
	MaxInboundFrameBytes     = 64 * 1024
	MaxObservedIDs           = 500
	MMUserIDCacheTTL         = 5 * time.Minute
	MMUserIDCacheMaxEntries  = 1000
	FleetPrefix              = "/api/g/"
)

var (
	mmInteractionPathRe = regexp.MustCompile(`^/internal/openclaw/mattermost/interactions/([A-Za-z0-9_-]{1,128})$`)
	uuidRe              = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	ocWSPathRe          = regexp.MustCompile(`/api/openclaw/ws/([a-f0-9-]{36})$`)
	threadSuffixRe      = regexp.MustCompile(`^[a-z0-9]{26}$`)
	redactPathSegRe     = regexp.MustCompile(`[A-Za-z0-9_-]{16,}`)
)

func StripGatewayPrefix(urlPath string) string {
	if !strings.HasPrefix(urlPath, FleetPrefix) {
		return urlPath
	}
	rest := urlPath[len(FleetPrefix):]
	slashIdx := strings.IndexByte(rest, '/')
	gwID := rest
	if slashIdx != -1 {
		gwID = rest[:slashIdx]
	}
	if !auth.IsValidGatewayID(gwID) {
		return urlPath
	}
	if slashIdx == -1 {
		return "/"
	}
	return rest[slashIdx:]
}

func ApplyGatewayPrefixStrip(r *http.Request) string {
	stripped := StripGatewayPrefix(r.URL.Path)
	if stripped != r.URL.Path {
		r.URL.Path = stripped
		if r.URL.RawPath != "" {
			r.URL.RawPath = StripGatewayPrefix(r.URL.RawPath)
		}
	}
	return stripped
}

func OwnsHTTPPath(strippedPath, originalPath string) bool {
	if strippedPath == "/healthz" {
		return true
	}
	if mmInteractionPathRe.MatchString(strippedPath) {
		return true
	}
	if originalPath == strippedPath {
		switch strippedPath {
		case FinalReplyIntakePath, ActivityIntakePath, DirectActivityTargetPath, NativeTurnPath, VoiceMigrationPath, VoiceEventRelayPath:
			return true
		}
	}
	return false
}

type WSTicketStore[S any] struct {
	mu      sync.Mutex
	ttl     time.Duration
	now     func() time.Time
	pending map[string]wsTicketEntry[S]
}

type wsTicketEntry[S any] struct {
	session     S
	expiresAtMs int64
}

func NewWSTicketStore[S any](ttl time.Duration, now func() time.Time) *WSTicketStore[S] {
	if ttl <= 0 {
		ttl = DefaultWSTicketTTL
	}
	if now == nil {
		now = time.Now
	}
	return &WSTicketStore[S]{
		ttl:     ttl,
		now:     now,
		pending: make(map[string]wsTicketEntry[S]),
	}
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

func (s *WSTicketStore[S]) Issue(session S) (string, time.Time) {
	nowMs := s.now().UnixMilli()
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, e := range s.pending {
		if e.expiresAtMs <= nowMs {
			delete(s.pending, k)
		}
	}
	ticket := newUUID()
	expMs := nowMs + s.ttl.Milliseconds()
	s.pending[ticket] = wsTicketEntry[S]{session: session, expiresAtMs: expMs}
	return ticket, time.UnixMilli(expMs).UTC()
}

func (s *WSTicketStore[S]) Redeem(ticket string) (S, bool) {
	var zero S
	nowMs := s.now().UnixMilli()
	s.mu.Lock()
	e, ok := s.pending[ticket]
	if ok {
		delete(s.pending, ticket)
	}
	s.mu.Unlock()
	if !ok || e.expiresAtMs <= nowMs {
		return zero, false
	}
	return e.session, true
}

func (s *WSTicketStore[S]) Flush() {
	if s == nil {
		return
	}
	s.mu.Lock()
	clear(s.pending)
	s.mu.Unlock()
}

func WSTicketFromPath(pathname, prefix string) (string, bool) {
	if !strings.HasPrefix(pathname, prefix) {
		return "", false
	}
	ticket := pathname[len(prefix):]
	if !uuidRe.MatchString(ticket) {
		return "", false
	}
	return ticket, true
}

type MMTokenResolver interface {
	ResolveMMUserID(ctx context.Context, mmToken string) (string, error)
}

type MMUserIDCache struct {
	mu      sync.Mutex
	baseURL string
	client  *http.Client
	now     func() time.Time
	entries map[string]mmUserCacheEntry
	order   []string
}

type mmUserCacheEntry struct {
	userID     string
	cachedAtMs int64
}

func NewMMUserIDCache(mmInternalURL string, client *http.Client) *MMUserIDCache {
	if client == nil {
		client = http.DefaultClient
	}
	return &MMUserIDCache{
		baseURL: strings.TrimRight(mmInternalURL, "/"),
		client:  client,
		now:     time.Now,
		entries: make(map[string]mmUserCacheEntry),
	}
}

func (c *MMUserIDCache) Flush() {
	if c == nil {
		return
	}
	c.mu.Lock()
	clear(c.entries)
	c.order = nil
	c.mu.Unlock()
}

func (c *MMUserIDCache) ResolveMMUserID(ctx context.Context, mmToken string) (string, error) {
	if mmToken == "" {
		return "", nil
	}
	nowMs := c.now().UnixMilli()
	c.mu.Lock()
	if e, ok := c.entries[mmToken]; ok {
		if nowMs >= e.cachedAtMs && nowMs-e.cachedAtMs < MMUserIDCacheTTL.Milliseconds() {
			c.mu.Unlock()
			return e.userID, nil
		}
		delete(c.entries, mmToken)
	}
	c.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/v4/users/me", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+mmToken)
	resp, err := c.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", nil
	}
	var body struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&body); err != nil || body.ID == "" {
		return "", nil
	}
	c.mu.Lock()
	if _, exists := c.entries[mmToken]; !exists {
		for len(c.entries) >= MMUserIDCacheMaxEntries && len(c.order) > 0 {
			oldest := c.order[0]
			c.order = c.order[1:]
			delete(c.entries, oldest)
		}
		c.order = append(c.order, mmToken)
	}
	c.entries[mmToken] = mmUserCacheEntry{userID: body.ID, cachedAtMs: c.now().UnixMilli()}
	c.mu.Unlock()
	return body.ID, nil
}

func NewMattermostHTTPProxy(mmInternalURL string, swapToken func(ctx context.Context, r *http.Request) (string, error), transport http.RoundTripper) (*httputil.ReverseProxy, error) {
	target, err := url.Parse(strings.TrimRight(mmInternalURL, "/"))
	if err != nil {
		return nil, err
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	if transport != nil {
		proxy.Transport = transport
	}
	origDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		origDirector(req)
		req.Host = target.Host
		if swapToken != nil {
			if tok, err := swapToken(req.Context(), req); err == nil && tok != "" {
				req.Header.Set("Authorization", "Bearer "+tok)
			}
		}
	}
	return proxy, nil
}

type MMRegistryConn struct {
	Send        func(frame string) error
	GetMMUserID func() string
}

type MMWSRegistry struct {
	mu    sync.RWMutex
	conns map[*MMRegistryConn]struct{}
}

func NewMMWSRegistry() *MMWSRegistry {
	return &MMWSRegistry{conns: make(map[*MMRegistryConn]struct{})}
}

func (r *MMWSRegistry) Add(send func(string) error, getUID func() string) func() {
	conn := &MMRegistryConn{Send: send, GetMMUserID: getUID}
	r.mu.Lock()
	r.conns[conn] = struct{}{}
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		delete(r.conns, conn)
		r.mu.Unlock()
	}
}

func (r *MMWSRegistry) Broadcast(frame any, isAllowed func(mmUserID string) bool) {
	raw, err := json.Marshal(frame)
	if err != nil {
		return
	}
	text := string(raw)
	r.mu.RLock()
	list := make([]*MMRegistryConn, 0, len(r.conns))
	for c := range r.conns {
		list = append(list, c)
	}
	r.mu.RUnlock()
	for _, c := range list {
		if isAllowed != nil {
			uid := c.GetMMUserID()
			if uid == "" || !isAllowed(uid) {
				continue
			}
		}
		_ = c.Send(text)
	}
}

type MMWSProxyDeps struct {
	MMInternalWSURL   string
	Log               logging.BridgeLog
	ResolveMMUserID   func(ctx context.Context, mmToken string) (string, error)
	OpenUpstream      func(ctx context.Context, url string) (*ws.Conn, error)
	RosterVerdict     func(ctx context.Context, mmUserID string) (rollroster.Verdict, error)
	Registry          *MMWSRegistry
	Now               func() time.Time
	AdmissionDeadline time.Duration
	PreAuthDeadline   time.Duration
	MaxPreAuthFrames  int
	MaxPreAuthBytes   int
}

type queuedFrame struct {
	op   ws.Opcode
	data []byte
}

type AckFrame struct {
	Event string  `json:"event"`
	Data  AckData `json:"data"`
}

type AckData struct {
	PostID     string `json:"postId"`
	ChannelID  string `json:"channelId"`
	ReceivedAt int64  `json:"receivedAt"`
}

func BuildAckIfUserPost(data []byte, mmUserID string, now func() time.Time) *AckFrame {
	if mmUserID == "" || len(data) == 0 || data[0] != '{' {
		return nil
	}
	var frame struct {
		Event string          `json:"event"`
		Data  json.RawMessage `json:"data"`
	}
	if json.Unmarshal(data, &frame) != nil || frame.Event != "posted" {
		return nil
	}
	var env struct {
		Post json.RawMessage `json:"post"`
	}
	if json.Unmarshal(frame.Data, &env) != nil || len(env.Post) == 0 {
		return nil
	}
	postRaw := env.Post
	if postRaw[0] == '"' {
		var nested string
		if json.Unmarshal(postRaw, &nested) != nil {
			return nil
		}
		postRaw = []byte(nested)
	}
	var post struct {
		ID        string `json:"id"`
		UserID    string `json:"user_id"`
		ChannelID string `json:"channel_id"`
	}
	if json.Unmarshal(postRaw, &post) != nil || post.ID == "" || post.UserID == "" || post.ChannelID == "" {
		return nil
	}
	if post.UserID != mmUserID {
		return nil
	}
	return &AckFrame{
		Event: "octogee_ack",
		Data: AckData{
			PostID:     post.ID,
			ChannelID:  post.ChannelID,
			ReceivedAt: now().UnixMilli(),
		},
	}
}

func parseAuthChallengeToken(data []byte) (isChallenge bool, token string) {
	if len(data) == 0 || data[0] != '{' {
		return false, ""
	}
	var frame struct {
		Action string `json:"action"`
		Data   struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	if json.Unmarshal(data, &frame) != nil || frame.Action != "authentication_challenge" {
		return false, ""
	}
	return true, frame.Data.Token
}

func AttachMMWSBridge(deps MMWSProxyDeps, browser *ws.Conn) {
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Log == nil {
		deps.Log = func(string, ...string) {}
	}
	if deps.AdmissionDeadline <= 0 {
		deps.AdmissionDeadline = AdmissionDeadline
	}
	if deps.PreAuthDeadline <= 0 {
		deps.PreAuthDeadline = PreAuthDeadline
	}
	if deps.MaxPreAuthFrames <= 0 {
		deps.MaxPreAuthFrames = MaxPreAuthFrames
	}
	if deps.MaxPreAuthBytes <= 0 {
		deps.MaxPreAuthBytes = MaxPreAuthBytes
	}

	var (
		mu               sync.Mutex
		upstream         *ws.Conn
		upstreamOpen     bool
		mmUserID         string
		closed           bool
		admissionStarted bool
		outbox           []queuedFrame
		queuedBytes      int
	)

	var unreg func()
	if deps.Registry != nil {
		unreg = deps.Registry.Add(
			func(frame string) error {
				mu.Lock()
				c := closed
				mu.Unlock()
				if c || browser.IsClosed() {
					return ws.ErrClosed
				}
				return browser.WriteText(frame)
			},
			func() string {
				mu.Lock()
				defer mu.Unlock()
				return mmUserID
			},
		)
	}

	var preAuthTimer *time.Timer
	closeAll := func() {
		mu.Lock()
		if closed {
			mu.Unlock()
			return
		}
		closed = true
		up := upstream
		t := preAuthTimer
		mu.Unlock()
		if t != nil {
			t.Stop()
		}
		if unreg != nil {
			unreg()
		}
		_ = browser.Close()
		if up != nil {
			_ = up.Close()
		}
	}

	logEnd := func(side string, err error) {
		mu.Lock()
		c := closed
		uid := mmUserID
		mu.Unlock()
		if c {
			return
		}
		if uid == "" {
			uid = "unknown"
		}
		var ce *ws.CloseError
		switch {
		case errors.As(err, &ce):
			deps.Log(fmt.Sprintf("[mm-proxy/ws] %s close code=%d reason=%s mmUserId=%s", side, ce.Code, ce.Reason, uid))
		case errors.Is(err, io.EOF):
			deps.Log(fmt.Sprintf("[mm-proxy/ws] %s close code=%d reason= mmUserId=%s", side, ws.CloseAbnormalClosure, uid))
		default:
			deps.Log(fmt.Sprintf("[mm-proxy/ws] %s error: %v", side, err), "warn")
		}
	}

	closeWithReconnect := func(reason string) {
		mu.Lock()
		c := closed
		uid := mmUserID
		mu.Unlock()
		if c {
			return
		}
		if uid == "" {
			uid = "unknown"
		}
		deps.Log(fmt.Sprintf("[mm-proxy/ws] %s (mmUserId=%s) — closing", reason, uid), "warn")
		_ = browser.WriteClose(MMWSReconnectCloseCode, reason)
		closeAll()
	}

	preAuthTimer = time.AfterFunc(deps.PreAuthDeadline, func() {
		mu.Lock()
		c := closed || admissionStarted
		mu.Unlock()
		if !c {
			closeWithReconnect("auth_deadline_exceeded")
		}
	})

	dialUpstream := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		up, err := deps.OpenUpstream(ctx, deps.MMInternalWSURL)
		if err != nil {
			deps.Log(fmt.Sprintf("[mm-proxy/ws] upstream error: %v", err), "warn")
			closeWithReconnect("upstream_dial_failed")
			return
		}
		mu.Lock()
		if closed {
			mu.Unlock()
			up.Terminate()
			return
		}
		upstream = up
		upstreamOpen = true
		pending := outbox
		outbox = nil
		queuedBytes = 0
		uid := mmUserID
		mu.Unlock()

		if uid == "" {
			uid = "unknown"
		}
		deps.Log(fmt.Sprintf("[mm-proxy/ws] upstream open (mmUserId=%s)", uid))

		for _, f := range pending {
			if err := up.WriteMessage(f.op, f.data); err != nil {
				deps.Log(fmt.Sprintf("[mm-proxy/ws] flushOutbox send failed: %v", err), "warn")
				closeAll()
				return
			}
		}

		go func() {
			defer closeAll()
			for {
				op, data, err := up.ReadMessage()
				if err != nil {
					logEnd("upstream", err)
					return
				}
				mu.Lock()
				c := closed
				uid := mmUserID
				mu.Unlock()
				if c || browser.IsClosed() {
					return
				}
				if op == ws.OpcodeText {
					if ack := BuildAckIfUserPost(data, uid, deps.Now); ack != nil {
						if ackBytes, err := json.Marshal(ack); err == nil {
							if err := browser.WriteText(string(ackBytes)); err != nil {
								deps.Log(fmt.Sprintf("[mm-proxy/ws] ack inject failed: %v", err), "warn")
							}
						}
					}
				}
				if err := browser.WriteMessage(op, data); err != nil {
					deps.Log(fmt.Sprintf("[mm-proxy/ws] downstream forward failed: %v", err), "warn")
					return
				}
			}
		}()
	}

	runAdmission := func(token string) {
		ctx, cancel := context.WithTimeout(context.Background(), deps.AdmissionDeadline)
		defer cancel()

		var resolved string
		if token != "" && deps.ResolveMMUserID != nil {
			id, err := deps.ResolveMMUserID(ctx, token)
			if err != nil {
				deps.Log(fmt.Sprintf("[mm-proxy/ws] resolveMmUserId rejected: %v", err), "warn")
			}
			if err == nil && id != "" {
				mu.Lock()
				if mmUserID == "" {
					mmUserID = id
				}
				resolved = id
				mu.Unlock()
				deps.Log(fmt.Sprintf("[mm-proxy/ws] authenticated mmUserId=%s", id))
			}
		}
		if ctx.Err() != nil {
			closeWithReconnect("admission_deadline_exceeded")
			return
		}
		if deps.RosterVerdict != nil {
			verdict, err := deps.RosterVerdict(ctx, resolved)
			if ctx.Err() != nil {
				closeWithReconnect("admission_deadline_exceeded")
				return
			}
			if err != nil {
				deps.Log(fmt.Sprintf("[mm-proxy/ws] roster verdict failed (failing CLOSED): %v", err), "warn")
				closeWithReconnect("gateway_revision_unavailable:roster-verdict-failed")
				return
			}
			if !verdict.Allow {
				closeWithReconnect("gateway_revision_unavailable:" + verdict.Reason)
				return
			}
		}
		mu.Lock()
		c := closed
		mu.Unlock()
		if c {
			return
		}
		dialUpstream()
	}

	defer closeAll()
	for {
		op, data, err := browser.ReadMessage()
		if err != nil {
			logEnd("browser", err)
			return
		}
		isAuth, tok := false, ""
		if op == ws.OpcodeText {
			isAuth, tok = parseAuthChallengeToken(data)
		}

		mu.Lock()
		if closed {
			mu.Unlock()
			return
		}
		if upstreamOpen && upstream != nil {
			up := upstream
			mu.Unlock()
			if err := up.WriteMessage(op, data); err != nil {
				return
			}
			continue
		}
		outbox = append(outbox, queuedFrame{op: op, data: data})
		queuedBytes += len(data)
		overFrames := len(outbox) > deps.MaxPreAuthFrames
		overBytes := queuedBytes > deps.MaxPreAuthBytes
		startAdm := isAuth && !admissionStarted
		if startAdm {
			admissionStarted = true
			if preAuthTimer != nil {
				preAuthTimer.Stop()
			}
		}
		mu.Unlock()

		if overFrames {
			closeWithReconnect("preauth_frame_cap_exceeded")
			return
		}
		if overBytes {
			closeWithReconnect("preauth_byte_cap_exceeded")
			return
		}
		if startAdm {
			go runAdmission(tok)
		}
	}
}

var (
	perUserEvents = map[string]bool{
		"agent": true, "chat": true, "chat.side_result": true,
		"exec.approval.requested": true, "exec.approval.resolved": true,
		"plugin.approval.requested": true, "plugin.approval.resolved": true,
		"sessions.changed": true, "session.message": true, "session.tool": true,
		"diagnostic": true,
	}
	systemEvents = map[string]bool{
		"heartbeat": true, "health": true, "tick": true, "cron": true,
		"presence": true, "shutdown": true, "update.available": true,
		"voicewake.changed": true, "talk.mode": true,
		"device.pair.requested": true, "device.pair.resolved": true,
		"node.pair.requested": true, "node.pair.resolved": true,
	}
	allowedInboundMethods = map[string]bool{
		"chat.abort":              true,
		"exec.approval.resolve":   true,
		"plugin.approval.resolve": true,
	}
)

type FilterContext struct {
	ExpectedAgentID string
	SessionKey      string
}

type FrameDecision struct {
	Forward bool
	Reason  string
}

func ShouldForwardFrame(rawFrame string, ctx FilterContext) FrameDecision {
	var parsed map[string]any
	if err := json.Unmarshal([]byte(rawFrame), &parsed); err != nil {
		if ctx.SessionKey != "" {
			return FrameDecision{Forward: false, Reason: "missing-identity"}
		}
		return FrameDecision{Forward: true, Reason: "unparseable"}
	}
	if ctx.SessionKey != "" {
		return activityFrameDecision(parsed, ctx.SessionKey)
	}
	typ, _ := parsed["type"].(string)
	if typ != "event" {
		return FrameDecision{Forward: true, Reason: "non-event-frame"}
	}
	event, _ := parsed["event"].(string)
	if systemEvents[event] {
		return FrameDecision{Forward: true, Reason: "system-event"}
	}
	if !perUserEvents[event] {
		return FrameDecision{Forward: false, Reason: "unknown-event-class"}
	}
	payload, _ := parsed["payload"].(map[string]any)
	if payload == nil {
		return FrameDecision{Forward: false, Reason: "missing-identity"}
	}
	sk, _ := payload["sessionKey"].(string)
	if sk == "" {
		return FrameDecision{Forward: false, Reason: "missing-identity"}
	}
	if strings.HasPrefix(sk, "agent:"+ctx.ExpectedAgentID+":") {
		return FrameDecision{Forward: true, Reason: "matched-identity"}
	}
	return FrameDecision{Forward: false, Reason: "identity-mismatch"}
}

func activityFrameDecision(parsed map[string]any, expectedKey string) FrameDecision {
	if typ, _ := parsed["type"].(string); typ != "event" {
		return FrameDecision{Forward: false, Reason: "missing-identity"}
	}
	event, _ := parsed["event"].(string)
	if event != "agent" && event != "session.tool" && event != "session.message" {
		return FrameDecision{Forward: false, Reason: "unknown-event-class"}
	}
	payload, _ := parsed["payload"].(map[string]any)
	if payload == nil {
		return FrameDecision{Forward: false, Reason: "invalid-payload"}
	}
	sk, _ := payload["sessionKey"].(string)
	if sk == "" {
		return FrameDecision{Forward: false, Reason: "missing-identity"}
	}
	prefix := expectedKey + ":thread:"
	matches := sk == expectedKey || (strings.HasPrefix(sk, prefix) && threadSuffixRe.MatchString(sk[len(prefix):]))
	if !matches {
		return FrameDecision{Forward: false, Reason: "identity-mismatch"}
	}
	if event == "session.message" {
		if activityConversationMessage(payload["message"]) != nil {
			return FrameDecision{Forward: true, Reason: "matched-identity"}
		}
		return FrameDecision{Forward: false, Reason: "invalid-payload"}
	}
	if _, ok := payload["data"].(map[string]any); !ok {
		return FrameDecision{Forward: false, Reason: "invalid-payload"}
	}
	stream, _ := payload["stream"].(string)
	if stream == "lifecycle" || stream == "tool" || stream == "plan" {
		return FrameDecision{Forward: true, Reason: "matched-identity"}
	}
	return FrameDecision{Forward: false, Reason: "identity-mismatch"}
}

func SanitizeActivityFrame(raw string) string {
	var frame struct {
		Type    string         `json:"type"`
		Event   string         `json:"event"`
		Payload map[string]any `json:"payload"`
	}
	if json.Unmarshal([]byte(raw), &frame) != nil || frame.Payload == nil {
		return raw
	}
	if frame.Event == "session.message" {
		outPayload := map[string]any{
			"sessionKey": frame.Payload["sessionKey"],
			"message":    activityConversationMessage(frame.Payload["message"]),
		}
		for _, k := range []string{"runId", "messageId", "idempotencyKey", "clientRunId"} {
			if v, ok := frame.Payload[k].(string); ok && len(v) <= 512 {
				outPayload[k] = v
			}
		}
		if seq, ok := frame.Payload["messageSeq"].(float64); ok && seq > 0 && seq == float64(int64(seq)) {
			outPayload["messageSeq"] = int64(seq)
		}
		b, _ := json.Marshal(map[string]any{"type": frame.Type, "event": frame.Event, "payload": outPayload})
		return string(b)
	}
	data, _ := frame.Payload["data"].(map[string]any)
	safe := make(map[string]any)
	for _, k := range []string{"phase", "name", "args", "result", "partialResult", "isError", "steps", "status", "aborted", "stopReason", "timeoutPhase", "providerStarted", "error", "executionSettled", "fallbackExhaustedFailure"} {
		if data != nil {
			if v, ok := data[k]; ok {
				safe[k] = logging.RedactStructuredSecrets(v, logging.RedactOptions{})
			}
		}
	}
	if data != nil {
		if v, ok := data["toolCallId"]; ok {
			safe["toolCallId"] = v
		}
	}
	outPayload := map[string]any{
		"runId":      frame.Payload["runId"],
		"sessionKey": frame.Payload["sessionKey"],
		"seq":        frame.Payload["seq"],
		"ts":         frame.Payload["ts"],
		"stream":     frame.Payload["stream"],
		"data":       safe,
	}
	b, _ := json.Marshal(map[string]any{"type": frame.Type, "event": frame.Event, "payload": outPayload})
	return string(b)
}

type GateState struct {
	mu                  sync.Mutex
	ExpectedAgentID     string
	ReadOnly            bool
	observedRunIDs      map[string]struct{}
	runOrder            []string
	observedApprovalIDs map[string]struct{}
	approvalOrder       []string
}

func NewGateState(expectedAgentID string, readOnly bool) *GateState {
	return &GateState{
		ExpectedAgentID:     expectedAgentID,
		ReadOnly:            readOnly,
		observedRunIDs:      make(map[string]struct{}),
		observedApprovalIDs: make(map[string]struct{}),
	}
}

func addCapped(set map[string]struct{}, order *[]string, val string) {
	if val == "" {
		return
	}
	if _, ok := set[val]; ok {
		return
	}
	if len(set) >= MaxObservedIDs && len(*order) > 0 {
		oldest := (*order)[0]
		*order = (*order)[1:]
		delete(set, oldest)
	}
	set[val] = struct{}{}
	*order = append(*order, val)
}

func (g *GateState) ObserveOutbound(rawFrame string) {
	var parsed map[string]any
	if json.Unmarshal([]byte(rawFrame), &parsed) != nil {
		return
	}
	if typ, _ := parsed["type"].(string); typ != "event" {
		return
	}
	event, _ := parsed["event"].(string)
	if !perUserEvents[event] {
		return
	}
	payload, _ := parsed["payload"].(map[string]any)
	if payload == nil {
		return
	}
	sk, _ := payload["sessionKey"].(string)
	if !strings.HasPrefix(sk, "agent:"+g.ExpectedAgentID+":") {
		return
	}
	runID, _ := payload["runId"].(string)
	appID, _ := payload["approvalId"].(string)
	g.mu.Lock()
	addCapped(g.observedRunIDs, &g.runOrder, runID)
	addCapped(g.observedApprovalIDs, &g.approvalOrder, appID)
	g.mu.Unlock()
}

type InboundDecision struct {
	Accept bool
	Reason string
}

func (g *GateState) EvaluateInbound(frame []byte, isBinary bool) InboundDecision {
	if isBinary {
		return InboundDecision{Accept: false, Reason: "binary"}
	}
	if len(frame) > MaxInboundFrameBytes {
		return InboundDecision{Accept: false, Reason: "oversized"}
	}
	var parsed map[string]any
	if json.Unmarshal(frame, &parsed) != nil || parsed == nil {
		return InboundDecision{Accept: false, Reason: "unparseable"}
	}
	typ, _ := parsed["type"].(string)
	method, ok := parsed["method"].(string)
	if typ != "req" || !ok {
		return InboundDecision{Accept: false, Reason: "wrong-type"}
	}
	if g.ReadOnly || !allowedInboundMethods[method] {
		return InboundDecision{Accept: false, Reason: "method-not-allowlisted"}
	}
	params, _ := parsed["params"].(map[string]any)
	if params == nil {
		params = map[string]any{}
	}
	if sk, has := params["sessionKey"].(string); has && !strings.HasPrefix(sk, "agent:"+g.ExpectedAgentID+":") {
		return InboundDecision{Accept: false, Reason: "session-key-mismatch"}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if method == "chat.abort" {
		runID, _ := params["runId"].(string)
		if runID == "" {
			return InboundDecision{Accept: false, Reason: "missing-required-param"}
		}
		if _, ok := g.observedRunIDs[runID]; !ok {
			return InboundDecision{Accept: false, Reason: "run-id-not-observed"}
		}
		return InboundDecision{Accept: true, Reason: "allowed"}
	}
	appID, _ := params["approvalId"].(string)
	if appID == "" {
		return InboundDecision{Accept: false, Reason: "missing-required-param"}
	}
	if _, ok := g.observedApprovalIDs[appID]; !ok {
		return InboundDecision{Accept: false, Reason: "approval-id-not-observed"}
	}
	return InboundDecision{Accept: true, Reason: "allowed"}
}

type ActivityConversation struct {
	GatewayID        string `json:"gatewayId"`
	OwnerUID         string `json:"ownerUid"`
	ChannelID        string `json:"channelId"`
	ThreadRootPostID string `json:"threadRootPostId,omitempty"`
	ExpectedAgentID  string `json:"expectedAgentId"`
	SessionKey       string `json:"sessionKey"`
}

type VoiceConversationTicket struct {
	OwnerUID         string `json:"ownerUid"`
	WorkspaceSlug    string `json:"workspaceSlug"`
	ChannelID        string `json:"channelId"`
	ThreadRootPostID string `json:"threadRootPostId"`
	SessionKey       string `json:"sessionKey"`
}

type RedeemedOpenClawWS struct {
	UID                  string                   `json:"uid"`
	GatewayID            string                   `json:"gatewayId"`
	GatewayURL           string                   `json:"gatewayUrl"`
	ExpectedAgentID      string                   `json:"expectedAgentId"`
	ActivityConversation *ActivityConversation    `json:"activityConversation,omitempty"`
	VoiceConversation    *VoiceConversationTicket `json:"voiceConversation,omitempty"`
	VoiceGrant           string                   `json:"voiceGrant,omitempty"`
	VoiceGrantExpiresAt  int64                    `json:"voiceGrantExpiresAt,omitempty"`
}

type RedeemOutcome struct {
	Kind     string
	Reason   string
	Redeemed *RedeemedOpenClawWS
}

type RuntimeBroker interface {
	RedeemOpenClawWS(ctx context.Context, ticketID, purpose string) (RedeemOutcome, error)
	GetUserGatewayID(ctx context.Context, uid string) (string, bool, error)
	ResolveOctogeeUIDByMMUser(ctx context.Context, mmUserID string) (string, bool, error)
	GetActivityConversation(ctx context.Context, uid, channelID, threadRootPostID string) (*ActivityConversation, error)
}

type BrokerError struct {
	Status  int
	Message string
}

func (e *BrokerError) Error() string {
	return fmt.Sprintf("broker HTTP %d: %s", e.Status, e.Message)
}

const agentIdentityBrokerPath = "/internal/openclaw/activity/agent-identity"

type HTTPRuntimeBroker struct {
	baseURL   string
	gatewayID string
	client    *http.Client
	tokenPath string
	getenv    func(string) string
}

func NewHTTPRuntimeBroker(baseURL, gatewayID string, client *http.Client, tokenPath string, getenv func(string) string) *HTTPRuntimeBroker {
	if getenv == nil {
		getenv = os.Getenv
	}
	return &HTTPRuntimeBroker{
		baseURL:   strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		gatewayID: gatewayID,
		client:    client,
		tokenPath: tokenPath,
		getenv:    getenv,
	}
}

func (b *HTTPRuntimeBroker) post(ctx context.Context, path string, body map[string]any, expected map[int]bool) (int, []byte, error) {
	payloadMap := make(map[string]any, len(body)+1)
	payloadMap["gatewayId"] = b.gatewayID
	for k, v := range body {
		payloadMap[k] = v
	}
	raw, _ := json.Marshal(payloadMap)
	hdr := make(http.Header)
	if path == agentIdentityBrokerPath {
		credential, err := auth.SidecarBrokerHeaders("", b.getenv)
		if err != nil {
			return 0, nil, err
		}
		hdr = credential
	}
	hdr.Set("Content-Type", "application/json")
	resp, err := auth.InternalFetch(ctx, http.MethodPost, b.baseURL+path, hdr, raw, auth.InternalFetchOptions{
		Client:    b.client,
		TokenPath: b.tokenPath,
		Getenv:    b.getenv,
	})
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if !expected[resp.StatusCode] {
		return resp.StatusCode, respBytes, &BrokerError{Status: resp.StatusCode, Message: fmt.Sprintf("broker HTTP %d", resp.StatusCode)}
	}
	return resp.StatusCode, respBytes, nil
}

func (b *HTTPRuntimeBroker) RedeemOpenClawWS(ctx context.Context, ticketID, purpose string) (RedeemOutcome, error) {
	if purpose == "" {
		purpose = "openclaw-ws"
	}
	status, raw, err := b.post(ctx, "/internal/openclaw/ws/redeem", map[string]any{
		"ticketId": ticketID,
		"purpose":  purpose,
	}, map[int]bool{200: true, 401: true, 403: true, 404: true, 502: true})
	if err != nil {
		return RedeemOutcome{}, err
	}
	if status == 502 {
		var errBody struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &errBody)
		reason := errBody.Error
		if reason == "" {
			reason = "gateway-url-unresolved"
		}
		return RedeemOutcome{Kind: "revision-unavailable", Reason: reason}, nil
	}
	if status != 200 {
		return RedeemOutcome{Kind: "unauthorized"}, nil
	}
	var out RedeemedOpenClawWS
	if err := json.Unmarshal(raw, &out); err != nil || out.UID == "" || out.GatewayID != b.gatewayID || out.GatewayURL == "" || out.ExpectedAgentID == "" {
		return RedeemOutcome{}, &BrokerError{Status: 502, Message: "malformed redeem response"}
	}
	if !out.validScopes(purpose) {
		return RedeemOutcome{}, &BrokerError{Status: 502, Message: "malformed redeem scope"}
	}
	return RedeemOutcome{Kind: "redeemed", Redeemed: &out}, nil
}

func (b *HTTPRuntimeBroker) GetUserGatewayID(ctx context.Context, uid string) (string, bool, error) {
	status, raw, err := b.post(ctx, "/internal/openclaw/users/gateway-id", map[string]any{"uid": uid}, map[int]bool{200: true, 404: true})
	if err != nil {
		return "", false, err
	}
	if status == 404 {
		return "", false, nil
	}
	var res struct {
		GatewayID string `json:"gatewayId"`
	}
	if json.Unmarshal(raw, &res) != nil || res.GatewayID == "" {
		return "", false, nil
	}
	return res.GatewayID, true, nil
}

func (b *HTTPRuntimeBroker) ResolveOctogeeUIDByMMUser(ctx context.Context, mmUserID string) (string, bool, error) {
	status, raw, err := b.post(ctx, "/internal/openclaw/activity/user-by-mm", map[string]any{"mmUserId": mmUserID}, map[int]bool{200: true, 404: true})
	if err != nil {
		return "", false, err
	}
	if status == 404 {
		return "", false, nil
	}
	var res struct {
		UID string `json:"uid"`
	}
	if json.Unmarshal(raw, &res) != nil || strings.TrimSpace(res.UID) == "" {
		return "", false, &BrokerError{Status: http.StatusBadGateway, Message: "malformed user lookup response"}
	}
	return res.UID, true, nil
}

func (b *HTTPRuntimeBroker) GetActivityConversation(ctx context.Context, uid, channelID, threadRootPostID string) (*ActivityConversation, error) {
	body := map[string]any{"uid": uid, "channelId": channelID}
	if threadRootPostID != "" {
		body["threadRootPostId"] = threadRootPostID
	}
	status, raw, err := b.post(ctx, "/internal/openclaw/activity/conversation-access", body, map[int]bool{200: true, 403: true, 404: true})
	if err != nil || status != 200 {
		return nil, err
	}
	var conv ActivityConversation
	if err := json.Unmarshal(raw, &conv); err != nil || conv.GatewayID != b.gatewayID || !conv.valid() || conv.ChannelID != channelID || conv.ThreadRootPostID != threadRootPostID {
		return nil, &BrokerError{Status: 502, Message: "malformed activity conversation"}
	}
	return &conv, nil
}

type InteractionProxyConfig struct {
	GatewayID        string
	RouterPublicKey  string
	TargetOrigin     string
	UpstreamTimeout  time.Duration
	MaxResponseBytes int
	Now              func() time.Time
	Client           *http.Client
	Log              func(msg string, fields logging.Fields)
}

var hopHeaders = map[string]bool{
	"connection": true, "keep-alive": true, "proxy-authenticate": true,
	"proxy-authorization": true, "te": true, "trailer": true,
	"transfer-encoding": true, "upgrade": true,
}

func NewMattermostInteractionHandler(cfg InteractionProxyConfig) (http.HandlerFunc, error) {
	if _, ok := auth.ParseEd25519PublicKeyPEM(cfg.RouterPublicKey); !ok {
		return nil, errors.New("AGENT_CONTROL_ROUTER_PUBLIC_KEY must be an Ed25519 public key")
	}
	origin := cfg.TargetOrigin
	if origin == "" {
		origin = "http://127.0.0.1:18789"
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.User != nil || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("invalid Mattermost interaction targetOrigin")
	}
	if cfg.UpstreamTimeout <= 0 {
		cfg.UpstreamTimeout = 10 * time.Second
	}
	if cfg.MaxResponseBytes <= 0 {
		cfg.MaxResponseBytes = 64 * 1024
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: cfg.UpstreamTimeout}
	}
	if cfg.Log == nil {
		cfg.Log = func(string, logging.Fields) {}
	}
	targetBase := strings.TrimRight(origin, "/")

	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			auth.WriteJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
		m := mmInteractionPathRe.FindStringSubmatch(r.URL.Path)
		if len(m) != 2 {
			auth.WriteJSONError(w, http.StatusNotFound, "not_found")
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 64*1024+1))
		if err != nil {
			auth.WriteJSONError(w, http.StatusBadRequest, "invalid_body")
			return
		}
		if len(body) > 64*1024 {
			auth.WriteJSONError(w, http.StatusRequestEntityTooLarge, "body_too_large")
			return
		}
		proof := auth.AgentControlRouterProof{
			GatewayID: r.Header.Get("x-octogee-agent-control-gateway"),
			Timestamp: r.Header.Get("x-octogee-agent-control-timestamp"),
			Signature: r.Header.Get("x-octogee-agent-control-signature"),
		}
		if proof.GatewayID != cfg.GatewayID || !auth.VerifyAgentControlRouterRequest(body, proof, cfg.RouterPublicKey, cfg.Now().UnixMilli()) {
			auth.WriteJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		reqCtx, cancel := context.WithTimeout(r.Context(), cfg.UpstreamTimeout)
		defer cancel()
		upReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, targetBase+"/mattermost/interactions/"+m[1], bytes.NewReader(body))
		if err != nil {
			auth.WriteJSONError(w, http.StatusBadGateway, "openclaw_unavailable")
			return
		}
		ct := r.Header.Get("Content-Type")
		if ct == "" {
			ct = "application/json"
		}
		upReq.Header.Set("Content-Type", ct)
		upResp, err := cfg.Client.Do(upReq)
		if err != nil {
			cfg.Log("[mattermost-interaction-proxy] OpenClaw request failed", logging.Fields{"accountId": m[1], "error": err.Error()})
			auth.WriteJSONError(w, http.StatusBadGateway, "openclaw_unavailable")
			return
		}
		defer upResp.Body.Close()
		upBody, err := io.ReadAll(io.LimitReader(upResp.Body, int64(cfg.MaxResponseBytes)+1))
		if err != nil || len(upBody) > cfg.MaxResponseBytes {
			auth.WriteJSONError(w, http.StatusBadGateway, "openclaw_unavailable")
			return
		}
		for k, vals := range upResp.Header {
			low := strings.ToLower(k)
			if low == "content-length" || hopHeaders[low] {
				continue
			}
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(upResp.StatusCode)
		_, _ = w.Write(upBody)
	}, nil
}

type ProxyConfig struct {
	GatewayID               string
	MMInternalURL           string
	OpenClawGatewayURL      string
	RuntimeBroker           RuntimeBroker
	UpgradeGate             *rollroster.UpgradeGate
	MMResolver              func(ctx context.Context, mmToken string) (string, error)
	OpenMMUpstream          func(ctx context.Context, url string) (*ws.Conn, error)
	OpenOCUpstream          func(ctx context.Context, gatewayID string) (*ws.Conn, bool, error)
	MMRegistry              *MMWSRegistry
	WSTracker               *ws.ConnTracker
	Metrics                 *metrics.EdgeMetrics
	Logger                  *logging.Logger
	InteractionHandler      http.HandlerFunc
	TurnRegistry            *turncap.Registry
	GatewayWatchInterval    time.Duration
	ActivityRecheckInterval time.Duration
	OnWSOpen                func(pathname string, conn *ws.Conn)
	Getenv                  func(string) string
}

type ChatProxy struct {
	activityRuns  activityCache
	cfg           ProxyConfig
	bridgeLog     logging.BridgeLog
	mmCache       *MMUserIDCache
	uidCacheMu    sync.Mutex
	uidByMMUserID map[string]string
	wsOpenMu      sync.RWMutex
	onWSOpen      func(pathname string, conn *ws.Conn)
}

func NewChatProxy(cfg ProxyConfig) *ChatProxy {
	getenv := cfg.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	cfg.Getenv = getenv
	if cfg.Logger == nil {
		cfg.Logger = logging.NewServiceLogger("gateway-edge")
	}
	if cfg.MMRegistry == nil {
		cfg.MMRegistry = NewMMWSRegistry()
	}
	if cfg.GatewayWatchInterval <= 0 {
		cfg.GatewayWatchInterval = 30 * time.Second
	}
	if cfg.ActivityRecheckInterval <= 0 {
		cfg.ActivityRecheckInterval = 30 * time.Second
	}
	var mmCache *MMUserIDCache
	if cfg.MMResolver == nil && cfg.MMInternalURL != "" {
		mmCache = NewMMUserIDCache(cfg.MMInternalURL, nil)
		cfg.MMResolver = mmCache.ResolveMMUserID
	}
	if cfg.OpenMMUpstream == nil {
		cfg.OpenMMUpstream = func(ctx context.Context, wsURL string) (*ws.Conn, error) {
			c, _, err := ws.Dial(ctx, wsURL, ws.DialOptions{HandshakeTimeout: 10 * time.Second})
			return c, err
		}
	}
	return &ChatProxy{
		cfg:           cfg,
		bridgeLog:     logging.NewBridgeLog(cfg.Logger),
		mmCache:       mmCache,
		uidByMMUserID: make(map[string]string),
		onWSOpen:      cfg.OnWSOpen,
	}
}

func (p *ChatProxy) SetOnWSOpen(fn func(pathname string, conn *ws.Conn)) {
	p.wsOpenMu.Lock()
	p.onWSOpen = fn
	p.wsOpenMu.Unlock()
}

func (p *ChatProxy) notifyWSOpen(pathname string, conn *ws.Conn) {
	p.wsOpenMu.RLock()
	fn := p.onWSOpen
	p.wsOpenMu.RUnlock()
	if fn != nil {
		fn(pathname, conn)
	}
}

func (p *ChatProxy) FlushCaches() {
	if p == nil {
		return
	}
	if p.mmCache != nil {
		p.mmCache.Flush()
	}
	p.uidCacheMu.Lock()
	clear(p.uidByMMUserID)
	p.uidCacheMu.Unlock()
}

func (p *ChatProxy) RuntimeBroker() RuntimeBroker {
	return p.cfg.RuntimeBroker
}

func (p *ChatProxy) SetWSTracker(tracker *ws.ConnTracker) {
	p.cfg.WSTracker = tracker
}

func (p *ChatProxy) HandleHTTP(w http.ResponseWriter, r *http.Request) bool {
	origPath := r.URL.Path
	stripped := StripGatewayPrefix(origPath)
	if !OwnsHTTPPath(stripped, origPath) {
		return false
	}
	if origPath == FinalReplyIntakePath || origPath == DirectActivityTargetPath || origPath == ActivityIntakePath || origPath == NativeTurnPath {
		p.handleNative(w, r)
		return true
	}
	if origPath == VoiceMigrationPath || origPath == VoiceEventRelayPath {
		auth.WriteJSONError(w, http.StatusServiceUnavailable, "service_unavailable")
		return true
	}
	if stripped == "/healthz" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
		return true
	}
	if mmInteractionPathRe.MatchString(stripped) {
		ApplyGatewayPrefixStrip(r)
		if p.cfg.InteractionHandler == nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"service_unavailable","reason":"interaction proxy not initialized"}`))
			return true
		}
		p.cfg.InteractionHandler(w, r)
		return true
	}
	return false
}

func (p *ChatProxy) mmRosterVerdict(ctx context.Context, mmUserID string) (rollroster.Verdict, error) {
	if p.cfg.UpgradeGate == nil {
		return rollroster.Verdict{Allow: true}, nil
	}
	return rollroster.MMRosterVerdictFor(ctx, p.cfg.UpgradeGate, mmUserID, func(ctx context.Context, id string) (string, bool, error) {
		p.uidCacheMu.Lock()
		cached, ok := p.uidByMMUserID[id]
		p.uidCacheMu.Unlock()
		if ok {
			return cached, true, nil
		}
		if p.cfg.RuntimeBroker == nil {
			return "", false, errors.New("runtime broker unavailable")
		}
		uid, found, err := p.cfg.RuntimeBroker.ResolveOctogeeUIDByMMUser(ctx, id)
		if err != nil || !found {
			return "", false, err
		}
		p.uidCacheMu.Lock()
		p.uidByMMUserID[id] = uid
		p.uidCacheMu.Unlock()
		return uid, true, nil
	})
}

func (p *ChatProxy) HandleWSUpgrade(w http.ResponseWriter, r *http.Request) bool {
	if p.cfg.UpgradeGate != nil && p.cfg.UpgradeGate.GuardUpgradeRequest(w, r) {
		return true
	}
	urlPath := ApplyGatewayPrefixStrip(r)
	if urlPath == "/api/v4/websocket" {
		origin := r.Header.Get("Origin")
		logOrigin := origin
		if logOrigin == "" {
			logOrigin = "(none)"
		}
		if !auth.IsAllowedWSOrigin(origin, origin != "", p.cfg.Getenv) {
			p.cfg.Logger.Warn("[mm-proxy/ws] rejected origin=" + logOrigin)
			http.Error(w, "Forbidden", http.StatusForbidden)
			return true
		}
		browser, err := ws.Accept(w, r, ws.AcceptOptions{})
		if err != nil {
			p.cfg.Logger.Warn(fmt.Sprintf("[mm-proxy/ws] upgrade failed origin=%s: %v", logOrigin, err))
			if errors.Is(err, ws.ErrInvalidUpgrade) {
				http.Error(w, "Bad Request", http.StatusBadRequest)
			}
			return true
		}
		if p.cfg.WSTracker != nil {
			p.cfg.WSTracker.Track(browser)
		}
		p.notifyWSOpen(urlPath, browser)
		p.cfg.Logger.Info("[mm-proxy/ws] upgrade accepted origin=" + logOrigin)
		mmWSURL := strings.Replace(strings.TrimRight(p.cfg.MMInternalURL, "/"), "http", "ws", 1) + "/api/v4/websocket"
		var rosterVerdictFn func(context.Context, string) (rollroster.Verdict, error)
		if p.cfg.UpgradeGate != nil {
			rosterVerdictFn = p.mmRosterVerdict
		}
		go AttachMMWSBridge(MMWSProxyDeps{
			MMInternalWSURL: mmWSURL,
			Log:             p.bridgeLog,
			ResolveMMUserID: p.cfg.MMResolver,
			OpenUpstream:    p.cfg.OpenMMUpstream,
			RosterVerdict:   rosterVerdictFn,
			Registry:        p.cfg.MMRegistry,
		}, browser)
		return true
	}
	if strings.HasPrefix(urlPath, "/api/openclaw/ws/") {
		p.handleOpenClawWSUpgrade(w, r, urlPath)
		return true
	}
	return false
}

func (p *ChatProxy) incHandshake(outcome string) {
	if p.cfg.Metrics != nil {
		p.cfg.Metrics.OCWsHandshakesTotal.Inc(map[string]string{"outcome": outcome})
	}
}

func (p *ChatProxy) handleOpenClawWSUpgrade(w http.ResponseWriter, r *http.Request, urlPath string) {
	origin := r.Header.Get("Origin")
	if !auth.IsAllowedWSOrigin(origin, origin != "", p.cfg.Getenv) {
		p.incHandshake("fail:origin-rejected")
		logOrigin := origin
		if logOrigin == "" {
			logOrigin = "(none)"
		}
		p.cfg.Logger.Warn("[proxy] OC WS: rejected origin=" + logOrigin)
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	m := ocWSPathRe.FindStringSubmatch(urlPath)
	if len(m) != 2 {
		p.cfg.Logger.Warn("[proxy] OC WS: no ticket")
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	ticket := m[1]
	if p.cfg.RuntimeBroker == nil {
		p.cfg.Logger.Error("[proxy] OC WS error: runtime broker unavailable")
		http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
		return
	}
	outcome, err := p.cfg.RuntimeBroker.RedeemOpenClawWS(r.Context(), ticket, "openclaw-ws")
	if err != nil {
		p.cfg.Logger.Error(fmt.Sprintf("[proxy] OC WS error: %v", err))
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	if outcome.Kind == "unauthorized" {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if outcome.Kind == "revision-unavailable" {
		p.cfg.Logger.Warn(fmt.Sprintf("[proxy] OC WS: revision unavailable (%s) — refusing with retryable 503", outcome.Reason))
		w.Header().Set("Retry-After", "2")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(rollroster.UnavailableBody(outcome.Reason))
		return
	}
	redeemed := outcome.Redeemed
	ownerUID := redeemed.UID
	if redeemed.ActivityConversation != nil && redeemed.ActivityConversation.OwnerUID != "" {
		ownerUID = redeemed.ActivityConversation.OwnerUID
	}
	if p.cfg.UpgradeGate != nil {
		v := p.cfg.UpgradeGate.CheckUID(ownerUID)
		if !v.Allow {
			p.cfg.UpgradeGate.Refuse(w, v)
			return
		}
	}
	if p.cfg.GatewayID == "" || p.cfg.GatewayID != redeemed.GatewayID {
		p.cfg.Logger.Error("[proxy] OC WS: redeemed gateway does not match the local gateway")
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	var upstream *ws.Conn
	var recovered bool
	if p.cfg.OpenOCUpstream != nil {
		upstream, recovered, err = p.cfg.OpenOCUpstream(r.Context(), redeemed.GatewayID)
	} else {
		id, idErr := openclawrpc.DefaultDeviceIdentity()
		if idErr != nil {
			p.cfg.Logger.Error(fmt.Sprintf("[proxy] OC WS error: %v", idErr))
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
		gwURL := p.cfg.OpenClawGatewayURL
		if gwURL == "" {
			gwURL = "http://127.0.0.1:18789"
		}
		upstream, err = openclawrpc.OpenAuthenticatedUpstream(r.Context(), openclawrpc.AuthenticatedUpstreamOptions{
			GatewayID:       redeemed.GatewayID,
			URL:             gwURL,
			Identity:        id,
			ServiceClientIP: openclawrpc.PodClientAddress(),
			Getenv:          p.cfg.Getenv,
		})
	}
	if err != nil {
		p.incHandshake("fail:upstream")
		p.cfg.Logger.Warn(fmt.Sprintf("[proxy] OC WS: upstream handshake failed — %v", err))
		http.Error(w, "Bad Gateway", http.StatusBadGateway)
		return
	}
	p.incHandshake("ok")
	if recovered && p.cfg.Metrics != nil {
		p.cfg.Metrics.OCWsRotationRecovered.Inc(nil)
	}

	browser, err := ws.Accept(w, r, ws.AcceptOptions{})
	if err != nil {
		upstream.Terminate()
		p.cfg.Logger.Warn(fmt.Sprintf("[proxy] OC WS: upgrade failed: %v", err))
		if errors.Is(err, ws.ErrInvalidUpgrade) {
			http.Error(w, "Bad Request", http.StatusBadRequest)
		}
		return
	}
	if p.cfg.WSTracker != nil {
		p.cfg.WSTracker.Track(browser)
	}
	p.notifyWSOpen(urlPath, browser)

	if p.cfg.Metrics != nil {
		p.cfg.Metrics.OCWsConnectionsActive.Inc(nil)
	}
	gateState := NewGateState(redeemed.ExpectedAgentID, redeemed.ActivityConversation != nil)
	filterCtx := FilterContext{ExpectedAgentID: redeemed.ExpectedAgentID}
	if redeemed.ActivityConversation != nil {
		filterCtx.SessionKey = redeemed.ActivityConversation.SessionKey
	}

	go p.bridgeOpenClawWS(browser, upstream, redeemed, ownerUID, gateState, filterCtx)
}

const frameDropLogWindow = time.Minute

func drainFilteredCounts(counts map[string]int) string {
	reasons := make([]string, 0, len(counts))
	for reason := range counts {
		reasons = append(reasons, reason)
	}
	sort.Strings(reasons)
	parts := make([]string, 0, len(reasons))
	for _, reason := range reasons {
		parts = append(parts, fmt.Sprintf("%s=%d", reason, counts[reason]))
		delete(counts, reason)
	}
	return strings.Join(parts, ",")
}

func (p *ChatProxy) bridgeOpenClawWS(
	browser, upstream *ws.Conn,
	redeemed *RedeemedOpenClawWS,
	ownerUID string,
	gateState *GateState,
	filterCtx FilterContext,
) {
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		if p.cfg.Metrics != nil {
			p.cfg.Metrics.OCWsConnectionsActive.Dec(nil)
		}
		_ = browser.Close()
		_ = upstream.Close()
	}()

	go func() {
		ticker := time.NewTicker(p.cfg.GatewayWatchInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				gwID, found, err := p.cfg.RuntimeBroker.GetUserGatewayID(ctx, ownerUID)
				if err != nil {
					var be *BrokerError
					if errors.As(err, &be) && be.Status == 403 {
						p.cfg.Logger.Info(fmt.Sprintf("[proxy] OC WS: gatewayId changed for uid=%s: %s → not-assigned-here; forcing reconnect", redeemed.UID, redeemed.GatewayID))
						_ = browser.WriteClose(ws.CloseGoingAway, "gatewayId-changed")
						cancel()
						return
					}
					continue
				}
				if found && gwID != "" && gwID != redeemed.GatewayID {
					p.cfg.Logger.Info(fmt.Sprintf("[proxy] OC WS: gatewayId changed for uid=%s: %s → %s; forcing reconnect", redeemed.UID, redeemed.GatewayID, gwID))
					_ = browser.WriteClose(ws.CloseGoingAway, "gatewayId-changed")
					cancel()
					return
				}
			}
		}
	}()

	var activity *activityRPC
	if redeemed.ActivityConversation != nil {
		activity = newActivityRPC(upstream)
		go p.watchActivityConversation(ctx, cancel, browser, activity, redeemed.UID, *redeemed.ActivityConversation)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		defer cancel()
		var lastInboundDropLog time.Time
		for {
			op, data, err := browser.ReadMessage()
			if err != nil {
				return
			}
			isBin := op == ws.OpcodeBinary
			dec := gateState.EvaluateInbound(data, isBin)
			if p.cfg.Metrics != nil {
				d := "drop"
				if dec.Accept {
					d = "accept"
				}
				p.cfg.Metrics.OCWsInboundGateTotal.Inc(map[string]string{"decision": d, "reason": dec.Reason})
			}
			if !dec.Accept {
				if now := time.Now(); now.Sub(lastInboundDropLog) >= frameDropLogWindow {
					lastInboundDropLog = now
					p.cfg.Logger.Warn(fmt.Sprintf("[proxy] OC WS: dropped inbound frame uid=%s reason=%s", redeemed.UID, dec.Reason))
				}
				continue
			}
			if err := upstream.WriteMessage(op, data); err != nil {
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		defer cancel()
		var lastFilteredLog time.Time
		filtered := map[string]int{}
		logFiltered := func() {
			if len(filtered) > 0 {
				p.cfg.Logger.Debug(fmt.Sprintf("[proxy] OC WS fan-out filtered frames uid=%s window=%dms counts=%s (correct per-user routing, not lost messages)", redeemed.UID, frameDropLogWindow.Milliseconds(), drainFilteredCounts(filtered)))
			}
		}
		defer logFiltered()
		for {
			op, data, err := upstream.ReadMessage()
			if err != nil {
				return
			}
			if op == ws.OpcodeBinary {
				if redeemed.ActivityConversation != nil {
					continue
				}
				if err := browser.WriteBinary(data); err != nil {
					return
				}
				continue
			}
			if activity != nil && activity.deliver(data) {
				continue
			}
			text := string(data)
			dec := ShouldForwardFrame(text, filterCtx)
			if p.cfg.Metrics != nil {
				d := "drop"
				if dec.Forward {
					d = "forward"
				}
				p.cfg.Metrics.OCWsFrameFilterTotal.Inc(map[string]string{"decision": d, "reason": dec.Reason})
			}
			if !dec.Forward {
				filtered[dec.Reason]++
				now := time.Now()
				if lastFilteredLog.IsZero() {
					lastFilteredLog = now
				} else if now.Sub(lastFilteredLog) >= frameDropLogWindow {
					lastFilteredLog = now
					logFiltered()
				}
				continue
			}
			gateState.ObserveOutbound(text)
			out := text
			if redeemed.ActivityConversation != nil {
				out = SanitizeActivityFrame(text)
			}
			if err := browser.WriteText(out); err != nil {
				return
			}
		}
	}()
	wg.Wait()
}

func RedactWSPath(p string) string {
	return redactPathSegRe.ReplaceAllString(p, "<redacted>")
}

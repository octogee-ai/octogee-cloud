package voice

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/jstext"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

const (
	VoiceEventRelayPath       = "/internal/openclaw/voice/v1/events"
	VoiceMigrationPath        = "/internal/openclaw/voice/v1/migration"
	defaultReadyTTL           = 30 * time.Second
	defaultDrainGrace         = 20 * time.Second
	holdTakeoverAfter         = 120 * time.Second
	maxRelayEventBytes        = 64 * 1024
	maxMigrationBodyBytes     = 1024
	voiceRelayTTSTimeout      = 30 * time.Second
	voiceSTTConnectTimeout    = 10 * time.Second
	voiceArchiveEntriesMax    = 128
	voiceArchiveEntryTextMax  = 2000
	voiceArchiveTextMax       = 12000
	voiceArchiveTranscriptMax = 256
	voiceTurnTextMax          = 8000
	defaultSATokenPath        = "/var/run/secrets/octogee-api/token"
)

var (
	voiceGrantRe        = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	voiceSlugRe         = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)
	voiceMattermostIDRe = regexp.MustCompile(`^[a-z0-9]{26}$`)
	voiceTranscriptIDRe = regexp.MustCompile(`^[A-Za-z0-9:_-]+$`)
	voiceTurnIDRe       = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

func isLoopbackRemote(remoteAddr string) bool {
	if remoteAddr == "" {
		return false
	}
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	host = strings.TrimPrefix(host, "::ffff:")
	return host == "127.0.0.1" || host == "::1" || host == "localhost"
}

func bearerTokenValid(authHeader, expected string) bool {
	if expected == "" || !strings.HasPrefix(authHeader, "Bearer ") {
		return false
	}
	got := authHeader[len("Bearer "):]
	return subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1
}

type VoiceEventRelay struct {
	gatewayToken string
	readyTTL     time.Duration
	now          func() time.Time
	log          func(msg string, fields map[string]any)
	mu           sync.RWMutex
	listeners    map[string]map[*eventSub]bool
	lastSeen     map[string]time.Time
}

type eventSub struct {
	fn func(BrainEvent)
}

func NewVoiceEventRelay(gatewayToken string, readyTTL time.Duration, now func() time.Time, log func(string, map[string]any)) (*VoiceEventRelay, error) {
	tok := strings.TrimSpace(gatewayToken)
	if tok == "" {
		return nil, errors.New("voice relay gateway token is required")
	}
	if readyTTL <= 0 {
		readyTTL = defaultReadyTTL
	}
	if now == nil {
		now = time.Now
	}
	if log == nil {
		log = func(string, map[string]any) {}
	}
	return &VoiceEventRelay{
		gatewayToken: tok,
		readyTTL:     readyTTL,
		now:          now,
		log:          log,
		listeners:    make(map[string]map[*eventSub]bool),
		lastSeen:     make(map[string]time.Time),
	}, nil
}

type relaySource struct {
	relay   *VoiceEventRelay
	agentID string
}

func (s *relaySource) Subscribe(listener func(BrainEvent)) func() {
	sub := &eventSub{fn: listener}
	s.relay.mu.Lock()
	m := s.relay.listeners[s.agentID]
	if m == nil {
		m = make(map[*eventSub]bool)
		s.relay.listeners[s.agentID] = m
	}
	m[sub] = true
	s.relay.mu.Unlock()
	return func() {
		s.relay.mu.Lock()
		if subs := s.relay.listeners[s.agentID]; subs != nil {
			delete(subs, sub)
			if len(subs) == 0 {
				delete(s.relay.listeners, s.agentID)
			}
		}
		s.relay.mu.Unlock()
	}
}

func (r *VoiceEventRelay) Source(agentID string) AgentEventSource {
	return &relaySource{relay: r, agentID: agentID}
}

func (r *VoiceEventRelay) Publish(agentID string, ev BrainEvent) {
	r.mu.Lock()
	r.lastSeen[agentID] = r.now()
	subsMap := r.listeners[agentID]
	subs := make([]*eventSub, 0, len(subsMap))
	for sub := range subsMap {
		subs = append(subs, sub)
	}
	r.mu.Unlock()

	for _, sub := range subs {
		sub.fn(ev)
	}
}

func (r *VoiceEventRelay) Readiness(agentID string) bool {
	r.mu.RLock()
	ts, ok := r.lastSeen[agentID]
	r.mu.RUnlock()
	return ok && r.now().Sub(ts) <= r.readyTTL
}

func nonBlankString(v any) (string, bool) {
	s, ok := v.(string)
	return s, ok && len(s) > 0 && strings.TrimSpace(s) == s
}

func finiteNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case json.Number:
		f, err := n.Float64()
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	case float64:
		return n, !math.IsNaN(n) && !math.IsInf(n, 0)
	default:
		return 0, false
	}
}

func parseBrainEvent(raw map[string]any) (*BrainEvent, bool) {
	kind, _ := raw["kind"].(string)
	ts, tok := finiteNumber(raw["ts"])
	if !tok || kind == "" {
		return nil, false
	}
	if kind == "inbound" {
		mid, mok := nonBlankString(raw["messageId"])
		sk, sok := nonBlankString(raw["sessionKey"])
		if !mok || !sok {
			return nil, false
		}
		return &BrainEvent{Kind: "inbound", MessageID: mid, SessionKey: sk, TS: ts}, true
	}
	if kind != "agent" {
		return nil, false
	}
	runID, rok := nonBlankString(raw["runId"])
	stream, sok := nonBlankString(raw["stream"])
	data, dok := raw["data"].(map[string]any)
	if !rok || !sok || !dok || data == nil {
		return nil, false
	}
	var sk string
	if rawSK, has := raw["sessionKey"]; has && rawSK != nil {
		s, ok := nonBlankString(rawSK)
		if !ok {
			return nil, false
		}
		sk = s
	}
	return &BrainEvent{
		Kind:       "agent",
		RunID:      runID,
		Stream:     stream,
		TS:         ts,
		SessionKey: sk,
		Data:       data,
	}, true
}

func (r *VoiceEventRelay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		writeVoiceJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}
	if !isLoopbackRemote(req.RemoteAddr) || !bearerTokenValid(req.Header.Get("Authorization"), r.gatewayToken) {
		writeVoiceJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}
	rawBytes, err := io.ReadAll(io.LimitReader(req.Body, maxRelayEventBytes+1))
	if err != nil {
		writeVoiceJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "invalid_json"})
		return
	}
	if len(rawBytes) > maxRelayEventBytes {
		writeVoiceJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "body_too_large"})
		return
	}
	var body map[string]any
	dec := json.NewDecoder(bytes.NewReader(rawBytes))
	dec.UseNumber()
	if err := dec.Decode(&body); err != nil || body == nil {
		writeVoiceJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "invalid_json"})
		return
	}
	sv, sok := finiteNumber(body["schemaVersion"])
	agentID, aok := nonBlankString(body["agentId"])
	if !sok || sv != 1 || !aok {
		writeVoiceJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "invalid_event"})
		return
	}
	if body["kind"] == "ready" {
		if _, tok := finiteNumber(body["ts"]); !tok {
			writeVoiceJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "invalid_event"})
			return
		}
		r.mu.Lock()
		r.lastSeen[agentID] = r.now()
		listening := len(r.listeners[agentID]) > 0
		r.mu.Unlock()
		writeVoiceJSON(w, http.StatusAccepted, map[string]any{"accepted": true, "listening": listening})
		return
	}
	evMap, ok := body["event"].(map[string]any)
	if !ok {
		writeVoiceJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "invalid_event"})
		return
	}
	ev, ok := parseBrainEvent(evMap)
	if !ok {
		writeVoiceJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "invalid_event"})
		return
	}
	r.Publish(agentID, *ev)
	r.mu.RLock()
	listening := len(r.listeners[agentID]) > 0
	r.mu.RUnlock()
	writeVoiceJSON(w, http.StatusAccepted, map[string]any{"accepted": true, "listening": listening})
}

type migrationHold struct {
	operationID   string
	takeoverAfter time.Time
	timer         *time.Timer
}

type activeCallEntry struct {
	end func()
}

type VoiceMigrationRegistry struct {
	now   func() time.Time
	grace time.Duration
	mu    sync.Mutex
	calls map[string]map[*activeCallEntry]bool
	holds map[string]*migrationHold
}

func NewVoiceMigrationRegistry(grace time.Duration, now func() time.Time) *VoiceMigrationRegistry {
	if grace <= 0 {
		grace = defaultDrainGrace
	}
	if now == nil {
		now = time.Now
	}
	return &VoiceMigrationRegistry{
		now:   now,
		grace: grace,
		calls: make(map[string]map[*activeCallEntry]bool),
		holds: make(map[string]*migrationHold),
	}
}

func (m *VoiceMigrationRegistry) Begin(slug string, end func()) func() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.holds[slug] != nil {
		return nil
	}
	active := m.calls[slug]
	if active == nil {
		active = make(map[*activeCallEntry]bool)
		m.calls[slug] = active
	}
	entry := &activeCallEntry{end: end}
	active[entry] = true
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if cur := m.calls[slug]; cur != nil {
			delete(cur, entry)
			if len(cur) == 0 {
				delete(m.calls, slug)
			}
		}
	}
}

func (m *VoiceMigrationRegistry) Hold(slug, operationID string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur := m.holds[slug]
	now := m.now()
	if cur != nil && cur.operationID != operationID && cur.takeoverAfter.After(now) {
		return 0, errors.New("voice admission held by another migration")
	}
	var timer *time.Timer
	if cur != nil {
		timer = cur.timer
	} else {
		timer = time.AfterFunc(m.grace, func() {
			m.mu.Lock()
			callMap := m.calls[slug]
			ends := make([]func(), 0, len(callMap))
			for entry := range callMap {
				if entry.end != nil {
					ends = append(ends, entry.end)
				}
			}
			m.mu.Unlock()
			for _, fn := range ends {
				fn()
			}
		})
	}
	m.holds[slug] = &migrationHold{
		operationID:   operationID,
		takeoverAfter: now.Add(holdTakeoverAfter),
		timer:         timer,
	}
	return len(m.calls[slug]), nil
}

func (m *VoiceMigrationRegistry) Resume(slug, operationID string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur := m.holds[slug]
	if cur != nil && cur.operationID != operationID && cur.takeoverAfter.After(m.now()) {
		return 0, errors.New("voice admission held by another migration")
	}
	if cur != nil && cur.timer != nil {
		cur.timer.Stop()
	}
	delete(m.holds, slug)
	return len(m.calls[slug]), nil
}

func NewVoiceMigrationHandler(gatewayToken string, registry *VoiceMigrationRegistry) (http.Handler, error) {
	tok := strings.TrimSpace(gatewayToken)
	if tok == "" {
		return nil, errors.New("voice migration gateway token is required")
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackRemote(r.RemoteAddr) || !bearerTokenValid(r.Header.Get("Authorization"), tok) {
			writeVoiceJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}
		if r.Method != http.MethodPost {
			writeVoiceJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
			return
		}
		rawBytes, err := io.ReadAll(io.LimitReader(r.Body, maxMigrationBodyBytes+1))
		if err != nil {
			writeVoiceJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "invalid_json"})
			return
		}
		if len(rawBytes) > maxMigrationBodyBytes {
			writeVoiceJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "body_too_large"})
			return
		}
		var body struct {
			Slug        string `json:"slug"`
			OperationID string `json:"operationId"`
			Phase       string `json:"phase"`
		}
		if err := json.Unmarshal(rawBytes, &body); err != nil {
			writeVoiceJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "invalid_json"})
			return
		}
		if !voiceSlugRe.MatchString(body.Slug) || body.OperationID == "" || len(body.OperationID) > 256 || (body.Phase != "hold" && body.Phase != "resume") {
			writeVoiceJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "invalid_voice_migration"})
			return
		}
		var count int
		if body.Phase == "hold" {
			count, err = registry.Hold(body.Slug, body.OperationID)
		} else {
			count, err = registry.Resume(body.Slug, body.OperationID)
		}
		if err != nil {
			writeVoiceJSON(w, http.StatusConflict, map[string]any{"error": "voice_migration_owner_changed"})
			return
		}
		writeVoiceJSON(w, http.StatusOK, map[string]any{"activeCalls": count})
	}), nil
}

func writeVoiceJSON(w http.ResponseWriter, status int, payload map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

type SttStreamEvents struct {
	OnReady   func()
	OnPartial func(text string)
	OnFinal   func(text string)
	OnError   func(err error)
}

type SttStream interface {
	SendAudio(pcm16le16k []byte)
	End()
	Abort()
}

type TTSRequest struct {
	Text     string
	Voice    string
	Speed    *float64
	HasSpeed bool
}

type VoiceRelayClient interface {
	OpenSTT(events SttStreamEvents) SttStream
	TTS(ctx context.Context, req TTSRequest, onChunk func([]byte) error) error
}

type RelayStatus struct {
	Configured   bool              `json:"configured"`
	NativeOpenAI bool              `json:"nativeOpenAi"`
	Engines      *VoiceEngines     `json:"engines,omitempty"`
	Capabilities *TalkCapabilities `json:"capabilities,omitempty"`
}

type VoiceEngines struct {
	STT string `json:"stt"`
	TTS string `json:"tts"`
}

type TalkCapabilities struct {
	Speed            bool  `json:"speed"`
	Interrupt        *bool `json:"interrupt,omitempty"`
	BargeIn          *bool `json:"bargeIn,omitempty"`
	ContinuousOutput *bool `json:"continuousOutput,omitempty"`
}

func defaultTalkCapabilities() TalkCapabilities {
	return TalkCapabilities{Speed: true}
}

type HTTPBrokerRelayClient struct {
	BaseURL     string
	GatewayID   string
	TokenPath   string
	Getenv      func(string) string
	HTTPClient  *http.Client
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
}

func readVoiceSAToken(tokenPath string, getenv func(string) string) string {
	p := strings.TrimSpace(tokenPath)
	if p == "" && getenv != nil {
		p = strings.TrimSpace(getenv("OCTOGEE_API_SA_TOKEN_PATH"))
	}
	if p == "" {
		p = defaultSATokenPath
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (c *HTTPBrokerRelayClient) OpenSTT(events SttStreamEvents) SttStream {
	s := &httpSTTStream{
		client: c,
		events: events,
		ctx:    nil,
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.ctx = ctx
	s.cancel = cancel
	go s.run()
	return s
}

type httpSTTStream struct {
	client   *HTTPBrokerRelayClient
	events   SttStreamEvents
	ctx      context.Context
	cancel   context.CancelFunc
	mu       sync.Mutex
	conn     *ws.Conn
	finished bool
	ending   bool
	queued   [][]byte
	qBytes   int
}

func (s *httpSTTStream) fail(err error) {
	s.mu.Lock()
	if s.finished {
		s.mu.Unlock()
		return
	}
	s.finished = true
	conn := s.conn
	s.mu.Unlock()
	if s.events.OnError != nil {
		s.events.OnError(err)
	}
	if conn != nil {
		_ = conn.Close()
	}
	s.cancel()
}

func (s *httpSTTStream) run() {
	base := strings.TrimRight(s.client.BaseURL, "/")
	wsBase := strings.Replace(base, "https://", "wss://", 1)
	wsBase = strings.Replace(wsBase, "http://", "ws://", 1)
	targetURL := fmt.Sprintf("%s/internal/voice/stt?gatewayId=%s", wsBase, url.QueryEscape(s.client.GatewayID))
	hdr := make(http.Header)
	if tok := readVoiceSAToken(s.client.TokenPath, s.client.Getenv); tok != "" {
		hdr.Set(auth.GatewayK8sSATokenHeader, tok)
	}
	dialCtx, dialCancel := context.WithTimeout(s.ctx, voiceSTTConnectTimeout)
	conn, _, err := ws.Dial(dialCtx, targetURL, ws.DialOptions{
		Headers:          hdr,
		HandshakeTimeout: voiceSTTConnectTimeout,
		DialContext:      s.client.DialContext,
	})
	dialCancel()
	if err != nil {
		s.fail(err)
		return
	}

	s.mu.Lock()
	if s.finished {
		s.mu.Unlock()
		_ = conn.Close()
		return
	}
	s.conn = conn
	queued := s.queued
	s.queued = nil
	s.qBytes = 0
	ending := s.ending
	s.mu.Unlock()

	for _, chunk := range queued {
		if err := conn.WriteBinary(chunk); err != nil {
			s.fail(err)
			return
		}
	}
	if ending {
		_ = conn.WriteText(`{"type":"end"}`)
	}

	for {
		op, data, err := conn.ReadMessage()
		if err != nil {
			s.fail(errors.New("voice relay STT closed before a final transcript"))
			return
		}
		if op != ws.OpcodeText {
			continue
		}
		var msg struct {
			Type    string `json:"type"`
			Text    string `json:"text"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		switch msg.Type {
		case "ready":
			if s.events.OnReady != nil {
				s.events.OnReady()
			}
		case "partial":
			if s.events.OnPartial != nil {
				s.events.OnPartial(msg.Text)
			}
		case "final":
			s.mu.Lock()
			s.finished = true
			s.mu.Unlock()
			if s.events.OnFinal != nil {
				s.events.OnFinal(msg.Text)
			}
			_ = conn.Close()
			return
		case "error":
			m := msg.Message
			if m == "" {
				m = "voice relay STT error"
			}
			s.fail(errors.New(m))
			return
		}
	}
}

func (s *httpSTTStream) SendAudio(pcm []byte) {
	s.mu.Lock()
	if s.finished || s.ending {
		s.mu.Unlock()
		return
	}
	conn := s.conn
	if conn == nil {
		if s.qBytes+len(pcm) > 2*1024*1024 {
			s.mu.Unlock()
			s.fail(errors.New("voice relay STT queue overflow"))
			return
		}
		cp := append([]byte(nil), pcm...)
		s.queued = append(s.queued, cp)
		s.qBytes += len(cp)
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	_ = conn.WriteBinary(pcm)
}

func (s *httpSTTStream) End() {
	s.mu.Lock()
	if s.finished || s.ending {
		s.mu.Unlock()
		return
	}
	s.ending = true
	conn := s.conn
	s.mu.Unlock()
	if conn != nil {
		_ = conn.WriteText(`{"type":"end"}`)
	}
}

func (s *httpSTTStream) Abort() {
	s.mu.Lock()
	if s.finished {
		s.mu.Unlock()
		return
	}
	s.finished = true
	conn := s.conn
	s.mu.Unlock()
	if conn != nil {
		_ = conn.WriteText(`{"type":"abort"}`)
		_ = conn.Close()
	}
	s.cancel()
}

func (c *HTTPBrokerRelayClient) TTS(ctx context.Context, req TTSRequest, onChunk func([]byte) error) error {
	payload := map[string]any{
		"gatewayId": c.GatewayID,
		"text":      req.Text,
	}
	if req.Voice != "" {
		payload["voice"] = req.Voice
	}
	if req.HasSpeed && req.Speed != nil {
		payload["speed"] = *req.Speed
	}
	raw, _ := json.Marshal(payload)
	ctxT, cancel := context.WithTimeout(ctx, voiceRelayTTSTimeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctxT, http.MethodPost, strings.TrimRight(c.BaseURL, "/")+"/internal/voice/tts", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if tok := readVoiceSAToken(c.TokenPath, c.Getenv); tok != "" {
		httpReq.Header.Set(auth.GatewayK8sSATokenHeader, tok)
	}
	client := c.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: voiceRelayTTSTimeout}
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("voice relay TTS HTTP %d: %s", resp.StatusCode, string(detail))
	}
	buf := make([]byte, 16*1024)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if err := onChunk(buf[:n]); err != nil {
				return err
			}
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}

func ReadRelayStatus(ctx context.Context, baseURL, gatewayID, tokenPath string, getenv func(string) string, client *http.Client) (*RelayStatus, error) {
	targetURL := fmt.Sprintf("%s/internal/voice/status?gatewayId=%s", strings.TrimRight(baseURL, "/"), url.QueryEscape(gatewayID))
	ctxT, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctxT, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	if tok := readVoiceSAToken(tokenPath, getenv); tok != "" {
		req.Header.Set(auth.GatewayK8sSATokenHeader, tok)
	}
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("relay status returned %d", resp.StatusCode)
	}
	var st RelayStatus
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&st); err != nil {
		return nil, err
	}
	return &st, nil
}

type VoiceConversation struct {
	UID              string `json:"uid"`
	GatewayID        string `json:"gatewayId"`
	WorkspaceSlug    string `json:"workspaceSlug"`
	ChannelID        string `json:"channelId"`
	ThreadRootPostID string `json:"threadRootPostId"`
	AgentID          string `json:"agentId"`
	SessionKey       string `json:"sessionKey"`
	CallerMMUserID   string `json:"callerMmUserId"`
	NativeInterrupt  bool   `json:"nativeInterrupt"`
}

type VoiceGrantBinding struct {
	VoiceConversation
	SessionID string `json:"sessionId"`
	ExpiresAt int64  `json:"expiresAt"`
}

type VoiceTurnPost struct {
	PostID           string `json:"postId"`
	ChannelID        string `json:"channelId"`
	ThreadRootPostID string `json:"threadRootPostId"`
	UserID           string `json:"userId"`
}

type VoiceArchiveEntry struct {
	TranscriptID string `json:"transcriptId"`
	Role         string `json:"role"`
	Text         string `json:"text"`
}

type VoiceArchivePost struct {
	PostID           string `json:"postId"`
	ChannelID        string `json:"channelId"`
	ThreadRootPostID string `json:"threadRootPostId"`
}

type VoiceBrokerClient interface {
	ResolveConversation(ctx context.Context, uid, gatewayID, channelID, threadRootPostID, expectedAgentID string) (*VoiceConversation, error)
	BindGrant(ctx context.Context, voiceGrant, sessionID string) (*VoiceGrantBinding, error)
	EndGrant(ctx context.Context, voiceGrant, sessionID string) error
	PostTurn(ctx context.Context, voiceGrant, sessionID, turnID, text string) (*VoiceTurnPost, error)
	ArchiveCall(ctx context.Context, voiceGrant, sessionID string, entries []VoiceArchiveEntry, truncated bool) (*VoiceArchivePost, error)
}

type HTTPVoiceBrokerClient struct {
	BaseURL    string
	TokenPath  string
	Getenv     func(string) string
	HTTPClient *http.Client
}

func (c *HTTPVoiceBrokerClient) brokerBase() (string, error) {
	getenv := c.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	raw := strings.TrimSpace(c.BaseURL)
	if raw == "" {
		raw = strings.TrimSpace(getenv("OPENCLAW_RUNTIME_BROKER_URL"))
	}
	if raw == "" {
		return "", errors.New("Voice conversation broker is not configured")
	}
	base, err := auth.TrustedBrokerBaseURL(raw, getenv)
	if err != nil {
		return "", err
	}
	return base, nil
}

func (c *HTTPVoiceBrokerClient) post(ctx context.Context, path string, payload any, dst any) error {
	base, err := c.brokerBase()
	if err != nil {
		return err
	}
	raw, _ := json.Marshal(payload)
	hdr := make(http.Header)
	hdr.Set("Content-Type", "application/json")
	resp, err := auth.InternalFetch(ctx, http.MethodPost, base+path, hdr, raw, auth.InternalFetchOptions{
		TokenPath:             c.TokenPath,
		Client:                c.HTTPClient,
		RequireProjectedToken: true,
		Timeout:               5 * time.Second,
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Voice conversation unavailable (%d)", resp.StatusCode)
	}
	if dst != nil {
		return json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(dst)
	}
	return nil
}

func validateVoiceConversation(conv *VoiceConversation, uid, gatewayID, channelID, threadRootPostID, expectedAgentID string) error {
	if conv.UID != uid || conv.GatewayID != gatewayID || conv.ChannelID != channelID || !voiceSlugRe.MatchString(conv.WorkspaceSlug) ||
		!voiceMattermostIDRe.MatchString(threadRootPostID) || conv.ThreadRootPostID != threadRootPostID ||
		!voiceMattermostIDRe.MatchString(conv.CallerMMUserID) {
		return errors.New("Voice conversation broker returned an invalid context")
	}
	if expectedAgentID != "" && conv.AgentID != expectedAgentID {
		return errors.New("Voice conversation broker returned an invalid context")
	}
	if conv.SessionKey != fmt.Sprintf("agent:%s:mattermost:group:%s", conv.AgentID, channelID) &&
		conv.SessionKey != fmt.Sprintf("agent:%s:mattermost:channel:%s", conv.AgentID, channelID) {
		return errors.New("Voice conversation broker returned an invalid context")
	}
	return nil
}

func (c *HTTPVoiceBrokerClient) ResolveConversation(ctx context.Context, uid, gatewayID, channelID, threadRootPostID, expectedAgentID string) (*VoiceConversation, error) {
	if !voiceMattermostIDRe.MatchString(threadRootPostID) {
		return nil, errors.New("Voice conversation requires a selected thread")
	}
	var out VoiceConversation
	if err := c.post(ctx, "/internal/voice/conversation", map[string]string{
		"uid":              uid,
		"gatewayId":        gatewayID,
		"channelId":        channelID,
		"threadRootPostId": threadRootPostID,
	}, &out); err != nil {
		return nil, err
	}
	if err := validateVoiceConversation(&out, uid, gatewayID, channelID, threadRootPostID, expectedAgentID); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *HTTPVoiceBrokerClient) BindGrant(ctx context.Context, voiceGrant, sessionID string) (*VoiceGrantBinding, error) {
	if !voiceGrantRe.MatchString(voiceGrant) || sessionID == "" || len(sessionID) > 128 || strings.ContainsRune(sessionID, '/') {
		return nil, errors.New("Voice grant request is malformed")
	}
	var out VoiceGrantBinding
	if err := c.post(ctx, "/internal/voice/bind", map[string]string{
		"voiceGrant": voiceGrant,
		"sessionId":  sessionID,
	}, &out); err != nil {
		return nil, err
	}
	if out.SessionID != sessionID || out.ExpiresAt <= time.Now().UnixMilli() {
		return nil, errors.New("Voice grant broker returned an invalid binding")
	}
	if err := validateVoiceConversation(&out.VoiceConversation, out.UID, out.GatewayID, out.ChannelID, out.ThreadRootPostID, ""); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *HTTPVoiceBrokerClient) EndGrant(ctx context.Context, voiceGrant, sessionID string) error {
	if !voiceGrantRe.MatchString(voiceGrant) {
		return errors.New("Voice grant end request is malformed")
	}
	req := map[string]string{"voiceGrant": voiceGrant}
	if sessionID != "" {
		req["sessionId"] = sessionID
	}
	var res map[string]any
	if err := c.post(ctx, "/internal/voice/end", req, &res); err != nil {
		return err
	}
	if res["revoked"] != true {
		return errors.New("Voice grant broker did not confirm revocation")
	}
	return nil
}

func (c *HTTPVoiceBrokerClient) PostTurn(ctx context.Context, voiceGrant, sessionID, turnID, text string) (*VoiceTurnPost, error) {
	if !voiceGrantRe.MatchString(voiceGrant) || sessionID == "" || !voiceTurnIDRe.MatchString(turnID) || strings.TrimSpace(text) == "" || jstext.Length(text) > voiceTurnTextMax {
		return nil, errors.New("Voice turn request is malformed")
	}
	var out VoiceTurnPost
	if err := c.post(ctx, "/internal/voice/turn", map[string]string{
		"voiceGrant": voiceGrant,
		"sessionId":  sessionID,
		"turnId":     turnID,
		"text":       text,
	}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *HTTPVoiceBrokerClient) ArchiveCall(ctx context.Context, voiceGrant, sessionID string, entries []VoiceArchiveEntry, truncated bool) (*VoiceArchivePost, error) {
	if !voiceGrantRe.MatchString(voiceGrant) || sessionID == "" || len(entries) == 0 || len(entries) > voiceArchiveEntriesMax {
		return nil, errors.New("Voice archive request is malformed")
	}
	var out VoiceArchivePost
	if err := c.post(ctx, "/internal/voice/archive", map[string]any{
		"voiceGrant": voiceGrant,
		"sessionId":  sessionID,
		"entries":    entries,
		"truncated":  truncated,
	}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

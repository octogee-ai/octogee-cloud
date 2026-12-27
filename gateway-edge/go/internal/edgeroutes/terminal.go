package edgeroutes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/chatproxy"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/jstext"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/vmroutes"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

const (
	TerminalWSPrefix       = "/terminal/ws/"
	terminalTicketTTL      = 30 * time.Second
	maxTerminalIDLen       = 256
	maxTerminalInputChars  = 64 * 1024
	maxTerminalDimension   = 2000
	maxTerminalFrameBytes  = 256 * 1024
	maxTerminalQueuedFrame = 64
)

var terminalSlugRe = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)

var terminalAllowedEvents = map[string]bool{
	"terminal.data": true,
	"terminal.exit": true,
}

type ToolConversation struct {
	UID              string `json:"uid"`
	GatewayID        string `json:"gatewayId"`
	WorkspaceSlug    string `json:"workspaceSlug"`
	ChannelID        string `json:"channelId"`
	ThreadRootPostID string `json:"threadRootPostId,omitempty"`
	AgentID          string `json:"agentId,omitempty"`
	SessionKey       string `json:"sessionKey,omitempty"`
	CallerMMUserID   string `json:"callerMmUserId"`
}

func validChannelIdentity(body ToolConversation, uid, gatewayID, channelID, expectedAgentID string) bool {
	if body.UID != uid || body.GatewayID != gatewayID || body.ChannelID != channelID {
		return false
	}
	if !terminalSlugRe.MatchString(body.WorkspaceSlug) {
		return false
	}
	if body.AgentID != "octogee-"+body.WorkspaceSlug+"-coach" {
		return false
	}
	if expectedAgentID != "" && body.AgentID != expectedAgentID {
		return false
	}
	return body.SessionKey == fmt.Sprintf("agent:%s:mattermost:group:%s", body.AgentID, channelID) ||
		body.SessionKey == fmt.Sprintf("agent:%s:mattermost:channel:%s", body.AgentID, channelID)
}

func ResolveToolChannelForUID(ctx context.Context, uid, gatewayID, channelID, expectedAgentID string, getenv func(string) string, client *http.Client, tokenPath string) (*ToolConversation, error) {
	getenv = getenvOrDefault(getenv)
	if !isValidMattermostID(channelID) {
		return nil, &vmroutes.WorkspaceNativeAccessError{Status: http.StatusForbidden, Message: "Tool channel unavailable"}
	}
	rawBase := strings.TrimSpace(getenv("OPENCLAW_RUNTIME_BROKER_URL"))
	if rawBase == "" {
		return nil, &vmroutes.WorkspaceNativeAccessError{Status: http.StatusForbidden, Message: "Tool channel unavailable"}
	}
	base, err := trustedBrokerBaseURL(rawBase, getenv)
	if err != nil {
		return nil, err
	}
	payload, _ := json.Marshal(map[string]string{
		"uid":       uid,
		"gatewayId": gatewayID,
		"channelId": channelID,
		"purpose":   "channel-tools",
	})
	ctxT, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	resp, err := doInternalRequest(ctxT, client, http.MethodPost, base+"/internal/openclaw-control/tool-conversation", map[string]string{"content-type": "application/json"}, payload, tokenPath, true, getenv)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		st := http.StatusServiceUnavailable
		if resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode == 404 {
			st = resp.StatusCode
		}
		return nil, &vmroutes.WorkspaceNativeAccessError{Status: st, Message: "Tool channel unavailable"}
	}
	var out ToolConversation
	if err := json.NewDecoder(io.LimitReader(resp.Body, 128*1024)).Decode(&out); err != nil {
		return nil, err
	}
	if !validChannelIdentity(out, uid, gatewayID, channelID, expectedAgentID) || out.ThreadRootPostID != "" || !isValidMattermostID(out.CallerMMUserID) {
		return nil, errors.New("Tool channel broker returned an invalid context")
	}
	return &out, nil
}

func ResolveToolControlForUID(ctx context.Context, uid, gatewayID, channelID string, getenv func(string) string, client *http.Client, tokenPath string) (*ToolConversation, error) {
	getenv = getenvOrDefault(getenv)
	if !isValidMattermostID(channelID) {
		return nil, &vmroutes.WorkspaceNativeAccessError{Status: http.StatusForbidden, Message: "Tool control unavailable"}
	}
	rawBase := strings.TrimSpace(getenv("OPENCLAW_RUNTIME_BROKER_URL"))
	if rawBase == "" {
		return nil, &vmroutes.WorkspaceNativeAccessError{Status: http.StatusForbidden, Message: "Tool control unavailable"}
	}
	base, err := trustedBrokerBaseURL(rawBase, getenv)
	if err != nil {
		return nil, err
	}
	payload, _ := json.Marshal(map[string]string{
		"uid":       uid,
		"gatewayId": gatewayID,
		"channelId": channelID,
		"purpose":   "control",
	})
	ctxT, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	resp, err := doInternalRequest(ctxT, client, http.MethodPost, base+"/internal/openclaw-control/tool-conversation", map[string]string{"content-type": "application/json"}, payload, tokenPath, true, getenv)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		st := http.StatusServiceUnavailable
		if resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode == 404 {
			st = resp.StatusCode
		}
		return nil, &vmroutes.WorkspaceNativeAccessError{Status: st, Message: "Tool control unavailable"}
	}
	var out ToolConversation
	if err := json.NewDecoder(io.LimitReader(resp.Body, 128*1024)).Decode(&out); err != nil {
		return nil, err
	}
	if out.UID != uid || out.GatewayID != gatewayID || out.ChannelID != channelID || !terminalSlugRe.MatchString(out.WorkspaceSlug) || !isValidMattermostID(out.CallerMMUserID) || out.SessionKey != "" || out.ThreadRootPostID != "" || out.AgentID != "" {
		return nil, errors.New("Tool control broker returned an invalid context")
	}
	return &out, nil
}

func TerminalAvailable(getenv func(string) string) bool {
	getenv = getenvOrDefault(getenv)
	return openclawrpc.IsPerUserControlIdentity(getenv) && auth.IsIsolatedGatewayClassValue(getenv("GATEWAY_CLASS"))
}

type TerminalConversation struct {
	AgentID    string `json:"agentId"`
	SessionKey string `json:"sessionKey"`
}

type TerminalSession struct {
	Conversation  *TerminalConversation
	UID           string
	GatewayID     string
	WorkspaceSlug string
	Reauthorize   func(ctx context.Context) (bool, error)
}

type TerminalConversationScope struct {
	mu       sync.Mutex
	binding  TerminalConversation
	pending  map[string]string
	sessions map[string]bool
}

func NewTerminalConversationScope(binding TerminalConversation) *TerminalConversationScope {
	return &TerminalConversationScope{
		binding:  binding,
		pending:  make(map[string]string),
		sessions: make(map[string]bool),
	}
}

func (s *TerminalConversationScope) Request(raw string) (string, bool) {
	var frame map[string]any
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&frame); err != nil || frame == nil {
		return "", false
	}
	id, _ := frame["id"].(string)
	method, _ := frame["method"].(string)
	params, _ := toMap(frame["params"])
	if params == nil {
		params = map[string]any{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pending) >= 64 || s.pending[id] != "" {
		return "", false
	}
	if method == "terminal.open" {
		if a, has := params["agentId"]; has && a != nil && a != s.binding.AgentID {
			return "", false
		}
		if _, has := params["sessionKey"]; has {
			return "", false
		}
		next := make(map[string]any, len(params))
		for k, v := range params {
			next[k] = v
		}
		next["agentId"] = s.binding.AgentID
		next["sessionKey"] = s.binding.SessionKey
		frame["params"] = next
	} else if method != "terminal.list" {
		sid, _ := params["sessionId"].(string)
		if !s.sessions[sid] {
			return "", false
		}
	}
	s.pending[id] = method
	b, err := json.Marshal(frame)
	if err != nil {
		return "", false
	}
	return string(b), true
}

func (s *TerminalConversationScope) Response(raw string) (string, bool) {
	var frame map[string]any
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&frame); err != nil || frame == nil {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if frame["type"] == "event" {
		payload, _ := toMap(frame["payload"])
		sid, _ := payload["sessionId"].(string)
		if s.sessions[sid] {
			return raw, true
		}
		return "", false
	}
	id, _ := frame["id"].(string)
	method, ok := s.pending[id]
	if !ok {
		return "", false
	}
	delete(s.pending, id)
	okBool, _ := frame["ok"].(bool)
	if okBool && method == "terminal.list" {
		payload, _ := toMap(frame["payload"])
		rawSessions, _ := payload["sessions"].([]any)
		filtered := make([]any, 0, len(rawSessions))
		nextSessions := make(map[string]bool)
		expectedOwner := "agent:" + s.binding.SessionKey
		for _, item := range rawSessions {
			rec, ok := toMap(item)
			if !ok {
				continue
			}
			sid, sok := rec["sessionId"].(string)
			if rec["owner"] == expectedOwner && rec["agentId"] == s.binding.AgentID && sok {
				filtered = append(filtered, rec)
				nextSessions[sid] = true
			}
		}
		s.sessions = nextSessions
		outFrame := make(map[string]any, len(frame))
		for k, v := range frame {
			outFrame[k] = v
		}
		outFrame["payload"] = map[string]any{"sessions": filtered}
		b, _ := json.Marshal(outFrame)
		return string(b), true
	}
	if okBool && method == "terminal.open" {
		payload, _ := toMap(frame["payload"])
		sid, sok := payload["sessionId"].(string)
		if payload == nil || payload["agentId"] != s.binding.AgentID || !sok {
			b, _ := json.Marshal(map[string]any{
				"type": "res",
				"id":   id,
				"ok":   false,
				"error": map[string]string{
					"code":    "INVALID_SESSION",
					"message": "Native terminal returned a different owner",
				},
			})
			return string(b), true
		}
		s.sessions[sid] = true
	}
	return raw, true
}

type TerminalRequestDecision struct {
	Allowed  bool
	Outbound string
	ID       string
	HasID    bool
	Reason   string
}

func boundedTerminalString(v any, max int) (string, bool) {
	s, ok := v.(string)
	return s, ok && len(s) > 0 && len(s) <= max
}

func terminalDimension(v any) bool {
	_, ok := jsonInt(v, 1, maxTerminalDimension)
	return ok
}

var terminalParamValidators = map[string]func(map[string]any) bool{
	"terminal.open": func(p map[string]any) bool {
		if !exactKeysAllowed(p, map[string]bool{"cols": true, "rows": true, "agentId": true}) {
			return false
		}
		if !terminalDimension(p["cols"]) || !terminalDimension(p["rows"]) {
			return false
		}
		if aid, has := p["agentId"]; has && aid != nil {
			if _, ok := boundedTerminalString(aid, maxTerminalIDLen); !ok {
				return false
			}
		}
		return true
	},
	"terminal.attach": func(p map[string]any) bool {
		if !exactKeysAllowed(p, map[string]bool{"sessionId": true}) {
			return false
		}
		_, ok := boundedTerminalString(p["sessionId"], maxTerminalIDLen)
		return ok
	},
	"terminal.close": func(p map[string]any) bool {
		if !exactKeysAllowed(p, map[string]bool{"sessionId": true}) {
			return false
		}
		_, ok := boundedTerminalString(p["sessionId"], maxTerminalIDLen)
		return ok
	},
	"terminal.input": func(p map[string]any) bool {
		if !exactKeysAllowed(p, map[string]bool{"sessionId": true, "data": true}) {
			return false
		}
		if _, ok := boundedTerminalString(p["sessionId"], maxTerminalIDLen); !ok {
			return false
		}
		d, ok := p["data"].(string)
		return ok && jstext.Length(d) <= maxTerminalInputChars
	},
	"terminal.resize": func(p map[string]any) bool {
		if !exactKeysAllowed(p, map[string]bool{"sessionId": true, "cols": true, "rows": true}) {
			return false
		}
		if _, ok := boundedTerminalString(p["sessionId"], maxTerminalIDLen); !ok {
			return false
		}
		return terminalDimension(p["cols"]) && terminalDimension(p["rows"])
	},
	"terminal.list": func(p map[string]any) bool {
		return len(p) == 0
	},
}

func DecideTerminalRequest(raw string, defaultAgentID string) TerminalRequestDecision {
	var parsed any
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&parsed); err != nil {
		return TerminalRequestDecision{Allowed: false, Reason: "invalid-frame"}
	}
	frame, ok := toMap(parsed)
	if !ok {
		return TerminalRequestDecision{Allowed: false, Reason: "invalid-frame"}
	}
	id, hasID := boundedTerminalString(frame["id"], maxTerminalIDLen)
	method, mok := frame["method"].(string)
	var params map[string]any
	if rawP, hasP := frame["params"]; hasP {
		pm, ok := toMap(rawP)
		if !ok {
			return TerminalRequestDecision{Allowed: false, ID: id, HasID: hasID, Reason: "invalid-frame"}
		}
		params = pm
	} else {
		params = map[string]any{}
	}
	if frame["type"] != "req" || !hasID || !mok {
		return TerminalRequestDecision{Allowed: false, ID: id, HasID: hasID, Reason: "invalid-frame"}
	}
	validator, exists := terminalParamValidators[method]
	if !exists {
		return TerminalRequestDecision{Allowed: false, ID: id, HasID: true, Reason: "method-unavailable"}
	}
	if !validator(params) {
		return TerminalRequestDecision{Allowed: false, ID: id, HasID: true, Reason: "params-invalid"}
	}
	outboundParams := make(map[string]any, len(params)+1)
	for k, v := range params {
		outboundParams[k] = v
	}
	if method == "terminal.open" && defaultAgentID != "" {
		if _, has := outboundParams["agentId"]; !has {
			outboundParams["agentId"] = defaultAgentID
		}
	}
	b, _ := json.Marshal(map[string]any{
		"type":   "req",
		"id":     id,
		"method": method,
		"params": outboundParams,
	})
	return TerminalRequestDecision{
		Allowed:  true,
		Outbound: string(b),
		ID:       id,
		HasID:    true,
	}
}

func TerminalPolicyError(id string, hasID bool, reason string) string {
	useID := "policy"
	if hasID {
		useID = id
	}
	b, _ := json.Marshal(map[string]any{
		"type": "res",
		"id":   useID,
		"ok":   false,
		"error": map[string]string{
			"code":    "POLICY_DENIED",
			"message": fmt.Sprintf("Octogee policy denied this terminal operation (%s)", reason),
		},
	})
	return string(b)
}

func TerminalServerFrameAllowed(raw string) bool {
	var parsed map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil || parsed == nil {
		return false
	}
	if parsed["type"] == "res" {
		_, ok := parsed["id"].(string)
		return ok
	}
	if parsed["type"] == "event" {
		ev, ok := parsed["event"].(string)
		return ok && terminalAllowedEvents[ev]
	}
	return false
}

type TerminalUpstream struct {
	Conn   *ws.Conn
	Scopes map[string]bool
}

type TerminalConfig struct {
	LocalGatewayID        func() string
	Available             bool
	ResolveAccess         vmroutes.AdminAccessResolver
	ResolveChannel        func(ctx context.Context, uid, gatewayID, channelID string) (*TerminalConversation, error)
	Tickets               *chatproxy.WSTicketStore[*TerminalSession]
	OpenUpstream          func(ctx context.Context, session *TerminalSession) (*TerminalUpstream, error)
	DefaultAgentID        func() string
	AuthMW                func(http.Handler) http.Handler
	Log                   func(msg string, meta map[string]any)
	AuthorizationInterval time.Duration
	AuthorizationTimeout  time.Duration
	Getenv                func(string) string
	HTTPClient            *http.Client
	TokenPath             string
}

type TerminalRouter struct {
	cfg     TerminalConfig
	tickets *chatproxy.WSTicketStore[*TerminalSession]
}

func NewTerminalRouter(cfg TerminalConfig) *TerminalRouter {
	getenv := getenvOrDefault(cfg.Getenv)
	if cfg.LocalGatewayID == nil {
		cfg.LocalGatewayID = func() string { return strings.TrimSpace(getenv("GATEWAY_ID")) }
	}
	if cfg.ResolveAccess == nil {
		cfg.ResolveAccess = vmroutes.DefaultAdminAccessResolver(vmroutes.NativeAdminAccessOptions{
			Getenv:    getenv,
			TokenPath: cfg.TokenPath,
			Client:    cfg.HTTPClient,
		})
	}
	if cfg.ResolveChannel == nil {
		cfg.ResolveChannel = func(ctx context.Context, uid, gatewayID, channelID string) (*TerminalConversation, error) {
			tc, err := ResolveToolChannelForUID(ctx, uid, gatewayID, channelID, "", getenv, cfg.HTTPClient, cfg.TokenPath)
			if err != nil {
				return nil, err
			}
			return &TerminalConversation{AgentID: tc.AgentID, SessionKey: tc.SessionKey}, nil
		}
	}
	if cfg.Tickets == nil {
		cfg.Tickets = chatproxy.NewWSTicketStore[*TerminalSession](terminalTicketTTL, time.Now)
	}
	if cfg.OpenUpstream == nil {
		cfg.OpenUpstream = func(ctx context.Context, session *TerminalSession) (*TerminalUpstream, error) {
			sock, err := openclawrpc.OpenNativeUserSocket(ctx, openclawrpc.NativeUserSocketOptions{
				UID:       session.UID,
				GatewayID: session.GatewayID,
				Getenv:    getenv,
				RawConn:   true,
			})
			if err != nil {
				return nil, err
			}
			return &TerminalUpstream{Conn: sock.Conn, Scopes: sock.Scopes}, nil
		}
	}
	if cfg.Log == nil {
		cfg.Log = func(string, map[string]any) {}
	}
	if cfg.AuthorizationInterval <= 0 {
		cfg.AuthorizationInterval = 10 * time.Second
	}
	if cfg.AuthorizationTimeout <= 0 {
		cfg.AuthorizationTimeout = 5 * time.Second
	}
	return &TerminalRouter{cfg: cfg, tickets: cfg.Tickets}
}

func (tr *TerminalRouter) Handler() http.Handler {
	core := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gwID := GatewayIDFromContext(r)
		if !tr.cfg.Available || gwID == "" || gwID != tr.cfg.LocalGatewayID() {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "terminal_unavailable"})
			return
		}
		if r.URL.Path != "/ticket" || r.Method != http.MethodPost {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		authHeader := r.Header.Get("Authorization")
		outcome, err := tr.cfg.ResolveAccess(r.Context(), gwID, authHeader)
		if err != nil {
			tr.cfg.Log("terminal access broker unavailable", map[string]any{"error": err.Error()})
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "access_unavailable"})
			return
		}
		switch outcome.Kind {
		case "unauthenticated":
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Unauthenticated"})
			return
		case "forbidden":
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
			return
		case "not_found":
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "terminal_unavailable"})
			return
		}

		body, err := readJSONObject(r, 64*1024)
		if err != nil || !isValidMattermostID(body["channelId"]) || len(body) != 1 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_conversation"})
			return
		}
		channelID := body["channelId"].(string)
		uid := uidFromRequest(r)
		conv, err := tr.cfg.ResolveChannel(r.Context(), uid, gwID, channelID)
		if err != nil {
			tr.cfg.Log("terminal conversation unavailable", map[string]any{"error": err.Error()})
			st := http.StatusServiceUnavailable
			var accessErr *vmroutes.WorkspaceNativeAccessError
			if errors.As(err, &accessErr) {
				st = accessErr.Status
			}
			writeJSON(w, st, map[string]string{"error": "conversation_unavailable"})
			return
		}

		wsSlug := outcome.WorkspaceSlug
		sess := &TerminalSession{
			Conversation:  conv,
			UID:           uid,
			GatewayID:     gwID,
			WorkspaceSlug: wsSlug,
			Reauthorize: func(ctx context.Context) (bool, error) {
				cur, err := tr.cfg.ResolveAccess(ctx, gwID, authHeader)
				if err != nil {
					return false, err
				}
				if cur.Kind != "allowed" || cur.GatewayID != gwID || cur.WorkspaceSlug != wsSlug {
					return false, nil
				}
				if conv == nil {
					return true, nil
				}
				next, err := tr.cfg.ResolveChannel(ctx, uid, gwID, channelID)
				if err != nil {
					var accessErr *vmroutes.WorkspaceNativeAccessError
					if errors.As(err, &accessErr) && accessErr.Status < 500 {
						return false, nil
					}
					return false, err
				}
				return next.AgentID == conv.AgentID && next.SessionKey == conv.SessionKey, nil
			},
		}
		ticket, expiresAt := tr.tickets.Issue(sess)
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{
			"ticket":      ticket,
			"expiresAt":   expiresAt.UTC().Format(time.RFC3339Nano),
			"expiresInMs": int64(terminalTicketTTL / time.Millisecond),
		})
	})

	if tr.cfg.AuthMW != nil {
		return tr.cfg.AuthMW(core)
	}
	return core
}

func (tr *TerminalRouter) FlushCaches() {
	if tr == nil || tr.tickets == nil {
		return
	}
	tr.tickets.Flush()
}

func (tr *TerminalRouter) RegisterWS(router *ws.UpgradeRouter, allowOrigin func(string, bool) bool) {
	var redeemedMu sync.Mutex
	redeemed := make(map[*http.Request]*TerminalSession)

	router.Add(ws.Route{
		Match: func(p string) bool {
			return strings.HasPrefix(p, TerminalWSPrefix)
		},
		ExtractTicket: func(p string) (string, bool) {
			return chatproxy.WSTicketFromPath(p, TerminalWSPrefix)
		},
		AllowOrigin:     allowOrigin,
		MaxPayloadBytes: maxTerminalFrameBytes,
		Authorize: func(r *http.Request) error {
			ticket, ok := chatproxy.WSTicketFromPath(r.URL.Path, TerminalWSPrefix)
			if !ok {
				return &ws.AuthorizeError{StatusCode: http.StatusUnauthorized, ErrorCode: "TERMINAL_TICKET_INVALID"}
			}
			sess, found := tr.tickets.Redeem(ticket)
			if !found || sess == nil {
				return &ws.AuthorizeError{StatusCode: http.StatusUnauthorized, ErrorCode: "TERMINAL_TICKET_INVALID"}
			}
			ctx, cancel := context.WithTimeout(r.Context(), tr.cfg.AuthorizationTimeout)
			defer cancel()
			okAuth, err := sess.Reauthorize(ctx)
			if err != nil {
				return &ws.AuthorizeError{StatusCode: http.StatusServiceUnavailable, ErrorCode: "TERMINAL_ACCESS_UNAVAILABLE"}
			}
			if !okAuth {
				return &ws.AuthorizeError{StatusCode: http.StatusUnauthorized, ErrorCode: "TERMINAL_ACCESS_REVOKED"}
			}
			redeemedMu.Lock()
			redeemed[r] = sess
			redeemedMu.Unlock()
			return nil
		},
		OnUpgrade: func(browser *ws.Conn, r *http.Request, _ string) {
			redeemedMu.Lock()
			sess := redeemed[r]
			delete(redeemed, r)
			redeemedMu.Unlock()
			if sess == nil {
				_ = browser.WriteClose(ws.CloseInternalServerErr, "session missing")
				return
			}
			tr.bridgeTerminal(browser, sess)
		},
	})
}

func (tr *TerminalRouter) bridgeTerminal(browser *ws.Conn, session *TerminalSession) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var closeOnce sync.Once
	var upstreamMu sync.Mutex
	var upstreamConn *ws.Conn
	var scope *TerminalConversationScope
	if session.Conversation != nil {
		scope = NewTerminalConversationScope(*session.Conversation)
	}

	closeBoth := func(code uint16, reason string) {
		closeOnce.Do(func() {
			cancel()
			_ = browser.WriteClose(code, reason)
			upstreamMu.Lock()
			uc := upstreamConn
			upstreamMu.Unlock()
			if uc != nil {
				_ = uc.WriteClose(ws.CloseNormalClosure, reason)
			}
		})
	}

	go func() {
		ticker := time.NewTicker(tr.cfg.AuthorizationInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				cCtx, cCancel := context.WithTimeout(ctx, tr.cfg.AuthorizationTimeout)
				ok, err := session.Reauthorize(cCtx)
				cCancel()
				if err != nil {
					tr.cfg.Log("terminal authorization failed", map[string]any{"uid": session.UID, "err": err.Error()})
					closeBoth(ws.CloseInternalServerErr, "authorization unavailable")
					return
				}
				if !ok {
					tr.cfg.Log("terminal authorization revoked", map[string]any{"uid": session.UID})
					closeBoth(ws.ClosePolicyViolation, "terminal access changed")
					return
				}
			}
		}
	}()

	queued := make([]string, 0, 8)
	dialErrCh := make(chan error, 1)
	go func() {
		up, err := tr.cfg.OpenUpstream(ctx, session)
		if err != nil {
			dialErrCh <- err
			return
		}
		if ctx.Err() != nil {
			_ = up.Conn.WriteClose(ws.CloseNormalClosure, "browser gone")
			return
		}
		if !up.Scopes["operator.admin"] {
			_ = up.Conn.WriteClose(ws.CloseNormalClosure, "terminal not permitted")
			closeBoth(ws.ClosePolicyViolation, "terminal not permitted")
			return
		}
		upstreamMu.Lock()
		upstreamConn = up.Conn
		pending := queued
		queued = nil
		upstreamMu.Unlock()

		for _, msg := range pending {
			if err := up.Conn.WriteText(msg); err != nil {
				closeBoth(ws.CloseInternalServerErr, "gateway socket failed")
				return
			}
		}

		for {
			op, data, err := up.Conn.ReadMessage()
			if err != nil {
				closeBoth(ws.CloseInternalServerErr, "gateway closed")
				return
			}
			if op != ws.OpcodeText {
				continue
			}
			raw := string(data)
			if !TerminalServerFrameAllowed(raw) {
				continue
			}
			if scope != nil {
				scoped, keep := scope.Response(raw)
				if !keep {
					continue
				}
				raw = scoped
			}
			if err := browser.WriteText(raw); err != nil {
				closeBoth(ws.CloseInternalServerErr, "browser write failed")
				return
			}
		}
	}()

	go func() {
		select {
		case err := <-dialErrCh:
			tr.cfg.Log("terminal upstream dial failed", map[string]any{"uid": session.UID, "err": err.Error()})
			closeBoth(ws.CloseInternalServerErr, "terminal unreachable")
		case <-ctx.Done():
		}
	}()

	defAgent := ""
	if session.Conversation != nil {
		defAgent = session.Conversation.AgentID
	} else if tr.cfg.DefaultAgentID != nil {
		defAgent = tr.cfg.DefaultAgentID()
	}

	for {
		op, data, err := browser.ReadMessage()
		if err != nil {
			closeBoth(ws.CloseNormalClosure, "browser closed")
			return
		}
		if op == ws.OpcodeBinary {
			closeBoth(ws.ClosePolicyViolation, "text frames only")
			return
		}
		if op != ws.OpcodeText {
			continue
		}
		raw := string(data)
		decision := DecideTerminalRequest(raw, defAgent)
		if !decision.Allowed {
			if decision.Reason == "invalid-frame" && !decision.HasID {
				closeBoth(ws.ClosePolicyViolation, "invalid frame")
				return
			}
			_ = browser.WriteText(TerminalPolicyError(decision.ID, decision.HasID, decision.Reason))
			continue
		}
		outbound := decision.Outbound
		if scope != nil {
			scoped, ok := scope.Request(outbound)
			if !ok {
				_ = browser.WriteText(TerminalPolicyError(decision.ID, true, "conversation-owner"))
				continue
			}
			outbound = scoped
		}
		upstreamMu.Lock()
		uc := upstreamConn
		if uc == nil {
			if len(queued) >= maxTerminalQueuedFrame {
				upstreamMu.Unlock()
				closeBoth(ws.CloseTryAgainLater, "backpressure")
				return
			}
			queued = append(queued, outbound)
			upstreamMu.Unlock()
			continue
		}
		upstreamMu.Unlock()
		if err := uc.WriteText(outbound); err != nil {
			closeBoth(ws.CloseInternalServerErr, "gateway socket failed")
			return
		}
	}
}

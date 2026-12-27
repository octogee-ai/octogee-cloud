package voice

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/chatproxy"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/rollroster"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

var VoiceWSPathRe = regexp.MustCompile(`/api/voice/ws/([a-f0-9-]{36})$`)

const (
	maxVoiceClientAudioFrameBytes = 64 * 1024
	maxVoiceClientTextFrameBytes  = 16 * 1024
	voiceArchiveHeadroom          = 20 * time.Second
)

type RedeemedVoiceTicket struct {
	UID                 string
	GatewayID           string
	ExpectedAgentID     string
	OwnerUID            string
	WorkspaceSlug       string
	ChannelID           string
	ThreadRootPostID    string
	SessionKey          string
	VoiceGrant          string
	VoiceGrantExpiresAt int64
}

type VoiceRouteConfig struct {
	RedeemTicket       func(ctx context.Context, ticket string) (*RedeemedVoiceTicket, int, error)
	EventSourceFor     func(agentID string) AgentEventSource
	IsAgentReady       func(agentID string) bool
	AgentReadinessPoll time.Duration
	UpgradeGate        *rollroster.UpgradeGate
	AllowOrigin        func(origin string, hasOrigin bool) bool
	StripGatewayPrefix func(urlPath string) string
	RelayBaseURL       string
	CreateVAD          func() SpeechProbabilityModel
	NativeVoiceEnabled *bool
	BrokerClient       VoiceBrokerClient
	CreateRelayClient  func(gatewayID string) VoiceRelayClient
	ReadRelayStatus    func(ctx context.Context, gatewayID string) (*RelayStatus, error)
	MigrationRegistry  *VoiceMigrationRegistry
	ConversationCheck  time.Duration
	Log                func(msg string, fields map[string]any)
	Getenv             func(string) string
	HTTPClient         *http.Client
	TokenPath          string
	OpenNativeSocket   func(ctx context.Context, opts openclawrpc.NativeUserSocketOptions) (*openclawrpc.NativeUserSocket, error)
}

func RegisterVoiceWSRoute(router *ws.UpgradeRouter, cfg VoiceRouteConfig) {
	getenv := cfg.Getenv
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	if cfg.StripGatewayPrefix == nil {
		cfg.StripGatewayPrefix = chatproxy.StripGatewayPrefix
	}
	if cfg.CreateVAD == nil {
		cfg.CreateVAD = func() SpeechProbabilityModel { return NewSpectralVad() }
	}
	if cfg.Log == nil {
		cfg.Log = func(string, map[string]any) {}
	}
	if cfg.AgentReadinessPoll <= 0 {
		cfg.AgentReadinessPoll = time.Second
	}
	if cfg.ConversationCheck <= 0 {
		cfg.ConversationCheck = 10 * time.Second
	}
	broker := cfg.BrokerClient
	if broker == nil {
		broker = &HTTPVoiceBrokerClient{Getenv: getenv, HTTPClient: cfg.HTTPClient, TokenPath: cfg.TokenPath}
	}
	createRelay := cfg.CreateRelayClient
	if createRelay == nil {
		createRelay = func(gatewayID string) VoiceRelayClient {
			return &HTTPBrokerRelayClient{
				BaseURL:    cfg.RelayBaseURL,
				GatewayID:  gatewayID,
				TokenPath:  cfg.TokenPath,
				Getenv:     getenv,
				HTTPClient: cfg.HTTPClient,
			}
		}
	}
	readStatus := cfg.ReadRelayStatus
	if readStatus == nil {
		readStatus = func(ctx context.Context, gatewayID string) (*RelayStatus, error) {
			return ReadRelayStatus(ctx, cfg.RelayBaseURL, gatewayID, cfg.TokenPath, getenv, cfg.HTTPClient)
		}
	}

	nativeEnabled := func() bool {
		if cfg.NativeVoiceEnabled != nil {
			return *cfg.NativeVoiceEnabled
		}
		return auth.IsIsolatedGatewayClassValue(getenv("GATEWAY_CLASS")) && openclawrpc.IsPerUserControlIdentity(getenv)
	}()

	var mu sync.Mutex
	admitted := make(map[*http.Request]*RedeemedVoiceTicket)

	router.Add(ws.Route{
		Match: func(pathname string) bool {
			stripped := cfg.StripGatewayPrefix(pathname)
			return VoiceWSPathRe.MatchString(stripped)
		},
		AllowOrigin:     cfg.AllowOrigin,
		MaxPayloadBytes: maxVoiceClientAudioFrameBytes,
		Authorize: func(r *http.Request) error {
			stripped := cfg.StripGatewayPrefix(r.URL.Path)
			m := VoiceWSPathRe.FindStringSubmatch(stripped)
			if len(m) != 2 {
				return &ws.AuthorizeError{StatusCode: http.StatusUnauthorized, ErrorCode: "VOICE_NO_TICKET"}
			}
			redeemed, status, err := cfg.RedeemTicket(r.Context(), m[1])
			if err != nil {
				return &ws.AuthorizeError{StatusCode: http.StatusServiceUnavailable, ErrorCode: "VOICE_REDEEM_FAILED"}
			}
			if status == http.StatusUnauthorized || redeemed == nil {
				return &ws.AuthorizeError{StatusCode: http.StatusUnauthorized, ErrorCode: "VOICE_UNAUTHORIZED"}
			}
			if status != http.StatusOK {
				return &ws.AuthorizeError{StatusCode: status, ErrorCode: "VOICE_UNAVAILABLE"}
			}
			if redeemed.SessionKey == "" || !voiceGrantRe.MatchString(redeemed.VoiceGrant) || redeemed.VoiceGrantExpiresAt <= time.Now().UnixMilli() {
				return &ws.AuthorizeError{StatusCode: http.StatusUnauthorized, ErrorCode: "VOICE_GRANT_MISSING"}
			}
			if cfg.UpgradeGate != nil {
				verdict := cfg.UpgradeGate.CheckUID(redeemed.OwnerUID)
				if !verdict.Allow {
					go func() {
						_ = broker.EndGrant(context.Background(), redeemed.VoiceGrant, "")
					}()
					return &ws.AuthorizeError{StatusCode: http.StatusServiceUnavailable, ErrorCode: "VOICE_ROSTER_REFUSED"}
				}
			}
			mu.Lock()
			admitted[r] = redeemed
			mu.Unlock()
			return nil
		},
		OnUpgrade: func(client *ws.Conn, r *http.Request, _ string) {
			mu.Lock()
			redeemed := admitted[r]
			delete(admitted, r)
			mu.Unlock()
			if redeemed == nil {
				_ = client.Close()
				return
			}
			runVoiceConnection(client, redeemed, cfg, broker, createRelay, readStatus, nativeEnabled, getenv)
		},
	})
}

func runVoiceConnection(
	client *ws.Conn,
	redeemed *RedeemedVoiceTicket,
	cfg VoiceRouteConfig,
	broker VoiceBrokerClient,
	createRelay func(gatewayID string) VoiceRelayClient,
	readStatus func(ctx context.Context, gatewayID string) (*RelayStatus, error),
	nativeEnabled bool,
	getenv func(string) string,
) {
	var releaseAdmission func()
	if cfg.MigrationRegistry != nil {
		rel := cfg.MigrationRegistry.Begin(redeemed.WorkspaceSlug, func() {
			sendVoiceJSON(client, map[string]any{
				"type":        "error",
				"code":        "internal",
				"message":     "Your workspace is moving. Reconnect voice when the move finishes.",
				"recoverable": false,
			})
			_ = client.Close()
		})
		if rel == nil {
			sendVoiceJSON(client, map[string]any{
				"type":        "error",
				"code":        "internal",
				"message":     "Your workspace is moving. Reconnect voice when the move finishes.",
				"recoverable": false,
			})
			_ = client.Close()
			_ = broker.EndGrant(context.Background(), redeemed.VoiceGrant, "")
			return
		}
		releaseAdmission = rel
	}

	revokeGrant := func() {
		_ = broker.EndGrant(context.Background(), redeemed.VoiceGrant, "")
	}

	if !cfg.IsAgentReady(redeemed.ExpectedAgentID) {
		sendVoiceJSON(client, map[string]any{
			"type":        "error",
			"code":        "internal",
			"message":     "Your Octo is not reachable right now.",
			"recoverable": false,
		})
		_ = client.Close()
		if releaseAdmission != nil {
			releaseAdmission()
		}
		revokeGrant()
		return
	}

	status, err := readStatus(context.Background(), redeemed.GatewayID)
	if err != nil || status == nil {
		sendVoiceJSON(client, map[string]any{
			"type":        "error",
			"code":        "internal",
			"message":     "The voice service is not reachable right now.",
			"recoverable": false,
		})
		_ = client.Close()
		if releaseAdmission != nil {
			releaseAdmission()
		}
		revokeGrant()
		return
	}

	useOpenAIVoice := nativeEnabled && status.NativeOpenAI
	if !useOpenAIVoice && (!status.Configured || status.Engines == nil) {
		sendVoiceJSON(client, map[string]any{
			"type":        "error",
			"code":        "not_configured",
			"message":     "Voice is not set up on this server yet.",
			"recoverable": false,
		})
		_ = client.Close()
		if releaseAdmission != nil {
			releaseAdmission()
		}
		revokeGrant()
		return
	}
	engines := VoiceEngines{STT: "openai:gpt-live-1", TTS: "openai:gpt-live-1"}
	if status.Engines != nil {
		engines = *status.Engines
	}
	caps := defaultTalkCapabilities()
	if status.Capabilities != nil {
		caps = *status.Capabilities
	}

	var vad SpeechProbabilityModel
	if !nativeEnabled {
		vad = cfg.CreateVAD()
	}

	events := cfg.EventSourceFor(redeemed.ExpectedAgentID)
	relay := createRelay(redeemed.GatewayID)
	send := func(ev map[string]any) {
		sendVoiceJSON(client, ev)
	}
	sendAudio := func(pcm []byte) {
		_ = client.WriteBinary(pcm)
	}

	var mu sync.Mutex
	var conversation *VoiceConversation
	var session VoiceClientSession
	var bindingStarted bool
	var startupRaw string
	var pendingSettings string
	var platformFallback bool
	var admitted bool
	var closed bool

	teardown := func(reason string) {
		mu.Lock()
		if closed {
			mu.Unlock()
			return
		}
		closed = true
		sess := session
		mu.Unlock()

		if nts, ok := sess.(*NativeTalkSession); ok {
			_ = nts.Finalize(context.Background())
			if nid := nts.BoundNativeSessionID(); nid != "" {
				entries, trunc := nts.Archive()
				if len(entries) > 0 {
					post, err := broker.ArchiveCall(context.Background(), redeemed.VoiceGrant, nid, entries, trunc)
					switch {
					case err != nil:
						cfg.Log("voice archive failed", map[string]any{"error": strings.ReplaceAll(err.Error(), redeemed.VoiceGrant, "[redacted]")})
					case post == nil || post.ChannelID != redeemed.ChannelID || post.ThreadRootPostID != redeemed.ThreadRootPostID:
						cfg.Log("voice archive failed", map[string]any{"error": "Voice archive returned a different conversation"})
					default:
						cfg.Log("voice archive posted", map[string]any{"postId": post.PostID})
					}
				}
			}
		} else if sess != nil {
			sess.Close()
		}
		_ = client.WriteClose(ws.CloseNormalClosure, reason)
		revokeGrant()
		if releaseAdmission != nil {
			releaseAdmission()
		}
	}

	bindGrant := func(ctx context.Context, sessionID string) (*VoiceGrantBinding, error) {
		bound, err := broker.BindGrant(ctx, redeemed.VoiceGrant, sessionID)
		if err != nil {
			return nil, err
		}
		if err := checkGrantBinding(bound, redeemed, sessionID, time.Now()); err != nil {
			return nil, err
		}
		return bound, nil
	}
	reauthorize := func(ctx context.Context) (*VoiceConversation, error) {
		mu.Lock()
		conv := conversation
		sess := session
		mu.Unlock()
		if conv == nil {
			return nil, errors.New("Voice conversation is not bound")
		}
		var sid string
		if nts, ok := sess.(*NativeTalkSession); ok {
			sid = nts.BoundNativeSessionID()
		} else if sess != nil {
			sid = sess.SessionID()
		}
		var current *VoiceConversation
		if sid != "" {
			bound, err := bindGrant(ctx, sid)
			if err != nil {
				return nil, err
			}
			current = &bound.VoiceConversation
		} else {
			resolved, err := broker.ResolveConversation(ctx, redeemed.UID, redeemed.GatewayID, redeemed.ChannelID, redeemed.ThreadRootPostID, redeemed.ExpectedAgentID)
			if err != nil {
				return nil, err
			}
			if err := checkConversationScope(resolved, redeemed); err != nil {
				return nil, err
			}
			current = resolved
		}
		if current.SessionKey != conv.SessionKey || current.AgentID != conv.AgentID || current.CallerMMUserID != conv.CallerMMUserID {
			return nil, errors.New("Voice conversation changed")
		}
		if nativeEnabled && !current.NativeInterrupt {
			return nil, errors.New("Native voice control is no longer authorized")
		}
		return current, nil
	}

	expiryDur := time.Duration(redeemed.VoiceGrantExpiresAt-time.Now().UnixMilli()) * time.Millisecond
	if nativeEnabled {
		expiryDur -= voiceArchiveHeadroom
	}
	if expiryDur < 0 {
		expiryDur = 0
	}
	expiryTimer := time.AfterFunc(expiryDur, func() {
		send(map[string]any{"type": "error", "code": "internal", "message": "This voice session expired. Start voice again.", "recoverable": false})
		teardown("grant-expired")
	})
	defer expiryTimer.Stop()

	stopWatchers := make(chan struct{})
	defer close(stopWatchers)
	go func() {
		readyTick := time.NewTicker(cfg.AgentReadinessPoll)
		convTick := time.NewTicker(cfg.ConversationCheck)
		defer readyTick.Stop()
		defer convTick.Stop()
		for {
			select {
			case <-stopWatchers:
				return
			case <-readyTick.C:
				if !cfg.IsAgentReady(redeemed.ExpectedAgentID) {
					send(map[string]any{"type": "error", "code": "internal", "message": "Your Octo is not reachable right now.", "recoverable": false})
					teardown("agent-unavailable")
					return
				}
			case <-convTick.C:
				mu.Lock()
				check := conversation != nil && admitted && !closed
				mu.Unlock()
				if check {
					if _, err := reauthorize(context.Background()); err != nil {
						send(map[string]any{"type": "error", "code": "internal", "message": "This voice conversation is no longer available. Reconnect from your current conversation.", "recoverable": false})
						teardown("conversation-revoked")
						return
					}
				}
			}
		}
	}()

	createLegacySession := func(sessionID string) *TalkSession {
		sessionCaps := caps
		sessionCaps.Interrupt = nil
		if conversation != nil && conversation.NativeInterrupt {
			t := true
			sessionCaps.Interrupt = &t
		}
		return NewTalkSession(TalkSessionDeps{
			SessionID:    sessionID,
			Send:         send,
			SendAudio:    sendAudio,
			Relay:        relay,
			VAD:          vad,
			Engines:      engines,
			Capabilities: sessionCaps,
			Log:          cfg.Log,
			CreateBrain: func() *MattermostBrain {
				return NewMattermostBrain(MattermostBrainOptions{
					Posts:              &voicePostAdapter{broker: broker, grant: redeemed.VoiceGrant, sessionID: sessionID, reauthorize: reauthorize},
					Events:             events,
					ExpectedSessionKey: conversation.SessionKey,
					Log:                cfg.Log,
					InterruptRun: func(ctx context.Context, runID, sessionKey string) (VoiceRunInterruption, error) {
						cur, err := reauthorize(ctx)
						if err != nil {
							return VoiceRunInterruption{}, err
						}
						if !cur.NativeInterrupt || sessionKey != cur.SessionKey {
							return VoiceRunInterruption{}, errors.New("Agent interruption is no longer available")
						}
						return InterruptNativeVoiceRun(ctx, NativeVoiceRun{
							UID:        cur.UID,
							GatewayID:  cur.GatewayID,
							AgentID:    cur.AgentID,
							SessionKey: sessionKey,
							RunID:      runID,
						}, getenv, nil)
					},
				})
			},
		})
	}

	startPlatformVoice := func(sessionID, start string) error {
		vad = cfg.CreateVAD()
		mu.Lock()
		isClosed := closed
		mu.Unlock()
		if isClosed {
			return nil
		}
		if _, err := reauthorize(context.Background()); err != nil {
			return err
		}
		legacy := createLegacySession(sessionID)
		if _, err := bindGrant(context.Background(), sessionID); err != nil {
			legacy.Close()
			return err
		}
		mu.Lock()
		if closed {
			mu.Unlock()
			legacy.Close()
			return nil
		}
		session = legacy
		mu.Unlock()
		msg, ok := ParseTalkClientMessage(start)
		if !ok || msg.Type != "session.start" {
			return errors.New("Voice fallback startup is unavailable")
		}
		if err := legacy.HandleText(platformVoiceFrame(start, msg, true)); err != nil {
			return err
		}
		for {
			mu.Lock()
			pending := pendingSettings
			pendingSettings = ""
			if pending == "" {
				admitted = true
				mu.Unlock()
				return nil
			}
			mu.Unlock()
			update, _ := ParseTalkClientMessage(pending)
			if err := legacy.HandleText(platformVoiceFrame(pending, update, true)); err != nil {
				return err
			}
		}
	}

	fallbackToPlatformVoice := func(sessionID, reason string) {
		mu.Lock()
		session = nil
		admitted = false
		platformFallback = true
		start := startupRaw
		mu.Unlock()
		cfg.Log("OpenAI voice startup failed; using original voice", map[string]any{"uid": redeemed.UID, "gatewayId": redeemed.GatewayID, "reason": reason})
		go func() {
			if err := startPlatformVoice(sessionID, start); err != nil {
				cfg.Log("original voice fallback failed", map[string]any{"uid": redeemed.UID, "gatewayId": redeemed.GatewayID, "error": strings.ReplaceAll(err.Error(), redeemed.VoiceGrant, "[redacted]")})
				send(map[string]any{"type": "error", "code": "internal", "message": "The voice engine could not start.", "recoverable": false})
				teardown("fallback-failed")
			}
		}()
	}

	bindConversation := func(channelID, threadRootPostID string) bool {
		mu.Lock()
		bindingStarted = true
		mu.Unlock()
		if channelID != redeemed.ChannelID || threadRootPostID != redeemed.ThreadRootPostID {
			send(map[string]any{"type": "error", "code": "internal", "message": "This voice conversation is not available. Reconnect from your current conversation.", "recoverable": false})
			teardown("conversation-refused")
			return false
		}
		resolved, err := broker.ResolveConversation(context.Background(), redeemed.UID, redeemed.GatewayID, channelID, threadRootPostID, redeemed.ExpectedAgentID)
		if err == nil {
			err = checkConversationScope(resolved, redeemed)
		}
		if err != nil {
			send(map[string]any{"type": "error", "code": "internal", "message": "This voice conversation is not available. Reconnect from your current conversation.", "recoverable": false})
			teardown("conversation-refused")
			return false
		}
		mu.Lock()
		conversation = resolved
		mu.Unlock()

		if nativeEnabled {
			if !resolved.NativeInterrupt {
				send(map[string]any{"type": "error", "code": "internal", "message": "This voice conversation is not available. Reconnect from your current conversation.", "recoverable": false})
				teardown("conversation-refused")
				return false
			}
			prov := "octogee"
			if useOpenAIVoice {
				prov = "octogee-openai"
			}
			var onUnavailable func(sessionID, reason string)
			if useOpenAIVoice && status.Configured {
				onUnavailable = fallbackToPlatformVoice
			}
			nts := NewNativeTalkSession(NativeTalkOptions{
				Provider:      prov,
				OnUnavailable: onUnavailable,
				VoiceGrant:    redeemed.VoiceGrant,
				Conversation:  *resolved,
				Send:          send,
				SendAudio:     sendAudio,
				Getenv:        getenv,
				Log:           cfg.Log,
				Reauthorize: func(ctx context.Context) error {
					_, err := reauthorize(ctx)
					return err
				},
				BindSession: func(ctx context.Context, sessionID string) (*VoiceGrantBinding, error) {
					bound, err := bindGrant(ctx, sessionID)
					if err != nil {
						return nil, err
					}
					if !bound.NativeInterrupt || bound.CallerMMUserID != resolved.CallerMMUserID {
						return nil, errors.New("Native voice conversation changed")
					}
					return bound, nil
				},
				OnClose:    func() { teardown("native-session-closed") },
				OpenSocket: cfg.OpenNativeSocket,
			})
			mu.Lock()
			session = nts
			admitted = true
			mu.Unlock()
			return true
		}

		sid := newVoiceUUID()
		legacy := createLegacySession(sid)
		bound, err := bindGrant(context.Background(), sid)
		if err != nil {
			legacy.Close()
			send(map[string]any{"type": "error", "code": "internal", "message": "This voice conversation is not available. Reconnect from your current conversation.", "recoverable": false})
			teardown("conversation-refused")
			return false
		}
		mu.Lock()
		conversation = &bound.VoiceConversation
		session = legacy
		admitted = true
		mu.Unlock()
		return true
	}

	for {
		op, data, err := client.ReadMessage()
		if err != nil {
			teardown("client-closed")
			return
		}
		if op == ws.OpcodeBinary {
			if len(data) > maxVoiceClientAudioFrameBytes {
				send(map[string]any{"type": "error", "code": "bad_message", "message": "audio frame too large", "recoverable": false})
				teardown("frame-too-large")
				return
			}
			mu.Lock()
			isAdmitted := admitted
			sess := session
			mu.Unlock()
			if isAdmitted && sess != nil {
				sess.HandleAudio(data)
			}
			continue
		}
		if op != ws.OpcodeText {
			continue
		}
		if len(data) > maxVoiceClientTextFrameBytes {
			send(map[string]any{"type": "error", "code": "bad_message", "message": "message too large", "recoverable": false})
			teardown("message-too-large")
			return
		}
		raw := string(data)
		msg, ok := ParseTalkClientMessage(raw)
		mu.Lock()
		started := bindingStarted
		isAdmitted := admitted
		fallingBack := platformFallback
		mu.Unlock()
		if ok && msg.Type == "session.start" && !started {
			mu.Lock()
			startupRaw = raw
			mu.Unlock()
			if !bindConversation(msg.ChannelID, msg.ThreadRootPostID) {
				return
			}
		} else if !isAdmitted {
			if fallingBack && ok && msg.Type == "settings.update" {
				mu.Lock()
				pendingSettings = raw
				mu.Unlock()
				continue
			}
			if ok && msg.Type == "session.end" {
				teardown("session-ended")
				return
			}
			send(map[string]any{"type": "error", "code": "session_not_started", "message": "Voice is still connecting.", "recoverable": true})
			continue
		}

		mu.Lock()
		sess := session
		fellBack := platformFallback
		mu.Unlock()
		if sess != nil {
			if _, legacy := sess.(*TalkSession); legacy {
				raw = platformVoiceFrame(raw, msg, fellBack)
			}
			if err := sess.HandleText(raw); err != nil {
				send(map[string]any{"type": "error", "code": "internal", "message": "the voice engine hit an error; please reconnect", "recoverable": false})
				teardown("session-error")
				return
			}
			mu.Lock()
			current := session
			mu.Unlock()
			if current == sess && sess.CurrentState() == "closed" {
				teardown("session-ended")
				return
			}
		}
	}
}

func platformVoiceFrame(raw string, msg *TalkClientMessage, openAIConfigured bool) string {
	if !openAIConfigured || msg == nil || (msg.Type != "session.start" && msg.Type != "settings.update") {
		return raw
	}
	var frame map[string]any
	if err := json.Unmarshal([]byte(raw), &frame); err != nil {
		return raw
	}
	settings, _ := frame["settings"].(map[string]any)
	if settings == nil {
		settings = map[string]any{}
	}
	settings["voice"] = ""
	frame["settings"] = settings
	out, err := json.Marshal(frame)
	if err != nil {
		return raw
	}
	return string(out)
}

type voicePostAdapter struct {
	broker      VoiceBrokerClient
	grant       string
	sessionID   string
	reauthorize func(ctx context.Context) (*VoiceConversation, error)
}

func (p *voicePostAdapter) CreatePost(ctx context.Context, channelID, text, turnID string) (string, error) {
	cur, err := p.reauthorize(ctx)
	if err != nil {
		return "", err
	}
	if channelID != cur.ChannelID {
		return "", errors.New("Voice turn is outside its bound conversation")
	}
	post, err := p.broker.PostTurn(ctx, p.grant, p.sessionID, turnID, text)
	if err != nil {
		return "", err
	}
	if post.ChannelID != cur.ChannelID || post.ThreadRootPostID != cur.ThreadRootPostID || post.UserID != cur.CallerMMUserID {
		return "", errors.New("Voice post does not match its authorized sender or thread")
	}
	return post.PostID, nil
}

func sendVoiceJSON(client *ws.Conn, ev map[string]any) {
	b, err := json.Marshal(ev)
	if err != nil {
		return
	}
	_ = client.WriteText(string(b))
}

func IsAllowedVoiceOrigin(origin string, hasOrigin bool, getenv func(string) string) bool {
	return auth.IsAllowedWSOrigin(origin, hasOrigin, getenv) || strings.HasPrefix(origin, "http://127.0.0.1")
}

func checkConversationScope(conv *VoiceConversation, ticket *RedeemedVoiceTicket) error {
	if conv.UID != ticket.UID || conv.GatewayID != ticket.GatewayID || conv.AgentID != ticket.ExpectedAgentID ||
		conv.ChannelID != ticket.ChannelID || conv.ThreadRootPostID != ticket.ThreadRootPostID ||
		conv.WorkspaceSlug != ticket.WorkspaceSlug || conv.SessionKey != ticket.SessionKey {
		return errors.New("Voice conversation does not match its grant")
	}
	return nil
}

func checkGrantBinding(binding *VoiceGrantBinding, ticket *RedeemedVoiceTicket, sessionID string, now time.Time) error {
	if err := checkConversationScope(&binding.VoiceConversation, ticket); err != nil {
		return err
	}
	if binding.SessionID != sessionID || binding.ExpiresAt <= now.UnixMilli() || binding.ExpiresAt > ticket.VoiceGrantExpiresAt {
		return errors.New("Voice grant binding is invalid")
	}
	return nil
}

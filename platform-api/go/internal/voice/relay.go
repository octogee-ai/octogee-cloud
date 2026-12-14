package voice

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/jstext"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/ws"
)

const (
	VoiceRelaySTTPath         = "/internal/voice/stt"
	VoiceRelayAPIPublicWSPath = "/api/voice/relay"
	OpenAILiveRelayPath       = "/internal/voice/openai/live"
	OpenAILiveModel           = "gpt-live-1"
	MaxSTTSessionsPerGateway  = 4
	MaxTTSPerGateway          = 8
	sttMaxFrameBytes          = 64 * 1024
	sttMaxControlBytes        = 1024
	liveMaxFrameBytes         = 512 * 1024
	liveMaxPendingBytes       = 1024 * 1024
	liveMaxSessionsPerGateway = 4
	liveStartupTimeout        = 10 * time.Second
	liveMaxSessionDuration    = 30 * time.Minute
)

type GatewayConcurrency struct {
	mu     sync.Mutex
	limit  int
	counts map[string]int
}

func NewGatewayConcurrency(limit int) *GatewayConcurrency {
	return &GatewayConcurrency{limit: limit, counts: make(map[string]int)}
}

func (g *GatewayConcurrency) Acquire(gatewayID string) func() {
	g.mu.Lock()
	defer g.mu.Unlock()
	cur := g.counts[gatewayID]
	if cur >= g.limit {
		return nil
	}
	g.counts[gatewayID] = cur + 1
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			n := g.counts[gatewayID]
			if n <= 1 {
				delete(g.counts, gatewayID)
			} else {
				g.counts[gatewayID] = n - 1
			}
		})
	}
}

func (g *GatewayConcurrency) Active(gatewayID string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.counts[gatewayID]
}

type VoiceRelayDeps struct {
	Config       *VoiceRelayConfig
	NativeOpenAI bool
	HTTPClient   *http.Client
	STTDeps      STTSessionDeps
	Logger       *servicelogger.Logger
}

func boundGatewayFromRequest(r *http.Request, claimed []string) (string, bool) {
	bound, ok := middleware.BoundTenantFromContext(r.Context())
	if !ok || bound.Kind != "gateway" {
		return "", false
	}
	for _, c := range claimed {
		if c != "" && c != bound.GatewayID {
			return "", false
		}
	}
	return bound.GatewayID, true
}

func NewVoiceRelayRoutesHandler(deps VoiceRelayDeps) http.Handler {
	mux := http.NewServeMux()
	ttsSlots := NewGatewayConcurrency(MaxTTSPerGateway)

	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := boundGatewayFromRequest(r, []string{r.URL.Query().Get("gatewayId")}); !ok {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		if deps.Config == nil {
			out := map[string]any{"configured": false}
			if deps.NativeOpenAI {
				out["nativeOpenAi"] = true
			}
			server.WriteJSON(w, http.StatusOK, out)
			return
		}
		out := map[string]any{
			"configured":   true,
			"engines":      DescribeVoiceEngines(deps.Config),
			"capabilities": DescribeVoiceCapabilities(deps.Config),
		}
		if deps.NativeOpenAI {
			out["nativeOpenAi"] = true
		}
		server.WriteJSON(w, http.StatusOK, out)
	})

	mux.HandleFunc("POST /tts", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			body = map[string]any{}
		}
		claimedGW, _ := body["gatewayId"].(string)
		gwID, ok := boundGatewayFromRequest(r, []string{claimedGW, r.URL.Query().Get("gatewayId")})
		if !ok {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		if deps.Config == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "voice_not_configured")
			return
		}
		text, _ := body["text"].(string)
		if strings.TrimSpace(text) == "" {
			server.WriteError(w, http.StatusBadRequest, "text required")
			return
		}
		if jstext.Length(text) > TTSMaxInputChars {
			server.WriteError(w, http.StatusRequestEntityTooLarge, "text exceeds character limit")
			return
		}
		voiceName, _ := body["voice"].(string)
		var speedPtr *float64
		if spd, ok := body["speed"].(float64); ok {
			speedPtr = &spd
		}
		release := ttsSlots.Acquire(gwID)
		if release == nil {
			server.WriteError(w, http.StatusTooManyRequests, "too_many_tts_requests")
			return
		}
		defer release()

		headersWritten := false
		writePCMHeaders := func() {
			if headersWritten {
				return
			}
			headersWritten = true
			w.Header().Set("Content-Type", "audio/pcm")
			w.Header().Set("X-Voice-Sample-Rate", strconv.Itoa(TTSOutputSampleRate))
			w.Header().Set("X-Voice-Encoding", "s16le")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
		}

		serr := SynthesizeSpeech(r.Context(), deps.Config.TTS, TTSRequest{
			Text:  text,
			Voice: strings.TrimSpace(voiceName),
			Speed: speedPtr,
		}, deps.HTTPClient, func(chunk []byte) error {
			writePCMHeaders()
			if _, werr := w.Write(chunk); werr != nil {
				return werr
			}
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			return nil
		})
		if serr != nil {
			if !headersWritten {
				var upErr *TTSUpstreamError
				status := http.StatusBadGateway
				if errors.As(serr, &upErr) && upErr.Status == http.StatusRequestEntityTooLarge {
					status = http.StatusRequestEntityTooLarge
				}
				server.WriteError(w, status, serr.Error())
			}
			return
		}
		writePCMHeaders()
	})

	return mux
}

type VoiceUpgradeAuthResult struct {
	OK        bool
	GatewayID string
	Status    int
}

type VoiceRelayUpgradeDeps struct {
	Config    *VoiceRelayConfig
	STTDeps   STTSessionDeps
	Authorize func(r *http.Request) (VoiceUpgradeAuthResult, error)
	Logger    *servicelogger.Logger
}

func MatchesVoiceRelayUpgradePath(path string) bool {
	return path == VoiceRelaySTTPath || path == VoiceRelayAPIPublicWSPath
}

func NewVoiceRelayUpgradeHandler(deps VoiceRelayUpgradeDeps) http.Handler {
	slots := NewGatewayConcurrency(MaxSTTSessionsPerGateway)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if deps.Authorize == nil {
			ws.RejectHTTP(w, http.StatusForbidden, "Forbidden")
			return
		}
		auth, err := deps.Authorize(r)
		if err != nil {
			ws.RejectHTTP(w, http.StatusServiceUnavailable, "Service Unavailable")
			return
		}
		if !auth.OK {
			st := auth.Status
			if st == 0 {
				st = http.StatusForbidden
			}
			ws.RejectHTTP(w, st, http.StatusText(st))
			return
		}
		if deps.Config == nil {
			ws.RejectHTTP(w, http.StatusServiceUnavailable, "Voice Not Configured")
			return
		}
		release := slots.Acquire(auth.GatewayID)
		if release == nil {
			ws.RejectHTTP(w, http.StatusTooManyRequests, "Too Many Sessions")
			return
		}
		client, err := ws.Upgrade(w, r, sttMaxFrameBytes+1024)
		if err != nil {
			release()
			ws.RejectHTTP(w, http.StatusBadRequest, "Bad Request")
			return
		}
		go runSTTBridge(client, deps.Config, auth.GatewayID, release, deps.STTDeps, deps.Logger)
	})
}

func runSTTBridge(client *ws.Conn, cfg *VoiceRelayConfig, gatewayID string, release func(), sttDeps STTSessionDeps, logger *servicelogger.Logger) {
	defer release()
	defer client.Close()

	var closeOnce sync.Once
	var writeMu sync.Mutex
	sendJSON := func(v any) {
		b, _ := json.Marshal(v)
		writeMu.Lock()
		_ = client.WriteText(b)
		writeMu.Unlock()
	}
	finish := func(code int, reason string) {
		closeOnce.Do(func() {
			writeMu.Lock()
			_ = client.WriteClose(code, reason)
			writeMu.Unlock()
			_ = client.Close()
		})
	}

	engineName := DescribeVoiceEngines(cfg).STT
	session := NewSTTSession(cfg.STT, STTEvents{
		OnReady:   func() { sendJSON(map[string]any{"type": "ready", "engine": engineName}) },
		OnPartial: func(text string) { sendJSON(map[string]any{"type": "partial", "text": text}) },
		OnFinal: func(text string) {
			sendJSON(map[string]any{"type": "final", "text": text})
			finish(1000, "final")
		},
		OnError: func(err error) {
			if logger != nil {
				logger.Warn("voice relay stt failed", servicelogger.Fields{"gatewayId": gatewayID, "error": err.Error()})
			}
			sendJSON(map[string]any{"type": "error", "message": err.Error()})
			finish(1011, "stt-error")
		},
	}, sttDeps)

	for {
		opcode, data, err := client.ReadMessage()
		if err != nil {
			session.Abort()
			return
		}
		if opcode == ws.OpBinary {
			if len(data) > sttMaxFrameBytes {
				sendJSON(map[string]any{"type": "error", "message": "audio frame too large"})
				session.Abort()
				finish(1009, "frame-too-large")
				return
			}
			session.SendAudio(data)
			continue
		}
		if opcode == ws.OpText {
			if len(data) > sttMaxControlBytes {
				continue
			}
			var ctrl struct {
				Type string `json:"type"`
			}
			if jerr := json.Unmarshal(data, &ctrl); jerr != nil {
				continue
			}
			switch ctrl.Type {
			case "end":
				session.End()
			case "abort":
				session.Abort()
				finish(1000, "aborted")
				return
			}
		}
	}
}

type OpenAILiveDeps struct {
	APIKey      string
	Authorize   func(r *http.Request) (VoiceUpgradeAuthResult, error)
	UpstreamURL string
	WSDial      func(ctx context.Context, rawURL string, hdr http.Header) (*ws.Conn, error)
	Logger      *servicelogger.Logger
}

func validOpenAILiveStart(ev map[string]any) bool {
	if t, _ := ev["type"].(string); t != "session.start" {
		return false
	}
	sess, ok := ev["session"].(map[string]any)
	if !ok {
		return false
	}
	if model, _ := sess["model"].(string); model != OpenAILiveModel {
		return false
	}
	del, ok := sess["delegation"].(map[string]any)
	if !ok {
		return false
	}
	delType, _ := del["type"].(string)
	return delType == "client"
}

func NewOpenAILiveUpgradeHandler(deps OpenAILiveDeps) http.Handler {
	slots := NewGatewayConcurrency(liveMaxSessionsPerGateway)
	upstreamURL := strings.TrimSpace(deps.UpstreamURL)
	if upstreamURL == "" {
		upstreamURL = "wss://api.openai.com/v1/live/sessions"
	}
	dialFn := deps.WSDial
	if dialFn == nil {
		dialFn = func(ctx context.Context, rawURL string, hdr http.Header) (*ws.Conn, error) {
			return ws.Dial(ctx, rawURL, ws.DialOptions{Headers: hdr, MaxPayload: liveMaxFrameBytes})
		}
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if deps.Authorize == nil {
			ws.RejectHTTP(w, http.StatusForbidden, "Forbidden")
			return
		}
		auth, err := deps.Authorize(r)
		if err != nil {
			ws.RejectHTTP(w, http.StatusServiceUnavailable, "Service Unavailable")
			return
		}
		claimedGW := r.URL.Query().Get("gatewayId")
		if !auth.OK || claimedGW != auth.GatewayID {
			st := http.StatusForbidden
			if !auth.OK && auth.Status != 0 {
				st = auth.Status
			}
			ws.RejectHTTP(w, st, http.StatusText(st))
			return
		}
		if strings.TrimSpace(deps.APIKey) == "" {
			ws.RejectHTTP(w, http.StatusServiceUnavailable, "Service Unavailable")
			return
		}
		release := slots.Acquire(auth.GatewayID)
		if release == nil {
			ws.RejectHTTP(w, http.StatusServiceUnavailable, "Service Unavailable")
			return
		}
		client, err := ws.Upgrade(w, r, liveMaxFrameBytes)
		if err != nil {
			release()
			ws.RejectHTTP(w, http.StatusBadRequest, "Bad Request")
			return
		}
		go runOpenAILiveBridge(client, deps.APIKey, upstreamURL, dialFn, auth.GatewayID, release, deps.Logger)
	})
}

func runOpenAILiveBridge(
	client *ws.Conn,
	apiKey string,
	upstreamURL string,
	dialFn func(context.Context, string, http.Header) (*ws.Conn, error),
	gatewayID string,
	release func(),
	logger *servicelogger.Logger,
) {
	defer release()

	var (
		mu       sync.Mutex
		closed   bool
		started  bool
		upstream *ws.Conn
		pending  [][]byte
		pendSize int
	)

	finish := func(code int, reason string) {
		mu.Lock()
		if closed {
			mu.Unlock()
			return
		}
		closed = true
		up := upstream
		pending = nil
		mu.Unlock()
		_ = client.WriteClose(code, reason)
		_ = client.Close()
		if up != nil {
			_ = up.WriteClose(1000, "relay closed")
			_ = up.Close()
		}
	}

	sessionTimer := time.AfterFunc(liveMaxSessionDuration, func() {
		finish(1000, "session expired")
	})
	defer sessionTimer.Stop()

	startupTimer := time.AfterFunc(liveStartupTimeout, func() {
		mu.Lock()
		st := started
		mu.Unlock()
		if !st {
			finish(1008, "session start required")
		}
	})
	defer startupTimer.Stop()

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), liveStartupTimeout)
		defer cancel()
		upConn, err := dialFn(ctx, upstreamURL, http.Header{"Authorization": {"Bearer " + apiKey}})
		if err != nil {
			if logger != nil {
				logger.Warn("native OpenAI voice upstream failed", servicelogger.Fields{"gatewayId": gatewayID, "error": err.Error()})
			}
			finish(1011, "OpenAI voice unavailable")
			return
		}
		mu.Lock()
		if closed {
			mu.Unlock()
			_ = upConn.Close()
			return
		}
		upstream = upConn
		backlog := pending
		pending = nil
		pendSize = 0
		mu.Unlock()

		for _, msg := range backlog {
			if werr := upConn.WriteText(msg); werr != nil {
				finish(1011, "OpenAI voice unavailable")
				return
			}
		}

		for {
			op, data, rerr := upConn.ReadMessage()
			if rerr != nil {
				finish(1000, "OpenAI voice closed")
				return
			}
			mu.Lock()
			c := closed
			mu.Unlock()
			if c {
				return
			}
			if op == ws.OpBinary {
				_ = client.WriteBinary(data)
			} else {
				_ = client.WriteText(data)
			}
		}
	}()

	for {
		op, data, err := client.ReadMessage()
		if err != nil {
			finish(1000, "client closed")
			return
		}
		if op == ws.OpBinary {
			finish(1008, "invalid native session")
			return
		}
		var ev map[string]any
		if jerr := json.Unmarshal(data, &ev); jerr != nil {
			finish(1008, "invalid native frame")
			return
		}
		evType, _ := ev["type"].(string)
		mu.Lock()
		wasStarted := started
		if evType == "" || (!wasStarted && !validOpenAILiveStart(ev)) {
			mu.Unlock()
			finish(1008, "invalid native session")
			return
		}
		if wasStarted {
			sess, _ := ev["session"].(map[string]any)
			if evType == "session.start" || (sess != nil && sess["model"] != nil) {
				mu.Unlock()
				finish(1008, "invalid native session")
				return
			}
		}
		started = true
		startupTimer.Stop()
		up := upstream
		if up == nil {
			pendSize += len(data)
			if pendSize > liveMaxPendingBytes {
				mu.Unlock()
				finish(1013, "voice transport overloaded")
				return
			}
			cp := make([]byte, len(data))
			copy(cp, data)
			pending = append(pending, cp)
			mu.Unlock()
			continue
		}
		mu.Unlock()

		if werr := up.WriteText(data); werr != nil {
			finish(1011, "OpenAI voice unavailable")
			return
		}
	}
}

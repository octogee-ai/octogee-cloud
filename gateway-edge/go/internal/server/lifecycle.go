package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/chatproxy"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/edgeroutes"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawcontrol"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/voice"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

const (
	InternalActivitySummaryPath = "/internal/activity-summary"
	InternalLifecyclePostWake   = "/internal/lifecycle/post-wake"
)

type ActivitySummary struct {
	ActiveWebSockets        int64    `json:"activeWebSockets"`
	ActiveControlUISessions int64    `json:"activeControlUISessions"`
	ActiveDesktopStreams    int64    `json:"activeDesktopStreams"`
	ActiveVoiceSessions     int64    `json:"activeVoiceSessions"`
	ActiveExecStreams       int64    `json:"activeExecStreams"`
	ActiveHttpRequests      int64    `json:"activeHttpRequests"`
	LastActivityAtMs        int64    `json:"lastActivityAtMs"`
	Busy                    bool     `json:"busy"`
	BusyReasons             []string `json:"busyReasons"`
}

type PostWakeResult struct {
	OK                       bool `json:"ok"`
	CachesFlushed            bool `json:"cachesFlushed"`
	TokensReloaded           bool `json:"tokensReloaded"`
	ReloadedTokenCount       int  `json:"reloadedTokenCount"`
	DashboardBridgeRefreshed bool `json:"dashboardBridgeRefreshed"`
}

type ActivityTracker struct {
	now                     func() time.Time
	activeWebSockets        atomic.Int64
	activeControlUISessions atomic.Int64
	activeDesktopStreams    atomic.Int64
	activeVoiceSessions     atomic.Int64
	activeExecStreams       atomic.Int64
	activeHttpRequests      atomic.Int64
	lastActivityAtMs        atomic.Int64
}

func NewActivityTracker(now func() time.Time) *ActivityTracker {
	if now == nil {
		now = time.Now
	}
	return &ActivityTracker{now: now}
}

func (a *ActivityTracker) recordActivity() {
	ts := a.now().UnixMilli()
	for {
		cur := a.lastActivityAtMs.Load()
		if ts <= cur {
			return
		}
		if a.lastActivityAtMs.CompareAndSwap(cur, ts) {
			return
		}
	}
}

func (a *ActivityTracker) BeginHTTP() func() {
	a.activeHttpRequests.Add(1)
	a.recordActivity()
	var once sync.Once
	return func() {
		once.Do(func() {
			a.activeHttpRequests.Add(-1)
			a.recordActivity()
		})
	}
}

func (a *ActivityTracker) TrackWS(pathname string, conn *ws.Conn) {
	if conn == nil {
		return
	}
	p := chatproxy.StripGatewayPrefix(pathname)
	isDesktop := p == "/openclaw/desktop/observe" ||
		(strings.HasPrefix(p, "/openclaw/mobile/") && strings.Contains(p, "/desktop/observe")) ||
		strings.HasPrefix(p, edgeroutes.ToolsStreamPrefix)
	isControlUI := !isDesktop && (p == "/openclaw" || strings.HasPrefix(p, "/openclaw/mobile/"))
	isVoice := voice.VoiceWSPathRe.MatchString(p)
	isExec := strings.HasPrefix(p, edgeroutes.TerminalWSPrefix)

	a.activeWebSockets.Add(1)
	if isControlUI {
		a.activeControlUISessions.Add(1)
	}
	if isDesktop {
		a.activeDesktopStreams.Add(1)
	}
	if isVoice {
		a.activeVoiceSessions.Add(1)
	}
	if isExec {
		a.activeExecStreams.Add(1)
	}
	a.recordActivity()

	var once sync.Once
	conn.AddCloseHook(func() {
		once.Do(func() {
			a.activeWebSockets.Add(-1)
			if isControlUI {
				a.activeControlUISessions.Add(-1)
			}
			if isDesktop {
				a.activeDesktopStreams.Add(-1)
			}
			if isVoice {
				a.activeVoiceSessions.Add(-1)
			}
			if isExec {
				a.activeExecStreams.Add(-1)
			}
			a.recordActivity()
		})
	})
}

func (a *ActivityTracker) Summary() ActivitySummary {
	wsCount := a.activeWebSockets.Load()
	ctrlCount := a.activeControlUISessions.Load()
	desktopCount := a.activeDesktopStreams.Load()
	voiceCount := a.activeVoiceSessions.Load()
	execCount := a.activeExecStreams.Load()
	httpCount := a.activeHttpRequests.Load()
	if wsCount < 0 {
		wsCount = 0
	}
	if ctrlCount < 0 {
		ctrlCount = 0
	}
	if desktopCount < 0 {
		desktopCount = 0
	}
	if voiceCount < 0 {
		voiceCount = 0
	}
	if execCount < 0 {
		execCount = 0
	}
	if httpCount < 0 {
		httpCount = 0
	}

	reasons := make([]string, 0, 4)
	if wsCount > 0 || ctrlCount > 0 || httpCount > 0 {
		reasons = append(reasons, "edge_ws")
	}
	if desktopCount > 0 {
		reasons = append(reasons, "desktop_stream")
	}
	if voiceCount > 0 {
		reasons = append(reasons, "voice_session")
	}
	if execCount > 0 {
		reasons = append(reasons, "exec_process")
	}
	busy := wsCount > 0 || ctrlCount > 0 || desktopCount > 0 || voiceCount > 0 || execCount > 0 || httpCount > 0
	return ActivitySummary{
		ActiveWebSockets:        wsCount,
		ActiveControlUISessions: ctrlCount,
		ActiveDesktopStreams:    desktopCount,
		ActiveVoiceSessions:     voiceCount,
		ActiveExecStreams:       execCount,
		ActiveHttpRequests:      httpCount,
		LastActivityAtMs:        a.lastActivityAtMs.Load(),
		Busy:                    busy,
		BusyReasons:             reasons,
	}
}

func isActivityExemptPath(rawPath string) bool {
	switch rawPath {
	case InternalActivitySummaryPath, InternalLifecyclePostWake, "/health", "/api/health", "/metrics", "/healthz":
		return true
	}
	return chatproxy.StripGatewayPrefix(rawPath) == "/healthz"
}

func (s *Server) handleActivitySummary(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		auth.WriteJSONError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(s.activity.Summary())
}

func (s *Server) handlePostWake(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		auth.WriteJSONError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	// 1. Flush monotonic, authorization, ticket, and TokenReview caches.
	auth.FlushGlobalCaches()
	if s.tokenReviewer != nil {
		s.tokenReviewer.Flush()
	}
	if s.brokeredIDProv != nil {
		s.brokeredIDProv.Flush()
	}
	if s.controlAuthCache != nil {
		s.controlAuthCache.Flush()
	}
	if s.controlSurface != nil {
		s.controlSurface.FlushCaches()
	}
	if s.cfg.ChatProxy != nil {
		s.cfg.ChatProxy.FlushCaches()
	}
	if s.cfg.TerminalRouter != nil {
		s.cfg.TerminalRouter.FlushCaches()
	}
	if s.cfg.ToolSurface != nil {
		s.cfg.ToolSurface.FlushCaches()
	}
	if s.cfg.VMEgressRouter != nil {
		s.cfg.VMEgressRouter.FlushCaches()
	}
	if s.cfg.VMPasskeysRouter != nil {
		s.cfg.VMPasskeysRouter.FlushCaches()
	}

	// 2. Reload projected SA token files from disk.
	reloadedCount := auth.ReloadProjectedTokens(s.getenv)

	// 3. Synchronously refresh dashboard_bridge.capability.json when enabled.
	bridgeRefreshed := false
	if s.dashboardEnabled {
		s.mu.Lock()
		hb := s.capabilityHB
		s.mu.Unlock()
		var refreshErr error
		if hb != nil {
			refreshErr = hb.RefreshNow()
		} else {
			refreshErr = openclawcontrol.PublishCapabilityOnce(s.getenv, "")
		}
		if refreshErr != nil {
			s.logger.Error("post-wake dashboard capability refresh failed", map[string]any{"error": refreshErr.Error()})
			auth.WriteJSONError(w, http.StatusInternalServerError, "dashboard bridge capability refresh failed")
			return
		}
		bridgeRefreshed = true
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(PostWakeResult{
		OK:                       true,
		CachesFlushed:            true,
		TokensReloaded:           true,
		ReloadedTokenCount:       reloadedCount,
		DashboardBridgeRefreshed: bridgeRefreshed,
	})
}

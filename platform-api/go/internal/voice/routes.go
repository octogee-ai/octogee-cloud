package voice

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/jstext"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/publicroutes"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

const (
	talkTicketPurpose  = "voice-ws"
	voiceGrantTTL      = 30 * time.Minute
	voiceGrantMaxTurns = 256
	voiceTicketTTL     = 30 * time.Second
	flagVoiceTalk      = publicroutes.FeatureFlagKey("release-voice-talk")
)

var (
	mmIDRe       = regexp.MustCompile(`^[a-z0-9]{26}$`)
	grantTokenRe = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	gwIDValidRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
)

type VoicePostFunc func(ctx context.Context, asAgent bool, message string, props map[string]any) (map[string]any, error)

type VoiceChannelScope struct {
	UID              string        `json:"uid"`
	AgentID          string        `json:"agentId"`
	CallerMMUserID   string        `json:"callerMmUserId"`
	AgentMMUserID    string        `json:"-"`
	NativeInterrupt  bool          `json:"nativeInterrupt"`
	Post             VoicePostFunc `json:"-"`
	GatewayID        string        `json:"gatewayId"`
	WorkspaceSlug    string        `json:"workspaceSlug,omitempty"`
	OwnerUID         string        `json:"ownerUid,omitempty"`
	ChannelID        string        `json:"channelId"`
	ThreadRootPostID string        `json:"threadRootPostId,omitempty"`
	SessionKey       string        `json:"sessionKey,omitempty"`
}

type VoiceRoutesDeps struct {
	Store               VoiceRoutesStore
	FeaturePolicy       *publicroutes.FeaturePolicy
	Catalog             VoiceCatalog
	VerifyToken         middleware.TokenVerifier
	ResolveChannel      func(ctx context.Context, uid, channelID string) (*VoiceChannelScope, error)
	ResolveConversation func(ctx context.Context, uid, channelID, threadRootPostID string) (*VoiceChannelScope, error)
	APIPublicURL        string
	TicketLimiter       *middleware.RateLimiter
	PreviewLimiter      *middleware.RateLimiter
	Now                 func() time.Time
	Logger              *servicelogger.Logger
}

type VoiceRoutesStore interface {
	CreateGatewayTicket(ctx context.Context, ticket platformstate.GatewayTicket) error
	GetGatewayTicket(ctx context.Context, ticketID string) (*platformstate.GatewayTicket, error)
	UpdateGrant(ctx context.Context, id string, change func(*platformstate.GatewayTicket) error) error
}

type PlatformStateVoiceStore struct {
	Store *platformstate.Store
}

func evaluateVoiceTalkAccess(ctx context.Context, policy *publicroutes.FeaturePolicy, user middleware.AuthUser, logCtx string) string {
	subj := publicroutes.FeatureSubject{UID: user.UID, IsAdmin: user.IsAdmin, WorkspaceSlug: user.WorkspaceSlug}
	if publicroutes.FeatureFlagBypassedForAdmin(flagVoiceTalk, subj) {
		return "enabled"
	}
	if policy == nil {
		return "disabled"
	}
	return policy.Evaluate(ctx, flagVoiceTalk, subj, logCtx).State
}

func respondVoiceDenied(w http.ResponseWriter, access string) {
	if access == "unavailable" {
		server.WriteError(w, http.StatusServiceUnavailable, "feature_evaluation_unavailable")
		return
	}
	server.WriteError(w, http.StatusForbidden, "voice_talk_disabled")
}

func NewPublicVoiceHandler(deps VoiceRoutesDeps) http.Handler {
	mux := http.NewServeMux()
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	apiPublic := strings.TrimSpace(deps.APIPublicURL)
	if apiPublic == "" {
		apiPublic = strings.TrimSpace(os.Getenv("API_PUBLIC_URL"))
	}

	contextHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, ok := middleware.AuthUserFromContext(r.Context())
		if !ok || user.UID == "" {
			server.WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if acc := evaluateVoiceTalkAccess(r.Context(), deps.FeaturePolicy, user, "voice-context"); acc != "enabled" {
			respondVoiceDenied(w, acc)
			return
		}
		chID := r.PathValue("channelId")
		if !mmIDRe.MatchString(chID) {
			server.WriteError(w, http.StatusBadRequest, "invalid_voice_conversation")
			return
		}
		if deps.ResolveChannel == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "voice_conversation_unavailable")
			return
		}
		scope, err := deps.ResolveChannel(r.Context(), user.UID, chID)
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "voice_context_failed")
			return
		}
		if scope == nil {
			server.WriteError(w, http.StatusForbidden, "voice_conversation_forbidden")
			return
		}
		if scope.ChannelID != chID {
			server.WriteError(w, http.StatusInternalServerError, "invalid channel scope")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"gatewayId": scope.GatewayID,
			"channelId": scope.ChannelID,
		})
	})

	ticketHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, ok := middleware.AuthUserFromContext(r.Context())
		if !ok || user.UID == "" {
			server.WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if acc := evaluateVoiceTalkAccess(r.Context(), deps.FeaturePolicy, user, "voice-ticket"); acc != "enabled" {
			respondVoiceDenied(w, acc)
			return
		}
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_voice_conversation")
			return
		}
		for k := range body {
			if k != "channelId" && k != "threadRootPostId" {
				server.WriteError(w, http.StatusBadRequest, "invalid_voice_conversation")
				return
			}
		}
		chID, _ := body["channelId"].(string)
		rootID, _ := body["threadRootPostId"].(string)
		if !mmIDRe.MatchString(chID) {
			server.WriteError(w, http.StatusBadRequest, "invalid_voice_conversation")
			return
		}
		if _, hasRoot := body["threadRootPostId"]; hasRoot && !mmIDRe.MatchString(rootID) {
			server.WriteError(w, http.StatusBadRequest, "invalid_voice_conversation")
			return
		}
		if deps.ResolveConversation == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "voice_conversation_unavailable")
			return
		}
		scope, err := deps.ResolveConversation(r.Context(), user.UID, chID, rootID)
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "voice_ticket_failed")
			return
		}
		if scope == nil {
			server.WriteError(w, http.StatusForbidden, "voice_conversation_forbidden")
			return
		}
		if scope.ChannelID != chID || !mmIDRe.MatchString(scope.ThreadRootPostID) || (rootID != "" && scope.ThreadRootPostID != rootID) {
			server.WriteError(w, http.StatusInternalServerError, "voice scope mismatch")
			return
		}
		ticketStr := server.NewTicketID()
		if deps.Store == nil {
			server.WriteError(w, 503, "voice_conversation_unavailable")
			return
		}
		if err := deps.Store.CreateGatewayTicket(r.Context(), platformstate.GatewayTicket{
			TicketID: ticketStr, UID: user.UID, GatewayID: scope.GatewayID, ExpiresAt: nowFn().Add(voiceTicketTTL).UnixMilli(),
			Grant: map[string]any{"purpose": talkTicketPurpose, "payload": map[string]any{
				"workspaceSlug": scope.WorkspaceSlug, "ownerUid": scope.OwnerUID, "channelId": scope.ChannelID, "threadRootPostId": scope.ThreadRootPostID, "sessionKey": scope.SessionKey,
			}},
		}); err != nil {
			if errors.Is(err, errQuota) {
				w.Header().Set("Retry-After", "300")
				server.WriteError(w, 429, "voice_ticket_quota_exceeded")
				return
			}
			if errors.Is(err, errLimit) {
				server.WriteError(w, 429, "too_many_voice_tickets")
				return
			}
			server.WriteError(w, 500, "ticket_store_failed")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"wsTicket":         ticketStr,
			"proxyUrl":         apiPublic,
			"gatewayId":        scope.GatewayID,
			"threadRootPostId": scope.ThreadRootPostID,
		})
	})

	voicesHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, ok := middleware.AuthUserFromContext(r.Context())
		if !ok || user.UID == "" {
			server.WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if acc := evaluateVoiceTalkAccess(r.Context(), deps.FeaturePolicy, user, "voice-catalog"); acc != "enabled" {
			respondVoiceDenied(w, acc)
			return
		}
		if deps.Catalog == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "voice_catalog_unavailable")
			return
		}
		cat, err := deps.Catalog.List(r.Context())
		if err != nil {
			server.WriteError(w, http.StatusBadGateway, "voice_catalog_failed")
			return
		}
		w.Header().Set("Cache-Control", "private, max-age=60")
		server.WriteJSON(w, http.StatusOK, cat)
	})

	previewHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, ok := middleware.AuthUserFromContext(r.Context())
		if !ok || user.UID == "" {
			server.WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if acc := evaluateVoiceTalkAccess(r.Context(), deps.FeaturePolicy, user, "voice-preview"); acc != "enabled" {
			respondVoiceDenied(w, acc)
			return
		}
		if deps.Catalog == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "voice_catalog_unavailable")
			return
		}
		body, _ := server.ReadJSONMap(r)
		v, _ := body["voice"].(string)
		if !IsTalkVoiceID(v) {
			server.WriteError(w, http.StatusBadRequest, "invalid_voice")
			return
		}
		name, _ := body["name"].(string)
		name = jstext.Truncate(name, voicePreviewNameMax)
		wav, err := deps.Catalog.Preview(r.Context(), v, name)
		if err != nil {
			var catErr *VoiceCatalogError
			var ttsErr *TTSUpstreamError
			status := http.StatusBadGateway
			if errors.As(err, &catErr) {
				status = catErr.Status
			} else if errors.As(err, &ttsErr) && ttsErr.Status == http.StatusServiceUnavailable {
				status = http.StatusServiceUnavailable
			}
			server.WriteError(w, status, err.Error())
			return
		}
		w.Header().Set("Content-Type", "audio/wav")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(wav)
	})

	wrap := func(lim *middleware.RateLimiter, h http.Handler) http.Handler {
		if lim != nil {
			h = lim.Middleware("user", h)
		}
		return middleware.LimitAuthenticationFailures(middleware.RequireAuthenticatedUser(deps.VerifyToken, h))
	}
	mux.Handle("GET /context/{channelId}", wrap(nil, contextHandler))
	mux.Handle("POST /ticket", wrap(deps.TicketLimiter, ticketHandler))
	mux.Handle("GET /voices", wrap(nil, voicesHandler))
	mux.Handle("POST /preview", wrap(deps.PreviewLimiter, previewHandler))
	return mux
}

type VoiceConversationDeps struct {
	Store               VoiceRoutesStore
	ResolveConversation func(ctx context.Context, uid, channelID, threadRootPostID string) (*VoiceChannelScope, error)
	Now                 func() time.Time
}

func voiceGrantHash(voiceGrant string) (string, bool) {
	if !grantTokenRe.MatchString(voiceGrant) {
		return "", false
	}
	sum := sha256.Sum256([]byte(voiceGrant))
	return hex.EncodeToString(sum[:]), true
}

func NewVoiceConversationHandler(deps VoiceConversationDeps) http.Handler {
	mux := http.NewServeMux()
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	mux.HandleFunc("POST /conversation", func(w http.ResponseWriter, r *http.Request) {
		bound, ok := middleware.BoundTenantFromContext(r.Context())
		body, err := server.ReadJSONMap(r)
		if !ok || bound.Kind != "gateway" || err != nil {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		gwID, _ := body["gatewayId"].(string)
		uid, _ := body["uid"].(string)
		chID, _ := body["channelId"].(string)
		rootID, _ := body["threadRootPostId"].(string)
		if !gwIDValidRe.MatchString(gwID) || gwID != bound.GatewayID || uid == "" || len(uid) > 128 || strings.Contains(uid, "/") || !mmIDRe.MatchString(chID) || !mmIDRe.MatchString(rootID) {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		if deps.ResolveConversation == nil {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		scope, err := deps.ResolveConversation(r.Context(), uid, chID, rootID)
		if err != nil || scope == nil || scope.GatewayID != gwID {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		server.WriteJSON(w, http.StatusOK, scope)
	})

	for _, op := range []string{"bind", "end", "turn", "archive"} {
		mux.HandleFunc("POST /"+op, func(w http.ResponseWriter, r *http.Request) { deps.grantOperation(w, r, op, nowFn) })
	}
	return mux
}

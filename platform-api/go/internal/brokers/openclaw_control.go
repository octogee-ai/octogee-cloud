package brokers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

const OpenClawControlSessionTTLMs = 60 * 60 * 1000

var controlUUIDRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

type OpenClawControlStore interface {
	GetGatewayRoot(ctx context.Context, gatewayID string) (*platformstate.GatewayRoot, error)
	GetControlTicket(ctx context.Context, ticketHash string) (*platformstate.ControlTicket, error)
	MarkControlTicketRedeemed(ctx context.Context, ticketHash string, redeemedAt int64) error
	GetControlSession(ctx context.Context, sessionHash string) (*platformstate.ControlSession, error)
	PutControlSession(ctx context.Context, cs platformstate.ControlSession) error
	GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error)
	GetWorkspace(ctx context.Context, slug string) (*platformstate.WorkspaceRecord, error)
}

type OpenClawControlDeps struct {
	Store            OpenClawControlStore
	LoadProfile      func(ctx context.Context, uid string) (map[string]any, error)
	AuthorizeChannel func(ctx context.Context, uid, channelID, workspaceSlug string) (map[string]any, error)
	ListChannels     func(ctx context.Context, workspaceSlug string) (map[string]any, error)
	Now              func() time.Time
}

func sha256ControlHash(val string) string {
	sum := sha256.Sum256([]byte(val))
	return hex.EncodeToString(sum[:])
}

func boundControlGateway(w http.ResponseWriter, r *http.Request, body map[string]any) (middleware.BoundTenant, string, bool) {
	bound, ok := middleware.BoundTenantFromContext(r.Context())
	if !ok || bound.Kind != "gateway" {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return middleware.BoundTenant{}, "", false
	}
	claimedGW := strings.TrimSpace(stringValue(body["gatewayId"]))
	revisionID := strings.TrimSpace(stringValue(body["revisionId"]))
	if claimedGW != bound.GatewayID || revisionID == "" {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return middleware.BoundTenant{}, "", false
	}
	return bound, revisionID, true
}

func NewOpenClawControlBrokerHandler(deps OpenClawControlDeps) http.Handler {
	mux := http.NewServeMux()
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	mux.HandleFunc("POST /redeem", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid-request")
			return
		}
		bound, revisionID, ok := boundControlGateway(w, r, body)
		if !ok {
			return
		}
		ticketVal := strings.TrimSpace(stringValue(body["ticket"]))
		sessionID := strings.TrimSpace(stringValue(body["sessionId"]))
		if ticketVal == "" || !controlUUIDRe.MatchString(sessionID) {
			server.WriteError(w, http.StatusBadRequest, "invalid-request")
			return
		}
		root, err := deps.Store.GetGatewayRoot(r.Context(), bound.GatewayID)
		if err != nil || root == nil || root.GatewayClass != "isolated" || root.DesiredStatus != "running" {
			server.WriteError(w, http.StatusForbidden, "capability-disabled")
			return
		}
		nowMs := nowFn().UnixMilli()
		ticketHash := sha256ControlHash(ticketVal)
		ticket, err := deps.Store.GetControlTicket(r.Context(), ticketHash)
		if err != nil || ticket == nil || ticket.GatewayID != bound.GatewayID || ticket.RedeemedAt != nil || ticket.ExpiresAt <= nowMs {
			server.WriteError(w, http.StatusUnauthorized, "ticket-invalid")
			return
		}
		if err := deps.Store.MarkControlTicketRedeemed(r.Context(), ticketHash, nowMs); err != nil {
			server.WriteError(w, http.StatusUnauthorized, "ticket-invalid")
			return
		}
		workspaceSlug, _ := ticket.Grant["workspaceSlug"].(string)
		sessionHash := sha256ControlHash(sessionID)
		grant := map[string]any{
			"workspaceSlug": workspaceSlug,
			"revisionId":    revisionID,
		}
		if err := deps.Store.PutControlSession(r.Context(), platformstate.ControlSession{
			SessionHash: sessionHash,
			UID:         ticket.UID,
			GatewayID:   bound.GatewayID,
			CreatedAt:   &nowMs,
			ExpiresAt:   nowMs + OpenClawControlSessionTTLMs,
			Grant:       grant,
		}); err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "session_create_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"authorized":    true,
			"uid":           ticket.UID,
			"gatewayId":     bound.GatewayID,
			"workspaceSlug": workspaceSlug,
		})
	})

	authorizeSession := func(w http.ResponseWriter, r *http.Request, body map[string]any) (*platformstate.ControlSession, string, bool) {
		bound, revisionID, ok := boundControlGateway(w, r, body)
		if !ok {
			return nil, "", false
		}
		sessionID := strings.TrimSpace(stringValue(body["sessionId"]))
		if !controlUUIDRe.MatchString(sessionID) {
			server.WriteError(w, http.StatusBadRequest, "invalid-request")
			return nil, "", false
		}
		root, err := deps.Store.GetGatewayRoot(r.Context(), bound.GatewayID)
		if err != nil || root == nil || root.GatewayClass != "isolated" || root.DesiredStatus != "running" {
			server.WriteError(w, http.StatusForbidden, "capability-disabled")
			return nil, "", false
		}
		sessionHash := sha256ControlHash(sessionID)
		cs, err := deps.Store.GetControlSession(r.Context(), sessionHash)
		nowMs := nowFn().UnixMilli()
		if err != nil || cs == nil || cs.GatewayID != bound.GatewayID || cs.ExpiresAt <= nowMs {
			server.WriteError(w, http.StatusUnauthorized, "session-invalid")
			return nil, "", false
		}
		if csRev, _ := cs.Grant["revisionId"].(string); csRev != "" && csRev != revisionID {
			server.WriteError(w, http.StatusUnauthorized, "session-invalid")
			return nil, "", false
		}
		user, err := deps.Store.GetUser(r.Context(), cs.UID)
		if err != nil || user == nil || user.Gateway == nil || user.Gateway.GatewayID != bound.GatewayID {
			server.WriteError(w, http.StatusForbidden, "assignment-missing")
			return nil, "", false
		}
		ws, _ := cs.Grant["workspaceSlug"].(string)
		return cs, ws, true
	}

	mux.HandleFunc("POST /authorize", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid-request")
			return
		}
		cs, ws, ok := authorizeSession(w, r, body)
		if !ok {
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"authorized":    true,
			"uid":           cs.UID,
			"gatewayId":     cs.GatewayID,
			"workspaceSlug": ws,
		})
	})

	mux.HandleFunc("POST /profile", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid-request")
			return
		}
		cs, ws, ok := authorizeSession(w, r, body)
		if !ok {
			return
		}
		if deps.LoadProfile != nil {
			prof, err := deps.LoadProfile(r.Context(), cs.UID)
			if err != nil {
				server.WriteError(w, http.StatusServiceUnavailable, "profile_unavailable")
				return
			}
			server.WriteJSON(w, http.StatusOK, prof)
			return
		}
		u, _ := deps.Store.GetUser(r.Context(), cs.UID)
		var displayName any
		var persona any
		if u != nil {
			displayName = u.DisplayName
			persona = u.Persona
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"uid":           cs.UID,
			"workspaceSlug": ws,
			"displayName":   displayName,
			"persona":       persona,
		})
	})

	mux.HandleFunc("POST /mattermost/authorize", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid-request")
			return
		}
		cs, ws, ok := authorizeSession(w, r, body)
		if !ok {
			return
		}
		chID := strings.TrimSpace(stringValue(body["channelId"]))
		if !mmPostIDRe.MatchString(chID) {
			server.WriteError(w, http.StatusBadRequest, "invalid-request")
			return
		}
		if deps.AuthorizeChannel == nil {
			server.WriteJSON(w, http.StatusOK, map[string]any{"authorized": true, "channelId": chID})
			return
		}
		res, err := deps.AuthorizeChannel(r.Context(), cs.UID, chID, ws)
		if err != nil || res == nil {
			server.WriteError(w, http.StatusNotFound, "channel-unavailable")
			return
		}
		server.WriteJSON(w, http.StatusOK, res)
	})

	mux.HandleFunc("POST /mattermost/channels", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid-request")
			return
		}
		_, ws, ok := authorizeSession(w, r, body)
		if !ok {
			return
		}
		if deps.ListChannels == nil {
			server.WriteJSON(w, http.StatusOK, map[string]any{"channels": []any{}})
			return
		}
		res, err := deps.ListChannels(r.Context(), ws)
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "channels_unavailable")
			return
		}
		server.WriteJSON(w, http.StatusOK, res)
	})

	return mux
}

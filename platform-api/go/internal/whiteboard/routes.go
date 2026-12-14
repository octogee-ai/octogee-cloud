package whiteboard

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/ws"
)

const DefaultMaxPayloadBytes = int64(1024 * 1024)

type TargetResolution struct {
	OK     bool
	Status int
	Error  string
	Reason string
}

type TargetResolver func(ctx context.Context, slug, projectSlug, callerUID, callerWorkspaceSlug, access string) (TargetResolution, error)

type TicketRouterDeps struct {
	Tickets       *TicketStore
	ResolveTarget TargetResolver
	VerifyToken   middleware.TokenVerifier
}

func NewTicketHandler(deps TicketRouterDeps) http.Handler {
	mux := http.NewServeMux()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "Missing slug or project")
			return
		}
		slug, _ := body["slug"].(string)
		project, _ := body["project"].(string)
		slug = strings.TrimSpace(slug)
		project = strings.TrimSpace(project)
		if slug == "" || project == "" {
			server.WriteError(w, http.StatusBadRequest, "Missing slug or project")
			return
		}
		user, ok := middleware.AuthUserFromContext(r.Context())
		if !ok || user.UID == "" {
			server.WriteError(w, http.StatusUnauthorized, "Unauthenticated")
			return
		}
		if deps.ResolveTarget == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "target resolver unavailable")
			return
		}
		writable := true
		res, err := deps.ResolveTarget(r.Context(), slug, project, user.UID, user.WorkspaceSlug, "write")
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "internal_error")
			return
		}
		if !res.OK && res.Status == http.StatusConflict {
			writable = false
			res, err = deps.ResolveTarget(r.Context(), slug, project, user.UID, user.WorkspaceSlug, "read")
			if err != nil {
				server.WriteError(w, http.StatusInternalServerError, "internal_error")
				return
			}
		}
		if !res.OK {
			payload := map[string]any{"error": res.Error}
			if res.Reason != "" {
				payload["reason"] = res.Reason
			}
			status := res.Status
			if status == 0 {
				status = http.StatusForbidden
			}
			server.WriteJSON(w, status, payload)
			return
		}

		issued := deps.Tickets.Issue(WsSession{
			WorkspaceSlug: slug,
			ProjectSlug:   project,
			UID:           user.UID,
			Writable:      writable,
		})
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"ticket":    issued.Ticket,
			"wsPath":    WhiteboardWSPrefix + issued.Ticket,
			"expiresAt": issued.ExpiresAt,
			"writable":  writable,
		})
	})

	if deps.VerifyToken != nil {
		mux.Handle("POST /whiteboard/ticket", middleware.RequireAuthenticatedUser(deps.VerifyToken, h))
	} else {
		mux.Handle("POST /whiteboard/ticket", h)
	}
	return mux
}

type UpgradeHandlerDeps struct {
	Tickets        *TicketStore
	Server         *CrdtServer
	AllowedOrigins []string
	MaxPayload     int64
	Logger         *servicelogger.Logger
}

func isAllowedLocalhostOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "http" {
		return false
	}
	host := u.Hostname()
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func isOriginAllowed(origin string, allowed map[string]struct{}) bool {
	if origin == "" {
		return true
	}
	if _, ok := allowed[origin]; ok {
		return true
	}
	return isAllowedLocalhostOrigin(origin)
}

func NewUpgradeHandler(deps UpgradeHandlerDeps) http.Handler {
	allowed := make(map[string]struct{}, len(deps.AllowedOrigins))
	for _, o := range deps.AllowedOrigins {
		trimmed := strings.TrimSpace(strings.TrimRight(o, "/"))
		if trimmed != "" {
			allowed[trimmed] = struct{}{}
		}
	}
	maxPayload := deps.MaxPayload
	if maxPayload <= 0 {
		maxPayload = DefaultMaxPayloadBytes
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := strings.TrimSpace(r.Header.Get("Origin"))
		if !isOriginAllowed(origin, allowed) {
			if deps.Logger != nil {
				deps.Logger.Warn("whiteboard upgrade rejected: origin", servicelogger.Fields{
					"origin": origin,
					"path":   r.URL.Path,
				})
			}
			ws.RejectHTTP(w, http.StatusForbidden, "Forbidden")
			return
		}
		ticket := ExtractWhiteboardTicket(r.URL.Path)
		session, ok := func() (WsSession, bool) {
			if ticket == "" {
				return WsSession{}, false
			}
			return deps.Tickets.Redeem(ticket)
		}()
		if !ok {
			if deps.Logger != nil {
				deps.Logger.Warn("whiteboard upgrade rejected: ticket", servicelogger.Fields{
					"path": r.URL.Path,
				})
			}
			ws.RejectHTTP(w, http.StatusUnauthorized, "Unauthorized")
			return
		}
		conn, err := ws.Upgrade(w, r, maxPayload)
		if err != nil {
			ws.RejectHTTP(w, http.StatusBadRequest, "Bad Request")
			return
		}
		go deps.Server.AttachSocket(conn, session)
	})
}

package publicroutes

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

const stepUpMaxAuthAgeSeconds = int64(300)

type StepUpAuthStore interface {
	GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error)
}

type StepUpAuthDeps struct {
	Store       StepUpAuthStore
	VerifyToken middleware.TokenVerifier
	Limiter     *middleware.RateLimiter
	Now         func() time.Time
}

func NewStepUpAuthHandler(deps StepUpAuthDeps) http.Handler {
	mux := http.NewServeMux()
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		user, ok := middleware.AuthUserFromContext(r.Context())
		if !ok || user.UID == "" {
			server.WriteError(w, http.StatusUnauthorized, "unauthorized", "Authentication required")
			return
		}
		var req struct {
			GatewayID string `json:"gatewayId"`
		}
		if r.Body != nil {
			raw, err := io.ReadAll(io.LimitReader(r.Body, 4096))
			if err != nil {
				server.WriteError(w, http.StatusBadRequest, "invalid_request")
				return
			}
			if trimmed := strings.TrimSpace(string(raw)); trimmed != "" {
				if err := json.Unmarshal([]byte(trimmed), &req); err != nil {
					server.WriteError(w, http.StatusBadRequest, "invalid_request")
					return
				}
			}
		}

		nowUnix := nowFn().Unix()
		if user.AuthTime == nil {
			server.WriteError(w, http.StatusForbidden, "step_up_required", "Recent authentication (auth_time < 5m) required")
			return
		}
		age := nowUnix - *user.AuthTime
		if age >= stepUpMaxAuthAgeSeconds || *user.AuthTime > nowUnix+30 {
			server.WriteError(w, http.StatusForbidden, "step_up_required", "Recent authentication (auth_time < 5m) required")
			return
		}

		if deps.Store == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "store_unavailable")
			return
		}
		rec, err := deps.Store.GetUser(r.Context(), user.UID)
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "store_unavailable", "User lookup unavailable")
			return
		}
		if rec == nil || !UserAllowsInteractive(rec) {
			server.WriteError(w, http.StatusForbidden, "account_inactive", "Account is not active")
			return
		}
		if gwID := strings.TrimSpace(req.GatewayID); gwID != "" {
			if rec.Gateway == nil || rec.Gateway.GatewayID != gwID {
				server.WriteError(w, http.StatusForbidden, "gateway_ownership_mismatch", "Gateway is not assigned to authenticated user")
				return
			}
		}

		server.WriteJSON(w, http.StatusOK, map[string]any{
			"authorized": true,
			"uid":        user.UID,
			"authTime":   *user.AuthTime,
		})
	})

	wrapped := http.Handler(h)
	if deps.Limiter != nil {
		wrapped = deps.Limiter.Middleware("step-up", wrapped)
	}
	wrapped = middleware.LimitAuthenticationFailures(middleware.RequireAuthenticatedUser(deps.VerifyToken, wrapped))
	mux.Handle("POST /", wrapped)
	return mux
}

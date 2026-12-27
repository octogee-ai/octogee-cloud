package publicroutes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

const (
	stepUpMaxAuthAgeSeconds = int64(300)
	stepUpMaxBodyBytes      = 4096
)

type StepUpAuthStore interface {
	GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error)
}

type StepUpAuthDeps struct {
	Store       StepUpAuthStore
	VerifyToken middleware.TokenVerifier
	Limiter     *middleware.RateLimiter
	Now         func() time.Time
}

func parseStepUpGatewayID(raw []byte) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return "", err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return "", errors.New("request body must be a JSON object")
	}

	seenKeys := make(map[string]struct{})
	var gatewayID string
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return "", err
		}
		key, ok := keyTok.(string)
		if !ok {
			return "", errors.New("expected JSON object key")
		}
		lowerKey := strings.ToLower(key)
		if _, dup := seenKeys[lowerKey]; dup {
			return "", errors.New("duplicate or case-colliding key")
		}
		seenKeys[lowerKey] = struct{}{}

		if lowerKey == "gatewayid" {
			if key != "gatewayId" {
				return "", errors.New("non-canonical gatewayId key")
			}
			valTok, err := dec.Token()
			if err != nil {
				return "", err
			}
			if valTok == nil {
				continue
			}
			s, ok := valTok.(string)
			if !ok {
				return "", errors.New("gatewayId must be a string")
			}
			gatewayID = s
			continue
		}
		return "", errors.New("unknown request field")
	}
	endTok, err := dec.Token()
	if err != nil {
		return "", err
	}
	if d, ok := endTok.(json.Delim); !ok || d != '}' {
		return "", errors.New("unterminated JSON object")
	}
	if _, err := dec.Token(); err != io.EOF {
		return "", errors.New("trailing data after JSON object")
	}
	return gatewayID, nil
}

func isFreshStepUpAuthTime(authTime *int64, nowUnix int64) bool {
	if authTime == nil {
		return false
	}
	t := *authTime
	return t > nowUnix-stepUpMaxAuthAgeSeconds && t <= nowUnix+30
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
		var reqGatewayID string
		if r.Body != nil {
			raw, err := io.ReadAll(io.LimitReader(r.Body, stepUpMaxBodyBytes+1))
			if err != nil {
				server.WriteError(w, http.StatusBadRequest, "invalid_request")
				return
			}
			if len(raw) > stepUpMaxBodyBytes {
				server.WriteError(w, http.StatusRequestEntityTooLarge, "payload_too_large")
				return
			}
			parsedGatewayID, err := parseStepUpGatewayID(raw)
			if err != nil {
				server.WriteError(w, http.StatusBadRequest, "invalid_request")
				return
			}
			reqGatewayID = parsedGatewayID
		}

		if !isFreshStepUpAuthTime(user.AuthTime, nowFn().Unix()) {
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
		if !isFreshStepUpAuthTime(user.AuthTime, nowFn().Unix()) {
			server.WriteError(w, http.StatusForbidden, "step_up_required", "Recent authentication (auth_time < 5m) required")
			return
		}
		if rec == nil || !UserAllowsInteractive(rec) {
			server.WriteError(w, http.StatusForbidden, "account_inactive", "Account is not active")
			return
		}
		if gwID := strings.TrimSpace(reqGatewayID); gwID != "" {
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

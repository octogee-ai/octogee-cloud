package middleware

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

type AuthUser struct {
	UID           string
	Email         string
	Name          string
	WorkspaceSlug string
	IsAdmin       bool
	AuthTime      *int64
}

type authUserCtxKey struct{}

func WithAuthUser(ctx context.Context, user AuthUser) context.Context {
	return context.WithValue(ctx, authUserCtxKey{}, user)
}

func AuthUserFromContext(ctx context.Context) (AuthUser, bool) {
	if ctx == nil {
		return AuthUser{}, false
	}
	u, ok := ctx.Value(authUserCtxKey{}).(AuthUser)
	return u, ok
}

type TokenVerifier func(ctx context.Context, bearerToken string) (AuthUser, error)

type UserDocumentLoader func(ctx context.Context, uid string) (map[string]any, error)

type UserIdentityBrokerOptions struct {
	VerifyToken    TokenVerifier
	LoadUser       UserDocumentLoader
	Logger         *servicelogger.Logger
	GatewayLimiter *RateLimiter
	UserLimiter    *RateLimiter
}

func ExtractBearerToken(r *http.Request) string {
	raw := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(raw) < 7 {
		return ""
	}
	if !strings.EqualFold(raw[:7], "Bearer ") {
		return ""
	}
	return strings.TrimSpace(raw[7:])
}

func RequireAuthenticatedUser(verifier TokenVerifier, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := ExtractBearerToken(r)
		if token == "" {
			server.WriteError(w, http.StatusUnauthorized, "unauthorized", "Authentication required")
			return
		}
		if verifier == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "auth_unavailable", "Authentication verifier not configured")
			return
		}
		user, err := verifier(r.Context(), token)
		if errors.Is(err, ErrIdentityService) {
			server.WriteError(w, 503, "auth_unavailable")
			return
		}
		if err != nil || strings.TrimSpace(user.UID) == "" {
			server.WriteError(w, http.StatusUnauthorized, "unauthorized", "Invalid authentication token")
			return
		}
		markAuthenticated(r.Context())
		ctx := WithAuthUser(r.Context(), user)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func NewRemoteUserIdentityVerifier(endpoint, serviceKey string, client *http.Client) TokenVerifier {
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	target := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	return func(ctx context.Context, bearerToken string) (AuthUser, error) {
		if target == "" {
			return AuthUser{}, errors.New("user identity endpoint not configured")
		}
		payload, _ := json.Marshal(map[string]string{"token": bearerToken})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(payload))
		if err != nil {
			return AuthUser{}, err
		}
		req.Header.Set("Content-Type", "application/json")
		if serviceKey != "" {
			req.Header.Set("X-Internal-Service-Key", serviceKey)
		}
		resp, err := client.Do(req)
		if err != nil {
			return AuthUser{}, err
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return AuthUser{}, err
		}
		if resp.StatusCode != http.StatusOK {
			return AuthUser{}, errors.New("token rejected by identity provider")
		}
		var out struct {
			UID           string `json:"uid"`
			Email         string `json:"email"`
			Name          string `json:"name"`
			WorkspaceSlug string `json:"workspaceSlug"`
			IsAdmin       bool   `json:"isAdmin"`
			AuthTime      *int64 `json:"authTime"`
		}
		if err := json.Unmarshal(raw, &out); err != nil || out.UID == "" {
			return AuthUser{}, errors.New("malformed identity response")
		}
		return AuthUser{
			UID:           out.UID,
			Email:         out.Email,
			Name:          out.Name,
			WorkspaceSlug: out.WorkspaceSlug,
			IsAdmin:       out.IsAdmin,
			AuthTime:      out.AuthTime,
		}, nil
	}
}

func NewUserIdentityBrokerHandler(opts UserIdentityBrokerOptions) http.Handler {
	mux := http.NewServeMux()
	verify := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		bound, ok := BoundTenantFromContext(r.Context())
		if !ok || bound.Kind != "gateway" {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		claimed, _ := body["gatewayId"].(string)
		if claimed != bound.GatewayID {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		user, ok := AuthUserFromContext(r.Context())
		if !ok || user.UID == "" {
			server.WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		var doc map[string]any
		if opts.LoadUser != nil {
			doc, err = opts.LoadUser(r.Context(), user.UID)
			if err != nil {
				if opts.Logger != nil {
					opts.Logger.ErrorContext(r.Context(), "[user-identity-broker] user lookup failed", servicelogger.Fields{
						"gatewayId": bound.GatewayID,
						"error":     err.Error(),
					})
				}
				server.WriteError(w, http.StatusServiceUnavailable, "Authentication lookup unavailable")
				return
			}
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"uid":      user.UID,
			"authTime": user.AuthTime,
			"user":     doc,
		})
	})

	h := http.Handler(verify)
	if opts.UserLimiter != nil {
		h = opts.UserLimiter.Middleware("user", h)
	}
	h = RequireAuthenticatedUser(opts.VerifyToken, h)
	if opts.GatewayLimiter != nil {
		h = opts.GatewayLimiter.Middleware("gateway", h)
	}
	mux.Handle("POST /verify", h)
	mux.Handle("POST /internal/user-identity/verify", h)
	return mux
}

func DefaultTokenVerifierFromEnv(client *http.Client) TokenVerifier {
	if url := strings.TrimSpace(os.Getenv("USER_IDENTITY_VERIFY_URL")); url != "" {
		return NewRemoteUserIdentityVerifier(url, strings.TrimSpace(os.Getenv("INTERNAL_SERVICE_KEY")), client)
	}
	return nil
}

func ConstantTimeBearerEquals(presented, expected string) bool {
	if presented == "" || expected == "" {
		return false
	}
	macA := sha256.Sum256([]byte(presented))
	macB := sha256.Sum256([]byte(expected))
	return hmac.Equal(macA[:], macB[:])
}

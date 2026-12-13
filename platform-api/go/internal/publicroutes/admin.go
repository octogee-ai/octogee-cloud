package publicroutes

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

const (
	defaultFreeTierModelRef     = "platform-openai/gpt-6-luna"
	defaultOpsAgentModelRef     = "platform-openrouter/openai/gpt-6-luna"
	defaultUserAgentModelRef    = "platform-openai/gpt-6.1-terra"
	defaultUserAgentFallbackRef = "platform-openrouter/z-ai/glm-5.2"
)

var (
	googleConnectCapabilities = []string{"calendar", "gmail", "drive", "drive-full", "tasks", "contacts"}
	googleConnectStages       = map[string]bool{"off": true, "allowlist": true, "on": true}
)

type CatalogModelEntry struct {
	Ref      string `json:"ref"`
	Label    string `json:"label"`
	Provider string `json:"provider"`
}

var PlatformModelCatalog = []CatalogModelEntry{
	{Ref: "anthropic/claude-fable-5-1", Label: "Claude Fable 5.1", Provider: "anthropic"},
	{Ref: "anthropic/claude-opus-5", Label: "Claude Opus 5", Provider: "anthropic"},
	{Ref: "anthropic/claude-sonnet-5", Label: "Claude Sonnet 5", Provider: "anthropic"},
	{Ref: "anthropic/claude-opus-4-8", Label: "Claude Opus 4.8", Provider: "anthropic"},
	{Ref: "anthropic/claude-sonnet-4-6", Label: "Claude Sonnet 4.6", Provider: "anthropic"},
	{Ref: "anthropic/claude-haiku-4-5", Label: "Claude Haiku 4.5", Provider: "anthropic"},
	{Ref: "platform-openai/gpt-6-luna", Label: "GPT-6 Luna", Provider: "openai"},
	{Ref: "platform-openai/gpt-6.1-terra", Label: "GPT-6.1 Terra", Provider: "openai"},
	{Ref: "platform-openai/gpt-6.1-sol", Label: "GPT-6.1 Sol", Provider: "openai"},
	{Ref: "platform-openai/gpt-6-astra", Label: "GPT-6 Astra", Provider: "openai"},
	{Ref: "platform-openai/gpt-5.6-sol", Label: "GPT-5.6 Sol", Provider: "openai"},
	{Ref: "platform-openai/gpt-5.6-terra", Label: "GPT-5.6 Terra", Provider: "openai"},
	{Ref: "platform-openai/gpt-5.6-luna", Label: "GPT-5.6 Luna", Provider: "openai"},
	{Ref: "platform-openai/gpt-5.4-mini", Label: "GPT-5.4 Mini", Provider: "openai"},
	{Ref: "platform-meta/muse-ember-1.0", Label: "Muse Ember (max)", Provider: "meta"},
	{Ref: "platform-openrouter/openai/gpt-6-luna", Label: "OpenRouter GPT-6 Luna", Provider: "openrouter"},
	{Ref: "platform-openrouter/z-ai/glm-5.2", Label: "GLM 5.2", Provider: "openrouter"},
	{Ref: "platform-openrouter/deepseek/deepseek-v4-pro", Label: "DeepSeek V4 Pro", Provider: "openrouter"},
	{Ref: "platform-openrouter/x-ai/grok-4.6", Label: "Grok 4.6", Provider: "openrouter"},
	{Ref: "platform-openrouter/google/gemini-3.8-flash", Label: "Gemini 3.8 Flash", Provider: "openrouter"},
	{Ref: "platform-vertex/gemini-3.1-flash-lite", Label: "Gemini 3.1 Flash Lite", Provider: "vertex"},
	{Ref: "platform-vertex/gemini-3.5-flash-lite", Label: "Gemini 3.5 Flash Lite", Provider: "vertex"},
	{Ref: "platform-vertex/gemini-3-flash-preview", Label: "Gemini 3 Flash Preview", Provider: "vertex"},
}

type AdminStore interface {
	VerifiedDeploymentTarget(ctx context.Context) (string, error)
	GetPlatformConfig(ctx context.Context, key string) (*platformstate.PlatformConfigEntry, error)
	PutPlatformConfig(ctx context.Context, key string, value map[string]any, updatedBy string, updatedAt any) error
}

type AdminDeps struct {
	Store       AdminStore
	VerifyToken middleware.TokenVerifier
	Logger      *servicelogger.Logger
	Limiter     *middleware.RateLimiter
	Now         func() time.Time
}

type AdminPlatformStateAdapter struct {
	Store *platformstate.Store
	Pool  *pgxpool.Pool
}

func (a *AdminPlatformStateAdapter) VerifiedDeploymentTarget(ctx context.Context) (string, error) {
	target := strings.TrimSpace(os.Getenv("DEPLOYMENT_TARGET_ID"))
	if target == "" || a.Pool == nil {
		return "", errors.New("deployment target unavailable")
	}
	if err := platformstate.AssertDeploymentTarget(ctx, a.Pool, target, platformstate.DefaultSchema); err != nil {
		return "", err
	}
	return target, nil
}

func (a *AdminPlatformStateAdapter) GetPlatformConfig(ctx context.Context, key string) (*platformstate.PlatformConfigEntry, error) {
	return a.Store.Config.GetPlatformConfig(ctx, key)
}

func (a *AdminPlatformStateAdapter) PutPlatformConfig(ctx context.Context, key string, value map[string]any, updatedBy string, updatedAt any) error {
	return a.Store.Config.PutPlatformConfig(ctx, key, value, updatedBy, updatedAt)
}

func isCatalogModelRef(ref string) bool {
	if ref == "" {
		return false
	}
	for _, entry := range PlatformModelCatalog {
		if entry.Ref == ref {
			return true
		}
	}
	return false
}

func isOpsModelRef(ref string) bool {
	for _, entry := range PlatformModelCatalog {
		if entry.Ref == ref && entry.Provider == "openrouter" {
			return true
		}
	}
	return false
}

func opsCatalog() []CatalogModelEntry {
	var out []CatalogModelEntry
	for _, entry := range PlatformModelCatalog {
		if entry.Provider == "openrouter" {
			out = append(out, entry)
		}
	}
	return out
}

func requireAdminMiddleware(verify middleware.TokenVerifier, limiter *middleware.RateLimiter, next http.Handler) http.Handler {
	adminCheck := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		user, ok := middleware.AuthUserFromContext(r.Context())
		if !ok || user.UID == "" {
			server.WriteError(w, http.StatusUnauthorized, "unauthorized", "Authentication required")
			return
		}
		if !user.IsAdmin {
			server.WriteError(w, http.StatusForbidden, "Admin access required")
			return
		}
		next.ServeHTTP(w, r)
	})
	h := http.Handler(adminCheck)
	if limiter != nil {
		h = limiter.Middleware("admin", h)
	}
	return middleware.RequireAuthenticatedUser(verify, h)
}

func NewAdminHandler(deps AdminDeps) http.Handler {
	mux := http.NewServeMux()
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	mux.HandleFunc("GET /identity", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		user, _ := middleware.AuthUserFromContext(r.Context())
		if !user.IsAdmin || user.UID == "" {
			server.WriteError(w, http.StatusForbidden, "Admin access required")
			return
		}
		targetID, err := deps.Store.VerifiedDeploymentTarget(r.Context())
		if err != nil {
			if deps.Logger != nil {
				deps.Logger.Error("Admin identity deployment verification failed", servicelogger.Fields{"error": err.Error()})
			}
			server.WriteError(w, http.StatusServiceUnavailable, "Admin deployment verification unavailable")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"uid":                user.UID,
			"role":               "admin",
			"deploymentTargetId": targetID,
		})
	})

	mux.HandleFunc("GET /platform-config", func(w http.ResponseWriter, r *http.Request) {
		entry, err := deps.Store.GetPlatformConfig(r.Context(), "models")
		if err != nil {
			var malformed *platformstate.MalformedRecordError
			if errors.As(err, &malformed) {
				server.WriteError(w, http.StatusConflict, "platform_config_invalid")
				return
			}
			server.WriteError(w, http.StatusInternalServerError, "platform_config_read_failed")
			return
		}
		val := map[string]any{}
		if entry != nil && entry.Value != nil {
			val = entry.Value
		}
		freeTier := defaultFreeTierModelRef
		if raw, ok := val["freeTierModelRef"].(string); ok && isCatalogModelRef(raw) {
			freeTier = raw
		}
		opsAgent := defaultOpsAgentModelRef
		if raw, ok := val["opsAgentModelRef"].(string); ok && isOpsModelRef(raw) {
			opsAgent = raw
		}
		builder := defaultUserAgentModelRef
		if raw, ok := val["builderAgentModelRef"].(string); ok && isCatalogModelRef(raw) {
			builder = raw
		}
		var fallback any = defaultUserAgentFallbackRef
		if fbRaw, exists := val["builderAgentFallbackModelRef"]; exists {
			if fbRaw == nil {
				fallback = nil
			} else if s, ok := fbRaw.(string); ok && isCatalogModelRef(s) {
				fallback = s
			}
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"freeTierModelRef":                    freeTier,
			"defaultFreeTierModelRef":             defaultFreeTierModelRef,
			"opsAgentModelRef":                    opsAgent,
			"defaultOpsAgentModelRef":             defaultOpsAgentModelRef,
			"builderAgentModelRef":                builder,
			"defaultBuilderAgentModelRef":         defaultUserAgentModelRef,
			"builderAgentFallbackModelRef":        fallback,
			"defaultBuilderAgentFallbackModelRef": defaultUserAgentFallbackRef,
			"catalog":                             PlatformModelCatalog,
			"opsCatalog":                          opsCatalog(),
		})
	})

	mux.HandleFunc("PUT /platform-config", func(w http.ResponseWriter, r *http.Request) {
		user, _ := middleware.AuthUserFromContext(r.Context())
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_model_ref")
			return
		}
		freeTier, _ := body["freeTierModelRef"].(string)
		opsAgent, _ := body["opsAgentModelRef"].(string)
		builder, _ := body["builderAgentModelRef"].(string)
		if !isCatalogModelRef(freeTier) || !isOpsModelRef(opsAgent) || !isCatalogModelRef(builder) {
			server.WriteError(w, http.StatusBadRequest, "invalid_model_ref")
			return
		}
		var fallback any
		if fbRaw, exists := body["builderAgentFallbackModelRef"]; exists && fbRaw != nil {
			s, ok := fbRaw.(string)
			if !ok || !isCatalogModelRef(s) {
				server.WriteError(w, http.StatusBadRequest, "invalid_model_ref")
				return
			}
			fallback = s
		}
		stored := map[string]any{
			"freeTierModelRef":             freeTier,
			"opsAgentModelRef":             opsAgent,
			"builderAgentModelRef":         builder,
			"builderAgentFallbackModelRef": fallback,
		}
		if err := deps.Store.PutPlatformConfig(r.Context(), "models", stored, user.UID, nowFn().UnixMilli()); err != nil {
			server.WriteError(w, http.StatusInternalServerError, "platform_config_write_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"ok":                           true,
			"freeTierModelRef":             freeTier,
			"opsAgentModelRef":             opsAgent,
			"builderAgentModelRef":         builder,
			"builderAgentFallbackModelRef": fallback,
		})
	})

	mux.HandleFunc("GET /platform-connect-config", func(w http.ResponseWriter, r *http.Request) {
		entry, err := deps.Store.GetPlatformConfig(r.Context(), "connect")
		if err != nil {
			var malformed *platformstate.MalformedRecordError
			if errors.As(err, &malformed) {
				server.WriteError(w, http.StatusConflict, "connect_config_invalid")
				return
			}
			server.WriteError(w, http.StatusInternalServerError, "platform_config_read_failed")
			return
		}
		cfg := defaultConnectConfig()
		if entry != nil && entry.Value != nil {
			cfg = entry.Value
		}
		server.WriteJSON(w, http.StatusOK, cfg)
	})

	mux.HandleFunc("PUT /platform-connect-config", func(w http.ResponseWriter, r *http.Request) {
		user, _ := middleware.AuthUserFromContext(r.Context())
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_connect_config")
			return
		}
		stagesRaw, ok := body["googleStages"].(map[string]any)
		if !ok || len(stagesRaw) != len(googleConnectCapabilities) {
			server.WriteError(w, http.StatusBadRequest, "invalid_connect_config")
			return
		}
		stages := make(map[string]string, len(googleConnectCapabilities))
		for _, capKey := range googleConnectCapabilities {
			st, ok := stagesRaw[capKey].(string)
			if !ok || !googleConnectStages[st] {
				server.WriteError(w, http.StatusBadRequest, "invalid_connect_config")
				return
			}
			stages[capKey] = st
		}
		var uids []string
		if rawUIDs, hasUIDs := body["googleAllowlistUids"]; hasUIDs {
			arr, ok := rawUIDs.([]any)
			if !ok {
				server.WriteError(w, http.StatusBadRequest, "invalid_connect_config")
				return
			}
			for _, item := range arr {
				s, ok := item.(string)
				if !ok {
					server.WriteError(w, http.StatusBadRequest, "invalid_connect_config")
					return
				}
				s = strings.TrimSpace(s)
				if s != "" {
					uids = append(uids, s)
				}
			}
		} else {
			existing, err := deps.Store.GetPlatformConfig(r.Context(), "connect")
			if err == nil && existing != nil && existing.Value != nil {
				if arr, ok := existing.Value["googleAllowlistUids"].([]any); ok {
					for _, item := range arr {
						if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
							uids = append(uids, strings.TrimSpace(s))
						}
					}
				}
			}
		}
		if uids == nil {
			uids = []string{}
		}
		stored := map[string]any{
			"googleStages":        stages,
			"googleAllowlistUids": uids,
		}
		if err := deps.Store.PutPlatformConfig(r.Context(), "connect", stored, user.UID, nowFn().UnixMilli()); err != nil {
			server.WriteError(w, http.StatusInternalServerError, "platform_config_write_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"ok":                  true,
			"googleStages":        stages,
			"googleAllowlistUids": uids,
		})
	})

	return requireAdminMiddleware(deps.VerifyToken, deps.Limiter, mux)
}

func defaultConnectConfig() map[string]any {
	stages := make(map[string]string, len(googleConnectCapabilities))
	for _, c := range googleConnectCapabilities {
		stages[c] = "off"
	}
	return map[string]any{
		"googleStages":        stages,
		"googleAllowlistUids": []string{},
	}
}

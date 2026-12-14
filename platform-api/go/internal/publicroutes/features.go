package publicroutes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

type FeatureFlagKey string

const (
	FlagOpenClawDashboard  FeatureFlagKey = "release-openclaw-dashboard"
	FlagAgentImport        FeatureFlagKey = "release-agent-import"
	FlagAgentExport        FeatureFlagKey = "release-agent-export"
	FlagBuilderGateway     FeatureFlagKey = "release-builder-gateway"
	FlagObsidianConnection FeatureFlagKey = "release-obsidian-connection"
	FlagWorkspaceSharing   FeatureFlagKey = "release-workspace-sharing"
	FlagProjectRepoSource  FeatureFlagKey = "release-project-repo-source"
	FlagVoiceTalk          FeatureFlagKey = "release-voice-talk"
	FlagCoachReadiness     FeatureFlagKey = "release-coach-readiness"
)

var AllFeatureFlagKeys = []FeatureFlagKey{
	FlagOpenClawDashboard,
	FlagAgentImport,
	FlagAgentExport,
	FlagBuilderGateway,
	FlagObsidianConnection,
	FlagWorkspaceSharing,
	FlagProjectRepoSource,
	FlagVoiceTalk,
	FlagCoachReadiness,
}

func IsKnownFeatureFlagKey(key string) bool {
	for _, k := range AllFeatureFlagKeys {
		if string(k) == key {
			return true
		}
	}
	return false
}

type FeatureSubject struct {
	UID            string `json:"uid"`
	IsAdmin        bool   `json:"isAdmin"`
	WorkspaceSlug  string `json:"workspaceSlug,omitempty"`
	GatewayClass   string `json:"gatewayClass,omitempty"`
	GatewayProfile string `json:"gatewayProfile,omitempty"`
}

func FeatureFlagBypassedForAdmin(key FeatureFlagKey, subject FeatureSubject) bool {
	if !subject.IsAdmin {
		return false
	}
	return key == FlagProjectRepoSource || key == FlagVoiceTalk
}

type FeatureDecision struct {
	State  string
	Value  bool
	Reason string
}

type FeatureFlagProvider interface {
	Evaluate(ctx context.Context, subject FeatureSubject, keys []FeatureFlagKey) (map[FeatureFlagKey]bool, error)
}

type DisabledFeatureFlagProvider struct{}

func (DisabledFeatureFlagProvider) Evaluate(_ context.Context, _ FeatureSubject, keys []FeatureFlagKey) (map[FeatureFlagKey]bool, error) {
	out := make(map[FeatureFlagKey]bool, len(keys))
	for _, k := range keys {
		out[k] = false
	}
	return out, nil
}

type StaticFeatureFlagProvider struct {
	enabled map[FeatureFlagKey]bool
}

func NewStaticFeatureFlagProvider(keys []FeatureFlagKey) *StaticFeatureFlagProvider {
	m := make(map[FeatureFlagKey]bool, len(keys))
	for _, k := range keys {
		m[k] = true
	}
	return &StaticFeatureFlagProvider{enabled: m}
}

func (p *StaticFeatureFlagProvider) Evaluate(_ context.Context, _ FeatureSubject, keys []FeatureFlagKey) (map[FeatureFlagKey]bool, error) {
	out := make(map[FeatureFlagKey]bool, len(keys))
	for _, k := range keys {
		out[k] = p.enabled[k]
	}
	return out, nil
}

type RemoteFeatureFlagProvider struct {
	Endpoint   string
	ServiceKey string
	Client     *http.Client
}

func (p *RemoteFeatureFlagProvider) Evaluate(ctx context.Context, subject FeatureSubject, keys []FeatureFlagKey) (map[FeatureFlagKey]bool, error) {
	client := p.Client
	if client == nil {
		client = http.DefaultClient
	}
	keyStrs := make([]string, len(keys))
	for i, k := range keys {
		keyStrs[i] = string(k)
	}
	body, err := json.Marshal(map[string]any{
		"subject": subject,
		"keys":    keyStrs,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.Endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.ServiceKey != "" {
		req.Header.Set("X-Internal-Service-Key", p.ServiceKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("feature provider HTTP %d", resp.StatusCode)
	}
	var parsed struct {
		Flags map[string]bool `json:"flags"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	out := make(map[FeatureFlagKey]bool, len(keys))
	for _, k := range keys {
		out[k] = parsed.Flags[string(k)]
	}
	return out, nil
}

func ConfiguredFeatureFlagProvider(getenv func(string) string) (FeatureFlagProvider, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	raw := getenv("ENABLED_FEATURE_FLAGS")
	if raw == "" {
		return DisabledFeatureFlagProvider{}, nil
	}
	var enabled []FeatureFlagKey
	var unknown []string
	for _, part := range strings.Split(raw, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		if !IsKnownFeatureFlagKey(trimmed) {
			unknown = append(unknown, trimmed)
			continue
		}
		enabled = append(enabled, FeatureFlagKey(trimmed))
	}
	if len(unknown) > 0 {
		return nil, fmt.Errorf("ENABLED_FEATURE_FLAGS names unknown feature flags: %s", strings.Join(unknown, ", "))
	}
	return NewStaticFeatureFlagProvider(enabled), nil
}

type FeaturePolicy struct {
	provider FeatureFlagProvider
	timeout  time.Duration
	logger   *servicelogger.Logger
}

func NewFeaturePolicy(provider FeatureFlagProvider, timeout time.Duration, logger *servicelogger.Logger) *FeaturePolicy {
	if provider == nil {
		provider = DisabledFeatureFlagProvider{}
	}
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	return &FeaturePolicy{
		provider: provider,
		timeout:  timeout,
		logger:   logger,
	}
}

func FeaturePolicyFromEnv(getenv func(string) string, logger *servicelogger.Logger) (*FeaturePolicy, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	timeout := 2 * time.Second
	if remoteURL := strings.TrimSpace(getenv("PRODUCT_FEATURE_FLAGS_URL")); remoteURL != "" {
		reqTimeout := 2 * time.Second
		if rawMs := strings.TrimSpace(getenv("PRODUCT_FEATURE_FLAGS_REQUEST_TIMEOUT_MS")); rawMs != "" {
			if ms, err := strconv.Atoi(rawMs); err == nil && ms > 0 {
				reqTimeout = time.Duration(ms) * time.Millisecond
			}
		}
		provider := &RemoteFeatureFlagProvider{
			Endpoint:   remoteURL,
			ServiceKey: strings.TrimSpace(getenv("INTERNAL_SERVICE_KEY")),
		}
		return NewFeaturePolicy(provider, reqTimeout+500*time.Millisecond, logger), nil
	}
	provider, err := ConfiguredFeatureFlagProvider(getenv)
	if err != nil {
		return nil, err
	}
	return NewFeaturePolicy(provider, timeout, logger), nil
}

func (fp *FeaturePolicy) Evaluate(ctx context.Context, key FeatureFlagKey, subject FeatureSubject, evalCtx string) FeatureDecision {
	res := fp.EvaluateMany(ctx, []FeatureFlagKey{key}, subject, evalCtx)
	return res[key]
}

func (fp *FeaturePolicy) UserVisibleDecisions(ctx context.Context, subject FeatureSubject, evalCtx string) map[FeatureFlagKey]FeatureDecision {
	return fp.EvaluateMany(ctx, AllFeatureFlagKeys, subject, evalCtx)
}

func (fp *FeaturePolicy) EvaluateMany(ctx context.Context, keys []FeatureFlagKey, subject FeatureSubject, evalCtx string) map[FeatureFlagKey]FeatureDecision {
	out := make(map[FeatureFlagKey]FeatureDecision, len(keys))
	var remaining []FeatureFlagKey
	for _, k := range keys {
		if FeatureFlagBypassedForAdmin(k, subject) {
			out[k] = FeatureDecision{State: "enabled", Value: true}
			continue
		}
		remaining = append(remaining, k)
	}
	if len(remaining) == 0 {
		return out
	}
	evalContext, cancel := context.WithTimeout(ctx, fp.timeout)
	defer cancel()
	values, err := fp.provider.Evaluate(evalContext, subject, remaining)
	if err != nil {
		reason := "provider_error"
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(evalContext.Err(), context.DeadlineExceeded) {
			reason = "timeout"
		}
		if fp.logger != nil {
			fp.logger.ErrorContext(ctx, "Feature flag evaluation failed", servicelogger.Fields{
				"context": evalCtx,
				"reason":  reason,
				"error":   err.Error(),
			})
		}
		for _, k := range remaining {
			out[k] = FeatureDecision{State: "unavailable", Value: false, Reason: reason}
		}
		return out
	}
	for _, k := range remaining {
		if values[k] {
			out[k] = FeatureDecision{State: "enabled", Value: true}
		} else {
			out[k] = FeatureDecision{State: "disabled", Value: false}
		}
	}
	return out
}

type FeaturesDeps struct {
	Policy      *FeaturePolicy
	VerifyToken middleware.TokenVerifier
	RequireUser func(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error)
	RateLimiter *middleware.RateLimiter
}

func NewFeaturesHandler(deps FeaturesDeps) http.Handler {
	mux := http.NewServeMux()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, ok := middleware.AuthUserFromContext(r.Context())
		if !ok || user.UID == "" {
			server.WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if deps.RequireUser != nil {
			rec, err := deps.RequireUser(r.Context(), user.UID)
			if err != nil {
				server.WriteError(w, http.StatusServiceUnavailable, "account_lookup_unavailable")
				return
			}
			if rec == nil || !UserAllowsInteractive(rec) {
				server.WriteError(w, http.StatusForbidden, "account_inactive")
				return
			}
			if user.WorkspaceSlug == "" && rec.Slug != nil {
				user.WorkspaceSlug = *rec.Slug
			}
		}
		subj := FeatureSubject{
			UID:           user.UID,
			IsAdmin:       user.IsAdmin,
			WorkspaceSlug: user.WorkspaceSlug,
		}
		decisions := deps.Policy.UserVisibleDecisions(r.Context(), subj, "pwa-snapshot")
		flags := make(map[string]bool, len(AllFeatureFlagKeys))
		for _, k := range AllFeatureFlagKeys {
			d := decisions[k]
			if d.State == "unavailable" {
				server.WriteError(w, http.StatusServiceUnavailable, "feature_evaluation_unavailable")
				return
			}
			flags[string(k)] = d.State == "enabled"
		}
		w.Header().Set("Cache-Control", "no-store")
		server.WriteJSON(w, http.StatusOK, map[string]any{"flags": flags})
	})

	wrapped := http.Handler(h)
	if deps.RateLimiter != nil {
		wrapped = deps.RateLimiter.Middleware("user", wrapped)
	}
	wrapped = middleware.RequireAuthenticatedUser(deps.VerifyToken, wrapped)
	mux.Handle("GET /", wrapped)
	return mux
}

func UserAllowsInteractive(u *platformstate.PlatformUserRecord) bool {
	if u == nil {
		return false
	}
	if u.AccountLifecycle == nil {
		return true
	}
	return u.AccountLifecycle.Status == "" || u.AccountLifecycle.Status == "active"
}

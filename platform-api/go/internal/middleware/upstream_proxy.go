package middleware

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/k8sauth"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

const (
	VerifiedTenantHeader    = "x-octogee-verified-tenant"
	VerifiedTenantSigHeader = "x-octogee-verified-tenant-sig"
	defaultProxyTimeout     = 30 * time.Second
	minRouteTimeoutMs       = 1000
	maxRouteTimeoutMs       = 300000
)

var hopByHopHeaders = map[string]struct{}{
	"connection":          {},
	"keep-alive":          {},
	"proxy-authenticate":  {},
	"proxy-authorization": {},
	"te":                  {},
	"trailers":            {},
	"transfer-encoding":   {},
	"upgrade":             {},
}

type InternalUpstreamRoute struct {
	Prefix    string   `json:"prefix"`
	Upstream  string   `json:"upstream"`
	Policy    string   `json:"policy"`
	Actors    []string `json:"actors,omitempty"`
	TimeoutMs int      `json:"timeoutMs,omitempty"`
}

type VerifiedTenantPayload struct {
	BoundTenant BoundTenant `json:"boundTenant"`
	Method      string      `json:"method"`
	Path        string      `json:"path"`
	Iat         int64       `json:"iat"`
}

type InternalUpstreamProxyOptions struct {
	Routes     []InternalUpstreamRoute
	SigningKey string
	Timeout    time.Duration
	Now        func() time.Time
	Transport  http.RoundTripper
	Logger     *servicelogger.Logger
}

func SignVerifiedTenantHeaders(tenant BoundTenant, method, path string, iat int64, signingKey string) (headerVal, sigVal string, err error) {
	if signingKey == "" {
		return "", "", errors.New("INTERNAL_PROXY_SIGNING_KEY is required to sign verified tenant headers")
	}
	payload := VerifiedTenantPayload{
		BoundTenant: tenant,
		Method:      strings.ToUpper(method),
		Path:        path,
		Iat:         iat,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", "", err
	}
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, []byte(signingKey))
	_, _ = mac.Write([]byte(encoded))
	return encoded, hex.EncodeToString(mac.Sum(nil)), nil
}

func ParseInternalUpstreamRoutes(raw string) ([]InternalUpstreamRoute, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var parsed []InternalUpstreamRoute
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil, fmt.Errorf("Invalid INTERNAL_UPSTREAM_ROUTES JSON: %w", err)
	}
	out := make([]InternalUpstreamRoute, 0, len(parsed))
	for idx, entry := range parsed {
		prefix := strings.TrimSpace(entry.Prefix)
		if prefix == "" || strings.ContainsAny(prefix, "?#") || strings.Contains(prefix, "..") {
			return nil, fmt.Errorf("INTERNAL_UPSTREAM_ROUTES[%d].prefix is invalid", idx)
		}
		normalizedPrefix := NormalizeTenantPolicyPath(prefix)
		if !strings.HasPrefix(normalizedPrefix, "/internal/") || len(normalizedPrefix) <= len("/internal/") {
			return nil, fmt.Errorf("INTERNAL_UPSTREAM_ROUTES[%d].prefix must live under /internal/", idx)
		}
		if normalizedPrefix == "/internal/platform" || strings.HasPrefix(normalizedPrefix, "/internal/platform/") {
			return nil, fmt.Errorf("INTERNAL_UPSTREAM_ROUTES[%d].prefix cannot override /internal/platform", idx)
		}
		u, err := url.Parse(strings.TrimSpace(entry.Upstream))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
			return nil, fmt.Errorf("INTERNAL_UPSTREAM_ROUTES[%d].upstream is invalid", idx)
		}
		if entry.Policy != "self-scoped-gateway" && entry.Policy != "platform-only" {
			return nil, fmt.Errorf("INTERNAL_UPSTREAM_ROUTES[%d].policy must be self-scoped-gateway or platform-only", idx)
		}
		if len(entry.Actors) > 0 {
			if entry.Policy != "platform-only" {
				return nil, fmt.Errorf("INTERNAL_UPSTREAM_ROUTES[%d].actors is only valid for platform-only routes", idx)
			}
			for _, actor := range entry.Actors {
				if !slices.Contains(PlatformActors, actor) {
					return nil, fmt.Errorf("INTERNAL_UPSTREAM_ROUTES[%d].actors contains unknown actor %q", idx, actor)
				}
			}
		}
		if entry.TimeoutMs != 0 && (entry.TimeoutMs < minRouteTimeoutMs || entry.TimeoutMs > maxRouteTimeoutMs) {
			return nil, fmt.Errorf("INTERNAL_UPSTREAM_ROUTES[%d].timeoutMs must be between %d and %d", idx, minRouteTimeoutMs, maxRouteTimeoutMs)
		}
		u.Path = strings.TrimRight(u.Path, "/")
		out = append(out, InternalUpstreamRoute{
			Prefix:    normalizedPrefix,
			Upstream:  strings.TrimRight(u.String(), "/"),
			Policy:    entry.Policy,
			Actors:    slices.Clone(entry.Actors),
			TimeoutMs: entry.TimeoutMs,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return len(out[i].Prefix) > len(out[j].Prefix)
	})
	return out, nil
}

func MergeInternalUpstreamTenantRoutes(base ProductTenantRoutes, routes []InternalUpstreamRoute) ProductTenantRoutes {
	if len(routes) == 0 {
		return base
	}
	out := ProductTenantRoutes{
		PlatformActorRoutes:    make(map[string][]string, len(base.PlatformActorRoutes)),
		UserTargetedRoutes:     slices.Clone(base.UserTargetedRoutes),
		PlatformOnlyRoutes:     slices.Clone(base.PlatformOnlyRoutes),
		TenantBoundAPIRoutes:   slices.Clone(base.TenantBoundAPIRoutes),
		SelfScopedBrokerRoutes: slices.Clone(base.SelfScopedBrokerRoutes),
	}
	for actor, items := range base.PlatformActorRoutes {
		out.PlatformActorRoutes[actor] = slices.Clone(items)
	}
	for _, route := range routes {
		if route.Policy == "self-scoped-gateway" {
			if !slices.Contains(out.SelfScopedBrokerRoutes, route.Prefix) {
				out.SelfScopedBrokerRoutes = append(out.SelfScopedBrokerRoutes, route.Prefix)
			}
			continue
		}
		if !slices.Contains(out.PlatformOnlyRoutes, route.Prefix) {
			out.PlatformOnlyRoutes = append(out.PlatformOnlyRoutes, route.Prefix)
		}
		actors := route.Actors
		if len(actors) == 0 {
			actors = PlatformActors
		}
		for _, actor := range actors {
			if !slices.Contains(out.PlatformActorRoutes[actor], route.Prefix) {
				out.PlatformActorRoutes[actor] = append(out.PlatformActorRoutes[actor], route.Prefix)
			}
		}
	}
	return out
}

func MatchInternalUpstreamRoute(path string, routes []InternalUpstreamRoute) (InternalUpstreamRoute, bool) {
	normalized := NormalizeTenantPolicyPath(path)
	for _, route := range routes {
		if normalized == route.Prefix || strings.HasPrefix(normalized, route.Prefix+"/") {
			return route, true
		}
	}
	return InternalUpstreamRoute{}, false
}

func StripInboundVerifiedTenantHeaders(r *http.Request) {
	for k := range r.Header {
		if strings.HasPrefix(strings.ToLower(k), VerifiedTenantHeader) {
			delete(r.Header, k)
		}
	}
}

func routeAuthorizedForUpstream(route InternalUpstreamRoute, bound *BoundTenant) bool {
	if bound == nil {
		return false
	}
	if route.Policy == "platform-only" {
		if bound.Kind != "platform" {
			return false
		}
		if len(route.Actors) > 0 && !slices.Contains(route.Actors, bound.Actor) {
			return false
		}
		return true
	}
	return bound.Kind == "gateway"
}

func NewInternalUpstreamProxyMiddleware(opts InternalUpstreamProxyOptions, next http.Handler) (http.Handler, error) {
	routes := slices.Clone(opts.Routes)
	sort.Slice(routes, func(i, j int) bool {
		return len(routes[i].Prefix) > len(routes[j].Prefix)
	})
	if len(routes) > 0 && strings.TrimSpace(opts.SigningKey) == "" {
		return nil, errors.New("INTERNAL_PROXY_SIGNING_KEY is required when INTERNAL_UPSTREAM_ROUTES is configured")
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultProxyTimeout
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	client := &http.Client{
		Transport: opts.Transport,
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		StripInboundVerifiedTenantHeaders(r)
		route, matched := MatchInternalUpstreamRoute(r.URL.Path, routes)
		if !matched {
			if next != nil {
				next.ServeHTTP(w, r)
			}
			return
		}
		bound, ok := BoundTenantFromContext(r.Context())
		if !ok || !routeAuthorizedForUpstream(route, &bound) {
			server.WriteJSON(w, http.StatusForbidden, map[string]any{
				"error": "forbidden: caller is not admitted to internal upstream route",
				"code":  "tenant-enforcement",
			})
			return
		}

		upstreamURL, err := url.Parse(route.Upstream)
		if err != nil {
			server.WriteError(w, http.StatusBadGateway, "upstream_error")
			return
		}
		basePath := strings.TrimRight(upstreamURL.Path, "/")
		targetPath := basePath + r.URL.RequestURI()
		signedHeader, sig, err := SignVerifiedTenantHeaders(bound, r.Method, targetPath, now().Unix(), opts.SigningKey)
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "proxy_sign_error")
			return
		}

		var bodyReader io.Reader
		if r.Body != nil {
			rawBody, err := io.ReadAll(r.Body)
			if err != nil {
				server.WriteError(w, http.StatusBadRequest, "invalid_request_body")
				return
			}
			if len(rawBody) > 0 {
				bodyReader = bytes.NewReader(rawBody)
			}
		}

		targetURL := upstreamURL.Scheme + "://" + upstreamURL.Host + targetPath
		routeTimeout := timeout
		if route.TimeoutMs > 0 {
			routeTimeout = time.Duration(route.TimeoutMs) * time.Millisecond
		}
		ctx, cancel := context.WithTimeout(r.Context(), routeTimeout)
		defer cancel()
		outReq, err := http.NewRequestWithContext(ctx, r.Method, targetURL, bodyReader)
		if err != nil {
			server.WriteError(w, http.StatusBadGateway, "upstream_error")
			return
		}
		for k, vals := range r.Header {
			lk := strings.ToLower(k)
			if _, hop := hopByHopHeaders[lk]; hop {
				continue
			}
			if lk == "host" || lk == k8sauth.K8sSATokenHeader || lk == k8sauth.GatewayCredentialTokenHeader || lk == k8sauth.SidecarBrokerTokenHeader || lk == vmHomeHeader || lk == vmUserIdentityHeader || strings.HasPrefix(lk, VerifiedTenantHeader) {
				continue
			}
			outReq.Header[k] = slices.Clone(vals)
		}
		outReq.Host = upstreamURL.Host
		outReq.Header.Set(VerifiedTenantHeader, signedHeader)
		outReq.Header.Set(VerifiedTenantSigHeader, sig)

		resp, err := client.Do(outReq)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
				server.WriteError(w, http.StatusGatewayTimeout, "upstream_timeout")
				return
			}
			if opts.Logger != nil {
				opts.Logger.ErrorContext(r.Context(), "[internal-upstream-proxy] upstream request failed", servicelogger.Fields{
					"prefix":   route.Prefix,
					"upstream": route.Upstream,
					"error":    err.Error(),
				})
			}
			server.WriteError(w, http.StatusBadGateway, "upstream_error")
			return
		}
		defer resp.Body.Close()

		for k, vals := range resp.Header {
			if _, hop := hopByHopHeaders[strings.ToLower(k)]; hop {
				continue
			}
			// Replace middleware defaults, retaining each upstream value (e.g. Set-Cookie).
			w.Header()[http.CanonicalHeaderKey(k)] = slices.Clone(vals)
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}), nil
}

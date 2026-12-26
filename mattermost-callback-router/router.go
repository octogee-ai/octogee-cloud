package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	defaultMaxBodyBytes     int64 = 64 * 1024
	defaultBodyTimeout            = 10 * time.Second
	defaultMaxResponseBytes int64 = 64 * 1024
	defaultUpstreamTimeout        = 10 * time.Second
)

var (
	errBodyTooLarge    = errors.New("body_too_large")
	errBodyReadTimeout = errors.New("body_read_timeout")
)

var hopHeaders = map[string]struct{}{
	"connection":          {},
	"keep-alive":          {},
	"proxy-authenticate":  {},
	"proxy-authorization": {},
	"te":                  {},
	"trailer":             {},
	"transfer-encoding":   {},
	"upgrade":             {},
}

type routeKind int

const (
	routeCommand routeKind = iota + 1
	routeInteraction
)

type callbackRoute struct {
	kind      routeKind
	gatewayID string
	accountID string
	command   string
}

func rawRequestURI(r *http.Request) string {
	if r.RequestURI != "" {
		return r.RequestURI
	}
	if r.URL != nil {
		return r.URL.RequestURI()
	}
	return ""
}

func parseRoute(rawURL string) (callbackRoute, bool) {
	if !strings.HasPrefix(rawURL, "/") {
		return callbackRoute{}, false
	}
	path := rawURL
	if queryStart := strings.IndexByte(rawURL, '?'); queryStart != -1 {
		path = rawURL[:queryStart]
	}
	if path == controlUICommandPath {
		return callbackRoute{
			kind:    routeCommand,
			command: controlUICommand,
		}, true
	}
	const prefix = "/internal/openclaw/mattermost/"
	if !strings.HasPrefix(path, prefix) {
		return callbackRoute{}, false
	}
	rest := path[len(prefix):]
	gatewayID, afterGateway, ok := strings.Cut(rest, "/")
	if !ok {
		return callbackRoute{}, false
	}
	cleanGatewayID, ok := sanitizeGatewayID(gatewayID)
	if !ok {
		return callbackRoute{}, false
	}
	const mid = "mattermost/interactions/"
	if !strings.HasPrefix(afterGateway, mid) {
		return callbackRoute{}, false
	}
	accountID := afterGateway[len(mid):]
	if strings.ContainsRune(accountID, '/') {
		return callbackRoute{}, false
	}
	cleanAccountID, ok := sanitizeAccountID(accountID)
	if !ok {
		return callbackRoute{}, false
	}
	return callbackRoute{
		kind:      routeInteraction,
		gatewayID: cleanGatewayID,
		accountID: cleanAccountID,
	}, true
}

func readBoundedBody(w http.ResponseWriter, r *http.Request, maxBytes int64, timeout time.Duration) ([]byte, error) {
	rc := http.NewResponseController(w)
	deadlineErr := rc.SetReadDeadline(time.Now().Add(timeout))
	if deadlineErr == nil {
		defer func() {
			_ = rc.SetReadDeadline(time.Time{})
		}()
		limited := io.LimitReader(r.Body, maxBytes+1)
		body, err := io.ReadAll(limited)
		if err != nil {
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				return nil, errBodyReadTimeout
			}
			return nil, err
		}
		if int64(len(body)) > maxBytes {
			return nil, errBodyTooLarge
		}
		return body, nil
	}

	type readResult struct {
		body []byte
		err  error
	}
	done := make(chan readResult, 1)
	go func() {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
		done <- readResult{body: body, err: err}
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res := <-done:
		if res.err != nil {
			return nil, res.err
		}
		if int64(len(res.body)) > maxBytes {
			return nil, errBodyTooLarge
		}
		return res.body, nil
	case <-timer.C:
		_ = r.Body.Close()
		<-done
		return nil, errBodyReadTimeout
	}
}

func connectionNamedHeaders(headers http.Header) map[string]struct{} {
	named := make(map[string]struct{})
	for _, value := range headers.Values("Connection") {
		for _, part := range strings.Split(value, ",") {
			trimmed := strings.ToLower(strings.TrimSpace(part))
			if trimmed != "" {
				named[trimmed] = struct{}{}
			}
		}
	}
	return named
}

func copyRequestHeaders(dst, src http.Header, proof map[string]string) {
	connNamed := connectionNamedHeaders(src)
	for name, values := range src {
		lower := strings.ToLower(name)
		if lower == "host" || lower == "content-length" || strings.HasPrefix(lower, "x-octogee-") {
			continue
		}
		if _, isHop := hopHeaders[lower]; isHop {
			continue
		}
		if _, isConn := connNamed[lower]; isConn {
			continue
		}
		dst[name] = slices.Clone(values)
	}
	for k, v := range proof {
		dst.Set(k, v)
	}
	if _, hasUA := dst["User-Agent"]; !hasUA {
		dst["User-Agent"] = nil
	}
}

func copyResponseHeaders(dst, src http.Header, bodyLength int) {
	connNamed := connectionNamedHeaders(src)
	for name, values := range src {
		lower := strings.ToLower(name)
		if lower == "content-length" {
			continue
		}
		if _, isHop := hopHeaders[lower]; isHop {
			continue
		}
		if _, isConn := connNamed[lower]; isConn {
			continue
		}
		dst[name] = slices.Clone(values)
	}
	dst.Set("Content-Length", strconv.Itoa(bodyLength))
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		encoded = []byte(`{"error":"internal_error"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(encoded)
}

type routerConfig struct {
	namespace        string
	gatewayNamespace string
	signingKey       string
	now              func() time.Time
	resolveVmOrigin  func(string) string
	targetOrigin     func(string) string
	apiOrigin        string
	sleepWake        *sleepWakeClient
	bodyTimeout      time.Duration
	upstreamTimeout  time.Duration
	maxBodyBytes     int64
	maxResponseBytes int64
	transport        http.RoundTripper
	log              func(string, map[string]any)
}

type deliveryPlan struct {
	origin         *url.URL
	fallbackOrigin *url.URL
	path           string
	proofHeaders   map[string]string
	logMeta        map[string]any
}

type callbackRouter struct {
	key                  ed25519.PrivateKey
	now                  func() time.Time
	resolveVmOrigin      func(string) string
	targetOrigin         func(string) string
	fallbackTargetOrigin func(string) string
	apiOrigin            string
	sleepWake            *sleepWakeClient
	bodyTimeout          time.Duration
	upstreamTimeout      time.Duration
	maxBodyBytes         int64
	maxResponseBytes     int64
	client               *http.Client
	log                  func(string, map[string]any)
}

func newAgentControlCallbackRouter(cfg routerConfig) (*callbackRouter, error) {
	key, err := parseSigningKey(cfg.signingKey)
	if err != nil {
		return nil, err
	}
	upstreamTimeout := cfg.upstreamTimeout
	if upstreamTimeout == 0 {
		upstreamTimeout = defaultUpstreamTimeout
	}
	if upstreamTimeout < time.Millisecond {
		return nil, errors.New("invalid agent control upstreamTimeoutMs")
	}
	maxResponseBytes := cfg.maxResponseBytes
	if maxResponseBytes == 0 {
		maxResponseBytes = defaultMaxResponseBytes
	}
	if maxResponseBytes < 1 {
		return nil, errors.New("invalid agent control maxResponseBytes")
	}
	bodyTimeout := cfg.bodyTimeout
	if bodyTimeout <= 0 {
		bodyTimeout = defaultBodyTimeout
	}
	maxBodyBytes := cfg.maxBodyBytes
	if maxBodyBytes <= 0 {
		maxBodyBytes = defaultMaxBodyBytes
	}
	namespace := strings.TrimSpace(cfg.namespace)
	if namespace == "" {
		namespace = "default"
	}
	gatewayNamespace := strings.TrimSpace(cfg.gatewayNamespace)
	if gatewayNamespace == "" {
		gatewayNamespace = namespace
	}
	nowFn := cfg.now
	if nowFn == nil {
		nowFn = time.Now
	}
	clusterServiceOrigin := func(ns string) func(string) string {
		return func(gatewayID string) string {
			return fmt.Sprintf("http://gateway-edge-%s.%s.svc.cluster.local:3001", gatewayID, ns)
		}
	}
	targetOrigin := cfg.targetOrigin
	var fallbackTargetOrigin func(string) string
	if targetOrigin == nil {
		targetOrigin = clusterServiceOrigin(gatewayNamespace)
		if gatewayNamespace != namespace {
			fallbackTargetOrigin = clusterServiceOrigin(namespace)
		}
	}
	apiOrigin := cfg.apiOrigin
	if apiOrigin == "" {
		apiOrigin = fmt.Sprintf("http://octogee-api.%s.svc.cluster.local:3001", namespace)
	}
	transport := cfg.transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	logFn := cfg.log
	if logFn == nil {
		logFn = func(string, map[string]any) {}
	}
	return &callbackRouter{
		key:                  key,
		now:                  nowFn,
		resolveVmOrigin:      cfg.resolveVmOrigin,
		targetOrigin:         targetOrigin,
		fallbackTargetOrigin: fallbackTargetOrigin,
		apiOrigin:            apiOrigin,
		sleepWake:            cfg.sleepWake,
		bodyTimeout:          bodyTimeout,
		upstreamTimeout:      upstreamTimeout,
		maxBodyBytes:         maxBodyBytes,
		maxResponseBytes:     maxResponseBytes,
		client: &http.Client{
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		log: logFn,
	}, nil
}

func (rt *callbackRouter) Close() {
	if rt.sleepWake != nil {
		rt.sleepWake.Close()
	}
}

func (rt *callbackRouter) planDelivery(route callbackRoute, body []byte, timestamp, originOverride string) (deliveryPlan, error) {
	if route.kind == routeCommand {
		origin, err := url.Parse(rt.apiOrigin)
		if err != nil || origin.Scheme == "" || origin.Host == "" {
			return deliveryPlan{}, fmt.Errorf("invalid apiOrigin: %q", rt.apiOrigin)
		}
		return deliveryPlan{
			origin: origin,
			path:   controlUICommandPath,
			proofHeaders: map[string]string{
				"x-octogee-mattermost-command":           route.command,
				"x-octogee-mattermost-command-timestamp": timestamp,
				"x-octogee-mattermost-command-signature": signMattermostCommandRequest(body, route.command, timestamp, rt.key),
			},
			logMeta: map[string]any{"command": route.command},
		}, nil
	}

	rawOrigin := originOverride
	if rawOrigin == "" && rt.resolveVmOrigin != nil {
		rawOrigin = rt.resolveVmOrigin(route.gatewayID)
	}
	var fallbackOrigin *url.URL
	if rawOrigin == "" {
		rawOrigin = rt.targetOrigin(route.gatewayID)
		if rt.fallbackTargetOrigin != nil {
			rawFallback := rt.fallbackTargetOrigin(route.gatewayID)
			if parsedFallback, parseErr := url.Parse(rawFallback); parseErr == nil && parsedFallback.Scheme != "" && parsedFallback.Host != "" {
				fallbackOrigin = parsedFallback
			}
		}
	}
	origin, err := url.Parse(rawOrigin)
	if err != nil || origin.Scheme == "" || origin.Host == "" {
		return deliveryPlan{}, fmt.Errorf("invalid target origin: %q", rawOrigin)
	}
	return deliveryPlan{
		origin:         origin,
		fallbackOrigin: fallbackOrigin,
		path:           "/api/g/" + route.gatewayID + "/internal/openclaw/mattermost/interactions/" + route.accountID,
		proofHeaders: map[string]string{
			"x-octogee-agent-control-gateway":   route.gatewayID,
			"x-octogee-agent-control-timestamp": timestamp,
			"x-octogee-agent-control-signature": signAgentControlRouterRequest(body, route.gatewayID, timestamp, rt.key),
		},
		logMeta: map[string]any{"gatewayId": route.gatewayID},
	}, nil
}

func (rt *callbackRouter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rawURL := rawRequestURI(r)
	if r.Method == http.MethodGet && rawURL == "/health" {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		return
	}
	if r.Method != http.MethodPost {
		status := http.StatusMethodNotAllowed
		if r.Method == http.MethodGet {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]string{"error": "not_found"})
		return
	}
	route, ok := parseRoute(rawURL)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return
	}
	body, err := readBoundedBody(w, r, rt.maxBodyBytes, rt.bodyTimeout)
	if err != nil {
		w.Header().Set("Connection", "close")
		switch {
		case errors.Is(err, errBodyTooLarge):
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "body_too_large"})
		case errors.Is(err, errBodyReadTimeout):
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "body_read_timeout"})
		default:
			rt.log("agent control callback body read failed", map[string]any{"error": err.Error()})
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_body"})
		}
		return
	}

	var originOverride string
	if route.kind == routeInteraction && rt.sleepWake != nil {
		if summary, known := rt.sleepWake.lookup(route.gatewayID); known {
			if summary.needsWake() {
				origin, wakeErr := rt.sleepWake.WaitAwake(r.Context(), route.gatewayID, wakeReasonMattermostCallback)
				if wakeErr != nil {
					if errors.Is(wakeErr, errWakeTimeout) || errors.Is(wakeErr, errWakeQueueFull) || errors.Is(wakeErr, errWakeRateLimited) {
						writeJSON(w, http.StatusOK, map[string]string{
							"ephemeral_text": wakePendingEphemeralText,
						})
						return
					}
					rt.log("[agent-control-router] wake failed", map[string]any{
						"gatewayId": route.gatewayID,
						"error":     wakeErr.Error(),
					})
					writeJSON(w, http.StatusBadGateway, map[string]string{"error": "gateway_unavailable"})
					return
				}
				originOverride = origin
			} else if summary.SleepState == sleepStateAwake && summary.Origin != "" {
				validated, validErr := rt.sleepWake.validateOrigin(summary.Origin)
				if validErr != nil {
					rt.log("[agent-control-router] invalid awake gateway origin", map[string]any{
						"gatewayId": route.gatewayID,
						"error":     validErr.Error(),
					})
					writeJSON(w, http.StatusBadGateway, map[string]string{"error": "gateway_unavailable"})
					return
				}
				originOverride = validated
			}
		}
	}

	timestamp := strconv.FormatInt(rt.now().UnixMilli(), 10)
	delivery, err := rt.planDelivery(route, body, timestamp, originOverride)
	if err != nil {
		meta := map[string]any{"error": err.Error()}
		rt.log("[agent-control-router] upstream request failed", meta)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "gateway_unavailable"})
		return
	}

	fail := func(err error) {
		meta := maps.Clone(delivery.logMeta)
		if meta == nil {
			meta = make(map[string]any, 1)
		}
		meta["error"] = err.Error()
		rt.log("[agent-control-router] upstream request failed", meta)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "gateway_unavailable"})
	}

	ctx, cancel := context.WithTimeout(r.Context(), rt.upstreamTimeout)
	defer cancel()

	doAttempt := func(origin *url.URL) (*http.Response, error) {
		targetURL := *origin
		targetURL.Path = delivery.path
		targetURL.RawQuery = ""
		targetURL.Fragment = ""

		outReq, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, targetURL.String(), bytes.NewReader(body))
		if reqErr != nil {
			return nil, reqErr
		}
		outReq.ContentLength = int64(len(body))
		copyRequestHeaders(outReq.Header, r.Header, delivery.proofHeaders)
		return rt.client.Do(outReq)
	}

	isDNSNotFound := func(err error) bool {
		var dnsErr *net.DNSError
		return errors.As(err, &dnsErr) && dnsErr.IsNotFound
	}

	resp, err := doAttempt(delivery.origin)
	if err != nil && delivery.fallbackOrigin != nil && ctx.Err() == nil && isDNSNotFound(err) {
		fallbackResp, fallbackErr := doAttempt(delivery.fallbackOrigin)
		if fallbackErr == nil {
			resp, err = fallbackResp, nil
		} else {
			err = fallbackErr
		}
	}
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			fail(errors.New("upstream_timeout"))
			return
		}
		fail(err)
		return
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	upstreamBody, err := io.ReadAll(io.LimitReader(resp.Body, rt.maxResponseBytes+1))
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			fail(errors.New("upstream_timeout"))
			return
		}
		fail(err)
		return
	}
	if int64(len(upstreamBody)) > rt.maxResponseBytes {
		fail(errors.New("upstream_response_too_large"))
		return
	}

	copyResponseHeaders(w.Header(), resp.Header, len(upstreamBody))
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(upstreamBody)
}

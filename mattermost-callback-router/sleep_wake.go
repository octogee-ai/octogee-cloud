package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	sleepStateAwake        = "awake"
	sleepStateSleepingPrep = "sleeping_prep"
	sleepStateSleeping     = "sleeping"
	sleepStateWaking       = "waking"

	wakeReasonMattermostCallback = "mattermost_callback"
	wakePendingEphemeralText     = "Waking your Builder\u2014please click again in a moment."

	defaultCallbackWakeTimeoutMs      = 4000
	maxCallbackWakeTimeoutMs          = 30000
	defaultMaxConcurrentHoldsGlobal   = 64
	defaultMaxConcurrentHoldsPerGW    = 4
	defaultSSEReconnectInitialBackoff = 50 * time.Millisecond
	defaultSSEReconnectMaxBackoff     = 5 * time.Second
	defaultAsyncWakeTimeout           = 5 * time.Second
	defaultLeaderRetryDelay           = 100 * time.Millisecond
	maxSSELineBytes                   = 16 * 1024 * 1024
	maxWakeResponseBytes              = 64 * 1024
)

var (
	errWakeTimeout       = errors.New("wake_timeout")
	errWakeQueueFull     = errors.New("wake_queue_full")
	errWakeRateLimited   = errors.New("wake_rate_limited")
	errInvalidWakeOrigin = errors.New("invalid_wake_origin")
)

var defaultAllowedOriginCIDRs = []string{
	"10.0.0.0/8",
	"172.16.0.0/12",
	"192.168.0.0/16",
	"100.64.0.0/10",
	"fc00::/7",
}

type gatewaySleepSummary struct {
	GatewayID         string `json:"gatewayId"`
	SleepState        string `json:"sleepState"`
	SleepEpoch        int64  `json:"sleepEpoch"`
	WakeMode          string `json:"wakeMode"`
	Origin            string `json:"origin"`
	LastStateChangeAt int64  `json:"lastStateChangeAt"`
}

func (s gatewaySleepSummary) needsWake() bool {
	switch s.SleepState {
	case sleepStateSleeping, sleepStateSleepingPrep, sleepStateWaking:
		return true
	default:
		return false
	}
}

type sseSnapshotPayload struct {
	Cursor   string                `json:"cursor"`
	Gateways []gatewaySleepSummary `json:"gateways"`
}

type sseRemovePayload struct {
	GatewayID string `json:"gatewayId"`
}

type wakeRequest struct {
	Reason    string `json:"reason"`
	TimeoutMs int64  `json:"timeoutMs,omitempty"`
	Async     bool   `json:"async,omitempty"`
}

type wakeResponse struct {
	GatewayID     string `json:"gatewayId"`
	SleepState    string `json:"sleepState"`
	SleepEpoch    int64  `json:"sleepEpoch"`
	Origin        string `json:"origin"`
	WakeMode      string `json:"wakeMode"`
	CacheTier     string `json:"cacheTier"`
	WakeLatencyMs int64  `json:"wakeLatencyMs"`
}

type sleepStateMap map[string]gatewaySleepSummary

type sleepWakeConfig struct {
	controllerURL           string
	saTokenFile             string
	wakeTimeout             time.Duration
	allowedOriginCIDRs      []netip.Prefix
	maxConcurrentGlobal     int
	maxConcurrentPerGateway int
	transport               http.RoundTripper
	log                     func(string, map[string]any)
	warn                    func(string, map[string]any)
	info                    func(string, map[string]any)
}

func parseCIDRList(raw string) ([]netip.Prefix, error) {
	var parts []string
	if strings.TrimSpace(raw) == "" {
		parts = defaultAllowedOriginCIDRs
	} else {
		for _, item := range strings.Split(raw, ",") {
			trimmed := strings.TrimSpace(item)
			if trimmed != "" {
				parts = append(parts, trimmed)
			}
		}
	}
	if len(parts) == 0 {
		return nil, errors.New("SLEEP_WAKE_ALLOWED_CIDRS must contain at least one valid CIDR")
	}
	prefixes := make([]netip.Prefix, 0, len(parts))
	for _, p := range parts {
		prefix, err := netip.ParsePrefix(p)
		if err != nil {
			return nil, fmt.Errorf("invalid SLEEP_WAKE_ALLOWED_CIDRS entry %q: %w", p, err)
		}
		prefixes = append(prefixes, prefix.Masked())
	}
	return prefixes, nil
}

func parsePositiveIntEnv(env map[string]string, key string, fallback, maxVal int) (int, error) {
	raw := strings.TrimSpace(env[key])
	if raw == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || (maxVal > 0 && n > maxVal) {
		return 0, fmt.Errorf("invalid %s %q", key, raw)
	}
	return n, nil
}

func parseSleepWakeConfigFromEnv(env map[string]string) (sleepWakeConfig, bool, error) {
	rawURL := strings.TrimSpace(env["SLEEP_WAKE_CONTROLLER_URL"])
	if rawURL == "" {
		return sleepWakeConfig{}, false, nil
	}
	parsedURL, err := url.Parse(rawURL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		return sleepWakeConfig{}, false, fmt.Errorf("invalid SLEEP_WAKE_CONTROLLER_URL %q", rawURL)
	}
	controllerURL := strings.TrimRight(rawURL, "/")

	timeoutMs, err := parsePositiveIntEnv(env, "CALLBACK_WAKE_TIMEOUT_MS", defaultCallbackWakeTimeoutMs, maxCallbackWakeTimeoutMs)
	if err != nil {
		return sleepWakeConfig{}, false, err
	}
	maxGlobal, err := parsePositiveIntEnv(env, "CALLBACK_WAKE_MAX_CONCURRENT_GLOBAL", defaultMaxConcurrentHoldsGlobal, 0)
	if err != nil {
		return sleepWakeConfig{}, false, err
	}
	maxPerGW, err := parsePositiveIntEnv(env, "CALLBACK_WAKE_MAX_CONCURRENT_PER_GATEWAY", defaultMaxConcurrentHoldsPerGW, 0)
	if err != nil {
		return sleepWakeConfig{}, false, err
	}
	cidrs, err := parseCIDRList(env["SLEEP_WAKE_ALLOWED_CIDRS"])
	if err != nil {
		return sleepWakeConfig{}, false, err
	}

	return sleepWakeConfig{
		controllerURL:           controllerURL,
		saTokenFile:             strings.TrimSpace(env["SLEEP_WAKE_SA_TOKEN_FILE"]),
		wakeTimeout:             time.Duration(timeoutMs) * time.Millisecond,
		allowedOriginCIDRs:      cidrs,
		maxConcurrentGlobal:     maxGlobal,
		maxConcurrentPerGateway: maxPerGW,
	}, true, nil
}

func validateOriginAgainstCIDRs(rawOrigin string, allowed []netip.Prefix) (string, error) {
	if rawOrigin == "" {
		return "", errors.New("empty origin")
	}
	parsed, err := url.Parse(rawOrigin)
	if err != nil {
		return "", fmt.Errorf("malformed origin URL: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("disallowed origin scheme %q", parsed.Scheme)
	}
	if parsed.User != nil {
		return "", errors.New("origin must not contain userinfo")
	}
	if (parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("origin must not contain path, query, or fragment")
	}
	host, portStr, err := net.SplitHostPort(parsed.Host)
	if err != nil {
		return "", fmt.Errorf("origin must specify host and port: %w", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return "", fmt.Errorf("invalid origin port %q", portStr)
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return "", fmt.Errorf("origin host must be an IP literal: %w", err)
	}
	if addr.Zone() != "" {
		return "", errors.New("origin IP must not contain zone")
	}
	addr = addr.Unmap()
	for _, prefix := range allowed {
		if prefix.Contains(addr) {
			normalized := &url.URL{
				Scheme: parsed.Scheme,
				Host:   net.JoinHostPort(addr.String(), strconv.Itoa(port)),
			}
			return normalized.String(), nil
		}
	}
	return "", fmt.Errorf("origin IP %s is outside allowed CIDRs", addr.String())
}

type holdLimiter struct {
	mu         sync.Mutex
	maxGlobal  int
	maxPerGW   int
	global     int
	perGateway map[string]int
}

func newHoldLimiter(maxGlobal, maxPerGW int) *holdLimiter {
	return &holdLimiter{
		maxGlobal:  maxGlobal,
		maxPerGW:   maxPerGW,
		perGateway: make(map[string]int),
	}
}

func (h *holdLimiter) tryAcquire(gatewayID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.global >= h.maxGlobal || h.perGateway[gatewayID] >= h.maxPerGW {
		return false
	}
	h.global++
	h.perGateway[gatewayID]++
	return true
}

func (h *holdLimiter) release(gatewayID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.global > 0 {
		h.global--
	}
	if n := h.perGateway[gatewayID]; n <= 1 {
		delete(h.perGateway, gatewayID)
	} else {
		h.perGateway[gatewayID] = n - 1
	}
}

type sleepWakeClient struct {
	controllerURL      string
	saTokenFile        string
	wakeTimeout        time.Duration
	allowedOriginCIDRs []netip.Prefix
	sseClient          *http.Client
	wakeClient         *http.Client
	log                func(string, map[string]any)
	warn               func(string, map[string]any)
	info               func(string, map[string]any)

	stateMu sync.Mutex
	state   atomic.Pointer[sleepStateMap]

	holds *holdLimiter

	asyncMu       sync.Mutex
	asyncInFlight map[string]struct{}

	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	closeOnce sync.Once
}

func newSleepWakeClient(parentCtx context.Context, cfg sleepWakeConfig) (*sleepWakeClient, error) {
	if cfg.controllerURL == "" {
		return nil, errors.New("controllerURL is required")
	}
	if cfg.wakeTimeout <= 0 {
		cfg.wakeTimeout = time.Duration(defaultCallbackWakeTimeoutMs) * time.Millisecond
	}
	if cfg.maxConcurrentGlobal <= 0 {
		cfg.maxConcurrentGlobal = defaultMaxConcurrentHoldsGlobal
	}
	if cfg.maxConcurrentPerGateway <= 0 {
		cfg.maxConcurrentPerGateway = defaultMaxConcurrentHoldsPerGW
	}
	if len(cfg.allowedOriginCIDRs) == 0 {
		prefixes, err := parseCIDRList("")
		if err != nil {
			return nil, err
		}
		cfg.allowedOriginCIDRs = prefixes
	}
	transport := cfg.transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	noopLog := func(string, map[string]any) {}
	if cfg.log == nil {
		cfg.log = noopLog
	}
	if cfg.warn == nil {
		cfg.warn = noopLog
	}
	if cfg.info == nil {
		cfg.info = noopLog
	}
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithCancel(parentCtx)

	client := &sleepWakeClient{
		controllerURL:      strings.TrimRight(cfg.controllerURL, "/"),
		saTokenFile:        cfg.saTokenFile,
		wakeTimeout:        cfg.wakeTimeout,
		allowedOriginCIDRs: cfg.allowedOriginCIDRs,
		sseClient: &http.Client{
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		wakeClient: &http.Client{
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		log:           cfg.log,
		warn:          cfg.warn,
		info:          cfg.info,
		holds:         newHoldLimiter(cfg.maxConcurrentGlobal, cfg.maxConcurrentPerGateway),
		asyncInFlight: make(map[string]struct{}),
		ctx:           ctx,
		cancel:        cancel,
	}
	initial := make(sleepStateMap)
	client.state.Store(&initial)

	client.wg.Add(1)
	go func() {
		defer client.wg.Done()
		client.runSSELoop()
	}()
	return client, nil
}

func (c *sleepWakeClient) Close() {
	c.closeOnce.Do(func() {
		c.cancel()
		c.wg.Wait()
	})
}

func (c *sleepWakeClient) lookup(gatewayID string) (gatewaySleepSummary, bool) {
	m := c.state.Load()
	if m == nil {
		return gatewaySleepSummary{}, false
	}
	summary, ok := (*m)[gatewayID]
	return summary, ok
}

func (c *sleepWakeClient) replaceState(gateways []gatewaySleepSummary) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	next := make(sleepStateMap, len(gateways))
	for _, gw := range gateways {
		if gw.GatewayID == "" {
			continue
		}
		next[gw.GatewayID] = gw
	}
	c.state.Store(&next)
}

func (c *sleepWakeClient) upsertState(summary gatewaySleepSummary) {
	if summary.GatewayID == "" {
		return
	}
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	cur := c.state.Load()
	var next sleepStateMap
	if cur != nil {
		if existing, ok := (*cur)[summary.GatewayID]; ok && summary.SleepEpoch < existing.SleepEpoch {
			return
		}
		next = maps.Clone(*cur)
	} else {
		next = make(sleepStateMap, 1)
	}
	next[summary.GatewayID] = summary
	c.state.Store(&next)
}

func (c *sleepWakeClient) removeState(gatewayID string) {
	if gatewayID == "" {
		return
	}
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	cur := c.state.Load()
	if cur == nil {
		return
	}
	if _, ok := (*cur)[gatewayID]; !ok {
		return
	}
	next := maps.Clone(*cur)
	delete(next, gatewayID)
	c.state.Store(&next)
}

func (c *sleepWakeClient) clearState() {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	empty := make(sleepStateMap)
	c.state.Store(&empty)
}

func (c *sleepWakeClient) readBearerToken() (string, error) {
	if c.saTokenFile == "" {
		return "", nil
	}
	raw, err := os.ReadFile(c.saTokenFile)
	if err != nil {
		return "", fmt.Errorf("read SLEEP_WAKE_SA_TOKEN_FILE: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return "", errors.New("SLEEP_WAKE_SA_TOKEN_FILE is empty")
	}
	return token, nil
}

func (c *sleepWakeClient) runSSELoop() {
	backoff := defaultSSEReconnectInitialBackoff
	var lastEventID string

	for {
		if c.ctx.Err() != nil {
			return
		}
		gotEvent, nextEventID, retryAfter, err := c.consumeSSEStream(lastEventID)
		lastEventID = nextEventID
		if c.ctx.Err() != nil {
			return
		}
		if gotEvent {
			backoff = defaultSSEReconnectInitialBackoff
		}
		if err != nil {
			c.warn("[agent-control-router] sleep SSE stream disconnected", map[string]any{
				"error": err.Error(),
			})
		}

		wait := backoff
		if retryAfter > 0 && retryAfter < defaultSSEReconnectMaxBackoff {
			wait = retryAfter
		}
		timer := time.NewTimer(wait)
		select {
		case <-c.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff *= 2
		if backoff > defaultSSEReconnectMaxBackoff {
			backoff = defaultSSEReconnectMaxBackoff
		}
	}
}

func parseRetryAfter(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	secs, err := strconv.Atoi(raw)
	if err != nil || secs <= 0 {
		return 0
	}
	return time.Duration(secs) * time.Second
}

func (c *sleepWakeClient) consumeSSEStream(lastEventID string) (bool, string, time.Duration, error) {
	token, err := c.readBearerToken()
	if err != nil {
		return false, lastEventID, 0, err
	}
	req, err := http.NewRequestWithContext(c.ctx, http.MethodGet, c.controllerURL+"/internal/sleep/events", nil)
	if err != nil {
		return false, lastEventID, 0, err
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}

	resp, err := c.sseClient.Do(req)
	if err != nil {
		return false, lastEventID, 0, err
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))
		return false, lastEventID, retryAfter, fmt.Errorf("unexpected SSE status %d", resp.StatusCode)
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), maxSSELineBytes)

	var (
		eventType string
		eventID   string
		hasID     bool
		dataLines []string
		dataBytes int
		gotEvent  bool
		curID     = lastEventID
	)

	dispatch := func() {
		if len(dataLines) == 0 && eventType == "" {
			dataBytes = 0
			return
		}
		data := strings.Join(dataLines, "\n")
		if hasID {
			curID = eventID
		}
		if c.handleSSEEvent(eventType, data, &curID) {
			gotEvent = true
		}
		eventType = ""
		eventID = ""
		hasID = false
		dataLines = dataLines[:0]
		dataBytes = 0
	}

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			dispatch()
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, found := strings.Cut(line, ":")
		if found && strings.HasPrefix(value, " ") {
			value = value[1:]
		}
		switch field {
		case "event":
			eventType = value
		case "data":
			dataBytes += len(value) + 1
			if dataBytes > maxSSELineBytes {
				return gotEvent, curID, 0, errors.New("SSE event payload exceeded maximum size")
			}
			dataLines = append(dataLines, value)
		case "id":
			if !strings.ContainsRune(value, '\x00') {
				eventID = value
				hasID = true
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return gotEvent, curID, 0, err
	}
	return gotEvent, curID, 0, io.EOF
}

func (c *sleepWakeClient) handleSSEEvent(eventType, data string, lastEventID *string) bool {
	switch eventType {
	case "snapshot":
		var payload sseSnapshotPayload
		if err := json.Unmarshal([]byte(data), &payload); err != nil {
			c.warn("[agent-control-router] invalid sleep snapshot event", map[string]any{"error": err.Error()})
			return false
		}
		c.replaceState(payload.Gateways)
		if payload.Cursor != "" {
			*lastEventID = payload.Cursor
		}
		return true
	case "update":
		var summary gatewaySleepSummary
		if err := json.Unmarshal([]byte(data), &summary); err != nil {
			c.warn("[agent-control-router] invalid sleep update event", map[string]any{"error": err.Error()})
			return false
		}
		if summary.GatewayID == "" {
			return false
		}
		c.upsertState(summary)
		return true
	case "remove":
		var payload sseRemovePayload
		if err := json.Unmarshal([]byte(data), &payload); err != nil {
			c.warn("[agent-control-router] invalid sleep remove event", map[string]any{"error": err.Error()})
			return false
		}
		if payload.GatewayID == "" {
			return false
		}
		c.removeState(payload.GatewayID)
		return true
	case "resync":
		c.clearState()
		*lastEventID = ""
		return true
	default:
		return false
	}
}

func (c *sleepWakeClient) validateOrigin(rawOrigin string) (string, error) {
	return validateOriginAgainstCIDRs(rawOrigin, c.allowedOriginCIDRs)
}

func (c *sleepWakeClient) WaitAwake(ctx context.Context, gatewayID, reason string) (string, error) {
	if !c.holds.tryAcquire(gatewayID) {
		c.triggerAsyncWake(gatewayID, reason)
		return "", errWakeQueueFull
	}
	defer c.holds.release(gatewayID)

	wakeCtx, cancel := context.WithTimeout(ctx, c.wakeTimeout)
	defer cancel()

	for {
		deadline, _ := wakeCtx.Deadline()
		remaining := time.Until(deadline)
		if remaining <= 0 {
			c.triggerAsyncWake(gatewayID, reason)
			return "", errWakeTimeout
		}
		timeoutMs := remaining.Milliseconds()
		if timeoutMs < 1 {
			timeoutMs = 1
		}

		origin, retryDelay, err := c.doWakeRequest(wakeCtx, gatewayID, wakeRequest{
			Reason:    reason,
			TimeoutMs: timeoutMs,
			Async:     false,
		})
		if err == nil {
			return origin, nil
		}
		if retryDelay > 0 {
			timer := time.NewTimer(retryDelay)
			select {
			case <-wakeCtx.Done():
				timer.Stop()
				if errors.Is(wakeCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
					c.triggerAsyncWake(gatewayID, reason)
					return "", errWakeTimeout
				}
				return "", wakeCtx.Err()
			case <-timer.C:
				continue
			}
		}
		if errors.Is(err, errWakeTimeout) || (errors.Is(wakeCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil) {
			c.triggerAsyncWake(gatewayID, reason)
			return "", errWakeTimeout
		}
		return "", err
	}
}

func (c *sleepWakeClient) doWakeRequest(ctx context.Context, gatewayID string, payload wakeRequest) (string, time.Duration, error) {
	token, err := c.readBearerToken()
	if err != nil {
		return "", 0, err
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return "", 0, err
	}
	endpoint := c.controllerURL + "/internal/sleep/" + url.PathEscape(gatewayID) + "/wake"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := c.wakeClient.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return "", 0, errWakeTimeout
		}
		return "", 0, err
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxWakeResponseBytes))
	if readErr != nil {
		if errors.Is(readErr, context.DeadlineExceeded) {
			return "", 0, errWakeTimeout
		}
		return "", 0, readErr
	}

	switch resp.StatusCode {
	case http.StatusOK:
		var parsed wakeResponse
		if err := json.Unmarshal(respBody, &parsed); err != nil {
			return "", 0, fmt.Errorf("decode wake response: %w", err)
		}
		if parsed.SleepState != "" && parsed.SleepState != sleepStateAwake {
			return "", 0, fmt.Errorf("unexpected wake sleepState %q", parsed.SleepState)
		}
		origin, err := c.validateOrigin(parsed.Origin)
		if err != nil {
			return "", 0, fmt.Errorf("%w: %v", errInvalidWakeOrigin, err)
		}
		c.upsertState(gatewaySleepSummary{
			GatewayID:  gatewayID,
			SleepState: sleepStateAwake,
			SleepEpoch: parsed.SleepEpoch,
			WakeMode:   parsed.WakeMode,
			Origin:     origin,
		})
		return origin, 0, nil
	case http.StatusAccepted:
		if payload.Async {
			return "", 0, nil
		}
		return "", 0, errWakeTimeout
	case http.StatusGatewayTimeout:
		return "", 0, errWakeTimeout
	case http.StatusTooManyRequests:
		return "", 0, errWakeRateLimited
	case http.StatusServiceUnavailable:
		delay := parseRetryAfter(resp.Header.Get("Retry-After"))
		if delay <= 0 || delay > time.Second {
			delay = defaultLeaderRetryDelay
		}
		return "", delay, fmt.Errorf("sleep controller unavailable (status 503)")
	default:
		return "", 0, fmt.Errorf("wake rejected with status %d", resp.StatusCode)
	}
}

func (c *sleepWakeClient) triggerAsyncWake(gatewayID, reason string) {
	if c.ctx.Err() != nil {
		return
	}
	c.asyncMu.Lock()
	if _, already := c.asyncInFlight[gatewayID]; already {
		c.asyncMu.Unlock()
		return
	}
	c.asyncInFlight[gatewayID] = struct{}{}
	c.wg.Add(1)
	c.asyncMu.Unlock()

	go func() {
		defer c.wg.Done()
		defer func() {
			c.asyncMu.Lock()
			delete(c.asyncInFlight, gatewayID)
			c.asyncMu.Unlock()
		}()

		asyncCtx, cancel := context.WithTimeout(c.ctx, defaultAsyncWakeTimeout)
		defer cancel()

		for attempt := 0; attempt < 2; attempt++ {
			_, retryDelay, err := c.doWakeRequest(asyncCtx, gatewayID, wakeRequest{
				Reason: reason,
				Async:  true,
			})
			if err == nil {
				return
			}
			if retryDelay > 0 && attempt == 0 {
				timer := time.NewTimer(retryDelay)
				select {
				case <-asyncCtx.Done():
					timer.Stop()
					return
				case <-timer.C:
					continue
				}
			}
			if c.ctx.Err() == nil {
				c.warn("[agent-control-router] async wake request failed", map[string]any{
					"gatewayId": gatewayID,
					"error":     err.Error(),
				})
			}
			return
		}
	}()
}

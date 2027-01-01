package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	GatewayIDMaxLength            = 32
	DefaultUpstreamConnectTimeout = 10 * time.Second
	DefaultUpstreamIdleTimeout    = 180 * time.Second
	maxEarlyClientBytes           = 64 * 1024
)

var errEarlyClientOverflow = errors.New("client pre-upgrade buffer exceeded 64 KiB limit")

type LogFunc func(message string, meta map[string]any)

type GatewaySurfaceTarget struct {
	GatewayID       string
	Revision        *int
	Surface         string
	Origin          string
	Path            string
	InvalidRevision bool
}

var hopByHopHeaders = map[string]struct{}{
	"connection":          {},
	"keep-alive":          {},
	"proxy-authenticate":  {},
	"proxy-authorization": {},
	"te":                  {},
	"trailer":             {},
	"transfer-encoding":   {},
	"upgrade":             {},
}

var strippedInternalHeaders = map[string]struct{}{
	"x-internal-service-key":             {},
	"x-k8s-sa-token":                     {},
	"x-octogee-gateway-credential-token": {},
	"x-octogee-sidecar-broker-token":     {},
	"x-octogee-control-secret":           {},
}

var strippedInternalHeaderPrefixes = []string{
	"x-byot-sync-",
	"x-octogee-agent-proof-",
}

func isStrippedInternalHeader(lowerName string) bool {
	if _, ok := strippedInternalHeaders[lowerName]; ok {
		return true
	}
	for _, prefix := range strippedInternalHeaderPrefixes {
		if strings.HasPrefix(lowerName, prefix) {
			return true
		}
	}
	return false
}

func isGatewayIDEndpoint(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

func IsValidGatewayID(id string) bool {
	if len(id) == 0 || len(id) > GatewayIDMaxLength {
		return false
	}
	if !isGatewayIDEndpoint(id[0]) || !isGatewayIDEndpoint(id[len(id)-1]) {
		return false
	}
	for i := 1; i < len(id)-1; i++ {
		if !isGatewayIDEndpoint(id[i]) && id[i] != '-' {
			return false
		}
	}
	return true
}

func GatewayEdgeServiceName(id string) string {
	return "gateway-edge-" + id
}

func defaultOrigin(serviceID, namespace string) string {
	return fmt.Sprintf("http://%s.%s.svc.cluster.local:3001", GatewayEdgeServiceName(serviceID), namespace)
}

func isPositiveIntDigits(s string) bool {
	if len(s) == 0 || s[0] < '1' || s[0] > '9' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func parseRevisionSegment(parts []string) (int, bool) {
	if len(parts) < 2 || parts[0] != "r" {
		return 0, false
	}
	if !isPositiveIntDigits(parts[1]) {
		return 0, false
	}
	n, err := strconv.Atoi(parts[1])
	if err != nil {
		return 0, false
	}
	return n, true
}

func splitRawTarget(rawURL string) (pathname, search string) {
	rest := rawURL
	if idx := strings.IndexByte(rest, '#'); idx >= 0 {
		rest = rest[:idx]
	}
	if strings.HasPrefix(rest, "http://") || strings.HasPrefix(rest, "https://") {
		schemeEnd := strings.Index(rest, "://") + 3
		afterScheme := rest[schemeEnd:]
		slash := strings.IndexAny(afterScheme, "/?")
		if slash < 0 {
			rest = "/"
		} else {
			rest = afterScheme[slash:]
			if strings.HasPrefix(rest, "?") {
				rest = "/" + rest
			}
		}
	}
	if q := strings.IndexByte(rest, '?'); q >= 0 {
		pathname = rest[:q]
		rawQuery := rest[q+1:]
		if rawQuery != "" {
			search = "?" + rawQuery
		}
	} else {
		pathname = rest
	}
	if pathname == "" {
		pathname = "/"
	}
	return removeDotSegments(pathname), search
}

func removeDotSegments(input string) string {
	var output []string
	i := 0
	for i < len(input) {
		switch {
		case strings.HasPrefix(input[i:], "../"):
			i += 3
		case strings.HasPrefix(input[i:], "./"):
			i += 2
		case strings.HasPrefix(input[i:], "/./"):
			input = "/" + input[i+3:]
			i = 0
		case input[i:] == "/.":
			input = "/"
			i = 0
		case strings.HasPrefix(input[i:], "/../"):
			input = "/" + input[i+4:]
			i = 0
			if len(output) > 0 {
				output = output[:len(output)-1]
			}
		case input[i:] == "/..":
			input = "/"
			i = 0
			if len(output) > 0 {
				output = output[:len(output)-1]
			}
		case input[i:] == "." || input[i:] == "..":
			i = len(input)
		default:
			start := i
			if input[i] == '/' {
				i++
			}
			for i < len(input) && input[i] != '/' {
				i++
			}
			output = append(output, input[start:i])
		}
	}
	if len(output) == 0 {
		return "/"
	}
	return strings.Join(output, "")
}

// A mount is one literal segment. Public resource names can carry escaped
// text, but path structure must be unambiguous before forwarding. Preserve
// the trailing slash on a directory and leave the query string untouched.
func validGatewayTail(parts []string) bool {
	for i, part := range parts {
		if part == "" && i < len(parts)-1 {
			return false
		}
		if i == 0 && (part == "internal" || strings.Contains(part, "%")) {
			return false
		}
		// Validate segment boundaries on the decoded value, but forward
		// the original spelling of filenames such as v1%2E2.json.
		decoded, err := url.PathUnescape(part)
		if err != nil || decoded == "." || decoded == ".." || strings.ContainsAny(decoded, `/\`) {
			return false
		}
	}
	return true
}

func ResolveGatewaySurfaceTarget(
	rawURL string,
	namespace string,
	targetOriginForGateway func(surface, serviceID string) string,
) (GatewaySurfaceTarget, bool) {
	pathname, search := splitRawTarget(rawURL)
	parts := strings.Split(pathname, "/")
	if len(parts) < 3 || parts[1] != "g" {
		return GatewaySurfaceTarget{}, false
	}
	gatewayID, err := url.PathUnescape(parts[2])
	if err != nil || !IsValidGatewayID(gatewayID) {
		return GatewaySurfaceTarget{}, false
	}
	afterGateway := parts[3:]
	rev, hasRev := parseRevisionSegment(afterGateway)
	if len(afterGateway) > 0 && afterGateway[0] == "r" && !hasRev {
		return GatewaySurfaceTarget{InvalidRevision: true}, true
	}

	tail := afterGateway
	var revPtr *int
	if hasRev {
		r := rev
		revPtr = &r
		tail = afterGateway[2:]
	}
	if !validGatewayTail(tail) {
		return GatewaySurfaceTarget{}, false
	}
	remainder := ""
	if len(tail) > 0 {
		remainder = "/" + strings.Join(tail, "/")
	}
	origin := ""
	if targetOriginForGateway != nil {
		origin = targetOriginForGateway("api", gatewayID)
	}
	if origin == "" {
		origin = defaultOrigin(gatewayID, namespace)
	}
	return GatewaySurfaceTarget{
		GatewayID: gatewayID,
		Revision:  revPtr,
		Surface:   "api",
		Origin:    origin,
		Path:      "/api/g/" + gatewayID + remainder + search,
	}, true
}

type RouterOptions struct {
	Namespace              string
	TargetOriginForGateway func(surface, serviceID string) string
	Log                    LogFunc
	Warn                   LogFunc
	UpstreamConnectTimeout time.Duration
	UpstreamIdleTimeout    time.Duration
	DialContext            func(ctx context.Context, network, addr string) (net.Conn, error)
	AllowedOrigins         []string
	AllowLocalOrigins      bool
	SleepWake              *SleepWakeCoordinator
}

type activeWSProxy struct {
	clientConn           net.Conn
	upstreamConn         net.Conn
	upstreamToClientDone chan struct{}
	closeBoth            func()
	drainOnce            sync.Once
}

func encodeWSCloseFrame(code uint16, reason string) []byte {
	if len(reason) > 123 {
		cut := 123
		for cut > 0 && !utf8.RuneStart(reason[cut]) {
			cut--
		}
		reason = reason[:cut]
	}
	payloadLen := 2 + len(reason)
	frame := make([]byte, 2+payloadLen)
	frame[0] = 0x88 // FIN + OpcodeClose
	frame[1] = byte(payloadLen)
	binary.BigEndian.PutUint16(frame[2:4], code)
	copy(frame[4:], reason)
	return frame
}

func (p *activeWSProxy) sendGoingAway() {
	p.drainOnce.Do(func() {
		// Unblock upstream -> client reader so no concurrent write races on clientConn.
		_ = p.upstreamConn.SetReadDeadline(time.Now())
		select {
		case <-p.upstreamToClientDone:
		case <-time.After(500 * time.Millisecond):
			p.closeBoth()
			return
		}
		_ = p.clientConn.SetWriteDeadline(time.Now().Add(500 * time.Millisecond))
		_, _ = p.clientConn.Write(encodeWSCloseFrame(1001, "server shutting down"))
		_ = p.clientConn.SetWriteDeadline(time.Time{})
	})
}

type Router struct {
	namespace              string
	targetOriginForGateway func(surface, serviceID string) string
	log                    LogFunc
	warn                   LogFunc
	connectTimeout         time.Duration
	idleTimeout            time.Duration
	dialContext            func(ctx context.Context, network, addr string) (net.Conn, error)
	transport              *http.Transport
	allowedOrigins         map[string]struct{}
	allowLocalOrigins      bool
	draining               atomic.Bool
	wsMu                   sync.Mutex
	activeWS               map[*activeWSProxy]struct{}
	wsWG                   sync.WaitGroup
	sleepWake              *SleepWakeCoordinator
}

type idleTimeoutConn struct {
	net.Conn
	timeout time.Duration
}

func (c *idleTimeoutConn) Read(b []byte) (int, error) {
	if c.timeout > 0 {
		_ = c.Conn.SetDeadline(time.Now().Add(c.timeout))
	}
	return c.Conn.Read(b)
}

func (c *idleTimeoutConn) Write(b []byte) (int, error) {
	if c.timeout > 0 {
		_ = c.Conn.SetDeadline(time.Now().Add(c.timeout))
	}
	return c.Conn.Write(b)
}

func NewRouter(opts RouterOptions) *Router {
	connectTimeout := opts.UpstreamConnectTimeout
	if connectTimeout <= 0 {
		connectTimeout = DefaultUpstreamConnectTimeout
	}
	idleTimeout := opts.UpstreamIdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = DefaultUpstreamIdleTimeout
	}
	baseDial := opts.DialContext
	if baseDial == nil {
		baseDial = (&net.Dialer{}).DialContext
	}
	logFn := opts.Log
	if logFn == nil {
		logFn = func(string, map[string]any) {}
	}
	warnFn := opts.Warn
	if warnFn == nil {
		warnFn = logFn
	}

	var allowedOrigins map[string]struct{}
	if len(opts.AllowedOrigins) > 0 {
		allowedOrigins = make(map[string]struct{}, len(opts.AllowedOrigins))
		for _, o := range opts.AllowedOrigins {
			if trimmed := strings.TrimSpace(o); trimmed != "" {
				allowedOrigins[trimmed] = struct{}{}
			}
		}
	}

	r := &Router{
		namespace:              opts.Namespace,
		targetOriginForGateway: opts.TargetOriginForGateway,
		log:                    logFn,
		warn:                   warnFn,
		connectTimeout:         connectTimeout,
		idleTimeout:            idleTimeout,
		dialContext:            baseDial,
		allowedOrigins:         allowedOrigins,
		allowLocalOrigins:      opts.AllowLocalOrigins,
		activeWS:               make(map[*activeWSProxy]struct{}),
		sleepWake:              opts.SleepWake,
	}

	r.transport = &http.Transport{
		DisableCompression:  true,
		MaxIdleConnsPerHost: 64,
		IdleConnTimeout:     4 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialCtx, cancel := context.WithTimeout(ctx, r.connectTimeout)
			defer cancel()
			conn, err := r.dialContext(dialCtx, network, addr)
			if err != nil {
				return nil, err
			}
			if r.idleTimeout > 0 {
				_ = conn.SetDeadline(time.Now().Add(r.idleTimeout))
				return &idleTimeoutConn{Conn: conn, timeout: r.idleTimeout}, nil
			}
			return conn, nil
		},
	}
	return r
}

func (rt *Router) CloseIdleConnections() {
	rt.transport.CloseIdleConnections()
}

func (rt *Router) BeginDrain() {
	rt.draining.Store(true)
}

func (rt *Router) ActiveWebSockets() int {
	rt.wsMu.Lock()
	defer rt.wsMu.Unlock()
	return len(rt.activeWS)
}

func (rt *Router) Drain(ctx context.Context) {
	rt.BeginDrain()
	rt.wsMu.Lock()
	proxies := make([]*activeWSProxy, 0, len(rt.activeWS))
	for p := range rt.activeWS {
		proxies = append(proxies, p)
	}
	rt.wsMu.Unlock()

	for _, p := range proxies {
		go p.sendGoingAway()
	}

	done := make(chan struct{})
	go func() {
		rt.wsWG.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-ctx.Done():
		rt.wsMu.Lock()
		remaining := make([]*activeWSProxy, 0, len(rt.activeWS))
		for p := range rt.activeWS {
			remaining = append(remaining, p)
		}
		rt.wsMu.Unlock()
		for _, p := range remaining {
			p.closeBoth()
		}
		<-done
	}
}

func (rt *Router) trackWS(p *activeWSProxy) {
	rt.wsMu.Lock()
	rt.activeWS[p] = struct{}{}
	rt.wsWG.Add(1)
	draining := rt.draining.Load()
	rt.wsMu.Unlock()
	if draining {
		go p.sendGoingAway()
	}
}

func (rt *Router) untrackWS(p *activeWSProxy) {
	rt.wsMu.Lock()
	if _, ok := rt.activeWS[p]; ok {
		delete(rt.activeWS, p)
		rt.wsWG.Done()
	}
	rt.wsMu.Unlock()
}

func (rt *Router) Close() {
	if rt.sleepWake != nil {
		rt.sleepWake.Close()
	}
	rt.transport.CloseIdleConnections()
}

func requestRawURL(r *http.Request) string {
	if r.RequestURI != "" {
		return r.RequestURI
	}
	return r.URL.RequestURI()
}

func headerContainsToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for part := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

func isUpgradeRequest(r *http.Request) bool {
	return headerContainsToken(r.Header, "Connection", "upgrade") && r.Header.Get("Upgrade") != ""
}

func connectionTokens(h http.Header) map[string]struct{} {
	var tokens map[string]struct{}
	for _, v := range h.Values("Connection") {
		for part := range strings.SplitSeq(v, ",") {
			name := strings.ToLower(strings.TrimSpace(part))
			if name == "" {
				continue
			}
			if tokens == nil {
				tokens = make(map[string]struct{})
			}
			tokens[name] = struct{}{}
		}
	}
	return tokens
}

func copyFilteredHeaders(dst, src http.Header) {
	connTokens := connectionTokens(src)
	for k, vals := range src {
		lower := strings.ToLower(k)
		if _, hop := hopByHopHeaders[lower]; hop {
			continue
		}
		if _, listed := connTokens[lower]; listed {
			continue
		}
		if isStrippedInternalHeader(lower) {
			continue
		}
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	body, _ := json.Marshal(payload)
	_, _ = w.Write(body)
}

func writeRawStatusClose(w http.ResponseWriter, status int, text string) {
	rc := http.NewResponseController(w)
	if conn, _, err := rc.Hijack(); err == nil {
		_, _ = fmt.Fprintf(conn, "HTTP/1.1 %d %s\r\nConnection: close\r\n\r\n", status, text)
		_ = conn.Close()
		return
	}
	w.Header().Set("Connection", "close")
	w.WriteHeader(status)
}

func (rt *Router) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rawURL := requestRawURL(r)
	if isUpgradeRequest(r) {
		if rt.draining.Load() {
			w.Header().Set("Retry-After", "2")
			writeRawStatusClose(w, http.StatusServiceUnavailable, "Service Unavailable")
			return
		}
		target, ok := ResolveGatewaySurfaceTarget(rawURL, rt.namespace, rt.targetOriginForGateway)
		if !ok {
			writeRawStatusClose(w, http.StatusNotFound, "Not Found")
			return
		}
		if target.InvalidRevision {
			writeRawStatusClose(w, http.StatusBadRequest, "Bad Request")
			return
		}
		if target.Revision != nil {
			writeRawStatusClose(w, http.StatusNotFound, "Not Found")
			return
		}
		rt.proxyUpgrade(w, r, target)
		return
	}

	pathname, _ := splitRawTarget(rawURL)
	if pathname == "/health" {
		rt.writeCORSHeaders(w, r)
		if rt.draining.Load() {
			writeJSON(w, http.StatusServiceUnavailable, struct {
				Status  string `json:"status"`
				Service string `json:"service"`
			}{Status: "draining", Service: "gateway-router"})
			return
		}
		writeJSON(w, http.StatusOK, struct {
			Status  string `json:"status"`
			Service string `json:"service"`
		}{Status: "ok", Service: "gateway-router"})
		return
	}

	if isCORSPreflight(r) && rt.hasCORS() {
		if !rt.writeCORSHeaders(w, r) {
			ensureVaryOrigin(w)
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	target, ok := ResolveGatewaySurfaceTarget(rawURL, rt.namespace, rt.targetOriginForGateway)
	if !ok {
		rt.writeCORSHeaders(w, r)
		writeJSON(w, http.StatusNotFound, struct {
			Error string `json:"error"`
		}{Error: "gateway route not found"})
		return
	}
	if target.InvalidRevision {
		rt.writeCORSHeaders(w, r)
		writeJSON(w, http.StatusBadRequest, struct {
			Error string `json:"error"`
		}{Error: "invalid_revision"})
		return
	}
	if target.Revision != nil {
		rt.writeCORSHeaders(w, r)
		writeJSON(w, http.StatusNotFound, struct {
			Error             string  `json:"error"`
			GatewayID         string  `json:"gatewayId"`
			Revision          int     `json:"revision"`
			CurrentRevisionID *string `json:"currentRevisionId"`
		}{
			Error:             "revision_gone",
			GatewayID:         target.GatewayID,
			Revision:          *target.Revision,
			CurrentRevisionID: nil,
		})
		return
	}

	rt.proxyHTTP(w, r, target)
}

func upstreamUnavailableReason(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "gateway_timeout"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "gateway_timeout"
	}
	return "gateway_unreachable"
}

func buildTargetURL(origin *url.URL, targetPath string) *url.URL {
	pathPart := targetPath
	rawQuery := ""
	if q := strings.IndexByte(targetPath, '?'); q >= 0 {
		pathPart = targetPath[:q]
		rawQuery = targetPath[q+1:]
	}
	unescaped, err := url.PathUnescape(pathPart)
	if err != nil {
		unescaped = pathPart
	}
	u := &url.URL{
		Scheme:   origin.Scheme,
		Host:     origin.Host,
		Path:     unescaped,
		RawQuery: rawQuery,
	}
	if u.EscapedPath() != pathPart {
		u.RawPath = pathPart
	}
	return u
}

func (rt *Router) buildUpstreamHTTPRequest(r *http.Request, target GatewaySurfaceTarget, body io.Reader, contentLength int64, transferEncoding []string) (*http.Request, error) {
	origin, err := url.Parse(target.Origin)
	if err != nil {
		return nil, err
	}
	outURL := buildTargetURL(origin, target.Path)
	outReq, err := http.NewRequestWithContext(r.Context(), r.Method, outURL.String(), body)
	if err != nil {
		return nil, err
	}
	outReq.ContentLength = contentLength
	outReq.TransferEncoding = transferEncoding
	outReq.Host = origin.Host
	copyFilteredHeaders(outReq.Header, r.Header)
	if r.Header.Get("User-Agent") == "" {
		outReq.Header["User-Agent"] = nil
	}
	return outReq, nil
}

func (rt *Router) proxyHTTP(w http.ResponseWriter, r *http.Request, target GatewaySurfaceTarget) {
	var alreadyWoke bool
	if rt.sleepWake != nil {
		var ok bool
		target, alreadyWoke, ok = rt.prepareGatewayTarget(w, r, target, "http", false)
		if !ok {
			return
		}
	}

	outReq, err := rt.buildUpstreamHTTPRequest(r, target, r.Body, r.ContentLength, r.TransferEncoding)
	if err != nil {
		rt.log("[gateway-router] upstream HTTP proxy failed", map[string]any{
			"gatewayId": target.GatewayID,
			"surface":   target.Surface,
			"reason":    "gateway_unreachable",
			"error":     err.Error(),
		})
		rt.writeUpstreamUnavailable(w, r, target, "gateway_unreachable")
		return
	}

	resp, err := rt.transport.RoundTrip(outReq)
	if rt.sleepWake != nil && !alreadyWoke && r.Context().Err() == nil &&
		(err != nil || (resp != nil && resp.StatusCode == http.StatusBadGateway)) &&
		isSafeWakeRetryRequest(r, target) &&
		rt.sleepWake.AuthenticateWake(r, target.GatewayID) {
		if resp != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
		}
		wakeRes, wakeErr := rt.sleepWake.WaitAwakeWithIP(r.Context(), target.GatewayID, "http", clientIPFromRequest(r))
		if wakeErr != nil {
			if r.Context().Err() != nil {
				return
			}
			rt.writeSleepWakeError(w, r, target, wakeErr, false)
			return
		}
		if wakeRes.Origin != "" {
			target.Origin = wakeRes.Origin
		}
		retryReq, retryBuildErr := rt.buildUpstreamHTTPRequest(r, target, http.NoBody, 0, nil)
		if retryBuildErr != nil {
			rt.log("[gateway-router] upstream HTTP proxy failed", map[string]any{
				"gatewayId": target.GatewayID,
				"surface":   target.Surface,
				"reason":    "gateway_unreachable",
				"error":     retryBuildErr.Error(),
			})
			rt.writeUpstreamUnavailable(w, r, target, "gateway_unreachable")
			return
		}
		resp, err = rt.transport.RoundTrip(retryReq)
	}
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		reason := upstreamUnavailableReason(err)
		rt.logUpstreamProxyError(err, "[gateway-router] upstream HTTP proxy failed", map[string]any{
			"gatewayId": target.GatewayID,
			"surface":   target.Surface,
			"reason":    reason,
			"error":     err.Error(),
		})
		rt.writeUpstreamUnavailable(w, r, target, reason)
		return
	}
	defer resp.Body.Close()

	if rt.sleepWake != nil {
		rt.sleepWake.RecordActivity(target.GatewayID)
	}

	copyFilteredHeaders(w.Header(), resp.Header)
	if resp.StatusCode >= http.StatusInternalServerError && w.Header().Get("Access-Control-Allow-Origin") == "" {
		rt.writeCORSHeaders(w, r)
	}
	w.WriteHeader(resp.StatusCode)

	rc := http.NewResponseController(w)
	buf := make([]byte, 32*1024)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if rt.sleepWake != nil {
				rt.sleepWake.RecordActivity(target.GatewayID)
			}
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				rt.log("[gateway-router] client response socket error", map[string]any{
					"gatewayId": target.GatewayID,
					"surface":   target.Surface,
					"error":     writeErr.Error(),
				})
				return
			}
			_ = rc.Flush()
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			rt.log("[gateway-router] upstream response socket error", map[string]any{
				"gatewayId": target.GatewayID,
				"surface":   target.Surface,
				"error":     readErr.Error(),
			})
			panic(http.ErrAbortHandler)
		}
	}
}

func (rt *Router) logUpstreamProxyError(err error, message string, meta map[string]any) {
	if isDNSNotFound(err) {
		rt.warn(message, meta)
		return
	}
	rt.log(message, meta)
}

func (rt *Router) writeUpstreamUnavailable(w http.ResponseWriter, r *http.Request, target GatewaySurfaceTarget, reason string) {
	rt.writeCORSHeaders(w, r)
	writeJSON(w, http.StatusBadGateway, struct {
		Error     string `json:"error"`
		Reason    string `json:"reason"`
		GatewayID string `json:"gatewayId"`
		Surface   string `json:"surface"`
	}{
		Error:     "gateway upstream unavailable",
		Reason:    reason,
		GatewayID: target.GatewayID,
		Surface:   target.Surface,
	})
}

func originDialAddress(origin *url.URL) string {
	host := origin.Hostname()
	port := origin.Port()
	if port == "" {
		if origin.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return net.JoinHostPort(host, port)
}

func writeUpgradeRequest(dst io.Writer, method, requestURI, host string, header http.Header) error {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "%s %s HTTP/1.1\r\n", method, requestURI)
	fmt.Fprintf(&buf, "Host: %s\r\n", host)
	for k, vals := range header {
		if strings.EqualFold(k, "Host") {
			continue
		}
		for _, v := range vals {
			fmt.Fprintf(&buf, "%s: %s\r\n", k, v)
		}
	}
	buf.WriteString("\r\n")
	_, err := dst.Write(buf.Bytes())
	return err
}

func statusReasonPhrase(resp *http.Response) string {
	codePrefix := strconv.Itoa(resp.StatusCode)
	if strings.HasPrefix(resp.Status, codePrefix+" ") {
		return resp.Status[len(codePrefix)+1:]
	}
	return http.StatusText(resp.StatusCode)
}

func (rt *Router) proxyUpgrade(w http.ResponseWriter, r *http.Request, target GatewaySurfaceTarget) {
	if rt.sleepWake != nil {
		var ok bool
		target, _, ok = rt.prepareGatewayTarget(w, r, target, "ws", true)
		if !ok {
			return
		}
	}

	rc := http.NewResponseController(w)
	clientConn, clientBuf, err := rc.Hijack()
	if err != nil {
		rt.log("[gateway-router] upstream WebSocket proxy failed", map[string]any{
			"gatewayId": target.GatewayID,
			"surface":   target.Surface,
			"error":     err.Error(),
		})
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusBadGateway)
		return
	}

	logSocketError := func(side string, err error) {
		rt.log("[gateway-router] websocket proxy socket error", map[string]any{
			"gatewayId": target.GatewayID,
			"surface":   target.Surface,
			"side":      side,
			"error":     err.Error(),
		})
	}

	failBeforeResponse := func(err error) {
		rt.logUpstreamProxyError(err, "[gateway-router] upstream WebSocket proxy failed", map[string]any{
			"gatewayId": target.GatewayID,
			"surface":   target.Surface,
			"error":     err.Error(),
		})
		_, _ = clientConn.Write([]byte("HTTP/1.1 502 Bad Gateway\r\nConnection: close\r\n\r\n"))
		_ = clientConn.Close()
	}

	origin, err := url.Parse(target.Origin)
	if err != nil {
		failBeforeResponse(err)
		return
	}

	failOverflow := func() {
		_, _ = clientConn.Write([]byte("HTTP/1.1 413 Request Entity Too Large\r\nConnection: close\r\n\r\n"))
		_ = clientConn.Close()
	}

	var bufferedClient []byte
	if clientBuf != nil {
		if n := clientBuf.Reader.Buffered(); n > 0 {
			if n > maxEarlyClientBytes {
				logSocketError("client", errEarlyClientOverflow)
				failOverflow()
				return
			}
			bufferedClient = make([]byte, n)
			if _, err := io.ReadFull(clientBuf.Reader, bufferedClient); err != nil {
				bufferedClient = nil
			}
		}
	}
	maxEarly := maxEarlyClientBytes - len(bufferedClient)

	dialCtx, cancelDial := context.WithTimeout(r.Context(), rt.connectTimeout)
	upstreamConn, err := rt.dialContext(dialCtx, "tcp", originDialAddress(origin))
	cancelDial()
	if err != nil {
		failBeforeResponse(err)
		return
	}

	var (
		preMu         sync.Mutex
		earlyClient   []byte
		preOverflow   atomic.Bool
		preDone       = make(chan struct{})
		handshakeDone = make(chan struct{})
	)
	go func() {
		defer close(preDone)
		tmp := make([]byte, 4096)
		for {
			n, readErr := clientConn.Read(tmp)
			if n > 0 {
				preMu.Lock()
				if len(earlyClient)+n > maxEarly {
					earlyClient = nil
					preOverflow.Store(true)
					preMu.Unlock()
					select {
					case <-handshakeDone:
						return
					default:
						logSocketError("client", errEarlyClientOverflow)
						_ = upstreamConn.Close()
						return
					}
				}
				earlyClient = append(earlyClient, tmp[:n]...)
				preMu.Unlock()
			}
			if readErr != nil {
				select {
				case <-handshakeDone:
					return
				default:
					logSocketError("client", readErr)
					_ = upstreamConn.Close()
					return
				}
			}
		}
	}()

	stopPreReader := func() {
		close(handshakeDone)
		_ = clientConn.SetReadDeadline(time.Now())
		<-preDone
		_ = clientConn.SetReadDeadline(time.Time{})
	}

	outHeaders := make(http.Header)
	copyFilteredHeaders(outHeaders, r.Header)
	outHeaders.Set("Connection", "upgrade")
	upgradeVal := r.Header.Get("Upgrade")
	if upgradeVal == "" {
		upgradeVal = "websocket"
	}
	outHeaders.Set("Upgrade", upgradeVal)

	_ = upstreamConn.SetDeadline(time.Now().Add(rt.connectTimeout))
	if err := writeUpgradeRequest(upstreamConn, r.Method, target.Path, origin.Host, outHeaders); err != nil {
		stopPreReader()
		_ = upstreamConn.Close()
		if preOverflow.Load() {
			failOverflow()
			return
		}
		failBeforeResponse(err)
		return
	}

	upstreamReader := bufio.NewReader(upstreamConn)
	outReq := &http.Request{Method: r.Method}
	resp, err := http.ReadResponse(upstreamReader, outReq)
	if err != nil {
		stopPreReader()
		_ = upstreamConn.Close()
		if preOverflow.Load() {
			failOverflow()
			return
		}
		failBeforeResponse(err)
		return
	}
	_ = upstreamConn.SetDeadline(time.Time{})

	if resp.StatusCode != http.StatusSwitchingProtocols {
		stopPreReader()
		defer resp.Body.Close()
		if preOverflow.Load() {
			_ = upstreamConn.Close()
			failOverflow()
			return
		}

		var headBuf bytes.Buffer
		fmt.Fprintf(&headBuf, "HTTP/1.1 %d %s\r\n", resp.StatusCode, statusReasonPhrase(resp))
		filtered := make(http.Header)
		copyFilteredHeaders(filtered, resp.Header)
		filtered.Set("Connection", "close")
		_ = filtered.Write(&headBuf)
		headBuf.WriteString("\r\n")

		if _, err := clientConn.Write(headBuf.Bytes()); err != nil {
			logSocketError("client", err)
			_ = upstreamConn.Close()
			_ = clientConn.Close()
			return
		}
		if _, err := io.Copy(clientConn, resp.Body); err != nil {
			logSocketError("upstream", err)
		}
		_ = upstreamConn.Close()
		_ = clientConn.Close()
		return
	}

	stopPreReader()
	if preOverflow.Load() {
		_ = upstreamConn.Close()
		failOverflow()
		return
	}

	if rt.sleepWake != nil {
		releaseConn := rt.sleepWake.TrackConnection(target.GatewayID)
		defer releaseConn()
	}

	var headBuf bytes.Buffer
	fmt.Fprintf(&headBuf, "HTTP/%d.%d %d %s\r\n", resp.ProtoMajor, resp.ProtoMinor, resp.StatusCode, statusReasonPhrase(resp))
	_ = resp.Header.Write(&headBuf)
	headBuf.WriteString("\r\n")
	if _, err := clientConn.Write(headBuf.Bytes()); err != nil {
		logSocketError("client", err)
		_ = upstreamConn.Close()
		_ = clientConn.Close()
		return
	}

	if n := upstreamReader.Buffered(); n > 0 {
		proxyHead := make([]byte, n)
		if _, err := io.ReadFull(upstreamReader, proxyHead); err != nil {
			logSocketError("upstream", err)
			_ = upstreamConn.Close()
			_ = clientConn.Close()
			return
		}
		if _, err := clientConn.Write(proxyHead); err != nil {
			logSocketError("client", err)
			_ = upstreamConn.Close()
			_ = clientConn.Close()
			return
		}
	}

	if len(bufferedClient) > 0 {
		if _, err := upstreamConn.Write(bufferedClient); err != nil {
			logSocketError("upstream", err)
			_ = upstreamConn.Close()
			_ = clientConn.Close()
			return
		}
	}
	preMu.Lock()
	early := earlyClient
	earlyClient = nil
	preMu.Unlock()
	if len(early) > 0 {
		if _, err := upstreamConn.Write(early); err != nil {
			logSocketError("upstream", err)
			_ = upstreamConn.Close()
			_ = clientConn.Close()
			return
		}
	}

	var closeOnce sync.Once
	closeBoth := func() {
		closeOnce.Do(func() {
			_ = upstreamConn.Close()
			_ = clientConn.Close()
		})
	}

	upstreamToClientDone := make(chan struct{})
	proxy := &activeWSProxy{
		clientConn:           clientConn,
		upstreamConn:         upstreamConn,
		upstreamToClientDone: upstreamToClientDone,
		closeBoth:            closeBoth,
	}
	rt.trackWS(proxy)
	defer rt.untrackWS(proxy)

	var upstreamSrc io.Reader = upstreamConn
	var clientSrc io.Reader = clientConn
	if rt.sleepWake != nil {
		upstreamSrc = &activityTrackingReader{r: upstreamConn, gatewayID: target.GatewayID, tracker: rt.sleepWake}
		clientSrc = &activityTrackingReader{r: clientConn, gatewayID: target.GatewayID, tracker: rt.sleepWake}
	}

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		defer close(upstreamToClientDone)
		_, copyErr := io.Copy(clientConn, upstreamSrc)
		if copyErr != nil && !errors.Is(copyErr, net.ErrClosed) && !errors.Is(copyErr, io.ErrClosedPipe) {
			var netErr net.Error
			if rt.draining.Load() && errors.As(copyErr, &netErr) && netErr.Timeout() {
				return
			}
			logSocketError("upstream", copyErr)
			closeBoth()
			return
		}
		if cw, ok := clientConn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		} else {
			closeBoth()
		}
	}()

	go func() {
		defer wg.Done()
		_, copyErr := io.Copy(upstreamConn, clientSrc)
		if copyErr != nil && !errors.Is(copyErr, net.ErrClosed) && !errors.Is(copyErr, io.ErrClosedPipe) {
			logSocketError("client", copyErr)
			closeBoth()
			return
		}
		if cw, ok := upstreamConn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		} else {
			closeBoth()
		}
	}()

	wg.Wait()
	closeBoth()
}

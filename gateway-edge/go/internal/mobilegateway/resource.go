package mobilegateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawcontrol"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
)

var (
	bearerRe        = regexp.MustCompile(`^Bearer ([A-Za-z0-9_.~-]+)$`)
	pluginCookieRe  = regexp.MustCompile(`^__openclaw_plugin_tab_auth_[a-f0-9]+_[A-Za-z0-9_-]+=`)
	cookiePathRe    = regexp.MustCompile(`(?i)Path=([^;]*)`)
	nonDocumentRe   = regexp.MustCompile(`^/(?:__openclaw__|api|avatar)(?:/|$)`)
	publicAssetRe   = regexp.MustCompile(`^/(?:assets|fonts|themes|provider-icons)/[A-Za-z0-9@+._/-]+$`)
	nativeOnlyRe    = regexp.MustCompile(`^/(?:api/artifacts/download|plugins|__openclaw__/(?:browser|computer|board))/`)
	artifactRe      = regexp.MustCompile(`^/api/artifacts/download/[A-Za-z0-9_-]+$`)
	mediaTicketRe   = regexp.MustCompile(`^v1\.[A-Za-z0-9_.-]+$`)
	requestHeaders  = []string{"Accept", "Content-Type", "Content-Length", "Range", "If-None-Match"}
	responseHeaders = []string{"Content-Type", "Content-Length", "Content-Disposition", "Content-Range", "Accept-Ranges", "Etag"}
)

var (
	errNoCredential = errors.New("mobile-credential-required")
	errInactive     = errors.New("Mobile enrollment inactive")
	errNoScope      = errors.New("mobile-token-unrecorded")
)

type ResourceOptions struct {
	GatewayID             string
	Getenv                func(string) string
	Broker                Broker
	RPC                   RPC
	Limiter               *openclawcontrol.ResourceLimiter
	Enrollments           *Enrollments
	Client                *http.Client
	AuthorizationInterval time.Duration
	IdleTimeout           time.Duration
	Log                   func(message string, fields map[string]any)
	TrustHops             int
}

type resource struct {
	url                                        *url.URL
	navigation, publicAsset, allowed, readable bool
	upstreamPath                               string
}

func classify(path, gatewayID string) resource {
	u, err := url.ParseRequestURI(path)
	if err != nil || strings.Contains(u.RawQuery, ";") {
		return resource{}
	}
	if _, err := url.ParseQuery(u.RawQuery); err != nil {
		return resource{}
	}
	media := isMediaResource(u)
	if _, err := openclawcontrol.OpenClawControlUpstreamPath("/openclaw"+path, gatewayID); err != nil && !media {
		return resource{}
	}
	control := openclawcontrol.IsOpenClawControlHTTPResource("/openclaw"+path, gatewayID)
	r := resource{url: u}
	r.navigation = (control || u.Path == "/settings") && !nonDocumentRe.MatchString(u.Path)
	r.publicAsset = r.navigation || u.Path == "/" || u.Path == "/control-ui-config.json" || publicAssetRe.MatchString(u.Path)
	r.allowed = r.navigation || control || media || nativeOnlyRe.MatchString(u.Path)
	r.readable = artifactRe.MatchString(u.Path) || u.Path == "/__openclaw__/assistant-media" && mediaTicketRe.MatchString(u.Query().Get("mediaTicket")) && len(u.Query().Get("mediaTicket")) <= 4099
	r.upstreamPath = u.RequestURI()
	if r.publicAsset || control || media || strings.HasPrefix(u.Path, "/plugins/assets/") {
		r.upstreamPath = "/g/" + gatewayID + "/openclaw" + r.upstreamPath
	}
	return r
}

func NewResourceHandler(opts ResourceOptions) http.Handler {
	if opts.Limiter == nil {
		opts.Limiter = openclawcontrol.NewMobileResourceLimiter()
	}
	if opts.Enrollments == nil {
		opts.Enrollments = NewEnrollments()
	}
	if opts.Client == nil {
		opts.Client = &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: 30 * time.Second}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	if opts.IdleTimeout == 0 {
		opts.IdleTimeout = 30 * time.Second
	}
	if opts.AuthorizationInterval == 0 {
		opts.AuthorizationInterval = 10 * time.Second
	}
	if opts.Log == nil {
		opts.Log = func(string, map[string]any) {}
	}
	if opts.TrustHops <= 0 {
		if opts.Getenv != nil {
			if raw := strings.TrimSpace(opts.Getenv("OCTOGEE_TRUST_PROXY_HOPS")); raw != "" {
				if hops, err := auth.TrustProxyHopsFromEnv(raw); err == nil {
					opts.TrustHops = hops
				} else {
					opts.TrustHops = 2
				}
			} else {
				opts.TrustHops = 2
			}
		} else {
			opts.TrustHops = 2
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, path, ok := Route(r.RequestURI, opts.GatewayID)
		res := classify(path, opts.GatewayID)
		if !ok || !Enabled(opts.Getenv) || !res.allowed || r.Header.Get("Upgrade") != "" ||
			(r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodPost && r.Method != http.MethodPut) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var cookies []string
		for _, c := range strings.Split(r.Header.Get("Cookie"), ";") {
			if c = strings.TrimSpace(c); pluginCookieRe.MatchString(c) {
				cookies = append(cookies, c)
			}
		}
		token := ""
		if m := bearerRe.FindStringSubmatch(r.Header.Get("Authorization")); m != nil && len(m[1]) <= 4096 {
			token = m[1]
		}
		binding, err := access(r.Context(), opts, id, token, res, len(cookies) > 0)
		if err != nil || (token == "" && r.Method != http.MethodGet && r.Method != http.MethodHead) {
			if err != nil {
				opts.Log("Mobile HTTP access refused", map[string]any{"enrollmentId": id, "error": err.Error()})
			}
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		release, ok := opts.Limiter.AcquireRequest(openclawcontrol.ResourceIdentity{UID: binding.UID, GatewayID: opts.GatewayID, SessionID: binding.ID})
		if !ok {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		defer release()
		proxy(w, r, opts, binding, token, cookies, res)
	})
}

func access(ctx context.Context, opts ResourceOptions, id, token string, res resource, hasPluginCookie bool) (*Binding, error) {
	op, fields := "inspect", map[string]any(nil)
	if token != "" {
		op, fields = "http", map[string]any{"tokenHash": Digest(token)}
	} else if !res.publicAsset && !res.readable && !(hasPluginCookie && strings.HasPrefix(res.url.Path, "/plugins/")) {
		return nil, errNoCredential
	}
	binding, err := opts.Broker.Call(ctx, op, id, fields)
	if err != nil {
		return nil, err
	}
	if token != "" && tokenScopes(binding, token) == nil {
		return nil, errNoScope
	}
	if res.publicAsset {
		return binding, nil
	}
	if binding.State != "active" {
		return nil, errInactive
	}
	if err := checkNative(ctx, opts.Broker, opts.RPC, opts.Enrollments, binding, "operator"); err != nil {
		return nil, err
	}
	if token != "" {
		if binding, err = opts.Broker.Call(ctx, "http", id, fields); err != nil {
			return nil, err
		}
		if tokenScopes(binding, token) == nil {
			return nil, errNoScope
		}
	}
	return binding, nil
}

func tokenScopes(binding *Binding, token string) []string {
	hash := Digest(token)
	for _, t := range binding.HTTPTokens {
		if t.Hash == hash {
			if t.Scopes == nil {
				return []string{}
			}
			return t.Scopes
		}
	}
	return nil
}

func reauthorize(ctx context.Context, opts ResourceOptions, binding *Binding, token string) error {
	op, fields := "authorize", map[string]any(nil)
	if token != "" {
		op, fields = "http", map[string]any{"tokenHash": Digest(token)}
	}
	current, err := opts.Broker.Call(ctx, op, binding.ID, fields)
	if err != nil {
		return err
	}
	if current.State != "active" {
		return errInactive
	}
	return checkNative(ctx, opts.Broker, opts.RPC, opts.Enrollments, current, "operator")
}

func proxy(w http.ResponseWriter, r *http.Request, opts ResourceOptions, binding *Binding, token string, cookies []string, res resource) {
	base, err := openclawcontrol.OpenClawControlUpstreamBase(opts.Getenv)
	if err != nil {
		opts.Log("Mobile HTTP upstream unavailable", map[string]any{"error": err.Error()})
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	revoked := make(chan struct{})
	if !res.publicAsset {
		go func() {
			ticker := time.NewTicker(opts.AuthorizationInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if err := reauthorize(ctx, opts, binding, token); err != nil && ctx.Err() == nil {
						close(revoked)
						cancel()
						return
					}
				}
			}
		}()
	}
	idle := time.AfterFunc(opts.IdleTimeout, cancel)
	defer idle.Stop()
	body := r.Body
	if r.ContentLength != 0 {
		body = idleBody{ReadCloser: r.Body, timer: idle, timeout: opts.IdleTimeout}
	}
	upReq, err := http.NewRequestWithContext(ctx, r.Method, base.Scheme+"://"+base.Host+res.upstreamPath, body)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	upReq.ContentLength = r.ContentLength
	for _, name := range requestHeaders {
		if v := r.Header.Get(name); v != "" {
			upReq.Header.Set(name, v)
		}
	}
	if token != "" {
		identity, err := openclawrpc.OpenClawProxyIdentityHeaders(binding.UID, auth.ClientIP(r, opts.TrustHops), "https", "")
		origin, originErr := openclawrpc.OpenClawProxyOrigin(opts.Getenv)
		if err != nil || originErr != nil {
			logErr := err
			if logErr == nil {
				logErr = originErr
			}
			opts.Log("Mobile HTTP proxy identity unavailable", map[string]any{"error": logErr.Error()})
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		for k := range identity {
			upReq.Header.Set(k, identity.Get(k))
		}
		upReq.Header.Set("Origin", origin)
		upReq.Header.Set("Authorization", "Bearer "+token)
		upReq.Header.Set("X-Openclaw-Scopes", strings.Join(tokenScopes(binding, token), ","))
	}
	if len(cookies) > 0 {
		upReq.Header.Set("Cookie", strings.Join(cookies, "; "))
	}
	resp, err := opts.Client.Do(upReq)
	if err != nil {
		opts.Log("Mobile HTTP upstream failed", map[string]any{"error": err.Error()})
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	idle.Reset(opts.IdleTimeout)
	resp.Body = idleBody{ReadCloser: resp.Body, timer: idle, timeout: opts.IdleTimeout}
	relay(w, r, resp, res, "/g/"+opts.GatewayID+"/openclaw", "/g/"+opts.GatewayID+"/openclaw/mobile/"+binding.ID, opts.Log)
	select {
	case <-revoked:
		panic(http.ErrAbortHandler)
	default:
	}
}

func relay(w http.ResponseWriter, r *http.Request, resp *http.Response, res resource, controlBase, basePath string, log func(string, map[string]any)) {
	h := w.Header()
	for _, name := range responseHeaders {
		if v, ok := resp.Header[name]; ok {
			h[name] = v
		}
	}
	for _, c := range resp.Header.Values("Set-Cookie") {
		if pluginCookieRe.MatchString(c) {
			h.Add("Set-Cookie", cookiePathRe.ReplaceAllStringFunc(c, func(m string) string { return "Path=" + basePath + m[len("Path="):] }))
		}
	}
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	config := res.url.Path == "/control-ui-config.json"
	if r.Method == http.MethodHead || !config && !(res.navigation && strings.Contains(resp.Header.Get("Content-Type"), "text/html")) {
		w.WriteHeader(resp.StatusCode)
		if r.Method != http.MethodHead {
			stream(w, resp.Body)
		}
		return
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20+1))
	var out []byte
	if err == nil && len(raw) <= 1<<20 {
		if config {
			var doc map[string]any
			if err = json.Unmarshal(raw, &doc); err == nil && doc != nil {
				doc["basePath"] = basePath
				out, err = json.Marshal(doc)
			}
		} else {
			var html string
			html, err = projectDocument(string(raw), basePath, controlBase)
			out = []byte(html)
		}
	}
	if err != nil || out == nil {
		log("Mobile Control UI metadata rejected", nil)
		panic(http.ErrAbortHandler)
	}
	h.Del("Content-Length")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(out)
}

func stream(w http.ResponseWriter, body io.Reader) {
	flusher := http.NewResponseController(w)
	_ = flusher.Flush()
	buf := make([]byte, 32<<10)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				panic(http.ErrAbortHandler)
			}
			_ = flusher.Flush()
		}
		if err == io.EOF {
			return
		}
		if err != nil {
			panic(http.ErrAbortHandler)
		}
	}
}

type idleBody struct {
	io.ReadCloser
	timer   *time.Timer
	timeout time.Duration
}

func (b idleBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.timer.Reset(b.timeout)
	}
	return n, err
}

package mobilegateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawcontrol"
)

var (
	pluginCookieRe  = regexp.MustCompile(`^__openclaw_plugin_tab_auth_[a-f0-9]+_[A-Za-z0-9_-]+=`)
	cookiePathRe    = regexp.MustCompile(`(?i)Path=([^;]*)`)
	nonDocumentRe   = regexp.MustCompile(`^/(?:__openclaw__|api|avatar)(?:/|$)`)
	publicAssetRe   = regexp.MustCompile(`^/(?:assets|fonts|themes|provider-icons)/[A-Za-z0-9@+._/-]+$`)
	nativeOnlyRe    = regexp.MustCompile(`^/(?:api/artifacts/download|plugins|__openclaw__/(?:browser|computer|board))/`)
	requestHeaders  = []string{"Accept", "Content-Type", "Content-Length", "Range", "If-None-Match"}
	responseHeaders = []string{"Content-Type", "Content-Length", "Content-Disposition", "Content-Range", "Accept-Ranges", "Etag"}
)

type ResourceOptions struct {
	GatewayID string
	Getenv    func(string) string
	Broker    Broker
	Limiter   *openclawcontrol.ResourceLimiter
	Client    *http.Client
	Log       func(message string, fields map[string]any)
}

type resource struct {
	url                              *url.URL
	navigation, publicAsset, allowed bool
	upstreamPath                     string
}

func classify(path, gatewayID string) resource {
	u, err := url.ParseRequestURI(path)
	if err != nil {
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
	r.upstreamPath = u.RequestURI()
	if r.publicAsset || control || media || strings.HasPrefix(u.Path, "/plugins/assets/") {
		r.upstreamPath = "/g/" + gatewayID + "/openclaw" + r.upstreamPath
	}
	return r
}

func NewResourceHandler(opts ResourceOptions) http.Handler {
	if opts.Limiter == nil {
		opts.Limiter = openclawcontrol.NewResourceLimiter()
	}
	if opts.Client == nil {
		opts.Client = &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: 30 * time.Second}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	if opts.Log == nil {
		opts.Log = func(string, map[string]any) {}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, path, ok := Route(r.RequestURI, opts.GatewayID)
		res := classify(path, opts.GatewayID)
		if !ok || !Enabled(opts.Getenv) || !res.allowed || r.Header.Get("Upgrade") != "" ||
			(r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodPost && r.Method != http.MethodPut) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if !res.publicAsset || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		binding, err := opts.Broker.Call(r.Context(), "inspect", id, nil)
		if err != nil {
			opts.Log("Mobile HTTP access refused", map[string]any{"enrollmentId": id, "error": err.Error()})
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		release, ok := opts.Limiter.AcquireRequest(openclawcontrol.ResourceIdentity{UID: binding.UID, GatewayID: opts.GatewayID, SessionID: binding.ID})
		if !ok {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		defer release()
		proxy(w, r, opts, binding, res)
	})
}

func proxy(w http.ResponseWriter, r *http.Request, opts ResourceOptions, binding *Binding, res resource) {
	base, err := openclawcontrol.OpenClawControlUpstreamBase(opts.Getenv)
	if err != nil {
		opts.Log("Mobile HTTP upstream unavailable", map[string]any{"error": err.Error()})
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	upReq, err := http.NewRequestWithContext(r.Context(), r.Method, base.Scheme+"://"+base.Host+res.upstreamPath, r.Body)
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
	resp, err := opts.Client.Do(upReq)
	if err != nil {
		opts.Log("Mobile HTTP upstream failed", map[string]any{"error": err.Error()})
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	relay(w, r, resp, res, "/g/"+opts.GatewayID+"/openclaw", "/g/"+opts.GatewayID+"/openclaw/mobile/"+binding.ID, opts.Log)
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

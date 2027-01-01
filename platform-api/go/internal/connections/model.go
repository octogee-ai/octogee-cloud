package connections

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/netaddr"
)

const modelCredentials = "/api/model-credentials"
const subscriptionPath = modelCredentials + "/subscription/"

func (d Deps) mountModels(mux *http.ServeMux) {
	for _, method := range []string{"POST", "DELETE"} {
		h := middleware.LimitAuthenticationFailures(d.user(30, d.modelKey))
		mux.Handle(method+" "+modelCredentials, h)
		mux.Handle(method+" "+modelCredentials+"/{$}", h)
	}
	mux.Handle("GET "+subscriptionPath+"connection", d.user(30, d.subscriptionConnection))
	for _, op := range []string{"verify", "revoke", "token", "disconnect"} {
		mux.Handle("POST "+subscriptionPath+op, d.user(30, d.subscriptionChange))
	}
	for _, op := range []string{"sync-back", "auth-state", "capture"} {
		mux.HandleFunc("POST "+subscriptionPath+op, d.subscriptionCallback)
	}
}

var staticProviders = []string{"openai", "anthropic", "openrouter", "grok", "minimax", "openai-compatible"}
var staticEndpoints = map[string]string{
	"openai":     "https://api.openai.com/v1/models",
	"anthropic":  "https://api.anthropic.com/v1/messages",
	"openrouter": "https://openrouter.ai/api/v1/models",
	"grok":       "https://api.x.ai/v1/models",
	"minimax":    "https://api.minimax.io/v1/models",
}
var credentialSlug = regexp.MustCompile("^[a-z0-9][a-z0-9-]*$")
var modelName = regexp.MustCompile("^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$")

func validateKey(provider string, b map[string]any) (string, string) {
	base, model := str(b["baseUrl"]), str(b["model"])
	u, err := url.Parse(base)
	if b["baseUrl"] != nil && b["baseUrl"] != "" {
		if provider != "openai-compatible" {
			return "", "baseUrl is only supported for openai-compatible providers"
		}
		if err != nil || u.Hostname() == "" || u.User != nil || u.Scheme != "https" || u.RawQuery != "" || u.Fragment != "" {
			v, _ := json.Marshal(b["baseUrl"])
			return "", "Invalid baseUrl: " + string(v) + " — must be https without query/fragment"
		}
	}
	if b["model"] != nil && b["model"] != "" && (!modelName.MatchString(model) || slices.Contains(strings.Split(model, "/"), "..")) {
		v, _ := json.Marshal(b["model"])
		return "", "Invalid model: " + string(v)
	}
	raw, ok := b["apiKey"].(string)
	key := strings.TrimSpace(raw)
	switch {
	case !ok:
		return "", "API key is required"
	case key == "":
		return "", "API key is required (empty)"
	case provider == "anthropic" && !strings.HasPrefix(key, "sk-ant-"):
		return "", `Anthropic keys must start with "sk-ant-"`
	case provider == "openai" && strings.HasPrefix(key, "sk-ant-"):
		return "", "That looks like an Anthropic key — pick the Anthropic provider, not OpenAI"
	case provider == "openai" && !strings.HasPrefix(key, "sk-"):
		return "", `OpenAI keys must start with "sk-" (or sk-proj- / sk-svcacct-)`
	case (provider == "openai" || provider == "anthropic") && len(key) < 32:
		return "", "API key is too short (suspected truncation)"
	case strings.IndexFunc(key, unicode.IsSpace) >= 0:
		return "", "API key contains whitespace"
	}
	return key, ""
}

// Check each resolved address at the actual dial, including DNS retries. Never
// follow redirects or use the fleet's proxy settings for a custom endpoint.
func compatibleDial(_ context.Context, _, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	ip := netaddr.Destination(ap.Addr())
	if err != nil || !ip.IsGlobalUnicast() || ip.IsPrivate() || netip.MustParsePrefix("100.64.0.0/10").Contains(ip) || netip.MustParsePrefix("0.0.0.0/8").Contains(ip) || netip.MustParsePrefix("34.118.224.0/20").Contains(ip) {
		return errProbeHost
	}
	return nil
}

var errProbeHost = errors.New("baseUrl host not permitted")

type probeLookup func(context.Context, string, string) ([]netip.Addr, error)

func compatibleEndpoint(ctx context.Context, base string, lookup probeLookup) (*url.URL, string, string, error) {
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return nil, "", "", errProbeHost
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" || host == "localhost" || strings.Contains(host, "%") || strings.HasSuffix(host, ".internal") || strings.HasSuffix(host, ".local") || (!strings.ContainsAny(host, ".:")) {
		return nil, "", "", errProbeHost
	}
	port := uint64(443)
	if raw := u.Port(); raw != "" {
		port, err = strconv.ParseUint(raw, 10, 16)
		if err != nil || port == 0 {
			return nil, "", "", errProbeHost
		}
	}
	ips, err := lookup(ctx, "ip", host)
	if err != nil {
		return nil, "", "", err
	}
	if len(ips) == 0 {
		return nil, "", "", errProbeHost
	}
	var pinned netip.AddrPort
	for _, ip := range ips {
		ap := netip.AddrPortFrom(ip.Unmap(), uint16(port))
		if compatibleDial(ctx, "tcp", ap.String(), nil) != nil {
			return nil, "", "", errProbeHost
		}
		if !pinned.IsValid() || ap.Addr().Is4() && !pinned.Addr().Is4() {
			pinned = ap
		}
	}
	target := &url.URL{Scheme: "https", Host: pinned.String(), Path: strings.TrimSuffix(u.Path, "/") + "/models"}
	return target, u.Host, host, nil
}

func (d Deps) probeKey(ctx context.Context, provider, key, base string) (status int, detail string) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	endpoint := staticEndpoints[provider]
	var authority string
	client := *d.Client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if provider == "openai-compatible" {
		if base == "" {
			return 0, "baseUrl is required for openai-compatible providers"
		}
		target, requested, host, err := compatibleEndpoint(ctx, base, net.DefaultResolver.LookupNetIP)
		if err != nil {
			if errors.Is(err, errProbeHost) {
				return 0, errProbeHost.Error()
			}
			return 0, "baseUrl host could not be resolved"
		}
		dialer := net.Dialer{ControlContext: compatibleDial}
		client.Transport = &http.Transport{DialContext: dialer.DialContext, DisableKeepAlives: true, TLSClientConfig: &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}}
		authority = requested
		endpoint = target.String()
	}
	method := http.MethodGet
	var body io.Reader
	if provider == "anthropic" {
		method = http.MethodPost
		body = strings.NewReader(`{"model":"claude-haiku-4-5-20251001","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return 0, "Invalid baseUrl"
	}
	if authority != "" {
		req.Host = authority
	}
	if provider == "anthropic" {
		req.Header.Set("x-api-key", key)
		req.Header.Set("anthropic-version", "2023-06-01")
		req.Header.Set("Content-Type", "application/json")
	} else {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := client.Do(req)
	if err != nil {
		var dns *net.DNSError
		switch {
		case errors.Is(err, errProbeHost):
			return 0, errProbeHost.Error()
		case errors.Is(err, context.DeadlineExceeded):
			return -1, "Probe timed out after 8000ms"
		case provider == "openai-compatible" && errors.As(err, &dns):
			return 0, "baseUrl host could not be resolved"
		}
		return -1, "Probe failed"
	}
	defer resp.Body.Close()
	status = resp.StatusCode
	if status >= 200 && status < 300 {
		return status, ""
	}
	var result struct {
		Error   struct{ Type, Message string }
		Message string
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 65536)).Decode(&result)
	for _, s := range []string{result.Error.Type, result.Error.Message, result.Message} {
		if s != "" && len(s) <= 512 && !strings.Contains(s, key) {
			return status, s
		}
	}
	return status, fmt.Sprintf("Upstream returned HTTP %d", status)
}

func modelServiceError(w http.ResponseWriter, err error) {
	if errors.Is(err, platformstate.ErrSubscriptionBusy) {
		problem(w, 409, "Another subscription change is in progress. Try again.")
		return
	}
	problem(w, 503, "Model credential service unavailable")
}

func (d Deps) syncModels(ctx context.Context, u *platformstate.PlatformUserRecord) {
	if d.TriggerCredentialSync != nil && u.Gateway != nil && u.Gateway.GatewayID != "" {
		_ = d.TriggerCredentialSync(ctx, u.UID)
	}
}

func (d Deps) modelKey(w http.ResponseWriter, r *http.Request, u *platformstate.PlatformUserRecord) {
	ctx := r.Context()
	remove := r.Method == "DELETE"
	if u.Slug == nil || !credentialSlug.MatchString(*u.Slug) {
		if remove {
			problem(w, 400, "No model credential to remove")
		} else {
			problem(w, 400, "User has no provisioned workspace — cannot register BYOT")
		}
		return
	}
	if d.Secrets == nil {
		modelServiceError(w, nil)
		return
	}
	slug, uid := *u.Slug, u.UID
	var provider, key, fp string
	var base, model *string
	if !remove {
		b, ok := bodyObject(w, r)
		if !ok {
			return
		}
		provider = "anthropic"
		if b["provider"] != nil {
			provider = str(b["provider"])
		}
		if !slices.Contains(staticProviders, provider) {
			jsonReply(w, 400, map[string]any{"error": fmt.Sprint("Unsupported provider: ", b["provider"]), "supportedProviders": staticProviders})
			return
		}
		var why string
		key, why = validateKey(provider, b)
		if why != "" {
			problem(w, 400, why)
			return
		}
		if v := str(b["baseUrl"]); v != "" {
			base = &v
		}
		if v := str(b["model"]); v != "" {
			model = &v
		}
		if status, detail := d.probeKey(ctx, provider, key, str(b["baseUrl"])); detail != "" {
			code := 400
			out := map[string]any{"error": "API key validation failed", "detail": detail}
			if status > 0 {
				out["httpStatus"] = status
			}
			if status < 0 || status == 429 || status >= 500 {
				code = 503
				out["error"] = "Couldn't validate your key right now (" + provider + " is unavailable). Please try again in a minute."
			}
			jsonReply(w, code, out)
			return
		}
	}
	err := d.Store.WithSubscriptionOwner(ctx, uid, false, func() error {
		old, err := d.Store.Secrets.GetModelCredential(ctx, uid)
		if err != nil {
			return err
		}
		previous := ""
		if old != nil && old.Active && slices.Contains(staticProviders, old.Provider) {
			previous = old.Provider
		}
		namePrefix := "byok-" + slug + "-"
		if remove {
			if previous == "" {
				previous = "anthropic"
			}
			if _, err = d.Secrets.ArchiveSecret(ctx, namePrefix+previous); err != nil {
				return err
			}
			return d.Store.Secrets.DeleteModelCredential(ctx, uid)
		}
		name := namePrefix + provider
		label := strings.ToLower(uid)
		version, err := d.Secrets.WriteSecret(ctx, secretstore.SecretWrite{Name: name, Value: key, Labels: map[string]string{"uid": label[:min(len(label), 63)], "slug": slug, "provider": provider}})
		if err != nil {
			return err
		}
		hash := fmt.Sprintf("%x", sha256.Sum256([]byte(version)))[:12]
		k := []rune(key)
		switch {
		case len(k) < 12:
			fp = "••••"
		case len(k) < 20:
			fp = "••••" + string(k[len(k)-4:])
		default:
			fp = string(k[:6]) + "…" + string(k[len(k)-4:])
		}
		err = d.Store.Secrets.PutModelCredential(ctx, platformstate.ModelCredentialRecord{UID: uid, Provider: provider, Mode: "api_key", Active: true, Status: "active", ReasonCode: "ok", SecretName: name, AddedAt: d.Now().UnixMilli(), Fingerprint: &fp, KeyHash: &hash, BaseURL: base, Model: model})
		if err == nil && previous != "" && previous != provider {
			_, _ = d.Secrets.ArchiveSecret(ctx, namePrefix+previous)
		}
		return err
	})
	if err != nil {
		modelServiceError(w, err)
		return
	}
	d.syncModels(ctx, u)
	if remove {
		jsonReply(w, 200, map[string]any{"success": true, "message": "Model credential removed. Reverting to platform billing."})
		return
	}
	jsonReply(w, 200, map[string]any{"success": true, "provider": provider, "fingerprint": fp, "status": "active", "message": "Model credential validated and stored."})
}

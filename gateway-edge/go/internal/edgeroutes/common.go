package edgeroutes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/workspace"
)

const defaultProjectedSATokenPath = "/var/run/secrets/octogee-api/token"

var mattermostIDRe = regexp.MustCompile(`^[a-z0-9]{26}$`)
var octogeeAPISvcHostRe = regexp.MustCompile(`^octogee-api\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?\.svc\.cluster\.local$`)
var safeAgentIDRe = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)

type GatewayIDContextKey struct{}

func GatewayIDFromContext(r *http.Request) string {
	if v, ok := r.Context().Value(GatewayIDContextKey{}).(string); ok {
		return v
	}
	return ""
}

func WithGatewayID(r *http.Request, gwID string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), GatewayIDContextKey{}, gwID))
}

func getenvOrDefault(getenv func(string) string) func(string) string {
	if getenv != nil {
		return getenv
	}
	return os.Getenv
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func readJSONBody(r *http.Request, maxBytes int64, dst any) error {
	if maxBytes <= 0 {
		maxBytes = 1024 * 1024
	}
	limited := io.LimitReader(r.Body, maxBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return err
	}
	if int64(len(raw)) > maxBytes {
		return errors.New("request body too large")
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return errors.New("empty json body")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(dst)
}

func readJSONObject(r *http.Request, maxBytes int64) (map[string]any, error) {
	var m map[string]any
	if err := readJSONBody(r, maxBytes, &m); err != nil {
		return nil, err
	}
	if m == nil {
		return nil, errors.New("expected json object")
	}
	return m, nil
}

func readSAToken(tokenPath string, getenv func(string) string) (string, error) {
	p := strings.TrimSpace(tokenPath)
	if p == "" {
		p = strings.TrimSpace(getenv("OCTOGEE_API_SA_TOKEN_PATH"))
	}
	if p == "" {
		p = defaultProjectedSATokenPath
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", errors.New("empty projected service account token")
	}
	return tok, nil
}

func trustedBrokerBaseURL(raw string, getenv func(string) string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return "", errors.New("broker URL is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil || !u.IsAbs() || (u.Scheme != "http" && u.Scheme != "https") {
		return "", errors.New("broker URL must be an absolute http(s) URL")
	}
	host := strings.ToLower(u.Hostname())
	if host != "octogee-api" && host != "localhost" && host != "127.0.0.1" && !octogeeAPISvcHostRe.MatchString(host) {
		allowEnv := strings.TrimSpace(getenv("OCTOGEE_TRUSTED_BROKER_HOST"))
		if allowEnv == "" || strings.ToLower(allowEnv) != host {
			return "", fmt.Errorf("broker URL host %q is not trusted", host)
		}
	}
	return trimmed, nil
}

func doInternalRequest(
	ctx context.Context,
	client *http.Client,
	method string,
	targetURL string,
	headers map[string]string,
	body []byte,
	tokenPath string,
	requireProjectedToken bool,
	getenv func(string) string,
) (*http.Response, error) {
	return doInternalStream(ctx, client, method, targetURL, headers, bytesBody(body), int64(len(body)), tokenPath, requireProjectedToken, getenv)
}

func bytesBody(body []byte) func() (io.ReadCloser, error) {
	if body == nil {
		return nil
	}
	return func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
}

func doInternalStream(
	ctx context.Context,
	client *http.Client,
	method string,
	targetURL string,
	headers map[string]string,
	openBody func() (io.ReadCloser, error),
	size int64,
	tokenPath string,
	requireProjectedToken bool,
	getenv func(string) string,
) (*http.Response, error) {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, method, targetURL, nil)
	if err != nil {
		return nil, err
	}
	if openBody != nil {
		if req.Body, err = openBody(); err != nil {
			return nil, err
		}
		req.GetBody = openBody
		req.ContentLength = size
		if size == 0 {
			req.Body.Close()
			req.Body, req.GetBody = http.NoBody, func() (io.ReadCloser, error) { return http.NoBody, nil }
		}
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	saToken, tokErr := readSAToken(tokenPath, getenv)
	if tokErr != nil {
		if requireProjectedToken {
			return nil, fmt.Errorf("projected service account token unavailable: %w", tokErr)
		}
	} else {
		req.Header.Set(auth.GatewayK8sSATokenHeader, saToken)
	}
	noRedirect := *client
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return noRedirect.Do(req)
}

func isValidMattermostID(v any) bool {
	s, ok := v.(string)
	return ok && mattermostIDRe.MatchString(s)
}

func uidFromRequest(r *http.Request) string {
	uid, _ := auth.UIDFromContext(r.Context())
	return uid
}

func isValidGatewayID(v string) bool {
	return auth.IsValidGatewayID(v)
}

func isValidUsername(v string) bool {
	return workspace.IsValidUsername(v)
}

func toMap(v any) (map[string]any, bool) {
	m, ok := v.(map[string]any)
	return m, ok && m != nil
}

func jsonInt(v any, minVal, maxVal int64) (int64, bool) {
	switch n := v.(type) {
	case json.Number:
		iv, err := n.Int64()
		if err != nil {
			return 0, false
		}
		return iv, iv >= minVal && iv <= maxVal
	case float64:
		iv := int64(n)
		if float64(iv) != n {
			return 0, false
		}
		return iv, iv >= minVal && iv <= maxVal
	case int:
		iv := int64(n)
		return iv, iv >= minVal && iv <= maxVal
	case int64:
		return n, n >= minVal && n <= maxVal
	default:
		return 0, false
	}
}

func nonBlankExactString(v any) (string, bool) {
	s, ok := v.(string)
	return s, ok && len(s) > 0 && strings.TrimSpace(s) == s
}

func exactKeysAllowed(m map[string]any, allowed map[string]bool) bool {
	for k := range m {
		if !allowed[k] {
			return false
		}
	}
	return true
}

func containsControlChars(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 31 || c == 127 {
			return true
		}
	}
	return false
}

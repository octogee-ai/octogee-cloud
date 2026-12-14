package provisioningsync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

type object = map[string]any

var errUnavailable = errors.New("provisioning service unavailable")
var errResponse = errors.New("invalid provisioning response")
var errConflict = errors.New("chat-id-mismatch")
var errSlug = errors.New("slug-mismatch")
var namespaceLabel = regexp.MustCompile("^[a-z0-9][a-z0-9-]{0,62}$")

type Sync struct {
	store                 *platformstate.Store
	client                *http.Client
	base, tokenPath, home string
	mu                    sync.Mutex
	failures, refused     map[string]object
}

func New(db *platformstate.Store, env map[string]string) (*Sync, error) {
	endpoint := strings.TrimSpace(env["PROVISIONING_SERVICE_URL"])
	if endpoint == "" {
		return nil, nil
	}
	ns := strings.TrimSpace(env["K8S_NAMESPACE"])
	token := strings.TrimSpace(env["PROVISIONING_SERVICE_TOKEN_PATH"])
	if token == "" || !namespaceLabel.MatchString(ns) {
		return nil, errors.New("invalid provisioning service configuration")
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host != "provisioning-service."+ns+".svc.cluster.local:8080" && u.Host != "provisioning-service:8080" || u.Scheme != "http" && u.Scheme != "https" || u.User != nil || u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("expected namespace-local provisioning service")
	}
	home := strings.TrimSpace(env["OPENCLAW_DIR"])
	if home == "" {
		dir, err := os.UserHomeDir()
		if err != nil {
			dir = "/home/node"
		}
		home = filepath.Join(dir, ".openclaw")
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	return &Sync{store: db, base: u.Scheme + "://" + u.Host, tokenPath: token, home: home, client: &http.Client{Timeout: 75 * time.Second, Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, failures: map[string]object{}, refused: map[string]object{}}, nil
}
func userPath(uid string) string {
	if uid == "" || uid == "." || uid == ".." || strings.ContainsAny(uid, "/\\\x00") {
		return ""
	}
	return "/v1/users/" + url.PathEscape(uid) + "/provisioning"
}

type serviceError int

func (e serviceError) Error() string { return fmt.Sprintf("provisioning service HTTP %d", e) }
func (s *Sync) request(ctx context.Context, method, path string, query url.Values, body object, key string, out any) error {
	if !strings.HasPrefix(path, "/v1/") {
		return errResponse
	}
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return errResponse
		}
		reader = bytes.NewReader(data)
	}
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	if !query.Has("watch") {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, method, s.base+path, reader)
	if err != nil {
		return errResponse
	}
	raw, err := os.ReadFile(s.tokenPath)
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return errUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(raw)))
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	res, err := s.client.Do(req)
	if err != nil {
		return errUnavailable
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return serviceError(res.StatusCode)
	}
	if out != nil && json.NewDecoder(io.LimitReader(res.Body, 16<<20)).Decode(out) != nil {
		return errResponse
	}
	return nil
}
func (s *Sync) GetProvisioning(ctx context.Context, uid string) (object, error) {
	var out object
	err := s.request(ctx, "GET", userPath(uid), nil, nil, "", &out)
	if err == serviceError(404) {
		return nil, nil
	}
	return out, err
}
func (s *Sync) GetProvisioningEvents(ctx context.Context, uid string) ([]any, error) {
	var out struct{ Items []any }
	err := s.request(ctx, "GET", userPath(uid)+"/events", nil, nil, "", &out)
	return out.Items, err
}
func (s *Sync) RetryProvisioning(ctx context.Context, uid string, attempts *int, key string) (object, error) {
	if key == "" {
		return nil, errResponse
	}
	body := object{}
	if attempts != nil {
		body["expectedAttempts"] = *attempts
	}
	var out object
	err := s.request(ctx, "POST", userPath(uid)+"/retry", nil, body, key, &out)
	return out, err
}
func (s *Sync) ListProvisionings(ctx context.Context, q map[string]string) (object, error) {
	query := url.Values{}
	for _, k := range []string{"ready", "reason", "workState", "limit", "pageToken"} {
		if v := q[k]; v != "" {
			query.Set(k, v)
		}
	}
	var out object
	err := s.request(ctx, "GET", "/v1/provisionings", query, nil, "", &out)
	if err != nil || out == nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, rows := range map[string]map[string]object{"specWriteFailures": s.failures, "mirrorRefusals": s.refused} {
		v := make([]object, 0, len(rows))
		for _, row := range rows {
			v = append(v, row)
		}
		out[key] = v
	}
	return out, nil
}

var initialCommit = regexp.MustCompile("^[a-f0-9]{40}$")

func (s *Sync) InitializeSharedSystemConfig(ctx context.Context, uid, slug string, startedAt, gitCreatedAt int64) (string, error) {
	path := userPath(uid)
	if path == "" || !platformstate.ValidUsername(slug) || startedAt <= 0 || gitCreatedAt < startedAt || gitCreatedAt >= 1<<53 {
		return "", errors.New("invalid shared system config scope")
	}
	var result object
	err := s.request(ctx, http.MethodPost, path+"/initial-shared-system-config", nil, object{"slug": slug, "startedAt": startedAt, "gitCreatedAt": gitCreatedAt}, "", &result)
	if err != nil {
		return "", err
	}
	raw, ok := result["commit"]
	if !ok {
		return "", errResponse
	}
	if raw == nil {
		return "", nil
	}
	commit, _ := raw.(string)
	if !initialCommit.MatchString(commit) {
		return "", errResponse
	}
	return commit, nil
}

func (s *Sync) ReleaseGatewayGitKeys(ctx context.Context, gatewayID string) (map[string]any, string, error) {
	if gatewayID == "" || strings.ContainsAny(gatewayID, "./") {
		return nil, "", errResponse
	}
	var result struct {
		Remaining *int `json:"remaining"`
	}
	if err := s.request(ctx, http.MethodDelete, "/v1/gateways/"+url.PathEscape(gatewayID)+"/git-keys", nil, nil, "", &result); err != nil {
		return nil, "", err
	}
	if result.Remaining == nil || *result.Remaining < 0 {
		return nil, "", errResponse
	}
	if *result.Remaining > 0 {
		return nil, "provisioning still holds gateway Git keys", nil
	}
	return map[string]any{"gatewayId": gatewayID}, "", nil
}

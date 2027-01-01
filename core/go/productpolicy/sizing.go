package productpolicy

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
)

var profileName = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

type Lookup func(context.Context, any) ([]byte, error)

func callback(env map[string]string, variable string, timeout time.Duration, limit int64) (Lookup, error) {
	endpoint := strings.TrimSpace(env[variable])
	if endpoint == "" {
		return nil, nil
	}
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("invalid %s", variable)
	}
	path, ok := env["PRODUCT_MODEL_ACCESS_TOKEN_PATH"]
	if !ok {
		path = "/var/run/secrets/product-model-access/token"
	}
	var transport http.RoundTripper = http.DefaultTransport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		cloned := dt.Clone()
		cloned.IdleConnTimeout = 15 * time.Second
		transport = cloned
	}
	client := &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return func(ctx context.Context, body any) ([]byte, error) {
		token, err := os.ReadFile(path)
		if err != nil || len(bytes.TrimSpace(token)) == 0 {
			return nil, errors.New("product policy token unavailable")
		}
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		callCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		authHeader := "Bearer " + strings.TrimSpace(string(token))
		var resp *http.Response
		for attempt := range 2 {
			req, reqErr := http.NewRequestWithContext(callCtx, http.MethodPost, endpoint, bytes.NewReader(raw))
			if reqErr != nil {
				return nil, reqErr
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", authHeader)
			resp, err = client.Do(req)
			if err == nil {
				break
			}
			if attempt == 0 && callCtx.Err() == nil {
				continue
			}
			return nil, fmt.Errorf("product policy service unavailable: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("product policy returned HTTP %d", resp.StatusCode)
		}
		raw, err = io.ReadAll(io.LimitReader(resp.Body, limit+1))
		if err != nil || int64(len(raw)) > limit {
			return nil, errors.New("invalid product policy response")
		}
		return raw, nil
	}, nil
}

const FeatureTimeout = 6 * time.Second

func FeatureFlagsFromEnv(env map[string]string) (Lookup, error) {
	return callback(env, "PRODUCT_FEATURE_FLAGS_URL", FeatureTimeout, 256*1024)
}

func SizingKeysFromEnv(env map[string]string) (func(context.Context, string) (string, error), error) {
	lookup, err := callback(env, "PRODUCT_SIZING_KEYS_URL", 3*time.Second, 4096)
	if err != nil || lookup == nil {
		return nil, err
	}
	return func(ctx context.Context, uid string) (string, error) {
		raw, err := lookup(ctx, map[string]string{"uid": uid})
		if err != nil {
			return "", err
		}
		var reply map[string]json.RawMessage
		var key string
		if json.Unmarshal(raw, &reply) != nil {
			return "", errors.New("invalid sizing response")
		}
		if string(reply["sizingKey"]) == "null" {
			return "", nil
		}
		if json.Unmarshal(reply["sizingKey"], &key) != nil || !profileName.MatchString(key) {
			return "", errors.New("invalid product sizing key")
		}
		return key, nil
	}, nil
}

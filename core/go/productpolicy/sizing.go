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

func SizingKeysFromEnv(env map[string]string) (func(context.Context, string) (string, error), error) {
	endpoint := strings.TrimSpace(env["PRODUCT_SIZING_KEYS_URL"])
	if endpoint == "" {
		return nil, nil
	}
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("invalid PRODUCT_SIZING_KEYS_URL")
	}
	path, ok := env["PRODUCT_MODEL_ACCESS_TOKEN_PATH"]
	if !ok {
		path = "/var/run/secrets/product-model-access/token"
	}
	client := &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return func(ctx context.Context, uid string) (string, error) {
		token, err := os.ReadFile(path)
		if err != nil || len(bytes.TrimSpace(token)) == 0 {
			return "", errors.New("product sizing token unavailable")
		}
		raw, err := json.Marshal(map[string]string{"uid": uid})
		if err != nil {
			return "", err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
		resp, err := client.Do(req)
		if err != nil {
			return "", errors.New("product sizing service unavailable")
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("product sizing returned HTTP %d", resp.StatusCode)
		}
		raw, err = io.ReadAll(io.LimitReader(resp.Body, 4097))
		var reply map[string]json.RawMessage
		var key string
		if err != nil || len(raw) > 4096 || json.Unmarshal(raw, &reply) != nil {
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

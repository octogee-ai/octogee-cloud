package compute

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type HomeCopyProgress struct {
	OperationID      string `json:"operationId"`
	Phase            string `json:"phase"`
	Status           string `json:"status"`
	BytesTransferred int64  `json:"bytesTransferred"`
	BytesTotal       int64  `json:"bytesTotal"`
	FilesTransferred int64  `json:"filesTransferred"`
	Done             bool   `json:"done"`
	Error            string `json:"error,omitempty"`
	UpdatedAt        int64  `json:"updatedAt"`
}

type HomeCopyClient struct {
	Transport http.RoundTripper
	AuthKey   string
	Timeout   time.Duration
}

func NewHomeCopyClient(rt http.RoundTripper, authKey string) *HomeCopyClient {
	return &HomeCopyClient{
		Transport: rt,
		AuthKey:   authKey,
		Timeout:   30 * time.Second,
	}
}

func (c *HomeCopyClient) doCopyJSON(ctx context.Context, method, endpoint string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.AuthKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.AuthKey)
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	client := &http.Client{Transport: c.Transport, Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("home-copy %s %s failed (HTTP %d): %s", method, endpoint, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out != nil && len(raw) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}

func (c *HomeCopyClient) ReadProgress(ctx context.Context, baseURL, operationID string) (*HomeCopyProgress, error) {
	if baseURL == "" || operationID == "" {
		return nil, errors.New("ReadProgress requires baseURL and operationID")
	}
	var out HomeCopyProgress
	endpoint := strings.TrimRight(baseURL, "/") + "/internal/home-copy/" + operationID
	if err := c.doCopyJSON(ctx, http.MethodGet, endpoint, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *HomeCopyClient) Advance(ctx context.Context, baseURL string, payload map[string]any) (*HomeCopyProgress, error) {
	if baseURL == "" {
		return nil, errors.New("Advance requires baseURL")
	}
	var out HomeCopyProgress
	endpoint := strings.TrimRight(baseURL, "/") + "/internal/home-copy/advance"
	if err := c.doCopyJSON(ctx, http.MethodPost, endpoint, payload, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *HomeCopyClient) Release(ctx context.Context, baseURL, operationID string) error {
	endpoint := strings.TrimRight(baseURL, "/") + "/internal/home-copy/" + operationID + "/release"
	return c.doCopyJSON(ctx, http.MethodPost, endpoint, map[string]any{}, nil)
}

func (c *HomeCopyClient) Abort(ctx context.Context, baseURL, operationID string) error {
	endpoint := strings.TrimRight(baseURL, "/") + "/internal/home-copy/" + operationID + "/abort"
	return c.doCopyJSON(ctx, http.MethodPost, endpoint, map[string]any{}, nil)
}

func (c *HomeCopyClient) Sweep(ctx context.Context, baseURL string, keepOperationIDs []string) error {
	endpoint := strings.TrimRight(baseURL, "/") + "/internal/home-copy/sweep"
	return c.doCopyJSON(ctx, http.MethodPost, endpoint, map[string]any{"keepOperationIds": keepOperationIDs}, nil)
}

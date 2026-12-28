package sleepwake

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestClientNoopWhenControllerURLUnset(t *testing.T) {
	c := NewClientFromEnv(func(string) string { return "" }, nil)
	if c.Enabled() {
		t.Fatal("expected client disabled when SLEEP_WAKE_CONTROLLER_URL is unset")
	}
	if err := c.Wake(context.Background(), "gw-starter-1", ReasonMattermostPost); err != nil {
		t.Fatalf("expected no-op Wake to succeed, got %v", err)
	}
	// Must not panic or block.
	c.WakeAsync("gw-starter-1", ReasonMattermostPost)
}

func TestClientWakeSendsProjectedSATokenAndAsyncBody(t *testing.T) {
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte("projected-jwt-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	type capturedReq struct {
		Method string
		Path   string
		Auth   string
		KeyHdr string
		Body   map[string]any
	}
	gotCh := make(chan capturedReq, 2)

	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode body: %v", err)
			}
			gotCh <- capturedReq{
				Method: r.Method,
				Path:   r.URL.Path,
				Auth:   r.Header.Get("Authorization"),
				KeyHdr: r.Header.Get("X-Internal-Service-Key"),
				Body:   body,
			}
			return &http.Response{
				StatusCode: http.StatusAccepted,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(bytes.NewBufferString(`{"gatewayId":"gw-starter-1","sleepState":"waking","sleepEpoch":43}`)),
			}, nil
		}),
	}

	c := NewClient(ClientOptions{
		ControllerURL: "http://glm-controller-leader.octogee.svc.cluster.local:8080/",
		TokenFile:     tokenPath,
		HTTPClient:    httpClient,
	})
	if !c.Enabled() {
		t.Fatal("expected client enabled")
	}

	c.WakeAsyncForEvent("gw-starter-1", ReasonMattermostPost, 4500)

	select {
	case req := <-gotCh:
		if req.Method != http.MethodPost {
			t.Fatalf("method = %q, want POST", req.Method)
		}
		if req.Path != "/internal/sleep/gw-starter-1/wake" {
			t.Fatalf("path = %q, want /internal/sleep/gw-starter-1/wake", req.Path)
		}
		if req.Auth != "Bearer projected-jwt-token" {
			t.Fatalf("Authorization = %q, want Bearer projected-jwt-token", req.Auth)
		}
		if req.KeyHdr != "" {
			t.Fatalf("X-Internal-Service-Key must never be sent, got %q", req.KeyHdr)
		}
		if req.Body["reason"] != ReasonMattermostPost {
			t.Fatalf("reason = %v, want %q", req.Body["reason"], ReasonMattermostPost)
		}
		if req.Body["occurredAtMs"] != float64(4500) {
			t.Errorf("lost original event timestamp: %v", req.Body)
		}
		if req.Body["async"] != true {
			t.Fatalf("async = %v, want true", req.Body["async"])
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for async wake request")
	}

	// Token rotation: overwrite token on disk and confirm fresh token is read.
	if err := os.WriteFile(tokenPath, []byte("rotated-jwt-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.Wake(context.Background(), "gw-starter-1", ReasonHTTP); err != nil {
		t.Fatalf("Wake with rotated token failed: %v", err)
	}
	req2 := <-gotCh
	if req2.Auth != "Bearer rotated-jwt-token" {
		t.Fatalf("rotated Authorization = %q, want Bearer rotated-jwt-token", req2.Auth)
	}
	if req2.Body["reason"] != ReasonHTTP {
		t.Fatalf("reason = %v, want %q", req2.Body["reason"], ReasonHTTP)
	}
}

func TestClientRejectsInvalidInputsAndNon2xx(t *testing.T) {
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte("tok"), 0o600); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     make(http.Header),
				Body:       io.NopCloser(bytes.NewBufferString(`{"error":"leader required"}`)),
			}, nil
		}),
	}

	c := NewClient(ClientOptions{
		ControllerURL: "http://glm-controller-leader.octogee.svc.cluster.local:8080",
		TokenFile:     tokenPath,
		HTTPClient:    httpClient,
	})

	if err := c.Wake(context.Background(), "../bad", ReasonHTTP); err == nil {
		t.Fatal("expected error for path-traversal gatewayId")
	}
	if err := c.Wake(context.Background(), "gw-1", "unknown_reason"); err == nil {
		t.Fatal("expected error for unknown reason")
	}
	if calls.Load() != 0 {
		t.Fatalf("expected 0 HTTP calls for invalid inputs, got %d", calls.Load())
	}

	if err := c.Wake(context.Background(), "gw-1", ReasonMattermostCallback); err == nil {
		t.Fatal("expected error on 503 response")
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 HTTP call, got %d", calls.Load())
	}

	// Missing token file must fail without dialing.
	cMissing := NewClient(ClientOptions{
		ControllerURL: "http://glm-controller-leader.octogee.svc.cluster.local:8080",
		TokenFile:     filepath.Join(t.TempDir(), "does-not-exist"),
		HTTPClient:    httpClient,
	})
	if err := cMissing.Wake(context.Background(), "gw-1", ReasonHTTP); err == nil {
		t.Fatal("expected error when token file is missing")
	}
	if calls.Load() != 1 {
		t.Fatalf("expected no HTTP call when token file missing, got %d", calls.Load())
	}
}

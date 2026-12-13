package internalroutes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Only the co-located gateway supervisor opens the OpenClaw profile store.
// Send it the signed request's owner and expected provider, never credentials.
func reconcileGatewayProfiles(ctx context.Context, getenv func(string) string, slug, provider string) error {
	token := strings.TrimSpace(getenv("OPENCLAW_GATEWAY_TOKEN"))
	if token == "" {
		return errors.New("gateway profile sync is not configured")
	}
	port := strings.TrimSpace(getenv("FLEET_CONTROLLER_PORT"))
	if port == "" {
		port = "3003"
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return errors.New("invalid gateway supervisor port")
	}
	body, err := json.Marshal(map[string]string{"username": slug, "provider": provider})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:"+port+"/internal/byosub/reconcile", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Service-Key", token)
	client := http.Client{Timeout: 25 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var result struct{ Ready bool }
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 1024)).Decode(&result) != nil || !result.Ready {
		return errors.New("gateway profile sync failed")
	}
	return nil
}

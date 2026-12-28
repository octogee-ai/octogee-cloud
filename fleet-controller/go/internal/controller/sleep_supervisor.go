package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/heartbeat"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/sleepdriver"
)

const (
	prepareSleepPath = "/internal/lifecycle/prepare-sleep"
	postWakePath     = "/internal/lifecycle/post-wake"
)

type vmSleepClient interface {
	sleepdriver.SupervisorLifecycleClient
	SupportsIdleSleep(context.Context, string, string) bool
}

// SupervisorSleepClient implements sleepdriver.SupervisorLifecycleClient over
// gateway-supervisor's internal fleet-signed HTTP listener (port 3003).
type SupervisorSleepClient struct {
	PrivateKey     string
	Port           string
	Namespace      string
	Timeout        time.Duration
	Transport      http.RoundTripper
	ResolveBaseURL func(gatewayID, origin string) string
	Now            func() time.Time
}

func (c *SupervisorSleepClient) baseURL(gatewayID, origin string) string {
	if c.ResolveBaseURL != nil {
		if u := strings.TrimSpace(c.ResolveBaseURL(gatewayID, origin)); u != "" {
			return strings.TrimRight(u, "/")
		}
	}
	port := strings.TrimSpace(c.Port)
	if port == "" {
		port = "3003"
	}
	if strings.TrimSpace(origin) != "" {
		if parsed, err := url.Parse(origin); err == nil && parsed.Hostname() != "" {
			return "http://" + net.JoinHostPort(parsed.Hostname(), port)
		}
	}
	ns := c.Namespace
	if ns == "" {
		ns = defaultNamespace
	}
	return "http://" + net.JoinHostPort("octogee-gateway-"+gatewayID+"."+ns+".svc.cluster.local", port)
}

// Reuse the supervisor's existing health capability response. Missing
// support or a transient network failure simply defers an optional sleep.
func (c *SupervisorSleepClient) SupportsIdleSleep(ctx context.Context, id, origin string) bool {
	if c.PrivateKey == "" {
		return false
	}
	client := http.Client{Transport: c.Transport, Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL(id, origin)+"/health", nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var info struct {
		Status    string `json:"status"`
		Supported bool   `json:"idleSleepSupported"`
	}
	return resp.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&info) == nil && info.Status == "ready" && info.Supported
}

func (c *SupervisorSleepClient) signedLifecyclePost(ctx context.Context, gatewayID, origin, routePath, opID string, body any) (int, []byte, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return 0, nil, err
	}
	nowMs := time.Now().UnixMilli()
	if c.Now != nil {
		nowMs = c.Now().UnixMilli()
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	httpClient := &http.Client{
		Transport: c.Transport,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	base := c.baseURL(gatewayID, origin)
	jobID := heartbeat.GatewayScopedJobID(opID, gatewayID)

	type respRes struct {
		status int
		body   []byte
	}
	res, err := heartbeat.SendSignedFleetHTTPWithLegacyFallback(
		c.PrivateKey,
		heartbeat.FleetHTTPRequest{
			Method:  http.MethodPost,
			Path:    routePath,
			JobID:   jobID,
			RawBody: string(raw),
		},
		nowMs,
		func(sig string) (int, respRes, func(), error) {
			req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, base+routePath, bytes.NewReader(raw))
			if reqErr != nil {
				return 0, respRes{}, nil, reqErr
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(heartbeat.SignatureHeader, sig)
			resp, doErr := httpClient.Do(req)
			if doErr != nil {
				return 0, respRes{}, nil, doErr
			}
			defer resp.Body.Close()
			b, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			if readErr != nil {
				return resp.StatusCode, respRes{}, nil, readErr
			}
			return resp.StatusCode, respRes{status: resp.StatusCode, body: b}, nil, nil
		},
	)
	if err != nil {
		return 0, nil, err
	}
	return res.status, res.body, nil
}

func (c *SupervisorSleepClient) PrepareSleep(ctx context.Context, target sleepdriver.GatewaySleepTarget, req sleepdriver.PrepareSleepRequest) (sleepdriver.PrepareSleepResponse, error) {
	opID := fmt.Sprintf("sleep-prep-%d", req.Epoch)
	status, body, err := c.signedLifecyclePost(ctx, target.GatewayID, target.PreviousOrigin, prepareSleepPath, opID, req)
	if err != nil {
		return sleepdriver.PrepareSleepResponse{}, err
	}
	if status == http.StatusConflict {
		var busy sleepdriver.PrepareSleepBusyError
		if json.Unmarshal(body, &busy) == nil && (busy.Reason != "" || len(busy.Active) > 0 || busy.Detail != "") {
			return sleepdriver.PrepareSleepResponse{}, &busy
		}
		return sleepdriver.PrepareSleepResponse{}, &sleepdriver.PrepareSleepBusyError{
			Reason: "busy",
			Detail: strings.TrimSpace(string(body)),
		}
	}
	if status < 200 || status >= 300 {
		return sleepdriver.PrepareSleepResponse{}, fmt.Errorf("POST %s returned HTTP %d: %s", prepareSleepPath, status, strings.TrimSpace(string(body)))
	}
	var out sleepdriver.PrepareSleepResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return sleepdriver.PrepareSleepResponse{}, err
	}
	return out, nil
}

func (c *SupervisorSleepClient) PostWake(ctx context.Context, origin string, target sleepdriver.GatewaySleepTarget, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
	opID := fmt.Sprintf("post-wake-%d", req.Epoch)
	status, body, err := c.signedLifecyclePost(ctx, target.GatewayID, origin, postWakePath, opID, req)
	if err != nil {
		return sleepdriver.PostWakeResponse{}, err
	}
	if status < 200 || status >= 300 {
		return sleepdriver.PostWakeResponse{}, fmt.Errorf("POST %s returned HTTP %d: %s", postWakePath, status, strings.TrimSpace(string(body)))
	}
	var out sleepdriver.PostWakeResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return sleepdriver.PostWakeResponse{}, err
	}
	return out, nil
}

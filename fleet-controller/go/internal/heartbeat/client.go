package heartbeat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
)

type FleetStateRequestBody struct {
	RequestID               string `json:"requestId"`
	GatewayID               string `json:"gatewayId"`
	PrivateProjectCoachSlug string `json:"privateProjectCoachSlug,omitempty"`
	WakeCoachSlug           string `json:"wakeCoachSlug,omitempty"`
	WakeCoachScope          string `json:"wakeCoachScope,omitempty"`
}

func DescribeFleetStateRejection(status int) string {
	switch status {
	case 401, 403:
		return "the pod rejected the fleet controller signature — FLEET_CONTROLLER_PUBLIC_KEY mismatch"
	case 404:
		return "the pod has no /fleet-state route — predates signed roster read and must be rolled"
	case 400:
		return "the pod refused the addressed gatewayId"
	default:
		return "the pod refused the fleet state read"
	}
}

type FleetStateClient struct {
	PrivateKey     string
	ResolveBaseURL func(gatewayID string) string
	WakeCoach      func(gatewayID string) (slug, scope string)
	Timeout        time.Duration
	Transport      http.RoundTripper
	NewRequestID   func() string
	Now            func() time.Time
	Logger         *servicelogger.Logger

	mu          sync.Mutex
	lastOutcome map[string]string
}

func (c *FleetStateClient) reportOutcome(gatewayID, outcome, msg string) {
	c.mu.Lock()
	if c.lastOutcome == nil {
		c.lastOutcome = map[string]string{}
	}
	prev := c.lastOutcome[gatewayID]
	if prev != outcome {
		c.lastOutcome[gatewayID] = outcome
		c.mu.Unlock()
		if c.Logger != nil {
			c.Logger.Info(msg, servicelogger.Fields{"gatewayId": gatewayID, "outcome": outcome})
		}
		return
	}
	c.mu.Unlock()
}

func (c *FleetStateClient) RequestFleetState(ctx context.Context, baseURL, gatewayID, privateProjectSlug string) (int, []byte, error) {
	if baseURL == "" || gatewayID == "" {
		return 0, nil, errors.New("RequestFleetState requires baseURL and gatewayID")
	}
	reqID := fmt.Sprintf("fs-%d", time.Now().UnixNano())
	if c.NewRequestID != nil {
		reqID = c.NewRequestID()
	}
	body := FleetStateRequestBody{
		RequestID:               reqID,
		GatewayID:               gatewayID,
		PrivateProjectCoachSlug: privateProjectSlug,
	}
	if c.WakeCoach != nil && privateProjectSlug == "" {
		body.WakeCoachSlug, body.WakeCoachScope = c.WakeCoach(gatewayID)
	}
	rawBody, err := json.Marshal(body)
	if err != nil {
		return 0, nil, err
	}
	path := FleetStatePath + "/" + gatewayID
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	nowMs := time.Now().UnixMilli()
	if c.Now != nil {
		nowMs = c.Now().UnixMilli()
	}
	client := &http.Client{Transport: c.Transport, Timeout: timeout}

	type attemptRes struct {
		status int
		body   []byte
	}
	res, err := SendSignedFleetHTTPWithLegacyFallback(
		c.PrivateKey,
		FleetHTTPRequest{
			Method:  http.MethodPost,
			Path:    path,
			JobID:   reqID,
			RawBody: string(rawBody),
		},
		nowMs,
		func(sig string) (int, attemptRes, func(), error) {
			endpoint := strings.TrimRight(baseURL, "/") + path
			httpReq, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
			if reqErr != nil {
				return 0, attemptRes{}, nil, reqErr
			}
			httpReq.Header.Set("Content-Type", "application/json")
			httpReq.Header.Set(SignatureHeader, sig)
			resp, doErr := client.Do(httpReq)
			if doErr != nil {
				return 0, attemptRes{}, nil, doErr
			}
			defer resp.Body.Close()
			b, readErr := io.ReadAll(resp.Body)
			if readErr != nil {
				return resp.StatusCode, attemptRes{}, nil, readErr
			}
			return resp.StatusCode, attemptRes{status: resp.StatusCode, body: b}, nil, nil
		},
	)
	if err != nil {
		return 0, nil, err
	}
	return res.status, res.body, nil
}

func (c *FleetStateClient) FetchFleetState(ctx context.Context, gatewayID string) (*GatewayFleetState, error) {
	if c == nil || c.ResolveBaseURL == nil {
		return nil, errors.New("FleetStateClient requires ResolveBaseURL")
	}
	baseURL := c.ResolveBaseURL(gatewayID)
	status, body, err := c.RequestFleetState(ctx, baseURL, gatewayID, "")
	if err != nil {
		c.reportOutcome(gatewayID, "unreachable", fmt.Sprintf("fleet state read failed: %v", err))
		return nil, nil
	}
	if status < 200 || status >= 300 {
		c.reportOutcome(gatewayID, fmt.Sprintf("rejected:%d", status), DescribeFleetStateRejection(status))
		return nil, nil
	}
	parsed := ParseFleetStateResponse(body)
	if parsed == nil {
		c.reportOutcome(gatewayID, "malformed", "fleet state body is malformed; treating as unreachable")
		return nil, nil
	}
	c.reportOutcome(gatewayID, "ok", "fleet state read healthy")
	return parsed, nil
}

func (c *FleetStateClient) ReadPrivateProjectAgentWorkspace(ctx context.Context, baseURL, gatewayID, podUID, slug string) (*bool, error) {
	status, body, err := c.RequestFleetState(ctx, baseURL, gatewayID, slug)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("fleet state refused workspace check: HTTP %d", status)
	}
	var payload struct {
		GatewayID                    string          `json:"gatewayId"`
		PodUID                       string          `json:"podUid"`
		PrivateProjectCoachWorkspace json.RawMessage `json:"privateProjectCoachWorkspace"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	if payload.GatewayID != gatewayID || podUID == "" || payload.PodUID != podUID {
		return nil, errors.New("fleet state answered for a different gateway or pod")
	}
	if payload.PrivateProjectCoachWorkspace == nil {
		return nil, nil
	}
	var b *bool
	if json.Unmarshal(payload.PrivateProjectCoachWorkspace, &b) != nil || b == nil {
		return nil, errors.New("fleet state returned invalid privateProjectCoachWorkspace capability")
	}
	return b, nil
}

package surge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/heartbeat"
)

type SurgeRuntimeClient struct {
	PrivateKey string
	Port       string
	Timeout    time.Duration
	Transport  http.RoundTripper
	Now        func() time.Time
}

func (c *SurgeRuntimeClient) podBaseURL(pod SurgePod) string {
	host := pod.PodIP
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}
	port := c.Port
	if port == "" {
		port = "3003"
	}
	return (&url.URL{Scheme: "http", Host: host + ":" + port}).String()
}

func (c *SurgeRuntimeClient) signedPost(ctx context.Context, pod SurgePod, gatewayID, routePath, opID string, body any, out any) (int, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	nowMs := time.Now().UnixMilli()
	if c.Now != nil {
		nowMs = c.Now().UnixMilli()
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	httpClient := &http.Client{Transport: c.Transport, Timeout: timeout}
	base := c.podBaseURL(pod)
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
			b, readErr := io.ReadAll(resp.Body)
			if readErr != nil {
				return resp.StatusCode, respRes{}, nil, readErr
			}
			return resp.StatusCode, respRes{status: resp.StatusCode, body: b}, nil, nil
		},
	)
	if err != nil {
		return 0, err
	}
	if res.status < 200 || res.status >= 300 {
		if res.status == http.StatusInternalServerError && routePath == "/flush/"+gatewayID {
			request, _ := body.(map[string]any)
			var ack moveAck
			if json.Unmarshal(res.body, &ack) == nil && ack.OK != nil && !*ack.OK && ack.MigrationID == opID && ack.Slug != "" && ack.Slug == request["slug"] {
				return res.status, ErrFlushRejected
			}
		}
		var errBody struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(res.body, &errBody)
		if errBody.Error != "" || errBody.Message != "" {
			return res.status, &SchedulerError{Status: res.status, Code: errBody.Error, Message: errBody.Message}
		}
		return res.status, fmt.Errorf("POST %s returned HTTP %d: %s", routePath, res.status, strings.TrimSpace(string(res.body)))
	}
	if out != nil && len(res.body) > 0 {
		if err := json.Unmarshal(res.body, out); err != nil {
			return res.status, err
		}
	}
	return res.status, nil
}

func (c *SurgeRuntimeClient) CompleteSurgeHandoff(ctx context.Context, pod SurgePod, gatewayID, migrationID string) error {
	route := "/complete-surge-handoff/" + gatewayID
	_, err := c.signedPost(ctx, pod, gatewayID, route, migrationID, map[string]any{
		"migrationId":  migrationID,
		"targetPodUid": pod.UID,
	}, nil)
	return err
}

func (c *SurgeRuntimeClient) CallSchedulerMigration(ctx context.Context, req SchedulerMigrationReq) (*SchedulerMigrationResult, error) {
	route := "/scheduler/" + req.GatewayID
	var out SchedulerMigrationResult
	body := map[string]any{"migrationId": req.OperationID, "slug": req.Slug, "phase": req.Phase}
	if req.ResolveAgentScope {
		body["resolveAgentScope"] = true
		body["retainNonportable"] = true
	}
	if req.Snapshot != nil {
		body["snapshot"] = req.Snapshot
		body["agentIds"] = req.AgentIDs
	}
	_, err := c.signedPost(ctx, req.Pod, req.GatewayID, route, req.OperationID, body, &out)
	if err != nil {
		return nil, err
	}
	if out.OperationID != req.OperationID || out.Phase != req.Phase || !out.Drained || out.AgentIDs == nil || (req.Phase == "export" && out.Snapshot == nil) {
		return nil, fmt.Errorf("invalid %s scheduler receipt", req.Phase)
	}
	return &out, nil
}

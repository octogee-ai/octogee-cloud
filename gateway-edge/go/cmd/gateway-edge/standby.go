package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/logging"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/fleethttpauth"
)

const (
	InternalLifecycleClaimEdgePath = "/internal/lifecycle/claim-edge"
	maxClaimEdgeBodyBytes          = 1 << 20
	edgeStandbyShutdownTimeout     = 5 * time.Second
)

type ClaimEdgeRequest struct {
	GatewayID            string `json:"gatewayId"`
	RevisionID           string `json:"revisionId"`
	OpenClawGatewayToken string `json:"openclawGatewayToken"`
	AgentStoreDSN        string `json:"agentStoreDsn"`
}

func writeEdgeStandbyJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

func runEdgeStandby(
	ctx context.Context,
	port int,
	getenv func(string) string,
	listenFn func(network, address string) (net.Listener, error),
	logger *logging.Logger,
	standbyReady chan<- struct{},
) (*ClaimEdgeRequest, bool, error) {
	publicKey := strings.TrimSpace(getenv("FLEET_CONTROLLER_PUBLIC_KEY"))
	ln, err := listenFn("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return nil, false, err
	}

	var (
		mu             sync.Mutex
		claimed        *ClaimEdgeRequest
		shutdownOnce   sync.Once
		shutdownSignal = make(chan struct{})
	)
	triggerShutdown := func() {
		shutdownOnce.Do(func() {
			close(shutdownSignal)
		})
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeEdgeStandbyJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		writeEdgeStandbyJSON(w, http.StatusOK, map[string]any{"status": "standby"})
	})
	mux.HandleFunc(InternalLifecycleClaimEdgePath, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeEdgeStandbyJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		if publicKey == "" {
			writeEdgeStandbyJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "claim-edge auth is not configured"})
			return
		}
		rawBytes, readErr := io.ReadAll(io.LimitReader(r.Body, maxClaimEdgeBodyBytes+1))
		if readErr != nil {
			writeEdgeStandbyJSON(w, http.StatusBadRequest, map[string]any{"error": readErr.Error()})
			return
		}
		if int64(len(rawBytes)) > maxClaimEdgeBodyBytes {
			writeEdgeStandbyJSON(w, http.StatusBadRequest, map[string]any{"error": "request body too large"})
			return
		}
		var req ClaimEdgeRequest
		if err := json.Unmarshal(rawBytes, &req); err != nil {
			writeEdgeStandbyJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON body"})
			return
		}
		req.GatewayID = strings.TrimSpace(req.GatewayID)
		req.RevisionID = strings.TrimSpace(req.RevisionID)
		req.OpenClawGatewayToken = strings.TrimSpace(req.OpenClawGatewayToken)
		req.AgentStoreDSN = strings.TrimSpace(req.AgentStoreDSN)
		if req.GatewayID == "" || req.OpenClawGatewayToken == "" {
			writeEdgeStandbyJSON(w, http.StatusBadRequest, map[string]any{"error": "gatewayId and openclawGatewayToken are required"})
			return
		}

		reqPath := r.URL.RequestURI()
		if reqPath == "" {
			reqPath = InternalLifecycleClaimEdgePath
		}
		jobIDs := []string{fleethttpauth.ClaimEdgeJobID(req.GatewayID)}
		if req.RevisionID != "" {
			jobIDs = append(jobIDs, fleethttpauth.GatewayScopedJobID("claim-edge-"+req.RevisionID, req.GatewayID))
		}
		if !fleethttpauth.VerifyFleetHTTPRequestAnyJobID(publicKey, fleethttpauth.FleetHTTPRequest{
			Method:  r.Method,
			Path:    reqPath,
			RawBody: string(rawBytes),
		}, jobIDs, r.Header.Get(fleethttpauth.SignatureHeader), time.Now().UnixMilli()) {
			logger.Warn("rejected unauthorized standby claim-edge request", map[string]any{"gatewayId": req.GatewayID})
			writeEdgeStandbyJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid signature"})
			return
		}

		mu.Lock()
		if claimed != nil {
			existingGW := claimed.GatewayID
			mu.Unlock()
			if existingGW == req.GatewayID {
				writeEdgeStandbyJSON(w, http.StatusOK, map[string]any{"ok": true})
				return
			}
			writeEdgeStandbyJSON(w, http.StatusConflict, map[string]any{"error": "gateway-edge standby already claimed"})
			return
		}
		cp := req
		claimed = &cp
		mu.Unlock()

		logger.Info("gateway-edge standby claimed", map[string]any{
			"gatewayId":  req.GatewayID,
			"revisionId": req.RevisionID,
		})
		writeEdgeStandbyJSON(w, http.StatusOK, map[string]any{"ok": true})
		triggerShutdown()
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeEdgeStandbyJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "standby"})
	})

	httpSrv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 30 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		serveErr := httpSrv.Serve(ln)
		if errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- nil
			return
		}
		errCh <- serveErr
	}()

	logger.Info(fmt.Sprintf("gateway-edge standby - listening on port %d", port), map[string]any{"port": port})
	if standbyReady != nil {
		close(standbyReady)
	}

	select {
	case serveErr := <-errCh:
		if serveErr != nil {
			return nil, false, serveErr
		}
	case <-shutdownSignal:
		shutCtx, cancel := context.WithTimeout(context.Background(), edgeStandbyShutdownTimeout)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		<-errCh
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), edgeStandbyShutdownTimeout)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		<-errCh
		return nil, false, nil
	}

	mu.Lock()
	res := claimed
	mu.Unlock()
	if res == nil {
		return nil, false, nil
	}
	return res, true, nil
}

func overlayClaimedEdgeEnv(base func(string) string, req *ClaimEdgeRequest, syncProcessEnv bool) func(string) string {
	revID := req.RevisionID
	if revID == "" {
		revID = req.GatewayID
	}
	overrides := map[string]string{
		"GATEWAY_ID":             req.GatewayID,
		"GATEWAY_REVISION_ID":    revID,
		"OPENCLAW_GATEWAY_TOKEN": req.OpenClawGatewayToken,
		"OCTOGEE_WARM_STANDBY":   "",
	}
	if req.AgentStoreDSN != "" {
		overrides["OPENCLAW_AGENT_STORE_DSN"] = req.AgentStoreDSN
	}
	if syncProcessEnv {
		_ = os.Unsetenv("OCTOGEE_WARM_STANDBY")
		for k, v := range overrides {
			if k == "OCTOGEE_WARM_STANDBY" {
				continue
			}
			_ = os.Setenv(k, v)
		}
	}
	return func(k string) string {
		if v, ok := overrides[k]; ok {
			return v
		}
		return base(k)
	}
}

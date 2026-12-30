package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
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
	defaultEdgeClaimStateDir       = "/var/run/octogee/openclaw-device-auth"
	defaultEdgeClaimStateFile      = "/var/run/octogee/openclaw-device-auth/edge-claim.json"
)

type ClaimEdgeRequest struct {
	GatewayID            string `json:"gatewayId"`
	RevisionID           string `json:"revisionId"`
	OpenClawGatewayToken string `json:"openclawGatewayToken"`
	AgentStoreDSN        string `json:"agentStoreDsn"`
}

func computeEdgeClaimDigest(req ClaimEdgeRequest) [32]byte {
	h := sha256.New()
	writeField := func(k, v string) {
		fmt.Fprintf(h, "%s:%d:%s\n", k, len(v), v)
	}
	writeField("gatewayId", req.GatewayID)
	writeField("revisionId", req.RevisionID)
	writeField("openclawGatewayToken", req.OpenClawGatewayToken)
	writeField("agentStoreDsn", req.AgentStoreDSN)
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

func resolveEdgeClaimStatePath(getenv func(string) string) string {
	if explicit := strings.TrimSpace(getenv("GATEWAY_EDGE_CLAIM_STATE_FILE")); explicit != "" {
		return explicit
	}
	if info, err := os.Stat(defaultEdgeClaimStateDir); err == nil && info.IsDir() {
		return defaultEdgeClaimStateFile
	}
	return ""
}

func persistEdgeClaim(statePath string, req ClaimEdgeRequest) error {
	if statePath == "" {
		return nil
	}
	dir := filepath.Dir(statePath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create edge claim state dir: %w", err)
	}
	data, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("encode edge claim state: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".edge-claim-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp edge claim file: %w", err)
	}
	tmpPath := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("chmod temp edge claim file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write temp edge claim file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("sync temp edge claim file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close temp edge claim file: %w", err)
	}
	if err := os.Rename(tmpPath, statePath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("commit edge claim state: %w", err)
	}
	return nil
}

func loadPersistedEdgeClaim(statePath string) (*ClaimEdgeRequest, error) {
	if statePath == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(statePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read persisted edge claim %s: %w", statePath, err)
	}
	var req ClaimEdgeRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, fmt.Errorf("invalid persisted edge claim %s: %w", statePath, err)
	}
	req.GatewayID = strings.TrimSpace(req.GatewayID)
	req.RevisionID = strings.TrimSpace(req.RevisionID)
	req.OpenClawGatewayToken = strings.TrimSpace(req.OpenClawGatewayToken)
	req.AgentStoreDSN = strings.TrimSpace(req.AgentStoreDSN)
	if req.GatewayID == "" || req.OpenClawGatewayToken == "" {
		return nil, fmt.Errorf("invalid persisted edge claim %s: missing gatewayId or openclawGatewayToken", statePath)
	}
	return &req, nil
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
	claimStatePath string,
) (*ClaimEdgeRequest, bool, error) {
	publicKey := strings.TrimSpace(getenv("FLEET_CONTROLLER_PUBLIC_KEY"))
	ln, err := listenFn("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return nil, false, err
	}

	var (
		mu             sync.Mutex
		claimed        *ClaimEdgeRequest
		claimedDigest  [32]byte
		shuttingDown   bool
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

		digest := computeEdgeClaimDigest(req)
		mu.Lock()
		if shuttingDown {
			mu.Unlock()
			writeEdgeStandbyJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "standby shutting down"})
			return
		}
		if claimed != nil {
			match := claimed.GatewayID == req.GatewayID && claimedDigest == digest
			mu.Unlock()
			if match {
				writeEdgeStandbyJSON(w, http.StatusOK, map[string]any{"ok": true})
				return
			}
			writeEdgeStandbyJSON(w, http.StatusConflict, map[string]any{"error": "gateway-edge standby already claimed"})
			return
		}
		if err := persistEdgeClaim(claimStatePath, req); err != nil {
			mu.Unlock()
			logger.Error("failed to persist standby edge claim", map[string]any{"gatewayId": req.GatewayID, "error": err.Error()})
			writeEdgeStandbyJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to persist claim state"})
			return
		}
		cp := req
		claimed = &cp
		claimedDigest = digest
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
		mu.Lock()
		shuttingDown = true
		mu.Unlock()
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

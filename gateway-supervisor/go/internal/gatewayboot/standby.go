package gatewayboot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/fleethttpauth"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/homearchive"
)

const (
	StandbyClaimPath       = "/internal/lifecycle/claim"
	defaultStandbyPort     = 3003
	maxStandbyClaimBytes   = 1 << 20
	standbyShutdownTimeout = 5 * time.Second
)

type StandbyClaimRequest struct {
	GatewayID                     string `json:"gatewayId"`
	RevisionID                    string `json:"revisionId"`
	OwnerUID                      string `json:"ownerUid"`
	BuilderSlug                   string `json:"builderSlug"`
	OpenClawGatewayToken          string `json:"openclawGatewayToken"`
	AgentStoreDSN                 string `json:"agentStoreDsn"`
	MMInteractionsCallbackBaseURL string `json:"mmInteractionsCallbackBaseUrl"`
	SnapshotDownloadURL           string `json:"snapshotDownloadUrl"`
}

type StandbyClaimOptions struct {
	ListenFn   func(network, address string) (net.Listener, error)
	HTTPClient *http.Client
	Now        func() time.Time
	Ready      chan<- struct{}
}

func HasStandbyClaimFlag(args []string) bool {
	for _, a := range args {
		if a == "--standby-claim" {
			return true
		}
	}
	return false
}

func IsWarmStandbyRequested(args []string, env map[string]string) bool {
	if HasStandbyClaimFlag(args) {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(env["OCTOGEE_WARM_STANDBY"]), "true")
}

func prepareStandbyBaseDirs(deps *BootDeps) error {
	if deps.Paths.HomeDir != "" {
		if err := deps.FS.Mkdir(deps.Paths.HomeDir); err != nil {
			return err
		}
	}
	if err := deps.FS.Mkdir(deps.Paths.OpenClawDir); err != nil {
		return err
	}
	if err := deps.FS.Chmod(deps.Paths.OpenClawDir, 0o700); err != nil {
		return err
	}
	for _, subdir := range workspaceSubdirs {
		if err := deps.FS.Mkdir(filepath.Join(deps.Paths.OpenClawDir, subdir)); err != nil {
			return err
		}
	}
	return nil
}

func warmBinaryPageCacheAsync(binaryPath string) {
	if strings.TrimSpace(binaryPath) == "" {
		binaryPath = "/usr/local/bin/openclaw"
	}
	go func() {
		f, err := os.Open(binaryPath)
		if err != nil {
			return
		}
		defer f.Close()
		buf := make([]byte, 256*1024)
		_, _ = io.CopyBuffer(io.Discard, f, buf)
	}()
}

func writeStandbyJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

func buildClaimedEnv(base map[string]string, req StandbyClaimRequest) map[string]string {
	out := cloneEnv(base)
	delete(out, "OCTOGEE_WARM_STANDBY")
	out["GATEWAY_ID"] = req.GatewayID
	if req.RevisionID != "" {
		out["GATEWAY_REVISION_ID"] = req.RevisionID
	} else {
		out["GATEWAY_REVISION_ID"] = req.GatewayID
	}
	out["GATEWAY_CLASS"] = string(GatewayClassIsolated)
	out["OPENCLAW_GATEWAY_TOKEN"] = req.OpenClawGatewayToken
	if req.AgentStoreDSN != "" {
		out["OPENCLAW_AGENT_STORE_DSN"] = req.AgentStoreDSN
	}
	if req.MMInteractionsCallbackBaseURL != "" {
		out["MM_INTERACTIONS_CALLBACK_BASE_URL"] = req.MMInteractionsCallbackBaseURL
	}
	if req.OwnerUID != "" {
		out["OCTOGEE_BUILDER_UID"] = req.OwnerUID
	}
	if req.BuilderSlug != "" {
		out["OCTOGEE_BUILDER_SLUG"] = req.BuilderSlug
	}
	return out
}

func applyClaimedEnvToProcess(claimedEnv map[string]string) {
	_ = os.Unsetenv("OCTOGEE_WARM_STANDBY")
	for _, key := range []string{
		"GATEWAY_ID",
		"GATEWAY_REVISION_ID",
		"GATEWAY_CLASS",
		"OPENCLAW_GATEWAY_TOKEN",
		"OPENCLAW_AGENT_STORE_DSN",
		"MM_INTERACTIONS_CALLBACK_BASE_URL",
		"OCTOGEE_BUILDER_UID",
		"OCTOGEE_BUILDER_SLUG",
	} {
		if val, ok := claimedEnv[key]; ok {
			_ = os.Setenv(key, val)
		}
	}
}

// RunStandbyClaim enters warm standby mode on :3003 (or FLEET_CONTROLLER_PORT),
// serves /health and /startup-ready as ready for K8s, and waits for a signed
// POST /internal/lifecycle/claim. On valid claim, it optionally restores the
// tar.zst home snapshot, closes the standby listener cleanly, and returns the
// claimed environment ready for RunGatewayBoot.
func RunStandbyClaim(ctx context.Context, deps *BootDeps, opts StandbyClaimOptions) (map[string]string, bool, error) {
	if deps == nil {
		deps = NewDefaultBootDeps()
	}
	if err := prepareStandbyBaseDirs(deps); err != nil {
		return nil, false, err
	}
	openclawBin := deps.Paths.OpenClawBinary
	if openclawBin == "" || openclawBin == "openclaw" {
		openclawBin = "/usr/local/bin/openclaw"
	}
	warmBinaryPageCacheAsync(openclawBin)

	publicKey := strings.TrimSpace(deps.Env["FLEET_CONTROLLER_PUBLIC_KEY"])
	port := defaultStandbyPort
	if rawPort := strings.TrimSpace(deps.Env["FLEET_CONTROLLER_PORT"]); rawPort != "" {
		if parsed, err := strconv.Atoi(rawPort); err == nil && parsed > 0 && parsed <= 65535 {
			port = parsed
		}
	}
	listenFn := opts.ListenFn
	if listenFn == nil {
		listenFn = net.Listen
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	ln, err := listenFn("tcp", fmt.Sprintf("0.0.0.0:%d", port))
	if err != nil {
		return nil, false, fmt.Errorf("standby listener on :%d failed: %w", port, err)
	}

	var (
		mu             sync.Mutex
		claiming       bool
		claimingGWID   string
		claimDone      chan struct{}
		claimErr       error
		claimedEnv     map[string]string
		shutdownOnce   sync.Once
		shutdownSignal = make(chan struct{})
	)
	triggerShutdown := func() {
		shutdownOnce.Do(func() {
			close(shutdownSignal)
		})
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		writeStandbyJSON(w, http.StatusOK, map[string]any{
			"status":      "standby",
			"warmStandby": true,
		})
	})
	mux.HandleFunc("GET /startup-ready", func(w http.ResponseWriter, _ *http.Request) {
		writeStandbyJSON(w, http.StatusOK, map[string]any{
			"ready":       true,
			"status":      "standby",
			"warmStandby": true,
		})
	})
	mux.HandleFunc("GET /surge-ready", func(w http.ResponseWriter, _ *http.Request) {
		writeStandbyJSON(w, http.StatusOK, map[string]any{
			"ready":       true,
			"status":      "standby",
			"warmStandby": true,
		})
	})
	mux.HandleFunc("POST "+StandbyClaimPath, func(w http.ResponseWriter, r *http.Request) {
		if publicKey == "" {
			writeStandbyJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "standby claim auth is not configured"})
			return
		}
		rawBytes, readErr := io.ReadAll(io.LimitReader(r.Body, maxStandbyClaimBytes+1))
		if readErr != nil {
			writeStandbyJSON(w, http.StatusBadRequest, map[string]any{"error": readErr.Error()})
			return
		}
		if int64(len(rawBytes)) > maxStandbyClaimBytes {
			writeStandbyJSON(w, http.StatusBadRequest, map[string]any{"error": "request body too large"})
			return
		}
		rawBody := string(rawBytes)
		var req StandbyClaimRequest
		if err := json.Unmarshal(rawBytes, &req); err != nil {
			writeStandbyJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON body"})
			return
		}
		req.GatewayID = strings.TrimSpace(req.GatewayID)
		req.RevisionID = strings.TrimSpace(req.RevisionID)
		req.OwnerUID = strings.TrimSpace(req.OwnerUID)
		req.BuilderSlug = strings.TrimSpace(req.BuilderSlug)
		req.OpenClawGatewayToken = strings.TrimSpace(req.OpenClawGatewayToken)
		req.AgentStoreDSN = strings.TrimSpace(req.AgentStoreDSN)
		req.MMInteractionsCallbackBaseURL = strings.TrimSpace(req.MMInteractionsCallbackBaseURL)
		req.SnapshotDownloadURL = strings.TrimSpace(req.SnapshotDownloadURL)
		if req.GatewayID == "" || req.OpenClawGatewayToken == "" {
			writeStandbyJSON(w, http.StatusBadRequest, map[string]any{"error": "gatewayId and openclawGatewayToken are required"})
			return
		}

		reqPath := r.URL.RequestURI()
		if reqPath == "" {
			reqPath = StandbyClaimPath
		}
		jobIDs := []string{fleethttpauth.ClaimJobID(req.GatewayID)}
		if req.RevisionID != "" {
			jobIDs = append(jobIDs, fleethttpauth.GatewayScopedJobID("claim-"+req.RevisionID, req.GatewayID))
		}
		if !fleethttpauth.VerifyFleetHTTPRequestAnyJobID(publicKey, fleethttpauth.FleetHTTPRequest{
			Method:  r.Method,
			Path:    reqPath,
			RawBody: rawBody,
		}, jobIDs, r.Header.Get(fleethttpauth.SignatureHeader), nowFn().UnixMilli()) {
			deps.Log(fmt.Sprintf("standby: rejected unauthorized claim for gatewayId=%s", req.GatewayID))
			writeStandbyJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid signature"})
			return
		}

		// Single-flight & idempotency guard.
		mu.Lock()
		if claimedEnv != nil {
			alreadyGW := claimingGWID
			mu.Unlock()
			if alreadyGW == req.GatewayID {
				writeStandbyJSON(w, http.StatusOK, map[string]any{"ok": true})
				return
			}
			writeStandbyJSON(w, http.StatusConflict, map[string]any{"error": "standby pod already claimed by another gateway"})
			return
		}
		if claiming {
			inFlightGW := claimingGWID
			waitCh := claimDone
			mu.Unlock()
			if inFlightGW != req.GatewayID {
				writeStandbyJSON(w, http.StatusConflict, map[string]any{"error": "standby pod claim in progress for another gateway"})
				return
			}
			select {
			case <-waitCh:
			case <-r.Context().Done():
				writeStandbyJSON(w, http.StatusRequestTimeout, map[string]any{"error": "claim canceled"})
				return
			}
			mu.Lock()
			ok := claimedEnv != nil
			prevErr := claimErr
			mu.Unlock()
			if ok {
				writeStandbyJSON(w, http.StatusOK, map[string]any{"ok": true})
				return
			}
			errMsg := "claim failed"
			if prevErr != nil {
				errMsg = prevErr.Error()
			}
			writeStandbyJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": errMsg})
			return
		}

		claiming = true
		claimingGWID = req.GatewayID
		claimDone = make(chan struct{})
		claimErr = nil
		currentDone := claimDone
		mu.Unlock()

		var restoreErr error
		if req.SnapshotDownloadURL != "" {
			homeDir := deps.Paths.HomeDir
			if homeDir == "" {
				homeDir = "/home/node"
			}
			deps.Log(fmt.Sprintf("standby: restoring home snapshot for gatewayId=%s", req.GatewayID))
			restoreErr = homearchive.DownloadAndExtractHomeArchive(r.Context(), req.SnapshotDownloadURL, homeDir, opts.HTTPClient)
		}

		if restoreErr != nil {
			deps.Log(fmt.Sprintf("standby: snapshot restore failed for gatewayId=%s: %v", req.GatewayID, restoreErr))
			mu.Lock()
			claimErr = restoreErr
			claiming = false
			claimingGWID = ""
			close(currentDone)
			mu.Unlock()
			writeStandbyJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": restoreErr.Error()})
			return
		}

		nextEnv := buildClaimedEnv(deps.Env, req)
		mu.Lock()
		claimedEnv = nextEnv
		close(currentDone)
		mu.Unlock()

		deps.Log(fmt.Sprintf("standby: claimed for gatewayId=%s revisionId=%s builderSlug=%s", req.GatewayID, nextEnv["GATEWAY_REVISION_ID"], req.BuilderSlug))
		writeStandbyJSON(w, http.StatusOK, map[string]any{"ok": true})
		triggerShutdown()
	})

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 30 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		serveErr := srv.Serve(ln)
		if errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- nil
			return
		}
		errCh <- serveErr
	}()

	deps.Log(fmt.Sprintf("standby: listening on :%d awaiting signed claim", port))
	if opts.Ready != nil {
		close(opts.Ready)
	}

	select {
	case serveErr := <-errCh:
		if serveErr != nil {
			return nil, false, serveErr
		}
	case <-shutdownSignal:
		shutCtx, cancel := context.WithTimeout(context.Background(), standbyShutdownTimeout)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		<-errCh
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), standbyShutdownTimeout)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		<-errCh
		return nil, false, nil
	}

	mu.Lock()
	finalEnv := claimedEnv
	mu.Unlock()
	if finalEnv == nil {
		return nil, false, nil
	}
	return finalEnv, true, nil
}

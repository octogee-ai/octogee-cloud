package provisioner

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/fleethttpauth"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/homearchive"
)

const ArchiveHomePath = "/internal/lifecycle/archive-home"

type ArchiveHomeRequest struct {
	PutURL    string `json:"putUrl"`
	GatewayID string `json:"gatewayId"`
	Epoch     *int64 `json:"epoch"`
}

type ArchiveHomeResponse struct {
	OK        bool   `json:"ok"`
	SizeBytes int64  `json:"sizeBytes"`
	SHA256    string `json:"sha256"`
}

func resolveArchiveHomeDir(opts ServerOptions, lookup func(string) string) string {
	if h := strings.TrimSpace(lookup("HOME")); h != "" {
		return h
	}
	if raw := strings.TrimSpace(opts.OpenClawDir); raw != "" {
		return filepath.Dir(filepath.Clean(raw))
	}
	return "/home/node"
}

func verifyArchiveHomeAuth(w http.ResponseWriter, r *http.Request, opts ServerOptions, req ArchiveHomeRequest, epoch int64, rawBody string, nowMs int64, logFn func(string)) bool {
	hasPub := strings.TrimSpace(opts.PublicKey) != ""
	hasKey := strings.TrimSpace(opts.InternalServiceKey) != ""
	if !hasPub && !hasKey {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "archive-home auth is not configured"})
		return false
	}
	if sig := r.Header.Get(SignatureHeader); sig != "" {
		jobIDs := []string{
			ArchiveHomeJobID(epoch, req.GatewayID),
			GatewayScopedJobID("archive-home", req.GatewayID),
		}
		if hasPub && fleethttpauth.VerifyFleetHTTPRequestAnyJobID(opts.PublicKey, FleetHTTPRequest{
			Method:  r.Method,
			Path:    requestPathForSignature(r),
			RawBody: rawBody,
		}, jobIDs, sig, nowMs) {
			return true
		}
		logFn(fmt.Sprintf("[archive-home] bad signature path=%s gatewayId=%s epoch=%d", requestPathForSignature(r), req.GatewayID, epoch))
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid signature"})
		return false
	}
	if providedKey := r.Header.Get(InternalServiceKeyHeader); providedKey != "" {
		if hasKey && constantTimeEquals(providedKey, opts.InternalServiceKey) {
			return true
		}
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return false
	}
	writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "authentication required"})
	return false
}

func mountArchiveHomeRoute(mux *http.ServeMux, opts ServerOptions, lookup func(string) string, logFn func(string)) {
	nowFn := time.Now
	var httpClient *http.Client
	if opts.SleepLifecycle != nil {
		if opts.SleepLifecycle.Now != nil {
			nowFn = opts.SleepLifecycle.Now
		}
		httpClient = opts.SleepLifecycle.HTTPClient
	}

	mux.HandleFunc("POST "+ArchiveHomePath, func(w http.ResponseWriter, r *http.Request) {
		rawBody, err := readLimitedRawBody(r, DefaultMaxJSONBodyBytes)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		var req ArchiveHomeRequest
		if err := json.Unmarshal([]byte(rawBody), &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON body"})
			return
		}
		req.GatewayID = strings.TrimSpace(req.GatewayID)
		req.PutURL = strings.TrimSpace(req.PutURL)
		if req.GatewayID == "" || req.PutURL == "" || req.Epoch == nil || *req.Epoch < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "putUrl, gatewayId, and non-negative epoch are required"})
			return
		}
		epoch := *req.Epoch
		nowMs := nowFn().UnixMilli()
		if !verifyArchiveHomeAuth(w, r, opts, req, epoch, rawBody, nowMs, logFn) {
			return
		}
		if opts.GatewayID != "" && req.GatewayID != opts.GatewayID {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "gatewayId does not address this gateway"})
			return
		}

		homeDir := resolveArchiveHomeDir(opts, lookup)
		res, err := homearchive.UploadHomeArchive(r.Context(), homeDir, req.PutURL, httpClient)
		if err != nil {
			logFn(fmt.Sprintf("[archive-home] upload failed gatewayId=%s epoch=%d: %v", req.GatewayID, epoch, err))
			writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		logFn(fmt.Sprintf("[archive-home] archived home gatewayId=%s epoch=%d sizeBytes=%d sha256=%s", req.GatewayID, epoch, res.SizeBytes, res.SHA256))
		writeJSON(w, http.StatusOK, ArchiveHomeResponse{
			OK:        true,
			SizeBytes: res.SizeBytes,
			SHA256:    res.SHA256,
		})
	})
}

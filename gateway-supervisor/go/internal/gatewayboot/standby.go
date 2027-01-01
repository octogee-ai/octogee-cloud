package gatewayboot

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/fleethttpauth"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/homearchive"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/surgeopenclaw"
)

const (
	StandbyClaimPath       = "/internal/lifecycle/claim"
	defaultStandbyPort     = 3003
	maxStandbyClaimBytes   = 1 << 20
	standbyShutdownTimeout = 5 * time.Second
	standbyRestoreTimeout  = 5 * time.Minute
	standbyStagingPrefix   = ".octogee-restore-staging-"
)

var (
	standbyIdentRe   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
	protectedEnvKeys = []string{
		"HOME",
		"PATH",
		"CLAUDE_BIN",
		"CLAUDE_CONFIG_DIR",
		"OPENCLAW_DIR",
		"OPENCLAW_STATE_DIR",
		"OPENCLAW_CONFIG_PATH",
		"OPENCLAW_BOOTSTRAP_TOKEN_FILE",
		"NODE_OPTIONS",
		"LD_PRELOAD",
	}
)

func isValidStandbyIdent(s string) bool {
	return standbyIdentRe.MatchString(s) && !strings.Contains(s, "..")
}

func normalizeSnapshotIdentity(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return trimmed
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host) + u.EscapedPath()
}

func computeStandbyClaimDigest(req StandbyClaimRequest) [32]byte {
	h := sha256.New()
	writeField := func(k, v string) {
		fmt.Fprintf(h, "%s:%d:%s\n", k, len(v), v)
	}
	writeField("gatewayId", req.GatewayID)
	writeField("revisionId", req.RevisionID)
	writeField("ownerUid", req.OwnerUID)
	writeField("builderSlug", req.BuilderSlug)
	writeField("openclawGatewayToken", req.OpenClawGatewayToken)
	writeField("agentStoreDsn", req.AgentStoreDSN)
	writeField("mmInteractionsCallbackBaseUrl", req.MMInteractionsCallbackBaseURL)
	writeField("snapshotIdentity", normalizeSnapshotIdentity(req.SnapshotDownloadURL))
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

type stagedDirMeta struct {
	path    string
	mode    fs.FileMode
	modTime time.Time
}

// commitStagedHome merges all entries from stageDir (already fully extracted
// on the same filesystem as homeDir) into homeDir, cleaning stale SQLite
// WAL/SHM files before replacing any .sqlite file.
func commitStagedHome(stageDir, homeDir string) error {
	var dirs []stagedDirMeta
	var moveDir func(srcDir, dstDir string) error
	moveDir = func(srcDir, dstDir string) error {
		entries, err := os.ReadDir(srcDir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := entry.Name()
			srcPath := filepath.Join(srcDir, name)
			dstPath := filepath.Join(dstDir, name)
			srcInfo, err := os.Lstat(srcPath)
			if err != nil {
				return err
			}
			dstInfo, dstErr := os.Lstat(dstPath)
			if dstErr != nil && !errors.Is(dstErr, os.ErrNotExist) {
				return dstErr
			}

			if srcInfo.IsDir() && srcInfo.Mode()&os.ModeSymlink == 0 {
				if errors.Is(dstErr, os.ErrNotExist) {
					if err := os.Rename(srcPath, dstPath); err != nil {
						return err
					}
					continue
				}
				if dstInfo.Mode()&os.ModeSymlink != 0 || !dstInfo.IsDir() {
					return fmt.Errorf("staged directory %q collides with non-directory %q", name, dstPath)
				}
				if err := moveDir(srcPath, dstPath); err != nil {
					return err
				}
				dirs = append(dirs, stagedDirMeta{
					path:    dstPath,
					mode:    srcInfo.Mode().Perm(),
					modTime: srcInfo.ModTime(),
				})
				continue
			}

			if dstErr == nil && dstInfo.IsDir() && dstInfo.Mode()&os.ModeSymlink == 0 {
				return fmt.Errorf("staged non-directory %q cannot replace directory %q", name, dstPath)
			}
			if srcInfo.Mode().IsRegular() && strings.HasSuffix(name, ".sqlite") {
				_ = os.Remove(dstPath + "-wal")
				_ = os.Remove(dstPath + "-shm")
			}
			if err := os.Rename(srcPath, dstPath); err != nil {
				return err
			}
		}
		return nil
	}

	if err := moveDir(stageDir, homeDir); err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		d := dirs[i]
		if d.mode != 0 {
			_ = os.Chmod(d.path, d.mode)
		}
		if !d.modTime.IsZero() {
			_ = os.Chtimes(d.path, d.modTime, d.modTime)
		}
	}
	return nil
}

type claimAttempt struct {
	gwID   string
	digest [32]byte
	done   chan struct{}
	ok     bool
	status int
	errMsg string
}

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
	// Always preserve trusted startup path, binary, and loader variables verbatim.
	for _, key := range protectedEnvKeys {
		if val, ok := base[key]; ok {
			out[key] = val
		} else {
			delete(out, key)
		}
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
	initHome := deps.Paths.HomeDir
	if initHome == "" {
		initHome = "/home/node"
	}
	if _, err := os.Lstat(filepath.Join(initHome, ".octogee-restore-committing")); err == nil {
		return nil, false, errors.New("standby refused: incomplete prior snapshot commit detected in home directory")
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
		activeAttempt  *claimAttempt
		claimedGWID    string
		claimedDigest  [32]byte
		claimedEnv     map[string]string
		shuttingDown   bool
		poisoned       bool
		poisonErr      error
		shutdownOnce   sync.Once
		shutdownSignal = make(chan struct{})
	)
	triggerShutdown := func() {
		shutdownOnce.Do(func() {
			close(shutdownSignal)
		})
	}
	isUnavailable := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return poisoned || shuttingDown
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		if isUnavailable() {
			writeStandbyJSON(w, http.StatusServiceUnavailable, map[string]any{
				"status":      "unavailable",
				"warmStandby": true,
			})
			return
		}
		writeStandbyJSON(w, http.StatusOK, map[string]any{
			"status":      "standby",
			"warmStandby": true,
		})
	})
	mux.HandleFunc("GET /startup-ready", func(w http.ResponseWriter, _ *http.Request) {
		if isUnavailable() {
			writeStandbyJSON(w, http.StatusServiceUnavailable, map[string]any{
				"ready":       false,
				"status":      "unavailable",
				"warmStandby": true,
			})
			return
		}
		writeStandbyJSON(w, http.StatusOK, map[string]any{
			"ready":       true,
			"status":      "standby",
			"warmStandby": true,
		})
	})
	mux.HandleFunc("GET /surge-ready", func(w http.ResponseWriter, _ *http.Request) {
		if isUnavailable() {
			writeStandbyJSON(w, http.StatusServiceUnavailable, map[string]any{
				"ready":       false,
				"status":      "unavailable",
				"warmStandby": true,
			})
			return
		}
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
		if !isValidStandbyIdent(req.GatewayID) {
			writeStandbyJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid gatewayId format"})
			return
		}
		if req.RevisionID != "" && !isValidStandbyIdent(req.RevisionID) {
			writeStandbyJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid revisionId format"})
			return
		}
		if req.BuilderSlug != "" && !isValidStandbyIdent(req.BuilderSlug) {
			writeStandbyJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid builderSlug format"})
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

		digest := computeStandbyClaimDigest(req)

		// Single-flight & idempotency guard.
		mu.Lock()
		if poisoned {
			mu.Unlock()
			writeStandbyJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "standby pod home state unavailable"})
			return
		}
		if shuttingDown {
			mu.Unlock()
			writeStandbyJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "standby shutting down"})
			return
		}
		if claimedEnv != nil {
			match := claimedGWID == req.GatewayID && claimedDigest == digest
			mu.Unlock()
			if match {
				writeStandbyJSON(w, http.StatusOK, map[string]any{"ok": true})
				return
			}
			writeStandbyJSON(w, http.StatusConflict, map[string]any{"error": "standby pod already claimed with different parameters"})
			return
		}
		if activeAttempt != nil {
			att := activeAttempt
			mu.Unlock()
			if att.gwID != req.GatewayID || att.digest != digest {
				writeStandbyJSON(w, http.StatusConflict, map[string]any{"error": "standby pod claim in progress with different parameters"})
				return
			}
			select {
			case <-att.done:
			case <-r.Context().Done():
				writeStandbyJSON(w, http.StatusRequestTimeout, map[string]any{"error": "claim canceled"})
				return
			}
			if att.ok {
				writeStandbyJSON(w, http.StatusOK, map[string]any{"ok": true})
				return
			}
			status := att.status
			if status == 0 {
				status = http.StatusBadGateway
			}
			errMsg := att.errMsg
			if errMsg == "" {
				errMsg = "claim failed"
			}
			writeStandbyJSON(w, status, map[string]any{"ok": false, "error": errMsg})
			return
		}

		att := &claimAttempt{
			gwID:   req.GatewayID,
			digest: digest,
			done:   make(chan struct{}),
		}
		activeAttempt = att
		mu.Unlock()

		var restoreErr error
		var commitErr error
		if req.SnapshotDownloadURL != "" {
			homeDir := deps.Paths.HomeDir
			if homeDir == "" {
				homeDir = "/home/node"
			}
			token, tokErr := randomHex(8)
			if tokErr != nil {
				restoreErr = fmt.Errorf("create staging dir suffix: %w", tokErr)
			} else {
				stageDir := filepath.Join(homeDir, standbyStagingPrefix+token)
				if mkErr := os.Mkdir(stageDir, 0o700); mkErr != nil {
					restoreErr = fmt.Errorf("create staging dir: %w", mkErr)
				} else {
					restoreCtx, cancelRestore := context.WithTimeout(ctx, standbyRestoreTimeout)
					deps.Log(fmt.Sprintf("standby: restoring home snapshot for gatewayId=%s", req.GatewayID))
					restoreErr = homearchive.DownloadAndExtractHomeArchive(restoreCtx, req.SnapshotDownloadURL, stageDir, opts.HTTPClient)
					cancelRestore()
					if restoreErr != nil {
						// Live homeDir was never modified; deleting stageDir leaves the pod pristine.
						_ = os.RemoveAll(stageDir)
					} else {
						commitMarker := filepath.Join(homeDir, ".octogee-restore-committing")
						commitErr = os.WriteFile(commitMarker, []byte(req.GatewayID), 0o600)
						if commitErr == nil {
							commitErr = commitStagedHome(stageDir, homeDir)
						}
						if commitErr == nil {
							_ = os.Remove(commitMarker)
						}
						_ = os.RemoveAll(stageDir)
					}
				}
			}
		}

		if restoreErr != nil {
			deps.Log(fmt.Sprintf("standby: snapshot restore failed for gatewayId=%s: %v", req.GatewayID, restoreErr))
			mu.Lock()
			status := http.StatusBadGateway
			errMsg := restoreErr.Error()
			if shuttingDown || ctx.Err() != nil {
				status = http.StatusServiceUnavailable
				errMsg = "standby shutting down"
			}
			att.ok = false
			att.status = status
			att.errMsg = errMsg
			activeAttempt = nil
			close(att.done)
			mu.Unlock()
			writeStandbyJSON(w, status, map[string]any{"ok": false, "error": errMsg})
			return
		}

		if commitErr != nil {
			// Home directory may be partially mutated; poison this standby pod permanently.
			deps.Log(fmt.Sprintf("standby: snapshot commit failed for gatewayId=%s: %v", req.GatewayID, commitErr))
			mu.Lock()
			poisoned = true
			poisonErr = fmt.Errorf("standby snapshot commit failed: %w", commitErr)
			att.ok = false
			att.status = http.StatusServiceUnavailable
			att.errMsg = "standby pod home state corrupted during restore"
			activeAttempt = nil
			close(att.done)
			mu.Unlock()
			writeStandbyJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": att.errMsg})
			triggerShutdown()
			return
		}

		nextEnv := buildClaimedEnv(deps.Env, req)
		// Direct warm claims and warm-pool GCS wakes have no migrate-user cutover
		// to write the isolated readiness marker, and wakes run under a new Pod UID.
		// Release the surge-openclaw readiness gate for this Pod UID before boot.
		if podUID := identity.CurrentPodUID(func(k string) string { return nextEnv[k] }); podUID != "" {
			ocDir := strings.TrimSpace(deps.Env["OPENCLAW_DIR"])
			if ocDir == "" {
				ocDir = strings.TrimSpace(deps.Paths.OpenClawDir)
			}
			if ocDir == "" {
				homeDir := deps.Paths.HomeDir
				if homeDir == "" {
					homeDir = "/home/node"
				}
				ocDir = filepath.Join(homeDir, ".openclaw")
			}
			if relErr := surgeopenclaw.NewReadinessGate(ocDir, podUID).Release(podUID); relErr != nil {
				deps.Log(fmt.Sprintf("standby: readiness release failed for gatewayId=%s podUid=%s: %v", req.GatewayID, podUID, relErr))
				mu.Lock()
				poisoned = true
				poisonErr = fmt.Errorf("standby readiness release failed: %w", relErr)
				att.ok = false
				att.status = http.StatusServiceUnavailable
				att.errMsg = "standby pod failed to release readiness gate"
				activeAttempt = nil
				close(att.done)
				mu.Unlock()
				writeStandbyJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": att.errMsg})
				triggerShutdown()
				return
			}
		}
		mu.Lock()
		if shuttingDown {
			att.ok = false
			att.status = http.StatusServiceUnavailable
			att.errMsg = "standby shutting down"
			activeAttempt = nil
			close(att.done)
			mu.Unlock()
			writeStandbyJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "standby shutting down"})
			return
		}
		claimedEnv = nextEnv
		claimedGWID = req.GatewayID
		claimedDigest = digest
		att.ok = true
		att.status = http.StatusOK
		activeAttempt = nil
		close(att.done)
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
		mu.Lock()
		shuttingDown = true
		mu.Unlock()
		shutCtx, cancel := context.WithTimeout(context.Background(), standbyShutdownTimeout)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		<-errCh
	}

	mu.Lock()
	finalPoisonErr := poisonErr
	finalEnv := claimedEnv
	mu.Unlock()
	if finalPoisonErr != nil {
		return nil, false, finalPoisonErr
	}
	if ctx.Err() != nil {
		return nil, false, nil
	}
	if finalEnv == nil {
		return nil, false, nil
	}
	return finalEnv, true, nil
}

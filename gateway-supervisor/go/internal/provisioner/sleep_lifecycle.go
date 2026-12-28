package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/giteabroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
)

const (
	PrepareSleepPath            = "/internal/lifecycle/prepare-sleep"
	PostWakePath                = "/internal/lifecycle/post-wake"
	defaultEdgeInternalURL      = "http://127.0.0.1:3001"
	edgeLifecycleRequestTimeout = 15 * time.Second
	edgeReadinessProbeTimeout   = 3 * time.Second
	defaultK8sSATokenPath       = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	defaultSidecarBrokerTokPath = "/var/run/secrets/octogee-sidecar-broker/token"
	defaultDeviceAuthTokPath    = "/var/run/octogee/openclaw-device-auth/token"
)

type SleepLifecycleOptions struct {
	RPC         GatewayRPCClient
	EdgeBaseURL string
	HTTPClient  *http.Client
	Now         func() time.Time
	FlushTokens func()
}

type PrepareSleepRequest struct {
	Epoch       int64  `json:"epoch"`
	GatewayID   string `json:"gatewayId"`
	IdleSinceMs int64  `json:"idleSinceMs"`
	Force       bool   `json:"force"`
}

type PrepareSleepResponse struct {
	Ready                 bool              `json:"ready"`
	Epoch                 int64             `json:"epoch"`
	LastSeenPostByChannel map[string]string `json:"lastSeenPostByChannel"`
	NextScheduledWakeAt   *int64            `json:"nextScheduledWakeAt"`
	WalCheckpointed       bool              `json:"walCheckpointed"`
	DatabaseSuspended     bool              `json:"databaseSuspended"`
	MattermostSuspended   bool              `json:"mattermostSuspended"`
}

type PrepareSleepBusyResponse struct {
	Ready  bool     `json:"ready"`
	Reason string   `json:"reason"`
	Active []string `json:"active"`
	Detail string   `json:"detail"`
}

type PostWakeRequest struct {
	Epoch                 int64             `json:"epoch"`
	GatewayID             string            `json:"gatewayId"`
	WakeMode              string            `json:"wakeMode"`
	SleptAtMs             int64             `json:"sleptAtMs"`
	WokeAtMs              int64             `json:"wokeAtMs"`
	LastSeenPostByChannel map[string]string `json:"lastSeenPostByChannel"`
}

type PostWakeResponse struct {
	Ready                    bool   `json:"ready"`
	Epoch                    int64  `json:"epoch"`
	PodUID                   string `json:"podUid"`
	TokensRefreshed          bool   `json:"tokensRefreshed"`
	DatabaseResumed          bool   `json:"databaseResumed"`
	MattermostResumed        bool   `json:"mattermostResumed"`
	ReplayedPosts            int    `json:"replayedPosts"`
	CronReconciled           bool   `json:"cronReconciled"`
	DashboardBridgeRefreshed bool   `json:"dashboardBridgeRefreshed"`
}

type edgeActivitySummary struct {
	ActiveWebSockets        int64    `json:"activeWebSockets"`
	ActiveControlUISessions int64    `json:"activeControlUISessions"`
	ActiveDesktopStreams    int64    `json:"activeDesktopStreams"`
	ActiveVoiceSessions     int64    `json:"activeVoiceSessions"`
	ActiveExecStreams       int64    `json:"activeExecStreams"`
	ActiveHttpRequests      int64    `json:"activeHttpRequests"`
	LastActivityAtMs        int64    `json:"lastActivityAtMs"`
	Busy                    bool     `json:"busy"`
	BusyReasons             []string `json:"busyReasons"`
}

type edgePostWakeResponse struct {
	OK                       bool `json:"ok"`
	CachesFlushed            bool `json:"cachesFlushed"`
	TokensReloaded           bool `json:"tokensReloaded"`
	ReloadedTokenCount       int  `json:"reloadedTokenCount"`
	DashboardBridgeRefreshed bool `json:"dashboardBridgeRefreshed"`
}

var allowedSleepBusyTokens = map[string]bool{
	"llm_turn":                true,
	"exec_process":            true,
	"terminal_pty":            true,
	"edge_ws":                 true,
	"desktop_stream":          true,
	"voice_session":           true,
	"project_build":           true,
	"external_channel_active": true,
}

func appendUniqueBusyToken(list *[]string, seen map[string]bool, token string) {
	if !allowedSleepBusyTokens[token] || seen[token] {
		return
	}
	seen[token] = true
	*list = append(*list, token)
}

func resolveSleepRPC(opts ServerOptions) GatewayRPCClient {
	if opts.SleepLifecycle != nil && opts.SleepLifecycle.RPC != nil {
		return opts.SleepLifecycle.RPC
	}
	if opts.Lifecycle != nil && opts.Lifecycle.RPC != nil {
		return opts.Lifecycle.RPC
	}
	if opts.Migration != nil && opts.Migration.RPC != nil {
		return opts.Migration.RPC
	}
	return nil
}

func resolveEdgeBaseURL(opts ServerOptions, lookup func(string) string) string {
	if opts.SleepLifecycle != nil && strings.TrimSpace(opts.SleepLifecycle.EdgeBaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(opts.SleepLifecycle.EdgeBaseURL), "/")
	}
	if raw := strings.TrimSpace(lookup("GATEWAY_EDGE_INTERNAL_URL")); raw != "" {
		return strings.TrimRight(raw, "/")
	}
	return defaultEdgeInternalURL
}

func verifySleepLifecycleAuth(w http.ResponseWriter, r *http.Request, opts ServerOptions, jobID, rawBody string, nowMs int64, logFn func(string)) bool {
	hasPub := strings.TrimSpace(opts.PublicKey) != ""
	hasKey := strings.TrimSpace(opts.InternalServiceKey) != ""
	if !hasPub && !hasKey {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "sleep lifecycle auth is not configured"})
		return false
	}
	if sig := r.Header.Get(SignatureHeader); sig != "" {
		if hasPub && VerifyFleetHTTPRequest(opts.PublicKey, FleetHTTPRequest{
			Method:  r.Method,
			Path:    requestPathForSignature(r),
			JobID:   jobID,
			RawBody: rawBody,
		}, sig, nowMs) {
			return true
		}
		logFn(fmt.Sprintf("[sleep-lifecycle] bad signature path=%s jobId=%s", requestPathForSignature(r), jobID))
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

func fetchEdgeActivitySummary(ctx context.Context, edgeBaseURL string, httpClient *http.Client, lookup func(string) string) (edgeActivitySummary, error) {
	resp, err := fleetbroker.InternalFetch(ctx, fleetbroker.FetchOptions{
		Method:     http.MethodGet,
		URL:        edgeBaseURL + "/internal/activity-summary",
		Timeout:    edgeLifecycleRequestTimeout,
		LookupEnv:  lookup,
		HTTPClient: httpClient,
	})
	if err != nil {
		return edgeActivitySummary{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return edgeActivitySummary{}, fmt.Errorf("gateway-edge activity-summary returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out edgeActivitySummary
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return edgeActivitySummary{}, fmt.Errorf("invalid gateway-edge activity-summary JSON: %w", err)
	}
	return out, nil
}

func notifyEdgePostWake(ctx context.Context, edgeBaseURL string, httpClient *http.Client, lookup func(string) string, req PostWakeRequest) (edgePostWakeResponse, error) {
	body, err := json.Marshal(map[string]any{
		"epoch":     req.Epoch,
		"gatewayId": req.GatewayID,
		"wakeMode":  req.WakeMode,
		"wokeAtMs":  req.WokeAtMs,
	})
	if err != nil {
		return edgePostWakeResponse{}, err
	}
	resp, err := fleetbroker.InternalFetch(ctx, fleetbroker.FetchOptions{
		Method:     http.MethodPost,
		URL:        edgeBaseURL + "/internal/lifecycle/post-wake",
		Headers:    map[string]string{"Content-Type": "application/json"},
		Body:       body,
		Timeout:    edgeLifecycleRequestTimeout,
		LookupEnv:  lookup,
		HTTPClient: httpClient,
	})
	if err != nil {
		return edgePostWakeResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return edgePostWakeResponse{}, fmt.Errorf("gateway-edge post-wake returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out edgePostWakeResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return edgePostWakeResponse{}, fmt.Errorf("invalid gateway-edge post-wake JSON: %w", err)
	}
	return out, nil
}

func probeEdgeHealth(ctx context.Context, edgeBaseURL string, httpClient *http.Client) bool {
	if httpClient == nil {
		httpClient = defaultHealthClient
	}
	reqCtx, cancel := context.WithTimeout(ctx, edgeReadinessProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, edgeBaseURL+"/health", nil)
	if err != nil {
		return false
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

func flushSupervisorTokenCaches(opts ServerOptions) {
	if opts.Lifecycle != nil && opts.Lifecycle.Gitea != nil {
		opts.Lifecycle.Gitea.FlushAllCachedTokens()
	}
	fleetbroker.CloseIdleConnections()
	giteabroker.CloseIdleConnections()
	if opts.SleepLifecycle != nil && opts.SleepLifecycle.FlushTokens != nil {
		opts.SleepLifecycle.FlushTokens()
	}
}

func reloadProjectedSATokensFromDisk(lookup func(string) string, now func() time.Time) (bool, error) {
	paths := []string{
		strings.TrimSpace(lookup("OCTOGEE_API_SA_TOKEN_PATH")),
		strings.TrimSpace(lookup("OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH")),
		strings.TrimSpace(lookup("OCTOGEE_SIDECAR_BROKER_TOKEN_PATH")),
		defaultK8sSATokenPath,
		strings.TrimSpace(lookup("OPENCLAW_GATEWAY_DEVICE_TOKEN_PATH")),
		defaultSidecarBrokerTokPath,
		defaultDeviceAuthTokPath,
	}
	seen := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		if p == "" {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		_ = fleetbroker.ReadProjectedToken(p)
	}
	apiTokenPath := strings.TrimSpace(lookup("OCTOGEE_API_SA_TOKEN_PATH"))
	if apiTokenPath != "" {
		if _, err := os.Stat(apiTokenPath); err == nil {
			if !IsProjectedTokenFresh(apiTokenPath, now) {
				return false, errors.New("projected API service account token on disk is expired or unreadable")
			}
		}
	}
	credTokenPath := strings.TrimSpace(lookup("OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH"))
	if credTokenPath != "" {
		if _, err := os.Stat(credTokenPath); err == nil {
			if !IsProjectedTokenFresh(credTokenPath, now) {
				return false, errors.New("projected gateway credential token on disk is expired or unreadable")
			}
		}
	}
	return true, nil
}

func isActiveTerminalSession(t GatewayTerminalSummary) bool {
	if t.Exited {
		return false
	}
	st := strings.ToLower(strings.TrimSpace(t.Status))
	return st != "exited" && st != "closed" && st != "stopped"
}

func isMethodNotFoundRPCError(err error) bool {
	var wire *OpenclawWireError
	if !errors.As(err, &wire) {
		return false
	}
	code := strings.ToUpper(strings.TrimSpace(wire.ServerCode))
	return code == "METHOD_NOT_FOUND" || code == "UNKNOWN_METHOD"
}

// The native lease belongs to one running OpenClaw process. A snapshot
// retains this supervisor and its lease. A cold boot has no lease to release.
// Fleet owns the durable sleep interval and transition deadline. Before
// preparation it records the replay start, and its reaper retries PostWake
// from that same start until Ready. A local expiry timer would also fire
// on a resumed snapshot, before Fleet has verified the restored owner.
type sleepAdmission struct {
	mu          sync.Mutex
	epoch       int64
	pending     *sleepCheckpoint
	wakes       []wakeCheckpoint
	runtime     *RuntimeTracker
	markerPath  string
	openClawDir string
	gatewayID   string
	dirty       bool
	markerErr   error
	podUID      string
}

// Persist the bounded wake queue and completed steps in the boot checkpoint.
// Only Fleet can initiate or retry recovery.
type wakeCheckpoint struct {
	PostWakeRequest
	// The takeover owner's retry timestamp may be later than the upper
	// bound originally submitted for cron reconciliation.
	CronUntilMs int64
	Result      PostWakeResponse
}

func newWakeCheckpoint(req PostWakeRequest) wakeCheckpoint {
	return wakeCheckpoint{PostWakeRequest: req, Result: PostWakeResponse{Epoch: req.Epoch}}
}

// Keep the original cursor and each outstanding restore step until wake or
// rollback completes. A transient RPC failure must not discard the checkpoint.
type sleepCheckpoint struct {
	epoch               int64
	force               bool
	id                  string
	unresolvedRequestID string
	prepared            *PrepareSleepResponse
	database            bool
	rollingBack         bool
	stage               suspendedService
	leaseEpoch          int64 // Stable native identity even when Fleet transfers the wake to a newer epoch.
	mattermost          MattermostResumeParams
}

func (a *sleepAdmission) enter(w http.ResponseWriter, opts ServerOptions, lookup func(string) string, epoch int64, preparing bool) bool {
	if !identity.IsIsolatedGatewayClassValue(lookup("GATEWAY_CLASS")) || opts.Lifecycle == nil || !opts.Lifecycle.Isolated || opts.Lifecycle.BuilderSlug == "" {
		writeJSON(w, http.StatusForbidden, map[string]any{"ready": false, "error": "sleep requires an isolated Builder"})
		return false
	}
	conflict := http.StatusConflict
	if preparing {
		// Fleet treats 409 on prepare as a clean idle deferral.
		conflict = http.StatusServiceUnavailable
	}
	if !a.mu.TryLock() {
		writeJSON(w, conflict, map[string]any{"ready": false, "error": "sleep transition in progress"})
		return false
	}
	if a.markerErr != nil {
		a.loadLease()
	}
	if a.markerErr != nil || (a.dirty && a.pending == nil && a.saveCheckpoint() != nil) {
		a.mu.Unlock()
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ready": false, "error": "sleep lease checkpoint unavailable"})
		return false
	}
	// A rolled-back preparation can retry. An epoch that has entered wake
	// cannot prepare again, even if its connectivity check is still pending.
	if epoch < a.epoch || (preparing && a.hasWake(epoch)) {
		a.mu.Unlock()
		writeJSON(w, conflict, map[string]any{"ready": false, "error": "sleep epoch does not match"})
		return false
	}
	return true
}

// Wake requests arrive in increasing epoch order. Save each request before
// retrying older work, so an interrupted recovery cannot lose a later window.
func (a *sleepAdmission) hasWake(epoch int64) bool {
	return len(a.wakes) > 0 && a.wakes[len(a.wakes)-1].Epoch == epoch
}

func (wake *wakeCheckpoint) matches(req PostWakeRequest) bool {
	return wake.SleptAtMs == req.SleptAtMs && maps.Equal(wake.LastSeenPostByChannel, req.LastSeenPostByChannel)
}

// Fleet can transfer the same replay window to a new owner.
// Retain completed steps and the original cron interval when changing epochs.
func (a *sleepAdmission) takeOverWake(req PostWakeRequest) bool {
	if len(a.wakes) == 0 {
		return false
	}
	last := &a.wakes[len(a.wakes)-1]
	if !last.matches(req) {
		return false
	}
	if last.Epoch == req.Epoch {
		// Fleet can regenerate the timestamp on a retry. Keep the first
		// accepted bound, including one computed locally for an omitted value.
		req.WokeAtMs = last.WokeAtMs
	}
	if c := a.pending; c != nil && !c.rollingBack && c.epoch == last.Epoch {
		c.epoch = req.Epoch
	}
	last.PostWakeRequest = req
	last.Result.Epoch = req.Epoch
	return true
}

// Commit the readiness decision under the same lock used to start local
// provisioning. Never hold it across a gateway round trip.
func (a *sleepAdmission) commitReady(ctx context.Context, now func() time.Time, expiresAtMs int64, resp PrepareSleepResponse) (bool, error) {
	if a.runtime != nil {
		a.runtime.mu.Lock()
		defer a.runtime.mu.Unlock()
		// After acknowledgement a denied attempt started no work and
		// cannot invalidate a lease Fleet may already be freezing.
		if a.runtime.activeProvisioning > 0 || (a.pending.prepared == nil && a.runtime.sleepContended) {
			return false, nil
		}
	}
	if expiresAtMs <= now().UnixMilli() || ctx.Err() != nil {
		return false, errors.New("OpenClaw suspension expired during readiness check")
	}
	if a.pending.prepared == nil {
		a.pending.prepared = &resp
		if err := a.saveCheckpoint(); err != nil {
			a.pending.prepared = nil
			return false, err
		}
		if expiresAtMs <= now().UnixMilli() || ctx.Err() != nil {
			return false, errors.New("OpenClaw suspension expired during checkpoint")
		}
	}
	return true, nil
}

func refusedSuspension(err error) bool {
	var wire *OpenclawWireError
	return isMethodNotFoundRPCError(err) || (errors.As(err, &wire) && wire.Code == "rpc-error" && wire.ServerCode == "INVALID_REQUEST")
}

// A lost prepare reply can hide a committed lease. Only a retry with the
// original idempotency key can recover its ID while ordinary RPCs are barred.
func (a *sleepAdmission) releaseLease(ctx context.Context, rpc GatewayRPCClient) error {
	c := a.pending
	var checkpointErr error
	if c.unresolvedRequestID != "" {
		probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		lease, err := rpc.GatewaySuspendPrepare(probeCtx, c.unresolvedRequestID)
		if err != nil && !refusedSuspension(err) {
			return err
		}
		if err == nil && lease.SuspensionID == "" && lease.Status != "busy" {
			return errors.New("unresolved OpenClaw suspension")
		}
		c.id = lease.SuspensionID
		c.unresolvedRequestID = ""
		if c.id != "" {
			// Persist the recovered lease ID before releasing so a restart
			// retries resume directly instead of issuing another prepare probe.
			checkpointErr = a.saveCheckpoint()
		}
	}
	if c.id != "" {
		if err := rpc.GatewaySuspendResume(ctx, c.id); err != nil {
			return errors.Join(err, checkpointErr)
		}
		c.id = ""
	}
	return nil
}

// Wake and rollback share a checkpoint so a later prepare can finish either
// operation without repeating completed steps or losing the replay cursor.
func (a *sleepAdmission) restore(ctx context.Context, rpc GatewayRPCClient, result *PostWakeResponse) error {
	c := a.pending
	c.prepared = nil
	if c.stage == pendingChannelScan {
		// The services are already running. Serialize a fresh scan with
		// provisioning, but allow channel repair between attempts.
		if !a.reserveProvisioning() {
			return errors.New("active provisioning during channel scan")
		}
		defer a.releaseProvisioning()
	}
	if err := a.releaseLease(ctx, rpc); err != nil {
		return fmt.Errorf("gateway admission did not resume: %w", err)
	}
	// A filesystem fault must not prevent independent service recovery.
	var stageErr error
	if c.database {
		stageErr = a.recordLease(suspendedDatabase)
		if db, err := rpc.DatabaseResume(ctx); err != nil || !db.Resumed {
			return errors.Join(errors.New("database resume failed"), err, stageErr)
		}
		c.database = false
	}
	if c.stage != pendingChannelScan {
		stageErr = a.recordLease(suspendedMattermost)
	}
	resumed, err := rpc.ChannelsMattermostResume(ctx, c.mattermost)
	if err != nil || !resumed.Resumed {
		return errors.Join(errors.New("Mattermost resume failed"), err, stageErr)
	}
	if resumed.ChannelsChecked <= 0 {
		a.releaseProvisioning()
		return errors.Join(errors.New("Mattermost has no channels to replay"), a.recordLease(pendingChannelScan))
	}
	if result != nil {
		result.DatabaseResumed = true
		result.MattermostResumed = true
		result.ReplayedPosts = resumed.ReplayedEvents
	}
	return a.finishRestore()
}

func (a *sleepAdmission) rollback(ctx context.Context, rpc GatewayRPCClient) error {
	if a.pending == nil {
		return nil
	}
	// Fleet may already have disconnected.
	recoverCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	a.pending.rollingBack = true
	// Even when the disk is unavailable, try to restore the services.
	checkpointErr := a.saveCheckpoint()
	if err := a.restore(recoverCtx, rpc, nil); err != nil {
		return errors.Join(err, checkpointErr)
	}
	return nil
}

func (a *sleepAdmission) beginWake(req PostWakeRequest) error {
	if a.pending == nil {
		// A cold boot has no in-memory lease, but still needs both restores.
		if !a.reserveProvisioning() {
			return errors.New("active provisioning during wake")
		}
		a.pending = &sleepCheckpoint{database: true, stage: suspendedDatabase, leaseEpoch: req.Epoch}
	}
	c := a.pending
	c.epoch = req.Epoch
	c.rollingBack = false
	c.prepared = nil
	// The socket can close before Fleet records the sleep timestamp.
	earlier := c.mattermost.SinceMs == 0 || req.SleptAtMs <= c.mattermost.SinceMs
	if earlier {
		c.mattermost.SinceMs = req.SleptAtMs
	}
	if len(req.LastSeenPostByChannel) > 0 && (earlier || len(c.mattermost.LastSeenPostByChannel) == 0) {
		c.mattermost.LastSeenPostByChannel = req.LastSeenPostByChannel
	}
	c.mattermost.ImmediateReconnect = true
	return nil
}

func (a *sleepAdmission) finishWake(ctx context.Context, rpc GatewayRPCClient, wake *wakeCheckpoint, builderSlug string) error {
	if !wake.Result.MattermostResumed {
		// An interrupted rollback can count toward this wake only if both
		// replay boundaries match. Otherwise finish it independently.
		if c := a.pending; c != nil && c.epoch < wake.Epoch && c.rollingBack &&
			(c.mattermost.SinceMs != wake.SleptAtMs || !maps.Equal(c.mattermost.LastSeenPostByChannel, wake.LastSeenPostByChannel)) {
			if err := a.rollback(ctx, rpc); err != nil {
				return err
			}
		}
		if err := a.beginWake(wake.PostWakeRequest); err != nil {
			return err
		}
		if err := a.restore(ctx, rpc, &wake.Result); err != nil {
			return err
		}
	}
	// Always probe live connectivity, without repeating completed replay or cron.
	status, err := rpc.MattermostStatus(ctx)
	if err != nil || coachConfirmedAt(status, builderSlug) < wake.SleptAtMs {
		return errors.Join(errors.New("Mattermost Coach connection not confirmed"), err)
	}
	if !wake.Result.CronReconciled {
		// Until submission, a takeover can extend the suspension window.
		// Once submitted, retries must reuse that exact interval.
		if wake.CronUntilMs == 0 {
			wake.CronUntilMs = wake.WokeAtMs
			if err := a.saveCheckpoint(); err != nil {
				wake.CronUntilMs = 0
				return err
			}
		}
		cron, err := rpc.CronReconcileAfterSleep(ctx, wake.SleptAtMs, wake.CronUntilMs)
		if err != nil || !cron.Reconciled {
			return errors.Join(errors.New("cron reconcile failed"), err)
		}
		wake.Result.CronReconciled = true
		return a.saveCheckpoint()
	}
	return nil
}

func preparedSleepResponse(epoch int64, cursors map[string]string) PrepareSleepResponse {
	if cursors == nil {
		cursors = map[string]string{}
	}
	return PrepareSleepResponse{
		Ready: true, Epoch: epoch, LastSeenPostByChannel: cursors,
		WalCheckpointed: true, DatabaseSuspended: true, MattermostSuspended: true,
	}
}

// Only gateway.suspend.* is admitted after prepare. Close the Mattermost
// socket and database first, and unwind in reverse order on any refusal.
func (a *sleepAdmission) prepare(ctx context.Context, rpc GatewayRPCClient, req PrepareSleepRequest, now func() time.Time) (resp PrepareSleepResponse, busy *PrepareSleepBusyResponse, err error) {
	if a.markerPath == "" {
		return resp, nil, errors.New("suspension requires boot identity and state directory")
	}
	provisioningBusy := &PrepareSleepBusyResponse{Reason: "busy", Active: []string{"project_build"}, Detail: "active provisioning during sleep preparation"}
	if c := a.pending; c != nil {
		status, e := rpc.GatewaySuspendStatus(ctx, c.id)
		if e != nil {
			// An inconclusive retry must not release an acknowledged lease.
			return resp, nil, e
		}
		if status.Status != "ready" || status.ExpiresAtMs <= now().UnixMilli() {
			return resp, nil, errors.Join(errors.New("OpenClaw suspension no longer ready"), a.rollback(ctx, rpc))
		}
		if ok, e := a.commitReady(ctx, now, status.ExpiresAtMs, *c.prepared); !ok {
			if ctx.Err() != nil {
				return resp, nil, ctx.Err()
			}
			return resp, provisioningBusy, errors.Join(e, a.rollback(ctx, rpc))
		}
		return *c.prepared, nil, nil
	}
	if !a.reserveProvisioning() {
		return resp, provisioningBusy, nil
	}
	a.pending = &sleepCheckpoint{
		epoch: req.Epoch, leaseEpoch: req.Epoch, force: req.Force,
		mattermost: MattermostResumeParams{SinceMs: now().UnixMilli(), ImmediateReconnect: true},
	}
	if e := a.recordLease(suspendedMattermost); e != nil {
		return resp, nil, errors.Join(e, a.finishRestore())
	}
	mm, err := rpc.ChannelsMattermostSuspend(ctx)
	if mm.SuspendedAtMs > 0 {
		a.pending.mattermost.SinceMs = mm.SuspendedAtMs
	}
	a.pending.mattermost.LastSeenPostByChannel = mm.LastSeenPostByChannel
	// Explicit refusal leaves the socket running. A lost reply is ambiguous.
	if mm.Suspended || (err != nil && !refusedSuspension(err)) {
		defer func() {
			if !resp.Ready {
				err = errors.Join(err, a.rollback(ctx, rpc))
			}
		}()
	} else if e := a.finishRestore(); e != nil {
		return resp, nil, e
	}
	if err == nil && len(mm.ActiveExternalChannels) > 0 && !req.Force {
		return resp, &PrepareSleepBusyResponse{Reason: "busy", Active: []string{"external_channel_active"}, Detail: "active external channels: " + strings.Join(mm.ActiveExternalChannels, ", ")}, nil
	}
	if err != nil || !mm.Suspended {
		return resp, nil, errors.Join(errors.New("Mattermost suspension failed"), err)
	}
	// A turn may have arrived while the Mattermost socket was closing.
	active, err := rpc.ActiveSessions(ctx, "")
	if err != nil {
		return resp, nil, err
	}
	if len(active) > 0 {
		return resp, &PrepareSleepBusyResponse{Reason: "busy", Active: []string{"llm_turn"}, Detail: "active turn during sleep preparation"}, nil
	}
	if err := a.recordLease(suspendedDatabase); err != nil {
		return resp, nil, err
	}
	a.pending.database = true
	db, err := rpc.DatabaseSuspend(ctx, true)
	if err != nil || !db.Suspended || !db.WalCheckpointed {
		return resp, nil, errors.Join(errors.New("database suspension failed"), err)
	}
	requestID := PrepareSleepJobID(req.Epoch, req.GatewayID)
	if err := a.recordLease(suspendedGateway); err != nil {
		return resp, nil, err
	}
	lease, err := rpc.GatewaySuspendPrepare(ctx, requestID)
	if err != nil {
		// An unsupported method cannot acquire a lease. Transient server errors
		// and lost replies can hide one, so keep the key across recovery probes.
		a.pending.id = lease.SuspensionID
		if lease.SuspensionID == "" && !refusedSuspension(err) {
			a.pending.unresolvedRequestID = requestID
		}
		return resp, nil, err
	}
	a.pending.id = lease.SuspensionID
	if a.pending.id == "" && lease.Status != "busy" {
		a.pending.unresolvedRequestID = requestID
	}
	nativeBusy := &PrepareSleepBusyResponse{Reason: "busy", Active: []string{"llm_turn"}, Detail: "OpenClaw reports active work"}
	if lease.Status == "busy" || lease.Status == "draining" {
		return resp, nativeBusy, nil
	}
	if lease.Status != "ready" || a.pending.id == "" {
		return resp, nil, errors.New("OpenClaw did not issue a suspension lease")
	}
	status, err := rpc.GatewaySuspendStatus(ctx, a.pending.id)
	if err != nil {
		return resp, nil, err
	}
	if status.Status == "draining" {
		return resp, nativeBusy, nil
	}
	if status.Status != "ready" || status.ExpiresAtMs <= now().UnixMilli() || ctx.Err() != nil {
		return resp, nil, errors.New("OpenClaw suspension no longer ready")
	}
	resp = preparedSleepResponse(req.Epoch, mm.LastSeenPostByChannel)
	if ok, e := a.commitReady(ctx, now, status.ExpiresAtMs, resp); !ok {
		return PrepareSleepResponse{}, provisioningBusy, e
	}
	return resp, nil, nil
}

func mountSleepLifecycleRoutes(
	mux *http.ServeMux,
	opts ServerOptions,
	lookup func(string) string,
	probeHealthz func(context.Context) bool,
	logFn func(string),
) {
	nowFn := time.Now
	if opts.SleepLifecycle != nil && opts.SleepLifecycle.Now != nil {
		nowFn = opts.SleepLifecycle.Now
	}
	var httpClient *http.Client
	if opts.SleepLifecycle != nil {
		httpClient = opts.SleepLifecycle.HTTPClient
	}

	var admission sleepAdmission
	admission.initLease(opts, lookup)
	if admission.markerErr != nil {
		logFn(fmt.Sprintf("[sleep-lifecycle] lease checkpoint unavailable: %v", admission.markerErr))
	}
	// Re-run identity, token, and edge checks on every retry. These are live
	// prerequisites and must succeed before any native lease can be released.
	runWake := func(w http.ResponseWriter, ctx context.Context, rpc GatewayRPCClient, wake *wakeCheckpoint) bool {
		req := wake.PostWakeRequest
		edgeBaseURL := resolveEdgeBaseURL(opts, lookup)
		// A failed live probe returns an error for this request. Preserve a
		// previously completed wake so later epochs do not repeat its work.
		// Step 1: Re-read Pod UID from Downward API file and re-bind ProcessGate & ReadinessGate.
		podUID := identity.CurrentPodUID(lookup)
		if podUID != "" {
			if err := admission.transferOwner(podUID); err != nil {
				logFn(fmt.Sprintf("[sleep-lifecycle] post-wake checkpoint transfer failed: %v", err))
				if admission.pending == nil {
					writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ready": false, "error": "wake checkpoint unavailable"})
					return false
				}
			}
			if opts.Lifecycle != nil && opts.Lifecycle.ProcessGate != nil {
				if _, err := opts.Lifecycle.ProcessGate.RebindPodUID(podUID); err != nil {
					logFn(fmt.Sprintf("[sleep-lifecycle] post-wake ProcessGate rebind failed: %v", err))
					writeJSON(w, http.StatusInternalServerError, map[string]any{"ready": false, "error": "failed to rebind process gate podUid"})
					return false
				}
			}
			if opts.Migration != nil && opts.Migration.ProcessGate != nil &&
				(opts.Lifecycle == nil || opts.Migration.ProcessGate != opts.Lifecycle.ProcessGate) {
				if _, err := opts.Migration.ProcessGate.RebindPodUID(podUID); err != nil {
					logFn(fmt.Sprintf("[sleep-lifecycle] post-wake Migration ProcessGate rebind failed: %v", err))
					writeJSON(w, http.StatusInternalServerError, map[string]any{"ready": false, "error": "failed to rebind migration process gate podUid"})
					return false
				}
			}
			if opts.Lifecycle != nil && opts.Lifecycle.ReadinessGate != nil {
				if err := opts.Lifecycle.ReadinessGate.RebindPodUID(podUID); err != nil {
					logFn(fmt.Sprintf("[sleep-lifecycle] post-wake ReadinessGate rebind failed: %v", err))
					writeJSON(w, http.StatusInternalServerError, map[string]any{"ready": false, "error": "failed to rebind readiness gate podUid"})
					return false
				}
			}
			if opts.Migration != nil && opts.Migration.ReadinessGate != nil &&
				(opts.Lifecycle == nil || opts.Migration.ReadinessGate != opts.Lifecycle.ReadinessGate) {
				if err := opts.Migration.ReadinessGate.RebindPodUID(podUID); err != nil {
					logFn(fmt.Sprintf("[sleep-lifecycle] post-wake Migration ReadinessGate rebind failed: %v", err))
					writeJSON(w, http.StatusInternalServerError, map[string]any{"ready": false, "error": "failed to rebind migration readiness gate podUid"})
					return false
				}
			}
		}

		// Step 2: Flush stale token caches and reload projected SA tokens from disk.
		flushSupervisorTokenCaches(opts)
		tokensRefreshed, err := reloadProjectedSATokensFromDisk(lookup, nowFn)
		if err != nil {
			logFn(fmt.Sprintf("[sleep-lifecycle] post-wake projected token reload failed: %v", err))
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ready": false, "error": err.Error()})
			return false
		}

		// Step 3: Notify gateway-edge to flush monotonic/auth/ticket caches and refresh dashboard bridge synchronously.
		edgeWake, err := notifyEdgePostWake(ctx, edgeBaseURL, httpClient, lookup, req)
		if err != nil || !edgeWake.OK {
			logFn(fmt.Sprintf("[sleep-lifecycle] post-wake gateway-edge notification failed: %v", err))
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ready": false, "error": "gateway-edge post-wake failed"})
			return false
		}

		if err := admission.finishWake(ctx, rpc, wake, opts.Lifecycle.BuilderSlug); err != nil {
			logFn(fmt.Sprintf("[sleep-lifecycle] post-wake restore failed: %v", err))
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ready": false, "error": "gateway restore failed"})
			return false
		}

		// Step 5: Verify :3001 (gateway-edge) and :18789 (OpenClaw /healthz) readiness.
		if !probeEdgeHealth(ctx, edgeBaseURL, httpClient) {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ready": false, "error": "gateway-edge not ready after wake"})
			return false
		}
		if probeHealthz != nil && !probeHealthz(ctx) {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ready": false, "error": "openclaw not ready after wake"})
			return false
		}

		wake.Result.Ready = true
		wake.Result.PodUID = podUID
		wake.Result.TokensRefreshed = tokensRefreshed
		wake.Result.DashboardBridgeRefreshed = edgeWake.DashboardBridgeRefreshed
		if err := admission.saveCheckpoint(); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ready": false, "error": "wake checkpoint unavailable"})
			return false
		}
		admission.reclaimRetiredMarkers(ctx, rpc)
		return true
	}

	// Drain older wake requests in order, retaining a completed predecessor
	// while its successor remains outstanding so a takeover of the older window
	// preserves its replay and cron results. Both routes hold admission.mu.
	runWakes := func(w http.ResponseWriter, ctx context.Context, rpc GatewayRPCClient, keep int, drainAll bool) bool {
		for i := 0; len(admission.wakes) > keep && i < len(admission.wakes); {
			wake := &admission.wakes[i]
			if !drainAll && wake.Epoch == admission.epoch {
				if !runWake(w, ctx, rpc, wake) {
					return false
				}
				if i > 0 {
					admission.wakes = append([]wakeCheckpoint(nil), admission.wakes[i:]...)
					if err := admission.saveCheckpoint(); err != nil {
						writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ready": false, "error": "wake checkpoint unavailable"})
						return false
					}
					admission.reclaimRetiredMarkers(ctx, rpc)
				}
				return true
			}
			if !wake.Result.Ready {
				recoverCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
				ok := runWake(w, recoverCtx, rpc, wake)
				cancel()
				if !ok {
					return false
				}
			}
			if keep > 0 {
				admission.wakes[i] = wakeCheckpoint{}
				admission.wakes = append(admission.wakes[:i], admission.wakes[i+1:]...)
				continue
			}
			i++
		}
		return true
	}
	mux.HandleFunc("POST "+PrepareSleepPath, func(w http.ResponseWriter, r *http.Request) {
		rawBody, err := readLimitedRawBody(r, DefaultMaxJSONBodyBytes)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		var req PrepareSleepRequest
		if err := json.Unmarshal([]byte(rawBody), &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON body"})
			return
		}
		if req.Epoch <= 0 || strings.TrimSpace(req.GatewayID) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "epoch and gatewayId are required"})
			return
		}
		if !verifySleepLifecycleAuth(w, r, opts, PrepareSleepJobID(req.Epoch, req.GatewayID), rawBody, nowFn().UnixMilli(), logFn) {
			return
		}
		if opts.GatewayID != "" && req.GatewayID != opts.GatewayID {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "gatewayId does not address this gateway"})
			return
		}
		rpc := resolveSleepRPC(opts)
		if rpc == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ready": false, "error": "openclaw RPC client unavailable"})
			return
		}
		edgeBaseURL := resolveEdgeBaseURL(opts, lookup)

		if !admission.enter(w, opts, lookup, req.Epoch, true) {
			return
		}
		defer admission.mu.Unlock()
		// A conflicting retry cannot invalidate an acknowledged lease while
		// Fleet may be freezing the gateway. Only recheck an identical prepare.
		if c := admission.pending; c != nil && c.prepared != nil && c.epoch == req.Epoch && c.force != req.Force {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ready": false, "error": "sleep force policy changed"})
			return
		}
		if !runWakes(w, r.Context(), rpc, 0, true) {
			return
		}
		// Advance and fence the prepare epoch only after outstanding wakes
		// finish so a failed drain does not reject retries of an unready wake.
		if req.Epoch > admission.epoch || admission.dirty || len(admission.wakes) > 0 {
			prevEpoch := admission.epoch
			prevWakes := admission.wakes
			admission.epoch = req.Epoch
			admission.wakes = nil
			if err := admission.saveCheckpoint(); err != nil {
				admission.epoch = prevEpoch
				admission.wakes = prevWakes
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ready": false, "error": "sleep epoch checkpoint unavailable"})
				return
			}
		}

		// Restore an abandoned preparation before probing activity or
		// returning a clean 409.
		if c := admission.pending; c != nil && (c.prepared == nil || req.Epoch > c.epoch) {
			if err := admission.rollback(r.Context(), rpc); err != nil {
				logFn(fmt.Sprintf("[sleep-lifecycle] pending rollback failed: %v", err))
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ready": false, "error": "sleep rollback failed"})
				return
			}
		}

		// Edge activity can change independently of the suspended gateway.
		var active []string
		seen := make(map[string]bool)
		var details []string

		if !req.Force {
			edgeSummary, err := fetchEdgeActivitySummary(r.Context(), edgeBaseURL, httpClient, lookup)
			if err != nil {
				logFn(fmt.Sprintf("[sleep-lifecycle] prepare-sleep edge activity check failed: %v", err))
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ready": false, "error": "gateway-edge activity check failed"})
				return
			}
			for _, reason := range edgeSummary.BusyReasons {
				appendUniqueBusyToken(&active, seen, reason)
			}
			if edgeSummary.ActiveWebSockets > 0 || edgeSummary.ActiveControlUISessions > 0 || edgeSummary.ActiveHttpRequests > 0 {
				appendUniqueBusyToken(&active, seen, "edge_ws")
				details = append(details, fmt.Sprintf("%d active edge websocket(s)", edgeSummary.ActiveWebSockets))
			}
			if edgeSummary.ActiveDesktopStreams > 0 {
				appendUniqueBusyToken(&active, seen, "desktop_stream")
				details = append(details, fmt.Sprintf("%d active desktop stream(s)", edgeSummary.ActiveDesktopStreams))
			}
			if edgeSummary.ActiveVoiceSessions > 0 {
				appendUniqueBusyToken(&active, seen, "voice_session")
				details = append(details, fmt.Sprintf("%d active voice session(s)", edgeSummary.ActiveVoiceSessions))
			}
			if edgeSummary.ActiveExecStreams > 0 {
				appendUniqueBusyToken(&active, seen, "exec_process")
				details = append(details, fmt.Sprintf("%d active exec stream(s)", edgeSummary.ActiveExecStreams))
			}
			if edgeSummary.Busy && len(active) == 0 {
				appendUniqueBusyToken(&active, seen, "edge_ws")
				details = append(details, "gateway-edge reported busy")
			}
		}
		// Only gateway.suspend.* is admitted with an outstanding native lease.
		if admission.pending == nil {
			sessions, err := rpc.ActiveSessions(r.Context(), "")
			if err != nil {
				logFn(fmt.Sprintf("[sleep-lifecycle] prepare-sleep sessions.list failed: %v", err))
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ready": false, "error": "openclaw active sessions check failed"})
				return
			}
			if len(sessions) > 0 {
				appendUniqueBusyToken(&active, seen, "llm_turn")
				details = append(details, fmt.Sprintf("%d active LLM session(s)", len(sessions)))
			}

			terminals, err := rpc.TerminalList(r.Context())
			if err != nil && !isMethodNotFoundRPCError(err) {
				logFn(fmt.Sprintf("[sleep-lifecycle] prepare-sleep terminal.list failed: %v", err))
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ready": false, "error": "openclaw terminal check failed"})
				return
			}
			activeTerminals := 0
			activeExecs := 0
			activeBuilds := 0
			for _, term := range terminals {
				if !isActiveTerminalSession(term) {
					continue
				}
				switch strings.ToLower(strings.TrimSpace(term.Kind)) {
				case "exec":
					activeExecs++
				case "build", "project_build":
					activeBuilds++
				default:
					activeTerminals++
				}
			}
			if activeTerminals > 0 {
				appendUniqueBusyToken(&active, seen, "terminal_pty")
				details = append(details, fmt.Sprintf("%d active terminal session", activeTerminals))
			}
			if activeExecs > 0 {
				appendUniqueBusyToken(&active, seen, "exec_process")
				details = append(details, fmt.Sprintf("%d active exec process(es)", activeExecs))
			}
			if activeBuilds > 0 {
				appendUniqueBusyToken(&active, seen, "project_build")
				details = append(details, fmt.Sprintf("%d active project build(s)", activeBuilds))
			}
		}
		if admission.runtime != nil && admission.runtime.ActiveProvisioning() > 0 {
			appendUniqueBusyToken(&active, seen, "project_build")
			details = append(details, "active provisioning in progress")
		}

		if len(active) > 0 {
			// A 409 means nothing was suspended. A duplicate arriving after
			// readiness must preserve the lease until Fleet explicitly recovers it.
			if admission.pending != nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ready": false, "error": "activity changed after sleep preparation"})
				return
			}
			writeJSON(w, http.StatusConflict, PrepareSleepBusyResponse{
				Ready:  false,
				Reason: "busy",
				Active: active,
				Detail: strings.Join(details, "; "),
			})
			return
		}

		resp, busy, err := admission.prepare(r.Context(), rpc, req, nowFn)
		if err != nil {
			logFn(fmt.Sprintf("[sleep-lifecycle] prepare-sleep failed: %v", err))
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ready": false, "error": "sleep preparation failed"})
			return
		}
		if busy != nil {
			writeJSON(w, http.StatusConflict, busy)
			return
		}
		flushSupervisorTokenCaches(opts)
		writeJSON(w, http.StatusOK, resp)
	})

	mux.HandleFunc("POST "+PostWakePath, func(w http.ResponseWriter, r *http.Request) {
		rawBody, err := readLimitedRawBody(r, DefaultMaxJSONBodyBytes)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		var req PostWakeRequest
		if err := json.Unmarshal([]byte(rawBody), &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON body"})
			return
		}
		if req.Epoch <= 0 || strings.TrimSpace(req.GatewayID) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "epoch and gatewayId are required"})
			return
		}
		nowMs := nowFn().UnixMilli()
		if !verifySleepLifecycleAuth(w, r, opts, PostWakeJobID(req.Epoch, req.GatewayID), rawBody, nowMs, logFn) {
			return
		}
		if opts.GatewayID != "" && req.GatewayID != opts.GatewayID {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "gatewayId does not address this gateway"})
			return
		}
		if req.SleptAtMs <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "sleptAtMs is required"})
			return
		}
		rpc := resolveSleepRPC(opts)
		if rpc == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ready": false, "error": "openclaw RPC client unavailable"})
			return
		}
		if !admission.enter(w, opts, lookup, req.Epoch, false) {
			return
		}
		defer admission.mu.Unlock()
		if admission.pending == nil {
			if err := admission.adoptRestoredLease(r.Context(), rpc, req.Epoch); err != nil {
				if errors.Is(err, errStaleSleepEpoch) {
					writeJSON(w, http.StatusConflict, map[string]any{"ready": false, "error": "sleep epoch does not match"})
					return
				}
				logFn(fmt.Sprintf("[sleep-lifecycle] post-wake lease adoption failed: %v", err))
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ready": false, "error": "gateway restore failed"})
				return
			}
		}
		if req.WokeAtMs <= 0 {
			req.WokeAtMs = nowMs
		}
		// A takeover can target the active window while a distinct successor
		// waits. Apply the takeover timestamp before finishing the active
		// restore so cron reconciliation covers the extended interval.
		if len(admission.wakes) == 2 && !admission.hasWake(req.Epoch) && admission.wakes[0].matches(req) {
			first := &admission.wakes[0]
			if !first.Result.Ready {
				prevWokeAtMs := first.WokeAtMs
				first.WokeAtMs = req.WokeAtMs
				if !runWake(w, r.Context(), rpc, first) {
					first.WokeAtMs = prevWokeAtMs
					return
				}
			}
			admission.wakes[0], admission.wakes[1] = admission.wakes[1], admission.wakes[0]
		}
		if !admission.takeOverWake(req) {
			if admission.hasWake(req.Epoch) {
				writeJSON(w, http.StatusConflict, map[string]any{"ready": false, "error": "wake replay window does not match"})
				return
			}
			// Keep at most one active window and one waiting successor. A third
			// distinct request must make progress before advancing the epoch, so
			// an outage cannot accumulate cursor maps or fence a blocked retry.
			if len(admission.wakes) >= 2 && !runWakes(w, r.Context(), rpc, 1, false) {
				return
			}
			admission.wakes = append(admission.wakes, newWakeCheckpoint(req))
		}
		admission.epoch = req.Epoch
		// Fence stale prepares even when prerequisites fail. If services
		// are already suspended, attempt independent recovery on I/O failure.
		if err := admission.saveCheckpoint(); err != nil {
			logFn(fmt.Sprintf("[sleep-lifecycle] wake checkpoint unavailable: %v", err))
			if admission.pending == nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ready": false, "error": "wake checkpoint unavailable"})
				return
			}
		}
		if !runWakes(w, r.Context(), rpc, 0, false) {
			return
		}
		writeJSON(w, http.StatusOK, admission.wakes[0].Result)
	})
}

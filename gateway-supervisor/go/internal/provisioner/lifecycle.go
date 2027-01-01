package provisioner

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/giteabroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/mmsecrets"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/prebootconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/prestopflush"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/surgeopenclaw"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/modelconfig"
)

const (
	NeedsFullAttachFingerprint     = "__octogee_needs_full_attach__"
	pendingCloneFingerprintPrefix  = "__octogee_pending_clone__:"
	pendingImportFingerprintPrefix = "__octogee_pending_import__:"
	MountedMarkerFile              = ".system/.mounted"
	MigratingInPinFile             = ".system/.migrating-in"
	// Match MIGRATING_IN_PIN_TTL_MS in shared/types/fleet-controller.ts.
	// Cover import, activation and verification even across a gateway restart.
	MigratingInPinTTLMs               = int64((54*time.Minute + 30*time.Second) / time.Millisecond)
	BrokerProfileRetryInterval        = 20 * time.Second
	BrokerProfileReloadRetryInterval  = 5 * time.Second
	BrokerTokenRefreshSkew            = 5 * time.Minute
	BrokerTokenRefreshFallback        = 23 * time.Hour
	BrokerTokenRefreshRetry           = 60 * time.Second
	ReconcileMaxConcurrent            = 4
	ReconcileDefaultInterval          = 2 * time.Second
	ReconcileSubscribeRefreshInterval = 60 * time.Second
	AddUserDeadline                   = 10 * time.Minute
	VerifyAccountTimeout              = 90 * time.Second
	ConfigPatchDeadline               = 120 * time.Second
	UserPostStartHealthTimeout        = 600 * time.Second
	ServiceProvisioningWait           = 90 * time.Second

	// Each registration can supersede a reload and takes up to 13 seconds.
	// Allow for a user with 20 agents.
	BrokerProfileSupersededLimit = 5 * time.Minute
)

var (
	cloneRetryDelays       = []time.Duration{15 * time.Second, 30 * time.Second, 60 * time.Second, 300 * time.Second, 900 * time.Second}
	fastReadinessPollSteps = []time.Duration{50 * time.Millisecond, 100 * time.Millisecond, 250 * time.Millisecond, 500 * time.Millisecond}
	brokerTokenRefIDRe     = regexp.MustCompile(`^(?:agent-model-token-(?:(?:openrouter|openai|vertex|meta)-)?|agent-embedding-token-openai-)(octogee-[a-z0-9-]{1,64}-coach)$`)
	systemConfigCommitRe   = regexp.MustCompile(`^[a-f0-9]{40,64}$`)
)

func brokerTokenExpiryDirectory(openclawDir string) string {
	return filepath.Join(openclawDir, "secrets", "agent-model-token-expiry")
}

type brokerTokenExpiry struct {
	RefID     string `json:"refId"`
	ExpiresAt int64  `json:"expiresAt"`
}

type brokerTokenExpiryRecord struct {
	path   string
	expiry brokerTokenExpiry
}

func readBrokerTokenExpiryRecords(directory string, logFn func(string)) ([]brokerTokenExpiryRecord, error) {
	if logFn == nil {
		logFn = func(string) {}
	}
	entries, err := os.ReadDir(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []brokerTokenExpiryRecord
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		full := filepath.Join(directory, e.Name())
		raw, err := os.ReadFile(full)
		var rec brokerTokenExpiry
		if err == nil {
			err = json.Unmarshal(raw, &rec)
		}
		if err == nil && (!brokerTokenRefIDRe.MatchString(rec.RefID) || rec.ExpiresAt <= 0) {
			err = errors.New("invalid expiry metadata")
		}
		if err != nil {
			logFn(fmt.Sprintf("[agent-model-token] ⚠ ignored malformed expiry metadata %s: %v", e.Name(), err))
			continue
		}
		out = append(out, brokerTokenExpiryRecord{path: full, expiry: rec})
	}
	return out, nil
}

func readBrokerTokenExpiries(directory string, logFn func(string)) []brokerTokenExpiry {
	records, err := readBrokerTokenExpiryRecords(directory, logFn)
	if err != nil {
		if logFn != nil {
			logFn(fmt.Sprintf("[agent-model-token] ⚠ expiry metadata read failed: %v", err))
		}
		return nil
	}
	out := make([]brokerTokenExpiry, 0, len(records))
	for _, r := range records {
		out = append(out, r.expiry)
	}
	return out
}

func removeBrokerTokenExpiriesForSlug(directory, slug string, logFn func(string)) error {
	records, err := readBrokerTokenExpiryRecords(directory, logFn)
	if err != nil {
		return err
	}
	for _, r := range records {
		m := brokerTokenRefIDRe.FindStringSubmatch(r.expiry.RefID)
		if len(m) != 2 || !sysconfig.AgentIDBelongsToSlug(m[1], slug) {
			continue
		}
		if err := os.Remove(r.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func HasMountedMarker(customersDir, slug string) bool {
	if !identity.IsValidUsername(slug) {
		return false
	}
	_, err := os.Stat(filepath.Join(customersDir, slug, MountedMarkerFile))
	return err == nil
}

func WriteMountedMarker(customersDir, slug string) error {
	if !identity.IsValidUsername(slug) {
		return errors.New("invalid slug")
	}
	return writeMigrationMarker(customersDir, slug, MountedMarkerFile, time.Now())
}

func writeMigrationMarker(customersDir, slug, rel string, now time.Time) error {
	path := filepath.Join(customersDir, slug, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	if fi, err := os.Lstat(filepath.Dir(path)); err != nil || !fi.IsDir() {
		return errors.New("invalid marker directory")
	}
	if err := atomicfile.WriteFileStrictAtomically(path, nil, 0600); err != nil {
		return err
	}
	return os.Chtimes(path, now, now)
}

func ClearMountedMarker(customersDir, slug string) {
	if !identity.IsValidUsername(slug) {
		return
	}
	_ = os.Remove(filepath.Join(customersDir, slug, MountedMarkerFile))
}

func IsMigratingInPinned(customersDir, slug string, ttlMs int64, nowMs int64) bool {
	if !identity.IsValidUsername(slug) {
		return false
	}
	stat, err := os.Lstat(filepath.Join(customersDir, slug, MigratingInPinFile))
	return err == nil && stat.Mode().IsRegular() && nowMs-stat.ModTime().UnixMilli() < ttlMs
}

func WriteMigratingInPin(customersDir, slug string, nowMs int64) error {
	if !identity.IsValidUsername(slug) {
		return errors.New("invalid slug")
	}
	return writeMigrationMarker(customersDir, slug, MigratingInPinFile, time.UnixMilli(nowMs))
}

func clearMigratingInPin(customersDir, slug string) error {
	if !identity.IsValidUsername(slug) {
		return nil
	}
	receipt, err := publicationFile(filepath.Dir(customersDir), slug, finishedImportFile)
	if err != nil {
		return err
	}
	if err := os.Remove(receipt); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	err = os.Remove(filepath.Join(customersDir, slug, MigratingInPinFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func ListLocalUserDirs(customersDir string) []string {
	entries, err := os.ReadDir(customersDir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() || !identity.IsValidUsername(e.Name()) {
			continue
		}
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out
}

func ListMigratingInSlugs(customersDir string, nowMs int64) []string {
	var out []string
	for _, slug := range ListLocalUserDirs(customersDir) {
		if IsMigratingInPinned(customersDir, slug, MigratingInPinTTLMs, nowMs) {
			out = append(out, slug)
		}
	}
	return out
}

func PendingCloneAppliedFingerprint(fp string) string {
	return pendingCloneFingerprintPrefix + fp
}

func PendingCloneOnlyStale(appliedFP, desiredFP string) bool {
	if !strings.HasPrefix(appliedFP, pendingCloneFingerprintPrefix) {
		return false
	}
	return strings.TrimPrefix(appliedFP, pendingCloneFingerprintPrefix) == desiredFP
}

const accountVerifyPendingSuffix = "!accounts-verify-pending"

func AccountVerifyAppliedFingerprint(fp string) string {
	return fp + accountVerifyPendingSuffix
}

func accountVerifyPendingFingerprint(appliedFP string) (string, bool) {
	return strings.CutSuffix(appliedFP, accountVerifyPendingSuffix)
}

func PendingImportOnlyStale(appliedFP, desiredFP string) bool {
	if !strings.HasPrefix(appliedFP, pendingImportFingerprintPrefix) {
		return false
	}
	return strings.TrimPrefix(appliedFP, pendingImportFingerprintPrefix) == desiredFP
}

type CloneRetryState struct {
	Attempts    int
	NextAtMs    int64
	Fingerprint string
}

type PermanentConfigPatchRetryState struct {
	NextAtMs    int64
	Fingerprint string
	Reason      string
}

func CloneRetryDelay(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	if attempts > len(cloneRetryDelays) {
		attempts = len(cloneRetryDelays)
	}
	return cloneRetryDelays[attempts-1]
}

func CloneRetryReady(prior *CloneRetryState, desiredFP string, nowMs int64) bool {
	if prior == nil || desiredFP != prior.Fingerprint {
		return true
	}
	return nowMs >= prior.NextAtMs
}

func PermanentConfigPatchRetryReady(prior *PermanentConfigPatchRetryState, desiredFP string, nowMs int64) bool {
	return prior == nil || desiredFP != prior.Fingerprint || nowMs >= prior.NextAtMs
}

func SelectStableContentStale(mounted []string, desired map[string]string, applied map[string]string, pending map[string]string) []string {
	mountedSet := make(map[string]bool, len(mounted))
	for _, s := range mounted {
		mountedSet[s] = true
	}
	for s := range pending {
		d, hasD := desired[s]
		if !mountedSet[s] || (hasD && d == applied[s]) {
			delete(pending, s)
		}
	}
	var stable []string
	for _, s := range mounted {
		fp, hasD := desired[s]
		if !hasD || fp == applied[s] {
			continue
		}
		if prev, ok := pending[s]; ok && prev == fp {
			stable = append(stable, s)
		} else {
			pending[s] = fp
		}
	}
	return stable
}

type BrokerTokenRefreshScheduler struct {
	rpc         GatewayRPCClient
	openclawDir string
	logFn       func(string)
	ctx         context.Context
	cancel      context.CancelFunc
	mu          sync.Mutex
	stopped     bool
	lastAt      time.Time
	retryNeeded bool
	wg          sync.WaitGroup
}

func StartBrokerTokenRefreshAfterGatewayReady(ctx context.Context, rpc GatewayRPCClient, openclawDir string, whenReady <-chan struct{}, logFn func(string)) *BrokerTokenRefreshScheduler {
	if logFn == nil {
		logFn = func(string) {}
	}
	schedCtx, cancel := context.WithCancel(ctx)
	s := &BrokerTokenRefreshScheduler{
		rpc:         rpc,
		openclawDir: openclawDir,
		logFn:       logFn,
		ctx:         schedCtx,
		cancel:      cancel,
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		select {
		case <-schedCtx.Done():
			return
		case <-whenReady:
		}
		for schedCtx.Err() == nil {
			delay := s.runOnce()
			t := time.NewTimer(delay)
			select {
			case <-schedCtx.Done():
				t.Stop()
				return
			case <-t.C:
			}
		}
	}()
	return s
}

func (s *BrokerTokenRefreshScheduler) runOnce() time.Duration {
	res, err := s.rpc.SecretsReload(s.ctx)
	if err != nil {
		s.logFn(fmt.Sprintf("[agent-model-token] refresh failed: %v; retrying in 60s", err))
		return BrokerTokenRefreshRetry
	}
	if !res.OK {
		s.logFn("[agent-model-token] secrets.reload did not acknowledge success; retrying in 60s")
		return BrokerTokenRefreshRetry
	}
	now := time.Now()
	if res.WarningCount > 0 {
		s.logFn(fmt.Sprintf("[agent-model-token] secrets.reload completed with %d warning(s); retrying soon", res.WarningCount))
		return BrokerTokenRefreshRetry
	}
	expDir := brokerTokenExpiryDirectory(s.openclawDir)
	dueAt := now.Add(BrokerTokenRefreshFallback)
	for _, exp := range readBrokerTokenExpiries(expDir, s.logFn) {
		cand := time.UnixMilli(exp.ExpiresAt).Add(-BrokerTokenRefreshSkew)
		if cand.After(now) && cand.Before(dueAt) {
			dueAt = cand
		}
	}
	d := time.Until(dueAt)
	if d < 0 {
		return 0
	}
	return d
}

func (s *BrokerTokenRefreshScheduler) Close() {
	s.cancel()
	s.wg.Wait()
}

type BrokerProfileReadiness struct {
	Settled    bool
	Superseded bool
	Deferred   []string
	Reason     string
	Skipped    bool
}

type BrokerProfileSweeper struct {
	mu                    sync.Mutex
	openclawDir           string
	rpc                   GatewayRPCClient
	lookupEnv             func(string) string
	readAssignedSlugs     func(context.Context) ([]string, error)
	arriving              func(string) bool
	logFn                 func(string)
	reloadPending         bool
	supersededSince       time.Time
	settled               bool
	lastReloadError       string
	lastDeferredSignature string
	hasDeferredSignature  bool
}

func NewBrokerProfileSweeper(
	openclawDir string,
	rpc GatewayRPCClient,
	lookupEnv func(string) string,
	readAssignedSlugs func(context.Context) ([]string, error),
	arriving func(string) bool,
	logFn func(string),
) *BrokerProfileSweeper {
	if lookupEnv == nil {
		lookupEnv = os.Getenv
	}
	if logFn == nil {
		logFn = func(string) {}
	}
	return &BrokerProfileSweeper{
		openclawDir:       openclawDir,
		rpc:               rpc,
		lookupEnv:         lookupEnv,
		readAssignedSlugs: readAssignedSlugs,
		arriving:          arriving,
		logFn:             logFn,
	}
}

func profileOptions(root string, lookup func(string) string, logFn func(string), rpc GatewayRPCClient) prebootconfig.BrokerProfileSweepOptions {
	catOpts := prebootconfig.PlatformBrokerCatalogOpts(lookup)
	return prebootconfig.BrokerProfileSweepOptions{
		AgentsDir:  filepath.Join(root, "agents"),
		OpenRouter: catOpts.OpenRouter,
		OpenAI:     catOpts.OpenAI,
		Meta:       catOpts.Meta,
		Vertex:     catOpts.Vertex,
		LogFn:      logFn,
		// Runtime writes belong to the roster-aware gateway plugin. Send
		// only agent IDs, once per agent even for multiple broker providers.
		SecretsApply: func(ctx context.Context, plan prebootconfig.OpenClawSecretsPlan) error {
			ids := make([]string, 0, len(plan.Targets))
			seen := make(map[string]bool)
			for _, target := range plan.Targets {
				if !seen[target.AgentID] {
					seen[target.AgentID] = true
					ids = append(ids, target.AgentID)
				}
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if rpc == nil || rpc.BrokerProfilesMaterialize(ctx, ids) != nil {
				// Preserve per-agent fallback for a refused batch without
				// forwarding the gateway's response text to the sweep log.
				return &prebootconfig.OpenClawSecretsApplyError{Message: "broker profile materialization not confirmed"}
			}
			return nil
		},
	}
}

func (s *BrokerProfileSweeper) retry(ctx context.Context, isolated bool, whenReady <-chan struct{}) BrokerProfileReadiness {
	// Isolated launch and the auxiliary runners start in parallel. The
	// configured coach can still be a temporary seed, and a sweep writes
	// catalogs before the gateway can refuse an unrostered agent. Leave
	// initial materialization and retries to waitGatewayReady after healthz.
	if isolated {
		select {
		case <-whenReady:
		default:
			return BrokerProfileReadiness{Skipped: true}
		}
	}
	return s.SweepOnce(ctx)
}

func (s *BrokerProfileSweeper) run(ctx context.Context, isolated bool, whenReady <-chan struct{}, setSettled func(bool)) {
	for {
		res := s.retry(ctx, isolated, whenReady)
		if !res.Skipped {
			setSettled(res.Settled)
		}
		delay := BrokerProfileRetryInterval
		if res.Superseded {
			delay = BrokerProfileReloadRetryInterval
		}
		if sleepCtx(ctx, delay) != nil {
			return
		}
	}
}

// OpenClaw answers every failed reload with the same UNAVAILABLE error. A config write that is applied
// during the reload supersedes it, and then activates the new secrets itself.
// OpenClaw reports the write as applied only after that.
func (s *BrokerProfileSweeper) reloadSecrets(ctx context.Context) (superseded bool, err error) {
	before, beforeErr := s.rpc.ConfigGet(ctx)
	res, err := s.rpc.SecretsReload(ctx)
	if err == nil && res.OK {
		return false, nil
	}
	if err == nil {
		return false, errors.New("secrets.reload failed")
	}
	var wire *OpenclawWireError
	if !errors.As(err, &wire) || wire.Code != "rpc-error" || wire.ServerCode != "UNAVAILABLE" {
		return false, err
	}
	after, afterErr := s.rpc.ConfigGet(ctx)
	for _, cfg := range []ConfigGetResult{before, after} {
		if cfg.ConfigRevisionHash == "" || cfg.AppliedConfigHash == "" {
			return false, err
		}
	}
	idle := before.AppliedConfigHash == before.ConfigRevisionHash && after.AppliedConfigHash == before.AppliedConfigHash && after.ConfigRevisionHash == before.ConfigRevisionHash
	return beforeErr == nil && afterErr == nil && !idle, err
}

func (s *BrokerProfileSweeper) SweepOnce(ctx context.Context) BrokerProfileReadiness {
	res := s.sweep(ctx)
	s.mu.Lock()
	s.settled = res.Settled
	s.mu.Unlock()
	return res
}

func (s *BrokerProfileSweeper) sweep(ctx context.Context) BrokerProfileReadiness {
	cfgPath := strings.TrimSpace(s.lookupEnv("OPENCLAW_CONFIG_PATH"))
	if cfgPath == "" {
		cfgPath = filepath.Join(s.openclawDir, "openclaw.json")
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		s.logFn(fmt.Sprintf("[agent-model-token] post-boot sweep skipped — config unreadable: %v", err))
		return BrokerProfileReadiness{Settled: false, Reason: "config unreadable"}
	}
	var cfg map[string]any
	if json.Unmarshal(raw, &cfg) != nil || cfg == nil {
		return BrokerProfileReadiness{Settled: false, Reason: "config unreadable"}
	}
	allIDs := sysconfig.AgentIDsFromConfigMap(cfg)
	assigned, assignedErr := s.readAssignedSlugs(ctx)
	var targetIDs []string
	for _, id := range allIDs {
		parsed := identity.ParseAgentID(id)
		if parsed.Kind != identity.AgentKindUnknown {
			if assignedErr == nil && !slices.Contains(assigned, parsed.Username) {
				continue
			}
			// An unfinished mount still writes these agents, and no one uses them yet.
			if s.arriving != nil && s.arriving(parsed.Username) {
				continue
			}
		}
		targetIDs = append(targetIDs, id)
	}
	res := prebootconfig.MaterializeBrokerProfilesForAgents(ctx, targetIDs, profileOptions(s.openclawDir, s.lookupEnv, s.logFn, s.rpc))
	s.mu.Lock()
	if res.Materialized > 0 {
		s.logFn(fmt.Sprintf("[agent-model-token] post-boot sweep materialized %d agent(s)", res.Materialized))
		if s.rpc != nil {
			s.reloadPending = true
		}
	}
	needReload := s.reloadPending && s.rpc != nil
	s.mu.Unlock()

	superseded := false
	if needReload {
		var err error
		superseded, err = s.reloadSecrets(ctx)
		s.mu.Lock()
		if err != nil {
			if msg := err.Error(); msg != s.lastReloadError {
				s.lastReloadError = msg
				s.logFn(fmt.Sprintf("[agent-model-token] active secret snapshot reload deferred — %s", msg))
			}
		} else {
			s.reloadPending = false
			s.lastReloadError = ""
			s.logFn("[agent-model-token] active secret snapshot reloaded after broker profile materialization")
		}
		if !superseded {
			s.supersededSince = time.Time{}
		} else if s.supersededSince.IsZero() {
			s.supersededSince = time.Now()
		}
		s.mu.Unlock()
	}

	sig := strings.Join(res.Deferred, ",")
	s.mu.Lock()
	if !s.hasDeferredSignature || sig != s.lastDeferredSignature {
		if len(res.Deferred) > 0 {
			s.logFn(fmt.Sprintf("[agent-model-token] broker profile still deferred for %s — %s", sig, res.DeferralReason))
		} else if s.hasDeferredSignature {
			s.logFn("[agent-model-token] broker profiles settled — every checked agent has its profile")
		}
		s.lastDeferredSignature = sig
		s.hasDeferredSignature = true
	}
	reloadSettled := !s.reloadPending || superseded && s.settled && time.Since(s.supersededSince) < BrokerProfileSupersededLimit
	s.mu.Unlock()

	reason := res.DeferralReason
	if reason == "" && !reloadSettled {
		reason = "active secret snapshot reload deferred"
	}
	return BrokerProfileReadiness{
		Settled:    len(res.Deferred) == 0 && reloadSettled,
		Superseded: superseded,
		Deferred:   res.Deferred,
		Reason:     reason,
	}
}

func nextReadinessPollDelay(attempt int, ceiling time.Duration) time.Duration {
	if attempt >= len(fastReadinessPollSteps) {
		attempt = len(fastReadinessPollSteps) - 1
	}
	d := fastReadinessPollSteps[attempt]
	if ceiling > 0 && d > ceiling {
		return ceiling
	}
	return d
}

func WaitForOpenClawHealthz(ctx context.Context, probeHealthz func(context.Context) bool, timeout time.Duration) error {
	deadline := time.Time{}
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}
	for attempt := 0; ; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if probeHealthz(ctx) {
			return nil
		}
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			return fmt.Errorf("OpenClaw healthz did not answer within %dms", timeout.Milliseconds())
		}
		if err := sleepCtx(ctx, nextReadinessPollDelay(attempt, 1*time.Second)); err != nil {
			return err
		}
	}
}

func WaitForBrokerProfilesSettled(ctx context.Context, sweep func(context.Context) BrokerProfileReadiness, onSettled func(BrokerProfileReadiness)) error {
	for attempt := 0; ; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		res := sweep(ctx)
		if onSettled != nil {
			onSettled(res)
		}
		if res.Settled {
			return nil
		}
		if err := sleepCtx(ctx, nextReadinessPollDelay(attempt, 1*time.Second)); err != nil {
			return err
		}
	}
}

func DashboardBridgeReady(openclawDir, gatewayID string, required bool, nowMs int64) (bool, string) {
	if !required {
		return true, "not-required"
	}
	obs, err := ObserveDashboardControl(openclawDir, gatewayID, nowMs)
	if err != nil {
		return false, "invalid"
	}
	return obs.DashboardControlState == "ready", obs.DashboardControlState
}

func WaitForDashboardBridgeReady(ctx context.Context, openclawDir, gatewayID string, required bool, logFn func(string)) error {
	if !required {
		return nil
	}
	var lastState string
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		ready, state := DashboardBridgeReady(openclawDir, gatewayID, true, time.Now().UnixMilli())
		if ready {
			return nil
		}
		if state != lastState {
			lastState = state
			if logFn != nil {
				logFn(fmt.Sprintf("[fleet] waiting for Dashboard bridge capability handshake (state=%s)", state))
			}
		}
		if err := sleepCtx(ctx, 500*time.Millisecond); err != nil {
			return err
		}
	}
}

type FlushDeps struct {
	GatewayID       string
	GatewayClass    string
	BuilderSlug     string
	Isolated        bool
	OpenClawDir     string
	Broker          *ProvisionerBroker
	LookupEnv       func(string) string
	PersistProjects func(context.Context, string) error
	CheckpointWS    func(context.Context, string) error
	SyncPath        func(context.Context, string) error
	SyncBlobs       func(context.Context, string) error
	Log             func(string)
}

func CreateFleetControllerRequestedFlush(deps FlushDeps) func(ctx context.Context, slug, reason, expectedSystemConfigCommit string) (map[string]any, error) {
	return func(ctx context.Context, slug, reason, expectedCommit string) (map[string]any, error) {
		deps.Log(fmt.Sprintf("[fleet] controller-requested flush slug=%s reason=%s", slug, reason))
		if reason == "migration-converge" && expectedCommit == "" {
			return nil, fmt.Errorf("migration converge is missing expected system config commit for %s", slug)
		}
		nativeReturn := reason == "native-return"
		if nativeReturn && (!deps.Isolated || !identity.IsIsolatedGatewayClassValue(deps.GatewayClass) || deps.BuilderSlug != slug || expectedCommit != "") {
			return nil, errors.New("native return requires the configured user and a full-home checkpoint, not a config transfer")
		}
		sharedDurable := reason == "shared-durable-rebuild" && !deps.Isolated
		var syncSystemConfig func(context.Context) (string, error)
		// A Shared rebuild verifies the per-user remote revision initialized by
		// Fleet. Ordinary Shared flushes have no durable config step.
		if !nativeReturn && (sharedDurable || deps.BuilderSlug != "") {
			syncSystemConfig = func(callCtx context.Context) (string, error) {
				if !deps.Isolated {
					head, err := sysconfig.ReadDurableSystemConfigHeadForSlug(slug, sysconfig.AuditOptions{OpenClawDir: deps.OpenClawDir, LookupEnv: deps.LookupEnv})
					if err != nil {
						return "", err
					}
					if expectedCommit != "" && head != expectedCommit {
						return "", fmt.Errorf("durable system config head changed: expected %s, observed %s", expectedCommit, head)
					}
					return head, nil
				}
				res, err := sysconfig.SyncSystemConfigForSlug(slug, sysconfig.SyncOptions{
					OpenClawDir:          deps.OpenClawDir,
					ExpectedRemoteCommit: expectedCommit,
					LookupEnv:            deps.LookupEnv,
					Log:                  deps.Log,
				})
				if err != nil {
					return "", err
				}
				return res.AcceptedCommit, nil
			}
		} else if expectedCommit != "" {
			return nil, fmt.Errorf("converge fence rejected: this gateway holds no durable system config for %s", slug)
		}

		if reason == "migration-converge" {
			if syncSystemConfig == nil {
				return nil, fmt.Errorf("migration converge has no durable system config for %s", slug)
			}
			started := time.Now().UnixMilli()
			commit, err := syncSystemConfig(ctx)
			dur := time.Now().UnixMilli() - started
			stepStatus := "done"
			errMsg := ""
			if err != nil {
				stepStatus = "failed"
				errMsg = err.Error()
			}
			return map[string]any{
				"ok":                 err == nil,
				"durationMs":         dur,
				"systemConfigCommit": commit,
				"steps": []map[string]any{
					{"name": "system-config", "status": stepStatus, "error": errMsg, "durationMs": dur},
				},
			}, nil
		}

		strictWorkspace := reason == "builder-durable-rebuild"
		flushFilesFn := func(callCtx context.Context) error {
			pFn := deps.PersistProjects
			if strictWorkspace {
				pFn = deps.CheckpointWS
			}
			if strictWorkspace && pFn == nil {
				return errors.New("Builder workspace checkpoint is unavailable")
			}
			return prestopflush.FlushUserFiles(callCtx, deps.OpenClawDir, slug, pFn, deps.SyncPath)
		}
		var blobFn func(context.Context) error
		if deps.SyncBlobs != nil {
			blobFn = func(callCtx context.Context) error {
				return deps.SyncBlobs(callCtx, slug)
			}
		}
		result := prestopflush.RunGatewayPreStopFlush(ctx, prestopflush.GatewayPreStopFlushDeps{
			GatewayID:        deps.GatewayID,
			GatewayClass:     deps.GatewayClass,
			FlushFiles:       flushFilesFn,
			SyncBlobs:        blobFn,
			SyncSystemConfig: syncSystemConfig,
			Log:              deps.Log,
		})
		out := map[string]any{
			"ok":         result.OK,
			"durationMs": result.DurationMs,
			"steps":      result.Steps,
		}
		if result.SystemConfigCommit != "" {
			out["systemConfigCommit"] = result.SystemConfigCommit
		}
		if strictWorkspace && result.OK {
			out["workspaceCheckpoint"] = true
		}
		return out, nil
	}
}

type RuntimeTracker struct {
	mu                 sync.Mutex
	activeProvisioning int
	sleepReserved      bool
	sleepContended     bool
	globalProvisioning int
	slugProvisioning   map[string]int
	drainCond          *sync.Cond
	status             string
	mountedUsers       []string
	migratingInUsers   []string
}

func NewRuntimeTracker() *RuntimeTracker {
	rt := &RuntimeTracker{status: "booting"}
	rt.drainCond = sync.NewCond(&rt.mu)
	return rt
}

func (r *RuntimeTracker) BeginProvisioning() bool {
	return r.BeginSlugProvisioning("")
}

func (r *RuntimeTracker) FinishProvisioning() {
	r.mu.Lock()
	if r.globalProvisioning > 0 {
		r.globalProvisioning--
	}
	if r.activeProvisioning > 0 {
		r.activeProvisioning--
	}
	if r.activeProvisioning == 0 {
		r.drainCond.Broadcast()
	}
	r.mu.Unlock()
}

// Return false while isolated sleep owns the runtime. The next reconciliation
// can retry once the database and Mattermost have resumed.
func (r *RuntimeTracker) BeginSlugProvisioning(slug string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sleepReserved {
		r.sleepContended = true
		return false
	}
	if slug == "" {
		r.globalProvisioning++
	} else {
		if r.slugProvisioning == nil {
			r.slugProvisioning = make(map[string]int)
		}
		r.slugProvisioning[slug]++
	}
	r.activeProvisioning++
	return true
}

func (r *RuntimeTracker) FinishSlugProvisioning(slug string) {
	if slug == "" {
		r.FinishProvisioning()
		return
	}
	r.mu.Lock()
	if n := r.slugProvisioning[slug]; n > 1 {
		r.slugProvisioning[slug] = n - 1
	} else if n == 1 {
		delete(r.slugProvisioning, slug)
	}
	if r.activeProvisioning > 0 {
		r.activeProvisioning--
	}
	if r.activeProvisioning == 0 {
		r.drainCond.Broadcast()
	}
	r.mu.Unlock()
}

func (r *RuntimeTracker) ActiveProvisioningFor(slug string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.globalProvisioning + r.slugProvisioning[slug]
}

// Arriving reports that a mount or restore is running for a user who is not mounted.
func (r *RuntimeTracker) Arriving(slug string) bool {
	return r.ActiveProvisioningFor(slug) > 0 && !slices.Contains(r.MountedUsers(), slug)
}

func (r *RuntimeTracker) WaitForDrain() {
	r.mu.Lock()
	for r.activeProvisioning > 0 {
		r.drainCond.Wait()
	}
	r.mu.Unlock()
}

func (r *RuntimeTracker) ActiveProvisioning() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.activeProvisioning
}

func (r *RuntimeTracker) Status() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status
}

func (r *RuntimeTracker) SetStatus(s string) {
	r.mu.Lock()
	r.status = s
	r.mu.Unlock()
}

func (r *RuntimeTracker) SetMountedUsers(users []string) {
	r.mu.Lock()
	r.mountedUsers = append([]string(nil), users...)
	r.mu.Unlock()
}

func (r *RuntimeTracker) MountedUsers() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.mountedUsers...)
}

func (r *RuntimeTracker) MarkMounted(slug string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.mountedUsers {
		if s == slug {
			return
		}
	}
	r.mountedUsers = append(r.mountedUsers, slug)
}

func (r *RuntimeTracker) UnmarkMounted(slug string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.mountedUsers[:0]
	for _, s := range r.mountedUsers {
		if s != slug {
			out = append(out, s)
		}
	}
	r.mountedUsers = out
}

type LifecycleService struct {
	wakeCoach       wakeCoachProbes
	SyncProfiles    profileSyncFunc
	mountAnchorOps  runtimerestore.AnchorOps
	birthInit       func(context.Context, string, string) error
	readBirthAttr   func(int, string, []byte) (int, error)
	openSchemaAdmin func(context.Context, string) (runtimerestore.SchemaAdminDB, func(context.Context) error, error)
	mountProfiles   prebootconfig.BrokerProfileSweepOptions
	GatewayID       string
	GatewayClass    string
	OpenClawDir     string
	OpenClawConfig  string
	CustomersDir    string
	AgentsDir       string
	Isolated        bool
	BuilderSlug     string
	LookupEnv       func(string) string
	Broker          *ProvisionerBroker
	Gitea           *giteabroker.Client
	RPC             GatewayRPCClient
	ConfigCache     *ConfigCache
	Runtime         *RuntimeTracker
	ReadinessGate   *surgeopenclaw.ReadinessGate
	ProcessGate     *surgeopenclaw.Gate
	Log             func(string)

	dialOpenClawIdentity openClawIdentityDial
	configLock           configRWLock

	mu                        sync.Mutex
	reportedAnchors           [32]byte
	snapshotsByUID            map[string]*BrokerUserSnapshot
	snapshotsBySlug           map[string]*BrokerUserSnapshot
	appliedFP                 map[string]string
	appliedFPFile             string
	pendingContentFP          map[string]string
	desiredUsers              map[string]DesiredUser
	cloneRetry                map[string]*CloneRetryState
	permanentConfigPatchRetry map[string]*PermanentConfigPatchRetryState
	inFlightUIDs              map[string]bool
	inFlightSlugs             map[string]bool
	lastReconcileEnsureTime   map[string]time.Time
	contextTemplateDigest     map[string]string
	contextMaintainedAt       map[string]int64
	reconcileRunning          int
	reconcilePending          bool
	reconciledDesired         map[string]bool
	agentRosters              map[string][]string
}

func NewLifecycleService(
	gatewayID, gatewayClass, openclawDir string,
	isolated bool,
	builderSlug string,
	broker *ProvisionerBroker,
	rpc GatewayRPCClient,
	rt *RuntimeTracker,
	lookup func(string) string,
	logFn func(string),
) *LifecycleService {
	if lookup == nil {
		lookup = os.Getenv
	}
	if logFn == nil {
		logFn = func(string) {}
	}
	cfgPath := strings.TrimSpace(lookup("OPENCLAW_CONFIG_PATH"))
	if cfgPath == "" {
		cfgPath = filepath.Join(openclawDir, "openclaw.json")
	}
	appliedPath := filepath.Join(openclawDir, "applied-fingerprints.json")
	podUID := identity.CurrentPodUID(lookup)
	var procGate *surgeopenclaw.Gate
	if isolated {
		procGate = surgeopenclaw.NewGate(openclawDir, logFn)
	}
	return &LifecycleService{
		GatewayID:                 gatewayID,
		GatewayClass:              gatewayClass,
		OpenClawDir:               openclawDir,
		OpenClawConfig:            cfgPath,
		CustomersDir:              filepath.Join(openclawDir, "customers"),
		AgentsDir:                 filepath.Join(openclawDir, "agents"),
		Isolated:                  isolated,
		BuilderSlug:               builderSlug,
		LookupEnv:                 lookup,
		Broker:                    broker,
		Gitea:                     giteabroker.NewClient(giteabroker.ClientOptions{LookupEnv: lookup}),
		RPC:                       rpc,
		ConfigCache:               &ConfigCache{},
		mountAnchorOps:            runtimerestore.NodeAnchorOps{LookupEnv: lookup},
		mountProfiles:             profileOptions(openclawDir, lookup, logFn, rpc),
		Runtime:                   rt,
		ReadinessGate:             surgeopenclaw.NewReadinessGate(openclawDir, podUID),
		ProcessGate:               procGate,
		Log:                       logFn,
		snapshotsByUID:            make(map[string]*BrokerUserSnapshot),
		snapshotsBySlug:           make(map[string]*BrokerUserSnapshot),
		appliedFP:                 LoadAppliedFingerprints(appliedPath),
		appliedFPFile:             appliedPath,
		pendingContentFP:          make(map[string]string),
		desiredUsers:              make(map[string]DesiredUser),
		cloneRetry:                make(map[string]*CloneRetryState),
		permanentConfigPatchRetry: make(map[string]*PermanentConfigPatchRetryState),
		inFlightUIDs:              make(map[string]bool),
		inFlightSlugs:             make(map[string]bool),
		lastReconcileEnsureTime:   make(map[string]time.Time),
		contextTemplateDigest:     make(map[string]string),
		contextMaintainedAt:       make(map[string]int64),
		reconciledDesired:         make(map[string]bool),
		agentRosters:              make(map[string][]string),
	}
}

func (l *LifecycleService) SeedSnapshot(snap *BrokerUserSnapshot) {
	if snap == nil {
		return
	}
	l.mu.Lock()
	if l.snapshotsByUID == nil {
		l.snapshotsByUID = make(map[string]*BrokerUserSnapshot)
	}
	if l.snapshotsBySlug == nil {
		l.snapshotsBySlug = make(map[string]*BrokerUserSnapshot)
	}
	l.snapshotsByUID[snap.UID] = snap
	l.snapshotsBySlug[snap.Slug] = snap
	l.mu.Unlock()
}

func (l *LifecycleService) IsConfiguredUser(slug string) bool {
	return l.Isolated && l.BuilderSlug != "" && l.BuilderSlug == slug
}

func (l *LifecycleService) ConfiguredUserOverlayPresent(slug string) bool {
	if !l.IsConfiguredUser(slug) {
		return false
	}
	claim, err := identity.ReadUserClaim(l.OpenClawDir, l.GatewayID)
	if err != nil || claim == nil || claim.BuilderSlug != slug || claim.OverlayAppliedAt == nil {
		return false
	}
	return true
}

func (l *LifecycleService) GetMountObservedSlugs() []string {
	dirs := ListLocalUserDirs(l.CustomersDir)
	var out []string
	for _, slug := range dirs {
		if !HasMountedMarker(l.CustomersDir, slug) {
			continue
		}
		if l.Isolated {
			if !l.ConfiguredUserOverlayPresent(slug) {
				continue
			}
		} else if !UserDefaultAgentWiredInOpenClawConfig(l.OpenClawConfig, slug) {
			continue
		}
		if l.hasCanonicalWorkspace(context.Background(), slug) {
			out = append(out, slug)
		}
	}
	sort.Strings(out)
	return out
}

func (l *LifecycleService) GetEvictObservedSlugs() []string {
	nowMs := time.Now().UnixMilli()
	var out []string
	for _, slug := range ListLocalUserDirs(l.CustomersDir) {
		if IsMigratingInPinned(l.CustomersDir, slug, MigratingInPinTTLMs, nowMs) {
			continue
		}
		if l.IsConfiguredUser(slug) {
			continue
		}
		out = append(out, slug)
	}
	sort.Strings(out)
	return out
}

func (l *LifecycleService) ReadDesiredUsers(ctx context.Context) ([]string, error) {
	users, err := l.Broker.AssignedFullUsers(ctx, false)
	if err != nil {
		return nil, err
	}
	roster, err := l.Broker.Base.AssignmentRoster(ctx)
	if err != nil {
		return nil, err
	}
	desired, err := DesiredUsers(users, roster, l.SeedSnapshot)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	l.desiredUsers = desired
	slugs := make([]string, 0, len(desired))
	for s := range desired {
		slugs = append(slugs, s)
	}
	sort.Strings(slugs)
	l.mu.Unlock()
	return slugs, nil
}

func (l *LifecycleService) CanReconcile(ctx context.Context) (bool, error) {
	if !l.Isolated || l.ProcessGate == nil {
		return true, nil
	}
	state, err := l.ProcessGate.Read()
	if err != nil || state == nil {
		return false, nil
	}
	if state.Mode != "permitted" {
		return false, nil
	}
	podUID := strings.TrimSpace(l.LookupEnv("POD_UID"))
	normalNoMig := state.Role == "normal" && state.TerminalTarget == nil
	if normalNoMig && podUID != "" && state.PodUID != podUID {
		return false, nil
	}
	if normalNoMig && state.Phase != "running" {
		return false, nil
	}
	l.mu.Lock()
	_, assigned := l.desiredUsers[l.BuilderSlug]
	l.mu.Unlock()
	if !assigned {
		if _, err := l.ReadDesiredUsers(ctx); err == nil {
			l.mu.Lock()
			_, assigned = l.desiredUsers[l.BuilderSlug]
			l.mu.Unlock()
		}
	}
	return assigned, nil
}

func (l *LifecycleService) CanEnsureSlug(ctx context.Context, slug string) (bool, error) {
	l.mu.Lock()
	d, ok := l.desiredUsers[slug]
	l.mu.Unlock()
	if !ok || d.UID == "" {
		return false, fmt.Errorf("missing desired user UID for %s", slug)
	}
	roster, err := l.Broker.Base.AssignmentRoster(ctx)
	if err != nil {
		return false, err
	}
	for _, entry := range roster {
		if entry.UID == d.UID {
			return entry.State != "quiescing" && !entry.RestorePending, nil
		}
	}
	return false, fmt.Errorf("missing canonical assignment for %s", d.UID)
}

func (l *LifecycleService) recordApplied(slug, fp string) {
	if fp == "" {
		return
	}
	l.replaceApplied(slug, fp)
}

func (l *LifecycleService) replaceApplied(slug, fp string) {
	l.mu.Lock()
	if l.appliedFP == nil {
		l.appliedFP = make(map[string]string)
	}
	l.appliedFP[slug] = fp
	copied := make(map[string]string, len(l.appliedFP))
	for k, v := range l.appliedFP {
		copied[k] = v
	}
	l.mu.Unlock()
	if l.appliedFPFile != "" {
		if err := SaveAppliedFingerprints(l.appliedFPFile, copied); err != nil {
			l.Log(fmt.Sprintf("[reconcile] applied-fingerprint persist failed: %v", err))
		}
	}
}

func (l *LifecycleService) ReconcileOnce(ctx context.Context) error {
	allowed, err := l.CanReconcile(ctx)
	if err != nil || !allowed {
		return err
	}
	mounted := l.GetMountObservedSlugs()
	l.Runtime.SetMountedUsers(mounted)
	evictObserved := l.GetEvictObservedSlugs()
	desiredList, err := l.ReadDesiredUsers(ctx)
	if err != nil {
		return err
	}
	allowedAgain, err := l.CanReconcile(ctx)
	if err != nil || !allowedAgain {
		return err
	}

	desiredSet := make(map[string]bool, len(desiredList))
	for _, s := range desiredList {
		desiredSet[s] = true
	}
	mountedSet := make(map[string]bool, len(mounted))
	for _, s := range mounted {
		mountedSet[s] = true
	}

	l.mu.Lock()
	l.reconciledDesired = desiredSet
	desiredFPs := make(map[string]string, len(l.desiredUsers))
	for s, du := range l.desiredUsers {
		desiredFPs[s] = du.Fingerprint
	}
	stale := SelectStableContentStale(mounted, desiredFPs, l.appliedFP, l.pendingContentFP)
	staleSet := make(map[string]bool, len(stale))
	for _, s := range stale {
		staleSet[s] = true
	}
	nowMs := time.Now().UnixMilli()
	var createMounts, moveMounts, toEvict []string
	for _, s := range desiredList {
		if (mountedSet[s] && !staleSet[s]) || l.inFlightSlugs[s] {
			continue
		}
		du := l.desiredUsers[s]
		if !du.EnsureAllowed || !CloneRetryReady(l.cloneRetry[s], du.Fingerprint, nowMs) || !PermanentConfigPatchRetryReady(l.permanentConfigPatchRetry[s], du.Fingerprint, nowMs) {
			continue
		}
		if du.Lane == "create" {
			createMounts = append(createMounts, s)
		} else {
			moveMounts = append(moveMounts, s)
		}
	}
	for _, s := range evictObserved {
		if !desiredSet[s] && !l.inFlightSlugs[s] {
			toEvict = append(toEvict, s)
		}
	}
	l.mu.Unlock()

	toMount := append(createMounts, moveMounts...)
	l.cleanupStaleMigratingInPins(ctx, desiredSet, mountedSet, staleSet)
	l.maintainMountedContextFiles(ctx, desiredList, mountedSet, staleSet)
	defer l.detachDeletedProjects(ctx)
	// Fleet moves customer agents at cutover, but only the running isolated
	// owner can publish this home's gateway state and auxiliary stores.
	// Reconcile on assignment notification even if the user is already mounted.
	if l.Isolated && desiredSet[l.BuilderSlug] && mountedSet[l.BuilderSlug] {
		defer func() { l.mountFailure("isolated-anchor-report", l.reportServingAnchors(ctx)) }()
	}
	if len(toMount) == 0 && len(toEvict) == 0 {
		return nil
	}
	l.Log(fmt.Sprintf("[reconcile] %s: +%d mount / -%d evict", l.GatewayID, len(toMount), len(toEvict)))

	sem := make(chan struct{}, ReconcileMaxConcurrent)
	var wg sync.WaitGroup
	for _, slug := range toMount {
		l.mu.Lock()
		if l.inFlightSlugs[slug] {
			l.mu.Unlock()
			continue
		}
		l.inFlightSlugs[slug] = true
		l.mu.Unlock()
		wg.Add(1)
		go func(s string) {
			defer wg.Done()
			defer func() {
				l.mu.Lock()
				delete(l.inFlightSlugs, s)
				l.mu.Unlock()
			}()
			sem <- struct{}{}
			defer func() { <-sem }()
			l.ensureSlug(ctx, s)
		}(slug)
	}
	wg.Wait()

	for _, slug := range toEvict {
		if ctx.Err() != nil {
			break
		}
		if l.holdSharedPublication(ctx, slug) {
			continue
		}
		if !l.configLock.tryLock() {
			l.Log(fmt.Sprintf("[reconcile] %s: evict %s waits for a running config change", l.GatewayID, slug))
			break
		}
		err := l.evictSlugWithOptions(ctx, slug, func() error {
			if IsMigratingInPinned(l.CustomersDir, slug, MigratingInPinTTLMs, time.Now().UnixMilli()) {
				return staleSource
			}
			return nil
		}, true)
		l.configLock.unlock()
		if err != nil {
			l.Log(fmt.Sprintf("[reconcile] %s: evict %s failed: %v", l.GatewayID, slug, err))
		}
	}
	return nil
}

func (l *LifecycleService) ensureSlug(ctx context.Context, slug string) {
	if !l.Runtime.BeginSlugProvisioning(slug) {
		return
	}
	defer l.Runtime.FinishSlugProvisioning(slug)

	ok, err := l.CanEnsureSlug(ctx, slug)
	if err != nil || !ok {
		return
	}
	l.mu.Lock()
	du := l.desiredUsers[slug]
	l.mu.Unlock()

	if err := l.ConsumeRecoveredRuntimeReset(ctx, du.UID, slug); err != nil {
		l.Log(fmt.Sprintf("[reconcile] %s: ensure failed for %s: %v", l.GatewayID, slug, err))
		_ = l.Broker.RecordReconcileError(ctx, slug, err.Error())
		return
	}
	verified, err := l.settleImportedAccountVerification(ctx, du.UID, slug, du.Fingerprint)
	if err != nil {
		l.Log(fmt.Sprintf("[reconcile] %s: ensure failed for %s: %v", l.GatewayID, slug, err))
		_ = l.Broker.RecordReconcileError(ctx, slug, err.Error())
		return
	}
	if verified {
		_ = l.Broker.ClearReconcileError(ctx, slug)
		return
	}
	err = l.MountOrConvergeUser(ctx, du.UID, slug, du.Fingerprint)
	if pending, ok := errors.AsType[*pendingProjectClonesError](err); ok {
		err = l.settlePendingProjectClones(slug, du.Fingerprint, pending)
	}
	if err != nil {
		l.Log(fmt.Sprintf("[reconcile] %s: ensure failed for %s: %v", l.GatewayID, slug, err))
		if IsPermanentConfigPatchFailure(err) {
			l.mu.Lock()
			l.permanentConfigPatchRetry[slug] = &PermanentConfigPatchRetryState{
				Fingerprint: du.Fingerprint,
				NextAtMs:    time.Now().Add(60 * time.Second).UnixMilli(),
				Reason:      err.Error(),
			}
			l.mu.Unlock()
		}
		_ = l.Broker.RecordReconcileError(ctx, slug, err.Error())
		return
	}
	l.mu.Lock()
	delete(l.permanentConfigPatchRetry, slug)
	delete(l.cloneRetry, slug)
	l.mu.Unlock()
	_ = l.Broker.ClearReconcileError(ctx, slug)
	l.Log(fmt.Sprintf("[reconcile] %s: mounted %s", l.GatewayID, slug))
}

func (l *LifecycleService) settleImportedAccountVerification(ctx context.Context, uid, slug, desiredFP string) (bool, error) {
	l.mu.Lock()
	applied := l.appliedFP[slug]
	l.mu.Unlock()
	inner, pending := accountVerifyPendingFingerprint(applied)
	if !pending {
		return false, nil
	}
	matches, err := l.mattermostAccountsMatchMount(ctx, uid, slug)
	if err != nil {
		return false, err
	}
	if !matches {
		l.replaceApplied(slug, NeedsFullAttachFingerprint)
		l.Log(fmt.Sprintf("[reconcile] %s: Mattermost accounts differ from the mount; remounting", slug))
		return false, nil
	}
	if l.CustomersDir != "" {
		if err := clearMigratingInPin(l.CustomersDir, slug); err != nil {
			return false, err
		}
	}
	l.replaceApplied(slug, inner)
	l.Log(fmt.Sprintf("[reconcile] %s: Mattermost accounts match the mount", slug))
	return inner == desiredFP, nil
}

func (l *LifecycleService) mattermostAccountsMatchMount(ctx context.Context, uid, slug string) (bool, error) {
	snap, err := l.Broker.UserSnapshot(ctx, uid)
	if err != nil {
		return false, err
	}
	if snap == nil || snap.UID != uid || snap.Slug != slug {
		return false, fmt.Errorf("[reconcile] user snapshot unavailable for %s", slug)
	}
	expected, err := BuildMattermostAccountsMap(slug, snap.CustomerMMUserID, snap.CoachToken, snap.ProjectAgents)
	if err != nil {
		return false, nil
	}
	cfg, err := l.RPC.ConfigGet(ctx)
	if err != nil {
		return false, err
	}
	accounts := asMap(asMap(asMap(asMap(cfg.Config)["channels"])["mattermost"])["accounts"])
	mmURL := ""
	if l.LookupEnv != nil {
		mmURL = l.LookupEnv("MM_URL")
	}
	patch := make(map[string]any, len(expected))
	for id, raw := range expected {
		account := maps.Clone(asMap(raw))
		if id == slug+"-coach" {
			account = mountedCoachAccount(cfg.Config, slug, *snap.CustomerMMUserID, snap.Channels, account)
		}
		delete(account, "botToken")
		account["baseUrl"] = mountedAccountBaseURL(cfg.Config, id, account, !l.Isolated, mmURL)
		patch[id] = account
	}
	maps.Copy(patch, StaleProjectAgentAccountNulls(cfg.Config, slug, slices.Collect(maps.Keys(expected))))
	encoded, err := json.Marshal(patch)
	if err != nil {
		return false, err
	}
	var desired any
	if err := json.Unmarshal(encoded, &desired); err != nil {
		return false, err
	}
	differences := mattermostAccountMountDifferences(accounts, asMap(desired))
	if len(differences) > 0 {
		l.Log(fmt.Sprintf("[reconcile] %s: Mattermost accounts differ from the mount at %s", slug, strings.Join(differences, ", ")))
	}
	return len(differences) == 0, nil
}

func mattermostAccountMountDifferences(accounts, patch map[string]any) []string {
	var differences []string
	for id, want := range patch {
		have, present := accounts[id]
		fields := asMap(want)
		switch {
		case want == nil && present, want != nil && !present:
			differences = append(differences, id)
		case fields != nil:
			for field, value := range fields {
				if !mergePatchValueAlreadyApplied(have, map[string]any{field: value}) {
					differences = append(differences, id+"."+field)
				}
			}
		}
	}
	sort.Strings(differences)
	return differences
}

func (l *LifecycleService) ConsumeRecoveredRuntimeReset(ctx context.Context, uid, slug string) error {
	snap, err := l.Broker.UserSnapshot(ctx, uid)
	if err != nil {
		return err
	}
	if snap == nil {
		return fmt.Errorf("[runtime-reset:%s] assigned user snapshot unavailable", slug)
	}
	if snap.RuntimeReset == nil {
		return nil
	}
	marker := snap.RuntimeReset
	if snap.UID != uid || snap.Slug != slug || snap.GatewayID != l.GatewayID ||
		marker.UID != uid || marker.Slug != slug || marker.TargetGatewayID != l.GatewayID {
		return fmt.Errorf("[runtime-reset:%s] recovery marker identity fence changed", slug)
	}
	if err := l.Broker.AcknowledgeRuntimeReset(ctx, uid, marker.OperationID, marker.Generation); err != nil {
		return err
	}
	l.Log(fmt.Sprintf("[runtime-reset:%s] acknowledged %s generation %d", slug, marker.OperationID, marker.Generation))
	return nil
}

func (l *LifecycleService) MountOrConvergeUser(ctx context.Context, uid, slug, desiredFP string) (result error) {
	stage := "snapshot"
	defer func() { l.mountFailure(stage, result) }()
	l.mu.Lock()
	if l.inFlightUIDs[uid] {
		l.mu.Unlock()
		return fmt.Errorf("[add:%s] another mount is already in-flight for this uid", uid)
	}
	l.inFlightUIDs[uid] = true
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		delete(l.inFlightUIDs, uid)
		l.mu.Unlock()
	}()

	snap, err := l.Broker.UserSnapshot(ctx, uid)
	if err != nil {
		return err
	}
	if err := validateMount(snap, uid, slug, l.GatewayID); err != nil {
		return err
	}
	l.SeedSnapshot(snap)

	newUser := snap.Status != "complete"
	if newUser {
		stage = "admission"
		if err := l.Broker.SetProvisioningStatus(ctx, uid, "provisioning"); err != nil {
			return err
		}
		if err := l.Broker.Base.EnsureAgentIds(ctx, uid, []string{"octogee-" + slug + "-coach"}); err != nil {
			return err
		}
	}

	if snap.ProvisionedBy == "service" {
		stage = "service"
		if err := l.awaitServiceProvisioning(ctx, uid, slug); err != nil {
			return err
		}
		refreshed, err := l.Broker.UserSnapshot(ctx, uid)
		if err != nil {
			return err
		}
		if err := validateMount(refreshed, uid, slug, l.GatewayID); err != nil {
			return err
		}
		snap = refreshed
		l.SeedSnapshot(snap)
	}

	stage = "workspace"
	if l.Gitea != nil {
		if _, err := l.Gitea.EnsureHTTPToken(ctx, slug, giteabroker.EnsureTokenOptions{}); err != nil {
			return fmt.Errorf("[add:%s] git HTTP auth failed: %w", slug, err)
		}
	}
	pendingClones, err := l.ensureWorkspaceCheckouts(ctx, snap)
	if err != nil {
		return err
	}
	if err := l.applyContextFilePolicy(snap); err != nil {
		return err
	}
	stage = "membership"
	if snap.MMUserIDMissing() && snap.ProvisionedBy != "service" {
		if mmUpdate, err := l.Broker.Base.ProvisionMattermost(ctx, uid); err == nil {
			if err := l.Broker.Base.SetMattermostFields(ctx, uid, mmUpdate); err != nil {
				return err
			}
			refreshed, err := l.Broker.UserSnapshot(ctx, uid)
			if err != nil {
				return err
			}
			if err := validateMount(refreshed, uid, slug, l.GatewayID); err != nil {
				return err
			}
			snap = refreshed
			l.SeedSnapshot(snap)
		} else {
			return err
		}
	}
	if len(snap.ProjectAgents) > 0 {
		if err := l.Broker.ReconcileProjectAgentMembership(ctx, uid); err != nil {
			return err
		}
	}
	snap, err = l.projectMountSnapshot(ctx, snap, true)
	if err != nil {
		return err
	}
	pending, err := captureProjectBaselines(ctx, l.RPC, snap)
	if err != nil {
		return err
	}

	if err := l.applyUserMountConfigPatch(ctx, snap); err != nil {
		stage = ""
		return err
	}
	stage = "channel"
	if err := settleProjects(ctx, l.RPC, pending, l.Broker.ReportProjectAgentReadiness); err != nil {
		return err
	}

	healthy, err := l.WaitForAccountHealthy(ctx, slug, VerifyAccountTimeout)
	if err != nil {
		return err
	}
	if !healthy {
		return fmt.Errorf("[add:%s] channel did not reach running+connected within timeout", slug)
	}
	stage = "automation"
	if newUser || len(snap.AgentIDs) == 0 {
		if newUser {
			coachChan := ""
			for _, ch := range snap.Channels {
				if ch.Scope == "workspace" && ch.Kind == "coach-dm" {
					coachChan = ch.ChannelID
					break
				}
			}
			if coachChan != "" {
				if _, err := ProvisionDefaultAgentAutomation(ctx, l.RPC, slug, coachChan); err != nil {
					return err
				}
			}
		}
		if err := l.Broker.Base.EnsureAgentIds(ctx, uid, []string{"octogee-" + slug + "-coach"}); err != nil {
			return err
		}
		if err := l.Broker.SetProvisioningStatus(ctx, uid, "complete"); err != nil {
			return err
		}
	}
	stage = "publish"
	if err := WriteMountedMarker(l.CustomersDir, slug); err != nil {
		return err
	}
	if err := l.Broker.SetMounted(ctx, uid, true); err != nil {
		return err
	}
	if err := l.Broker.ReportProvisioned(ctx, uid, newUser); err != nil {
		return err
	}
	l.Runtime.MarkMounted(slug)
	if l.CustomersDir != "" {
		if err := clearMigratingInPin(l.CustomersDir, slug); err != nil {
			return err
		}
	}
	if len(pendingClones) > 0 {
		stage = ""
		l.replaceApplied(slug, PendingCloneAppliedFingerprint(SnapshotConfigFingerprint(snap)))
		return &pendingProjectClonesError{projects: pendingClones}
	}
	l.recordApplied(slug, SnapshotConfigFingerprint(snap))
	return nil
}

func (s *BrokerUserSnapshot) MMUserIDMissing() bool {
	return s.MattermostUserID == nil || *s.MattermostUserID == ""
}

func (l *LifecycleService) awaitServiceProvisioning(ctx context.Context, uid, slug string) error {
	deadline := time.Now().Add(ServiceProvisioningWait)
	for round := 0; ; round++ {
		ans, err := l.Broker.ProvisioningReadiness(ctx, uid)
		if err != nil {
			return err
		}
		if ans.Ready {
			return nil
		}
		if ans.Refused {
			return fmt.Errorf("[add:%s] provisioning refused: %s", slug, ans.Reason)
		}
		delay := time.Duration(1000*(1<<min(round, 4))) * time.Millisecond
		if retry := time.Duration(ans.RetryAfterMs) * time.Millisecond; retry > delay {
			delay = retry
		}
		if delay > 15*time.Second {
			delay = 15 * time.Second
		}
		if time.Now().Add(delay).After(deadline) {
			return fmt.Errorf("[add:%s] gave up waiting for provisioning service (%s)", slug, ans.Reason)
		}
		if err := sleepCtx(ctx, delay); err != nil {
			return err
		}
	}
}

func (l *LifecycleService) applyUserMountConfigPatch(ctx context.Context, snap *BrokerUserSnapshot) error {
	return l.applyRuntimeMountConfigPatch(ctx, snap, nil)
}

func (l *LifecycleService) applyRuntimeMountConfigPatch(ctx context.Context, snap *BrokerUserSnapshot, heldCurrent func() error) (result error) {
	stage := "projects"
	defer func() { l.mountFailure(stage, result) }()
	if heldCurrent != nil {
		if err := heldCurrent(); err != nil {
			return err
		}
	}
	if err := l.restoreMountedProjectAgents(ctx, snap, heldCurrent); err != nil {
		return err
	}
	if heldCurrent == nil {
		if err := l.convergeMountedProjectCoachInstructions(snap); err != nil {
			if errors.Is(err, errWorkspaceMutationLeaseBusy) {
				if l.Log != nil {
					l.Log(fmt.Sprintf("[context-files] %s: project-agent instruction convergence deferred (lease busy)", snap.Slug))
				}
			} else {
				return err
			}
		}
	}
	stage = "roster"
	mmAccounts, err := BuildMattermostAccountsMap(snap.Slug, snap.CustomerMMUserID, snap.CoachToken, snap.ProjectAgents)
	if err != nil {
		return err
	}
	agentID := "octogee-" + snap.Slug + "-coach"
	accountID := snap.Slug + "-coach"
	_ = os.MkdirAll(filepath.Join(l.AgentsDir, agentID, "agent"), 0o755)
	setSecrets := map[string]string{}
	if snap.CoachToken != "" {
		setSecrets[accountID] = snap.CoachToken
	}
	var removeSecrets []string
	keepProjIDs := make(map[string]bool)
	for _, pa := range snap.ProjectAgents {
		id := fmt.Sprintf("%s-proj-%s", snap.Slug, pa.ProjectID)
		if pa.Active() {
			setSecrets[id] = *pa.Token
			keepProjIDs[id] = true
			_ = os.MkdirAll(filepath.Join(l.AgentsDir, fmt.Sprintf("octogee-%s-proj-%s-coach", snap.Slug, pa.ProjectID), "agent"), 0o755)
		} else {
			removeSecrets = append(removeSecrets, id)
		}
	}
	if existingSecrets, err := mmsecrets.ReadSecrets(l.OpenClawDir); err == nil {
		for k := range existingSecrets {
			if strings.HasPrefix(k, snap.Slug+"-proj-") && !keepProjIDs[k] {
				removeSecrets = append(removeSecrets, k)
			}
		}
	}
	// An isolated retained config can still reference an archived coach's
	// secret. Unroute and stop it before removing its credential.
	var retiredSecrets []string
	reconcileArchives := heldCurrent == nil && l.IsConfiguredUser(snap.Slug) && len(snap.ArchivedProjectIDs) != 0
	if reconcileArchives {
		retiredSecrets, removeSecrets = removeSecrets, nil
	}
	secretsChanged, err := mmsecrets.UpdateMattermostAccountSecrets(ctx, l.OpenClawDir, mmsecrets.SecretChange{
		Set:    setSecrets,
		Remove: removeSecrets,
	})
	if err != nil {
		return err
	}

	modelRef := prebootconfig.DefaultUserAgentModelRef
	selection := modelconfig.Input{Slug: snap.Slug, Isolated: l.Isolated, Policy: snap.ResolvedPolicy, BuilderDefault: snap.BuilderAgentDefault, House: snap.FreeTierModelRef, System: snap.SystemConfig, Active: snap.BYOTActive}
	coachName := "Octo"
	coachEmoji := "🐙"
	if snap.CoachIdentity != nil {
		if n, _ := snap.CoachIdentity["name"].(string); n != "" {
			coachName = n
		}
		if e, _ := snap.CoachIdentity["emoji"].(string); e != "" {
			coachEmoji = e
		}
	}
	var memSearch map[string]any
	if prebootconfig.PlatformOpenAIEmbeddingsEnabled(l.LookupEnv) {
		memSearch = prebootconfig.PlatformOpenAIEmbeddingMemorySearch(agentID, l.LookupEnv)
	}
	coachEntry := BuildUserAgentEntry(
		snap.Slug,
		filepath.Join(l.CustomersDir, snap.Slug),
		filepath.Join(l.AgentsDir, agentID, "agent"),
		coachName,
		coachEmoji,
		modelRef,
		l.Isolated,
		l.Isolated,
		memSearch,
	)
	projEntries := BuildProjectAgentEntries(
		snap.Slug,
		filepath.Join(l.CustomersDir, snap.Slug),
		l.AgentsDir,
		snap.ProjectAgents,
		modelRef,
		l.Isolated,
		l.LookupEnv,
	)
	ownerEntries := append([]map[string]any{coachEntry}, projEntries...)
	bindings := BuildUserBindings(snap.Slug, snap.Channels, snap.ProjectAgents)
	if heldCurrent != nil && (l.Isolated || !disklessScope(snap, snap.RestoreWorkspaceCommits)) {
		for _, v := range mmAccounts {
			asMap(v)["enabled"] = false
		}
		if err := l.registerMountAgents(ctx, snap.Slug, ownerEntries, heldCurrent, mmAccounts); err != nil {
			return err
		}
	} else if !l.Isolated {
		ids := make([]string, 0, len(ownerEntries))
		for _, entry := range ownerEntries {
			id, _ := entry["id"].(string)
			if !sysconfig.AgentIDBelongsToSlug(id, snap.Slug) || slices.Contains(ids, id) {
				return errSharedMount
			}
			ids = append(ids, id)
		}
		slices.Sort(ids)
		if err := l.registerSharedAgents(ctx, snap, ownerEntries, ids, heldCurrent); err != nil {
			stage = ""
			return err
		}
		stage = "profiles"
		profiles := prebootconfig.MaterializeBrokerProfilesForAgents(ctx, ids, l.mountProfiles)
		if len(profiles.Deferred) > 0 {
			return errors.New("shared agent profiles unavailable")
		}
		secretsChanged = secretsChanged || profiles.Materialized > 0
		l.ConfigCache.Invalidate()
	}

	stage = "config"
	projectsModelRuntime := projectsUserModelRuntime(l.Isolated, snap)
	githubAgents := map[string]string{}
	for _, pa := range snap.ProjectAgents {
		if !l.Isolated || !pa.GithubBacked || !pa.Active() {
			continue
		}
		checkout := ""
		if l.githubCheckoutReady(ctx, snap, pa.ProjectID) {
			checkout = filepath.Join(l.CustomersDir, snap.Slug, "projects", pa.ProjectID)
		}
		githubAgents[fmt.Sprintf("octogee-%s-proj-%s-coach", snap.Slug, pa.ProjectID)] = checkout
	}
	_, err = ApplyConfigPatch(ctx, ApplyConfigPatchArgs{
		LogPrefix: fmt.Sprintf("[add:%s] ", snap.Slug),
		BuildPatch: func(current any) (any, error) {
			if heldCurrent != nil {
				if err := heldCurrent(); err != nil {
					return nil, err
				}
			}
			// The per-user mount guard spans activation. Revalidate after
			// config reads and on every retry before supplying credentials.
			if l.Isolated && heldCurrent == nil {
				if _, err := l.projectMountSnapshot(ctx, snap, false); err != nil {
					return nil, err
				}
			}
			preserved := PreserveMountedAgentModels(current, ownerEntries)
			placeGithubProjectAgents(current, preserved, githubAgents)
			selection.Mount(preserved)
			nextAgents := ReplaceUserAgentsInFullAgentList(current, snap.Slug, preserved)
			var rosterAny []any
			for _, a := range nextAgents {
				rosterAny = append(rosterAny, a)
			}
			slugFilter := ""
			if l.Isolated {
				slugFilter = snap.Slug
			}
			rostered := prebootconfig.GatewayAgentRoster(rosterAny, slugFilter, l.LookupEnv)
			rosteredMaps := make([]map[string]any, 0, len(rostered))
			for _, r := range rostered {
				if m, ok := r.(map[string]any); ok {
					rosteredMaps = append(rosteredMaps, m)
				}
			}
			if l.Isolated {
				safe := prebootconfig.BuildSafeDefaultAgent(l.LookupEnv)
				rosteredMaps = OrderIsolatedGatewayRoster(append(rosteredMaps, safe), agentID, SafeDefaultAgentID)
			}
			accountsPatch := make(map[string]any, len(mmAccounts))
			keepIDs := make([]string, 0, len(mmAccounts))
			for k, v := range mmAccounts {
				account := maps.Clone(asMap(v))
				if k == snap.Slug+"-coach" {
					account = mountedCoachAccount(current, snap.Slug, *snap.CustomerMMUserID, snap.Channels, account)
				}
				account["baseUrl"] = mountedAccountBaseURL(current, k, account, !l.Isolated, l.LookupEnv("MM_URL"))
				accountsPatch[k] = account
				keepIDs = append(keepIDs, k)
			}
			for k, v := range StaleProjectAgentAccountNulls(current, snap.Slug, keepIDs) {
				accountsPatch[k] = v
			}
			curBindings := asMap(current)["bindings"]
			mergedBindings := MergeUserBindings(curBindings, []string{snap.Slug}, bindings)
			agentsPatch := UserAgentRosterPatch(current, snap.Slug, rosteredMaps)
			agentsPatch["ownership"] = "explicit"
			mountEntries, _ := agentsPatch["entries"].(map[string]any)
			mattermostPatch := map[string]any{"accounts": accountsPatch}
			patch := map[string]any{
				"agents":   agentsPatch,
				"bindings": mergedBindings,
				"channels": map[string]any{"mattermost": mattermostPatch},
			}
			if l.Isolated {
				agentsPatch["defaults"] = map[string]any{"authInheritance": map[string]any{"agentId": SafeDefaultAgentID}}
				if _, set := asMap(asMap(current)["commands"])["ownerAllowFrom"]; !set {
					patch["commands"] = map[string]any{"ownerAllowFrom": []any{"mattermost:" + *snap.CustomerMMUserID}}
				}
				if heldCurrent == nil {
					mattermostPatch["enabled"] = true
				}
			}
			if projectsModelRuntime {
				mergePatchInto(patch, userModelRuntimePatch(current, snap.Slug, selection.SafeModelRef(), sharedUserOAuthCredential(snap), l.LookupEnv, mountEntries))
			}
			return patch, nil
		},
		BuildReplacePaths: func(current any) []string {
			paths := UserConfigAgentRosterReplacePaths(current, snap.Slug, []string{SafeDefaultAgentID})
			if projectsModelRuntime {
				paths = append(paths, "agents.defaults.model.fallbacks")
			}
			return paths
		},
	}, ApplyConfigPatchOptions{
		RPC:           l.RPC,
		Cache:         l.ConfigCache,
		Log:           l.Log,
		TotalDeadline: ConfigPatchDeadline,
	})
	if err != nil {
		return err
	}
	if reconcileArchives {
		if err := l.detachArchivedProjects(ctx, snap); err != nil {
			return err
		}
	}
	stage = "secrets"
	if len(retiredSecrets) > 0 {
		removed, err := mmsecrets.UpdateMattermostAccountSecrets(ctx, l.OpenClawDir, mmsecrets.SecretChange{Remove: retiredSecrets})
		if err != nil {
			return err
		}
		secretsChanged = secretsChanged || removed
	}
	if selection.SubscriptionProvider() != "" && l.SyncProfiles != nil {
		// A disconnected or expired subscription must not prevent the owner from
		// mounting the workspace and signing in again. Pushes require a match.
		if err := l.SyncProfiles(ctx, snap.Slug, ""); err != nil {
			return err
		}
		secretsChanged = true
	}
	// A previous mount may have persisted the profiles and then timed out
	// applying the config, before the live gateway acknowledged a reload.
	// Retry that acknowledgement before reporting a new project ready.
	if !l.Isolated && heldCurrent == nil && slices.ContainsFunc(snap.ProjectAgents, func(p BrokerProjectAgent) bool {
		return p.Active() && p.Status != nil && *p.Status == "provisioning" && p.ActivationID != nil && *p.ActivationID != ""
	}) {
		secretsChanged = true
	}
	if !secretsChanged {
		return nil
	}
	reload, err := l.RPC.SecretsReload(ctx)
	// Concurrent Shared mounts can supersede a reload with another config.patch.
	// Follow the latest applied revision once, never during a fenced restore.
	var wire *OpenclawWireError
	if !l.Isolated && heldCurrent == nil && errors.As(err, &wire) && wire.Code == "rpc-error" && wire.ServerCode == "UNAVAILABLE" {
		if _, err = waitAppliedConfig(ctx, l.RPC, true); err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		reload, err = l.RPC.SecretsReload(ctx)
	}
	if err != nil {
		return err
	}
	if !reload.OK {
		return errors.New("secrets.reload did not acknowledge success")
	}
	return nil
}

func (l *LifecycleService) WaitForAccountHealthy(ctx context.Context, slug string, timeout time.Duration) (bool, error) {
	deadline := time.Now().Add(timeout)
	accountID := slug + "-coach"
	for {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		statusRaw, err := l.RPC.ChannelsStatus(ctx)
		if err == nil {
			if mattermostAccountHealthy(statusRaw, accountID) {
				return true, nil
			}
		}
		if !time.Now().Before(deadline) {
			return false, nil
		}
		if err := sleepCtx(ctx, 1*time.Second); err != nil {
			return false, err
		}
	}
}

func (l *LifecycleService) evictSlug(ctx context.Context, slug string, current func() error) error {
	return l.evictSlugWithOptions(ctx, slug, current, false)
}

func (l *LifecycleService) evictSlugWithOptions(ctx context.Context, slug string, current func() error, removeDetachedAgents bool) error {
	if l.Isolated || l.RPC == nil || l.Runtime == nil || !l.beginEviction(slug) {
		return errRefuseStage
	}
	defer l.endEviction(slug)
	// A shared gateway may evict only after its slug binding is gone.
	// Recheck just this binding instead of loading every account and token.
	check := func() error {
		if err := current(); err != nil {
			return err
		}
		uid, err := l.Broker.Base.UIDForSlug(ctx, slug)
		if err != nil {
			return err
		}
		if uid != "" {
			return staleSource
		}
		return nil
	}
	l.Runtime.BeginSlugProvisioning(slug)
	defer l.Runtime.FinishSlugProvisioning(slug)
	if err := check(); err != nil {
		return err
	}
	if err := l.detachDepartingAgents(ctx, slug); err != nil {
		return err
	}
	if err := check(); err != nil {
		return err
	}
	if err := l.removeSlugConfig(ctx, slug); err != nil {
		return err
	}
	if err := check(); err != nil {
		return err
	}
	if removeDetachedAgents {
		// Remove local detached agent dirs before removing customers/<slug> so a
		// failed removal is retried by reconcile instead of leaving an orphan.
		if err := l.removeDetachedAgentDirs(slug); err != nil {
			return err
		}
	}
	if err := RemoveDepartedUserFileState(l.OpenClawDir, slug, l.Log); err != nil {
		return err
	}
	l.forgetEvicted(slug)
	return nil
}

func (l *LifecycleService) removeDetachedAgentDirs(slug string) error {
	if !identity.IsValidUsername(slug) {
		return errors.New("Invalid user slug")
	}
	agentsDir := filepath.Join(l.OpenClawDir, "agents")
	if err := runtimerestore.AssertUserStorePath(l.OpenClawDir, agentsDir); err != nil {
		return err
	}
	entries, err := os.ReadDir(agentsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		id := entry.Name()
		if !sysconfig.AgentIDBelongsToSlug(id, slug) {
			continue
		}
		if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing non-directory agent path for %s", slug)
		}
		path := filepath.Join(agentsDir, id)
		if err := runtimerestore.AssertUserStorePath(l.OpenClawDir, path); err != nil {
			return err
		}
		if err := os.RemoveAll(path); err != nil {
			return err
		}
	}
	return nil
}

func (l *LifecycleService) removeSlugConfig(ctx context.Context, slug string) error {
	_, err := ApplyConfigPatch(ctx, ApplyConfigPatchArgs{
		SkipIfAlreadyApplied: true,
		LogPrefix:            fmt.Sprintf("[remove:%s] ", slug),
		BuildPatch: func(current any) (any, error) {
			patch := BuildRemoveUserAccountsPatch(current, []string{slug})
			patch["bindings"] = MergeUserBindings(asMap(current)["bindings"], []string{slug}, nil)
			return patch, nil
		},
		BuildReplacePaths: func(current any) []string {
			return UserConfigReplacePaths(current, slug)
		},
	}, ApplyConfigPatchOptions{RPC: l.RPC, Cache: l.ConfigCache, Log: l.Log})
	return err
}

func (l *LifecycleService) cleanupStaleMigratingInPins(ctx context.Context, desiredSet, mountedSet, staleSet map[string]bool) {
	if l.CustomersDir == "" {
		return
	}
	nowMs := time.Now().UnixMilli()
	var cfg any
	var cfgLoaded, cfgFailed bool
	for _, slug := range ListLocalUserDirs(l.CustomersDir) {
		pinPath := filepath.Join(l.CustomersDir, slug, MigratingInPinFile)
		stat, err := os.Lstat(pinPath)
		if err != nil {
			continue
		}
		l.mu.Lock()
		busy := l.inFlightSlugs[slug]
		du, hasDesired := l.desiredUsers[slug]
		applied := l.appliedFP[slug]
		l.mu.Unlock()
		if busy || (l.Runtime != nil && l.Runtime.ActiveProvisioningFor(slug) > 0) {
			continue
		}
		if !stat.Mode().IsRegular() || nowMs-stat.ModTime().UnixMilli() >= MigratingInPinTTLMs {
			if err := clearMigratingInPin(l.CustomersDir, slug); err != nil && l.Log != nil {
				l.Log(fmt.Sprintf("[reconcile] %s: clear expired migrating-in pin for %s failed: %v", l.GatewayID, slug, err))
			}
			continue
		}
		_, verifyPending := accountVerifyPendingFingerprint(applied)
		if !desiredSet[slug] || !mountedSet[slug] || staleSet[slug] || !hasDesired || !du.EnsureAllowed || verifyPending {
			continue
		}
		if l.Broker == nil || l.Broker.Base == nil {
			continue
		}
		if ok, err := l.CanEnsureSlug(ctx, slug); err != nil || !ok {
			continue
		}
		if !l.coachAccountActive(ctx, slug, &cfg, &cfgLoaded, &cfgFailed) {
			continue
		}
		if err := clearMigratingInPin(l.CustomersDir, slug); err != nil && l.Log != nil {
			l.Log(fmt.Sprintf("[reconcile] %s: clear serving migrating-in pin for %s failed: %v", l.GatewayID, slug, err))
		}
	}
}

func (l *LifecycleService) coachAccountActive(ctx context.Context, slug string, cached *any, loaded, failed *bool) bool {
	if !*loaded && !*failed {
		if l.RPC != nil {
			res, err := l.RPC.ConfigGet(ctx)
			if err != nil {
				*failed = true
				return false
			}
			*cached = res.Config
			*loaded = true
		} else if l.OpenClawConfig != "" {
			raw, err := os.ReadFile(l.OpenClawConfig)
			if err != nil || json.Unmarshal(raw, cached) != nil {
				*failed = true
				return false
			}
			*loaded = true
		} else {
			*failed = true
			return false
		}
	}
	if *failed {
		return false
	}
	coach := asMap(mattermostAccounts(*cached)[slug+"-coach"])
	return coach != nil && coach["enabled"] != false
}

func (l *LifecycleService) forgetEvicted(slug string) {
	ClearMountedMarker(l.CustomersDir, slug)
	l.Runtime.UnmarkMounted(slug)
	l.mu.Lock()
	delete(l.appliedFP, slug)
	delete(l.pendingContentFP, slug)
	delete(l.cloneRetry, slug)
	delete(l.permanentConfigPatchRetry, slug)
	delete(l.agentRosters, slug)
	l.mu.Unlock()
	l.Log(fmt.Sprintf("[reconcile] %s: evicted %s", l.GatewayID, slug))
}

func (l *LifecycleService) StartReconcileLoop(ctx context.Context, readinessGate *surgeopenclaw.ReadinessGate, subscribe bool) func() {
	runCtx, cancel := context.WithCancel(ctx)
	interval := ReconcileDefaultInterval
	if subscribe {
		interval = ReconcileSubscribeRefreshInterval
	}
	wakeCh := make(chan struct{}, 1)
	wake := func() {
		select {
		case wakeCh <- struct{}{}:
		default:
		}
	}
	var wg sync.WaitGroup
	var workspaceWake func()
	if subscribe && l.Broker != nil && l.Isolated && strings.TrimSpace(l.LookupEnv("OPENCLAW_CONTROL_IDENTITY")) == "per-user" {
		dial := l.dialOpenClawIdentity
		if dial == nil {
			dial = perUserOpenClawIdentityDial(l.LookupEnv, l.Log)
		}
		reconciler := &workspaceAccessReconciler{read: l.Broker.WorkspaceAccess, dial: dial, log: l.Log}
		workspaceCh := make(chan struct{}, 1)
		workspaceWake = func() {
			select {
			case workspaceCh <- struct{}{}:
			default:
			}
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			reconciler.run(runCtx, readinessGate, workspaceCh)
		}()
	}
	var stopWatch func()
	if subscribe && l.Broker != nil {
		stopWatch = l.Broker.WatchAssignments(runCtx, wake, workspaceWake, l.Log)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for runCtx.Err() == nil {
			released, _ := readinessGate.Released()
			if released {
				break
			}
			if err := sleepCtx(runCtx, 250*time.Millisecond); err != nil {
				return
			}
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			if err := l.ReconcileOnce(runCtx); err != nil && runCtx.Err() == nil {
				l.mountFailure("assignment", err)
				l.Log(fmt.Sprintf("[reconcile] %s: tick failed: %v", l.GatewayID, err))
			}
			select {
			case <-runCtx.Done():
				return
			case <-wakeCh:
			case <-ticker.C:
			}
		}
	}()
	return func() {
		cancel()
		if stopWatch != nil {
			stopWatch()
		}
		wg.Wait()
	}
}

func OpenClawProcessReport(l *LifecycleService) map[string]any {
	if !l.Isolated || l.ProcessGate == nil {
		return nil
	}
	state, err := l.ProcessGate.Read()
	if err != nil || state == nil {
		return map[string]any{"state": "unavailable", "migrationId": nil}
	}
	prelaunch, err := IsolatedPrelaunchState(l, state)
	if err != nil {
		return map[string]any{"state": "unavailable", "migrationId": nil}
	}
	if prelaunch == "none" {
		if state.Mode != "held" || state.Phase != "held" || l.LookupEnv == nil || l.LookupEnv("OCTOGEE_DURABLE_REBUILD_HELD") != "true" {
			return nil
		}
		held, err := sysconfiglease.IsSystemConfigRuntimeProjection(l.OpenClawDir, l.BuilderSlug)
		if err != nil || !held {
			return nil
		}
		prelaunch = "held"
	}
	return map[string]any{
		"state":       prelaunch,
		"migrationId": nullableString(state.MigrationID),
	}
}

func nullableString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func IsolatedPrelaunchState(l *LifecycleService, observed *surgeopenclaw.GateState) (string, error) {
	if l.ProcessGate == nil || !l.ConfiguredUserOverlayPresent(l.BuilderSlug) {
		return "none", nil
	}
	state := observed
	if state == nil {
		var err error
		state, err = l.ProcessGate.Read()
		if err != nil {
			return "", err
		}
	}
	if state == nil || l.LookupEnv == nil || state.PodUID == "" || state.PodUID != identity.CurrentPodUID(l.LookupEnv) {
		return "", errFresh
	}
	if state.Mode == "held" {
		if state.PrelaunchPreparing {
			return "starting", nil
		}
		if state.Role == "target" && state.Slug == l.BuilderSlug && HasMountedMarker(l.CustomersDir, l.BuilderSlug) && l.hasCanonicalWorkspace(context.Background(), l.BuilderSlug) {
			return "hydrated", nil
		}
		return "held", nil
	}
	if state.Phase == "running" {
		return "serving", nil
	}
	return "starting", nil
}

func IsProjectedTokenFresh(tokenPath string, now func() time.Time) bool {
	if tokenPath == "" {
		return true
	}
	raw, err := os.ReadFile(tokenPath)
	if err != nil {
		return false
	}
	token := strings.TrimSpace(string(raw))
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return token != ""
	}
	payloadRaw, err := decodeBase64JWT(parts[1])
	if err != nil {
		return false
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if json.Unmarshal(payloadRaw, &claims) != nil || claims.Exp <= 0 {
		return false
	}
	return time.Unix(claims.Exp, 0).After(now())
}

func decodeBase64JWT(s string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
}

func ListExportPaths(openclawDir, slug string) ([]map[string]string, error) {
	if !identity.IsValidUsername(slug) {
		return nil, errors.New("invalid slug")
	}
	var sources []map[string]string
	for _, parent := range []string{"customers", "git-metadata", "customer-keys"} {
		rel := filepath.Join(parent, slug)
		info, err := os.Lstat(filepath.Join(openclawDir, rel))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		if info.IsDir() {
			sources = append(sources, map[string]string{"cwd": openclawDir, "path": rel})
		}
	}
	stateDir := openclawDir
	agentsRoot := filepath.Join(stateDir, "agents")
	if entries, err := os.ReadDir(agentsRoot); err == nil {
		for _, e := range entries {
			if e.IsDir() && sysconfig.AgentIDBelongsToSlug(e.Name(), slug) {
				rel := filepath.Join("agents", e.Name())
				sources = append(sources, map[string]string{"cwd": stateDir, "path": rel})
			}
		}
	}
	memRoot := filepath.Join(stateDir, "memory")
	if entries, err := os.ReadDir(memRoot); err == nil {
		for _, e := range entries {
			name := e.Name()
			if strings.HasPrefix(name, "octogee-"+slug+"-") && strings.HasSuffix(name, ".sqlite") {
				sources = append(sources, map[string]string{"cwd": stateDir, "path": filepath.Join("memory", name)})
			}
		}
	}
	return sources, nil
}

func PrepareImportDir(openclawDir, slug, mode string) (string, error) {
	if !identity.IsValidUsername(slug) {
		return "", errors.New("invalid slug")
	}
	if mode == "keys" {
		dir := filepath.Join(openclawDir, "customer-keys", slug)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
		return dir, nil
	}
	if err := os.MkdirAll(openclawDir, 0o755); err != nil {
		return "", err
	}
	return openclawDir, nil
}

func AssertHeldSourceNotFenced(lease *sysconfiglease.SyncLease) {
	if lease != nil {
		_ = lease.Release()
	}
}

var _ = runtimerestore.OpenClawStateRoot
var _ = http.StatusOK

func (m *MigrationHTTPState) clearInheritedMount(ctx context.Context) error {
	l := m.Lifecycle
	if l == nil || !l.ConfiguredUserOverlayPresent(l.BuilderSlug) || !HasMountedMarker(l.CustomersDir, l.BuilderSlug) {
		return nil
	}
	// The volume can outlive the pod. An inherited marker does not prove
	// the user has been attached to this held process. Never clear a marker
	// owned by an active transfer, a running child, or an unverified gate.
	check, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	state, err := m.processCommand(check, surgeopenclaw.MigrationRequest{Slug: l.BuilderSlug, TargetPodUID: m.LookupEnv("POD_UID")}, "status")
	if err != nil {
		return err
	}
	if state.Role != "normal" || state.Mode != "held" || state.Phase != "held" {
		return nil
	}
	marker := filepath.Join(l.CustomersDir, l.BuilderSlug, MountedMarkerFile)
	if err := runtimerestore.AssertUserStorePath(m.OpenClawDir, marker); err != nil {
		return err
	}
	if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	m.Runtime.UnmarkMounted(l.BuilderSlug)
	return nil
}

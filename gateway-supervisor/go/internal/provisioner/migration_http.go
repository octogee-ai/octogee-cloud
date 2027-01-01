package provisioner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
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
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/prestopflush"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/surgeopenclaw"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/transferarchive"
)

const (
	UserSystemConfigTransfer   = "configured-builder-system-config"
	ActivationManifestTransfer = "activation-manifest"
	DefaultRsyncPort           = 30873
)

var (
	rsyncCredentialRe         = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	validHexNonceRe           = regexp.MustCompile(`^[a-f0-9]{32}$`)
	migrationProgressPhaseRe  = regexp.MustCompile(`^[a-zA-Z0-9:-]{1,80}$`)
	migrationProgressSourceRe = regexp.MustCompile(`^[a-zA-Z0-9.-]{1,253}$`)
	certPemBlockRe            = regexp.MustCompile(`^-----BEGIN CERTIFICATE-----\n[A-Za-z0-9+/=\n]+-----END CERTIFICATE-----\n?$`)
)

type MigrationHTTPState struct {
	freshMu          sync.Mutex
	mu               sync.Mutex
	PublicKey        string
	GatewayID        string
	OpenClawDir      string
	LookupEnv        func(string) string
	Lifecycle        *LifecycleService
	RPC              GatewayRPCClient
	Runtime          *RuntimeTracker
	ReadinessGate    *surgeopenclaw.ReadinessGate
	ProcessGate      *surgeopenclaw.Gate
	FlushLocalState  func(context.Context, string, string, string) (map[string]any, error)
	ReadImportPermit func(context.Context, string) (string, error)
	WaitGatewayReady func(context.Context) error
	Log              func(string)

	finalCandidate  *finalTransferCandidate
	transferMu      sync.Mutex
	receiving       map[string]*rsyncImportSession
	slugBusy        map[string]bool
	podExclusive    bool
	transferMuxes   map[netip.AddrPort]*transferMux
	rsyncAttempts   map[transferScope]rsyncAttempt
	verifiedExports map[string]sourceExportReceipt
	chatMu          sync.Mutex
	chatHolds       map[string]*chatHold
	activeRelease   *activeSurgeRelease
}

type rsyncAttempt struct {
	Attempt int64
	ID      string
}

type activeSurgeRelease struct {
	MigrationID  string
	TargetPodUID string
	Cancelled    bool
	Done         chan struct{}
	Err          error
}

func NewMigrationHTTPState(
	gatewayID, publicKey, openclawDir string,
	lifecycle *LifecycleService,
	rpc GatewayRPCClient,
	rt *RuntimeTracker,
	readinessGate *surgeopenclaw.ReadinessGate,
	processGate *surgeopenclaw.Gate,
	flushFn func(context.Context, string, string, string) (map[string]any, error),
	permitFn func(context.Context, string) (string, error),
	waitReadyFn func(context.Context) error,
	lookup func(string) string,
	logFn func(string),
) *MigrationHTTPState {
	if lookup == nil {
		lookup = os.Getenv
	}
	if logFn == nil {
		logFn = func(string) {}
	}
	return &MigrationHTTPState{
		PublicKey:        publicKey,
		GatewayID:        gatewayID,
		OpenClawDir:      openclawDir,
		LookupEnv:        lookup,
		Lifecycle:        lifecycle,
		RPC:              rpc,
		Runtime:          rt,
		ReadinessGate:    readinessGate,
		ProcessGate:      processGate,
		FlushLocalState:  flushFn,
		ReadImportPermit: permitFn,
		WaitGatewayReady: waitReadyFn,
		Log:              logFn,
		receiving:        make(map[string]*rsyncImportSession),
		slugBusy:         make(map[string]bool),
		transferMuxes:    make(map[netip.AddrPort]*transferMux),
		rsyncAttempts:    make(map[transferScope]rsyncAttempt),
		verifiedExports:  make(map[string]sourceExportReceipt),
	}
}

func (m *MigrationHTTPState) verifyMigration(w http.ResponseWriter, r *http.Request, gatewayID string, scopeFn func(string, string) string, maxBytes int64) (*SignedMigrationEnvelope, bool) {
	return ParseAndVerifyMigrationBody(w, r, gatewayID, m.PublicKey, m.GatewayID, m.Log, scopeFn, maxBytes, nil)
}

func (m *MigrationHTTPState) isIsolatedGateway() bool {
	return m.Lifecycle != nil && m.Lifecycle.Isolated
}

func (m *MigrationHTTPState) tryLockSlug(slug string) bool {
	m.transferMu.Lock()
	defer m.transferMu.Unlock()
	if m.podExclusive || m.slugBusy[slug] {
		return false
	}
	if m.slugBusy == nil {
		m.slugBusy = make(map[string]bool)
	}
	m.slugBusy[slug] = true
	return true
}

func (m *MigrationHTTPState) unlockSlug(slug string) {
	m.transferMu.Lock()
	defer m.transferMu.Unlock()
	delete(m.slugBusy, slug)
}

func (m *MigrationHTTPState) tryLockPodExclusive() bool {
	m.transferMu.Lock()
	defer m.transferMu.Unlock()
	if m.podExclusive || len(m.slugBusy) > 0 {
		return false
	}
	m.podExclusive = true
	return true
}

func (m *MigrationHTTPState) unlockPodExclusive() {
	m.transferMu.Lock()
	defer m.transferMu.Unlock()
	m.podExclusive = false
}

func (m *MigrationHTTPState) tryLockOperation(slug string, podWide bool) bool {
	if podWide {
		return m.tryLockPodExclusive()
	}
	return m.tryLockSlug(slug)
}

func (m *MigrationHTTPState) unlockOperation(slug string, podWide bool) {
	if podWide {
		m.unlockPodExclusive()
		return
	}
	m.unlockSlug(slug)
}

type configLockWaiter struct {
	eligibility bool
	write       bool
	ch          chan struct{}
}

type configRWLock struct {
	hasEligibility bool
	mu             sync.Mutex
	readers        int
	writerActive   bool
	waiters        []configLockWaiter
}

func (l *configRWLock) rlock(ctx context.Context, eligibility bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	l.mu.Lock()
	if !l.writerActive && len(l.waiters) == 0 {
		l.readers++
		l.mu.Unlock()
		return nil
	}
	w := configLockWaiter{eligibility: eligibility, ch: make(chan struct{})}
	// Preserve arrival order if the writer ahead of us cancels.
	l.hasEligibility = l.hasEligibility || eligibility
	l.waiters = append(l.waiters, w)
	l.mu.Unlock()

	select {
	case <-w.ch:
		return nil
	case <-ctx.Done():
		l.mu.Lock()
		if !l.removeWaiterLocked(w.ch) {
			l.runlockLocked()
		}
		l.mu.Unlock()
		return ctx.Err()
	}
}

func (l *configRWLock) runlock() {
	l.mu.Lock()
	l.runlockLocked()
	l.mu.Unlock()
}

func (l *configRWLock) runlockLocked() {
	l.readers--
	if l.readers == 0 {
		l.wakeLocked()
	}
}

func (l *configRWLock) lock(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	l.mu.Lock()
	if !l.writerActive && l.readers == 0 && len(l.waiters) == 0 {
		l.writerActive = true
		l.mu.Unlock()
		return nil
	}
	w := configLockWaiter{write: true, ch: make(chan struct{})}
	l.waiters = append(l.waiters, w)
	l.mu.Unlock()

	select {
	case <-w.ch:
		return nil
	case <-ctx.Done():
		l.mu.Lock()
		if l.removeWaiterLocked(w.ch) {
			l.wakeLocked()
		} else {
			l.unlockLocked()
		}
		l.mu.Unlock()
		return ctx.Err()
	}
}

func (l *configRWLock) tryLock() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.writerActive || l.readers != 0 || len(l.waiters) != 0 {
		return false
	}
	l.writerActive = true
	return true
}

func (l *configRWLock) unlock() {
	l.mu.Lock()
	l.unlockLocked()
	l.mu.Unlock()
}

func (l *configRWLock) unlockLocked() {
	l.writerActive = false
	// Only a writer handing off the lock admits the short local eligibility
	// checks as a group. New arrivals cannot join them ahead of a waiting
	// writer. Other readers and writers keep their relative order.
	if l.hasEligibility {
		l.hasEligibility = false
		l.waiters = slices.DeleteFunc(l.waiters, func(w configLockWaiter) bool {
			if !w.eligibility {
				return false
			}
			l.readers++
			close(w.ch)
			return true
		})
	}
	l.wakeLocked()
}

func (l *configRWLock) removeWaiterLocked(ch chan struct{}) bool {
	for i, w := range l.waiters {
		if w.ch == ch {
			l.waiters = append(l.waiters[:i], l.waiters[i+1:]...)
			return true
		}
	}
	return false
}

func (l *configRWLock) wakeLocked() {
	if l.writerActive || len(l.waiters) == 0 {
		return
	}
	if l.waiters[0].write {
		if l.readers > 0 {
			return
		}
		w := l.waiters[0]
		l.waiters = l.waiters[1:]
		l.writerActive = true
		close(w.ch)
		return
	}
	for len(l.waiters) > 0 && !l.waiters[0].write {
		w := l.waiters[0]
		l.waiters = l.waiters[1:]
		l.readers++
		close(w.ch)
	}
}

func (m *MigrationHTTPState) rlockConfig(ctx context.Context, eligibility bool) error {
	if m.Lifecycle == nil {
		return errRefuseStage
	}
	return m.Lifecycle.configLock.rlock(ctx, eligibility)
}

func (m *MigrationHTTPState) runlockConfig() {
	m.Lifecycle.configLock.runlock()
}

func (m *MigrationHTTPState) lockConfig(ctx context.Context) error {
	if m.Lifecycle == nil {
		return errRefuseStage
	}
	return m.Lifecycle.configLock.lock(ctx)
}

func (m *MigrationHTTPState) unlockConfig() {
	m.Lifecycle.configLock.unlock()
}

func (m *MigrationHTTPState) getReceiving(slug string) *rsyncImportSession {
	m.transferMu.Lock()
	defer m.transferMu.Unlock()
	return m.receiving[slug]
}

func (m *MigrationHTTPState) setReceiving(slug string, s *rsyncImportSession) {
	m.transferMu.Lock()
	defer m.transferMu.Unlock()
	if s == nil {
		delete(m.receiving, slug)
		return
	}
	if m.receiving == nil {
		m.receiving = make(map[string]*rsyncImportSession)
	}
	m.receiving[slug] = s
}

func (m *MigrationHTTPState) clearReceivingIf(slug string, s *rsyncImportSession) bool {
	m.transferMu.Lock()
	defer m.transferMu.Unlock()
	if m.receiving[slug] != s {
		return false
	}
	delete(m.receiving, slug)
	return true
}

func (m *MigrationHTTPState) hasAnyReceiving() bool {
	m.transferMu.Lock()
	defer m.transferMu.Unlock()
	return len(m.receiving) > 0
}

func (m *MigrationHTTPState) hasReceivingFor(slug string, podWide bool) bool {
	m.transferMu.Lock()
	defer m.transferMu.Unlock()
	if podWide {
		return len(m.receiving) > 0
	}
	return m.receiving[slug] != nil
}

func (m *MigrationHTTPState) closeAllReceiving() {
	m.transferMu.Lock()
	sessions := make([]*rsyncImportSession, 0, len(m.receiving))
	for slug, s := range m.receiving {
		sessions = append(sessions, s)
		delete(m.receiving, slug)
	}
	m.transferMu.Unlock()
	for _, s := range sessions {
		if s != nil {
			s.close()
		}
	}
}

func (m *MigrationHTTPState) getVerifiedExport(slug string) (sourceExportReceipt, bool, error) {
	m.transferMu.Lock()
	defer m.transferMu.Unlock()
	if r, ok := m.verifiedExports[slug]; ok {
		return r.clone(), true, nil
	}
	if m.OpenClawDir == "" || m.GatewayID == "" || m.LookupEnv == nil {
		return sourceExportReceipt{}, false, nil
	}
	file, err := publicationFile(m.OpenClawDir, slug, verifiedExportFile)
	if err != nil {
		return sourceExportReceipt{}, false, err
	}
	var r sourceExportReceipt
	if err := readReceipt(file, &r); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return sourceExportReceipt{}, false, nil
		}
		var syntaxErr *json.SyntaxError
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &syntaxErr) || errors.As(err, &typeErr) {
			return sourceExportReceipt{}, false, nil
		}
		return sourceExportReceipt{}, false, err
	}
	if !r.valid() || r.Custody.GatewayID != m.GatewayID || r.Custody.PodUID != m.LookupEnv("POD_UID") {
		return sourceExportReceipt{}, false, nil
	}
	if m.verifiedExports == nil {
		m.verifiedExports = make(map[string]sourceExportReceipt)
	}
	m.verifiedExports[slug] = r.clone()
	return r.clone(), true, nil
}

func (m *MigrationHTTPState) setVerifiedExport(slug string, r sourceExportReceipt) error {
	if !r.valid() {
		return errRefuseStage
	}
	m.transferMu.Lock()
	defer m.transferMu.Unlock()
	if m.OpenClawDir != "" {
		file, err := publicationFile(m.OpenClawDir, slug, verifiedExportFile)
		if err != nil {
			return err
		}
		if err := writeReceipt(file, r); err != nil {
			return err
		}
	}
	if m.verifiedExports == nil {
		m.verifiedExports = make(map[string]sourceExportReceipt)
	}
	m.verifiedExports[slug] = r.clone()
	return nil
}

func (m *MigrationHTTPState) deleteVerifiedExport(slug string) error {
	m.transferMu.Lock()
	defer m.transferMu.Unlock()
	if m.OpenClawDir != "" {
		file, err := publicationFile(m.OpenClawDir, slug, verifiedExportFile)
		if err != nil {
			return err
		}
		if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	delete(m.verifiedExports, slug)
	return nil
}

func (m *MigrationHTTPState) openTransferSession(tmp, stage string, bind netip.AddrPort, source netip.Addr, credentials transferCredentials) (*transferListener, error) {
	if !bind.IsValid() {
		return nil, errors.New("invalid transfer parameters")
	}
	config, err := prepareSessionConfig(tmp, stage, credentials)
	if err != nil {
		return nil, err
	}
	l := newTransferListener(config, source, credentials)
	m.transferMu.Lock()
	defer m.transferMu.Unlock()
	if bind.Port() != 0 {
		if existing := m.transferMuxes[bind]; existing != nil && existing.addSession(l) {
			return l, nil
		}
	}
	var mux *transferMux
	onEmpty := func() {
		if bind.Port() == 0 {
			return
		}
		m.transferMu.Lock()
		if m.transferMuxes[bind] == mux {
			delete(m.transferMuxes, bind)
		}
		m.transferMu.Unlock()
	}
	mux, err = newTransferMux(bind, onEmpty)
	if err != nil {
		return nil, err
	}
	if !mux.addSession(l) {
		return nil, errors.New("transfer listener unavailable")
	}
	if bind.Port() != 0 {
		if m.transferMuxes == nil {
			m.transferMuxes = make(map[netip.AddrPort]*transferMux)
		}
		m.transferMuxes[bind] = mux
	}
	return l, nil
}

func (m *MigrationHTTPState) migrationImportBusyFor(slug string) bool {
	m.transferMu.Lock()
	defer m.transferMu.Unlock()
	if m.podExclusive {
		return true
	}
	if m.isIsolatedGateway() {
		return len(m.slugBusy) > 0 || len(m.receiving) > 0
	}
	return m.slugBusy[slug] || m.receiving[slug] != nil
}

func (m *MigrationHTTPState) hasQuietTargetImportState(slug string) bool {
	return m.Runtime != nil && !slices.Contains(m.Runtime.MountedUsers(), slug) && !m.migrationImportBusyFor(slug)
}

type activeSessionReader struct{ rpc GatewayRPCClient }

func (r activeSessionReader) ReadAgentSessions(ctx context.Context, _, agentID string) ([]prestopflush.AgentSession, error) {
	if r.rpc == nil {
		return nil, errors.New("gateway session activity unavailable")
	}
	active, err := r.rpc.ActiveSessions(ctx, agentID)
	if err != nil {
		return nil, err
	}
	sessions := make([]prestopflush.AgentSession, 0, len(active))
	for _, s := range active {
		sessions = append(sessions, prestopflush.AgentSession{Key: s.Key, Status: "running"})
	}
	return sessions, nil
}

func (m *MigrationHTTPState) HandleQuiesce(w http.ResponseWriter, r *http.Request, pathGW string) {
	env, ok := m.verifyMigration(w, r, pathGW, nil, 0)
	if !ok {
		return
	}
	// Resume uses this same per-user lock. A disconnected controller may
	// release its database claim before this handler actually returns.
	if !m.tryLockSlug(env.Slug) {
		busyImport(w)
		return
	}
	defer m.unlockSlug(env.Slug)
	calls, err := m.drainVoice(r.Context(), env.Slug, env.MigrationID)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "voice hold unavailable"})
		return
	}
	if calls != 0 {
		writeJSON(w, 200, map[string]any{"migrationId": env.MigrationID, "slug": env.Slug, "drained": false, "runningCount": calls})
		return
	}
	stopMM := true
	if v, ok := env.Parsed["stopMattermost"].(bool); ok {
		stopMM = v
	}
	timeoutMs := int64(60_000)
	if n, ok := jsonNumberFloat(env.Parsed["timeoutMs"]); ok && n > 0 {
		timeoutMs = int64(n)
	}
	if stopMM && env.Parsed["schedulerHandoff"] == true {
		if err := m.holdQuiescingScheduler(r.Context(), env); err != nil {
			writeJSON(w, 409, scheduleRow{"error": "scheduler hold failed", "message": err.Error(), "retryable": schedulerRetry(err)})
			return
		}
	}
	opts := prestopflush.QuiesceOptions{
		StateDir: m.OpenClawDir,
		Reader:   activeSessionReader{rpc: m.RPC},
		Timeout:  time.Duration(timeoutMs) * time.Millisecond,
		LogFn:    m.Log,
	}
	qRes, err := prestopflush.QuiesceUserSessions(r.Context(), env.Slug, opts)
	if err == nil && qRes.Drained && stopMM {
		if err := m.drainUserChat(r.Context(), env.Slug, env.MigrationID); err != nil {
			writeJSON(w, 500, map[string]string{"error": "channel quiescence not confirmed"})
			return
		}
		// A post can start a turn between the idle poll and the account stop.
		// Return busy immediately so the controller resumes this source and
		// retries after the reply, before exporting any state.
		opts.Timeout = 0
		qRes, err = prestopflush.QuiesceUserSessions(r.Context(), env.Slug, opts)
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "quiesce failed", "message": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"migrationId":  env.MigrationID,
		"slug":         env.Slug,
		"drained":      qRes.Drained,
		"runningCount": qRes.RunningCount,
	})
}

func (m *MigrationHTTPState) HandleFlush(w http.ResponseWriter, r *http.Request, pathGW string) {
	env, ok := m.verifyMigration(w, r, pathGW, nil, 0)
	if !ok {
		return
	}
	if m.FlushLocalState == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]any{"error": "flush not configured"})
		return
	}
	reason, _ := env.Parsed["reason"].(string)
	if reason == "" {
		reason = "controller"
	}
	expectedCommit, hasExpected := env.Parsed["expectedSystemConfigCommit"].(string)
	if reason == "migration-converge" {
		if !hasExpected || !systemConfigCommitRe.MatchString(expectedCommit) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid expectedSystemConfigCommit"})
			return
		}
	} else if _, exists := env.Parsed["expectedSystemConfigCommit"]; exists {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unexpected expectedSystemConfigCommit"})
		return
	}
	var surge *configuredSurge
	if reason == "migration-converge" && m.finalCandidate != nil && m.Lifecycle != nil && m.Lifecycle.IsConfiguredUser(env.Slug) {
		if !m.tryLockPodExclusive() {
			busyImport(w)
			return
		}
		defer m.unlockPodExclusive()
		var err error
		surge, err = m.surgeAuthority(r.Context(), transferScope{env.MigrationID, env.Slug, "converge"}, false, true)
		if err != nil || m.hasAnyReceiving() {
			busyImport(w)
			return
		}
	}
	if reason == "shared-durable-rebuild" || reason == "builder-durable-rebuild" {
		if err := m.checkpointColdTranscripts(r.Context(), env.Slug); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cold transcript checkpoint failed"})
			return
		}
	}
	res, err := m.FlushLocalState(r.Context(), env.Slug, reason, expectedCommit)
	if surge != nil && err == nil && res["ok"] == true {
		if res["systemConfigCommit"] != expectedCommit || surge.acceptCommit(r.Context(), expectedCommit) != nil {
			busyImport(w)
			return
		}
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "flush failed", "message": err.Error()})
		return
	}
	out := map[string]any{
		"migrationId": env.MigrationID,
		"slug":        env.Slug,
	}
	for k, v := range res {
		out[k] = v
	}
	status := http.StatusOK
	if okVal, _ := res["ok"].(bool); !okVal {
		status = http.StatusInternalServerError
	}
	writeJSON(w, status, out)
}

func (m *MigrationHTTPState) HandleVerify(w http.ResponseWriter, r *http.Request, pathGW string) {
	env, ok := m.verifyMigration(w, r, pathGW, nil, 0)
	if !ok {
		return
	}
	mode, _ := env.Parsed["configTransferMode"].(string)
	if mode != "" && mode != ActivationManifestTransfer && mode != UserSystemConfigTransfer {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid configTransferMode"})
		return
	}
	if mode == UserSystemConfigTransfer && (m.Lifecycle == nil || !m.Lifecycle.IsConfiguredUser(env.Slug)) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "configured user system config transfer requires the matching isolated gateway"})
		return
	}
	if mode == UserSystemConfigTransfer || (m.Lifecycle != nil && m.Lifecycle.Isolated && m.Lifecycle.IsConfiguredUser(env.Slug)) {
		checks := map[string]bool{
			"customerDir":              dirExists(filepath.Join(m.OpenClawDir, "customers", env.Slug)),
			"configuredBuilderOverlay": m.Lifecycle != nil && m.Lifecycle.ConfiguredUserOverlayPresent(env.Slug),
			"mountMarked":              HasMountedMarker(filepath.Join(m.OpenClawDir, "customers"), env.Slug),
			"workspaceGit":             m.Lifecycle.hasWorkspaceGitDir(env.Slug),
			"gitRemote":                m.Lifecycle.hasCanonicalWorkspace(r.Context(), env.Slug),
		}
		ready := true
		for _, v := range checks {
			if !v {
				ready = false
				break
			}
		}
		status := http.StatusOK
		if !ready {
			status = http.StatusConflict
		}
		report := map[string]any{
			"migrationId":        env.MigrationID,
			"slug":               env.Slug,
			"ready":              ready,
			"configTransferMode": UserSystemConfigTransfer,
			"checks":             checks,
		}
		if m.heldFresh(env.Slug) || m.freshProjection(surgeopenclaw.MigrationRequest{MigrationID: env.MigrationID, Slug: env.Slug}, 0) {
			if e := m.verifyFresh(r.Context(), env, report); e != nil {
				status = 409
				report["ready"] = false
			}
		}
		writeJSON(w, status, report)
		return
	}

	coachWired := UserDefaultAgentWiredInOpenClawConfig(filepath.Join(m.OpenClawDir, "openclaw.json"), env.Slug)
	mountMarked := HasMountedMarker(filepath.Join(m.OpenClawDir, "customers"), env.Slug)
	custDir := dirExists(filepath.Join(m.OpenClawDir, "customers", env.Slug))
	checks := map[string]bool{
		"customerDir": custDir,
		"coachWired":  coachWired,
		"mountMarked": mountMarked,
	}
	ready := custDir && coachWired && mountMarked
	status := http.StatusOK
	if !ready {
		status = http.StatusConflict
	}
	writeJSON(w, status, map[string]any{
		"migrationId": env.MigrationID,
		"slug":        env.Slug,
		"ready":       ready,
		"checks":      checks,
	})
}

func (m *MigrationHTTPState) HandleExportPaths(w http.ResponseWriter, r *http.Request, pathGW string) {
	env, ok := m.verifyMigration(w, r, pathGW, nil, 0)
	if !ok {
		return
	}
	mode, _ := env.Parsed["mode"].(string)
	if mode != "keys" && mode != "pre" && mode != "final" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid migration mode"})
		return
	}
	allSources, err := ListExportPaths(m.OpenClawDir, env.Slug)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "export-paths failed", "message": err.Error()})
		return
	}
	sources := filterExportSourcesForMode(allSources, env.Slug, mode)
	if len(sources) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "no export paths", "message": fmt.Sprintf("nothing to export for slug=%s mode=%s", env.Slug, mode)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"migrationId": env.MigrationID,
		"slug":        env.Slug,
		"sources":     sources,
	})
}

func filterExportSourcesForMode(all []map[string]string, slug, mode string) []map[string]string {
	var filtered []map[string]string
	for _, s := range all {
		if (mode == "keys") == (s["path"] == filepath.Join("customer-keys", slug)) {
			filtered = append(filtered, s)
		}
	}
	return filtered
}

func (m *MigrationHTTPState) HandleTargetImportHold(w http.ResponseWriter, r *http.Request, pathGW string) {
	env, ok := m.verifyMigration(w, r, pathGW, nil, 0)
	if !ok {
		return
	}
	nonce, _ := env.Parsed["nonce"].(string)
	if !validHexNonceRe.MatchString(nonce) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid target hold nonce"})
		return
	}
	if m.ReadImportPermit == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Migration target import hold unavailable"})
		return
	}
	permit, err := m.ReadImportPermit(r.Context(), env.Slug)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Migration target import hold unavailable"})
		return
	}
	if permit == "held" && m.hasQuietTargetImportState(env.Slug) {
		writeJSON(w, http.StatusOK, map[string]any{
			"migrationId": env.MigrationID,
			"slug":        env.Slug,
			"nonce":       nonce,
			"held":        true,
		})
		return
	}
	writeJSON(w, http.StatusConflict, map[string]any{"error": "Migration target import is not held"})
}

func (m *MigrationHTTPState) HandlePrepareImport(w http.ResponseWriter, r *http.Request, pathGW string) {
	env, ok := m.verifyMigration(w, r, pathGW, nil, 0)
	if !ok {
		return
	}
	mode, _ := env.Parsed["mode"].(string)
	if mode != "keys" && mode != "pre" && mode != "final" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid migration mode"})
		return
	}
	if m.ReadImportPermit != nil {
		if permit, err := m.ReadImportPermit(r.Context(), env.Slug); err != nil || permit != "permitted" {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "prepare-import failed", "message": "Migration target import is held"})
			return
		}
	}
	if _, err := PrepareImportDir(m.OpenClawDir, env.Slug, mode); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "prepare-import failed", "message": err.Error()})
		return
	}
	if mode != "keys" {
		_ = WriteMigratingInPin(filepath.Join(m.OpenClawDir, "customers"), env.Slug, time.Now().UnixMilli())
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"migrationId": env.MigrationID,
		"slug":        env.Slug,
		"imported":    true,
	})
}

func (m *MigrationHTTPState) HandleActivateImport(w http.ResponseWriter, r *http.Request, pathGW string) {
	env, ok := m.verifyMigration(w, r, pathGW, nil, 0)
	if !ok {
		return
	}
	// An activation request can resume only an existing validated journal.
	if m.finalCandidate == nil || m.Lifecycle == nil || m.Lifecycle.Isolated {
		incompleteImport(w)
		return
	}
	if !m.tryLockSlug(env.Slug) {
		busyImport(w)
		return
	}
	defer m.unlockSlug(env.Slug)
	if m.getReceiving(env.Slug) != nil {
		busyImport(w)
		return
	}
	if err := m.lockConfig(r.Context()); err != nil {
		busyImport(w)
		return
	}
	defer m.unlockConfig()
	scope := transferScope{env.MigrationID, env.Slug, "final"}
	d, err := m.openSharedDelivery(r.Context(), scope, m.finalCandidate.ops)
	if err != nil || d.tx == nil || d.publish(r.Context(), "", d.tx.Expedited) != nil {
		busyImport(w)
		return
	}
	transferRequest{transferScope: scope}.reply(w, true)
}

func (m *MigrationHTTPState) HandleUnmount(w http.ResponseWriter, r *http.Request, pathGW string) {
	env, ok := m.verifyMigration(w, r, pathGW, nil, 0)
	if !ok {
		return
	}
	podWide := m.isIsolatedGateway()
	if !m.tryLockOperation(env.Slug, podWide) {
		m.syncFailure("unmount-lock", errRefuseStage)
		busyImport(w)
		return
	}
	defer m.unlockOperation(env.Slug, podWide)
	if m.hasReceivingFor(env.Slug, podWide) {
		m.syncFailure("unmount-receiving", errRefuseStage)
		busyImport(w)
		return
	}
	if err := m.lockConfig(r.Context()); err != nil {
		m.syncFailure("unmount-config-lock", err)
		busyImport(w)
		return
	}
	defer m.unlockConfig()
	if _, confirming := env.Parsed["suspension"]; confirming {
		m.confirmSharedSuspension(w, r, env)
		return
	}
	if _, erasing := env.Parsed["agentStoreErasure"]; erasing {
		if err := m.deleteVerifiedExport(env.Slug); err != nil {
			busyImport(w)
			return
		}
		m.handleErasure(w, r, env)
		return
	}
	if m.finalCandidate == nil {
		m.syncFailure("unmount-no-final-candidate", errRefuseStage)
		busyImport(w)
		return
	}
	cancelled, err := m.rollbackIncoming(r.Context(), env.Slug, env.MigrationID)
	var wasMounted bool
	if err == nil && !cancelled {
		wasMounted, err = m.unmountSource(r.Context(), env.Slug, env.MigrationID)
	}
	if err == nil {
		err = m.deleteVerifiedExport(env.Slug)
	}
	if err != nil {
		busyImport(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"migrationId": env.MigrationID,
		"slug":        env.Slug,
		"unmounted":   wasMounted,
	})
}

func (m *MigrationHTTPState) HandleSchedulerReady(w http.ResponseWriter, r *http.Request, pathGW string) {
	if _, ok := m.verifyMigration(w, r, pathGW, nil, 0); !ok {
		return
	}
	if m.RPC == nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "scheduler readiness failed", "message": "rpc unavailable"})
		return
	}
	if _, err := m.RPC.ConfigGet(r.Context()); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "scheduler readiness failed", "message": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ready": true})
}

func (m *MigrationHTTPState) HandleMigrationProgress(w http.ResponseWriter, r *http.Request, pathGW string) {
	env, ok := m.verifyMigration(w, r, pathGW, nil, 0)
	if !ok {
		return
	}
	phase, _ := env.Parsed["phase"].(string)
	source, _ := env.Parsed["source"].(string)
	status, _ := env.Parsed["status"].(string)
	validStatuses := map[string]bool{"pending": true, "running": true, "done": true, "failed": true, "skipped": true}
	if !migrationProgressPhaseRe.MatchString(phase) || !migrationProgressSourceRe.MatchString(source) || !validStatuses[status] {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid migration progress"})
		return
	}
	m.Log(fmt.Sprintf("Migration %s slug=%s status=%s source=%s", phase, env.Slug, status, source))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (m *MigrationHTTPState) HandleResume(w http.ResponseWriter, r *http.Request, pathGW string) {
	env, ok := m.verifyMigration(w, r, pathGW, nil, 0)
	if !ok {
		return
	}
	if m.freshProjection(surgeopenclaw.MigrationRequest{MigrationID: env.MigrationID, Slug: env.Slug}, 0) {
		writeJSON(w, 409, map[string]any{"error": "Fresh Builder requires explicit activation"})
		return
	}
	role, _ := env.Parsed["role"].(string)
	if !slices.Contains([]string{"", "source", "target"}, role) {
		writeJSON(w, 400, map[string]string{"error": "invalid role"})
		return
	}
	podWide := m.isIsolatedGateway()
	if !m.tryLockOperation(env.Slug, podWide) {
		busyImport(w)
		return
	}
	defer m.unlockOperation(env.Slug, podWide)
	if m.hasReceivingFor(env.Slug, podWide) || m.Lifecycle == nil || m.RPC == nil {
		busyImport(w)
		return
	}
	if err := m.deleteVerifiedExport(env.Slug); err != nil {
		busyImport(w)
		return
	}
	if m.Lifecycle.Gitea != nil {
		if _, err := m.Lifecycle.Gitea.EnsureHTTPToken(r.Context(), env.Slug, giteabroker.EnsureTokenOptions{ForceRefresh: true}); err != nil {
			writeJSON(w, 500, map[string]string{"error": "source control unavailable"})
			return
		}
	}
	chat := m.chatHold(env.Slug)
	if err := chat.lock(r.Context()); err != nil {
		busyImport(w)
		return
	}
	defer chat.unlock()
	if err := m.lockConfig(r.Context()); err != nil {
		busyImport(w)
		return
	}
	defer m.unlockConfig()
	if role == "target" {
		uid, err := m.resumeAssigned(r.Context(), env.Slug, env.MigrationID, 0)
		if err != nil {
			busyImport(w)
			return
		}
		if err = m.Lifecycle.Broker.ReportProvisioned(r.Context(), uid, false); err != nil {
			writeJSON(w, 500, map[string]string{"error": "target readiness report failed"})
			return
		}
	} else {
		_, err := sourcetransferstage.SourceReceipt(m.OpenClawDir, env.Slug)
		switch {
		case err == nil:
			if m.finalCandidate == nil || chat.heldByOther(env.MigrationID) || m.resumeDetached(r.Context(), transferScope{env.MigrationID, env.Slug, "final"}, m.finalCandidate.ops, func() { chat.resumed(env.MigrationID) }) != nil {
				busyImport(w)
				return
			}
		case !errors.Is(err, os.ErrNotExist):
			busyImport(w)
			return
		case !chat.heldByOther(env.MigrationID):
			chat.resumed(env.MigrationID)
			if err := m.setUserChannels(r.Context(), env.Slug, true, nil); err != nil {
				writeJSON(w, 500, map[string]string{"error": "channel resume failed"})
				return
			}
		}
	}
	if claim := jobText(env.Parsed, "releaseScheduleFence"); role != "target" && claim != "" && !chat.heldByOther(env.MigrationID) {
		if err := m.releaseScheduleFence(r.Context(), env, claim); err != nil {
			writeJSON(w, 500, map[string]string{"error": "schedule resume failed"})
			return
		}
	}
	if _, err := m.voiceTransition(r.Context(), env.Slug, env.MigrationID, "resume"); err != nil {
		writeJSON(w, 500, map[string]string{"error": "voice resume failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"migrationId": env.MigrationID, "slug": env.Slug, "resumed": true})
}

func (m *MigrationHTTPState) HandleRestore(w http.ResponseWriter, r *http.Request, pathGW string) {
	env, ok := m.verifyMigration(w, r, pathGW, nil, 0)
	if !ok {
		return
	}
	uid, _ := env.Parsed["uid"].(string)
	if uid == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing uid"})
		return
	}
	rawSnap, okSnap := env.Parsed["snapshot"].(map[string]any)
	if !okSnap || rawSnap == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "snapshot mismatch"})
		return
	}
	if _, present := env.Parsed["freshRuntimeStores"]; present {
		d, err := parseFreshDispatch(env, rawSnap, m.GatewayID)
		if err != nil || r.URL.Path != "/resume-restore/"+m.GatewayID {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_fresh_runtime_store_restore"})
			return
		}
		result, err := m.restoreDispatched(r.Context(), d)
		if err != nil {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "fresh target restore not confirmed"})
			return
		}
		writeJSON(w, http.StatusOK, result)
		return
	}
	if strings.HasPrefix(env.MigrationID, "mig-builder-return-") {
		d, err := parseDisklessDispatch(env, rawSnap, m.GatewayID)
		if err != nil || r.URL.Path != "/resume-restore/"+m.GatewayID {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_diskless_return"})
			return
		}
		result, err := m.restoreDispatched(r.Context(), d)
		if err != nil {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "diskless return not confirmed"})
			return
		}
		writeJSON(w, http.StatusOK, result)
		return
	}
	snap, err := decodeBrokerUserSnapshot(rawSnap)
	if err != nil || snap == nil || snap.UID != uid || snap.Slug != env.Slug {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "snapshot mismatch"})
		return
	}
	if m.Lifecycle != nil {
		m.Lifecycle.SeedSnapshot(snap)
		if err := m.Lifecycle.MountOrConvergeUser(r.Context(), uid, env.Slug, ""); err != nil && !errors.Is(err, errProjectClonesPending) {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "restore failed", "message": err.Error()})
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"migrationId": env.MigrationID,
		"slug":        env.Slug,
		"restored":    true,
		"steps":       []string{},
	})
}

func (m *MigrationHTTPState) HandleSurgeProcessControl(op string, w http.ResponseWriter, r *http.Request, pathGW string) {
	rawBody, err := readLimitedRawBody(r, 0)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	var parsed map[string]any
	if json.Unmarshal([]byte(rawBody), &parsed) != nil || parsed == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing or invalid migrationId/slug/targetPodUid/receivingPodUid"})
		return
	}
	migID, _ := parsed["migrationId"].(string)
	slug, _ := parsed["slug"].(string)
	targetPodUID, _ := parsed["targetPodUid"].(string)
	recvPodUID, _ := parsed["receivingPodUid"].(string)
	inspect, inspectOK := parsed["inspectTarget"].(bool)
	reserve, reserveOK := parsed["reserveTarget"].(bool)
	_, hasInspect := parsed["inspectTarget"]
	_, hasReserve := parsed["reserveTarget"]
	if inspect && reserve || hasInspect && !inspectOK || hasReserve && !reserveOK || migID == "" || len(migID) > 512 || !identity.IsValidUsername(slug) || targetPodUID == "" || len(targetPodUID) > 512 || recvPodUID == "" || len(recvPodUID) > 512 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing or invalid migrationId/slug/targetPodUid/receivingPodUid"})
		return
	}
	if !VerifyFleetHTTPRequest(m.PublicKey, FleetHTTPRequest{
		Method:  r.Method,
		Path:    requestPathForSignature(r),
		JobID:   GatewayScopedJobID(migID, m.GatewayID),
		RawBody: rawBody,
	}, r.Header.Get(SignatureHeader), time.Now().UnixMilli()) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid signature"})
		return
	}
	if pathGW != "" && pathGW != m.GatewayID {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "gatewayId does not address this gateway"})
		return
	}
	ownPodUID := strings.TrimSpace(m.LookupEnv("POD_UID"))
	if ownPodUID == "" || recvPodUID != ownPodUID {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "OpenClaw process request receiving pod UID does not match this allocation"})
		return
	}
	if m.ProcessGate == nil || m.Lifecycle == nil || !m.Lifecycle.IsConfiguredUser(slug) || !m.Lifecycle.ConfiguredUserOverlayPresent(slug) && !m.heldFresh(slug) {
		writeJSON(w, 409, map[string]string{"error": "configured user OpenClaw process control is unavailable"})
		return
	}
	req := surgeopenclaw.MigrationRequest{MigrationID: migID, Slug: slug, TargetPodUID: targetPodUID}
	state, err := m.surgeControl(r.Context(), req, op, inspect, reserve)
	if err != nil {
		writeJSON(w, 409, map[string]string{"error": fmt.Sprintf("OpenClaw process %s failed", op)})
		return
	}
	resp := map[string]any{
		"migrationId":  migID,
		"slug":         slug,
		"targetPodUid": targetPodUID,
		"operation":    op,
		"role":         state.Role,
		"mode":         state.Mode,
		"phase":        state.Phase,
	}
	if state.Role == "target" && state.CompletionStarted != nil {
		resp["completionStarted"] = *state.CompletionStarted
	}
	writeJSON(w, http.StatusOK, resp)
}

func (m *MigrationHTTPState) HandleCompleteSurgeHandoff(w http.ResponseWriter, r *http.Request, pathGW string) {
	rawBody, err := readLimitedRawBody(r, 0)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	var parsed struct {
		MigrationID  string `json:"migrationId"`
		TargetPodUID string `json:"targetPodUid"`
	}
	if json.Unmarshal([]byte(rawBody), &parsed) != nil || parsed.MigrationID == "" || parsed.TargetPodUID == "" || len(parsed.TargetPodUID) > 128 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing or invalid migrationId/targetPodUid"})
		return
	}
	if !VerifyFleetHTTPRequest(m.PublicKey, FleetHTTPRequest{
		Method:  r.Method,
		Path:    requestPathForSignature(r),
		JobID:   GatewayScopedJobID(parsed.MigrationID, m.GatewayID),
		RawBody: rawBody,
	}, r.Header.Get(SignatureHeader), time.Now().UnixMilli()) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid signature"})
		return
	}
	if pathGW != "" && pathGW != m.GatewayID {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "gatewayId does not address this gateway"})
		return
	}
	if m.ReadinessGate == nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "surge readiness is not configured"})
		return
	}
	ownPodUID := strings.TrimSpace(m.LookupEnv("POD_UID"))
	if ownPodUID != "" && ownPodUID != parsed.TargetPodUID {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "surge readiness release failed", "message": "target pod UID mismatch"})
		return
	}
	if m.finalCandidate != nil && m.Lifecycle != nil && m.Lifecycle.Isolated {
		if !m.tryLockPodExclusive() {
			busyImport(w)
			return
		}
		defer m.unlockPodExclusive()
		m.freshMu.Lock()
		defer m.freshMu.Unlock()
		if m.hasAnyReceiving() || m.completeConfiguredSurge(r.Context(), parsed.MigrationID, parsed.TargetPodUID) != nil {
			busyImport(w)
			return
		}
	} else if err := m.ReadinessGate.Release(parsed.TargetPodUID); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "surge readiness release failed", "message": err.Error()})
		return
	}
	m.Log(fmt.Sprintf("[surge-handoff] readiness released targetPodUid=%s", parsed.TargetPodUID))
	writeJSON(w, http.StatusOK, map[string]any{"released": true, "targetPodUid": parsed.TargetPodUID})
}

func (m *MigrationHTTPState) HandleArchiveExport(w http.ResponseWriter, r *http.Request) {
	env, ok := m.verifyMigration(w, r, "", nil, 0)
	if !ok {
		return
	}
	mode, _ := env.Parsed["mode"].(string)
	if mode == "" {
		mode = "final"
	}
	if mode != "keys" && mode != "pre" && mode != "final" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid migration mode"})
		return
	}
	exportRoot, err := filepath.EvalSymlinks(m.OpenClawDir)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "archive export failed", "message": err.Error()})
		return
	}
	allSources, err := ListExportPaths(exportRoot, env.Slug)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "archive export failed", "message": err.Error()})
		return
	}
	selected := filterExportSourcesForMode(allSources, env.Slug, mode)
	if len(selected) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "no export paths"})
		return
	}
	archiveSources := make([]transferarchive.Source, 0, len(selected))
	for _, s := range selected {
		archiveSources = append(archiveSources, transferarchive.Source{Cwd: s["cwd"], Path: s["path"]})
	}
	var buf bytes.Buffer
	stats, err := transferarchive.Export(r.Context(), &buf, transferarchive.ExportOptions{
		Root:     exportRoot,
		Sources:  archiveSources,
		MaxBytes: 256 * 1024 * 1024,
		MaxFiles: 16384,
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "archive export failed", "message": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/zstd")
	w.Header().Set("X-Octogee-Archive-SHA256", stats.SHA256)
	w.Header().Set("X-Octogee-Archive-Files", fmt.Sprintf("%d", stats.Files))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func (m *MigrationHTTPState) HandleArchiveImport(w http.ResponseWriter, r *http.Request) {
	migID := r.Header.Get("X-Migration-Id")
	slug := r.Header.Get("X-Migration-Slug")
	if migID == "" || !identity.IsValidUsername(slug) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing X-Migration-Id or invalid X-Migration-Slug"})
		return
	}
	if !VerifyFleetHTTPRequest(m.PublicKey, FleetHTTPRequest{
		Method:  r.Method,
		Path:    requestPathForSignature(r),
		JobID:   GatewayScopedJobID(migID, m.GatewayID),
		RawBody: slug,
	}, r.Header.Get(SignatureHeader), time.Now().UnixMilli()) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid signature"})
		return
	}
	if m.ReadImportPermit != nil {
		if permit, err := m.ReadImportPermit(r.Context(), slug); err != nil || permit != "permitted" {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "Migration target import is held"})
			return
		}
	}
	_ = WriteMigratingInPin(filepath.Join(m.OpenClawDir, "customers"), slug, time.Now().UnixMilli())
	expectedSHA256 := strings.TrimSpace(r.Header.Get("X-Octogee-Archive-SHA256"))
	stats, err := transferarchive.Restore(r.Context(), r.Body, transferarchive.RestoreOptions{
		DestDir:        m.OpenClawDir,
		MaxBytes:       256 * 1024 * 1024,
		MaxFiles:       16384,
		ExpectedSHA256: expectedSHA256,
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "archive import failed", "message": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"migrationId":  migID,
		"slug":         slug,
		"imported":     true,
		"files":        stats.Files,
		"bytes":        stats.Bytes,
		"archiveBytes": stats.ArchiveBytes,
		"sha256":       stats.SHA256,
	})
}

func (m *MigrationHTTPState) HandleAgentImportDoctor(w http.ResponseWriter, r *http.Request, expectedToken string) {
	if expectedToken == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "agent import doctor is not configured"})
		return
	}
	authHeader := r.Header.Get("Authorization")
	presented := ""
	if strings.HasPrefix(authHeader, "Bearer ") {
		presented = strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
	}
	if !constantTimeEquals(presented, expectedToken) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "agent import doctor authentication failed"})
		return
	}
	rawBody, err := readLimitedRawBody(r, 2*1024*1024)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	var body map[string]any
	if json.Unmarshal([]byte(rawBody), &body) != nil || body == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "agent import doctor candidate is required"})
		return
	}
	candidate, ok := body["candidate"].(map[string]any)
	if !ok || candidate == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "agent import doctor candidate is required"})
		return
	}
	res, err := RunAgentImportDoctor(r.Context(), candidate, m.LookupEnv)
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error": "agent import doctor rejected the candidate",
			"code":  err.Error(),
		})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

var (
	doctorCredKeys = map[string]bool{
		"apikey": true, "authkey": true, "cookie": true, "credential": true,
		"credentials": true, "env": true, "key": true, "oauth": true,
		"passphrase": true, "password": true, "privatekey": true, "secret": true,
		"secrets": true, "sharedkey": true, "token": true,
	}
	doctorCredSuffixRe = regexp.MustCompile(`(?:token|secret|password|passwd|credential|credentials|cookie|authorization|authheader|oauth|bearer|auth|apikey|privatekey|accesskey|signingkey|encryptionkey|clientkey|webhookkey)$`)
)

func assertSecretFreeCandidate(v any, pathParts []string) error {
	switch val := v.(type) {
	case []any:
		for _, item := range val {
			if err := assertSecretFreeCandidate(item, pathParts); err != nil {
				return err
			}
		}
	case map[string]any:
		for k, child := range val {
			isReg := len(pathParts) == 2 && pathParts[1] == "entries" && (pathParts[0] == "plugins" || pathParts[0] == "skills")
			if !isReg {
				norm := strings.ToLower(strings.NewReplacer("-", "", "_", "").Replace(k))
				if doctorCredKeys[norm] || doctorCredSuffixRe.MatchString(norm) {
					return errors.New("agent import doctor candidate contains a credential-bearing path")
				}
			}
			if err := assertSecretFreeCandidate(child, append(pathParts, k)); err != nil {
				return err
			}
		}
	}
	return nil
}

func RunAgentImportDoctor(ctx context.Context, candidate map[string]any, lookup func(string) string) (map[string]any, error) {
	if err := assertSecretFreeCandidate(candidate, nil); err != nil {
		return nil, err
	}
	if lookup == nil {
		lookup = os.Getenv
	}
	tmpDir, err := os.MkdirTemp("", "octogee-agent-import-doctor-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	_ = os.Chmod(tmpDir, 0o700)
	cfgPath := filepath.Join(tmpDir, "openclaw.json")
	encoded, err := json.MarshalIndent(candidate, "", "  ")
	if err != nil {
		return nil, err
	}
	encoded = append(encoded, '\n')
	if err := atomicfile.WriteFileStrictAtomically(cfgPath, encoded, 0o600); err != nil {
		return nil, err
	}
	pathEnv := lookup("PATH")
	if pathEnv == "" {
		pathEnv = "/usr/local/bin:/usr/bin:/bin"
	}
	env := []string{
		"PATH=" + pathEnv,
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
		"HOME=" + tmpDir,
		"OPENCLAW_STATE_DIR=" + tmpDir,
		"OPENCLAW_CONFIG_DIR=" + tmpDir,
		"OPENCLAW_CONFIG_PATH=" + cfgPath,
		"OPENCLAW_DOCTOR_MODE=run",
		"NO_COLOR=1",
	}
	cmdBin := "openclaw"
	if v := ProbeOpenClawVersion("/usr/local/bin/openclaw"); v != "unknown" {
		cmdBin = "/usr/local/bin/openclaw"
	}
	ver := ProbeOpenClawVersion(cmdBin)
	docCmd := exec.CommandContext(ctx, cmdBin, "doctor", "--fix", "--non-interactive")
	docCmd.Env = env
	if err := docCmd.Run(); err != nil {
		diag := "doctor_spawn_failed"
		if docCmd.ProcessState != nil && docCmd.ProcessState.ExitCode() > 0 {
			diag = fmt.Sprintf("doctor_exit_%d", docCmd.ProcessState.ExitCode())
		}
		return map[string]any{
			"outcome":       "unsupported",
			"doctorVersion": ver,
			"changedPaths":  []string{},
			"diagnostics":   []string{diag},
		}, nil
	}
	valCmd := exec.CommandContext(ctx, cmdBin, "config", "validate")
	valCmd.Env = env
	if err := valCmd.Run(); err != nil {
		diag := "validate_spawn_failed"
		if valCmd.ProcessState != nil && valCmd.ProcessState.ExitCode() > 0 {
			diag = fmt.Sprintf("validate_exit_%d", valCmd.ProcessState.ExitCode())
		}
		return map[string]any{
			"outcome":       "unsupported",
			"doctorVersion": ver,
			"changedPaths":  []string{},
			"diagnostics":   []string{diag},
		}, nil
	}
	rawRepaired, err := os.ReadFile(cfgPath)
	if err != nil {
		return map[string]any{
			"outcome":       "failed",
			"doctorVersion": ver,
			"changedPaths":  []string{},
			"diagnostics":   []string{"doctor_output_invalid"},
		}, nil
	}
	var repaired map[string]any
	if json.Unmarshal(rawRepaired, &repaired) != nil || repaired == nil {
		return map[string]any{
			"outcome":       "failed",
			"doctorVersion": ver,
			"changedPaths":  []string{},
			"diagnostics":   []string{"doctor_output_invalid"},
		}, nil
	}
	if err := assertSecretFreeCandidate(repaired, nil); err != nil {
		return nil, err
	}
	changes := collectChangedPaths(candidate, repaired, "")
	outcome := "unchanged"
	if len(changes) > 0 {
		outcome = "migrated"
	}
	return map[string]any{
		"outcome":           outcome,
		"doctorVersion":     ver,
		"changedPaths":      changes,
		"diagnostics":       []string{},
		"repairedCandidate": repaired,
	}, nil
}

func collectChangedPaths(before, after any, prefix string) []string {
	if sysconfig.JSONEqual(before, after) {
		return nil
	}
	bm := asMap(before)
	am := asMap(after)
	if bm == nil || am == nil {
		if prefix == "" {
			return []string{"root"}
		}
		return []string{prefix}
	}
	keySet := make(map[string]bool)
	for k := range bm {
		keySet[k] = true
	}
	for k := range am {
		keySet[k] = true
	}
	keys := make([]string, 0, len(keySet))
	for k := range keySet {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []string
	for _, k := range keys {
		next := k
		if prefix != "" {
			next = prefix + "." + k
		}
		out = append(out, collectChangedPaths(bm[k], am[k], next)...)
	}
	return out
}

func dirExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

func (m *MigrationHTTPState) surgeControl(ctx context.Context, req surgeopenclaw.MigrationRequest, op string, inspect, reserve bool) (surgeopenclaw.GateState, error) {
	var empty surgeopenclaw.GateState
	own := m.LookupEnv("POD_UID")
	target := own == req.TargetPodUID
	if (inspect || reserve) && (!target || op != "hold") || op == "resume" && target || op == "unreserve" && !target || !slices.Contains([]string{"hold", "resume", "unreserve"}, op) {
		return empty, errFresh
	}
	if !m.tryLockPodExclusive() {
		return empty, errRefuseStage
	}
	defer m.unlockPodExclusive()
	m.freshMu.Lock()
	defer m.freshMu.Unlock()
	if m.hasAnyReceiving() && !inspect {
		return empty, errRefuseStage
	}
	if m.finalCandidate != nil && op == "unreserve" {
		if err := m.undoConfiguredSurge(ctx, req); err != nil {
			return empty, err
		}
	}
	action := op
	if inspect {
		action = "status"
	} else if reserve {
		action = "hydrate"
	}
	s, err := m.processCommand(ctx, req, action)
	if err != nil {
		return empty, err
	}
	if op == "resume" {
		if s.Role != "normal" || s.Mode != "permitted" || s.Phase != "running" {
			return empty, errFresh
		}
		return s, nil
	}
	if op == "unreserve" {
		if s.Role != "normal" || s.Mode != "held" || s.Phase != "held" {
			return empty, errFresh
		}
		return s, nil
	}
	if !inspect && m.Runtime != nil {
		wait, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		for m.Runtime.ActiveProvisioning() != 0 {
			select {
			case <-wait.Done():
				return empty, wait.Err()
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
	if target && s.Phase == "cancelling" && !reserve && !inspect {
		s, err = m.processCommand(ctx, req, "finalize-cancellation")
		if err != nil {
			return empty, err
		}
	}
	if s.Mode != "held" || s.Phase != "held" || target && (s.Role != "target" || !matchesFresh(s, req)) || !target && !heldSourceFor(s, req) {
		return empty, errFresh
	}
	return s, nil
}

func heldSourceFor(s surgeopenclaw.GateState, r surgeopenclaw.MigrationRequest) bool {
	return s.Role == "source" && s.Mode == "held" && s.Phase == "held" && s.Slug == r.Slug && s.TargetPodUID == r.TargetPodUID && s.MigrationID == r.MigrationID && s.PodUID != r.TargetPodUID
}

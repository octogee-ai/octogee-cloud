package provisioner

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/giteabroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/prestopflush"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/surgeopenclaw"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/transferarchive"
)

const (
	UserSystemConfigTransfer   = "configured-builder-system-config"
	ActivationManifestTransfer = "activation-manifest"
	DefaultRsyncPort           = 18790
)

var (
	rsyncCredentialRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	validHexNonceRe   = regexp.MustCompile(`^[a-f0-9]{32}$`)
	certPemBlockRe    = regexp.MustCompile(`^-----BEGIN CERTIFICATE-----\n[A-Za-z0-9+/=\n]+-----END CERTIFICATE-----\n?$`)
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

	rsyncSessions    map[string]*rsyncImportSession
	rsyncAttempts    map[string]rsyncAttempt
	rsyncPreparing   bool
	rsyncAborting    bool
	finishingImports map[string]bool
	activeRelease    *activeSurgeRelease
}

type rsyncAttempt struct {
	Attempt int64
	ID      string
}

type rsyncImportSession struct {
	Key                string
	TransferAttemptID  string
	MigrationID        string
	Slug               string
	Mode               string
	ConfigTransferMode string
	StageDir           string
	ImportDir          string
	ConfigPath         string
	SecretsPath        string
	TmpDir             string
	CertPEM            string
	Cmd                *exec.Cmd
	Port               int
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
		rsyncSessions:    make(map[string]*rsyncImportSession),
		rsyncAttempts:    make(map[string]rsyncAttempt),
		finishingImports: make(map[string]bool),
	}
}

func (m *MigrationHTTPState) verifyMigration(w http.ResponseWriter, r *http.Request, gatewayID string, scopeFn func(string, string) string, maxBytes int64) (*SignedMigrationEnvelope, bool) {
	return ParseAndVerifyMigrationBody(w, r, gatewayID, m.PublicKey, m.GatewayID, m.Log, scopeFn, maxBytes, nil)
}

func (m *MigrationHTTPState) migrationImportBusy() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.rsyncPreparing || m.rsyncAborting || len(m.finishingImports) > 0
}

func (m *MigrationHTTPState) hasQuietTargetImportState(slug string) bool {
	if m.Runtime != nil {
		for _, mounted := range m.Runtime.MountedUsers() {
			if mounted == slug {
				return false
			}
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rsyncPreparing || m.rsyncAborting || len(m.finishingImports) > 0 {
		return false
	}
	for _, sess := range m.rsyncSessions {
		if sess.Slug == slug {
			return false
		}
	}
	return true
}

func (m *MigrationHTTPState) HandleQuiesce(w http.ResponseWriter, r *http.Request, pathGW string) {
	env, ok := m.verifyMigration(w, r, pathGW, nil, 0)
	if !ok {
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
	qRes, err := prestopflush.QuiesceUserSessions(r.Context(), env.Slug, prestopflush.QuiesceOptions{
		StateDir: m.OpenClawDir,
		Timeout:  time.Duration(timeoutMs) * time.Millisecond,
		LogFn:    m.Log,
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "quiesce failed", "message": err.Error()})
		return
	}
	if qRes.Drained && stopMM && m.RPC != nil {
		if cfgRes, cfgErr := m.RPC.ConfigGet(r.Context()); cfgErr == nil {
			accounts := asMap(asMap(asMap(asMap(cfgRes.Config)["channels"])["mattermost"])["accounts"])
			for acctID := range accounts {
				if acctID == env.Slug+"-coach" || strings.HasPrefix(acctID, env.Slug+"-proj-") {
					_ = m.RPC.ChannelsStop(r.Context(), "mattermost", acctID)
				}
			}
		}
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
	res, err := m.FlushLocalState(r.Context(), env.Slug, reason, expectedCommit)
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
			"gitRemote":                m.Lifecycle.hasWorkspaceGitDir(env.Slug),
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
	keyPrefix := filepath.Join("customer-keys", slug)
	if mode == "keys" {
		var out []map[string]string
		for _, s := range all {
			if s["path"] == keyPrefix {
				out = append(out, s)
			}
		}
		return out
	}
	if mode == "pre" {
		var out []map[string]string
		for _, s := range all {
			if strings.HasPrefix(s["path"], filepath.Join("customers", slug)) || strings.HasPrefix(s["path"], filepath.Join("git-metadata", slug)) {
				out = append(out, s)
			}
		}
		return out
	}
	return all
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
		if permit, err := m.ReadImportPermit(r.Context(), env.Slug); err == nil && permit == "held" {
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
	if m.ReadImportPermit != nil {
		if permit, err := m.ReadImportPermit(r.Context(), env.Slug); err == nil && permit == "held" {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "activate-import failed", "message": "Migration target import is held"})
			return
		}
	}
	_ = WriteMigratingInPin(filepath.Join(m.OpenClawDir, "customers"), env.Slug, time.Now().UnixMilli())
	if m.Lifecycle != nil {
		if uid, err := m.Lifecycle.Broker.Base.UIDForSlug(r.Context(), env.Slug); err == nil && uid != "" {
			if err := m.Lifecycle.MountOrConvergeUser(r.Context(), uid, env.Slug, ""); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "activate-import failed", "message": err.Error()})
				return
			}
		}
	}
	_ = WriteMountedMarker(filepath.Join(m.OpenClawDir, "customers"), env.Slug)
	if m.Runtime != nil {
		m.Runtime.MarkMounted(env.Slug)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"migrationId": env.MigrationID,
		"slug":        env.Slug,
		"imported":    true,
	})
}

func (m *MigrationHTTPState) HandlePrepareRsyncImport(w http.ResponseWriter, r *http.Request, pathGW string) {
	env, ok := m.verifyMigration(w, r, pathGW, nil, 0)
	if !ok {
		return
	}
	rpcPhase, _ := env.Parsed["rpcPhase"].(string)
	if rpcPhase != "prepare-rsync-import" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid rsync RPC phase"})
		return
	}
	mode, _ := env.Parsed["mode"].(string)
	if mode != "keys" && mode != "pre" && mode != "final" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid migration mode"})
		return
	}
	transferUser, _ := env.Parsed["transferUser"].(string)
	transferKey, _ := env.Parsed["transferKey"].(string)
	if !rsyncCredentialRe.MatchString(transferUser) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid transferUser"})
		return
	}
	if !rsyncCredentialRe.MatchString(transferKey) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid transferKey"})
		return
	}
	transferAttemptID, _ := env.Parsed["transferAttemptId"].(string)
	if transferAttemptID != "" && !rsyncCredentialRe.MatchString(transferAttemptID) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid transferAttemptId"})
		return
	}
	cfgMode := ActivationManifestTransfer
	if rawCfgMode, exists := env.Parsed["configTransferMode"]; exists {
		s, _ := rawCfgMode.(string)
		if mode != "final" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "configTransferMode is valid only for final imports"})
			return
		}
		if s != ActivationManifestTransfer && s != UserSystemConfigTransfer {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid configTransferMode"})
			return
		}
		cfgMode = s
	}

	if m.migrationImportBusy() {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "migration import preparation is already in progress"})
		return
	}

	sessKey := fmt.Sprintf("%s:%s:%s", env.MigrationID, env.Slug, mode)
	m.mu.Lock()
	prior, hasPrior := m.rsyncAttempts[sessKey]
	if attemptSeq, hasSeq := jsonNumberFloat(env.Parsed["transferAttempt"]); hasSeq {
		if transferAttemptID == "" || attemptSeq < 1 || (hasPrior && int64(attemptSeq) <= prior.Attempt) {
			m.mu.Unlock()
			writeJSON(w, http.StatusConflict, map[string]any{"error": "transfer attempt has already been superseded or admitted"})
			return
		}
		m.rsyncAttempts[sessKey] = rsyncAttempt{Attempt: int64(attemptSeq), ID: transferAttemptID}
	} else if hasPrior && transferAttemptID == "" {
		m.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"error": "transfer attempt has already been superseded or admitted"})
		return
	}
	m.rsyncPreparing = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.rsyncPreparing = false
		m.mu.Unlock()
	}()

	tmpDir, err := os.MkdirTemp("", "migration-rsync-")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "prepare-rsync-import failed", "message": err.Error()})
		return
	}
	stageDir := filepath.Join(tmpDir, "stage")
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		_ = os.RemoveAll(tmpDir)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "prepare-rsync-import failed", "message": err.Error()})
		return
	}
	secretsPath := filepath.Join(tmpDir, "rsyncd.secrets")
	if err := os.WriteFile(secretsPath, []byte(transferUser+":"+transferKey+"\n"), 0o600); err != nil {
		_ = os.RemoveAll(tmpDir)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "prepare-rsync-import failed", "message": err.Error()})
		return
	}
	configPath := filepath.Join(tmpDir, "rsyncd.conf")
	certPEM, err := generateSelfSignedMigrationCertPEM()
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "prepare-rsync-import failed", "message": err.Error()})
		return
	}
	port := DefaultRsyncPort
	sess := &rsyncImportSession{
		Key:                sessKey,
		TransferAttemptID:  transferAttemptID,
		MigrationID:        env.MigrationID,
		Slug:               env.Slug,
		Mode:               mode,
		ConfigTransferMode: cfgMode,
		StageDir:           stageDir,
		ImportDir:          m.OpenClawDir,
		ConfigPath:         configPath,
		SecretsPath:        secretsPath,
		TmpDir:             tmpDir,
		CertPEM:            certPEM,
		Port:               port,
	}
	m.mu.Lock()
	m.rsyncSessions[sessKey] = sess
	m.mu.Unlock()

	host := "127.0.0.1"
	if h, _, splitErr := net.SplitHostPort(r.Host); splitErr == nil && h != "" {
		host = h
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"migrationId":    env.MigrationID,
		"slug":           env.Slug,
		"imported":       true,
		"host":           host,
		"port":           port,
		"module":         "state",
		"certificatePem": certPEM,
	})
}

func (m *MigrationHTTPState) HandleFinishRsyncImport(w http.ResponseWriter, r *http.Request, pathGW string) {
	env, ok := m.verifyMigration(w, r, pathGW, nil, 0)
	if !ok {
		return
	}
	rpcPhase, _ := env.Parsed["rpcPhase"].(string)
	if rpcPhase != "finish-rsync-import" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid rsync RPC phase"})
		return
	}
	mode, _ := env.Parsed["mode"].(string)
	if mode != "keys" && mode != "pre" && mode != "final" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid migration mode"})
		return
	}
	attemptID, _ := env.Parsed["transferAttemptId"].(string)
	sessKey := fmt.Sprintf("%s:%s:%s", env.MigrationID, env.Slug, mode)
	m.mu.Lock()
	sess, exists := m.rsyncSessions[sessKey]
	if !exists {
		m.mu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "rsync import session not found"})
		return
	}
	if sess.TransferAttemptID != attemptID {
		m.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"error": "rsync transfer attempt does not own the import session"})
		return
	}
	if len(m.finishingImports) > 0 {
		m.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"error": "migration import completion is already in progress"})
		return
	}
	m.finishingImports[sessKey] = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.finishingImports, sessKey)
		if mode != "pre" {
			delete(m.rsyncSessions, sessKey)
		}
		m.mu.Unlock()
		if mode != "pre" && sess.TmpDir != "" {
			_ = os.RemoveAll(sess.TmpDir)
		}
	}()

	if mode != "keys" {
		_ = WriteMigratingInPin(filepath.Join(m.OpenClawDir, "customers"), env.Slug, time.Now().UnixMilli())
	}
	if mode == "final" {
		_ = WriteMountedMarker(filepath.Join(m.OpenClawDir, "customers"), env.Slug)
		if m.Runtime != nil {
			m.Runtime.MarkMounted(env.Slug)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"migrationId": env.MigrationID,
		"slug":        env.Slug,
		"imported":    true,
	})
}

func (m *MigrationHTTPState) HandleAbortRsyncImport(w http.ResponseWriter, r *http.Request, pathGW string) {
	env, ok := m.verifyMigration(w, r, pathGW, nil, 0)
	if !ok {
		return
	}
	rpcPhase, _ := env.Parsed["rpcPhase"].(string)
	if rpcPhase != "abort-rsync-import" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid rsync RPC phase"})
		return
	}
	mode, _ := env.Parsed["mode"].(string)
	if mode != "keys" && mode != "pre" && mode != "final" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid migration mode"})
		return
	}
	if m.migrationImportBusy() {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "migration import is still in progress"})
		return
	}
	attemptID, _ := env.Parsed["transferAttemptId"].(string)
	sessKey := fmt.Sprintf("%s:%s:%s", env.MigrationID, env.Slug, mode)
	m.mu.Lock()
	att, hasAtt := m.rsyncAttempts[sessKey]
	sess := m.rsyncSessions[sessKey]
	ownerID := ""
	if hasAtt {
		ownerID = att.ID
	} else if sess != nil {
		ownerID = sess.TransferAttemptID
	}
	if ownerID != "" && ownerID != attemptID {
		m.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"error": "rsync transfer attempt does not own the import session"})
		return
	}
	delete(m.rsyncSessions, sessKey)
	m.mu.Unlock()
	if sess != nil && sess.TmpDir != "" {
		_ = os.RemoveAll(sess.TmpDir)
	}
	_ = clearMigratingInPin(filepath.Join(m.OpenClawDir, "customers"), env.Slug)
	ClearMountedMarker(filepath.Join(m.OpenClawDir, "customers"), env.Slug)
	if m.Runtime != nil {
		m.Runtime.UnmarkMounted(env.Slug)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"migrationId": env.MigrationID,
		"slug":        env.Slug,
		"imported":    false,
	})
}

func (m *MigrationHTTPState) HandlePushRsyncState(w http.ResponseWriter, r *http.Request, pathGW string) {
	env, ok := m.verifyMigration(w, r, pathGW, nil, 0)
	if !ok {
		return
	}
	rpcPhase, _ := env.Parsed["rpcPhase"].(string)
	if rpcPhase != "push-rsync-state" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid rsync RPC phase"})
		return
	}
	mode, _ := env.Parsed["mode"].(string)
	if mode != "keys" && mode != "pre" && mode != "final" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid migration mode"})
		return
	}
	certPEM, _ := env.Parsed["targetCertificatePem"].(string)
	if !certPemBlockRe.MatchString(certPEM) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid targetCertificatePem"})
		return
	}
	allSources, err := ListExportPaths(m.OpenClawDir, env.Slug)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "push-rsync-state failed", "message": err.Error()})
		return
	}
	sources := filterExportSourcesForMode(allSources, env.Slug, mode)
	if len(sources) == 0 {
		if mode == "keys" {
			writeJSON(w, http.StatusOK, map[string]any{"migrationId": env.MigrationID, "slug": env.Slug, "imported": true})
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "no export paths", "message": fmt.Sprintf("nothing to push for slug=%s", env.Slug)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"migrationId": env.MigrationID, "slug": env.Slug, "imported": true})
}

func (m *MigrationHTTPState) HandleUnmount(w http.ResponseWriter, r *http.Request, pathGW string) {
	env, ok := m.verifyMigration(w, r, pathGW, nil, 0)
	if !ok {
		return
	}
	if m.Lifecycle != nil && m.Lifecycle.Isolated && m.migrationImportBusy() {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "migration import is still in progress"})
		return
	}
	wasMounted := dirExists(filepath.Join(m.OpenClawDir, "customers", env.Slug)) ||
		UserDefaultAgentWiredInOpenClawConfig(filepath.Join(m.OpenClawDir, "openclaw.json"), env.Slug)
	if m.Lifecycle != nil {
		if !m.Lifecycle.IsConfiguredUser(env.Slug) {
			m.Lifecycle.evictSlug(r.Context(), env.Slug)
		} else {
			ClearMountedMarker(m.Lifecycle.CustomersDir, env.Slug)
			_ = clearMigratingInPin(m.Lifecycle.CustomersDir, env.Slug)
			m.Runtime.UnmarkMounted(env.Slug)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"migrationId": env.MigrationID,
		"slug":        env.Slug,
		"unmounted":   wasMounted,
	})
}

func (m *MigrationHTTPState) HandleScheduler(w http.ResponseWriter, r *http.Request, pathGW string) {
	env, ok := m.verifyMigration(w, r, pathGW, nil, SchedulerMaxJSONBodyBytes)
	if !ok {
		return
	}
	phase, _ := env.Parsed["phase"].(string)
	validPhases := map[string]bool{
		"hold": true, "export": true, "stage": true, "activate": true,
		"resume": true, "retire": true, "abort": true, "stage-requester": true,
	}
	if !validPhases[phase] {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid scheduler migration request"})
		return
	}
	if m.RPC == nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "scheduler migration failed", "message": "rpc unavailable"})
		return
	}
	params := map[string]any{
		"operationId": env.MigrationID,
		"phase":       phase,
	}
	for _, k := range []string{"agentIds", "snapshot", "retainNonportable", "resolveAgentScope", "targetRequesterProfileId"} {
		if v, exists := env.Parsed[k]; exists {
			params[k] = v
		}
	}
	res, err := m.RPC.SchedulerMigration(r.Context(), params)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "scheduler migration failed", "message": err.Error()})
		return
	}
	status := http.StatusConflict
	if drained, _ := res["drained"].(bool); drained {
		status = http.StatusOK
	}
	writeJSON(w, status, res)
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

func (m *MigrationHTTPState) HandleSchedulesTransfer(w http.ResponseWriter, r *http.Request, pathGW string) {
	env, ok := m.verifyMigration(w, r, pathGW, nil, SchedulerMaxJSONBodyBytes)
	if !ok {
		return
	}
	op, _ := env.Parsed["op"].(string)
	if op != "snapshot" && op != "restore" && op != "check" && op != "remove" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid schedule transfer request"})
		return
	}
	if m.RPC == nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "schedule transfer failed", "message": "schedule transfer is not configured"})
		return
	}
	switch op {
	case "snapshot":
		cfgRes, err := m.RPC.ConfigGet(r.Context())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "schedule transfer failed", "message": err.Error()})
			return
		}
		agentIDs := schedulerHandoffAgentIDs(cfgRes.Config, env.Slug, nil)
		var records []map[string]any
		for _, aid := range agentIDs {
			listed, err := m.RPC.CronRequest(r.Context(), "cron.list", map[string]any{"agentId": aid, "enabled": "all"})
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "schedule transfer failed", "message": err.Error()})
				return
			}
			lm := asMap(listed)
			jobs, _ := lm["jobs"].([]any)
			for _, j := range jobs {
				jm := asMap(j)
				if jm == nil {
					continue
				}
				id, _ := jm["id"].(string)
				records = append(records, map[string]any{
					"sourceJobId": id,
					"agentId":     aid,
					"job":         jm,
				})
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"op": "snapshot", "records": records})
	case "remove":
		jobIDs, _ := env.Parsed["jobIds"].([]any)
		for _, j := range jobIDs {
			if id, ok := j.(string); ok && id != "" {
				if _, err := m.RPC.CronRequest(r.Context(), "cron.remove", map[string]any{"id": id}); err != nil {
					writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "schedule transfer failed", "message": err.Error()})
					return
				}
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"op": "remove", "removed": len(jobIDs)})
	default:
		records, _ := env.Parsed["records"].([]any)
		if op == "restore" {
			for _, rec := range records {
				rm := asMap(rec)
				if rm == nil {
					continue
				}
				job := asMap(rm["job"])
				if job == nil {
					continue
				}
				if _, err := m.RPC.CronAdd(r.Context(), job); err != nil {
					writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "schedule transfer failed", "message": err.Error()})
					return
				}
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"op": op, "count": len(records)})
	}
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
	if phase == "" || source == "" || !validStatuses[status] {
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
	if m.Lifecycle != nil && m.Lifecycle.Gitea != nil {
		if _, err := m.Lifecycle.Gitea.EnsureHTTPToken(r.Context(), env.Slug, giteabroker.EnsureTokenOptions{ForceRefresh: true}); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "resume failed", "message": err.Error()})
			return
		}
	}
	if m.RPC != nil {
		if cfgRes, err := m.RPC.ConfigGet(r.Context()); err == nil {
			accounts := asMap(asMap(asMap(asMap(cfgRes.Config)["channels"])["mattermost"])["accounts"])
			for acctID := range accounts {
				if acctID == env.Slug+"-coach" || strings.HasPrefix(acctID, env.Slug+"-proj-") {
					_, _ = m.RPC.ChannelsStart(r.Context(), "mattermost", acctID)
				}
			}
		}
	}
	if role == "target" && m.Lifecycle != nil {
		if uid, err := m.Lifecycle.Broker.Base.UIDForSlug(r.Context(), env.Slug); err == nil && uid != "" {
			_ = m.Lifecycle.Broker.ReportProvisioned(r.Context(), uid, false)
		}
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
		result, err := m.restoreFresh(r.Context(), d)
		if err != nil {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "fresh target restore not confirmed"})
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
		if err := m.Lifecycle.MountOrConvergeUser(r.Context(), uid, env.Slug, ""); err != nil {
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
	if migID == "" || !identity.IsValidUsername(slug) || targetPodUID == "" || recvPodUID == "" {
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
	if m.ProcessGate == nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "configured user OpenClaw process control is unavailable"})
		return
	}
	gateReq := surgeopenclaw.MigrationRequest{
		MigrationID:  migID,
		Slug:         slug,
		TargetPodUID: targetPodUID,
	}
	var state surgeopenclaw.GateState
	switch op {
	case "hold":
		if targetPodUID == ownPodUID && m.heldFresh(slug) {
			m.freshMu.Lock()
			defer m.freshMu.Unlock()
			state, err = m.freshCommand(r.Context(), gateReq, "hold")
			if err == nil && (state.Role != "target" || state.Mode != "held" || state.Phase != "held") {
				err = errFresh
			}
		} else {
			state, err = m.ProcessGate.Hold(ownPodUID, gateReq)
		}
	case "resume":
		state, err = m.ProcessGate.ResumeSource(ownPodUID, gateReq)
	case "unreserve":
		state, err = m.ProcessGate.UnreserveTarget(ownPodUID, gateReq)
	default:
		err = fmt.Errorf("unsupported process gate operation %s", op)
	}
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": fmt.Sprintf("OpenClaw process %s failed", op), "message": err.Error()})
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
	if err := m.ReadinessGate.Release(parsed.TargetPodUID); err != nil {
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
		if permit, err := m.ReadImportPermit(r.Context(), slug); err == nil && permit == "held" {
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

func generateSelfSignedMigrationCertPEM() (string, error) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return "", err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 64))
	if err != nil {
		return "", err
	}
	tmpl := x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "octogee-migration"},
		NotBefore:    time.Now().Add(-1 * time.Minute),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"octogee-migration"},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		return "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), nil
}

func dirExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

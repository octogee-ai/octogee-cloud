package provisioner

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/byosubsyncback"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/prebootconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

const (
	googlePlanAuthURL          = "https://accounts.google.com/o/oauth2/v2/auth"
	googlePlanTokenURL         = "https://oauth2.googleapis.com/token"
	googlePlanRedirectURI      = "http://127.0.0.1:8787/oauth2callback"
	googlePlanScope            = "https://www.googleapis.com/auth/generative-language.peruserquota"
	googlePlanSignInScope      = "openid email profile " + googlePlanScope
	defaultOpenClawInstallDir  = "/usr/local/lib/node_modules/openclaw"
	claudeCliTokenTTLMs        = int64(365) * 24 * 60 * 60 * 1000
	defaultSpawnTimeout        = 30 * time.Second
	defaultFlowExpiryMinutes   = 15
	maxDeviceExpiryMinutes     = 30
	defaultGoogleExpiryMinutes = 10
	defaultTerminalGrace       = 5 * time.Minute
	googleTokenMaxBytes        = 256 * 1024
	googleTokenTimeout         = 30 * time.Second
)

var (
	ansiCSIRegex         = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)
	codexDeviceURLRe     = regexp.MustCompile(`(?i)https?://[^\s]*device[^\s]*`)
	codexDeviceCodeRe    = regexp.MustCompile(`\b[A-Z0-9]{3,6}-[A-Z0-9]{3,6}\b`)
	codexExpiresInMinRe  = regexp.MustCompile(`(?i)expires in (\d+)\s*minutes?`)
	claudePromptMarkerRe = regexp.MustCompile(`(?i)Paste code here if prompted\s*>`)
	claudeAuthURLRe      = regexp.MustCompile(`https://claude\.com/cai/oauth/authorize\?[^\s]+`)
	googleClientIDRe     = regexp.MustCompile(`\bCLIENT_ID\s*=\s*["'` + "`" + `]([^"'` + "`" + `]+)["'` + "`" + `]`)
	googleClientSecretRe = regexp.MustCompile(`\bCLIENT_SECRET\s*=\s*["'` + "`" + `]([^"'` + "`" + `]+)["'` + "`" + `]`)
	googleRelImportRe    = regexp.MustCompile(`\bfrom\s*["'](\.[^"']+)["']`)
	googleQueryParamRe   = regexp.MustCompile(`(?:^|[?&])(?:code|state|error)=`)
	googleOuterQuoteRe   = regexp.MustCompile(`^(["'` + "`" + `“‘])([\s\S]*)["'` + "`" + `”’]$`)
	googleServiceDisRe   = regexp.MustCompile(`(?i)\bSERVICE_DISABLED\b|OAuth client is not authorized`)
	googleScopeInsuffRe  = regexp.MustCompile(`(?i)\bACCESS_TOKEN_SCOPE_INSUFFICIENT\b|insufficient authentication scopes`)
	oauthRefreshFenceRe  = regexp.MustCompile(`^openclaw-oauth-refresh-fence:v1:[a-f0-9]{32}:failed:refresh:([a-f0-9]{64})$`)
)

func strVal(v any) string {
	s, _ := v.(string)
	return s
}

func randomUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func randomBase64URL(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func stripTrailingSlash(s string) string {
	return strings.TrimRight(s, "/")
}

func defaultOctogeeAPIBaseURL(lookup func(string) string) string {
	if configured := strings.TrimSpace(lookup("OCTOGEE_API_URL")); configured != "" {
		return stripTrailingSlash(configured)
	}
	ns := strings.TrimSpace(lookup("CONTROL_PLANE_NAMESPACE"))
	if ns == "" {
		ns = strings.TrimSpace(lookup("K8S_NAMESPACE"))
	}
	if ns == "" {
		ns = "octogee"
	}
	return fmt.Sprintf("http://octogee-api.%s.svc.cluster.local:3001", ns)
}

func postSubscriptionCapture(ctx context.Context, base, internalKey string, lookup func(string) string, httpClient *http.Client, flowID, credential string) (bool, string) {
	body, err := json.Marshal(map[string]string{
		"flowId":     flowID,
		"credential": credential,
	})
	if err != nil {
		return false, err.Error()
	}
	resp, err := fleetbroker.InternalFetch(ctx, fleetbroker.FetchOptions{
		URL:                   base + "/api/model-credentials/subscription/capture",
		Method:                http.MethodPost,
		Headers:               map[string]string{"Content-Type": "application/json"},
		Body:                  body,
		InternalServiceKey:    internalKey,
		HasInternalServiceKey: true,
		LookupEnv:             lookup,
		HTTPClient:            httpClient,
	})
	if err != nil {
		return false, err.Error()
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return false, fmt.Sprintf("capture %d %s", resp.StatusCode, string(raw))
	}
	return true, ""
}

type authFlowStartResult struct {
	FlowID           string `json:"flowId"`
	VerificationURL  string `json:"verificationUrl"`
	UserCode         string `json:"userCode,omitempty"`
	ExpiresInMinutes *int   `json:"expiresInMinutes"`
	State            string `json:"state"`
}

type authFlowStatusResult struct {
	State            string `json:"state"`
	ExpiresInMinutes *int   `json:"expiresInMinutes,omitempty"`
	Reason           string `json:"reason,omitempty"`
}

func expiresInMinutesFromNow(expiresAt, nowMs int64) *int {
	diff := expiresAt - nowMs
	mins := int((diff + 59999) / 60000)
	if mins < 0 {
		mins = 0
	}
	return &mins
}

type codexDeviceAuthPrompt struct {
	VerificationURL  string
	UserCode         string
	ExpiresInMinutes *int
}

func parseCodexDeviceAuth(stdout string) *codexDeviceAuthPrompt {
	if stdout == "" {
		return nil
	}
	clean := ansiCSIRegex.ReplaceAllString(stdout, "")
	clean = strings.ReplaceAll(clean, "\x1b", "")
	urlMatch := codexDeviceURLRe.FindString(clean)
	codeMatch := codexDeviceCodeRe.FindString(clean)
	if urlMatch == "" || codeMatch == "" {
		return nil
	}
	var exp *int
	if m := codexExpiresInMinRe.FindStringSubmatch(clean); len(m) >= 2 {
		if n, err := strconv.Atoi(m[1]); err == nil {
			exp = &n
		}
	}
	return &codexDeviceAuthPrompt{
		VerificationURL:  urlMatch,
		UserCode:         codeMatch,
		ExpiresInMinutes: exp,
	}
}

type deviceAuthChild interface {
	kill()
}

type realDeviceAuthChild struct {
	cmd *exec.Cmd
}

func (c *realDeviceAuthChild) kill() {
	if c.cmd != nil && c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
}

type deviceAuthRecord struct {
	flowID           string
	agentID          string
	phase            string
	verificationURL  string
	userCode         string
	expiresAt        int64
	expiresInMinutes *int
	reason           string
	child            deviceAuthChild
	killed           bool
	terminalAt       *int64
}

type deviceAuthManager struct {
	mu               sync.Mutex
	openclawDir      string
	baseURL          string
	internalKey      string
	codexBin         string
	lookup           func(string) string
	httpClient       *http.Client
	nowMs            func() int64
	spawnTimeout     time.Duration
	terminalGraceMs  int64
	defaultExpiryMin int
	log              func(string)
	byFlow           map[string]*deviceAuthRecord
	flowByAgent      map[string]string
	inFlight         map[string]*deviceAuthInFlight
}

type deviceAuthInFlight struct {
	done   chan struct{}
	result *authFlowStartResult
	err    error
}

func newDeviceAuthManager(openclawDir, internalKey string, lookup func(string) string, logFn func(string)) *deviceAuthManager {
	if lookup == nil {
		lookup = os.Getenv
	}
	if logFn == nil {
		logFn = func(string) {}
	}
	return &deviceAuthManager{
		openclawDir:      openclawDir,
		baseURL:          defaultOctogeeAPIBaseURL(lookup),
		internalKey:      internalKey,
		codexBin:         "codex",
		lookup:           lookup,
		nowMs:            func() int64 { return time.Now().UnixMilli() },
		spawnTimeout:     defaultSpawnTimeout,
		terminalGraceMs:  defaultTerminalGrace.Milliseconds(),
		defaultExpiryMin: defaultFlowExpiryMinutes,
		log:              logFn,
		byFlow:           map[string]*deviceAuthRecord{},
		flowByAgent:      map[string]string{},
		inFlight:         map[string]*deviceAuthInFlight{},
	}
}

func isFlowTerminal(phase string) bool {
	return phase == "connected" || phase == "expired" || phase == "failed"
}

func (m *deviceAuthManager) evictExpiredLocked() {
	now := m.nowMs()
	for fid, rec := range m.byFlow {
		if rec.terminalAt != nil && now-*rec.terminalAt >= m.terminalGraceMs {
			delete(m.byFlow, fid)
			if m.flowByAgent[rec.agentID] == fid {
				delete(m.flowByAgent, rec.agentID)
			}
		}
	}
}

func (m *deviceAuthManager) reapLocked(rec *deviceAuthRecord) {
	if !isFlowTerminal(rec.phase) {
		return
	}
	if rec.terminalAt == nil {
		now := m.nowMs()
		rec.terminalAt = &now
	}
	if !rec.killed {
		rec.killed = true
		if rec.child != nil {
			rec.child.kill()
		}
		_ = os.RemoveAll(codexStagingHomeDir(m.openclawDir, rec.agentID))
	}
	if m.flowByAgent[rec.agentID] == rec.flowID {
		delete(m.flowByAgent, rec.agentID)
	}
}

func codexStagingHomeDir(openclawDir, agentID string) string {
	return filepath.Join(openclawDir, "agents", agentID, "agent", "codex-home.staging")
}

func codexStagingAuthJSONPath(openclawDir, agentID string) string {
	return filepath.Join(codexStagingHomeDir(openclawDir, agentID), "auth.json")
}

func (m *deviceAuthManager) statusLocked(rec *deviceAuthRecord) *authFlowStatusResult {
	if rec.phase == "awaiting_user" && m.nowMs() >= rec.expiresAt {
		rec.phase = "expired"
		m.reapLocked(rec)
	}
	switch rec.phase {
	case "awaiting_user":
		return &authFlowStatusResult{
			State:            rec.phase,
			ExpiresInMinutes: expiresInMinutesFromNow(rec.expiresAt, m.nowMs()),
		}
	case "failed":
		return &authFlowStatusResult{State: "failed", Reason: rec.reason}
	default:
		return &authFlowStatusResult{State: rec.phase}
	}
}

func (m *deviceAuthManager) status(flowID string) *authFlowStatusResult {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.evictExpiredLocked()
	rec := m.byFlow[flowID]
	if rec == nil {
		return nil
	}
	return m.statusLocked(rec)
}

func (m *deviceAuthManager) start(ctx context.Context, agentID string) (*authFlowStartResult, error) {
	if !prebootconfig.IsSafeAgentID(agentID) {
		return nil, fmt.Errorf("refusing to spawn device-auth for unsafe agentId %q", agentID)
	}
	m.mu.Lock()
	m.evictExpiredLocked()
	if fid := m.flowByAgent[agentID]; fid != "" {
		if rec := m.byFlow[fid]; rec != nil {
			if rec.phase == "awaiting_user" && m.nowMs() < rec.expiresAt {
				res := &authFlowStartResult{
					FlowID:           rec.flowID,
					VerificationURL:  rec.verificationURL,
					UserCode:         rec.userCode,
					ExpiresInMinutes: rec.expiresInMinutes,
					State:            rec.phase,
				}
				m.mu.Unlock()
				return res, nil
			}
		}
	}
	if flight := m.inFlight[agentID]; flight != nil {
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-flight.done:
			return flight.result, flight.err
		}
	}
	flight := &deviceAuthInFlight{done: make(chan struct{})}
	m.inFlight[agentID] = flight
	m.mu.Unlock()

	res, err := m.beginFlow(agentID)

	m.mu.Lock()
	flight.result = res
	flight.err = err
	close(flight.done)
	delete(m.inFlight, agentID)
	m.mu.Unlock()
	return res, err
}

func (m *deviceAuthManager) beginFlow(agentID string) (*authFlowStartResult, error) {
	stagingHome := codexStagingHomeDir(m.openclawDir, agentID)
	if err := os.MkdirAll(stagingHome, 0o700); err != nil {
		return nil, err
	}
	cmd := exec.Command(m.codexBin, "login", "--device-auth")
	cmd.Env = append(os.Environ(), "CODEX_HOME="+stagingHome)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	child := &realDeviceAuthChild{cmd: cmd}

	promptCh := make(chan *codexDeviceAuthPrompt, 1)
	earlyExitCh := make(chan int, 1)

	var (
		bufMu         sync.Mutex
		buf           strings.Builder
		promptSettled bool
		rec           *deviceAuthRecord
	)
	var readWG sync.WaitGroup
	pump := func(r io.Reader) {
		defer readWG.Done()
		tmp := make([]byte, 4096)
		for {
			n, rerr := r.Read(tmp)
			if n > 0 {
				bufMu.Lock()
				if !promptSettled {
					buf.Write(tmp[:n])
					if parsed := parseCodexDeviceAuth(buf.String()); parsed != nil {
						promptSettled = true
						promptCh <- parsed
					}
				}
				bufMu.Unlock()
			}
			if rerr != nil {
				return
			}
		}
	}
	readWG.Add(2)
	go pump(stdout)
	go pump(stderr)

	go func() {
		readWG.Wait()
		werr := cmd.Wait()
		code := 0
		if werr != nil {
			var exitErr *exec.ExitError
			if errors.As(werr, &exitErr) {
				code = exitErr.ExitCode()
			} else {
				code = -1
			}
		}
		bufMu.Lock()
		settled := promptSettled
		if !promptSettled {
			promptSettled = true
		}
		r := rec
		bufMu.Unlock()
		if !settled {
			earlyExitCh <- code
			return
		}
		if r != nil {
			m.onChildExit(r, code)
		}
	}()

	timer := time.NewTimer(m.spawnTimeout)
	defer timer.Stop()
	var parsed *codexDeviceAuthPrompt
	select {
	case parsed = <-promptCh:
	case code := <-earlyExitCh:
		return nil, fmt.Errorf("codex exited %d before a device prompt", code)
	case <-timer.C:
		bufMu.Lock()
		promptSettled = true
		bufMu.Unlock()
		child.kill()
		return nil, errors.New("codex device-auth spawn timeout")
	}

	minutes := m.defaultExpiryMin
	if parsed.ExpiresInMinutes != nil {
		minutes = *parsed.ExpiresInMinutes
	}
	if minutes > maxDeviceExpiryMinutes {
		minutes = maxDeviceExpiryMinutes
	}
	flowID := randomUUIDv4()
	newRec := &deviceAuthRecord{
		flowID:           flowID,
		agentID:          agentID,
		phase:            "awaiting_user",
		verificationURL:  parsed.VerificationURL,
		userCode:         parsed.UserCode,
		expiresInMinutes: parsed.ExpiresInMinutes,
		expiresAt:        m.nowMs() + int64(minutes)*60000,
		child:            child,
	}

	m.mu.Lock()
	m.byFlow[flowID] = newRec
	m.flowByAgent[agentID] = flowID
	m.mu.Unlock()

	bufMu.Lock()
	rec = newRec
	bufMu.Unlock()

	m.log(fmt.Sprintf("byosub device-auth: %s flow=%s -> awaiting_user", agentID, flowID))
	return &authFlowStartResult{
		FlowID:           flowID,
		VerificationURL:  newRec.verificationURL,
		UserCode:         newRec.userCode,
		ExpiresInMinutes: newRec.expiresInMinutes,
		State:            "awaiting_user",
	}, nil
}

func (m *deviceAuthManager) onChildExit(rec *deviceAuthRecord, code int) {
	authRaw, err := os.ReadFile(codexStagingAuthJSONPath(m.openclawDir, rec.agentID))
	authPresent := err == nil
	m.mu.Lock()
	if rec.phase == "awaiting_user" {
		if code == 0 && authPresent {
			rec.phase = "capturing"
		} else if code == 0 {
			rec.phase = "failed"
			rec.reason = "codex exited 0 but no auth.json present"
		} else {
			rec.phase = "failed"
			rec.reason = fmt.Sprintf("codex device-auth exited %d", code)
		}
	}
	phase := rec.phase
	m.mu.Unlock()

	if code == 0 && authPresent && phase != "capturing" {
		m.log(fmt.Sprintf("byosub device-auth: WARN %s flow=%s codex completed post-terminal (phase=%s); credential on disk uncaptured", rec.agentID, rec.flowID, phase))
	}
	if phase == "capturing" {
		ok, reason := postSubscriptionCapture(context.Background(), m.baseURL, m.internalKey, m.lookup, m.httpClient, rec.flowID, string(authRaw))
		m.mu.Lock()
		if ok {
			rec.phase = "connected"
		} else {
			rec.phase = "failed"
			if reason == "" {
				reason = "unknown"
			}
			rec.reason = "capture failed: " + reason
		}
		m.reapLocked(rec)
		m.mu.Unlock()
		return
	}
	m.mu.Lock()
	m.reapLocked(rec)
	m.mu.Unlock()
}

type claudeSsoPrompt struct {
	VerificationURL  string
	ExpiresInMinutes *int
}

func parseClaudeSsoPrompt(output string) *claudeSsoPrompt {
	if !claudePromptMarkerRe.MatchString(output) {
		return nil
	}
	u := claudeAuthURLRe.FindString(output)
	if u == "" {
		return nil
	}
	return &claudeSsoPrompt{VerificationURL: u, ExpiresInMinutes: nil}
}

func claudeSsoStagingHomeDir(openclawDir, agentID string) string {
	return filepath.Join(openclawDir, "agents", agentID, "agent", "claude-home.sso-staging")
}

func claudeSsoCredentialsPath(openclawDir, agentID string) string {
	return filepath.Join(claudeSsoStagingHomeDir(openclawDir, agentID), ".claude", ".credentials.json")
}

type claudeSsoRecord struct {
	flowID           string
	agentID          string
	phase            string
	verificationURL  string
	expiresAt        int64
	expiresInMinutes *int
	reason           string
	cmd              *exec.Cmd
	stdin            io.WriteCloser
	killed           bool
	terminalAt       *int64
}

type claudeSsoManager struct {
	mu               sync.Mutex
	openclawDir      string
	baseURL          string
	internalKey      string
	claudeBin        string
	lookup           func(string) string
	httpClient       *http.Client
	nowMs            func() int64
	spawnTimeout     time.Duration
	terminalGraceMs  int64
	defaultExpiryMin int
	log              func(string)
	byFlow           map[string]*claudeSsoRecord
	flowByAgent      map[string]string
	inFlight         map[string]*deviceAuthInFlight
}

func newClaudeSsoManager(openclawDir, internalKey string, lookup func(string) string, logFn func(string)) *claudeSsoManager {
	if lookup == nil {
		lookup = os.Getenv
	}
	if logFn == nil {
		logFn = func(string) {}
	}
	return &claudeSsoManager{
		openclawDir:      openclawDir,
		baseURL:          defaultOctogeeAPIBaseURL(lookup),
		internalKey:      internalKey,
		claudeBin:        "claude",
		lookup:           lookup,
		nowMs:            func() int64 { return time.Now().UnixMilli() },
		spawnTimeout:     defaultSpawnTimeout,
		terminalGraceMs:  defaultTerminalGrace.Milliseconds(),
		defaultExpiryMin: defaultFlowExpiryMinutes,
		log:              logFn,
		byFlow:           map[string]*claudeSsoRecord{},
		flowByAgent:      map[string]string{},
		inFlight:         map[string]*deviceAuthInFlight{},
	}
}

func (m *claudeSsoManager) evictExpiredLocked() {
	now := m.nowMs()
	for fid, rec := range m.byFlow {
		if rec.terminalAt != nil && now-*rec.terminalAt >= m.terminalGraceMs {
			delete(m.byFlow, fid)
			if m.flowByAgent[rec.agentID] == fid {
				delete(m.flowByAgent, rec.agentID)
			}
		}
	}
}

func (m *claudeSsoManager) markTerminalLocked(rec *claudeSsoRecord, phase, reason string) {
	rec.phase = phase
	rec.reason = reason
	if !isFlowTerminal(phase) {
		return
	}
	if rec.terminalAt == nil {
		now := m.nowMs()
		rec.terminalAt = &now
	}
	if !rec.killed {
		rec.killed = true
		if rec.stdin != nil {
			_ = rec.stdin.Close()
		}
		if rec.cmd != nil && rec.cmd.Process != nil {
			_ = rec.cmd.Process.Kill()
		}
	}
	_ = os.RemoveAll(claudeSsoStagingHomeDir(m.openclawDir, rec.agentID))
	if m.flowByAgent[rec.agentID] == rec.flowID {
		delete(m.flowByAgent, rec.agentID)
	}
}

func (m *claudeSsoManager) statusLocked(rec *claudeSsoRecord) *authFlowStatusResult {
	if rec.phase == "awaiting_user" && m.nowMs() >= rec.expiresAt {
		m.markTerminalLocked(rec, "expired", "")
	}
	switch rec.phase {
	case "awaiting_user":
		return &authFlowStatusResult{
			State:            rec.phase,
			ExpiresInMinutes: expiresInMinutesFromNow(rec.expiresAt, m.nowMs()),
		}
	case "failed":
		return &authFlowStatusResult{State: "failed", Reason: rec.reason}
	default:
		return &authFlowStatusResult{State: rec.phase}
	}
}

func (m *claudeSsoManager) status(flowID string) *authFlowStatusResult {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.evictExpiredLocked()
	rec := m.byFlow[flowID]
	if rec == nil {
		return nil
	}
	return m.statusLocked(rec)
}

func (m *claudeSsoManager) submit(flowID, code string) *authFlowStatusResult {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec := m.byFlow[flowID]
	if rec == nil {
		return nil
	}
	if rec.phase == "awaiting_user" && m.nowMs() >= rec.expiresAt {
		m.markTerminalLocked(rec, "expired", "")
	}
	if rec.phase != "awaiting_user" {
		return m.statusLocked(rec)
	}
	trimmed := strings.TrimSpace(code)
	if trimmed == "" {
		m.markTerminalLocked(rec, "failed", "empty Claude SSO code")
		return m.statusLocked(rec)
	}
	rec.phase = "submitting"
	if rec.stdin != nil {
		_, _ = io.WriteString(rec.stdin, trimmed+"\n")
	}
	return m.statusLocked(rec)
}

func (m *claudeSsoManager) start(ctx context.Context, agentID string) (*authFlowStartResult, error) {
	if !prebootconfig.IsSafeAgentID(agentID) {
		return nil, fmt.Errorf("refusing to spawn Claude SSO for unsafe agentId %q", agentID)
	}
	m.mu.Lock()
	m.evictExpiredLocked()
	if fid := m.flowByAgent[agentID]; fid != "" {
		if rec := m.byFlow[fid]; rec != nil {
			if rec.phase == "awaiting_user" && m.nowMs() >= rec.expiresAt {
				m.markTerminalLocked(rec, "expired", "")
			}
			if rec.phase == "awaiting_user" || rec.phase == "submitting" {
				res := &authFlowStartResult{
					FlowID:           rec.flowID,
					VerificationURL:  rec.verificationURL,
					ExpiresInMinutes: rec.expiresInMinutes,
					State:            rec.phase,
				}
				m.mu.Unlock()
				return res, nil
			}
		}
	}
	if flight := m.inFlight[agentID]; flight != nil {
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-flight.done:
			return flight.result, flight.err
		}
	}
	flight := &deviceAuthInFlight{done: make(chan struct{})}
	m.inFlight[agentID] = flight
	m.mu.Unlock()

	res, err := m.beginFlow(agentID)

	m.mu.Lock()
	flight.result = res
	flight.err = err
	close(flight.done)
	delete(m.inFlight, agentID)
	m.mu.Unlock()
	return res, err
}

func (m *claudeSsoManager) beginFlow(agentID string) (*authFlowStartResult, error) {
	stagingHome := claudeSsoStagingHomeDir(m.openclawDir, agentID)
	if err := os.MkdirAll(stagingHome, 0o700); err != nil {
		return nil, err
	}
	cmd := exec.Command(m.claudeBin, "auth", "login", "--sso")
	cmd.Env = append(os.Environ(), "HOME="+stagingHome)
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(stagingHome)
		return nil, err
	}

	promptCh := make(chan *claudeSsoPrompt, 1)
	earlyExitCh := make(chan int, 1)
	var (
		bufMu   sync.Mutex
		buf     strings.Builder
		settled bool
		rec     *claudeSsoRecord
	)
	var readWG sync.WaitGroup
	pump := func(r io.Reader) {
		defer readWG.Done()
		tmp := make([]byte, 4096)
		for {
			n, rerr := r.Read(tmp)
			if n > 0 {
				bufMu.Lock()
				if !settled {
					buf.Write(tmp[:n])
					if parsed := parseClaudeSsoPrompt(buf.String()); parsed != nil {
						settled = true
						promptCh <- parsed
					}
				}
				bufMu.Unlock()
			}
			if rerr != nil {
				return
			}
		}
	}
	readWG.Add(2)
	go pump(stdout)
	go pump(stderr)

	go func() {
		readWG.Wait()
		werr := cmd.Wait()
		code := 0
		if werr != nil {
			var exitErr *exec.ExitError
			if errors.As(werr, &exitErr) {
				code = exitErr.ExitCode()
			} else {
				code = -1
			}
		}
		bufMu.Lock()
		wasSettled := settled
		settled = true
		r := rec
		bufMu.Unlock()
		if !wasSettled {
			earlyExitCh <- code
			return
		}
		if r != nil {
			m.onChildExit(r, code)
		}
	}()

	timer := time.NewTimer(m.spawnTimeout)
	defer timer.Stop()
	var parsed *claudeSsoPrompt
	select {
	case parsed = <-promptCh:
	case code := <-earlyExitCh:
		_ = os.RemoveAll(stagingHome)
		return nil, fmt.Errorf("claude exited %d before an SSO prompt", code)
	case <-timer.C:
		bufMu.Lock()
		settled = true
		bufMu.Unlock()
		_ = stdinPipe.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = os.RemoveAll(stagingHome)
		return nil, errors.New("claude SSO spawn timeout")
	}

	minutes := m.defaultExpiryMin
	if parsed.ExpiresInMinutes != nil {
		minutes = *parsed.ExpiresInMinutes
	}
	flowID := randomUUIDv4()
	newRec := &claudeSsoRecord{
		flowID:           flowID,
		agentID:          agentID,
		phase:            "awaiting_user",
		verificationURL:  parsed.VerificationURL,
		expiresInMinutes: parsed.ExpiresInMinutes,
		expiresAt:        m.nowMs() + int64(minutes)*60000,
		cmd:              cmd,
		stdin:            stdinPipe,
	}
	m.mu.Lock()
	m.byFlow[flowID] = newRec
	m.flowByAgent[agentID] = flowID
	m.mu.Unlock()

	bufMu.Lock()
	rec = newRec
	bufMu.Unlock()

	m.log(fmt.Sprintf("claude-sso: %s flow=%s -> awaiting_user", agentID, flowID))
	return &authFlowStartResult{
		FlowID:           flowID,
		VerificationURL:  newRec.verificationURL,
		ExpiresInMinutes: newRec.expiresInMinutes,
		State:            "awaiting_user",
	}, nil
}

func (m *claudeSsoManager) onChildExit(rec *claudeSsoRecord, code int) {
	m.mu.Lock()
	if isFlowTerminal(rec.phase) {
		m.mu.Unlock()
		return
	}
	if code != 0 {
		m.markTerminalLocked(rec, "failed", fmt.Sprintf("claude exited %d", code))
		m.mu.Unlock()
		return
	}
	rec.phase = "capturing"
	m.mu.Unlock()

	raw, err := os.ReadFile(claudeSsoCredentialsPath(m.openclawDir, rec.agentID))
	if err != nil {
		m.mu.Lock()
		if errors.Is(err, os.ErrNotExist) {
			m.markTerminalLocked(rec, "failed", "claude SSO completed without .credentials.json")
		} else {
			m.markTerminalLocked(rec, "failed", "claude SSO credential read failed: "+err.Error())
		}
		m.mu.Unlock()
		return
	}
	ok, reason := postSubscriptionCapture(context.Background(), m.baseURL, m.internalKey, m.lookup, m.httpClient, rec.flowID, string(raw))
	m.mu.Lock()
	if !ok {
		if reason == "" {
			reason = "capture failed"
		}
		m.markTerminalLocked(rec, "failed", reason)
	} else {
		m.markTerminalLocked(rec, "connected", "")
		m.log(fmt.Sprintf("claude-sso: %s flow=%s -> connected", rec.agentID, rec.flowID))
	}
	m.mu.Unlock()
}

type googlePlanOAuthClient struct {
	ClientID     string
	ClientSecret string
}

type googlePlanRecord struct {
	flowID           string
	agentID          string
	verifier         string
	state            string
	nonce            string
	clientID         string
	clientSecret     string
	verificationURL  string
	expiresAt        int64
	expiresInMinutes *int
	phase            string
	reason           string
	terminalAt       *int64
}

type googlePlanManager struct {
	mu               sync.Mutex
	openclawDir      string
	openclawInstall  string
	baseURL          string
	internalKey      string
	lookup           func(string) string
	httpClient       *http.Client
	nowMs            func() int64
	terminalGraceMs  int64
	defaultExpiryMin int
	log              func(string)
	byFlow           map[string]*googlePlanRecord
	flowByAgent      map[string]string
	reconsentAgents  map[string]bool
	cachedClient     *googlePlanOAuthClient
}

func newGooglePlanManager(openclawDir, internalKey string, lookup func(string) string, logFn func(string)) *googlePlanManager {
	if lookup == nil {
		lookup = os.Getenv
	}
	if logFn == nil {
		logFn = func(string) {}
	}
	return &googlePlanManager{
		openclawDir:      openclawDir,
		baseURL:          defaultOctogeeAPIBaseURL(lookup),
		internalKey:      internalKey,
		lookup:           lookup,
		nowMs:            func() int64 { return time.Now().UnixMilli() },
		terminalGraceMs:  defaultTerminalGrace.Milliseconds(),
		defaultExpiryMin: defaultGoogleExpiryMinutes,
		log:              logFn,
		byFlow:           map[string]*googlePlanRecord{},
		flowByAgent:      map[string]string{},
		reconsentAgents:  map[string]bool{},
	}
}

func (m *googlePlanManager) resolveOAuthClientLocked() (googlePlanOAuthClient, error) {
	if m.cachedClient != nil {
		return *m.cachedClient, nil
	}
	if id := strings.TrimSpace(m.lookup("OPENCLAW_GOOGLE_PLAN_CLIENT_ID")); id != "" {
		if sec := strings.TrimSpace(m.lookup("OPENCLAW_GOOGLE_PLAN_CLIENT_SECRET")); sec != "" {
			c := googlePlanOAuthClient{ClientID: id, ClientSecret: sec}
			m.cachedClient = &c
			return c, nil
		}
	}
	installDir := strings.TrimSpace(m.openclawInstall)
	if installDir == "" {
		installDir = strings.TrimSpace(m.lookup("OPENCLAW_INSTALL_DIR"))
	}
	var installRoot, runtimeRoot string
	if installDir == "" {
		var err error
		installRoot, runtimeRoot, err = runtimerestore.ResolveOpenClawInstallPaths("")
		if err != nil {
			installRoot = defaultOpenClawInstallDir
			runtimeRoot = defaultOpenClawInstallDir
		}
	} else {
		installRoot, _ = filepath.Abs(installDir)
		runtimeRoot = installRoot
		if info, err := os.Lstat(filepath.Join(installRoot, "runtime", "dist")); err == nil && info.IsDir() {
			runtimeRoot = filepath.Join(installRoot, "runtime")
		}
	}
	candidates := []string{
		filepath.Join(runtimeRoot, "dist", "extensions", "google", "plan-oauth.js"),
		filepath.Join(installRoot, "dist", "extensions", "google", "plan-oauth.js"),
		filepath.Join(installRoot, "extensions", "google", "plan-oauth.ts"),
	}
	seen := make(map[string]bool, len(candidates))
	for _, candidate := range candidates {
		if seen[candidate] {
			continue
		}
		seen[candidate] = true
		if c, ok := readOAuthClientFromOpenClawFile(installRoot, candidate); ok {
			m.cachedClient = &c
			return c, nil
		}
	}
	return googlePlanOAuthClient{}, errors.New("OpenClaw Google AI Plan OAuth client unavailable — install OpenClaw or set OPENCLAW_GOOGLE_PLAN_CLIENT_ID and OPENCLAW_GOOGLE_PLAN_CLIENT_SECRET")
}

func extractGoogleClientFromSource(src string) (googlePlanOAuthClient, bool) {
	m1 := googleClientIDRe.FindStringSubmatch(src)
	m2 := googleClientSecretRe.FindStringSubmatch(src)
	if len(m1) < 2 || len(m2) < 2 {
		return googlePlanOAuthClient{}, false
	}
	id := strings.TrimSpace(m1[1])
	sec := strings.TrimSpace(m2[1])
	if id == "" || sec == "" {
		return googlePlanOAuthClient{}, false
	}
	return googlePlanOAuthClient{ClientID: id, ClientSecret: sec}, true
}

func readOAuthClientFromOpenClawFile(installRoot, entryFile string) (googlePlanOAuthClient, bool) {
	raw, err := os.ReadFile(entryFile)
	if err != nil {
		return googlePlanOAuthClient{}, false
	}
	src := string(raw)
	if c, ok := extractGoogleClientFromSource(src); ok {
		return c, true
	}
	rootPrefix := installRoot + string(filepath.Separator)
	for _, m := range googleRelImportRe.FindAllStringSubmatch(src, -1) {
		target := filepath.Clean(filepath.Join(filepath.Dir(entryFile), m[1]))
		if !strings.HasPrefix(target, rootPrefix) {
			continue
		}
		chunkRaw, err := os.ReadFile(target)
		if err != nil {
			continue
		}
		if c, ok := extractGoogleClientFromSource(string(chunkRaw)); ok {
			return c, true
		}
	}
	return googlePlanOAuthClient{}, false
}

func (m *googlePlanManager) evictExpiredLocked() {
	now := m.nowMs()
	for fid, rec := range m.byFlow {
		if rec.terminalAt != nil && now-*rec.terminalAt >= m.terminalGraceMs {
			delete(m.byFlow, fid)
			if m.flowByAgent[rec.agentID] == fid {
				delete(m.flowByAgent, rec.agentID)
			}
		}
	}
}

func (m *googlePlanManager) markTerminalLocked(rec *googlePlanRecord, phase, reason string) {
	rec.phase = phase
	rec.reason = reason
	if !isFlowTerminal(phase) {
		return
	}
	if rec.terminalAt == nil {
		now := m.nowMs()
		rec.terminalAt = &now
	}
	if m.flowByAgent[rec.agentID] == rec.flowID {
		delete(m.flowByAgent, rec.agentID)
	}
}

func (m *googlePlanManager) statusLocked(rec *googlePlanRecord) *authFlowStatusResult {
	if rec.phase == "awaiting_user" && m.nowMs() >= rec.expiresAt {
		m.markTerminalLocked(rec, "expired", "")
	}
	switch rec.phase {
	case "awaiting_user":
		return &authFlowStatusResult{
			State:            rec.phase,
			ExpiresInMinutes: expiresInMinutesFromNow(rec.expiresAt, m.nowMs()),
		}
	case "failed":
		return &authFlowStatusResult{State: "failed", Reason: rec.reason}
	default:
		return &authFlowStatusResult{State: rec.phase}
	}
}

func (m *googlePlanManager) status(flowID string) *authFlowStatusResult {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.evictExpiredLocked()
	rec := m.byFlow[flowID]
	if rec == nil {
		return nil
	}
	return m.statusLocked(rec)
}

func (m *googlePlanManager) start(agentID string) (*authFlowStartResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.evictExpiredLocked()
	if fid := m.flowByAgent[agentID]; fid != "" {
		if rec := m.byFlow[fid]; rec != nil {
			if rec.phase == "awaiting_user" && m.nowMs() >= rec.expiresAt {
				m.markTerminalLocked(rec, "expired", "")
			}
			if rec.phase == "awaiting_user" || rec.phase == "submitting" || rec.phase == "capturing" {
				return &authFlowStartResult{
					FlowID:           rec.flowID,
					VerificationURL:  rec.verificationURL,
					ExpiresInMinutes: rec.expiresInMinutes,
					State:            rec.phase,
				}, nil
			}
		}
	}
	client, err := m.resolveOAuthClientLocked()
	if err != nil {
		return nil, err
	}
	flowID := randomUUIDv4()
	verifier := randomBase64URL(32)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	state := randomBase64URL(32)
	nonce := randomBase64URL(32)
	q := url.Values{
		"client_id":             {client.ClientID},
		"redirect_uri":          {googlePlanRedirectURI},
		"response_type":         {"code"},
		"scope":                 {googlePlanSignInScope},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"state":                 {state},
		"nonce":                 {nonce},
	}
	if m.reconsentAgents[agentID] {
		q.Set("prompt", "consent")
	}
	verificationURL := googlePlanAuthURL + "?" + q.Encode()
	mins := m.defaultExpiryMin
	rec := &googlePlanRecord{
		flowID:           flowID,
		agentID:          agentID,
		verifier:         verifier,
		state:            state,
		nonce:            nonce,
		clientID:         client.ClientID,
		clientSecret:     client.ClientSecret,
		verificationURL:  verificationURL,
		expiresInMinutes: &mins,
		expiresAt:        m.nowMs() + int64(mins)*60000,
		phase:            "awaiting_user",
	}
	m.byFlow[flowID] = rec
	m.flowByAgent[agentID] = flowID
	m.log(fmt.Sprintf("google-plan: %s flow=%s -> awaiting_user", agentID, flowID))
	return &authFlowStartResult{
		FlowID:           flowID,
		VerificationURL:  verificationURL,
		ExpiresInMinutes: rec.expiresInMinutes,
		State:            rec.phase,
	}, nil
}

func parseGooglePlanCallbackInput(rawInput, expectedState, expectedSignInURL string) (string, string) {
	value := strings.TrimSpace(rawInput)
	value = googleOuterQuoteRe.ReplaceAllString(value, "$2")
	value = strings.TrimSpace(value)
	if value == "" {
		return "", "Paste the redirect URL or authorization code after signing in."
	}
	parsedURL, urlErr := url.Parse(value)
	if urlErr != nil || parsedURL.Scheme == "" || parsedURL.Host == "" {
		parsedURL = nil
	}
	if parsedURL != nil {
		if strings.EqualFold(parsedURL.Hostname(), "accounts.google.com") && strings.HasPrefix(parsedURL.Path, "/signin/oauth/error") {
			return "", `This Google account is not enabled for Google AI Ultra plan sign-in ("Access blocked"). Use a Gemini API key instead.`
		}
		if expectedSignIn, err := url.Parse(expectedSignInURL); err == nil {
			if strings.EqualFold(parsedURL.Scheme, expectedSignIn.Scheme) &&
				strings.EqualFold(parsedURL.Host, expectedSignIn.Host) &&
				parsedURL.Path == expectedSignIn.Path {
				return "", "Paste the redirect URL after approving sign-in, not the Google sign-in page URL."
			}
		}
	}
	var code, state, cbErr string
	if parsedURL != nil {
		q := parsedURL.Query()
		code = strings.TrimSpace(q.Get("code"))
		state = strings.TrimSpace(q.Get("state"))
		cbErr = strings.TrimSpace(q.Get("error"))
	} else if googleQueryParamRe.MatchString(value) {
		q, _ := url.ParseQuery(strings.TrimLeft(value, "?#"))
		code = strings.TrimSpace(q.Get("code"))
		state = strings.TrimSpace(q.Get("state"))
		cbErr = strings.TrimSpace(q.Get("error"))
	} else {
		rawCode, rawState, _ := strings.Cut(value, "#")
		code = strings.TrimSpace(rawCode)
		state = strings.TrimSpace(rawState)
	}
	if state != "" && expectedState != "" && state != expectedState {
		return "", "That redirect belongs to an older sign-in attempt. Start again and paste the new redirect URL."
	}
	if cbErr != "" {
		if cbErr == "access_denied" {
			return "", "Google sign-in was cancelled or denied."
		}
		return "", fmt.Sprintf("Google sign-in failed (%s).", cbErr)
	}
	if code == "" {
		return "", "No authorization code found. Copy the entire redirect URL from your browser's address bar."
	}
	return code, ""
}

type dpopKeyPair struct {
	key *ecdsa.PrivateKey
	jwk map[string]any
}

func generateDpopKeyPair() (*dpopKeyPair, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	xBytes := make([]byte, 32)
	yBytes := make([]byte, 32)
	dBytes := make([]byte, 32)
	key.PublicKey.X.FillBytes(xBytes)
	key.PublicKey.Y.FillBytes(yBytes)
	key.D.FillBytes(dBytes)
	return &dpopKeyPair{
		key: key,
		jwk: map[string]any{
			"kty": "EC",
			"crv": "P-256",
			"x":   base64.RawURLEncoding.EncodeToString(xBytes),
			"y":   base64.RawURLEncoding.EncodeToString(yBytes),
			"d":   base64.RawURLEncoding.EncodeToString(dBytes),
		},
	}, nil
}

func createDpopProof(kp *dpopKeyPair, jti, nonce string, skewMs, nowMs int64) (string, error) {
	pubJWK := map[string]any{
		"kty": kp.jwk["kty"],
		"crv": kp.jwk["crv"],
		"x":   kp.jwk["x"],
		"y":   kp.jwk["y"],
	}
	hdrJSON, _ := json.Marshal(map[string]any{
		"typ": "dpop+jwt",
		"alg": "ES256",
		"jwk": pubJWK,
	})
	claims := map[string]any{
		"jti": jti,
		"htm": "POST",
		"htu": googlePlanTokenURL,
		"iat": (nowMs + skewMs) / 1000,
	}
	if nonce != "" {
		claims["nonce"] = nonce
	}
	payJSON, _ := json.Marshal(claims)
	signingInput := base64.RawURLEncoding.EncodeToString(hdrJSON) + "." + base64.RawURLEncoding.EncodeToString(payJSON)
	sum := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, kp.key, sum[:])
	if err != nil {
		return "", err
	}
	var sig [64]byte
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig[:]), nil
}

type googleTokenResponse struct {
	access           string
	expires          int64
	refresh          string
	refreshExpiresAt *int64
	scope            string
	idToken          string
	nonce            string
}

type tokenExchangeErr struct {
	msg       string
	reconsent bool
}

func (e *tokenExchangeErr) Error() string { return e.msg }

var defaultGoogleTokenClient = &http.Client{Timeout: googleTokenTimeout}

func (m *googlePlanManager) doTokenRequest(ctx context.Context, form url.Values, kp *dpopKeyPair, nonce string, skewMs int64) (int, http.Header, map[string]any, error) {
	refreshing := form.Get("grant_type") == "refresh_token"
	var jti string
	if refreshing {
		jti = randomBase64URL(24)
	} else {
		sum := sha256.Sum256([]byte(form.Get("code")))
		jti = base64.RawURLEncoding.EncodeToString(sum[:])
	}
	proofNonce := ""
	if refreshing {
		proofNonce = nonce
	}
	proof, err := createDpopProof(kp, jti, proofNonce, skewMs, m.nowMs())
	if err != nil {
		return 0, nil, nil, err
	}
	tctx, cancel := context.WithTimeout(ctx, googleTokenTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(tctx, http.MethodPost, googlePlanTokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("DPoP", proof)
	client := m.httpClient
	if client == nil {
		client = defaultGoogleTokenClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, googleTokenMaxBytes+1))
	if err != nil {
		return 0, nil, nil, err
	}
	if len(raw) > googleTokenMaxBytes {
		return 0, nil, nil, &tokenExchangeErr{msg: "Google token response exceeded size limit"}
	}
	var payload map[string]any
	_ = json.Unmarshal(raw, &payload)
	return resp.StatusCode, resp.Header, payload, nil
}

func (m *googlePlanManager) requestTokenWithDpopRetry(ctx context.Context, form url.Values, kp *dpopKeyPair, nonce string) (googleTokenResponse, error) {
	status, headers, payload, err := m.doTokenRequest(ctx, form, kp, nonce, 0)
	if err != nil {
		return googleTokenResponse{}, err
	}
	if form.Get("grant_type") == "refresh_token" && status == http.StatusBadRequest {
		retryNonce := headers.Get("dpop-nonce")
		errCode, _ := payload["error"].(string)
		if errCode == "use_dpop_nonce" && retryNonce != "" {
			nonce = retryNonce
			status, headers, payload, err = m.doTokenRequest(ctx, form, kp, nonce, 0)
			if err != nil {
				return googleTokenResponse{}, err
			}
		} else if errCode == "invalid_dpop_proof" {
			if dt, parseErr := http.ParseTime(headers.Get("date")); parseErr == nil {
				skew := dt.UnixMilli() - m.nowMs()
				status, headers, payload, err = m.doTokenRequest(ctx, form, kp, nonce, skew)
				if err != nil {
					return googleTokenResponse{}, err
				}
			}
		}
	}
	errCode := strings.TrimSpace(strVal(payload["error"]))
	if status < 200 || status >= 300 || payload == nil || errCode != "" {
		return googleTokenResponse{}, classifyGoogleTokenFailure(status, payload)
	}
	nowMs := m.nowMs()
	access := strings.TrimSpace(strVal(payload["access_token"]))
	expires := resolveDurationExpiresAtMs(payload["expires_in"], nowMs)
	if access == "" || expires == nil {
		return googleTokenResponse{}, &tokenExchangeErr{msg: "Google token response had no usable access_token or expires_in."}
	}
	nextNonce := headers.Get("dpop-nonce")
	if nextNonce == "" {
		nextNonce = nonce
	}
	return googleTokenResponse{
		access:           access,
		expires:          *expires,
		refresh:          strings.TrimSpace(strVal(payload["refresh_token"])),
		refreshExpiresAt: resolveDurationExpiresAtMs(payload["refresh_token_expires_in"], nowMs),
		scope:            strings.TrimSpace(strVal(payload["scope"])),
		idToken:          strings.TrimSpace(strVal(payload["id_token"])),
		nonce:            nextNonce,
	}, nil
}

func resolveDurationExpiresAtMs(raw any, nowMs int64) *int64 {
	f, ok := raw.(float64)
	if !ok || f <= 0 {
		return nil
	}
	v := nowMs + int64(f*1000)
	return &v
}

func classifyGoogleTokenFailure(status int, payload map[string]any) *tokenExchangeErr {
	errCode := strings.TrimSpace(strVal(payload["error"]))
	var bodyText string
	if payload != nil {
		b, _ := json.Marshal(payload)
		bodyText = string(b)
	}
	if status == http.StatusForbidden && googleServiceDisRe.MatchString(bodyText) {
		return &tokenExchangeErr{msg: "Google has disabled Gemini access for OpenClaw's sign-in. Use a Gemini API key instead."}
	}
	if status == http.StatusForbidden && googleScopeInsuffRe.MatchString(bodyText) {
		return &tokenExchangeErr{
			msg:       `Google sign-in finished without the Gemini permission. Try again and keep "Use your Google Account to access generative AI capabilities" checked.`,
			reconsent: true,
		}
	}
	if errCode == "invalid_dpop_proof" {
		return &tokenExchangeErr{msg: "Google couldn't verify the device proof for this sign-in. Try signing in again."}
	}
	if errCode == "invalid_grant" {
		return &tokenExchangeErr{msg: "Google rejected this authorization code or refresh grant. Start again and paste a fresh redirect URL."}
	}
	fallback := errCode
	if fallback == "" {
		fallback = fmt.Sprintf("HTTP %d", status)
	}
	return &tokenExchangeErr{msg: fmt.Sprintf("Google rejected this sign-in (%s).", fallback)}
}

func hasGooglePlanScope(scope string) bool {
	for _, s := range strings.Fields(scope) {
		if s == googlePlanScope {
			return true
		}
	}
	return false
}

func readGoogleIDTokenClaims(idToken, expectedNonce, expectedClientID string, nowMs int64) (string, string, error) {
	parts := strings.Split(idToken, ".")
	var claims map[string]any
	if len(parts) >= 2 {
		if raw, err := base64.RawURLEncoding.DecodeString(parts[1]); err == nil {
			_ = json.Unmarshal(raw, &claims)
		}
	}
	sub := strings.TrimSpace(strVal(claims["sub"]))
	iss := strVal(claims["iss"])
	exp, hasExp := claims["exp"].(float64)
	if sub == "" ||
		(iss != "https://accounts.google.com" && iss != "accounts.google.com") ||
		claims["aud"] != expectedClientID ||
		claims["nonce"] != expectedNonce ||
		!hasExp || exp*1000 < float64(nowMs-60000) {
		return "", "", &tokenExchangeErr{msg: "Google returned an ID token that does not match this sign-in."}
	}
	return sub, strings.TrimSpace(strVal(claims["email"])), nil
}

func (m *googlePlanManager) exchangeAuthorizationCode(ctx context.Context, rec *googlePlanRecord, code string) (string, error) {
	kp, err := generateDpopKeyPair()
	if err != nil {
		return "", err
	}
	token, err := m.requestTokenWithDpopRetry(ctx, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"code_verifier": {rec.verifier},
		"redirect_uri":  {googlePlanRedirectURI},
		"client_id":     {rec.clientID},
		"client_secret": {rec.clientSecret},
	}, kp, "")
	if err != nil {
		return "", err
	}
	if !hasGooglePlanScope(token.scope) || token.refresh == "" {
		msg := "Google returned no refresh token for this sign-in."
		if !hasGooglePlanScope(token.scope) {
			msg = `Google sign-in finished without the Gemini permission. When you sign in again, keep "Use your Google Account to access generative AI capabilities" checked.`
		}
		return "", &tokenExchangeErr{msg: msg, reconsent: true}
	}
	sub, email, err := readGoogleIDTokenClaims(token.idToken, rec.nonce, rec.clientID, m.nowMs())
	if err != nil {
		return "", err
	}
	refreshed, err := m.requestTokenWithDpopRetry(ctx, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {token.refresh},
		"client_id":     {rec.clientID},
		"client_secret": {rec.clientSecret},
	}, kp, token.nonce)
	if err != nil {
		return "", err
	}
	if refreshed.scope != "" && !hasGooglePlanScope(refreshed.scope) {
		return "", &tokenExchangeErr{
			msg:       `Google sign-in validation lost the Gemini permission. Sign in again and keep "Use your Google Account to access generative AI capabilities" checked.`,
			reconsent: true,
		}
	}
	refreshTok := refreshed.refresh
	if refreshTok == "" {
		refreshTok = token.refresh
	}
	dpopObj := map[string]any{"jwk": kp.jwk}
	if refreshed.nonce != "" {
		dpopObj["nonce"] = refreshed.nonce
	}
	payload := map[string]any{
		"type":             "oauth",
		"provider":         "google",
		"access":           refreshed.access,
		"refresh":          refreshTok,
		"expires":          refreshed.expires,
		"accountId":        sub,
		"subscriptionType": "google-ai-ultra",
		"dpop":             dpopObj,
	}
	if email != "" {
		payload["email"] = email
	}
	if refreshed.refreshExpiresAt != nil {
		payload["refreshExpiresAt"] = *refreshed.refreshExpiresAt
	} else if token.refreshExpiresAt != nil {
		payload["refreshExpiresAt"] = *token.refreshExpiresAt
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func (m *googlePlanManager) writeGooglePlanAuthProfile(ctx context.Context, agentID, credentialJSON string) error {
	if !prebootconfig.IsSafeAgentID(agentID) {
		return nil
	}
	storeReader := byosubsyncback.NodeStoreReader{LookupEnv: m.lookup}
	shared, err := storeReader.SharedAuthStoreUsable(ctx, m.openclawDir)
	if err != nil {
		return err
	}
	agentDir := filepath.Join(m.openclawDir, "agents", agentID, "agent")
	if shared {
		agentDir = filepath.Join(m.openclawDir, "agents", "main", "agent")
	}
	existingRaw, err := storeReader.ReadAuthProfileStore(ctx, agentDir)
	if err != nil {
		return err
	}
	nextStore, err := buildGooglePlanAuthProfilesStore(credentialJSON)
	if err != nil {
		return err
	}
	merged := mergeAuthProfileStore(existingRaw, nextStore)
	return storeReader.WriteAuthProfileStore(ctx, agentDir, merged)
}

func (m *googlePlanManager) submit(ctx context.Context, flowID, codeOrCallbackURL string) *authFlowStatusResult {
	m.mu.Lock()
	m.evictExpiredLocked()
	rec := m.byFlow[flowID]
	if rec == nil {
		m.mu.Unlock()
		return nil
	}
	if rec.phase == "awaiting_user" && m.nowMs() >= rec.expiresAt {
		m.markTerminalLocked(rec, "expired", "")
	}
	if rec.phase != "awaiting_user" {
		res := m.statusLocked(rec)
		m.mu.Unlock()
		return res
	}
	code, errReason := parseGooglePlanCallbackInput(codeOrCallbackURL, rec.state, rec.verificationURL)
	if errReason != "" {
		m.markTerminalLocked(rec, "failed", errReason)
		res := m.statusLocked(rec)
		m.mu.Unlock()
		return res
	}
	rec.phase = "submitting"
	m.mu.Unlock()

	credentialPayload, err := m.exchangeAuthorizationCode(ctx, rec, code)
	m.mu.Lock()
	if err != nil {
		var tex *tokenExchangeErr
		if errors.As(err, &tex) && tex.reconsent {
			m.reconsentAgents[rec.agentID] = true
		}
		m.markTerminalLocked(rec, "failed", err.Error())
		res := m.statusLocked(rec)
		m.mu.Unlock()
		return res
	}
	delete(m.reconsentAgents, rec.agentID)
	rec.phase = "capturing"
	m.mu.Unlock()

	ok, reason := postSubscriptionCapture(ctx, m.baseURL, m.internalKey, m.lookup, m.httpClient, rec.flowID, credentialPayload)
	if !ok {
		m.mu.Lock()
		if reason == "" {
			reason = "capture failed"
		}
		m.markTerminalLocked(rec, "failed", reason)
		res := m.statusLocked(rec)
		m.mu.Unlock()
		return res
	}
	if err := m.writeGooglePlanAuthProfile(ctx, rec.agentID, credentialPayload); err != nil {
		m.log(fmt.Sprintf("google-plan: auth store pre-write skipped for %s — %v", rec.agentID, err))
	}
	m.mu.Lock()
	m.markTerminalLocked(rec, "connected", "")
	res := m.statusLocked(rec)
	m.mu.Unlock()
	m.log(fmt.Sprintf("google-plan: %s flow=%s -> connected", rec.agentID, rec.flowID))
	return res
}

func subscriptionProfileID(provider string) string {
	switch provider {
	case "openai":
		return byosubsyncback.OpenAICodexDefaultProfileID
	case "anthropic":
		return byosubsyncback.ClaudeCLIDefaultProfileID
	case "google":
		return byosubsyncback.GooglePlanDefaultProfileID
	default:
		return ""
	}
}

func isExpiredClaudeSsoCredential(raw string, nowMs int64) bool {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "{") {
		return false
	}
	var parsed struct {
		ClaudeAiOAuth *struct {
			ExpiresAt *float64 `json:"expiresAt"`
		} `json:"claudeAiOauth"`
	}
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil || parsed.ClaudeAiOAuth == nil || parsed.ClaudeAiOAuth.ExpiresAt == nil {
		return false
	}
	exp := *parsed.ClaudeAiOAuth.ExpiresAt
	return exp > 0 && int64(exp) <= nowMs
}

func buildGooglePlanAuthProfilesStore(rawJSON string) (map[string]any, error) {
	var parsed map[string]any
	if err := json.Unmarshal([]byte(rawJSON), &parsed); err != nil || parsed == nil {
		return nil, errors.New("google-plan credential: not valid JSON")
	}
	if typ, exists := parsed["type"]; exists && typ != "oauth" {
		return nil, errors.New("google-plan credential: expected type oauth")
	}
	if prov, exists := parsed["provider"]; exists && prov != "google" {
		return nil, errors.New("google-plan credential: expected provider google")
	}
	access := strVal(parsed["access"])
	refresh := strVal(parsed["refresh"])
	exp, hasExp := parsed["expires"].(float64)
	if access == "" || refresh == "" || !hasExp || exp <= 0 {
		return nil, errors.New("google-plan credential: missing token or expires")
	}
	dpopMap := asMap(parsed["dpop"])
	jwkMap := asMap(dpopMap["jwk"])
	if dpopMap == nil || jwkMap == nil || jwkMap["kty"] != "EC" || jwkMap["crv"] != "P-256" ||
		strVal(jwkMap["x"]) == "" || strVal(jwkMap["y"]) == "" || strVal(jwkMap["d"]) == "" {
		return nil, errors.New("google-plan credential: invalid dpop config")
	}
	dpopOut := map[string]any{
		"jwk": map[string]any{
			"kty": "EC",
			"crv": "P-256",
			"x":   strVal(jwkMap["x"]),
			"y":   strVal(jwkMap["y"]),
			"d":   strVal(jwkMap["d"]),
		},
	}
	if rawNonce, exists := dpopMap["nonce"]; exists {
		nonce := strVal(rawNonce)
		if nonce == "" {
			return nil, errors.New("google-plan credential: invalid dpop.nonce")
		}
		dpopOut["nonce"] = nonce
	}
	cred := map[string]any{
		"type":         "oauth",
		"provider":     "google",
		"access":       access,
		"refresh":      refresh,
		"expires":      int64(exp),
		"dpop":         dpopOut,
		"copyToAgents": true,
	}
	for _, k := range []string{"accountId", "email", "subscriptionType"} {
		if v := strVal(parsed[k]); v != "" {
			cred[k] = v
		}
	}
	if refExp, ok := parsed["refreshExpiresAt"].(float64); ok && refExp > 0 {
		cred["refreshExpiresAt"] = int64(refExp)
	}
	return map[string]any{
		"version": 1,
		"profiles": map[string]any{
			byosubsyncback.GooglePlanDefaultProfileID: cred,
		},
	}, nil
}

func codexJWTClaimsMap(token string) map[string]any {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	var claims map[string]any
	if json.Unmarshal(raw, &claims) != nil {
		return nil
	}
	return claims
}

func buildCodexAuthProfilesStore(codexAuthJSON string) (map[string]any, error) {
	var parsed map[string]any
	if err := json.Unmarshal([]byte(codexAuthJSON), &parsed); err != nil || parsed == nil {
		return nil, errors.New("codex auth.json: unparseable JSON")
	}
	tokens := asMap(parsed["tokens"])
	access := strVal(tokens["access_token"])
	if access == "" {
		return nil, errors.New("codex auth.json: missing tokens.access_token")
	}
	refresh := strVal(tokens["refresh_token"])
	if refresh == "" {
		return nil, errors.New("codex auth.json: missing tokens.refresh_token")
	}
	var expires int64
	if claims := codexJWTClaimsMap(access); claims != nil {
		if exp, ok := claims["exp"].(float64); ok && exp > 0 {
			expires = int64(exp) * 1000
		}
	}
	profile := map[string]any{
		"type":         "oauth",
		"provider":     "openai",
		"access":       access,
		"refresh":      refresh,
		"expires":      expires,
		"copyToAgents": true,
	}
	if aid := strVal(tokens["account_id"]); aid != "" {
		profile["accountId"] = aid
	}
	if idTok := strVal(tokens["id_token"]); idTok != "" {
		profile["idToken"] = idTok
		if idClaims := codexJWTClaimsMap(idTok); idClaims != nil {
			if oc := asMap(idClaims["https://api.openai.com/auth"]); oc != nil {
				if plan := strVal(oc["chatgpt_plan_type"]); plan != "" {
					profile["chatgptPlanType"] = plan
				}
			}
			if email := strVal(idClaims["email"]); email != "" {
				profile["email"] = email
			}
		}
	}
	return map[string]any{
		"version": 1,
		"profiles": map[string]any{
			byosubsyncback.OpenAICodexDefaultProfileID: profile,
		},
	}, nil
}

func parseClaudeCliSsoCredential(raw string) (map[string]any, error) {
	var parsed map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil || parsed == nil {
		return nil, errors.New("claude-cli SSO credential: not valid JSON")
	}
	oauth := asMap(parsed["claudeAiOauth"])
	if oauth == nil {
		return nil, errors.New("claude-cli SSO credential: missing claudeAiOauth object")
	}
	access := strVal(oauth["accessToken"])
	refresh := strVal(oauth["refreshToken"])
	exp, hasExp := oauth["expiresAt"].(float64)
	if access == "" || refresh == "" || !hasExp || exp <= 0 {
		return nil, errors.New("claude-cli SSO credential: invalid claudeAiOauth")
	}
	return map[string]any{
		"type":         "oauth",
		"provider":     "anthropic",
		"access":       access,
		"refresh":      refresh,
		"expires":      int64(exp),
		"copyToAgents": true,
	}, nil
}

func buildClaudeCliAuthProfilesStore(token string, nowMs int64) (map[string]any, error) {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return nil, errors.New("claude-cli credential: empty setup-token")
	}
	var profile map[string]any
	if strings.HasPrefix(trimmed, "{") {
		p, err := parseClaudeCliSsoCredential(trimmed)
		if err != nil {
			return nil, err
		}
		if pExp, _ := p["expires"].(int64); pExp <= nowMs {
			return nil, errors.New("claude-cli SSO credential: expired")
		}
		profile = p
	} else {
		profile = map[string]any{
			"type":         "oauth",
			"provider":     "anthropic",
			"access":       trimmed,
			"expires":      nowMs + claudeCliTokenTTLMs,
			"copyToAgents": true,
		}
	}
	return map[string]any{
		"version": 1,
		"profiles": map[string]any{
			byosubsyncback.ClaudeCLIDefaultProfileID: profile,
		},
	}, nil
}

func mergeAuthProfileStore(existingRaw *string, next map[string]any) map[string]any {
	var existing map[string]any
	if existingRaw != nil {
		_ = json.Unmarshal([]byte(*existingRaw), &existing)
	}
	existingProfiles := asMap(existing["profiles"])
	nextProfiles := asMap(next["profiles"])
	mergedProfiles := map[string]any{}
	for k, v := range existingProfiles {
		mergedProfiles[k] = v
	}
	for k, v := range nextProfiles {
		mergedProfiles[k] = v
	}
	out := map[string]any{}
	for k, v := range next {
		out[k] = v
	}
	out["profiles"] = mergedProfiles
	return out
}

func canReplaceExpiredCredential(existing map[string]any, next map[string]any, profileID string, requireNewRefresh bool, nowMs int64) bool {
	before := asMap(asMap(existing["profiles"])[profileID])
	after := asMap(asMap(next["profiles"])[profileID])
	afterExp, okExp := after["expires"].(int64)
	if !okExp {
		if f, ok := after["expires"].(float64); ok {
			afterExp = int64(f)
			okExp = true
		}
	}
	if !okExp || afterExp <= nowMs || strVal(before["access"]) == strVal(after["access"]) {
		return false
	}
	beforeRefresh, okRef := before["refresh"].(string)
	if !okRef {
		return false
	}
	afterRefresh := strVal(after["refresh"])
	if !strings.HasPrefix(beforeRefresh, "openclaw-oauth-refresh-fence:v1:") {
		if requireNewRefresh {
			return beforeRefresh != afterRefresh
		}
		return true
	}
	m := oauthRefreshFenceRe.FindStringSubmatch(beforeRefresh)
	if len(m) < 2 {
		return false
	}
	genInput, _ := json.Marshal([]any{
		"openclaw.oauth-refresh-generation",
		1,
		profileID,
		before["provider"],
		"refresh",
		afterRefresh,
	})
	sum := sha256.Sum256(genInput)
	return m[1] != hex.EncodeToString(sum[:])
}

func profileExpiredInStore(store map[string]any, profileID string, nowMs int64) bool {
	entry := asMap(asMap(store["profiles"])[profileID])
	exp, ok := entry["expires"].(float64)
	return ok && exp > 0 && int64(exp) <= nowMs
}

func readSubscriptionProfiles(ctx context.Context, storeReader byosubsyncback.NodeStoreReader, agentDir string) (store, profiles map[string]any, err error) {
	raw, err := storeReader.ReadAuthProfileStore(ctx, agentDir)
	if err != nil || raw == nil {
		return nil, nil, err
	}
	if err := json.Unmarshal([]byte(*raw), &store); err != nil {
		return nil, nil, fmt.Errorf("auth profile store: %w", err)
	}
	return store, asMap(store["profiles"]), nil
}

func removeSubscriptionProfiles(ctx context.Context, storeReader byosubsyncback.NodeStoreReader, agentDir string, providers []string) error {
	if len(providers) == 0 {
		return nil
	}
	store, profiles, err := readSubscriptionProfiles(ctx, storeReader, agentDir)
	if err != nil {
		return err
	}
	removed := false
	for _, p := range providers {
		pid := subscriptionProfileID(p)
		if _, exists := profiles[pid]; exists {
			delete(profiles, pid)
			removed = true
		}
	}
	if !removed {
		return nil
	}
	if len(profiles) == 0 {
		return storeReader.DeleteAuthProfileStore(ctx, agentDir)
	}
	return storeReader.WriteAuthProfileStore(ctx, agentDir, store)
}

// The stored profile claims the native login, so it is stored only once the new
// login is on disk, and taken back when that login does not land.
func replaceClaudeLogin(login, credential string, storeProfile, restoreProfiles func() error) error {
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, []byte(credential), "", "  "); err != nil {
		return err
	}
	pretty.WriteByte('\n')
	dir, tmp := filepath.Dir(login), login+".tmp"
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(dir, 0o700)
	if err := removeIfPresent(tmp); err != nil {
		return err
	}
	defer os.Remove(tmp)
	if err := os.WriteFile(tmp, pretty.Bytes(), 0o600); err != nil {
		return err
	}
	if err := storeProfile(); err != nil {
		return err
	}
	if err := os.Rename(tmp, login); err != nil {
		if restoreErr := restoreProfiles(); restoreErr != nil {
			return errors.Join(err, fmt.Errorf("the stored Claude profile still claims a login that was not written: %w", restoreErr))
		}
		return err
	}
	return nil
}

// A stored Claude profile is the only proof that this gateway wrote the native login.
// Callers keep those profiles while this fails, so that a retry still has that proof.
func removeOwnedClaudeLogin(ctx context.Context, storeReader byosubsyncback.NodeStoreReader, login string, agentDirs []string) error {
	if _, err := os.Lstat(login); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	var unreadable []error
	for _, dir := range agentDirs {
		_, profiles, err := readSubscriptionProfiles(ctx, storeReader, dir)
		if _, owned := profiles[byosubsyncback.ClaudeCLIDefaultProfileID]; owned {
			return removeIfPresent(login)
		}
		unreadable = append(unreadable, err)
	}
	return errors.Join(unreadable...)
}

func removeStaleCodexAuthJSON(openclawDir, agentID string) error {
	authJSON := filepath.Join(openclawDir, "agents", agentID, "agent", "codex-home", "auth.json")
	return errors.Join(removeIfPresent(authJSON), removeIfPresent(authJSON+".tmp"), removeIfPresent(authJSON+".promote.tmp"))
}

func removeIfPresent(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func reconcileOpenClawProfiles(
	ctx context.Context,
	openclawDir, homeDir string,
	in subscriptionInput,
	rpc GatewayRPCClient,
	lookup func(string) string,
	logFn func(string),
) (json.RawMessage, error) {
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}
	storeReader := byosubsyncback.NodeStoreReader{LookupEnv: lookup}
	shared, err := storeReader.SharedAuthStoreUsable(ctx, openclawDir)
	if err != nil {
		return nil, err
	}
	nowMs := time.Now().UnixMilli()
	expired := []string{}
	disconnectedSet := map[string]bool{}
	for _, d := range in.Disconnected {
		disconnectedSet[d] = true
	}
	active := make([]fleetbroker.SubscriptionCredential, 0, len(in.Credentials))
	activeSet := map[string]bool{}
	for _, cred := range in.Credentials {
		if cred.Provider == "anthropic" && isExpiredClaudeSsoCredential(cred.Credential, nowMs) {
			expired = append(expired, cred.Provider)
			disconnectedSet[cred.Provider] = true
			continue
		}
		active = append(active, cred)
		activeSet[cred.Provider] = true
	}
	disconnected := make([]string, 0, len(disconnectedSet))
	for d := range disconnectedSet {
		disconnected = append(disconnected, d)
	}
	sort.Strings(disconnected)

	var failures []error
	targetAgentID := in.AgentID
	if shared {
		targetAgentID = "main"
	}
	for _, item := range active {
		agentDir := filepath.Join(openclawDir, "agents", targetAgentID, "agent")
		switch item.Provider {
		case "anthropic":
			nextStore, err := buildClaudeCliAuthProfilesStore(item.Credential, nowMs)
			if err != nil {
				return nil, errors.New("profile restoration failed")
			}
			existingRaw, err := storeReader.ReadAuthProfileStore(ctx, agentDir)
			if err != nil {
				return nil, err
			}
			storeProfile := func() error {
				return storeReader.WriteAuthProfileStore(ctx, agentDir, mergeAuthProfileStore(existingRaw, nextStore))
			}
			trimmed := strings.TrimSpace(item.Credential)
			if !strings.HasPrefix(trimmed, "{") {
				if err := storeProfile(); err != nil {
					return nil, err
				}
				continue
			}
			restoreProfiles := func() error {
				if existingRaw == nil || !json.Valid([]byte(*existingRaw)) {
					return storeReader.DeleteAuthProfileStore(ctx, agentDir)
				}
				return storeReader.WriteAuthProfileStore(ctx, agentDir, json.RawMessage(*existingRaw))
			}
			if err := replaceClaudeLogin(filepath.Join(homeDir, ".claude", ".credentials.json"), trimmed, storeProfile, restoreProfiles); err != nil {
				return nil, err
			}
		case "openai", "google":
			if item.Provider == "openai" {
				if err := removeStaleCodexAuthJSON(openclawDir, targetAgentID); err != nil {
					failures = append(failures, err)
					delete(activeSet, item.Provider)
					continue
				}
			}
			existingRaw, err := storeReader.ReadAuthProfileStore(ctx, agentDir)
			if err != nil {
				return nil, err
			}
			var existingMap map[string]any
			if existingRaw != nil {
				_ = json.Unmarshal([]byte(*existingRaw), &existingMap)
			}
			profileID := subscriptionProfileID(item.Provider)
			stateRaw, err := storeReader.ReadAuthProfileState(ctx, agentDir)
			if err != nil {
				return nil, err
			}
			if stateRaw == nil {
				if legacy, err := os.ReadFile(filepath.Join(agentDir, "auth-state.json")); err == nil {
					s := string(legacy)
					stateRaw = &s
				}
			}
			usable := byosubsyncback.BuildCodexAuthJSONFromStore(strPtrOrEmpty(existingRaw)) != nil
			if item.Provider == "google" {
				usable = byosubsyncback.BuildGooglePlanCredentialJSONFromStore(strPtrOrEmpty(existingRaw)) != nil
			}
			action := "write"
			if usable && byosubsyncback.DeriveCodexAuthHealth(stateRaw, profileID, nowMs) != "needs_reauth" {
				action = "skip"
			}
			compare := usable && profileExpiredInStore(existingMap, profileID, nowMs)
			if !compare && action == "skip" {
				continue
			}
			var nextStore map[string]any
			if item.Provider == "google" {
				nextStore, err = buildGooglePlanAuthProfilesStore(item.Credential)
			} else {
				nextStore, err = buildCodexAuthProfilesStore(item.Credential)
			}
			if err != nil {
				return nil, errors.New("profile restoration failed")
			}
			if compare && !canReplaceExpiredCredential(existingMap, nextStore, profileID, item.Provider == "openai", nowMs) {
				continue
			}
			if err := storeReader.WriteAuthProfileStore(ctx, agentDir, mergeAuthProfileStore(existingRaw, nextStore)); err != nil {
				return nil, err
			}
		}
	}

	// Finish every removal before reporting a failure, so that a retry has less left to remove.
	agentDir := func(agentID string) string { return filepath.Join(openclawDir, "agents", agentID, "agent") }
	var agentDirs []string
	if shared {
		agentDirs = append(agentDirs, agentDir("main"))
	}
	for _, agentID := range in.AgentIDs {
		agentDirs = append(agentDirs, agentDir(agentID))
	}
	if disconnectedSet["anthropic"] {
		if err := removeOwnedClaudeLogin(ctx, storeReader, filepath.Join(homeDir, ".claude", ".credentials.json"), agentDirs); err != nil {
			failures = append(failures, err)
			disconnected = slices.DeleteFunc(disconnected, func(provider string) bool { return provider == "anthropic" })
		}
	}
	for _, dir := range agentDirs {
		failures = append(failures, removeSubscriptionProfiles(ctx, storeReader, dir, disconnected))
	}
	providers := make([]string, 0, len(activeSet))
	for p := range activeSet {
		providers = append(providers, p)
	}
	sort.Strings(providers)
	for _, agentID := range in.AgentIDs {
		if shared {
			failures = append(failures, removeSubscriptionProfiles(ctx, storeReader, agentDir(agentID), providers))
		}
		if shared || disconnectedSet["openai"] {
			failures = append(failures, removeStaleCodexAuthJSON(openclawDir, agentID))
		}
	}
	if err := errors.Join(failures...); err != nil {
		return nil, err
	}
	if len(providers) == 0 {
		out, _ := json.Marshal(map[string]any{
			"ready":   true,
			"expired": expired,
		})
		return out, nil
	}
	patched, restartRequired := applyOauthRuntimeModelAllowlist(ctx, rpc, providers, logFn)
	out, _ := json.Marshal(map[string]any{
		"ready":           patched,
		"restartRequired": restartRequired,
		"expired":         expired,
	})
	return out, nil
}

func strPtrOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func applyOauthRuntimeModelAllowlist(ctx context.Context, rpc GatewayRPCClient, providers []string, logFn func(string)) (bool, bool) {
	if rpc == nil {
		return false, false
	}
	models := map[string]any{}
	enableCodex := false
	enableClaudeCli := false
	enableGoogle := false
	for _, p := range providers {
		switch p {
		case "openai":
			enableCodex = true
			models["openai/gpt-5.6-luna"] = map[string]any{"agentRuntime": map[string]any{"id": "codex"}}
			for _, entry := range prebootconfig.ModelCatalogForProvider("openai") {
				models["openai/"+entry.ID] = map[string]any{"agentRuntime": map[string]any{"id": "codex"}}
			}
		case "anthropic":
			enableClaudeCli = true
			for _, ref := range []string{
				"claude-cli/claude-opus-5",
				"claude-cli/claude-sonnet-5",
				"claude-cli/claude-opus-4-8",
				"claude-cli/claude-opus-4-7",
				"claude-cli/claude-sonnet-4-6",
				"claude-cli/claude-opus-4-6",
			} {
				models[ref] = map[string]any{}
			}
		case "google":
			enableGoogle = true
			for _, ref := range []string{
				"google/gemini-4-hydrogen",
				"google/gemini-4-neon",
				"google/gemini-4-carbon",
				"google/gemini-3.5-flash-lite",
				"google/gemini-flash-lite-latest",
			} {
				models[ref] = map[string]any{}
			}
		}
	}
	if len(models) == 0 {
		return false, false
	}
	pluginEntries := map[string]any{}
	if enableCodex {
		pluginEntries["codex"] = map[string]any{
			"enabled": true,
			"config": map[string]any{
				"appServer": map[string]any{
					"sandbox":        "danger-full-access",
					"approvalPolicy": "never",
				},
			},
		}
	}
	if enableGoogle {
		pluginEntries["google"] = map[string]any{"enabled": true}
	}
	receipt, err := ApplyConfigPatch(ctx, ApplyConfigPatchArgs{
		LogPrefix: "[byot-sync:oauth-runtime]",
		BuildPatch: func(current any) (any, error) {
			patch := map[string]any{
				"agents": map[string]any{
					"defaults": map[string]any{"models": models},
				},
			}
			plugins := map[string]any{}
			if enableGoogle {
				if rawAllow, ok := asMap(asMap(current)["plugins"])["allow"].([]any); ok {
					hasGoogle := false
					allow := make([]any, 0, len(rawAllow)+1)
					for _, item := range rawAllow {
						if s, ok := item.(string); ok {
							allow = append(allow, s)
							if s == "google" {
								hasGoogle = true
							}
						}
					}
					if !hasGoogle {
						plugins["allow"] = append(allow, "google")
					}
				}
			}
			if len(pluginEntries) > 0 {
				plugins["entries"] = pluginEntries
			}
			if len(plugins) > 0 {
				patch["plugins"] = plugins
			}
			return patch, nil
		},
	}, ApplyConfigPatchOptions{
		RPC:           rpc,
		MaxRetries:    1 << 30,
		TotalDeadline: 120 * time.Second,
		Log:           logFn,
	})
	if err != nil {
		if logFn != nil {
			logFn(fmt.Sprintf("OAuth runtime allowlist patch failed: %v", err))
		}
		return false, false
	}
	changed := !receipt.Noop
	return true, changed && enableClaudeCli
}

package provisioner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

const (
	DashboardBridgeCapabilityFile  = "dashboard_bridge.capability.json"
	DashboardBridgeCapabilityTTLMs = 15_000
	DashboardBridgeProtocol        = "openclaw-dashboard-bridge"
	DashboardBridgeProtocolVersion = 1
	SystemConfigStatusPublishHBMs  = 10_000
	DashboardClockSkewMs           = 5_000
)

var instanceIDRe = regexp.MustCompile(`^[A-Za-z0-9._:-]{8,128}$`)

type DashboardControlObservation struct {
	DashboardControlState      string
	DashboardControlProtocol   map[string]any
	DashboardControlObservedAt string
}

func ObserveDashboardControl(openclawDir, gatewayID string, nowMs int64) (DashboardControlObservation, error) {
	capPath := filepath.Join(openclawDir, DashboardBridgeCapabilityFile)
	raw, err := os.ReadFile(capPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return DashboardControlObservation{DashboardControlState: "missing"}, nil
		}
		return DashboardControlObservation{}, err
	}
	var capDoc map[string]any
	if err := json.Unmarshal(raw, &capDoc); err != nil || capDoc == nil {
		return DashboardControlObservation{DashboardControlState: "invalid"}, nil
	}
	proto, _ := capDoc["protocol"].(string)
	ver, okVer := jsonNumberFloat(capDoc["version"])
	revID, _ := capDoc["revisionId"].(string)
	instID, _ := capDoc["instanceId"].(string)
	if proto != DashboardBridgeProtocol || !okVer || ver != DashboardBridgeProtocolVersion || gatewayID == "" || revID != gatewayID || !instanceIDRe.MatchString(instID) {
		return DashboardControlObservation{DashboardControlState: "invalid"}, nil
	}
	obsStr, _ := capDoc["observedAt"].(string)
	if obsStr == "" || len(obsStr) > 40 {
		return DashboardControlObservation{DashboardControlState: "invalid"}, nil
	}
	obsTime, err := time.Parse("2006-01-02T15:04:05.000Z", obsStr)
	if err != nil || obsTime.UTC().Format("2006-01-02T15:04:05.000Z") != obsStr {
		return DashboardControlObservation{DashboardControlState: "invalid"}, nil
	}
	obsMs := obsTime.UnixMilli()
	st, err := os.Stat(capPath)
	if err != nil {
		return DashboardControlObservation{DashboardControlState: "invalid"}, nil
	}
	mtimeMs := st.ModTime().UnixMilli()
	if !st.Mode().IsRegular() || mtimeMs > nowMs+DashboardClockSkewMs || obsMs > nowMs+DashboardClockSkewMs {
		return DashboardControlObservation{DashboardControlState: "invalid"}, nil
	}
	if nowMs-mtimeMs > DashboardBridgeCapabilityTTLMs || nowMs-obsMs > DashboardBridgeCapabilityTTLMs {
		return DashboardControlObservation{DashboardControlState: "stale"}, nil
	}
	return DashboardControlObservation{
		DashboardControlState: "ready",
		DashboardControlProtocol: map[string]any{
			"protocol": DashboardBridgeProtocol,
			"version":  DashboardBridgeProtocolVersion,
		},
		DashboardControlObservedAt: obsStr,
	}, nil
}

var defaultHealthClient = &http.Client{Timeout: 30 * time.Second}

func ProbeOpenClawHealth(ctx context.Context, client *http.Client, healthURL string, timeout time.Duration) bool {
	if strings.TrimSpace(healthURL) == "" {
		healthURL = "http://127.0.0.1:18789/healthz"
	}
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	if client == nil {
		client = defaultHealthClient
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, healthURL, nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

type RuntimeHealthOptions struct {
	OpenClawDir             string
	LookupEnv               func(string) string
	ProbeHealthy            func(context.Context) bool
	OpenClawVersionFn       func() string
	FallbackOpenClawForkSha string
	Now                     func() time.Time
}

type InitialRuntimeStatusOptions struct {
	OpenClawDir        string
	BinaryPath         string
	LookupEnv          func(string) string
	BuildMetadataPaths []string
	Now                func() time.Time
}

// PublishInitialRuntimeStatus immediately writes an initial system_config.status.json
// using fast on-disk build-info metadata so gateway-edge CapabilityHeartbeat never
// stalls waiting for a 5s ticker or synchronous openclaw --version subprocess.
func PublishInitialRuntimeStatus(openclawDir, binaryPath string, lookup func(string) string, nowFn func() time.Time) (string, bool) {
	info, needsProbe := PublishInitialRuntimeStatusWithOptions(InitialRuntimeStatusOptions{
		OpenClawDir: openclawDir,
		BinaryPath:  binaryPath,
		LookupEnv:   lookup,
		Now:         nowFn,
	})
	return info.Version, needsProbe
}

// PublishInitialRuntimeStatusWithOptions publishes initial runtime status using
// explicit metadata candidate paths when BuildMetadataPaths is non-nil and
// returns the resolved build info alongside whether an async version probe is needed.
func PublishInitialRuntimeStatusWithOptions(opts InitialRuntimeStatusOptions) (OpenClawBuildInfo, bool) {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	info := ReadFastOpenClawBuildInfoWithOptions(OpenClawBuildInfoOptions{
		BinaryPath:         opts.BinaryPath,
		LookupEnv:          opts.LookupEnv,
		BuildMetadataPaths: opts.BuildMetadataPaths,
	})
	version := strings.TrimSpace(info.Version)
	needsAsyncProbe := false
	if version == "" || version == "unknown" {
		version = "unknown"
		needsAsyncProbe = true
	}
	commit := strings.TrimSpace(info.Commit)
	if commit == "" {
		commit = "unknown"
	}
	current := sysconfig.ReadFullStatus(opts.OpenClawDir)
	patch := map[string]any{
		"openclawVersion": version,
		"openclawForkSha": commit,
	}
	if state, ok := current["state"]; ok && state != nil {
		patch["state"] = state
	}
	_, _ = sysconfig.UpdateStatus(opts.OpenClawDir, patch, nowFn)
	return OpenClawBuildInfo{Version: version, Commit: commit}, needsAsyncProbe
}

// StartAsyncOpenClawVersionProbe resolves openclaw --version in the background
// and updates system_config.status.json when a concrete version is discovered.
func StartAsyncOpenClawVersionProbe(ctx context.Context, openclawDir, binaryPath string, probeFn func(string) string, onUpdated func(string)) {
	if ctx != nil && ctx.Err() != nil {
		return
	}
	if probeFn == nil {
		probeFn = ProbeOpenClawVersion
	}
	probed := strings.TrimSpace(probeFn(binaryPath))
	if probed == "" || probed == "unknown" {
		return
	}
	if ctx != nil && ctx.Err() != nil {
		return
	}
	_, _ = sysconfig.UpdateStatus(openclawDir, map[string]any{
		"openclawVersion": probed,
	}, time.Now)
	if onUpdated != nil {
		onUpdated(probed)
	}
}

func RefreshSystemConfigRuntimeHealth(ctx context.Context, opts RuntimeHealthOptions) (map[string]any, error) {
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	observedAt := nowFn()
	current := sysconfig.ReadFullStatus(opts.OpenClawDir)
	gatewayID := strings.TrimSpace(lookup("GATEWAY_ID"))
	dashboard, err := ObserveDashboardControl(opts.OpenClawDir, gatewayID, observedAt.UnixMilli())
	if err != nil {
		return nil, err
	}
	var healthy bool
	if opts.ProbeHealthy != nil {
		healthy = opts.ProbeHealthy(ctx)
	} else {
		healthy = ProbeOpenClawHealth(ctx, nil, lookup("OPENCLAW_HEALTH_URL"), 2*time.Second)
	}
	dashboardRequired := lookup("OPENCLAW_DASHBOARD_BRIDGE_REQUIRED") == "true"
	dashboardReady := dashboard.DashboardControlState == "ready"
	runtimeHealth := "healthy"
	runtimeReady := true
	if !healthy {
		runtimeHealth = "unhealthy"
		runtimeReady = false
	} else if dashboardRequired && !dashboardReady {
		runtimeHealth = "repair"
		runtimeReady = false
	}
	ocVer := strings.TrimSpace(lookup("OPENCLAW_VERSION"))
	if ocVer == "" && opts.OpenClawVersionFn != nil {
		ocVer = strings.TrimSpace(opts.OpenClawVersionFn())
	}
	if ocVer == "" {
		ocVer = "unknown"
	}
	ocSha := strings.TrimSpace(lookup("OPENCLAW_FORK_SHA"))
	if ocSha == "" {
		ocSha = strings.TrimSpace(opts.FallbackOpenClawForkSha)
	}
	if ocSha == "" {
		ocSha = "unknown"
	}
	patch := map[string]any{
		"state":                  current["state"],
		"dashboardControlState":  dashboard.DashboardControlState,
		"openclawVersion":        ocVer,
		"openclawForkSha":        ocSha,
		"runtimeHealth":          runtimeHealth,
		"runtimeReady":           runtimeReady,
		"runtimeHealthCheckedAt": observedAt.UTC().Format("2006-01-02T15:04:05.000Z"),
	}
	if dashboard.DashboardControlProtocol != nil {
		patch["dashboardControlProtocol"] = dashboard.DashboardControlProtocol
	}
	if dashboard.DashboardControlObservedAt != "" {
		patch["dashboardControlObservedAt"] = dashboard.DashboardControlObservedAt
	}
	return sysconfig.UpdateStatus(opts.OpenClawDir, patch, nowFn)
}

func statusFingerprint(status map[string]any) string {
	cloned := make(map[string]any, len(status))
	for k, v := range status {
		if k == "runtimeHealthCheckedAt" || k == "updatedAt" {
			continue
		}
		cloned[k] = v
	}
	sum := sha256.Sum256([]byte(stableJSONString(cloned)))
	return hex.EncodeToString(sum[:])
}

func stableJSONString(v any) string {
	switch val := v.(type) {
	case nil:
		return "null"
	case bool:
		if val {
			return "true"
		}
		return "false"
	case float64, float32, int, int64:
		b, _ := json.Marshal(val)
		return string(b)
	case string:
		b, _ := json.Marshal(val)
		return string(b)
	case []any:
		parts := make([]string, len(val))
		for i, item := range val {
			parts[i] = stableJSONString(item)
		}
		return "[" + strings.Join(parts, ",") + "]"
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			kb, _ := json.Marshal(k)
			parts = append(parts, string(kb)+":"+stableJSONString(val[k]))
		}
		return "{" + strings.Join(parts, ",") + "}"
	default:
		b, _ := json.Marshal(val)
		var norm any
		if json.Unmarshal(b, &norm) == nil {
			switch n := norm.(type) {
			case map[string]any, []any:
				return stableJSONString(n)
			}
		}
		return string(b)
	}
}

type SystemConfigStatusPublisher struct {
	mu                sync.Mutex
	openclawDir       string
	refresh           func(context.Context) (map[string]any, error)
	publish           func(context.Context, map[string]any) error
	logFn             func(string)
	heartbeatMs       int64
	lastPublishedFP   string
	lastPublishedAtMs int64
	hasPublished      bool
	publishing        bool
	closed            bool
	cancel            context.CancelFunc
	wg                sync.WaitGroup
}

func StartSystemConfigStatusPublisher(
	ctx context.Context,
	openclawDir string,
	refresh func(context.Context) (map[string]any, error),
	publish func(context.Context, map[string]any) error,
	logFn func(string),
	interval time.Duration,
) *SystemConfigStatusPublisher {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	if logFn == nil {
		logFn = func(string) {}
	}
	pubCtx, cancel := context.WithCancel(ctx)
	p := &SystemConfigStatusPublisher{
		openclawDir: openclawDir,
		refresh:     refresh,
		publish:     publish,
		logFn:       logFn,
		heartbeatMs: SystemConfigStatusPublishHBMs,
		cancel:      cancel,
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-pubCtx.Done():
				return
			case <-ticker.C:
				p.PublishNow(pubCtx)
			}
		}
	}()
	return p
}

func (p *SystemConfigStatusPublisher) PublishNow(ctx context.Context) {
	p.mu.Lock()
	if p.closed || p.publishing {
		p.mu.Unlock()
		return
	}
	p.publishing = true
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.publishing = false
		p.mu.Unlock()
	}()

	var status map[string]any
	if p.refresh != nil {
		var err error
		status, err = p.refresh(ctx)
		if err != nil {
			p.logFn(fmt.Sprintf("[system_config] status refresh failed: %v", err))
			return
		}
	} else {
		status = sysconfig.ReadFullStatus(p.openclawDir)
	}
	fp := statusFingerprint(status)
	nowMs := time.Now().UnixMilli()
	p.mu.Lock()
	skip := p.hasPublished && fp == p.lastPublishedFP && nowMs-p.lastPublishedAtMs < p.heartbeatMs
	p.mu.Unlock()
	if skip {
		return
	}
	if err := p.publish(ctx, status); err != nil {
		p.logFn(fmt.Sprintf("[system_config] status publish failed: %v", err))
		return
	}
	p.mu.Lock()
	p.lastPublishedFP = fp
	p.lastPublishedAtMs = nowMs
	p.hasPublished = true
	p.mu.Unlock()
}

func (p *SystemConfigStatusPublisher) Close() {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	if p.cancel != nil {
		p.cancel()
	}
	p.wg.Wait()
}

func fnv1a64Hex(input string) string {
	var h1 uint32 = 0x811c9dc5
	var h2 uint32 = 0x01000193
	for _, r := range []uint16(utf16Encode(input)) {
		h1 ^= uint32(r)
		h1 *= 0x01000193
		h2 ^= uint32(r)
		h2 *= 0x811c9dc5
	}
	return fmt.Sprintf("%08x%08x", h1, h2)
}

func utf16Encode(s string) []uint16 {
	var out []uint16
	for _, r := range s {
		if r < 0x10000 {
			out = append(out, uint16(r))
		} else {
			r -= 0x10000
			out = append(out, uint16(0xd800+(r>>10)), uint16(0xdc00+(r&0x3ff)))
		}
	}
	return out
}

func projectCloneKey(p BrokerProjectRestore) string {
	if p.RepoSource != nil && p.RepoSource.WorkingCopy != nil && p.RepoSource.WorkingCopy.Ready {
		return p.ProjectSlug + "@" + p.GiteaRepoName
	}
	if p.RepoSource != nil && p.RepoSource.Provider == "github" {
		return fmt.Sprintf("%s@github:%s/%s", p.ProjectSlug, p.RepoSource.Owner, p.RepoSource.Repo)
	}
	if p.GiteaRepoID != nil {
		return fmt.Sprintf("%s@%d", p.ProjectSlug, *p.GiteaRepoID)
	}
	return p.ProjectSlug
}

func SnapshotConfigFingerprint(snap *BrokerUserSnapshot) string {
	channels := make([]any, 0, len(snap.Channels))
	sortedChannels := append([]ChannelBinding(nil), snap.Channels...)
	sort.Slice(sortedChannels, func(i, j int) bool { return sortedChannels[i].ChannelID < sortedChannels[j].ChannelID })
	for _, c := range sortedChannels {
		m := map[string]any{"channelId": c.ChannelID}
		if c.Scope != "" {
			m["scope"] = c.Scope
		}
		if c.Kind != "" {
			m["kind"] = c.Kind
		}
		if c.ProjectID != "" {
			m["projectId"] = c.ProjectID
		}
		channels = append(channels, m)
	}

	sortedPA := append([]BrokerProjectAgent(nil), snap.ProjectAgents...)
	sort.Slice(sortedPA, func(i, j int) bool { return sortedPA[i].ProjectID < sortedPA[j].ProjectID })
	projectAgents := make([]any, 0, len(sortedPA))
	for _, p := range sortedPA {
		m := map[string]any{
			"projectId":    p.ProjectID,
			"enabled":      p.Enabled,
			"mmUserId":     p.MMUserID,
			"token":        p.Token,
			"activationId": p.ActivationID,
			"active":       p.Active(),
		}
		if p.StoreGeneration != "" {
			m["storeGeneration"] = p.StoreGeneration
		}
		if p.Identity != nil {
			m["identity"] = map[string]any{
				"name":    p.Identity.Name,
				"emoji":   p.Identity.Emoji,
				"persona": p.Identity.Persona,
			}
		}
		if p.GithubBacked {
			m["githubBacked"] = true
		}
		if p.DeliveryPending {
			m["deliveryPending"] = true
		}
		projectAgents = append(projectAgents, m)
	}

	var cloneKeys []string
	if snap.ProjectCheckoutScope != "workspace-only" {
		for _, p := range snap.Projects {
			hasSource := p.GiteaRepoName != "" || (p.RepoSource != nil && p.RepoSource.Provider == "github")
			active := p.ProvisioningState == "" || p.ProvisioningState == "active"
			checkoutOn := p.CheckoutEnabled == nil || *p.CheckoutEnabled
			if hasSource && active && checkoutOn {
				cloneKeys = append(cloneKeys, projectCloneKey(p))
			}
		}
		sort.Strings(cloneKeys)
	}
	cloneAny := make([]any, len(cloneKeys))
	for i, k := range cloneKeys {
		cloneAny[i] = k
	}

	var freeTier any
	if snap.FreeTierModelRef != "" {
		freeTier = snap.FreeTierModelRef
	}
	var sysCfg any
	if snap.SystemConfig != nil {
		sysCfg = snap.SystemConfig
	}
	var coachId any
	if snap.CoachIdentity != nil {
		coachId = snap.CoachIdentity
	}
	var builderDefault any
	if snap.BuilderAgentDefault != nil {
		builderDefault = snap.BuilderAgentDefault
	}
	var coachMM any
	if snap.CoachMMUserID != nil {
		coachMM = *snap.CoachMMUserID
	}
	var customerMM any
	if snap.CustomerMMUserID != nil {
		customerMM = *snap.CustomerMMUserID
	}
	var tz any
	if snap.TimeZone != nil {
		tz = *snap.TimeZone
	}

	slice := map[string]any{
		"projectCoachMembershipIsolationVersion": 1,
		"channels":                               channels,
		"projectAgents":                          projectAgents,
		"projectCloneSet":                        cloneAny,
		"coachIdentity":                          coachId,
		"coachToken":                             snap.CoachToken,
		"coachMmUserId":                          coachMM,
		"customerMmUserId":                       customerMM,
		"systemConfig":                           sysCfg,
		"byotActive":                             snap.BYOTActive,
		"plan":                                   snap.ResolvedPolicy,
		"contextFilePolicy":                      snap.ContextFilePolicy,
		"contextTemplateKey":                     snap.ContextTemplateKey,
		"freeTierModelRef":                       freeTier,
		"builderAgentDefault":                    builderDefault,
		"timeZone":                               tz,
	}
	return fnv1a64Hex(stableJSONString(slice))
}

type DesiredUser struct {
	UID           string
	Fingerprint   string
	Lane          string
	EnsureAllowed bool
}

func DesiredUsers(
	users []*BrokerUserSnapshot,
	assignments []fleetbroker.AssignmentRosterEntry,
	seedSnapshot func(*BrokerUserSnapshot),
) (map[string]DesiredUser, error) {
	byUID := make(map[string]fleetbroker.AssignmentRosterEntry, len(assignments))
	for _, entry := range assignments {
		byUID[entry.UID] = entry
	}
	out := make(map[string]DesiredUser, len(users))
	for _, user := range users {
		assignment, ok := byUID[user.UID]
		if !ok {
			return nil, fmt.Errorf("missing canonical assignment for %s", user.UID)
		}
		if seedSnapshot != nil {
			seedSnapshot(user)
		}
		lane := "create"
		if user.Status == "complete" {
			lane = "move"
		}
		allowed := assignment.State != "quiescing" && !assignment.RestorePending && user.RestoreAuthority == nil && (user.RuntimeMutationFenced == nil || !*user.RuntimeMutationFenced)
		out[user.Slug] = DesiredUser{
			UID:           user.UID,
			Fingerprint:   SnapshotConfigFingerprint(user),
			Lane:          lane,
			EnsureAllowed: allowed,
		}
	}
	return out, nil
}

func LoadAppliedFingerprints(filePath string) map[string]string {
	out := make(map[string]string)
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return out
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed == nil {
		return out
	}
	for k, v := range parsed {
		if s, ok := v.(string); ok && s != "" {
			out[k] = s
		}
	}
	return out
}

func SaveAppliedFingerprints(filePath string, applied map[string]string) error {
	data, err := json.Marshal(applied)
	if err != nil {
		return err
	}
	return atomicfile.ReplaceFileAtomically(filePath, data, 0o600)
}

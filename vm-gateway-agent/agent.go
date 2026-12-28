package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	TokenRefreshIntervalMs        = int64(20 * 60 * 1000)
	TokenWatchInterval            = 5 * time.Second
	TokenClockJumpMs              = int64(30 * 1000)
	PreemptionWatchRetry          = 5 * time.Second
	HomeRestoreRetryMs            = int64(60 * 1000)
	HomeRestoreRetryMaxMs         = int64(30 * 60 * 1000)
	ImagePruneDeferMs             = int64(5 * 60 * 1000)
	ImagePruneImmediateFreeBytes  = int64(20) * 1024 * 1024 * 1024
	MinBootDiskFreeBytes          = int64(16) * 1024 * 1024 * 1024
	ParallelPullExtraImageBytes   = int64(8) * 1024 * 1024 * 1024
	AgentUID                      = GatewayUID
	AgentGID                      = GatewayGID
	defaultSudoModeFile           = "/run/octogee/allow-passwordless-sudo"
	defaultBuilderIdentityFile    = "/run/octogee/builder-identity.json"
	AgentContainer                = "octo-gateway-agent"
	vmRuntimeRoute                = "vm-runtime"
	checkpointCursorHeader        = "x-octogee-checkpoint-cursor"
	HostProbeContainer            = "octogee-host-probe"
	HostOpenClawVNCReflector      = "/usr/local/bin/octo-desktop-openclaw-vnc"
	hostProbeBin                  = "/octogee-host-bin"
	defaultImageReportInterval    = 30 * time.Second
	defaultPreemptionFlushTimeout = 20 * time.Second
)

type AgentFs interface {
	Mkdir(path string) error
	WriteFile(path, content string, mode os.FileMode) error
	ReadFile(path string) (*string, error)
	ReadDir(path string) ([]string, error)
	Lstat(path string) (fs.FileInfo, error)
	Remove(path string) error
	RemoveAll(path string) error
	Chown(path string, uid, gid int) error
	Chmod(path string, mode os.FileMode) error
	DiskUsage(path string) (GatewayVmDiskSample, error)
}

type WarmStandbyBinding struct {
	GatewayID    string
	APIUrl       string
	GatewayImage string
}

type HomeBundle struct {
	Shell   HomeShell
	Fs      HomeFs
	Desktop DesktopControl
}

type restoreBackoffState struct {
	failures int
	retryAt  int64
}

type VmAgentDeps struct {
	CheckOpenShell             func(context.Context) error
	openShellSample            atomic.Pointer[GatewayVmOpenShellSample]
	initFailure                atomic.Pointer[GatewayVmInitFailure]
	GatewayID                  string
	APIUrl                     string
	StateRoot                  string
	Engine                     DockerEngine
	HoldOpenClaw               func(ctx context.Context, openclawDir string) error
	Metadata                   MetadataClient
	HTTPClient                 HTTPDoer
	RegistryCredentials        RegistryCredentials
	Fs                         AgentFs
	Home                       HomeBundle
	Now                        func() int64
	Log                        LogFn
	LogError                   LogFn
	PrefetchImages             []string
	WaitForBinding             func(ctx context.Context) (*WarmStandbyBinding, error)
	ControlURL                 string
	ControlSecretFile          string
	SecretManagerBase          string
	BrokerTimeout              time.Duration
	TransferTimeout            time.Duration
	SnapshotTimeout            time.Duration
	CheckpointImageReportEvery time.Duration
	PreemptionFlushTimeout     time.Duration
	SudoModeFile               string
	BuilderIdentityFile        string
	DesktopVNCAuthTargetDir    string
	OnPreempted                func(ctx context.Context)

	bootRecoveryMu      sync.Mutex
	lastBootRecoveryLog string

	restoreBackoffMu sync.Mutex
	restoreBackoff   *restoreBackoffState

	tokenCache             BrokerTokenCache
	scratchCache           ScratchPermissionCache
	hostDirCache           hostDirPermissionCache
	tokenWriteMu           sync.Mutex
	activeTokenBundle      *GatewayVmRuntimeBundle
	tokenBundleEpoch       uint64
	pendingTokenContainers map[string]int

	identityMu     sync.Mutex
	cachedIdentity *InstanceIdentity

	sudoMu         sync.Mutex
	sudoGeneration uint64

	vncAuthMu         sync.Mutex
	vncAuthConfigured bool
	vncAuthEnabled    bool
	vncAuthGeneration uint64
}

func (d *VmAgentDeps) setDesktopVNCAuthDesired(enabled bool) {
	if d == nil {
		return
	}
	d.vncAuthMu.Lock()
	d.vncAuthConfigured = true
	d.vncAuthEnabled = enabled
	d.vncAuthGeneration++
	d.vncAuthMu.Unlock()
}

func (d *VmAgentDeps) brokerDeps() BrokerClientDeps {
	var nowFn func() time.Time
	if d.Now != nil {
		nowFn = func() time.Time { return time.UnixMilli(d.Now()) }
	}
	return BrokerClientDeps{
		GatewayID:     d.GatewayID,
		APIUrl:        d.APIUrl,
		Metadata:      d.Metadata,
		HTTPClient:    d.HTTPClient,
		BrokerTimeout: d.BrokerTimeout,
		TokenCache:    &d.tokenCache,
		Now:           nowFn,
	}
}

func (d *VmAgentDeps) instanceIdentity(ctx context.Context) (InstanceIdentity, error) {
	d.identityMu.Lock()
	if d.cachedIdentity != nil {
		id := *d.cachedIdentity
		d.identityMu.Unlock()
		return id, nil
	}
	d.identityMu.Unlock()
	id, err := d.Metadata.InstanceIdentity(ctx)
	if err != nil {
		return InstanceIdentity{}, err
	}
	d.identityMu.Lock()
	d.cachedIdentity = &id
	d.identityMu.Unlock()
	return id, nil
}

func IsAgentUnbound(deps *VmAgentDeps) bool {
	return trimEmpty(deps.GatewayID) || trimEmpty(deps.APIUrl)
}

func trimEmpty(s string) bool {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '\r', '\n':
		default:
			return false
		}
	}
	return true
}

type PendingImagePrune struct {
	BundleVersion string
	DueAt         int64
}

type VmAgentState struct {
	TokensWrittenAt         *int64
	AppliedVersion          *string
	HomeCheckpointCheckedAt *int64
	HostDesktopAuth         *bool
	PendingImagePrune       *PendingImagePrune
}

func InitialAgentState() VmAgentState {
	return VmAgentState{}
}

type BundleFetch struct {
	openShellErr     error
	Kind             string
	Bundle           *GatewayVmRuntimeBundle
	HomeCheckpoint   HomeCheckpointSignal
	CheckpointCursor string
}

func diskReport(deps *VmAgentDeps) *GatewayVmDiskSample {
	usage, err := deps.Fs.DiskUsage(deps.StateRoot)
	if err != nil {
		deps.Log(fmt.Sprintf("[vm-agent] disk usage unavailable for %s: %s", deps.StateRoot, err.Error()))
		return nil
	}
	return &usage
}

func imageReport(ctx context.Context, deps *VmAgentDeps) *GatewayVmImageSample {
	sample, err := ObserveVmImages(ctx, deps.Engine)
	if err != nil {
		deps.Log(fmt.Sprintf("[vm-agent] image observation unavailable: %s", err.Error()))
		return nil
	}
	sample.OpenShell = deps.openShellSample.Load()
	sample.InitFailure = deps.initFailure.Load()
	return &sample
}

func publishImageReport(ctx context.Context, deps *VmAgentDeps) error {
	report := imageReport(ctx, deps)
	if report == nil {
		return nil
	}
	resp, err := BrokerPost(ctx, deps.brokerDeps(), vmRuntimeRoute, map[string]any{"images": report})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return BrokerFailure("vm-runtime image report", resp)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

func FetchRuntimeBundle(ctx context.Context, deps *VmAgentDeps, checkScheduledHomeCheckpoint bool) (BundleFetch, error) {
	var (
		disk     *GatewayVmDiskSample
		images   *GatewayVmImageSample
		recovery *GatewayVmBootRecoverySample
		wg       sync.WaitGroup
	)
	var openShellErr error
	wg.Add(4)
	go func() {
		defer wg.Done()
		if deps.CheckOpenShell == nil {
			openShellErr = errOpenShellClientMissing
			return
		}
		openShellErr = deps.CheckOpenShell(ctx)
	}()
	go func() { defer wg.Done(); disk = diskReport(deps) }()
	go func() { defer wg.Done(); images = imageReport(ctx, deps) }()
	go func() { defer wg.Done(); recovery = BootRecoveryReport(ctx, deps) }()
	wg.Wait()

	reqBody := map[string]any{}
	if disk != nil {
		reqBody["disk"] = disk
	}
	if images != nil {
		// Do not forward a previous success when the host just lost its service.
		if images.OpenShell != nil && openShellErr != nil {
			current := *images.OpenShell
			current.Available = false
			if current.Enabled {
				current.Ready = false
			}
			images.OpenShell = &current
			deps.openShellSample.Store(&current)
		}
		reqBody["images"] = images
	}
	if recovery != nil {
		reqBody["bootRecovery"] = recovery
	}
	if checkScheduledHomeCheckpoint {
		reqBody["checkScheduledHomeCheckpoint"] = true
	}

	resp, err := BrokerPost(ctx, deps.brokerDeps(), vmRuntimeRoute, reqBody)
	if err != nil {
		return BundleFetch{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, resp.Body)
		return BundleFetch{Kind: "not-rendered"}, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return BundleFetch{}, BrokerFailure(vmRuntimeRoute, resp)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return BundleFetch{}, err
	}
	var parsed struct {
		Bundle         *GatewayVmRuntimeBundle `json:"bundle"`
		HomeCheckpoint map[string]any          `json:"homeCheckpoint"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return BundleFetch{}, err
	}
	if !IsGatewayVmRuntimeBundle(parsed.Bundle) || parsed.Bundle.GatewayID != deps.GatewayID {
		return BundleFetch{}, errors.New("vm-runtime: response is not this gateway's runtime bundle")
	}
	cursor := resp.Header.Get(checkpointCursorHeader)
	if !sha256HexRe.MatchString(cursor) {
		cursor = ""
	}
	return BundleFetch{
		Kind:             "bundle",
		openShellErr:     openShellErr,
		Bundle:           parsed.Bundle,
		CheckpointCursor: cursor,
		HomeCheckpoint:   ParseHomeCheckpointSignal(parsed.HomeCheckpoint),
	}, nil
}

func volumeOwnerIDs(bundle *GatewayVmRuntimeBundle, volumeName string) (uid, gid int, dirMode, fileMode os.FileMode) {
	var usedByEdge, usedByGateway, usedByDesktop bool
	x11 := bundle != nil && bundle.Desktop != nil && *bundle.Desktop == "x11"
	gwUID, gwGID := GatewayUID, GatewayGID
	if x11 {
		gwUID, gwGID = DesktopUID, DesktopGID
	}
	if bundle != nil {
		check := func(c *GatewayVmRuntimeContainer) {
			if c == nil {
				return
			}
			for _, m := range c.Mounts {
				if m.Volume != volumeName {
					continue
				}
				switch c.Name {
				case "gateway-edge":
					usedByEdge = true
				case GatewayDesktopNodeContainer, "desktop":
					usedByDesktop = true
				default:
					usedByGateway = true
				}
			}
		}
		check(bundle.Init)
		for i := range bundle.Containers {
			check(&bundle.Containers[i])
		}
	}
	switch {
	case usedByEdge && !usedByGateway && !usedByDesktop:
		return gwUID, EdgeGID, 0o700, 0o600
	case usedByDesktop && !usedByGateway && !usedByEdge:
		return DesktopUID, DesktopGID, 0o700, 0o600
	case usedByGateway && !usedByEdge && !usedByDesktop:
		return gwUID, gwGID, 0o700, 0o600
	case usedByGateway && usedByEdge && !usedByDesktop:
		return gwUID, EdgeGID, 0o770, 0o640
	case usedByDesktop && usedByEdge && !usedByGateway:
		return DesktopUID, EdgeGID, 0o770, 0o640
	case usedByGateway && usedByDesktop && !usedByEdge:
		if x11 {
			return DesktopUID, DesktopGID, 0o700, 0o600
		}
		return gwUID, SharedVolumeGID, 0o770, 0o640
	case usedByGateway && usedByEdge && usedByDesktop:
		return gwUID, SharedThreeWayVolumeGID, 0o770, 0o640
	default:
		return gwUID, gwGID, 0o700, 0o600
	}
}

func SyncDesktopVNCAuth(ctx context.Context, deps *VmAgentDeps) error {
	return syncDesktopVNCAuth(ctx, deps, false, 0)
}

func syncDesktopVNCAuthIfCurrent(ctx context.Context, deps *VmAgentDeps, expectedGen uint64) error {
	return syncDesktopVNCAuth(ctx, deps, true, expectedGen)
}

func syncDesktopVNCAuth(ctx context.Context, deps *VmAgentDeps, checkGen bool, expectedGen uint64) error {
	if deps == nil || deps.Fs == nil || strings.TrimSpace(deps.DesktopVNCAuthTargetDir) == "" {
		return nil
	}
	deps.vncAuthMu.Lock()
	defer deps.vncAuthMu.Unlock()
	if (deps.vncAuthConfigured && !deps.vncAuthEnabled) || (checkGen && deps.vncAuthGeneration != expectedGen) {
		return nil
	}
	targetDir := strings.TrimRight(strings.TrimSpace(deps.DesktopVNCAuthTargetDir), "/")
	if err := deps.Fs.Mkdir(targetDir); err != nil {
		return err
	}
	if err := deps.Fs.Chown(targetDir, GatewayUID, GatewayGID); err != nil {
		return err
	}
	if err := deps.Fs.Chmod(targetDir, 0o700); err != nil {
		return err
	}
	password, known, err := readDesktopVNCPassword(ctx, deps.Engine)
	if err != nil || !known {
		return err
	}
	targetFile := targetDir + "/password"
	if strings.TrimSpace(password) == "" {
		return deps.Fs.Remove(targetFile)
	}
	curRaw, err := deps.Fs.ReadFile(targetFile)
	if err != nil || curRaw == nil || *curRaw != password {
		if err := deps.Fs.WriteFile(targetFile, password, 0o400); err != nil {
			return err
		}
	}
	if err := deps.Fs.Chown(targetFile, GatewayUID, GatewayGID); err != nil {
		return err
	}
	return deps.Fs.Chmod(targetFile, 0o400)
}

// readDesktopVNCPassword asks Docker for the file, because no VM image shares
// the desktop user's runtime folder with the agent. The desktop service has it.
// known is false when Docker cannot tell whether the desktop has a password.
func readDesktopVNCPassword(ctx context.Context, engine DockerEngine) (password string, known bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	raw, status, err := readContainerFile(ctx, engine, ContainerName(GatewayDesktopNodeContainer), GatewayDesktopRuntimeDir+"/octogee-openclaw-vnc/password", 4096)
	if err != nil || status != http.StatusOK && status != http.StatusNotFound {
		return "", false, err
	}
	return string(raw), true, nil
}

func RemoveDesktopVNCAuth(deps *VmAgentDeps) error {
	if deps == nil || deps.Fs == nil || strings.TrimSpace(deps.DesktopVNCAuthTargetDir) == "" {
		return nil
	}
	deps.vncAuthMu.Lock()
	defer deps.vncAuthMu.Unlock()
	deps.vncAuthConfigured = true
	deps.vncAuthEnabled = false
	deps.vncAuthGeneration++
	targetDir := strings.TrimRight(strings.TrimSpace(deps.DesktopVNCAuthTargetDir), "/")
	return deps.Fs.Remove(targetDir + "/password")
}

func EnsureSudoPrivilegeMode(deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle) error {
	return ensureSudoPrivilegeModeWithAllow(deps, bundle, bundle != nil && bundle.AllowPasswordlessSudo)
}

func builderIdentityPayload(deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle) (octogeeAPIURL, gwID, ownerUID string) {
	octogeeAPIURL = strings.TrimRight(strings.TrimSpace(deps.APIUrl), "/")
	if bundle != nil {
		gwID = strings.TrimSpace(bundle.GatewayID)
		if bundle.BuilderIdentity != nil {
			ownerUID = strings.TrimSpace(bundle.BuilderIdentity.OwnerUID)
		}
	}
	if gwID == "" {
		gwID = strings.TrimSpace(deps.GatewayID)
	}
	return octogeeAPIURL, gwID, ownerUID
}

func sudoRequiresPreReplacementRevoke(deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle) (bool, error) {
	if deps == nil || deps.Fs == nil || (deps.SudoModeFile == "" && deps.BuilderIdentityFile == "") {
		return false, nil
	}
	deps.sudoMu.Lock()
	defer deps.sudoMu.Unlock()
	return sudoRequiresPreReplacementRevokeLocked(deps, bundle)
}

func sudoRequiresPreReplacementRevokeLocked(deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle) (bool, error) {
	if deps == nil || deps.Fs == nil || (deps.SudoModeFile == "" && deps.BuilderIdentityFile == "") {
		return false, nil
	}
	if bundle == nil || !bundle.AllowPasswordlessSudo {
		return true, nil
	}
	modeFile := strings.TrimSpace(deps.SudoModeFile)
	if modeFile == "" {
		modeFile = defaultSudoModeFile
	}
	identityFile := strings.TrimSpace(deps.BuilderIdentityFile)
	if identityFile == "" {
		identityFile = defaultBuilderIdentityFile
	}
	modeRaw, err := deps.Fs.ReadFile(modeFile)
	if err != nil {
		return false, err
	}
	identRaw, err := deps.Fs.ReadFile(identityFile)
	if err != nil {
		return false, err
	}
	// If passwordless sudo is currently enabled or a prior identity file exists,
	// revoke before runtime replacement whenever the builder identity changes,
	// is cleared, or cannot be parsed.
	modeEnabled := modeRaw != nil && strings.TrimSpace(*modeRaw) == "true"
	if identRaw == nil {
		return modeEnabled, nil
	}
	var existing struct {
		OctogeeAPIURL string `json:"octogeeApiUrl"`
		GatewayID     string `json:"gatewayId"`
		OwnerUID      string `json:"ownerUid"`
	}
	if err := json.Unmarshal([]byte(*identRaw), &existing); err != nil {
		return true, nil
	}
	wantAPI, wantGW, wantOwner := builderIdentityPayload(deps, bundle)
	if strings.TrimRight(strings.TrimSpace(existing.OctogeeAPIURL), "/") != wantAPI ||
		strings.TrimSpace(existing.GatewayID) != wantGW ||
		strings.TrimSpace(existing.OwnerUID) != wantOwner {
		return true, nil
	}
	return false, nil
}

func prepareSudoPrivilegePreReplacement(deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle) (uint64, error) {
	if deps == nil || deps.Fs == nil {
		return 0, nil
	}
	deps.sudoMu.Lock()
	defer deps.sudoMu.Unlock()
	deps.sudoGeneration++
	gen := deps.sudoGeneration
	revokePre, err := sudoRequiresPreReplacementRevokeLocked(deps, bundle)
	if err != nil {
		return gen, err
	}
	if revokePre {
		if err := writeSudoPrivilegeModeLocked(deps, bundle, false); err != nil {
			return gen, err
		}
	}
	return gen, nil
}

func ensureSudoPrivilegeModeIfCurrent(deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle, allow bool, expectedGen uint64) error {
	if deps == nil || deps.Fs == nil {
		return nil
	}
	deps.sudoMu.Lock()
	defer deps.sudoMu.Unlock()
	if deps.sudoGeneration != expectedGen {
		return nil
	}
	return writeSudoPrivilegeModeLocked(deps, bundle, allow)
}

func ensureSudoPrivilegeModeWithAllow(deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle, allow bool) error {
	if deps == nil || deps.Fs == nil {
		return nil
	}
	deps.sudoMu.Lock()
	defer deps.sudoMu.Unlock()
	deps.sudoGeneration++
	return writeSudoPrivilegeModeLocked(deps, bundle, allow)
}

func writeSudoPrivilegeModeLocked(deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle, allow bool) error {
	modeFile := strings.TrimSpace(deps.SudoModeFile)
	if modeFile == "" {
		modeFile = defaultSudoModeFile
	}
	identityFile := strings.TrimSpace(deps.BuilderIdentityFile)
	if identityFile == "" {
		identityFile = defaultBuilderIdentityFile
	}
	modeContent := "false\n"
	if allow {
		modeContent = "true\n"
	}

	octogeeAPIURL, gwID, ownerUID := builderIdentityPayload(deps, bundle)
	identPayload, err := json.Marshal(struct {
		OctogeeAPIURL string `json:"octogeeApiUrl"`
		GatewayID     string `json:"gatewayId"`
		OwnerUID      string `json:"ownerUid,omitempty"`
	}{
		OctogeeAPIURL: octogeeAPIURL,
		GatewayID:     gwID,
		OwnerUID:      ownerUID,
	})
	if err != nil {
		return err
	}

	writeRootFile := func(target, content string) error {
		if dir := path.Dir(target); dir != "" && dir != "." {
			if err := deps.Fs.Mkdir(dir); err != nil {
				return err
			}
			if err := deps.Fs.Chown(dir, 0, 0); err != nil {
				return err
			}
			if err := deps.Fs.Chmod(dir, 0o755); err != nil {
				return err
			}
		}
		if err := deps.Fs.WriteFile(target, content, 0o644); err != nil {
			return err
		}
		if err := deps.Fs.Chown(target, 0, 0); err != nil {
			return err
		}
		return deps.Fs.Chmod(target, 0o644)
	}

	// Install builder-identity.json before enabling passwordless sudo, and keep
	// revoke-first ordering when disabling it.
	if allow {
		if err := writeRootFile(identityFile, string(identPayload)+"\n"); err != nil {
			return err
		}
		return writeRootFile(modeFile, modeContent)
	}
	if err := writeRootFile(modeFile, modeContent); err != nil {
		return err
	}
	return writeRootFile(identityFile, string(identPayload)+"\n")
}

func writePrivateToken(deps *VmAgentDeps, dir, file, content string, uid, gid int, dirMode, fileMode os.FileMode) error {
	if err := deps.Fs.Mkdir(dir); err != nil {
		return err
	}
	if err := deps.Fs.Chown(dir, uid, gid); err != nil {
		return err
	}
	if err := deps.Fs.Chmod(dir, dirMode); err != nil {
		return err
	}
	p := dir + "/" + file
	if err := deps.Fs.WriteFile(p, content, fileMode); err != nil {
		return err
	}
	if err := deps.Fs.Chown(p, uid, gid); err != nil {
		return err
	}
	return deps.Fs.Chmod(p, fileMode)
}

func parseContainerNumericUser(user string) (uid, gid int, ok bool) {
	u := strings.TrimSpace(user)
	if u == "" {
		return 0, 0, false
	}
	uidStr, gidStr, hasColon := strings.Cut(u, ":")
	parsedUID, err := strconv.Atoi(strings.TrimSpace(uidStr))
	if err != nil || parsedUID < 0 {
		return 0, 0, false
	}
	parsedGID := parsedUID
	if hasColon {
		gidStr = strings.TrimSpace(gidStr)
		if gidStr != "" {
			parsed, err := strconv.Atoi(gidStr)
			if err != nil || parsed < 0 {
				return 0, 0, false
			}
			parsedGID = parsed
		}
	}
	return parsedUID, parsedGID, true
}

func inspectRunningContainerUser(ctx context.Context, engine DockerEngine, name string) (uid, gid int, hasRunningUser bool, err error) {
	if engine == nil {
		return 0, 0, false, nil
	}
	resp, err := engine.Request(ctx, http.MethodGet, "/containers/"+encodeURIComponent(name)+"/json", nil, nil)
	if err != nil {
		return 0, 0, false, err
	}
	if resp.Status == http.StatusNotFound {
		return 0, 0, false, nil
	}
	if err := assertDockerOK(resp, "inspect "+name); err != nil {
		return 0, 0, false, err
	}
	insp, err := decodeDockerBody[struct {
		State  *ContainerState `json:"State,omitempty"`
		Config *struct {
			User string `json:"User,omitempty"`
		} `json:"Config,omitempty"`
	}](resp)
	if err != nil {
		return 0, 0, false, err
	}
	if insp.State == nil || !insp.State.Running || insp.Config == nil {
		return 0, 0, false, nil
	}
	u, g, ok := parseContainerNumericUser(insp.Config.User)
	if !ok {
		return 0, 0, false, nil
	}
	return u, g, true, nil
}

func (d *VmAgentDeps) setActiveTokenBundleLocked(bundle *GatewayVmRuntimeBundle) {
	if d == nil || bundle == nil {
		return
	}
	if bundle != d.activeTokenBundle {
		d.activeTokenBundle = bundle
		d.tokenBundleEpoch++
	}
}

func (d *VmAgentDeps) setActiveTokenBundle(bundle *GatewayVmRuntimeBundle) {
	if d == nil || bundle == nil {
		return
	}
	d.tokenWriteMu.Lock()
	d.setActiveTokenBundleLocked(bundle)
	d.tokenWriteMu.Unlock()
}

func (d *VmAgentDeps) beginPendingTokenContainersLocked(names []string) {
	if d == nil || len(names) == 0 {
		return
	}
	if d.pendingTokenContainers == nil {
		d.pendingTokenContainers = make(map[string]int, len(names))
	}
	for _, name := range names {
		if name != "" {
			d.pendingTokenContainers[name]++
		}
	}
}

func (d *VmAgentDeps) endPendingTokenContainersLocked(names []string) {
	if d == nil || len(names) == 0 {
		return
	}
	for _, name := range names {
		if name == "" {
			continue
		}
		if d.pendingTokenContainers[name] <= 1 {
			delete(d.pendingTokenContainers, name)
		} else {
			d.pendingTokenContainers[name]--
		}
	}
}

func (d *VmAgentDeps) endPendingTokenContainers(names []string) {
	if d == nil || len(names) == 0 {
		return
	}
	d.tokenWriteMu.Lock()
	d.endPendingTokenContainersLocked(names)
	d.tokenWriteMu.Unlock()
}

func (d *VmAgentDeps) effectivePendingTokenContainersLocked(extra map[string]bool) map[string]bool {
	if d == nil || len(d.pendingTokenContainers) == 0 {
		return extra
	}
	merged := make(map[string]bool, len(d.pendingTokenContainers)+len(extra))
	for name, count := range d.pendingTokenContainers {
		if count > 0 {
			merged[name] = true
		}
	}
	for name, ok := range extra {
		if ok {
			merged[name] = true
		}
	}
	return merged
}

func expectedContainerUID(bundle *GatewayVmRuntimeBundle, containerName string) int {
	switch containerName {
	case GatewayDesktopNodeContainer, "desktop":
		return DesktopUID
	default:
		return gatewayRuntimeUID(bundle)
	}
}

func tokenVolumeOwnerIDs(ctx context.Context, deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle, volumeName string) (uid, gid int, dirMode, fileMode os.FileMode, err error) {
	return tokenVolumeOwnerIDsWithPending(ctx, deps, bundle, volumeName, nil)
}

func tokenVolumeOwnerIDsWithPending(ctx context.Context, deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle, volumeName string, startingContainers map[string]bool) (uid, gid int, dirMode, fileMode os.FileMode, err error) {
	uid, gid, dirMode, fileMode = volumeOwnerIDs(bundle, volumeName)
	if deps == nil || deps.Engine == nil || bundle == nil {
		return uid, gid, dirMode, fileMode, nil
	}
	var (
		anyMismatch          bool
		mismatchUID          int
		mismatchGID          int
		nonEdgeMismatch      bool
		nonEdgeMismatchUID   int
		edgeMismatch         bool
		edgeMismatchUID      int
		edgeMismatchGID      int
		primaryActiveTarget  bool
		otherActiveAtTarget  bool
		otherActiveTargetGID int
	)
	for _, c := range bundle.Containers {
		mountsVol := false
		for _, m := range c.Mounts {
			if m.Volume == volumeName {
				mountsVol = true
				break
			}
		}
		if !mountsVol {
			continue
		}
		cName := ContainerName(c.Name)
		expectedUID := expectedContainerUID(bundle, c.Name)
		runUID, runGID, hasRunningUser, err := inspectRunningContainerUser(ctx, deps.Engine, cName)
		if err != nil {
			return 0, 0, 0, 0, err
		}
		if !hasRunningUser {
			if startingContainers[cName] {
				if c.Name != "gateway-edge" && expectedUID == uid {
					primaryActiveTarget = true
				}
				otherActiveAtTarget = true
				otherActiveTargetGID = expectedUID
			}
			continue
		}
		if runUID != expectedUID || (c.Name == "gateway-edge" && runGID != EdgeGID) {
			anyMismatch = true
			mismatchUID = runUID
			mismatchGID = runGID
			if c.Name == "gateway-edge" {
				edgeMismatch = true
				edgeMismatchUID = runUID
				edgeMismatchGID = runGID
			} else {
				nonEdgeMismatch = true
				nonEdgeMismatchUID = runUID
			}
		} else {
			if c.Name != "gateway-edge" && runUID == uid {
				primaryActiveTarget = true
			}
			otherActiveAtTarget = true
			otherActiveTargetGID = runGID
		}
	}
	if !anyMismatch {
		return uid, gid, dirMode, fileMode, nil
	}
	// Single-owner private volumes preserve the still-running container's actual
	// UID/GID in either migration direction (1000->999 or 999->1000) until
	// it is stopped for replacement. If a distinct co-mounter is also running at
	// target UID (e.g. non-X11 gateway 999 transitioning to X11 alongside desktop
	// 1000), temporarily grant group access to the co-mounter's GID.
	if dirMode&0o070 == 0 {
		if otherActiveAtTarget && otherActiveTargetGID != mismatchGID {
			return mismatchUID, otherActiveTargetGID, 0o770, 0o640, nil
		}
		return mismatchUID, mismatchGID, dirMode, fileMode, nil
	}
	// Shared volumes with a dedicated shared group ALWAYS preserve the computed
	// shared GID so non-mismatched co-mounting containers retain group
	// read/traverse while the mismatched running container gets owner access.
	if gid == SharedVolumeGID || gid == SharedThreeWayVolumeGID {
		if nonEdgeMismatch {
			return nonEdgeMismatchUID, gid, dirMode, fileMode, nil
		}
		return mismatchUID, gid, dirMode, fileMode, nil
	}
	// For 2-way volumes sharing via EdgeGID (998):
	if nonEdgeMismatch {
		if edgeMismatch && edgeMismatchUID != nonEdgeMismatchUID {
			return nonEdgeMismatchUID, edgeMismatchGID, dirMode, fileMode, nil
		}
		return nonEdgeMismatchUID, gid, dirMode, fileMode, nil
	}
	// Only gateway-edge is running under a mismatched UID (e.g. legacy 1000).
	// If the primary owner is already running or about to start at target UID
	// (distinct from edge's running UID), grant owner access to primary UID and
	// group access to edge's running GID so neither is locked out.
	if uid == mismatchUID || !primaryActiveTarget {
		return mismatchUID, gid, dirMode, fileMode, nil
	}
	return uid, mismatchGID, dirMode, fileMode, nil
}

func reconcileTokenOwnership(ctx context.Context, deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle, startingContainers ...string) error {
	if deps == nil || deps.Fs == nil || bundle == nil {
		return nil
	}
	var starting map[string]bool
	if len(startingContainers) > 0 {
		starting = make(map[string]bool, len(startingContainers))
		for _, name := range startingContainers {
			starting[name] = true
		}
	}
	deps.tokenWriteMu.Lock()
	defer deps.tokenWriteMu.Unlock()
	return reconcileTokenOwnershipLocked(ctx, deps, bundle, starting)
}

func reconcileAndHoldTokenOwnership(ctx context.Context, deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle, startingContainers ...string) (func(), error) {
	if deps == nil || deps.Fs == nil || bundle == nil {
		return func() {}, nil
	}
	held := append([]string(nil), startingContainers...)
	deps.tokenWriteMu.Lock()
	deps.beginPendingTokenContainersLocked(held)
	err := reconcileTokenOwnershipLocked(ctx, deps, bundle, nil)
	if err != nil {
		deps.endPendingTokenContainersLocked(held)
		deps.tokenWriteMu.Unlock()
		return nil, err
	}
	deps.tokenWriteMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			deps.endPendingTokenContainers(held)
		})
	}, nil
}

// The host owns the control secret as the desktop user, so the edge reads a
// copy. A missing source leaves the edge without desktop control.
func mirrorEdgeControlSecretLocked(ctx context.Context, deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle) error {
	dir := edgeDesktopControlSecretDir(deps.StateRoot)
	if !slices.ContainsFunc(bundle.Containers, func(c GatewayVmRuntimeContainer) bool { return c.Name == "gateway-edge" }) {
		return deps.Fs.Remove(dir + "/secret")
	}
	source := deps.ControlSecretFile
	if source == "" {
		source = DesktopControlSecretFile
	}
	secret, err := deps.Fs.ReadFile(source)
	if err != nil {
		return err
	}
	if secret == nil || strings.TrimSpace(*secret) == "" {
		return deps.Fs.Remove(dir + "/secret")
	}
	uid, gid := gatewayRuntimeUID(bundle), EdgeGID
	runUID, runGID, running, err := inspectRunningContainerUser(ctx, deps.Engine, ContainerName("gateway-edge"))
	if err != nil {
		return err
	}
	if running {
		uid, gid = runUID, runGID
	}
	return writePrivateToken(deps, dir, "secret", *secret, uid, gid, 0o700, 0o600)
}

func reconcileTokenOwnershipLocked(ctx context.Context, deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle, extraStarting map[string]bool) error {
	deps.setActiveTokenBundleLocked(bundle)
	if err := mirrorEdgeControlSecretLocked(ctx, deps, bundle); err != nil {
		return err
	}
	starting := deps.effectivePendingTokenContainersLocked(extraStarting)
	for _, volume := range bundle.Volumes {
		if volume.Kind != "identityToken" && volume.Kind != "kubernetesApi" {
			continue
		}
		dir, err := VolumeHostPath(deps.StateRoot, volume)
		if err != nil {
			return err
		}
		info, err := deps.Fs.Lstat(dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("token directory %s is not a directory", dir)
		}
		uid, gid, dirMode, fileMode, err := tokenVolumeOwnerIDsWithPending(ctx, deps, bundle, volume.Name, starting)
		if err != nil {
			return err
		}
		if err := deps.Fs.Chown(dir, uid, gid); err != nil {
			return err
		}
		if err := deps.Fs.Chmod(dir, dirMode); err != nil {
			return err
		}
		files := []string{TokenFile}
		if volume.Kind == "kubernetesApi" {
			files = append(files, CAFile)
		}
		for _, name := range files {
			p := dir + "/" + name
			finfo, err := deps.Fs.Lstat(p)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return err
			}
			if finfo.Mode()&os.ModeSymlink != 0 || !finfo.Mode().IsRegular() {
				return fmt.Errorf("token file %s is not a regular file", p)
			}
			if err := deps.Fs.Chown(p, uid, gid); err != nil {
				return err
			}
			if err := deps.Fs.Chmod(p, fileMode); err != nil {
				return err
			}
		}
	}
	return nil
}

func WriteTokens(ctx context.Context, deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle) error {
	_, err := writeTokens(ctx, deps, bundle)
	return err
}

func writeTokens(ctx context.Context, deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle) (superseded bool, err error) {
	type fetchedTokenVolume struct {
		volume  GatewayVmRuntimeVolume
		dir     string
		token   string
		caCert  string
		writeCA bool
	}
	var (
		fetched            []fetchedTokenVolume
		fetchErrs          []error
		accessToken        *string
		accessTokenFetched bool
		accessTokenErr     error
	)
	for _, volume := range bundle.Volumes {
		if volume.Kind != "identityToken" && volume.Kind != "kubernetesApi" {
			continue
		}
		dir, err := VolumeHostPath(deps.StateRoot, volume)
		if err != nil {
			fetchErrs = append(fetchErrs, err)
			continue
		}
		if volume.Kind == "identityToken" {
			tok, err := deps.Metadata.IdentityToken(ctx, volume.Audience)
			if err != nil {
				fetchErrs = append(fetchErrs, err)
				continue
			}
			fetched = append(fetched, fetchedTokenVolume{volume: volume, dir: dir, token: tok})
		} else if volume.Kind == "kubernetesApi" {
			if !accessTokenFetched {
				accessTokenFetched = true
				tok, err := deps.Metadata.AccessToken(ctx)
				if err != nil {
					accessTokenErr = err
				} else {
					accessToken = &tok
				}
			}
			if accessTokenErr != nil {
				fetchErrs = append(fetchErrs, accessTokenErr)
				continue
			}
			caCert := ""
			if bundle.Kubernetes != nil {
				caCert = bundle.Kubernetes.CACert
			}
			fetched = append(fetched, fetchedTokenVolume{volume: volume, dir: dir, token: *accessToken, caCert: caCert, writeCA: true})
		}
	}

	deps.tokenWriteMu.Lock()
	defer deps.tokenWriteMu.Unlock()
	if deps.activeTokenBundle != nil && deps.activeTokenBundle != bundle {
		return true, nil
	}
	var writeErrs []error
	if len(fetched) > 0 || len(fetchErrs) == 0 {
		tokensRoot := deps.StateRoot + "/tokens"
		if err := deps.Fs.Mkdir(tokensRoot); err != nil {
			return false, errors.Join(append(fetchErrs, err)...)
		}
		if err := deps.Fs.Chown(tokensRoot, 0, 0); err != nil {
			return false, errors.Join(append(fetchErrs, err)...)
		}
		if err := deps.Fs.Chmod(tokensRoot, 0o711); err != nil {
			return false, errors.Join(append(fetchErrs, err)...)
		}
		if err := mirrorEdgeControlSecretLocked(ctx, deps, bundle); err != nil {
			writeErrs = append(writeErrs, err)
		}
		pending := deps.effectivePendingTokenContainersLocked(nil)
		for _, item := range fetched {
			uid, gid, dirMode, fileMode, err := tokenVolumeOwnerIDsWithPending(ctx, deps, bundle, item.volume.Name, pending)
			if err != nil {
				writeErrs = append(writeErrs, err)
				continue
			}
			if err := writePrivateToken(deps, item.dir, TokenFile, item.token, uid, gid, dirMode, fileMode); err != nil {
				writeErrs = append(writeErrs, err)
				continue
			}
			if item.writeCA {
				if err := writePrivateToken(deps, item.dir, CAFile, item.caCert, uid, gid, dirMode, fileMode); err != nil {
					writeErrs = append(writeErrs, err)
				}
			}
		}
	}
	return false, errors.Join(append(fetchErrs, writeErrs...)...)
}

type volumeQuiescer struct {
	deps        *VmAgentDeps
	bundle      *GatewayVmRuntimeBundle
	planByName  map[string]DockerContainerSpec
	stopped     map[string]bool
	stoppedList []DockerContainerSpec
}

func newVolumeQuiescer(deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle, plan *BundlePlan) *volumeQuiescer {
	if plan == nil {
		return nil
	}
	byName := make(map[string]DockerContainerSpec, len(plan.Services))
	for _, svc := range plan.Services {
		byName[svc.Name] = svc
	}
	return &volumeQuiescer{
		deps:       deps,
		bundle:     bundle,
		planByName: byName,
		stopped:    make(map[string]bool),
	}
}

func (q *volumeQuiescer) stopContainers(ctx context.Context, containerNames []string) error {
	if q == nil || q.bundle == nil || len(containerNames) == 0 {
		return nil
	}
	var toStop []DockerContainerSpec
	seen := make(map[string]bool, len(containerNames))
	for _, name := range containerNames {
		if q.stopped[name] || seen[name] {
			continue
		}
		seen[name] = true
		spec, ok := q.planByName[name]
		if !ok {
			continue
		}
		insp, err := InspectContainer(ctx, q.deps.Engine, name)
		if err != nil {
			return err
		}
		if insp == nil || insp.State == nil || !insp.State.Running {
			continue
		}
		toStop = append(toStop, spec)
	}
	if len(toStop) == 0 {
		return nil
	}
	if err := holdGatewayForReplacement(ctx, q.deps, q.bundle, toStop); err != nil {
		return err
	}
	for _, spec := range toStop {
		if err := RemoveContainer(ctx, q.deps.Engine, spec.Name); err != nil {
			return err
		}
		q.stopped[spec.Name] = true
		q.stoppedList = append(q.stoppedList, spec)
	}
	return nil
}

func (q *volumeQuiescer) stopConsumers(ctx context.Context, volumeNames []string) error {
	if q == nil || q.bundle == nil || len(volumeNames) == 0 {
		return nil
	}
	want := make(map[string]bool, len(volumeNames))
	for _, name := range volumeNames {
		want[name] = true
	}
	var names []string
	for _, c := range q.bundle.Containers {
		for _, m := range c.Mounts {
			if want[m.Volume] {
				names = append(names, ContainerName(c.Name))
				break
			}
		}
	}
	return q.stopContainers(ctx, names)
}

func (q *volumeQuiescer) restartContainers(ctx context.Context, containers []DockerContainerSpec) error {
	if q == nil || len(containers) == 0 {
		return nil
	}
	names := make([]string, len(containers))
	for i, svc := range containers {
		names[i] = svc.Name
	}
	releasePending, err := reconcileAndHoldTokenOwnership(ctx, q.deps, q.bundle, names...)
	if err != nil {
		return err
	}
	defer releasePending()
	return replaceContainersConcurrently(ctx, q.deps, q.bundle.Version, "restarting", containers)
}

func (q *volumeQuiescer) restartStopped(ctx context.Context) error {
	if q == nil || len(q.stoppedList) == 0 {
		return nil
	}
	return q.restartContainers(ctx, q.stoppedList)
}

type volumePrepError struct {
	err             error
	failedVolumes   map[string]bool
	failedDocuments bool
}

func (e *volumePrepError) Error() string { return e.err.Error() }
func (e *volumePrepError) Unwrap() error { return e.err }

func filterReadyServices(bundle *GatewayVmRuntimeBundle, services []DockerContainerSpec, failedVolumes map[string]bool, failedDocuments bool) []DockerContainerSpec {
	containerByName := make(map[string]GatewayVmRuntimeContainer, len(bundle.Containers))
	for _, c := range bundle.Containers {
		containerByName[ContainerName(c.Name)] = c
	}
	var ready []DockerContainerSpec
	for _, spec := range services {
		if failedDocuments && spec.Name == ContainerName("gateway") {
			continue
		}
		if c, ok := containerByName[spec.Name]; ok {
			tainted := false
			for _, m := range c.Mounts {
				if failedVolumes[m.Volume] {
					tainted = true
					break
				}
			}
			if tainted {
				continue
			}
		}
		ready = append(ready, spec)
	}
	return ready
}

func (q *volumeQuiescer) restartReadyStopped(ctx context.Context, failedVolumes map[string]bool, failedDocuments bool) error {
	if q == nil || len(q.stoppedList) == 0 {
		return nil
	}
	ready := filterReadyServices(q.bundle, q.stoppedList, failedVolumes, failedDocuments)
	if len(ready) == 0 {
		return nil
	}
	return q.restartContainers(ctx, ready)
}

type hostDirPermissionCache struct {
	mu    sync.Mutex
	ready map[string]string
}

func (c *hostDirPermissionCache) Has(dir, shape string) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ready[dir] == shape
}

func (c *hostDirPermissionCache) Invalidate(dir string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.ready, dir)
}

func (c *hostDirPermissionCache) Record(dir, shape string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ready == nil {
		c.ready = make(map[string]string)
	}
	c.ready[dir] = shape
}

func checkExistingDirNotSymlink(afs AgentFs, dir string) error {
	info, err := afs.Lstat(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("volume directory %s must not be a symlink", dir)
	}
	if !info.IsDir() {
		return fmt.Errorf("volume path %s is not a directory", dir)
	}
	return nil
}

func preflightHostDir(afs AgentFs, stateRoot, dir string) error {
	cleanRoot := strings.TrimRight(stateRoot, "/")
	cleanDir := strings.TrimRight(dir, "/")
	if cleanRoot != "" && strings.HasPrefix(cleanDir, cleanRoot+"/") {
		if err := checkExistingDirNotSymlink(afs, cleanRoot); err != nil {
			return err
		}
		rel := strings.TrimPrefix(cleanDir, cleanRoot+"/")
		parts := strings.Split(rel, "/")
		cur := cleanRoot
		for i := 0; i < len(parts)-1; i++ {
			cur += "/" + parts[i]
			if err := checkExistingDirNotSymlink(afs, cur); err != nil {
				return err
			}
		}
	}
	return checkExistingDirNotSymlink(afs, cleanDir)
}

func preflightVolumes(ctx context.Context, deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle, vmID string) error {
	if deps == nil || bundle == nil {
		return nil
	}
	var ephemeralNames []string
	for _, vol := range bundle.Volumes {
		if vol.Kind == "ephemeral" {
			ephemeralNames = append(ephemeralNames, vol.Name)
		}
	}
	if len(ephemeralNames) > 0 {
		agent, err := InspectContainer(ctx, deps.Engine, AgentContainer)
		if err != nil {
			return err
		}
		if agent == nil || agent.Image == "" {
			return errors.New("scratch preparation requires the running platform agent image")
		}
		root, err := scratchRoot(ctx, deps.Engine, deps.StateRoot)
		if err != nil {
			return err
		}
		headroomChecked := false
		for _, name := range ephemeralNames {
			owner, err := ScratchOwner(bundle, vmID, name)
			if err != nil {
				return err
			}
			fullName, err := ScratchVolumeName(owner, name)
			if err != nil {
				return err
			}
			inspected, err := deps.Engine.Request(ctx, http.MethodGet, "/volumes/"+fullName, nil, nil)
			if err != nil {
				return err
			}
			if inspected.Status == http.StatusNotFound {
				if !headroomChecked {
					boot, err := deps.Fs.DiskUsage("/")
					if err != nil {
						return err
					}
					if boot.FreeBytes < 2*1024*1024*1024 {
						return errors.New("scratch preparation requires at least 2 GiB boot headroom; retained home and existing scratch kept")
					}
					headroomChecked = true
				}
				continue
			}
			if err := assertScratchResponse(inspected.Status, "inspect Docker scratch volume"); err != nil {
				return err
			}
			vol, err := decodeDockerBody[scratchVolume](inspected)
			if err != nil {
				return err
			}
			expectedMount := fmt.Sprintf("%s/volumes/%s/_data", root, fullName)
			if vol.Driver != "local" || vol.Mountpoint != expectedMount || len(vol.Options) != 0 ||
				vol.Labels["ai.octogee.computer-id"] != owner || vol.Labels["ai.octogee.storage"] != "ephemeral" {
				return errors.New("scratch volume has unverified owner or backing storage")
			}
		}
	}
	for _, volume := range bundle.Volumes {
		if volume.Kind != "emptyDir" {
			continue
		}
		dir, err := VolumeHostPath(deps.StateRoot, volume)
		if err != nil {
			return err
		}
		if err := preflightHostDir(deps.Fs, deps.StateRoot, dir); err != nil {
			return err
		}
	}
	for _, c := range bundle.Containers {
		if c.Name == "gateway" {
			documents := deps.StateRoot + "/desktop-home/Documents"
			if err := preflightHostDir(deps.Fs, deps.StateRoot, documents); err != nil {
				return err
			}
			break
		}
	}
	return nil
}

func isOSAgentFs(afs AgentFs) bool {
	switch afs.(type) {
	case osAgentFs, *osAgentFs:
		return true
	default:
		return false
	}
}

func migrateAgentFsDir(afs AgentFs, rootDir string, uid, gid int, dirMode os.FileMode) error {
	groupShared := dirMode&0o070 == 0o070
	rootPerm := dirMode.Perm()
	if groupShared || dirMode&os.ModeSetgid != 0 {
		rootPerm |= os.ModeSetgid
	}
	var walk func(dir string) error
	walk = func(dir string) error {
		entries, err := afs.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, name := range entries {
			child := dir + "/" + name
			info, err := afs.Lstat(child)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return err
			}
			mode := info.Mode()
			if mode&os.ModeSymlink != 0 {
				continue
			}
			if !info.IsDir() && !mode.IsRegular() {
				continue
			}
			if err := afs.Chown(child, uid, gid); err != nil {
				return err
			}
			if groupShared {
				cur := mode.Perm() | (mode & (os.ModeSetuid | os.ModeSetgid | os.ModeSticky))
				var want os.FileMode
				if info.IsDir() {
					want = cur | os.ModeSetgid | 0o070
				} else if cur&0o200 != 0 {
					want = cur | 0o060
				} else {
					want = cur | 0o040
				}
				if want != cur {
					if err := afs.Chmod(child, want); err != nil {
						return err
					}
				}
			}
			if info.IsDir() {
				if err := walk(child); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(rootDir); err != nil {
		return err
	}
	if err := afs.Chown(rootDir, uid, gid); err != nil {
		return err
	}
	return afs.Chmod(rootDir, rootPerm)
}

func hostDirExpectedSharedMode(isDir bool, cur uint32) uint32 {
	if isDir {
		return cur | 0o2070
	}
	if cur&0o200 != 0 {
		return cur | 0o060
	}
	return cur | 0o040
}

func hostDirSameInode(dirRoot *os.Root, wantDev, wantIno uint64) bool {
	f, err := dirRoot.Open(".")
	if err != nil {
		return false
	}
	defer f.Close()
	var st syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		return false
	}
	return uint32(st.Mode)&syscall.S_IFMT == syscall.S_IFDIR && uint64(st.Dev) == wantDev && uint64(st.Ino) == wantIno
}

func hostDirReadNames(dirRoot *os.Root) ([]string, error) {
	f, err := dirRoot.Open(".")
	if err != nil {
		return nil, err
	}
	names, err := f.Readdirnames(-1)
	closeErr := f.Close()
	if err != nil {
		return nil, err
	}
	return names, closeErr
}

func hostDirTreeCompliantOS(rootPath string, uid, gid int, dirMode os.FileMode) (bool, error) {
	if rootPath == "" || !filepath.IsAbs(rootPath) {
		return false, fmt.Errorf("volume root must be an absolute path: %q", rootPath)
	}
	rootFile, err := os.OpenFile(rootPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return false, err
	}
	defer rootFile.Close()

	var rootSt syscall.Stat_t
	if err := syscall.Fstat(int(rootFile.Fd()), &rootSt); err != nil {
		return false, err
	}
	if uint32(rootSt.Mode)&syscall.S_IFMT != syscall.S_IFDIR {
		return false, nil
	}
	wantRootPosix := sharedDirRootMode(dirMode)
	if int(rootSt.Uid) != uid || int(rootSt.Gid) != gid || (uint32(rootSt.Mode)&0o7777) != wantRootPosix {
		return false, nil
	}
	rootDev := uint64(rootSt.Dev)

	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return false, err
	}
	defer root.Close()
	if !hostDirSameInode(root, rootDev, uint64(rootSt.Ino)) {
		return false, nil
	}

	groupShared := dirMode&0o070 == 0o070
	var walk func(dirRoot *os.Root) (bool, error)
	walk = func(dirRoot *os.Root) (bool, error) {
		names, err := hostDirReadNames(dirRoot)
		if err != nil {
			return false, err
		}
		for _, name := range names {
			info, err := dirRoot.Lstat(name)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return false, nil
				}
				return false, err
			}
			mode := info.Mode()
			if mode&os.ModeSymlink != 0 || (!info.IsDir() && !mode.IsRegular()) {
				continue
			}
			st, ok := info.Sys().(*syscall.Stat_t)
			if !ok {
				return false, nil
			}
			if uint64(st.Dev) != rootDev {
				continue
			}
			if groupShared {
				if int(st.Gid) != gid {
					return false, nil
				}
				cur := uint32(st.Mode) & 0o7777
				if cur&0o007 != 0 || hostDirExpectedSharedMode(info.IsDir(), cur) != cur {
					return false, nil
				}
			} else if int(st.Uid) != uid || int(st.Gid) != gid {
				return false, nil
			}
			if info.IsDir() {
				childRoot, err := dirRoot.OpenRoot(name)
				if err != nil {
					if errors.Is(err, os.ErrNotExist) {
						return false, nil
					}
					return false, err
				}
				if !hostDirSameInode(childRoot, uint64(st.Dev), uint64(st.Ino)) {
					_ = childRoot.Close()
					return false, nil
				}
				ok, err := walk(childRoot)
				closeErr := childRoot.Close()
				if err != nil || !ok {
					return ok, err
				}
				if closeErr != nil {
					return false, closeErr
				}
			}
		}
		return true, nil
	}
	return walk(root)
}

func hostDirTreeCompliantAgentFs(afs AgentFs, rootDir string, uid, gid int, dirMode os.FileMode) (bool, error) {
	groupShared := dirMode&0o070 == 0o070
	wantRootPosix := sharedDirRootMode(dirMode)
	checkEntry := func(info fs.FileInfo, isRoot bool) bool {
		mode := info.Mode()
		if mode&os.ModeSymlink != 0 {
			return false
		}
		if isRoot && !info.IsDir() {
			return false
		}
		if !info.IsDir() && !mode.IsRegular() {
			return false
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || int(st.Gid) != gid {
			return false
		}
		cur := uint32(st.Mode) & 0o7777
		if isRoot {
			return int(st.Uid) == uid && cur == wantRootPosix
		}
		if groupShared {
			return cur&0o007 == 0 && hostDirExpectedSharedMode(info.IsDir(), cur) == cur
		}
		return int(st.Uid) == uid
	}
	rootInfo, err := afs.Lstat(rootDir)
	if err != nil {
		return false, err
	}
	if !checkEntry(rootInfo, true) {
		return false, nil
	}
	var walk func(dir string) (bool, error)
	walk = func(dir string) (bool, error) {
		entries, err := afs.ReadDir(dir)
		if err != nil {
			return false, err
		}
		for _, name := range entries {
			child := dir + "/" + name
			info, err := afs.Lstat(child)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return false, nil
				}
				return false, err
			}
			if !info.IsDir() && !info.Mode().IsRegular() {
				continue
			}
			if !checkEntry(info, false) {
				return false, nil
			}
			if info.IsDir() {
				ok, err := walk(child)
				if err != nil || !ok {
					return ok, err
				}
			}
		}
		return true, nil
	}
	return walk(rootDir)
}

func hostDirCacheShape(uid, gid int, wantPosix uint32, info fs.FileInfo) string {
	base := fmt.Sprintf("%d:%d:%04o", uid, gid, wantPosix)
	if info != nil {
		if st, ok := info.Sys().(*syscall.Stat_t); ok && (st.Dev != 0 || st.Ino != 0) {
			return fmt.Sprintf("%s@%d:%d", base, uint64(st.Dev), uint64(st.Ino))
		}
	}
	return base
}

func ensureHostDir(afs AgentFs, dir string, uid, gid int, dirMode os.FileMode, forceShared bool, beforeMigrate func() error) error {
	return ensureHostDirWithCache(afs, nil, "", dir, uid, gid, dirMode, forceShared, beforeMigrate)
}

func ensureHostDirWithCache(afs AgentFs, cache *hostDirPermissionCache, stateRoot, dir string, uid, gid int, dirMode os.FileMode, forceShared bool, beforeMigrate func() error) error {
	if err := preflightHostDir(afs, stateRoot, dir); err != nil {
		return err
	}
	if err := afs.Mkdir(dir); err != nil {
		return err
	}
	groupShared := dirMode&0o070 == 0o070
	wantPosix := sharedDirRootMode(dirMode)
	if isOSAgentFs(afs) {
		info, err := afs.Lstat(dir)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("volume path %s is not a directory", dir)
		}
		shape := hostDirCacheShape(uid, gid, wantPosix, info)
		st, ok := info.Sys().(*syscall.Stat_t)
		metaMismatch := !ok || int(st.Uid) != uid || int(st.Gid) != gid || (uint32(st.Mode)&0o7777) != wantPosix
		if metaMismatch || !cache.Has(dir, shape) || (groupShared && forceShared) {
			if !metaMismatch {
				if compliant, err := hostDirTreeCompliantOS(dir, uid, gid, dirMode); err == nil && compliant {
					cache.Record(dir, shape)
					return nil
				}
			}
			cache.Invalidate(dir)
			if beforeMigrate != nil {
				if err := beforeMigrate(); err != nil {
					return err
				}
			}
			if err := MigrateScratchDir(dir, uid, gid, dirMode); err != nil {
				return err
			}
			if postInfo, statErr := afs.Lstat(dir); statErr == nil {
				shape = hostDirCacheShape(uid, gid, wantPosix, postInfo)
			}
			cache.Record(dir, shape)
		}
		return nil
	}
	info, err := afs.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("volume path %s is not a directory", dir)
	}
	shape := hostDirCacheShape(uid, gid, wantPosix, info)
	metaMismatch := false
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		metaMismatch = int(st.Uid) != uid || int(st.Gid) != gid || (uint32(st.Mode)&0o7777) != wantPosix
	}
	if metaMismatch || !cache.Has(dir, shape) || (groupShared && forceShared) {
		if !metaMismatch {
			if compliant, err := hostDirTreeCompliantAgentFs(afs, dir, uid, gid, dirMode); err == nil && compliant {
				cache.Record(dir, shape)
				return nil
			}
		}
		cache.Invalidate(dir)
		if beforeMigrate != nil {
			if err := beforeMigrate(); err != nil {
				return err
			}
		}
		if err := migrateAgentFsDir(afs, dir, uid, gid, dirMode); err != nil {
			return err
		}
		if postInfo, statErr := afs.Lstat(dir); statErr == nil {
			shape = hostDirCacheShape(uid, gid, wantPosix, postInfo)
		}
		cache.Record(dir, shape)
	}
	return nil
}

func EnsureVolumes(ctx context.Context, deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle, vmID string) error {
	return ensureVolumes(ctx, deps, bundle, vmID, nil, true)
}

func ensureVolumes(ctx context.Context, deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle, vmID string, plan *BundlePlan, forceShared bool) error {
	quiescer := newVolumeQuiescer(deps, bundle, plan)
	var errs []error
	failedVolumes := make(map[string]bool)
	failedDocuments := false
	var ephemeralNames []string
	for _, vol := range bundle.Volumes {
		if vol.Kind == "ephemeral" {
			ephemeralNames = append(ephemeralNames, vol.Name)
		}
	}
	if len(ephemeralNames) > 0 {
		markAllEphemeralFailed := func(err error) {
			for _, rawName := range ephemeralNames {
				failedVolumes[rawName] = true
			}
			errs = append(errs, err)
		}
		agent, err := InspectContainer(ctx, deps.Engine, AgentContainer)
		if err != nil {
			markAllEphemeralFailed(err)
		} else if agent == nil || agent.Image == "" {
			markAllEphemeralFailed(errors.New("scratch preparation requires the running platform agent image"))
		} else {
			var groupOrder []string
			groups := make(map[string][]string)
			var ownerErr error
			for _, name := range ephemeralNames {
				owner, err := ScratchOwner(bundle, vmID, name)
				if err != nil {
					ownerErr = err
					break
				}
				if _, exists := groups[owner]; !exists {
					groupOrder = append(groupOrder, owner)
				}
				groups[owner] = append(groups[owner], name)
			}
			if ownerErr != nil {
				markAllEphemeralFailed(ownerErr)
			} else {
				for _, owner := range groupOrder {
					selected := groups[owner]
					owners := make(map[string]ScratchOwnerPerm, len(selected))
					for _, rawName := range selected {
						uid, gid, dirMode, _ := volumeOwnerIDs(bundle, rawName)
						if dirMode == 0 {
							dirMode = 0o755
						}
						owners[rawName] = ScratchOwnerPerm{UID: uid, GID: gid, Mode: dirMode}
					}
					err := PrepareScratchVolumes(ctx, PrepareScratchInput{
						Engine:       deps.Engine,
						Image:        agent.Image,
						VMID:         owner,
						StateRoot:    deps.StateRoot,
						Names:        selected,
						VolumeOwners: owners,
						ReadyCache:   &deps.scratchCache,
						BeforeCreate: func() error {
							boot, err := deps.Fs.DiskUsage("/")
							if err != nil {
								return err
							}
							if boot.FreeBytes < 2*1024*1024*1024 {
								return errors.New("scratch preparation requires at least 2 GiB boot headroom; retained home and existing scratch kept")
							}
							return nil
						},
						BeforeMigrate: func(migrateCtx context.Context) error {
							return quiescer.stopConsumers(migrateCtx, selected)
						},
					})
					if err != nil {
						for _, rawName := range selected {
							failedVolumes[rawName] = true
						}
						errs = append(errs, err)
					}
				}
			}
		}
	}
	for _, volume := range bundle.Volumes {
		if volume.Kind != "emptyDir" {
			continue
		}
		dir, err := VolumeHostPath(deps.StateRoot, volume)
		if err != nil {
			failedVolumes[volume.Name] = true
			errs = append(errs, err)
			continue
		}
		uid, gid, dirMode, _ := volumeOwnerIDs(bundle, volume.Name)
		volName := volume.Name
		if err := ensureHostDirWithCache(deps.Fs, &deps.hostDirCache, deps.StateRoot, dir, uid, gid, dirMode, forceShared, func() error {
			return quiescer.stopConsumers(ctx, []string{volName})
		}); err != nil {
			failedVolumes[volName] = true
			errs = append(errs, err)
		}
	}
	x11 := bundle != nil && bundle.Desktop != nil && *bundle.Desktop == "x11"
	for _, c := range bundle.Containers {
		if c.Name == "gateway" {
			documents := deps.StateRoot + "/desktop-home/Documents"
			docUID, docGID, docMode := GatewayUID, SharedVolumeGID, os.FileMode(0o770)
			if x11 {
				docUID, docGID, docMode = DesktopUID, DesktopGID, 0o700
			}
			if err := ensureHostDirWithCache(deps.Fs, &deps.hostDirCache, deps.StateRoot, documents, docUID, docGID, docMode, forceShared, func() error {
				return quiescer.stopContainers(ctx, []string{ContainerName("gateway")})
			}); err != nil {
				failedDocuments = true
				errs = append(errs, err)
			}
			break
		}
	}
	if len(errs) == 0 {
		return quiescer.restartStopped(ctx)
	}
	if restartErr := quiescer.restartReadyStopped(ctx, failedVolumes, failedDocuments); restartErr != nil {
		errs = append(errs, restartErr)
	}
	return &volumePrepError{
		err:             errors.Join(errs...),
		failedVolumes:   failedVolumes,
		failedDocuments: failedDocuments,
	}
}

func EnsureOpenShellState(deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle) (*MaterializedOpenShellState, error) {
	if bundle == nil || bundle.OpenShell == nil {
		return nil, nil
	}
	res, err := MaterializeOpenShellState(deps.Fs, deps.StateRoot, bundle.OpenShell)
	if err != nil {
		return nil, err
	}
	if res.Changed {
		deps.Log(fmt.Sprintf("[vm-agent] materialized OpenShell sandbox config in %s (policy=%s, fingerprint=%s)", res.Dir, res.PolicyContainerPath, res.Fingerprint))
	}
	return res, nil
}

func ProbeHostDesktopAuth(ctx context.Context, deps *VmAgentDeps) (bool, error) {
	agent, err := InspectContainer(ctx, deps.Engine, AgentContainer)
	if err != nil {
		return false, err
	}
	if agent == nil || agent.Image == "" {
		return false, fmt.Errorf("host desktop probe: %s container not found", AgentContainer)
	}
	if err := RemoveContainer(ctx, deps.Engine, HostProbeContainer); err != nil {
		return false, err
	}
	config := map[string]any{
		"Image":           agent.Image,
		"NetworkDisabled": true,
		"HostConfig": map[string]any{
			"Binds": []string{path.Dir(HostOpenClawVNCReflector) + ":" + hostProbeBin + ":ro"},
		},
	}
	if _, err := CreateContainer(ctx, deps.Engine, HostProbeContainer, config); err != nil {
		return false, err
	}
	shipped, probeErr := ContainerPathExists(ctx, deps.Engine, HostProbeContainer, hostProbeBin+"/"+path.Base(HostOpenClawVNCReflector))
	rmErr := RemoveContainer(ctx, deps.Engine, HostProbeContainer)
	if probeErr != nil {
		return false, errors.Join(probeErr, rmErr)
	}
	if rmErr != nil {
		return false, rmErr
	}
	if !shipped {
		deps.Log(fmt.Sprintf(
			"[vm-agent] this computer's image has no %s, so its desktop publishes no OpenClaw VNC password; "+
				"octogee-gateway runs without %s and the OpenClaw desktop panel is unavailable on this computer",
			HostOpenClawVNCReflector, GatewayHostDesktopAuthDir,
		))
	}
	return shipped, nil
}

func hostDesktopAuth(ctx context.Context, deps *VmAgentDeps, state VmAgentState) (bool, error) {
	if state.HostDesktopAuth != nil {
		return *state.HostDesktopAuth, nil
	}
	return ProbeHostDesktopAuth(ctx, deps)
}

func replaceContainer(ctx context.Context, engine DockerEngine, spec DockerContainerSpec) error {
	if err := RemoveContainer(ctx, engine, spec.Name); err != nil {
		return err
	}
	if _, err := CreateContainer(ctx, engine, spec.Name, spec.Config); err != nil {
		return err
	}
	return StartContainer(ctx, engine, spec.Name)
}

func resumeWriters(ctx context.Context, deps *VmAgentDeps, names []string) error {
	errs := make([]error, len(names)+1)
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func(idx int, container string) {
			defer wg.Done()
			if err := SetContainerRestartPolicy(ctx, deps.Engine, container, ServiceRestartPolicy); err != nil {
				errs[idx] = err
				return
			}
			errs[idx] = SetContainerPaused(ctx, deps.Engine, container, false)
		}(i, name)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		errs[len(names)] = deps.Home.Desktop.Run(ctx, "thaw")
	}()
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("home snapshot resume failed: %w", err)
	}
	return nil
}

func makeHomeDeps(deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle, holdAfterSnapshot bool) *HomeCheckpointDeps {
	var desktopFroze bool
	return &HomeCheckpointDeps{
		BrokerClientDeps: deps.brokerDeps(),
		StateRoot:        deps.StateRoot,
		Shell:            deps.Home.Shell,
		Fs:               deps.Home.Fs,
		Now:              deps.Now,
		Log:              deps.Log,
		LogError:         deps.LogError,
		Desktop:          deps.Home.Desktop,
		TransferTimeout:  deps.TransferTimeout,
		CaptureSnapshot: func(ctx context.Context) error {
			return CaptureHomeSnapshot(ctx, SnapshotDeps{
				Engine:          deps.Engine,
				StateRoot:       deps.StateRoot,
				Fs:              deps.Home.Fs,
				Shell:           deps.Home.Shell,
				SnapshotTimeout: deps.SnapshotTimeout,
				SkipSync:        desktopFroze,
			})
		},
		DiscardSnapshot: func(ctx context.Context) error {
			return DiscardHomeSnapshot(ctx, SnapshotDeps{
				Engine:          deps.Engine,
				StateRoot:       deps.StateRoot,
				Fs:              deps.Home.Fs,
				SnapshotTimeout: deps.SnapshotTimeout,
			})
		},
		Snapshot: func(ctx context.Context, work func() error) error {
			startedAt := deps.Now()
			var paused []string
			var errs []error
			desktopFroze = false
			label := "scheduled checkpoint"
			if holdAfterSnapshot {
				label = "requested checkpoint, then holding them"
			}
			deps.Log(fmt.Sprintf("[vm-agent] home snapshot pausing %d writers for a %s", len(bundle.Containers), label))
			err := func() error {
				for _, container := range bundle.Containers {
					name := ContainerName(container.Name)
					paused = append(paused, name)
					if holdAfterSnapshot {
						if err := SetContainerRestartPolicy(ctx, deps.Engine, name, "no"); err != nil {
							return err
						}
					}
					inspected, err := InspectContainer(ctx, deps.Engine, name)
					if err != nil {
						return err
					}
					if inspected == nil || inspected.State == nil || !inspected.State.Paused {
						if err := SetContainerPaused(ctx, deps.Engine, name, true); err != nil {
							return err
						}
					}
				}
				if err := deps.Home.Desktop.Run(ctx, "freeze"); err != nil {
					return err
				}
				desktopFroze = true
				return work()
			}()
			if err != nil {
				errs = append(errs, err)
			}
			if !holdAfterSnapshot {
				if resumeErr := resumeWriters(ctx, deps, paused); resumeErr != nil {
					errs = append(errs, resumeErr)
				}
			}
			statusWord := "resumed"
			if holdAfterSnapshot {
				statusWord = "held for retirement"
			}
			deps.Log(fmt.Sprintf("[vm-agent] home snapshot writers %s after %dms", statusWord, deps.Now()-startedAt))
			if len(errs) > 0 {
				return fmt.Errorf("home snapshot failed: %w", errors.Join(errs...))
			}
			return nil
		},
	}
}

func restoreHomeWithBackoff(ctx context.Context, deps *VmAgentDeps, home *HomeCheckpointDeps, scope HomeScope) (HomeRestoreResult, error) {
	deps.restoreBackoffMu.Lock()
	previous := deps.restoreBackoff
	deps.restoreBackoffMu.Unlock()
	if previous != nil && deps.Now() < previous.retryAt {
		return HomeRestoreResult{}, fmt.Errorf("[vm-agent] home restore failed %d time(s); retrying after %s", previous.failures, FormatIsoUTC(previous.retryAt))
	}
	result, err := RestoreHome(ctx, home, scope)
	deps.restoreBackoffMu.Lock()
	defer deps.restoreBackoffMu.Unlock()
	if err == nil {
		deps.restoreBackoff = nil
		return result, nil
	}
	failures := 1
	if previous != nil {
		failures = previous.failures + 1
	}
	shift := failures - 1
	if shift > 10 {
		shift = 10
	}
	delayMs := HomeRestoreRetryMs << shift
	if delayMs > HomeRestoreRetryMaxMs {
		delayMs = HomeRestoreRetryMaxMs
	}
	deps.restoreBackoff = &restoreBackoffState{
		failures: failures,
		retryAt:  deps.Now() + delayMs,
	}
	return HomeRestoreResult{}, err
}

func RestoreHomeIfEmpty(ctx context.Context, deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle) error {
	scope, err := GetHomeScope(deps.StateRoot, bundle)
	if err != nil {
		return err
	}
	if scope == nil {
		gate := deps.StateRoot + "/" + HomeRestoreGate
		gated, err := deps.Home.Fs.Exists(gate)
		if err != nil {
			return err
		}
		if gated {
			return fmt.Errorf("[vm-agent] the checkpoint restore gate %s is closed but bundle %s carries no user home to restore; writers stay off", gate, bundle.Version)
		}
		return nil
	}
	home := makeHomeDeps(deps, bundle, false)
	result, err := restoreHomeWithBackoff(ctx, deps, home, *scope)
	if err != nil {
		return err
	}
	if err := AdmitHome(ctx, home, *scope); err != nil {
		return err
	}
	if result.Status == "restored" {
		deps.Log(fmt.Sprintf("[vm-agent] home restore restored %s (%d bytes)", result.Name, result.Size))
	}
	return nil
}

func sameClaimLease(existing *UserClaimRecord, claim UserClaimRecord) bool {
	if existing == nil || existing.ClaimedAt <= 0 ||
		existing.GatewayID != claim.GatewayID ||
		existing.OwnerUID != claim.OwnerUID ||
		existing.BuilderSlug != claim.BuilderSlug {
		return false
	}
	if existing.LeaseID == nil || claim.LeaseID == nil || *claim.LeaseID == "" || *existing.LeaseID != *claim.LeaseID {
		return false
	}
	if existing.Generation == nil || claim.Generation == nil || *claim.Generation < 1 || *existing.Generation != *claim.Generation {
		return false
	}
	return true
}

func assertHomeClaimOwner(deps *VmAgentDeps, file string, claim UserClaimRecord) (*UserClaimRecord, error) {
	raw, err := deps.Fs.ReadFile(file)
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, nil
	}
	existing := ParseUserClaimRecord([]byte(*raw))
	if existing == nil {
		return nil, fmt.Errorf("[vm-agent] User claim %s in this home is malformed; refusing to start %s", file, claim.GatewayID)
	}
	if existing.OwnerUID != claim.OwnerUID || existing.BuilderSlug != claim.BuilderSlug {
		return nil, fmt.Errorf(
			"[vm-agent] this home is claimed by %s/%s on %s, not %s/%s; refusing to start %s",
			existing.OwnerUID, existing.BuilderSlug, existing.GatewayID,
			claim.OwnerUID, claim.BuilderSlug, claim.GatewayID,
		)
	}
	if existing.GatewayID != claim.GatewayID {
		deps.Log(fmt.Sprintf("[vm-agent] %s's home moves its claim from %s to %s", claim.BuilderSlug, existing.GatewayID, claim.GatewayID))
	}
	return existing, nil
}

func WriteBundleUserClaim(deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle) error {
	identity, err := BundleUserIdentity(bundle)
	if err != nil {
		return err
	}
	var dataVol *GatewayVmRuntimeVolume
	for i := range bundle.Volumes {
		if bundle.Volumes[i].Name == HomeVolumeName && bundle.Volumes[i].Kind == "emptyDir" {
			dataVol = &bundle.Volumes[i]
			break
		}
	}
	if identity == nil || dataVol == nil {
		deps.Log(fmt.Sprintf("[vm-agent] bundle %s carries no user identity; the gateway reads its claim from the broker", bundle.Version))
		return nil
	}
	hostPath, err := VolumeHostPath(deps.StateRoot, *dataVol)
	if err != nil {
		return err
	}
	dir := hostPath + "/.openclaw"
	file := dir + "/" + UserClaimFile
	claim := UserClaimFromIdentity(bundle.GatewayID, *identity, deps.Now())
	existing, err := assertHomeClaimOwner(deps, file, claim)
	if err != nil {
		return err
	}
	if existing != nil && existing.GatewayID != claim.GatewayID {
		if err := prunePrelaunchAnchorsOnGatewayMove(deps.Fs, dir); err != nil {
			return err
		}
	}
	if sameClaimLease(existing, claim) {
		claim.ClaimedAt = existing.ClaimedAt
	}
	if err := deps.Fs.Mkdir(dir); err != nil {
		return err
	}
	uid, gid := GatewayUID, GatewayGID
	if gatewayRuntimeUID(bundle) == DesktopUID {
		uid, gid = DesktopUID, DesktopGID
	}
	if err := deps.Fs.Chown(dir, uid, gid); err != nil {
		return err
	}
	raw, err := json.Marshal(claim)
	if err != nil {
		return err
	}
	if err := deps.Fs.WriteFile(file, string(raw)+"\n", 0o600); err != nil {
		return err
	}
	return deps.Fs.Chown(file, uid, gid)
}

var prelaunchArchiveDirRe = regexp.MustCompile(`^held-([a-zA-Z0-9]{6}|[0-9]{1,10})$`)

func prunePrelaunchAnchorsOnGatewayMove(afs AgentFs, openclawDir string) error {
	base := openclawDir + "/.octogee-prelaunch-anchors"
	baseInfo, err := afs.Lstat(base)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if !baseInfo.IsDir() || baseInfo.Mode()&os.ModeSymlink != 0 {
		return afs.RemoveAll(base)
	}
	agentsRoot := openclawDir + "/agents"
	agentsInfo, err := afs.Lstat(agentsRoot)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	agentsDirValid := err == nil && agentsInfo.IsDir() && agentsInfo.Mode()&os.ModeSymlink == 0
	entries, err := afs.ReadDir(base)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		entryPath := base + "/" + entry
		info, err := afs.Lstat(entryPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || !prelaunchArchiveDirRe.MatchString(entry) {
			if err := afs.RemoveAll(entryPath); err != nil {
				return err
			}
			continue
		}
		subEntries, err := afs.ReadDir(entryPath)
		if err != nil {
			return err
		}
		for _, name := range subEntries {
			filePath := entryPath + "/" + name
			finfo, err := afs.Lstat(filePath)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return err
			}
			if !finfo.Mode().IsRegular() || !strings.HasSuffix(name, ".sqlite") {
				if err := afs.RemoveAll(filePath); err != nil {
					return err
				}
				continue
			}
			agentID := strings.TrimSuffix(name, ".sqlite")
			if agentID == "" || strings.Contains(agentID, "/") || agentID == "." || agentID == ".." {
				if err := afs.RemoveAll(filePath); err != nil {
					return err
				}
				continue
			}
			agentExists := false
			liveExists := false
			if agentsDirValid {
				agentDir := agentsRoot + "/" + agentID
				agentInfo, err := afs.Lstat(agentDir)
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
				agentExists = err == nil && agentInfo.IsDir() && agentInfo.Mode()&os.ModeSymlink == 0
				if agentExists {
					agentSubDir := agentDir + "/agent"
					subInfo, err := afs.Lstat(agentSubDir)
					if err != nil && !errors.Is(err, os.ErrNotExist) {
						return err
					}
					if err == nil && subInfo.IsDir() && subInfo.Mode()&os.ModeSymlink == 0 {
						livePath := agentSubDir + "/openclaw-agent.sqlite"
						liveInfo, err := afs.Lstat(livePath)
						if err != nil && !errors.Is(err, os.ErrNotExist) {
							return err
						}
						liveExists = err == nil && liveInfo.Mode().IsRegular()
					}
				}
			}
			if !agentExists || liveExists {
				if err := afs.Remove(filePath); err != nil {
					return err
				}
			}
		}
		remaining, err := afs.ReadDir(entryPath)
		if err != nil {
			return err
		}
		if len(remaining) == 0 {
			if err := afs.Remove(entryPath); err != nil {
				return err
			}
		}
	}
	remaining, err := afs.ReadDir(base)
	if err != nil {
		return err
	}
	if len(remaining) == 0 {
		return afs.Remove(base)
	}
	return nil
}

var errBootDiskHeadroom = errors.New("boot disk needs at least 16 GiB free before pulling an image")

func assertBootDiskHeadroom(deps *VmAgentDeps) (int64, error) {
	boot, err := deps.Fs.DiskUsage("/")
	if err != nil {
		return 0, err
	}
	if boot.FreeBytes < MinBootDiskFreeBytes {
		return 0, errBootDiskHeadroom
	}
	return boot.FreeBytes, nil
}

func makeBootDiskHeadroom(ctx context.Context, deps *VmAgentDeps, wanted []string) (int64, error) {
	freeBytes, err := assertBootDiskHeadroom(deps)
	if !errors.Is(err, errBootDiskHeadroom) {
		return freeBytes, err
	}
	removed, removeErr := RemoveUnusedImagesExcept(ctx, deps.Engine, wanted)
	if removeErr != nil {
		deps.Log(fmt.Sprintf("[vm-agent] image reclaim before pulling failed: %s", removeErr.Error()))
	}
	if removed > 0 {
		deps.Log(fmt.Sprintf("[vm-agent] removed %d unused image(s) to make room before pulling", removed))
	}
	return assertBootDiskHeadroom(deps)
}

func ensureImages(ctx context.Context, deps *VmAgentDeps, images, wanted []string) error {
	var missing []string
	for _, img := range images {
		has, err := HasImmutableImage(ctx, deps.Engine, img)
		if err != nil {
			return err
		}
		if !has {
			missing = append(missing, img)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	freeBytes, err := makeBootDiskHeadroom(ctx, deps, wanted)
	if err != nil {
		return err
	}
	registryAuth := CreateRegistryAuth(RegistryAuthDeps{
		Metadata:            deps.Metadata,
		HTTPClient:          deps.HTTPClient,
		RegistryCredentials: deps.RegistryCredentials,
		SecretManagerBase:   deps.SecretManagerBase,
	})
	pullOne := func(image string) error {
		auth, err := registryAuth(ctx, image)
		if err != nil {
			return err
		}
		deps.Log("[vm-agent] pulling " + image)
		return PullImage(ctx, deps.Engine, image, auth)
	}
	parallelThreshold := MinBootDiskFreeBytes + int64(len(missing)-1)*ParallelPullExtraImageBytes
	if len(missing) == 1 || freeBytes >= parallelThreshold {
		errs := make([]error, len(missing))
		var wg sync.WaitGroup
		for i, img := range missing {
			wg.Add(1)
			go func(idx int, image string) {
				defer wg.Done()
				errs[idx] = pullOne(image)
			}(i, img)
		}
		wg.Wait()
		for _, e := range errs {
			if e != nil {
				return e
			}
		}
		return nil
	}
	for i, img := range missing {
		if i > 0 {
			if _, err := makeBootDiskHeadroom(ctx, deps, wanted); err != nil {
				return err
			}
		}
		if err := pullOne(img); err != nil {
			return err
		}
	}
	return nil
}

func holdGatewayForReplacement(ctx context.Context, deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle, services []DockerContainerSpec) error {
	hasGateway := false
	for _, svc := range services {
		if svc.Name == "octogee-gateway" {
			hasGateway = true
			break
		}
	}
	if !hasGateway {
		return nil
	}
	gateway, err := InspectContainer(ctx, deps.Engine, "octogee-gateway")
	if err != nil {
		return err
	}
	if gateway == nil || gateway.State == nil || !gateway.State.Running {
		return nil
	}
	if gateway.State.Paused {
		return errors.New("cannot replace a paused Native gateway")
	}
	var data *GatewayVmRuntimeVolume
	for i := range bundle.Volumes {
		if bundle.Volumes[i].Name == HomeVolumeName && bundle.Volumes[i].Kind == "emptyDir" {
			data = &bundle.Volumes[i]
			break
		}
	}
	if data == nil {
		return errors.New("cannot stop Native without its persistent home volume")
	}
	hostPath, err := VolumeHostPath(deps.StateRoot, *data)
	if err != nil {
		return err
	}
	startedAt := deps.Now()
	if err := deps.HoldOpenClaw(ctx, hostPath+"/.openclaw"); err != nil {
		return err
	}
	deps.Log(fmt.Sprintf("[vm-agent] Native supervisor stopped gateway for replacement in %dms", deps.Now()-startedAt))
	return nil
}

func ApplyBundle(ctx context.Context, deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle, plan BundlePlan) error {
	return applyBundle(ctx, deps, bundle, plan, nil, nil)
}

func initVolumesReady(bundle *GatewayVmRuntimeBundle, failedVolumes map[string]bool) bool {
	if bundle == nil || bundle.Init == nil {
		return true
	}
	for _, m := range bundle.Init.Mounts {
		if failedVolumes[m.Volume] {
			return false
		}
	}
	return true
}

func runPlanInit(ctx context.Context, deps *VmAgentDeps, initSpec *DockerContainerSpec) error {
	if initSpec == nil {
		return nil
	}
	deps.Log("[vm-agent] running init " + initSpec.Name)
	if err := replaceContainer(ctx, deps.Engine, *initSpec); err != nil {
		return err
	}
	code, err := WaitContainer(ctx, deps.Engine, initSpec.Name)
	if err != nil {
		return err
	}
	if code != 0 {
		output, err := initOutput(ctx, deps.Engine, *initSpec)
		if err != nil {
			deps.Log(fmt.Sprintf("[vm-agent] init output unavailable: %s", err.Error()))
		}
		return &initExitError{name: initSpec.Name, code: code, output: output}
	}
	return RemoveContainer(ctx, deps.Engine, initSpec.Name)
}

func applyBundle(ctx context.Context, deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle, plan BundlePlan, preflight, prepareVolumes func() error) error {
	images := ImagesToPull(bundle)
	if err := ensureImages(ctx, deps, images, images); err != nil {
		return err
	}
	if preflight != nil {
		if err := preflight(); err != nil {
			return err
		}
	}
	if err := holdGatewayForReplacement(ctx, deps, bundle, plan.Services); err != nil {
		return err
	}
	for _, svc := range plan.Services {
		if err := RemoveContainer(ctx, deps.Engine, svc.Name); err != nil {
			return err
		}
	}
	if err := RestoreHomeIfEmpty(ctx, deps, bundle); err != nil {
		return err
	}
	if prepareVolumes != nil {
		if prepErr := prepareVolumes(); prepErr != nil {
			var partial *volumePrepError
			if errors.As(prepErr, &partial) && initVolumesReady(bundle, partial.failedVolumes) {
				ready := filterReadyServices(bundle, plan.Services, partial.failedVolumes, partial.failedDocuments)
				if len(ready) > 0 {
					readyNames := make([]string, len(ready))
					for i, svc := range ready {
						readyNames[i] = svc.Name
					}
					releasePending, tokErr := reconcileAndHoldTokenOwnership(ctx, deps, bundle, readyNames...)
					if tokErr != nil {
						return errors.Join(prepErr, tokErr)
					}
					defer releasePending()
					if !partial.failedVolumes[HomeVolumeName] {
						if claimErr := WriteBundleUserClaim(deps, bundle); claimErr != nil {
							return errors.Join(prepErr, claimErr)
						}
					}
					if initErr := runPlanInit(ctx, deps, plan.Init); initErr != nil {
						return errors.Join(prepErr, initErr)
					}
					if startErr := replaceContainersConcurrently(ctx, deps, bundle.Version, "starting", ready); startErr != nil {
						return errors.Join(prepErr, startErr)
					}
				}
			}
			return prepErr
		}
		starting := make([]string, len(plan.Services))
		for i, svc := range plan.Services {
			starting[i] = svc.Name
		}
		releasePending, err := reconcileAndHoldTokenOwnership(ctx, deps, bundle, starting...)
		if err != nil {
			return err
		}
		defer releasePending()
	}
	if err := WriteBundleUserClaim(deps, bundle); err != nil {
		return err
	}
	if err := runPlanInit(ctx, deps, plan.Init); err != nil {
		return err
	}
	return replaceContainersConcurrently(ctx, deps, bundle.Version, "starting", plan.Services)
}

func replaceContainersConcurrently(ctx context.Context, deps *VmAgentDeps, version, verb string, services []DockerContainerSpec) error {
	if len(services) <= 1 {
		for _, svc := range services {
			deps.Log(fmt.Sprintf("[vm-agent] %s %s (%s)", verb, svc.Name, version))
			if err := replaceContainer(ctx, deps.Engine, svc); err != nil {
				return err
			}
		}
		return nil
	}
	errs := make([]error, len(services))
	var wg sync.WaitGroup
	for i, svc := range services {
		deps.Log(fmt.Sprintf("[vm-agent] %s %s (%s)", verb, svc.Name, version))
		wg.Add(1)
		go func(idx int, spec DockerContainerSpec) {
			defer wg.Done()
			errs[idx] = replaceContainer(ctx, deps.Engine, spec)
		}(i, svc)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func ApplyServices(ctx context.Context, deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle, services []DockerContainerSpec) error {
	return applyServices(ctx, deps, bundle, services, nil, nil)
}

func applyServices(ctx context.Context, deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle, services []DockerContainerSpec, preflight, prepareVolumes func() error) error {
	seen := make(map[string]bool)
	var imgs []string
	for _, svc := range services {
		if !seen[svc.Config.Image] {
			seen[svc.Config.Image] = true
			imgs = append(imgs, svc.Config.Image)
		}
	}
	if bundle != nil && bundle.OpenShell != nil && isPullableOpenShellImage(bundle.OpenShell.Image) {
		for _, svc := range services {
			if svc.Name == "octogee-gateway" {
				if !seen[bundle.OpenShell.Image] {
					seen[bundle.OpenShell.Image] = true
					imgs = append(imgs, bundle.OpenShell.Image)
				}
				break
			}
		}
	}
	if err := ensureImages(ctx, deps, imgs, ImagesToPull(bundle)); err != nil {
		return err
	}
	if preflight != nil {
		if err := preflight(); err != nil {
			return err
		}
	}
	if err := holdGatewayForReplacement(ctx, deps, bundle, services); err != nil {
		return err
	}
	if prepareVolumes != nil {
		starting := make([]string, len(services))
		removed := make([]DockerContainerSpec, 0, len(services))
		for i, svc := range services {
			starting[i] = svc.Name
			if rmErr := RemoveContainer(ctx, deps.Engine, svc.Name); rmErr != nil {
				if len(removed) > 0 {
					var (
						ready   []DockerContainerSpec
						prepErr = prepareVolumes()
					)
					if prepErr == nil {
						ready = removed
					} else {
						var partial *volumePrepError
						if errors.As(prepErr, &partial) {
							ready = filterReadyServices(bundle, removed, partial.failedVolumes, partial.failedDocuments)
						} else {
							return errors.Join(rmErr, prepErr)
						}
					}
					if len(ready) > 0 {
						readyNames := make([]string, len(ready))
						for j, rsvc := range ready {
							readyNames[j] = rsvc.Name
						}
						releasePending, tokErr := reconcileAndHoldTokenOwnership(ctx, deps, bundle, readyNames...)
						if tokErr != nil {
							return errors.Join(rmErr, prepErr, tokErr)
						}
						defer releasePending()
						if startErr := replaceContainersConcurrently(ctx, deps, bundle.Version, "replacing", ready); startErr != nil {
							return errors.Join(rmErr, prepErr, startErr)
						}
					}
					return errors.Join(rmErr, prepErr)
				}
				return rmErr
			}
			removed = append(removed, svc)
		}
		if prepErr := prepareVolumes(); prepErr != nil {
			var partial *volumePrepError
			if errors.As(prepErr, &partial) {
				ready := filterReadyServices(bundle, services, partial.failedVolumes, partial.failedDocuments)
				if len(ready) > 0 {
					readyNames := make([]string, len(ready))
					for i, svc := range ready {
						readyNames[i] = svc.Name
					}
					releasePending, tokErr := reconcileAndHoldTokenOwnership(ctx, deps, bundle, readyNames...)
					if tokErr != nil {
						return errors.Join(prepErr, tokErr)
					}
					defer releasePending()
					if startErr := replaceContainersConcurrently(ctx, deps, bundle.Version, "replacing", ready); startErr != nil {
						return errors.Join(prepErr, startErr)
					}
				}
			}
			return prepErr
		}
		releasePending, err := reconcileAndHoldTokenOwnership(ctx, deps, bundle, starting...)
		if err != nil {
			return err
		}
		defer releasePending()
	}
	return replaceContainersConcurrently(ctx, deps, bundle.Version, "replacing", services)
}

func SyncUserDesk(ctx context.Context, deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle) {
	scope, err := GetHomeScope(deps.StateRoot, bundle)
	if err != nil || scope == nil {
		return
	}
	deskDeps := DeskDeps{
		BrokerClientDeps:  deps.brokerDeps(),
		Fs:                deps.Fs,
		Log:               deps.Log,
		ControlURL:        deps.ControlURL,
		ControlSecretFile: deps.ControlSecretFile,
	}
	desk, err := FetchDesk(ctx, deskDeps, scope.Slug)
	if err != nil {
		deps.Log(fmt.Sprintf("[vm-agent] desk sync failed: %s", err.Error()))
		return
	}
	if desk == nil {
		deps.Log(fmt.Sprintf("[vm-agent] desk sync waiting: %s has no configured user bootstrap yet", scope.Slug))
		return
	}
	written, err := SyncDesk(ctx, deskDeps, *scope, *desk)
	if err != nil {
		deps.Log(fmt.Sprintf("[vm-agent] desk sync failed: %s", err.Error()))
		return
	}
	if written {
		agentName := desk.AgentName
		if agentName == "" {
			agentName = "agent"
		}
		deps.Log(fmt.Sprintf("[vm-agent] desk written for %s: %s as %s %s", scope.Slug, agentName, desk.Look.Style, desk.Look.Color))
	}
}

func outstandingCheckpointRequestedAt(signal HomeCheckpointSignal) *int64 {
	if signal.RequestedAt == nil {
		return nil
	}
	var completed int64
	if signal.CompletedAt != nil {
		completed = *signal.CompletedAt
	}
	if *signal.RequestedAt > completed {
		return signal.RequestedAt
	}
	return nil
}

func scheduledHomeCheckpointDue(state VmAgentState, now int64) bool {
	return state.HomeCheckpointCheckedAt == nil || now-*state.HomeCheckpointCheckedAt >= int64(HomeCheckpointInterval/time.Millisecond)
}

func checkpointHomeIfDue(
	ctx context.Context,
	deps *VmAgentDeps,
	bundle *GatewayVmRuntimeBundle,
	signal HomeCheckpointSignal,
	state VmAgentState,
	scheduledDue bool,
) VmAgentState {
	force := outstandingCheckpointRequestedAt(signal) != nil
	if !force && !scheduledDue {
		return state
	}
	now := deps.Now()
	scope, err := GetHomeScope(deps.StateRoot, bundle)
	if err != nil || scope == nil {
		requested := ""
		if force && signal.RequestedAt != nil {
			requested = fmt.Sprintf(" (requested at %d)", *signal.RequestedAt)
		}
		deps.Log(fmt.Sprintf("[vm-agent] home checkpoint skipped%s: bundle %s carries no user home (data emptyDir + user identity)", requested, bundle.Version))
		next := state
		next.HomeCheckpointCheckedAt = &now
		return next
	}
	if !force && signal.DeferScheduled {
		deps.Log("[vm-agent] scheduled home checkpoint deferred until serving", LogContext{
			"gatewayId":   deps.GatewayID,
			"builderSlug": scope.Slug,
			"category":    "home-checkpoint",
			"phase":       "check-home",
			"status":      "skipped",
			"reason":      "home-not-serving",
		})
		next := state
		next.HomeCheckpointCheckedAt = &now
		return next
	}

	reportEvery := deps.CheckpointImageReportEvery
	if reportEvery <= 0 {
		reportEvery = defaultImageReportInterval
	}
	stopReports := make(chan struct{})
	var reportWg sync.WaitGroup
	reportWg.Add(1)
	go func() {
		defer reportWg.Done()
		ticker := time.NewTicker(reportEvery)
		defer ticker.Stop()
		for {
			select {
			case <-stopReports:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := publishImageReport(ctx, deps); err != nil {
					deps.Log(fmt.Sprintf("[vm-agent] checkpoint image report failed: %s", err.Error()))
				}
			}
		}
	}()

	result, cpErr := CheckpointHome(ctx, makeHomeDeps(deps, bundle, force), *scope, force, signal.RequestedAt)
	close(stopReports)
	reportWg.Wait()

	if cpErr != nil {
		deps.Log(fmt.Sprintf("[vm-agent] home checkpoint failed: %s", cpErr.Error()))
	} else if result.Status == "uploaded" {
		reqPart := ""
		if force {
			reqPart = ", requested"
		}
		prunedPart := "?"
		if result.Pruned != nil {
			prunedPart = fmt.Sprintf("%d", *result.Pruned)
		}
		deps.Log(fmt.Sprintf("[vm-agent] home checkpoint %s uploaded (%d bytes%s; pruned %s)", result.Name, result.Size, reqPart, prunedPart))
	}
	next := state
	next.HomeCheckpointCheckedAt = &now
	return next
}

func allHomeWritersHeld(running []*ContainerInspection) bool {
	for _, inspection := range running {
		if inspection == nil || inspection.State == nil || !inspection.State.Running || !inspection.State.Paused {
			return false
		}
	}
	return true
}

func keepAcknowledgedCheckpointHeld(
	ctx context.Context,
	deps *VmAgentDeps,
	bundle *GatewayVmRuntimeBundle,
	running []*ContainerInspection,
	signal HomeCheckpointSignal,
) (bool, error) {
	if signal.RequestedAt == nil || signal.CompletedAt == nil || *signal.CompletedAt < *signal.RequestedAt {
		return false, nil
	}
	if err := deps.Home.Desktop.Run(ctx, "freeze"); err != nil {
		return false, err
	}
	repaused := 0
	for index, inspection := range running {
		if inspection == nil || inspection.State == nil || !inspection.State.Running {
			continue
		}
		name := ContainerName(bundle.Containers[index].Name)
		if err := SetContainerRestartPolicy(ctx, deps.Engine, name, "no"); err != nil {
			return false, err
		}
		if inspection.State.Paused {
			continue
		}
		if err := SetContainerPaused(ctx, deps.Engine, name, true); err != nil {
			return false, err
		}
		repaused++
	}
	if repaused > 0 {
		deps.Log(fmt.Sprintf("[vm-agent] paused %d home writers again to keep the checkpoint requested at %d consistent", repaused, *signal.RequestedAt))
	}
	return true, nil
}

func releaseHomeWriterHold(
	ctx context.Context,
	deps *VmAgentDeps,
	bundle *GatewayVmRuntimeBundle,
	running []*ContainerInspection,
) error {
	released := 0
	for index, inspection := range running {
		if inspection == nil || inspection.State == nil || !inspection.State.Paused {
			continue
		}
		name := ContainerName(bundle.Containers[index].Name)
		if err := SetContainerRestartPolicy(ctx, deps.Engine, name, ServiceRestartPolicy); err != nil {
			return err
		}
		if err := SetContainerPaused(ctx, deps.Engine, name, false); err != nil {
			return err
		}
		released++
	}
	if err := deps.Home.Desktop.Run(ctx, "thaw"); err != nil {
		return err
	}
	if released > 0 {
		deps.Log(fmt.Sprintf("[vm-agent] released %d held home writers; no checkpoint hold is in force", released))
	}
	return nil
}

type TokenRefresher struct {
	deps            *VmAgentDeps
	mu              sync.Mutex
	latestBundle    *GatewayVmRuntimeBundle
	lastDesktopAuth bool
	bundleVersion   int
	lastWrittenAt   *int64
	inFlightDone    chan struct{}
	inFlightVal     *int64
	inFlightErr     error
}

func CreateTokenRefresher(deps *VmAgentDeps) *TokenRefresher {
	return &TokenRefresher{deps: deps}
}

func (r *TokenRefresher) SetBundle(bundle *GatewayVmRuntimeBundle) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if bundle != r.latestBundle {
		r.latestBundle = bundle
		r.bundleVersion++
	}
	if r.deps != nil {
		r.deps.setActiveTokenBundle(bundle)
		r.deps.setDesktopVNCAuthDesired(bundleUsesMirroredDesktopVNCAuth(r.latestBundle, r.lastDesktopAuth))
	}
}

func (r *TokenRefresher) SetDesktopAuth(enabled bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastDesktopAuth = enabled
	if r.deps != nil {
		r.deps.setDesktopVNCAuthDesired(bundleUsesMirroredDesktopVNCAuth(r.latestBundle, r.lastDesktopAuth))
	}
}

func (r *TokenRefresher) LatestBundle() *GatewayVmRuntimeBundle {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.latestBundle
}

func (r *TokenRefresher) DesktopAuthState() (*GatewayVmRuntimeBundle, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.latestBundle, r.lastDesktopAuth
}

func (r *TokenRefresher) desktopAuthStateWithGen() (*GatewayVmRuntimeBundle, bool, uint64) {
	if r == nil {
		return nil, false, 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var gen uint64
	if r.deps != nil {
		r.deps.vncAuthMu.Lock()
		gen = r.deps.vncAuthGeneration
		r.deps.vncAuthMu.Unlock()
	}
	return r.latestBundle, r.lastDesktopAuth, gen
}

func (r *TokenRefresher) LastWrittenAt() *int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lastWrittenAt == nil {
		return nil
	}
	v := *r.lastWrittenAt
	return &v
}

func (r *TokenRefresher) Refresh(ctx context.Context, bundle *GatewayVmRuntimeBundle) (*int64, error) {
	r.mu.Lock()
	if bundle != nil && bundle != r.latestBundle {
		r.latestBundle = bundle
		r.bundleVersion++
		if r.deps != nil {
			r.deps.setActiveTokenBundle(bundle)
			r.deps.setDesktopVNCAuthDesired(bundleUsesMirroredDesktopVNCAuth(r.latestBundle, r.lastDesktopAuth))
		}
	}
	if r.latestBundle == nil {
		r.mu.Unlock()
		return nil, nil
	}
	if r.inFlightDone == nil {
		done := make(chan struct{})
		r.inFlightDone = done
		r.inFlightVal = nil
		r.inFlightErr = nil
		go r.runLoop(ctx, done)
	}
	done := r.inFlightDone
	r.mu.Unlock()

	select {
	case <-done:
		r.mu.Lock()
		val := r.inFlightVal
		err := r.inFlightErr
		r.mu.Unlock()
		return val, err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (r *TokenRefresher) runLoop(ctx context.Context, done chan struct{}) {
	defer func() {
		r.mu.Lock()
		r.inFlightDone = nil
		r.mu.Unlock()
		close(done)
	}()

	for {
		r.mu.Lock()
		currentBundle := r.latestBundle
		currentVersion := r.bundleVersion
		r.mu.Unlock()
		if currentBundle == nil {
			break
		}
		superseded, err := writeTokens(ctx, r.deps, currentBundle)
		if err != nil {
			r.mu.Lock()
			r.inFlightErr = err
			r.mu.Unlock()
			return
		}
		now := r.deps.Now()
		r.mu.Lock()
		if !superseded {
			r.lastWrittenAt = &now
		}
		doneNow := r.bundleVersion == currentVersion
		if doneNow && !superseded {
			v := now
			r.inFlightVal = &v
		}
		r.mu.Unlock()
		if doneNow {
			break
		}
	}
}

func refreshTokensIfDue(
	ctx context.Context,
	deps *VmAgentDeps,
	bundle *GatewayVmRuntimeBundle,
	state VmAgentState,
	now int64,
	refresher *TokenRefresher,
) (VmAgentState, error) {
	var recorded *int64
	if refresher != nil {
		recorded = refresher.LastWrittenAt()
	}
	effective := state.TokensWrittenAt
	if effective != nil && recorded != nil {
		if *recorded > *effective {
			v := *recorded
			effective = &v
		}
	} else if recorded != nil {
		v := *recorded
		effective = &v
	}
	next := state
	next.TokensWrittenAt = effective
	if next.TokensWrittenAt != nil && now-*next.TokensWrittenAt < TokenRefreshIntervalMs {
		return next, nil
	}
	if refresher != nil {
		writtenAt, err := refresher.Refresh(ctx, bundle)
		if err != nil {
			return state, err
		}
		if writtenAt != nil {
			next.TokensWrittenAt = writtenAt
		} else {
			v := now
			next.TokensWrittenAt = &v
		}
		return next, nil
	}
	if err := WriteTokens(ctx, deps, bundle); err != nil {
		return state, err
	}
	v := now
	next.TokensWrittenAt = &v
	return next, nil
}

func convergeUnboundStandby(ctx context.Context, deps *VmAgentDeps, state VmAgentState) (VmAgentState, error) {
	if len(deps.PrefetchImages) > 0 {
		if err := ensureImages(ctx, deps, deps.PrefetchImages, deps.PrefetchImages); err != nil {
			return state, err
		}
	}
	deps.Log("[vm-agent] waiting in warm standby for gateway binding")
	return state, nil
}

func logBundleDiagnostics(deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle, signal HomeCheckpointSignal) {
	if requestedAt := outstandingCheckpointRequestedAt(signal); requestedAt != nil {
		var slug any
		if id, err := BundleUserIdentity(bundle); err == nil && id != nil {
			slug = id.BuilderSlug
		}
		deps.Log("[vm-agent] home checkpoint request observed", LogContext{
			"gatewayId":    deps.GatewayID,
			"builderSlug":  slug,
			"category":     "home-checkpoint",
			"phase":        "request-observed",
			"status":       "done",
			"requestedAt":  *requestedAt,
			"requestAgeMs": deps.Now() - *requestedAt,
		})
	}
	if bundle.Namespace == nil || *bundle.Namespace == "" {
		deps.Log(fmt.Sprintf("[vm-agent] bundle %s carries no namespace; VM logs stay unlabelled until the platform is upgraded", bundle.Version))
	}
}

type ConvergenceDecision struct {
	Kind     string
	Services []DockerContainerSpec
}

func DecideConvergence(plan BundlePlan, running []*ContainerInspection) ConvergenceDecision {
	initSpec := PlanInitSpec(plan)
	initChanged := false
	allNil := true
	for _, insp := range running {
		if insp != nil {
			allNil = false
			if RunningInitSpec(insp) != initSpec {
				initChanged = true
			}
		}
	}
	var stale []DockerContainerSpec
	for i, svc := range plan.Services {
		var insp *ContainerInspection
		if i < len(running) {
			insp = running[i]
		}
		if insp == nil || insp.State == nil || !insp.State.Running || RunningSpec(insp) != SpecVersion(svc) {
			stale = append(stale, svc)
		}
	}
	if len(stale) == 0 && !initChanged {
		return ConvergenceDecision{Kind: "steady"}
	}
	if initChanged || allNil {
		return ConvergenceDecision{Kind: "full"}
	}
	return ConvergenceDecision{Kind: "services", Services: stale}
}

func inspectUnusedScratch(ctx context.Context, deps *VmAgentDeps, vmID string) {
	if _, err := InspectInactiveScratchVolumes(ctx, InspectScratchInput{
		Engine:    deps.Engine,
		VMID:      vmID,
		StateRoot: deps.StateRoot,
		Log:       deps.Log,
	}); err != nil {
		deps.Log(fmt.Sprintf("[vm-agent] scratch inspection failed; preserving storage for retry: %s", err.Error()))
	}
}

func reclaimUnusedImages(ctx context.Context, deps *VmAgentDeps, bundleVersion string) {
	res, err := PruneUnusedImages(ctx, deps.Engine)
	if err != nil {
		deps.Log(fmt.Sprintf("[vm-agent] image reclaim after applying bundle %s failed: %s", bundleVersion, err.Error()))
		return
	}
	deps.Log(fmt.Sprintf("[vm-agent] reclaimed %d bytes from %d unused image(s) after applying bundle %s", res.SpaceReclaimed, res.ImagesDeleted, bundleVersion))
}

func scheduleOrReclaimUnusedImages(ctx context.Context, deps *VmAgentDeps, bundleVersion string) *PendingImagePrune {
	usage, err := deps.Fs.DiskUsage("/")
	if err != nil || usage.FreeBytes < ImagePruneImmediateFreeBytes {
		reclaimUnusedImages(ctx, deps, bundleVersion)
		return nil
	}
	return &PendingImagePrune{
		BundleVersion: bundleVersion,
		DueAt:         deps.Now() + ImagePruneDeferMs,
	}
}

func applyDecision(
	ctx context.Context,
	deps *VmAgentDeps,
	bundle *GatewayVmRuntimeBundle,
	plan BundlePlan,
	decision ConvergenceDecision,
	running []*ContainerInspection,
	vmID string,
) error {
	runningVersions := make([]string, len(running))
	for i, insp := range running {
		v := RunningVersion(insp)
		if v == "" {
			v = "none"
		}
		runningVersions[i] = v
	}
	action := "full apply"
	if decision.Kind != "full" {
		names := make([]string, len(decision.Services))
		for i, svc := range decision.Services {
			names[i] = svc.Name
		}
		action = "replacing " + joinComma(names)
	}
	deps.Log(fmt.Sprintf("[vm-agent] converging to bundle %s (running: %s; %s)", bundle.Version, joinComma(runningVersions), action))
	preflight := func() error {
		return preflightVolumes(ctx, deps, bundle, vmID)
	}
	if decision.Kind == "full" {
		if err := applyBundle(ctx, deps, bundle, plan, preflight, func() error {
			return ensureVolumes(ctx, deps, bundle, vmID, &plan, true)
		}); err != nil {
			return err
		}
	} else {
		if err := applyServices(ctx, deps, bundle, decision.Services, preflight, func() error {
			return ensureVolumes(ctx, deps, bundle, vmID, &plan, false)
		}); err != nil {
			return err
		}
	}
	inspectUnusedScratch(ctx, deps, vmID)
	return nil
}

func joinComma(items []string) string {
	out := ""
	for i, item := range items {
		if i > 0 {
			out += ","
		}
		out += item
	}
	return out
}

// A transient service outage can coexist with an image update on a gateway
// that already has the same managed mounts. Never start a new placement or
// let Docker create absent bind sources while the preflight is failing.
func canApplyDuringOpenShellOutage(plan BundlePlan, running []*ContainerInspection, decision ConvergenceDecision, probeErr error) bool {
	for i, svc := range plan.Services {
		if svc.Name != openShellGatewayContainer {
			continue
		}
		existing := running[i]
		if existing == nil || existing.Config == nil || svc.Config.Labels[OpenShellPolicyLabel] == "" {
			return false
		}
		for _, key := range []string{GatewayIDLabel, UserSlugLabel, NamespaceLabel, HomeRestoreLabel, OpenShellPolicyLabel} {
			if existing.Config.Labels[key] != svc.Config.Labels[key] {
				return false
			}
		}
		if !errors.Is(probeErr, errOpenShellClientMissing) {
			return true
		}
		// Missing source paths matter only if this tick would bind them.
		return decision.Kind != "full" && existing.State != nil && existing.State.Running && RunningSpec(existing) == SpecVersion(svc)
	}
	return false
}

func bundleUsesMirroredDesktopVNCAuth(bundle *GatewayVmRuntimeBundle, desktopAuth bool) bool {
	if !desktopAuth || bundle == nil || (bundle.Desktop != nil && *bundle.Desktop == "x11") {
		return false
	}
	for _, c := range bundle.Containers {
		if c.Name == "gateway" {
			return true
		}
	}
	return false
}

func ConvergeOnce(
	ctx context.Context,
	deps *VmAgentDeps,
	state VmAgentState,
	observeCheckpointCursor func(string),
	tokenRefresher *TokenRefresher,
) (VmAgentState, error) {
	if IsAgentUnbound(deps) {
		return convergeUnboundStandby(ctx, deps, state)
	}
	scheduledDue := scheduledHomeCheckpointDue(state, deps.Now())
	fetched, err := FetchRuntimeBundle(ctx, deps, scheduledDue)
	if err != nil {
		return state, err
	}
	if fetched.Kind == "not-rendered" {
		deps.Log("[vm-agent] runtime bundle not rendered yet; waiting")
		return state, nil
	}
	bundle := fetched.Bundle
	signal := fetched.HomeCheckpoint
	if tokenRefresher != nil {
		tokenRefresher.SetBundle(bundle)
	} else {
		deps.setActiveTokenBundle(bundle)
	}
	if observeCheckpointCursor != nil {
		observeCheckpointCursor(fetched.CheckpointCursor)
	}
	logBundleDiagnostics(deps, bundle, signal)
	var sudoDecisionGen uint64
	if deps.SudoModeFile != "" || deps.BuilderIdentityFile != "" {
		gen, err := prepareSudoPrivilegePreReplacement(deps, bundle)
		if err != nil {
			return state, err
		}
		sudoDecisionGen = gen
	}
	if (bundle.OpenShell != nil || bundle.OpenShellWithdrawal) && state.AppliedVersion != nil && *state.AppliedVersion == bundle.Version {
		state.AppliedVersion = nil
	}
	sample := GatewayVmOpenShellSample{
		BundleVersion: bundle.Version,
		Enabled:       bundle.OpenShell != nil,
		Available:     fetched.openShellErr == nil,
	}
	defer func() { deps.recordOpenShellConvergence(ctx, sample, bundle.OpenShellWithdrawal) }()
	identity, err := deps.instanceIdentity(ctx)
	if err != nil {
		return state, err
	}
	next, err := refreshTokensIfDue(ctx, deps, bundle, state, deps.Now(), tokenRefresher)
	if err != nil {
		return state, err
	}
	running := make([]*ContainerInspection, len(bundle.Containers))
	for i, c := range bundle.Containers {
		insp, err := InspectContainer(ctx, deps.Engine, ContainerName(c.Name))
		if err != nil {
			return state, err
		}
		running[i] = insp
	}
	held, err := keepAcknowledgedCheckpointHeld(ctx, deps, bundle, running, signal)
	if err != nil {
		return state, err
	}
	if held {
		return next, nil
	}
	if signal.RequestedAt != nil && allHomeWritersHeld(running) {
		return checkpointHomeIfDue(ctx, deps, bundle, signal, next, scheduledDue), nil
	}
	if err := releaseHomeWriterHold(ctx, deps, bundle, running); err != nil {
		return state, err
	}
	if cfg := bundle.OpenShell; cfg != nil && (cfg.Gateway != "openshell" || cfg.GatewayEndpoint != openShellLocalEndpoint) {
		return state, errors.New("OpenShell requires the local gateway and endpoint")
	}
	openShellState, err := EnsureOpenShellState(deps, bundle)
	if err != nil {
		return state, err
	}
	desktopAuth, err := hostDesktopAuth(ctx, deps, next)
	if err != nil {
		return state, err
	}
	next.HostDesktopAuth = &desktopAuth
	if tokenRefresher != nil {
		tokenRefresher.SetDesktopAuth(desktopAuth)
	}
	if deps.DesktopVNCAuthTargetDir != "" {
		if bundleUsesMirroredDesktopVNCAuth(bundle, desktopAuth) {
			deps.setDesktopVNCAuthDesired(true)
			if err := SyncDesktopVNCAuth(ctx, deps); err != nil {
				return state, err
			}
		} else {
			if err := RemoveDesktopVNCAuth(deps); err != nil {
				return state, err
			}
		}
	}
	plan, err := PlanBundle(bundle, PlanContext{
		StateRoot:   deps.StateRoot,
		InstanceID:  identity.InstanceID,
		DesktopAuth: desktopAuth,
	})
	if err != nil {
		return state, err
	}
	decision := DecideConvergence(plan, running)
	if bundle.OpenShell != nil && fetched.openShellErr != nil && !canApplyDuringOpenShellOutage(plan, running, decision, fetched.openShellErr) {
		// Only checkpoint an existing allocation with matching init state.
		if decision.Kind == "services" {
			next = checkpointHomeIfDue(ctx, deps, bundle, signal, next, scheduledDue)
		}
		return next, fetched.openShellErr
	}
	if decision.Kind != "steady" {
		err := applyDecision(ctx, deps, bundle, plan, decision, running, identity.InstanceID)
		deps.recordInitResult(bundle, err)
		if err != nil {
			return state, err
		}
	} else {
		if err := ensureVolumes(ctx, deps, bundle, identity.InstanceID, &plan, false); err != nil {
			return state, err
		}
	}
	if bundle.AllowPasswordlessSudo && (deps.SudoModeFile != "" || deps.BuilderIdentityFile != "") {
		if err := ensureSudoPrivilegeModeIfCurrent(deps, bundle, true, sudoDecisionGen); err != nil {
			return state, err
		}
	}
	// Service outages must not pin the gateway to an old image or prevent
	// checkpoints. Keep the configured backend and withhold acknowledgement
	// until both the service and any pending policy update are confirmed.
	var applyErr error
	if bundle.OpenShell != nil && fetched.openShellErr != nil {
		applyErr = fmt.Errorf("OpenShell preflight: %w", fetched.openShellErr)
	} else if openShellState != nil && openShellState.PolicyReloadNeeded {
		if err := HotReloadOpenShellPolicies(ctx, deps, bundle.OpenShell.Workspace, openShellState.PolicyFingerprint); err != nil {
			applyErr = fmt.Errorf("OpenShell policy reload: %w", err)
		}
	} else if err := WithdrawOpenShellState(ctx, deps, bundle); err != nil {
		applyErr = fmt.Errorf("OpenShell withdrawal: %w", err)
	}
	if applyErr == nil {
		sample.Ready = true
		v := bundle.Version
		next.AppliedVersion = &v
	} else {
		// Checkpoints also send image reports while the upload runs.
		deps.recordOpenShellConvergence(ctx, sample, bundle.OpenShellWithdrawal)
	}
	if decision.Kind == "steady" {
		if outstandingCheckpointRequestedAt(signal) == nil {
			SyncUserDesk(ctx, deps, bundle)
		}
		inspectUnusedScratch(ctx, deps, identity.InstanceID)
		if next.PendingImagePrune != nil && deps.Now() >= next.PendingImagePrune.DueAt {
			reclaimUnusedImages(ctx, deps, next.PendingImagePrune.BundleVersion)
			next.PendingImagePrune = nil
		}
		return checkpointHomeIfDue(ctx, deps, bundle, signal, next, scheduledDue), applyErr
	}
	next.PendingImagePrune = scheduleOrReclaimUnusedImages(ctx, deps, bundle.Version)
	SyncUserDesk(ctx, deps, bundle)
	if signal.DeferScheduled {
		now := deps.Now()
		next.HomeCheckpointCheckedAt = &now
	}
	return next, applyErr
}

func reportPreemption(ctx context.Context, deps *VmAgentDeps) error {
	resp, err := BrokerPost(ctx, deps.brokerDeps(), vmRuntimeRoute, map[string]any{"preempted": true})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return BrokerFailure(vmRuntimeRoute, resp)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	deps.Log("[vm-agent] the fleet controller has this computer's preemption notice")
	return nil
}

type WatchPreemptionOptions struct {
	Sleep       func(ctx context.Context, d time.Duration)
	Stop        func() bool
	OnPreempted func(ctx context.Context)
}

func preemptionFlush(ctx context.Context, deps *VmAgentDeps) {
	timeout := deps.PreemptionFlushTimeout
	if timeout <= 0 {
		timeout = defaultPreemptionFlushTimeout
	}
	flushCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if deps.Home.Shell != nil && deps.StateRoot != "" {
		done := make(chan error, 1)
		go func() {
			res, err := deps.Home.Shell.Run("sync", "-f", deps.StateRoot)
			if err != nil {
				done <- err
				return
			}
			if res.Code != 0 {
				done <- fmt.Errorf("sync -f %s exited %d: %s", deps.StateRoot, res.Code, lastText(strings.TrimSpace(res.Stderr), 200))
				return
			}
			done <- nil
		}()
		select {
		case err := <-done:
			if err != nil {
				deps.Log(fmt.Sprintf("[vm-agent] preemption sync failed: %s", err.Error()))
			}
		case <-flushCtx.Done():
			deps.Log("[vm-agent] preemption sync timed out")
		}
	}
	if deps.OnPreempted != nil {
		deps.OnPreempted(flushCtx)
	}
}

func WatchPreemption(ctx context.Context, deps *VmAgentDeps, opts WatchPreemptionOptions) {
	waitForChange := false
	var (
		flushOnce sync.Once
		flushWg   sync.WaitGroup
	)
	defer flushWg.Wait()
	for ctx.Err() == nil && (opts.Stop == nil || !opts.Stop()) {
		preempted, err := deps.Metadata.Preempted(ctx, waitForChange)
		if err == nil {
			if preempted {
				deps.Log("[vm-agent] ⚠ GCE announced this Spot VM's preemption; it stops in about 30 s")
				if opts.OnPreempted != nil {
					flushOnce.Do(func() {
						flushWg.Add(1)
						go func() {
							defer flushWg.Done()
							opts.OnPreempted(ctx)
						}()
					})
				}
				if repErr := reportPreemption(ctx, deps); repErr != nil {
					err = repErr
				} else {
					return
				}
			} else {
				waitForChange = true
				continue
			}
		}
		if ctx.Err() != nil || (opts.Stop != nil && opts.Stop()) {
			return
		}
		deps.Log(fmt.Sprintf("[vm-agent] preemption watch failed: %s; retrying in %dms", err.Error(), PreemptionWatchRetry.Milliseconds()))
		waitForChange = false
		opts.Sleep(ctx, PreemptionWatchRetry)
	}
}

func keepJournalForwarded(ctx context.Context, deps *VmAgentDeps) {
	agent, err := InspectContainer(ctx, deps.Engine, AgentContainer)
	if err != nil {
		deps.Log(fmt.Sprintf("[vm-agent] journal forwarding unavailable: %s", err.Error()))
		return
	}
	if agent == nil || agent.Image == "" {
		deps.Log(fmt.Sprintf("[vm-agent] journal forwarding unavailable: %s container not found", AgentContainer))
		return
	}
	if err := EnsureJournalForward(ctx, deps.Engine, PlanJournalForward(deps.GatewayID, agent.Image), deps.Log); err != nil {
		deps.Log(fmt.Sprintf("[vm-agent] journal forwarding unavailable: %s", err.Error()))
	}
}

func watchCheckpoint(ctx context.Context, deps *VmAgentDeps, cursor string) error {
	for ctx.Err() == nil {
		resp, err := BrokerPost(ctx, deps.brokerDeps(), vmRuntimeRoute, map[string]any{}, BrokerPostOptions{
			Headers: map[string]string{checkpointCursorHeader: cursor},
		})
		if err != nil {
			return err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			err := BrokerFailure("vm-runtime checkpoint watch", resp)
			resp.Body.Close()
			return err
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.Header.Get(checkpointCursorHeader) != cursor {
			return errors.New("vm-runtime checkpoint watch is unsupported")
		}
		if resp.StatusCode == http.StatusOK {
			return nil
		}
		if resp.StatusCode != http.StatusNoContent {
			return fmt.Errorf("unexpected checkpoint watch HTTP %d", resp.StatusCode)
		}
	}
	return nil
}

func waitForAgentTick(ctx context.Context, deps *VmAgentDeps, sleepFn func(context.Context, time.Duration), interval time.Duration, cursor string, wakeCh <-chan struct{}) {
	if cursor == "" && wakeCh == nil {
		sleepFn(ctx, interval)
		return
	}
	raceCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	sleepDone := make(chan struct{})
	go func() {
		defer close(sleepDone)
		sleepFn(raceCtx, interval)
	}()

	var watchDone chan struct{}
	if cursor != "" {
		watchDone = make(chan struct{})
		go func() {
			defer close(watchDone)
			err := watchCheckpoint(raceCtx, deps, cursor)
			if err != nil && raceCtx.Err() == nil {
				deps.Log(fmt.Sprintf("[vm-agent] checkpoint watch unavailable: %s", err.Error()))
				<-sleepDone
			}
		}()
	}

	select {
	case <-sleepDone:
	case <-watchDone:
	case <-wakeCh:
	}
	cancel()
	<-sleepDone
	if watchDone != nil {
		<-watchDone
	}
}

func watchTokenFreshness(
	ctx context.Context,
	deps *VmAgentDeps,
	refresher *TokenRefresher,
	sleepFn func(context.Context, time.Duration),
) {
	previousWallMs := deps.Now()
	for ctx.Err() == nil {
		sleepFn(ctx, TokenWatchInterval)
		if ctx.Err() != nil {
			return
		}
		if deps.DesktopVNCAuthTargetDir != "" {
			latest, desktopAuth, gen := refresher.desktopAuthStateWithGen()
			if latest != nil && bundleUsesMirroredDesktopVNCAuth(latest, desktopAuth) {
				if err := syncDesktopVNCAuthIfCurrent(ctx, deps, gen); err != nil {
					deps.Log(fmt.Sprintf("[vm-agent] desktop VNC auth mirror failed: %s", err.Error()))
				}
			}
		}
		now := deps.Now()
		jumpMs := now - previousWallMs
		previousWallMs = now
		writtenAt := refresher.LastWrittenAt()
		jumped := jumpMs >= TokenClockJumpMs
		expired := writtenAt != nil && now-*writtenAt >= TokenRefreshIntervalMs
		if !jumped && !expired {
			continue
		}
		refreshedAt, err := refresher.Refresh(ctx, nil)
		if err != nil {
			if ctx.Err() == nil {
				deps.Log(fmt.Sprintf("[vm-agent] token watch refresh failed: %s", err.Error()))
			}
			continue
		}
		if refreshedAt != nil {
			if jumped {
				deps.Log(fmt.Sprintf("[vm-agent] refreshed projected tokens after %dms wall-clock jump", jumpMs))
			} else {
				deps.Log(fmt.Sprintf("[vm-agent] refreshed projected tokens on %dms schedule", TokenRefreshIntervalMs))
			}
		}
	}
}

func prefetchStandbyImages(ctx context.Context, deps *VmAgentDeps, images []string) bool {
	if len(images) == 0 {
		return false
	}
	if err := ensureImages(ctx, deps, images, slices.Concat(deps.PrefetchImages, images)); err != nil {
		deps.Log(fmt.Sprintf("[vm-agent] warm standby image prefetch failed: %s", err.Error()))
		return false
	}
	return true
}

func pollWarmStandbyBinding(ctx context.Context, deps *VmAgentDeps) *VmAgentDeps {
	if deps.WaitForBinding == nil {
		return nil
	}
	binding, err := deps.WaitForBinding(ctx)
	if err != nil {
		deps.Log(fmt.Sprintf("[vm-agent] warm standby binding poll failed: %s", err.Error()))
		return nil
	}
	if binding == nil {
		return nil
	}
	if binding.GatewayImage != "" {
		prefetchStandbyImages(ctx, deps, []string{binding.GatewayImage})
	}
	if trimEmpty(binding.GatewayID) || trimEmpty(binding.APIUrl) {
		return nil
	}
	bound := &VmAgentDeps{
		CheckOpenShell:             deps.CheckOpenShell,
		GatewayID:                  trimSpaces(binding.GatewayID),
		APIUrl:                     trimSpaces(binding.APIUrl),
		StateRoot:                  deps.StateRoot,
		Engine:                     deps.Engine,
		HoldOpenClaw:               deps.HoldOpenClaw,
		Metadata:                   deps.Metadata,
		HTTPClient:                 deps.HTTPClient,
		RegistryCredentials:        deps.RegistryCredentials,
		Fs:                         deps.Fs,
		Home:                       deps.Home,
		Now:                        deps.Now,
		Log:                        deps.Log,
		LogError:                   deps.LogError,
		PrefetchImages:             deps.PrefetchImages,
		WaitForBinding:             deps.WaitForBinding,
		ControlURL:                 deps.ControlURL,
		ControlSecretFile:          deps.ControlSecretFile,
		SecretManagerBase:          deps.SecretManagerBase,
		BrokerTimeout:              deps.BrokerTimeout,
		TransferTimeout:            deps.TransferTimeout,
		SnapshotTimeout:            deps.SnapshotTimeout,
		CheckpointImageReportEvery: deps.CheckpointImageReportEvery,
		PreemptionFlushTimeout:     deps.PreemptionFlushTimeout,
		SudoModeFile:               deps.SudoModeFile,
		BuilderIdentityFile:        deps.BuilderIdentityFile,
		DesktopVNCAuthTargetDir:    deps.DesktopVNCAuthTargetDir,
		OnPreempted:                deps.OnPreempted,
	}
	bound.Log(fmt.Sprintf("[vm-agent] warm standby bound to gateway %s", bound.GatewayID))
	return bound
}

func trimSpaces(s string) string {
	start := 0
	for start < len(s) && (s[start] == ' ' || s[start] == '\t' || s[start] == '\r' || s[start] == '\n') {
		start++
	}
	end := len(s)
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t' || s[end-1] == '\r' || s[end-1] == '\n') {
		end--
	}
	return s[start:end]
}

func waitForWarmStandbyBinding(ctx context.Context, deps *VmAgentDeps, opts RunAgentOptions) *VmAgentDeps {
	prefetched := false
	for ctx.Err() == nil && (opts.Stop == nil || !opts.Stop()) && IsAgentUnbound(deps) {
		if !prefetched && len(deps.PrefetchImages) > 0 {
			prefetched = prefetchStandbyImages(ctx, deps, deps.PrefetchImages)
		}
		if deps.WaitForBinding != nil {
			if bound := pollWarmStandbyBinding(ctx, deps); bound != nil {
				return bound
			}
			d := opts.Interval
			if d > 250*time.Millisecond {
				d = 250 * time.Millisecond
			}
			opts.Sleep(ctx, d)
			continue
		}
		opts.Sleep(ctx, opts.Interval)
	}
	if IsAgentUnbound(deps) {
		return nil
	}
	return deps
}

type RunAgentOptions struct {
	Interval        time.Duration
	Sleep           func(ctx context.Context, d time.Duration)
	Stop            func() bool
	TokenWatchSleep func(ctx context.Context, d time.Duration)
}

func defaultContextSleep(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func RunVmGatewayAgent(ctx context.Context, deps *VmAgentDeps, opts RunAgentOptions) {
	if opts.Sleep == nil {
		opts.Sleep = defaultContextSleep
	}
	tokenWatchSleep := opts.TokenWatchSleep
	if tokenWatchSleep == nil {
		tokenWatchSleep = defaultContextSleep
	}

	activeDeps := deps
	if IsAgentUnbound(deps) {
		activeDeps = waitForWarmStandbyBinding(ctx, deps, opts)
	}
	if activeDeps == nil {
		return
	}

	preemptWake := make(chan struct{}, 1)
	preemptCtx, cancelPreempt := context.WithCancel(ctx)
	var preemptWg sync.WaitGroup
	preemptWg.Add(1)
	go func() {
		defer preemptWg.Done()
		WatchPreemption(preemptCtx, activeDeps, WatchPreemptionOptions{
			Sleep: opts.Sleep,
			Stop:  opts.Stop,
			OnPreempted: func(flushCtx context.Context) {
				select {
				case preemptWake <- struct{}{}:
				default:
				}
				preemptionFlush(flushCtx, activeDeps)
			},
		})
	}()

	refresher := CreateTokenRefresher(activeDeps)
	tokenWatchCtx, cancelTokenWatch := context.WithCancel(ctx)
	var tokenWatchWg sync.WaitGroup
	tokenWatchWg.Add(1)
	go func() {
		defer tokenWatchWg.Done()
		watchTokenFreshness(tokenWatchCtx, activeDeps, refresher, tokenWatchSleep)
	}()

	state := InitialAgentState()
	for ctx.Err() == nil && (opts.Stop == nil || !opts.Stop()) {
		var checkpointCursor string
		keepJournalForwarded(ctx, activeDeps)
		nextState, err := ConvergeOnce(ctx, activeDeps, state, func(cursor string) {
			checkpointCursor = cursor
		}, refresher)
		// ConvergeOnce preserves completed maintenance even when an
		// OpenShell update remains unacknowledged.
		state = nextState
		if err != nil {
			activeDeps.Log("[vm-agent] converge failed: " + err.Error())
		}
		waitForAgentTick(ctx, activeDeps, opts.Sleep, opts.Interval, checkpointCursor, preemptWake)
	}

	cancelTokenWatch()
	tokenWatchWg.Wait()
	cancelPreempt()
	preemptWg.Wait()
}

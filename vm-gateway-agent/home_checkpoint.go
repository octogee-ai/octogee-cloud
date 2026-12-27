package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	HomeVolumeName                  = "data"
	HomeCheckpointInterval          = 30 * time.Minute
	HomeToolchainCache              = ".octogee/toolchains/npm-cache"
	SourceDoctorDiagnosticsHomePath = ".octogee-source-doctor-diagnostics"
	CarriedAgentDiagnosticsHomePath = ".octogee-carried-agent-diagnostics"
	HomeCheckpointMarker            = "home-checkpoint.marker"
	HomeRestorePending              = "home-restore.pending"
	HomeRestoreGate                 = "home-restore.gate"
	HomeRestoreTempPrefix           = "octogee-home-restore-"
	HomeReplaceStagingPrefix        = ".octogee-restore-"
	homeTransferTimeout             = 10 * time.Minute
)

var (
	HomeMetadataAuthorization = []string{".ssh/authorized_keys", ".ssh/authorized_keys.metadata"}
	DesktopHomePaths          = []string{".config/octogee-chromium", ".config/hypr", ".config/omarchy", ".config/octogee", "Documents"}
	HomeDesktopToolPaths      = []string{".local/share/mise", ".cache/mise", ".npm"}
	HomeDesktopRuntimePaths   = []string{
		".local/share/mise",
		".cache/mise",
		".npm",
		".config/octogee-chromium/Default/Cache",
		".config/octogee-chromium/SingletonLock",
		".config/octogee-chromium/SingletonCookie",
		".config/octogee-chromium/SingletonSocket",
		".config/octogee-chromium/DevToolsActivePort",
	}
)

type HomeCheckpointDeps struct {
	BrokerClientDeps
	StateRoot       string
	Shell           HomeShell
	Fs              HomeFs
	Now             func() int64
	Log             LogFn
	LogError        LogFn
	Desktop         DesktopControl
	Snapshot        func(ctx context.Context, work func() error) error
	CaptureSnapshot func(ctx context.Context) error
	DiscardSnapshot func(ctx context.Context) error
	TransferTimeout time.Duration
}

type HomeScope struct {
	Slug                    string
	DataDir                 string
	Marker                  string
	DesktopDir              string
	RestorePending          string
	RestoreGate             string
	RestoreCheckpoint       *GatewayVmHomeCheckpoint
	HostToolInventory       bool
	DesktopToolsRebuildable bool
}

type HomeCheckpointResult struct {
	Status string
	Name   string
	Size   int64
	Pruned *int
}

type HomeRestoreResult struct {
	Status string
	Name   string
	Size   int64
}

func cloneContext(src LogContext) LogContext {
	out := make(LogContext, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func homePhaseTimer(deps *HomeCheckpointDeps, base LogContext) func(phase string, work func() error, extra ...LogContext) error {
	return func(phase string, work func() error, extra ...LogContext) error {
		event := cloneContext(base)
		for _, f := range extra {
			for k, v := range f {
				event[k] = v
			}
		}
		event["phase"] = phase
		startedAt := deps.Now()
		runningEvent := cloneContext(event)
		runningEvent["status"] = "running"
		cat, _ := base["category"].(string)
		deps.Log(fmt.Sprintf("[vm-agent] %s %s running", cat, phase), runningEvent)
		err := work()
		durationMs := deps.Now() - startedAt
		if durationMs < 0 {
			durationMs = 0
		}
		doneEvent := cloneContext(event)
		doneEvent["durationMs"] = durationMs
		if err != nil {
			doneEvent["status"] = "failed"
			deps.LogError(fmt.Sprintf("[vm-agent] %s %s failed", cat, phase), doneEvent)
		} else {
			doneEvent["status"] = "done"
			deps.Log(fmt.Sprintf("[vm-agent] %s %s done", cat, phase), doneEvent)
		}
		return err
	}
}

func GetHomeScope(stateRoot string, bundle *GatewayVmRuntimeBundle) (*HomeScope, error) {
	var volume *GatewayVmRuntimeVolume
	for i := range bundle.Volumes {
		if bundle.Volumes[i].Name == HomeVolumeName && bundle.Volumes[i].Kind == "emptyDir" {
			volume = &bundle.Volumes[i]
			break
		}
	}
	identity, err := BundleUserIdentity(bundle)
	if err != nil {
		return nil, err
	}
	if volume == nil || identity == nil || identity.BuilderSlug == "" {
		return nil, nil
	}
	dataDir, err := VolumeHostPath(stateRoot, *volume)
	if err != nil {
		return nil, err
	}
	hostTools := bundle.Desktop == nil || *bundle.Desktop != "x11"
	return &HomeScope{
		Slug:              identity.BuilderSlug,
		DataDir:           dataDir,
		Marker:            stateRoot + "/" + HomeCheckpointMarker,
		DesktopDir:        stateRoot + "/desktop-home",
		RestorePending:    stateRoot + "/" + HomeRestorePending,
		RestoreGate:       stateRoot + "/" + HomeRestoreGate,
		HostToolInventory: hostTools,
		RestoreCheckpoint: bundle.HomeRestoreCheckpoint,
	}, nil
}

var (
	fastCompressOnce sync.Once
	fastCompressCmd  string
)

func fastCompressProgram() string {
	fastCompressOnce.Do(func() {
		if _, err := exec.LookPath("pigz"); err == nil {
			fastCompressCmd = "pigz -1"
		} else {
			fastCompressCmd = "gzip -1"
		}
	})
	return fastCompressCmd
}

func TarCreateArgs(archive string, scope HomeScope, fast bool) []string {
	compress := "--gzip"
	if fast {
		compress = "--use-compress-program=" + fastCompressProgram()
	}
	args := []string{
		"--create",
		compress,
		"--numeric-owner",
		"--file=" + archive,
		"--anchored",
	}
	for _, p := range HomeDesktopRuntimePaths {
		if p != ".local/share/mise" || scope.DesktopToolsRebuildable {
			args = append(args, "--exclude=desktop-home/"+p)
		}
	}
	args = append(args,
		"--exclude=data/"+HomeToolchainCache,
		"--exclude=data/"+SourceDoctorDiagnosticsHomePath,
		"--exclude=data/"+CarriedAgentDiagnosticsHomePath,
	)
	for _, p := range HomeMetadataAuthorization {
		args = append(args, "--exclude=desktop-home/"+p)
	}
	args = append(args,
		"-C", scope.DataDir+"/..", "data",
		"-C", scope.DesktopDir+"/..", "desktop-home",
	)
	return args
}

func TarExtractArgs(archive, dataDir string) []string {
	args := []string{
		"--extract", "--gzip", "--numeric-owner", "--same-owner", "--same-permissions", "--anchored",
	}
	for _, p := range HomeDesktopToolPaths {
		if p != ".local/share/mise" {
			args = append(args, "--exclude=desktop-home/"+p)
		}
	}
	args = append(args,
		"--exclude=data/"+SourceDoctorDiagnosticsHomePath,
		"--exclude=data/"+CarriedAgentDiagnosticsHomePath,
		"--file="+archive,
		"--directory="+dataDir,
	)
	return args
}

func FindDirtyArgs(dataDir, marker string, toolchainCache, desktopToolsRebuildable bool) []string {
	var excluded []string
	if toolchainCache {
		excluded = []string{
			dataDir + "/" + HomeToolchainCache,
			dataDir + "/" + SourceDoctorDiagnosticsHomePath,
			dataDir + "/" + CarriedAgentDiagnosticsHomePath,
		}
	} else {
		for _, p := range HomeDesktopRuntimePaths {
			if p != ".local/share/mise" || desktopToolsRebuildable {
				excluded = append(excluded, dataDir+"/"+p)
			}
		}
		for _, p := range HomeMetadataAuthorization {
			excluded = append(excluded, dataDir+"/"+p)
		}
	}
	args := []string{dataDir, "("}
	for i, p := range excluded {
		if i > 0 {
			args = append(args, "-o")
		}
		args = append(args, "-path", p)
	}
	args = append(args, ")", "-prune", "-o", "-newer", marker, "-print", "-quit")
	return args
}

func runShellChecked(deps *HomeCheckpointDeps, command string, args []string) (string, error) {
	res, err := deps.Shell.Run(command, args...)
	if err != nil {
		return "", err
	}
	if res.Code != 0 {
		firstArg := ""
		if len(args) > 0 {
			firstArg = args[0]
		}
		stderr := lastText(strings.TrimSpace(res.Stderr), 300)
		return "", fmt.Errorf("%s %s exited %d: %s", command, firstArg, res.Code, stderr)
	}
	return res.Stdout, nil
}

func HomeIsDirty(deps *HomeCheckpointDeps, scope HomeScope) (bool, error) {
	markerExists, err := deps.Fs.Exists(scope.Marker)
	if err != nil {
		return false, err
	}
	if !markerExists {
		return true, nil
	}
	changed, err := runShellChecked(deps, "find", FindDirtyArgs(scope.DataDir, scope.Marker, true, false))
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(changed) != "" {
		return true, nil
	}
	desktopExists, err := deps.Fs.Exists(scope.DesktopDir)
	if err != nil {
		return false, err
	}
	if desktopExists {
		dChanged, err := runShellChecked(deps, "find", FindDirtyArgs(scope.DesktopDir, scope.Marker, false, scope.DesktopToolsRebuildable))
		if err != nil {
			return false, err
		}
		if strings.TrimSpace(dChanged) != "" {
			return true, nil
		}
	}
	return false, nil
}

func sidecarPost[T any](ctx context.Context, deps *HomeCheckpointDeps, path string, body map[string]any, label string) (T, error) {
	var out T
	resp, err := BrokerPost(ctx, deps.BrokerClientDeps, "computer-home/"+path, body, BrokerPostOptions{Capability: BrokerCapabilitySidecar})
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return out, BrokerFailure(label, resp)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, err
	}
	return out, nil
}

func pruneCheckpoints(ctx context.Context, deps *HomeCheckpointDeps, slug string) *int {
	pruned, err := sidecarPost[FleetBrokerVmHomePruneResult](ctx, deps, "prune", map[string]any{"slug": slug}, "vm-home prune")
	if err != nil {
		deps.Log(fmt.Sprintf("[vm-agent] home checkpoint prune failed: %s", err.Error()))
		return nil
	}
	v := pruned.Deleted
	return &v
}

func writeHomeArchive(deps *HomeCheckpointDeps, archive string, scope HomeScope, fast bool) (int64, string, error) {
	write := func(fastCompression bool) (int64, string, error) {
		if streamer, ok := deps.Shell.(HomeArchiveStreamer); ok {
			size, digest, err := streamer.StreamCommandToFileAndHash("tar", TarCreateArgs("-", scope, fastCompression), archive)
			if err != nil {
				return 0, "", err
			}
			if size <= 0 {
				return 0, "", errors.New("home checkpoint archive is empty")
			}
			return size, digest, nil
		}
		if _, err := runShellChecked(deps, "tar", TarCreateArgs(archive, scope, fastCompression)); err != nil {
			return 0, "", err
		}
		size, err := deps.Fs.FileSize(archive)
		if err != nil {
			return 0, "", err
		}
		if size <= 0 {
			return 0, "", errors.New("home checkpoint archive is empty")
		}
		return size, "", nil
	}
	if fast {
		size, digest, err := write(true)
		if err == nil && size <= VMHomeCheckpointMaxBytes {
			return size, digest, nil
		}
		if err != nil && !strings.Contains(err.Error(), "No space left on device") {
			return 0, "", err
		}
		_ = deps.Fs.Rm(archive)
		deps.Log("[vm-agent] retrying home checkpoint with standard compression to fit available space")
	}
	size, digest, err := write(false)
	if err != nil {
		return 0, "", err
	}
	if size > VMHomeCheckpointMaxBytes {
		return 0, "", fmt.Errorf("home checkpoint archive is %d bytes, over the %d byte cap", size, VMHomeCheckpointMaxBytes)
	}
	return size, digest, nil
}

func recordDesktopTools(
	ctx context.Context,
	deps *HomeCheckpointDeps,
	scope HomeScope,
	timePhase func(string, func() error, ...LogContext) error,
	phase string,
) bool {
	if !scope.HostToolInventory || deps.Desktop.Tools == nil {
		return false
	}
	var rebuildable bool
	err := timePhase(phase, func() error {
		status, err := deps.Desktop.Tools(ctx)
		if err != nil {
			return err
		}
		if status != nil {
			rebuildable = status.Rebuildable
		}
		return nil
	})
	if err != nil {
		deps.Log(fmt.Sprintf("optional native tool inventory unavailable (%T); retaining tool storage", err))
		return false
	}
	return rebuildable
}

func createAndUploadCheckpoint(
	ctx context.Context,
	deps *HomeCheckpointDeps,
	scope HomeScope,
	requestedAt *int64,
	archive string,
	startedAt int64,
	timePhase func(string, func() error, ...LogContext) error,
) (HomeCheckpointResult, error) {
	if err := deps.DiscardSnapshot(ctx); err != nil {
		return HomeCheckpointResult{}, err
	}
	desktopToolsRebuildable := scope.DesktopToolsRebuildable
	if err := timePhase("snapshot", func() error {
		return deps.Snapshot(ctx, func() error {
			desktopToolsRebuildable = recordDesktopTools(ctx, deps, scope, timePhase, "inventory-in-snapshot")
			return deps.CaptureSnapshot(ctx)
		})
	}); err != nil {
		return HomeCheckpointResult{}, err
	}
	snapshotRoot := deps.StateRoot + "/.home-checkpoint/snapshot"
	capturedScope := scope
	capturedScope.DesktopToolsRebuildable = desktopToolsRebuildable
	capturedScope.DataDir = snapshotRoot + "/volumes/data"
	capturedScope.DesktopDir = snapshotRoot + "/desktop-home"

	desktopOK, err := deps.Fs.Exists(capturedScope.DesktopDir)
	if err != nil {
		return HomeCheckpointResult{}, err
	}
	if !desktopOK {
		return HomeCheckpointResult{}, errors.New("home snapshot has no complete desktop home")
	}

	var (
		size   int64
		digest string
	)
	if err := timePhase("archive", func() error {
		var err error
		size, digest, err = writeHomeArchive(deps, archive, capturedScope, requestedAt != nil)
		return err
	}); err != nil {
		return HomeCheckpointResult{}, err
	}

	if err := timePhase("hash", func() error {
		if digest != "" {
			return nil
		}
		var err error
		digest, err = deps.Fs.SHA256(archive)
		return err
	}); err != nil {
		return HomeCheckpointResult{}, err
	}

	signed, err := sidecarPost[FleetBrokerVmHomeCheckpointURL](ctx, deps, "checkpoint-url", map[string]any{
		"slug": scope.Slug,
		"size": size,
	}, "vm-home checkpoint-url")
	if err != nil {
		return HomeCheckpointResult{}, err
	}
	if !VMHomeCheckpointNameRe.MatchString(signed.Name) {
		return HomeCheckpointResult{}, fmt.Errorf("vm-home checkpoint-url returned an invalid name %s", signed.Name)
	}

	checkpointMeta := LogContext{"checkpointName": signed.Name, "sizeBytes": size}
	transferTimeout := deps.TransferTimeout
	if transferTimeout <= 0 {
		transferTimeout = homeTransferTimeout
	}
	if err := timePhase("upload", func() error {
		bodyReader, bodyLen, err := deps.Fs.UploadBody(archive)
		if err != nil {
			return err
		}
		reqCtx, cancel := context.WithTimeout(ctx, transferTimeout)
		defer cancel()
		method := signed.Upload.Method
		if method == "" {
			method = http.MethodPut
		}
		req, err := http.NewRequestWithContext(reqCtx, method, signed.Upload.URL, bodyReader)
		if err != nil {
			_ = bodyReader.Close()
			return err
		}
		if bodyLen >= 0 {
			req.ContentLength = bodyLen
		}
		req.Header.Set("content-type", VMHomeCheckpointContentType)
		for k, v := range signed.Upload.RequiredHeaders {
			req.Header.Set(k, v)
		}
		resp, err := deps.HTTPClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return BrokerFailure("vm-home upload", resp)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}, checkpointMeta); err != nil {
		return HomeCheckpointResult{}, err
	}

	var committed FleetBrokerVmHomeCheckpointCommit
	if err := timePhase("commit", func() error {
		var reqAtAny any
		if requestedAt != nil {
			reqAtAny = *requestedAt
		}
		var err error
		committed, err = sidecarPost[FleetBrokerVmHomeCheckpointCommit](ctx, deps, "commit", map[string]any{
			"slug":           scope.Slug,
			"name":           signed.Name,
			"size":           size,
			"sha256":         digest,
			"requestedAt":    reqAtAny,
			"coverage":       "builder-home-v2",
			"writerProtocol": 2,
		}, "vm-home commit")
		return err
	}, checkpointMeta); err != nil {
		return HomeCheckpointResult{}, err
	}

	if err := deps.Fs.Touch(scope.Marker, startedAt); err != nil {
		return HomeCheckpointResult{}, err
	}
	pruned := pruneCheckpoints(ctx, deps, scope.Slug)
	return HomeCheckpointResult{
		Status: "uploaded",
		Name:   committed.Name,
		Size:   size,
		Pruned: pruned,
	}, nil
}

func CheckpointHome(ctx context.Context, deps *HomeCheckpointDeps, scope HomeScope, force bool, requestedAt *int64) (HomeCheckpointResult, error) {
	contextFields := LogContext{
		"gatewayId":   deps.GatewayID,
		"builderSlug": scope.Slug,
		"category":    "home-checkpoint",
	}
	if requestedAt != nil {
		contextFields["requestedAt"] = *requestedAt
	}
	timePhase := homePhaseTimer(deps, contextFields)
	if !force {
		scope.DesktopToolsRebuildable = recordDesktopTools(ctx, deps, scope, timePhase, "inventory-before-snapshot")
		dirty, err := HomeIsDirty(deps, scope)
		if err != nil {
			return HomeCheckpointResult{}, err
		}
		if !dirty {
			skipFields := cloneContext(contextFields)
			skipFields["phase"] = "check-home"
			skipFields["status"] = "skipped"
			skipFields["reason"] = "home-unchanged"
			deps.Log("[vm-agent] home checkpoint skipped: home unchanged", skipFields)
			return HomeCheckpointResult{Status: "clean"}, nil
		}
	}

	startedAt := deps.Now()
	tempDir, err := deps.Fs.Mkdtemp("octogee-home-checkpoint-")
	if err != nil {
		return HomeCheckpointResult{}, err
	}
	result, cpErr := createAndUploadCheckpoint(ctx, deps, scope, requestedAt, tempDir+"/home.tar.gz", startedAt, timePhase)
	discardErr := deps.DiscardSnapshot(ctx)
	rmErr := deps.Fs.Rm(tempDir)

	var cleanupErrs []error
	if discardErr != nil {
		cleanupErrs = append(cleanupErrs, discardErr)
	}
	if rmErr != nil {
		cleanupErrs = append(cleanupErrs, rmErr)
	}
	if len(cleanupErrs) > 0 {
		var all []error
		if cpErr != nil {
			all = append(all, cpErr)
		}
		all = append(all, cleanupErrs...)
		msgs := make([]string, len(all))
		for i, e := range all {
			msgs[i] = e.Error()
		}
		return HomeCheckpointResult{}, fmt.Errorf("home checkpoint failed: %s: %w", strings.Join(msgs, "; "), errors.Join(all...))
	}
	if cpErr != nil {
		return HomeCheckpointResult{}, cpErr
	}
	return result, nil
}

func validateHomeDownload(current FleetBrokerVmHomeDownload) error {
	if !VMHomeCheckpointNameRe.MatchString(current.Name) ||
		!sha256HexRe.MatchString(current.SHA256) ||
		current.Size <= 0 ||
		current.Size > VMHomeCheckpointMaxBytes {
		return errors.New("vm-home download-url returned an invalid checkpoint record")
	}
	return nil
}

func fetchHomeRestoreDownload(ctx context.Context, deps *HomeCheckpointDeps, scope HomeScope, pending bool) (*FleetBrokerVmHomeDownload, error) {
	expected := scope.RestoreCheckpoint
	resp, err := BrokerPost(ctx, deps.BrokerClientDeps, "computer-home/download-url", map[string]any{"slug": scope.Slug}, BrokerPostOptions{Capability: BrokerCapabilitySidecar})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, resp.Body)
		if pending || expected != nil {
			return nil, errors.New("required home checkpoint is unavailable")
		}
		return nil, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, BrokerFailure("vm-home download-url", resp)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var current FleetBrokerVmHomeDownload
	if err := json.Unmarshal(raw, &current); err != nil {
		return nil, err
	}
	if err := validateHomeDownload(current); err != nil {
		return nil, err
	}
	if expected != nil {
		var genPtr *string
		if current.Generation != "" {
			g := current.Generation
			genPtr = &g
		}
		var covPtr *string
		if current.Coverage != "" {
			c := current.Coverage
			covPtr = &c
		}
		var wpPtr *int
		if current.WriterProtocol != 0 {
			w := current.WriterProtocol
			wpPtr = &w
		}
		actual := &GatewayVmHomeCheckpoint{
			Generation:     genPtr,
			Coverage:       covPtr,
			WriterProtocol: wpPtr,
			Name:           current.Name,
			Size:           current.Size,
			SHA256:         current.SHA256,
			InstanceID:     current.InstanceID,
			CompletedAt:    current.CompletedAt,
		}
		if !SameHomeCheckpoint(expected, actual) {
			return nil, errors.New("vm-home download does not match the required checkpoint")
		}
	}
	return &current, nil
}

func homeRestoreInstalled(deps *HomeCheckpointDeps, scope HomeScope, receipt string, pending bool) (bool, error) {
	if pending {
		return false, nil
	}
	if receipt != "" {
		ok, err := deps.Fs.Exists(receipt)
		if err != nil || !ok {
			return false, err
		}
	}
	entries, err := deps.Fs.ListDir(scope.DataDir)
	if err != nil {
		return false, err
	}
	return len(entries) > 0, nil
}

func installHomeRestore(ctx context.Context, deps *HomeCheckpointDeps, scope HomeScope, current FleetBrokerVmHomeDownload, staged, receipt string) error {
	dataOK, err := deps.Fs.Exists(staged + "/data")
	if err != nil {
		return err
	}
	if !dataOK {
		return errors.New("home checkpoint has no gateway data directory")
	}
	if current.Coverage == "builder-home-v2" {
		desktopOK, err := deps.Fs.Exists(staged + "/desktop-home")
		if err != nil {
			return err
		}
		if !desktopOK {
			return errors.New("home checkpoint has no full desktop home")
		}
	}
	stopAction := "stop"
	if current.Coverage == "builder-home-v2" {
		stopAction = "stop-home"
	}
	if err := deps.Desktop.Run(ctx, stopAction); err != nil {
		return err
	}
	if err := deps.Fs.Touch(scope.RestorePending, deps.Now()); err != nil {
		return err
	}
	if err := deps.Fs.ReplaceDirectory(staged+"/data", scope.DataDir); err != nil {
		return err
	}
	if current.Coverage == "builder-home-v2" {
		if err := deps.Fs.RetainToolStorage(staged+"/desktop-home/.local/share/mise", staged+"/desktop-home/.config/octogee/mise-retained"); err != nil {
			return err
		}
		preserved := make([]string, 0, len(HomeMetadataAuthorization)+len(HomeDesktopToolPaths))
		preserved = append(preserved, HomeMetadataAuthorization...)
		preserved = append(preserved, HomeDesktopToolPaths...)
		if err := deps.Fs.ReplaceDirectoryContents(staged+"/desktop-home", scope.DesktopDir, preserved, HomeMetadataAuthorization); err != nil {
			return err
		}
	} else {
		for _, p := range DesktopHomePaths {
			src := staged + "/desktop-home/" + p
			ok, err := deps.Fs.Exists(src)
			if err != nil {
				return err
			}
			if ok {
				if err := deps.Fs.ReplaceDirectory(src, scope.DesktopDir+"/"+p); err != nil {
					return err
				}
			}
		}
	}
	if err := deps.Desktop.Run(ctx, "reconcile-tools"); err != nil {
		deps.Log(fmt.Sprintf("optional restored native tools could not be rebuilt (%T); preserving declarations for retry", err))
	}
	if _, err := runShellChecked(deps, "sync", []string{"-f", deps.StateRoot}); err != nil {
		return err
	}
	if err := deps.Fs.Touch(scope.Marker, deps.Now()); err != nil {
		return err
	}
	if receipt != "" {
		if err := deps.Fs.Touch(receipt, deps.Now()); err != nil {
			return err
		}
	}
	return deps.Fs.Rm(scope.RestorePending)
}

func AdmitHome(ctx context.Context, deps *HomeCheckpointDeps, scope HomeScope) error {
	gated, err := deps.Fs.Exists(scope.RestoreGate)
	if err != nil {
		return err
	}
	if !gated {
		return deps.Desktop.Run(ctx, "start")
	}
	timePhase := homePhaseTimer(deps, LogContext{
		"gatewayId":   deps.GatewayID,
		"builderSlug": scope.Slug,
		"category":    "home-restore",
	})
	return timePhase("admit", func() error {
		if err := deps.Fs.Rm(scope.RestoreGate); err != nil {
			return err
		}
		if _, err := runShellChecked(deps, "sync", []string{"-f", deps.StateRoot}); err != nil {
			return err
		}
		return deps.Desktop.Run(ctx, "start")
	})
}

func replaceStagingParents(scope HomeScope) []string {
	seen := make(map[string]bool)
	var parents []string
	add := func(p string) {
		if !seen[p] {
			seen[p] = true
			parents = append(parents, p)
		}
	}
	add(filepath.Dir(scope.DataDir))
	add(scope.DesktopDir)
	for _, list := range [][]string{HomeMetadataAuthorization, HomeDesktopToolPaths, DesktopHomePaths} {
		for _, p := range list {
			parts := strings.Split(p, "/")
			for idx := 1; idx < len(parts); idx++ {
				add(scope.DesktopDir + "/" + strings.Join(parts[:idx], "/"))
			}
		}
	}
	return parents
}

func sweepInterruptedRestore(deps *HomeCheckpointDeps, scope HomeScope, contextFields LogContext) error {
	var leftovers []string
	tmp := deps.StateRoot + "/tmp"
	tmpEntries, err := deps.Fs.ListDir(tmp)
	if err != nil {
		return err
	}
	for _, entry := range tmpEntries {
		if strings.HasPrefix(entry, HomeRestoreTempPrefix) {
			leftovers = append(leftovers, tmp+"/"+entry)
		}
	}
	for _, parent := range replaceStagingParents(scope) {
		entries, err := deps.Fs.ListDir(parent)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry, HomeReplaceStagingPrefix) {
				leftovers = append(leftovers, parent+"/"+entry)
			}
		}
	}
	if len(leftovers) == 0 {
		return nil
	}
	for _, p := range leftovers {
		if err := deps.Fs.Rm(p); err != nil {
			return err
		}
	}
	fields := cloneContext(contextFields)
	fields["phase"] = "sweep"
	fields["status"] = "done"
	fields["sweptPaths"] = len(leftovers)
	deps.Log(fmt.Sprintf("[vm-agent] home restore swept %d staging path(s) an interrupted restore left on the home disk", len(leftovers)), fields)
	return nil
}

func assertRestoreSpace(deps *HomeCheckpointDeps, current FleetBrokerVmHomeDownload, contextFields LogContext) error {
	requiredBytes := 2 * current.Size
	freeBytes, err := deps.Fs.FreeBytes(deps.StateRoot)
	if err != nil {
		return err
	}
	if freeBytes >= requiredBytes {
		return nil
	}
	message := fmt.Sprintf("home checkpoint %s needs %d bytes free on %s, has %d", current.Name, requiredBytes, deps.StateRoot, freeBytes)
	fields := cloneContext(contextFields)
	fields["phase"] = "check-space"
	fields["status"] = "failed"
	fields["reason"] = "insufficient-space"
	fields["checkpointName"] = current.Name
	fields["freeBytes"] = freeBytes
	fields["requiredBytes"] = requiredBytes
	deps.LogError("[vm-agent] home restore check-space failed: "+message, fields)
	return errors.New(message)
}

func RestoreHome(ctx context.Context, deps *HomeCheckpointDeps, scope HomeScope) (HomeRestoreResult, error) {
	expected := scope.RestoreCheckpoint
	if expected != nil && !IsDisposableHomeCheckpoint(expected) {
		return HomeRestoreResult{}, errors.New("required home checkpoint is invalid")
	}
	receipt := ""
	if expected != nil {
		gen := ""
		if expected.Generation != nil {
			gen = *expected.Generation
		}
		receipt = fmt.Sprintf("%s/home-restored-%s-%s-%s.marker", deps.StateRoot, expected.Name, gen, expected.SHA256)
	}
	contextFields := LogContext{
		"gatewayId":   deps.GatewayID,
		"builderSlug": scope.Slug,
		"category":    "home-restore",
	}
	gated, err := deps.Fs.Exists(scope.RestoreGate)
	if err != nil {
		return HomeRestoreResult{}, err
	}
	if gated {
		if err := sweepInterruptedRestore(deps, scope, contextFields); err != nil {
			return HomeRestoreResult{}, err
		}
	}
	pending, err := deps.Fs.Exists(scope.RestorePending)
	if err != nil {
		return HomeRestoreResult{}, err
	}
	installed, err := homeRestoreInstalled(deps, scope, receipt, pending)
	if err != nil {
		return HomeRestoreResult{}, err
	}
	if installed {
		fields := cloneContext(contextFields)
		fields["phase"] = "select-checkpoint"
		fields["status"] = "skipped"
		fields["reason"] = "home-preserved"
		if expected != nil {
			fields["checkpointName"] = expected.Name
		}
		deps.Log("[vm-agent] home restore skipped: existing home preserved", fields)
		return HomeRestoreResult{Status: "preserved"}, nil
	}

	current, err := fetchHomeRestoreDownload(ctx, deps, scope, pending)
	if err != nil {
		fields := cloneContext(contextFields)
		fields["phase"] = "select-checkpoint"
		fields["status"] = "failed"
		if expected != nil {
			fields["checkpointName"] = expected.Name
		}
		deps.LogError("[vm-agent] home restore select-checkpoint failed: "+err.Error(), fields)
		return HomeRestoreResult{}, err
	}
	if current == nil {
		fields := cloneContext(contextFields)
		fields["phase"] = "select-checkpoint"
		fields["status"] = "skipped"
		fields["reason"] = "no-checkpoint"
		deps.Log("[vm-agent] home restore none: no checkpoint for this user yet", fields)
		return HomeRestoreResult{Status: "none"}, nil
	}
	if err := assertRestoreSpace(deps, *current, contextFields); err != nil {
		return HomeRestoreResult{}, err
	}

	timeFields := cloneContext(contextFields)
	timeFields["checkpointName"] = current.Name
	timeFields["sizeBytes"] = current.Size
	timePhase := homePhaseTimer(deps, timeFields)

	tempDir, err := deps.Fs.Mkdtemp(HomeRestoreTempPrefix)
	if err != nil {
		return HomeRestoreResult{}, err
	}
	defer func() { _ = deps.Fs.Rm(tempDir) }()

	archive := tempDir + "/home.tar.gz"
	staged := tempDir + "/staged"
	transferTimeout := deps.TransferTimeout
	if transferTimeout <= 0 {
		transferTimeout = homeTransferTimeout
	}

	var (
		size         int64
		inlineDigest string
	)
	if err := timePhase("download", func() error {
		reqCtx, cancel := context.WithTimeout(ctx, transferTimeout)
		defer cancel()
		method := current.Download.Method
		if method == "" {
			method = http.MethodGet
		}
		req, err := http.NewRequestWithContext(reqCtx, method, current.Download.URL, nil)
		if err != nil {
			return err
		}
		resp, err := deps.HTTPClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return BrokerFailure("vm-home download", resp)
		}
		if streamer, ok := deps.Fs.(HomeFsStreamSaver); ok {
			sz, sum, err := streamer.SaveResponseWithHash(resp, archive)
			if err != nil {
				return err
			}
			if sz != current.Size {
				return fmt.Errorf("home checkpoint %s downloaded %d bytes, expected %d", current.Name, sz, current.Size)
			}
			size = sz
			inlineDigest = sum
			return nil
		}
		if err := deps.Fs.SaveResponse(resp, archive); err != nil {
			return err
		}
		sz, err := deps.Fs.FileSize(archive)
		if err != nil {
			return err
		}
		if sz != current.Size {
			return fmt.Errorf("home checkpoint %s downloaded %d bytes, expected %d", current.Name, sz, current.Size)
		}
		size = sz
		return nil
	}); err != nil {
		return HomeRestoreResult{}, err
	}

	if err := timePhase("hash", func() error {
		digest := inlineDigest
		if digest == "" {
			var err error
			digest, err = deps.Fs.SHA256(archive)
			if err != nil {
				return err
			}
		}
		if digest != current.SHA256 {
			return fmt.Errorf("home checkpoint %s sha256 mismatch", current.Name)
		}
		return nil
	}); err != nil {
		return HomeRestoreResult{}, err
	}

	if err := deps.Fs.Mkdir(staged, 0o755); err != nil {
		return HomeRestoreResult{}, err
	}
	if err := timePhase("extract", func() error {
		_, err := runShellChecked(deps, "tar", TarExtractArgs(archive, staged))
		return err
	}); err != nil {
		return HomeRestoreResult{}, err
	}
	if err := deps.Fs.Rm(archive); err != nil {
		return HomeRestoreResult{}, err
	}
	if err := timePhase("install", func() error {
		return installHomeRestore(ctx, deps, scope, *current, staged, receipt)
	}); err != nil {
		return HomeRestoreResult{}, err
	}
	return HomeRestoreResult{Status: "restored", Name: current.Name, Size: size}, nil
}

func ParseHomeCheckpointSignal(raw map[string]any) HomeCheckpointSignal {
	if raw == nil {
		return HomeCheckpointSignal{}
	}
	var sig HomeCheckpointSignal
	if v, ok := jsonFiniteInt64(raw["requestedAt"]); ok {
		sig.RequestedAt = &v
	}
	if v, ok := jsonFiniteInt64(raw["completedAt"]); ok {
		sig.CompletedAt = &v
	}
	if b, ok := raw["deferScheduled"].(bool); ok && b {
		sig.DeferScheduled = true
	}
	return sig
}

func jsonFiniteInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		if n != n {
			return 0, false
		}
		return int64(n), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	default:
		return 0, false
	}
}

func FormatIsoUTC(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

func ParseInt64Env(s string, def int64) int64 {
	if strings.TrimSpace(s) == "" {
		return def
	}
	v, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return def
	}
	return v
}

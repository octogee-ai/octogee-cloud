package sysconfig

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/servicelogger"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

const OctogeeConfigUsage = "Usage:\n  octogee config status\n  octogee config adopt --from PATH [--approve-hash sha256:HASH]"

type RestoreCommandPlan struct {
	Action       string
	GatewayClass string
	Slug         string
	Reason       string
}

func ResolveSystemConfigRestorePlan(lookup func(string) string) RestoreCommandPlan {
	lookup = resolveEnvLookup(lookup)
	gatewayClass := lookup("GATEWAY_CLASS")
	if gatewayClass == "" {
		gatewayClass = lookup("GATEWAY_PROFILE")
	}
	if gatewayClass == "shared" || gatewayClass == "standard" || gatewayClass == "" {
		displayClass := gatewayClass
		if displayClass == "" {
			displayClass = "unset"
		}
		return RestoreCommandPlan{
			Action:       "skip",
			GatewayClass: gatewayClass,
			Reason:       fmt.Sprintf("skipping restore for shared/standard gateway class (%s)", displayClass),
		}
	}
	slug, _ := identity.UserClaimSlug(lookup)
	if slug == "" {
		return RestoreCommandPlan{
			Action:       "skip",
			GatewayClass: gatewayClass,
			Reason:       fmt.Sprintf("skipping restore for %s: this gateway has no user claim", gatewayClass),
		}
	}
	return RestoreCommandPlan{
		Action:       "restore",
		GatewayClass: gatewayClass,
		Slug:         slug,
	}
}

func RunSystemConfigRestore(lookup func(string) string, logFn func(string), restoreFn func(string, RestoreOptions) (RestoreResult, error)) (RestoreCommandPlan, error) {
	lookup = resolveEnvLookup(lookup)
	logger := servicelogger.New("system-config-restore")
	if logFn == nil {
		logFn = logger.Info
	}
	plan := ResolveSystemConfigRestorePlan(lookup)
	if plan.Action == "skip" {
		logFn(plan.Reason)
		return plan, nil
	}
	openclawDir := strings.TrimSpace(lookup("OPENCLAW_DIR"))
	if openclawDir == "" {
		openclawDir = identity.DefaultOpenClawDir
	}
	if restoreFn == nil {
		restoreFn = RestoreSystemConfigForSlug
	}
	res, err := restoreFn(plan.Slug, RestoreOptions{
		Log:         logFn,
		OpenClawDir: openclawDir,
		LookupEnv:   lookup,
	})
	if err != nil {
		return plan, err
	}
	if res.Skipped != "" {
		return plan, fmt.Errorf("durable system_config restore failed: %s", res.Skipped)
	}
	if !res.Restored || res.ConfigPath == "" {
		return plan, errors.New("durable system_config restore did not produce an active config path")
	}
	return plan, nil
}

func RunSystemConfigRestoreCommand(args []string) int {
	_ = args
	logger := servicelogger.New("system-config-restore")
	_, err := RunSystemConfigRestore(os.Getenv, logger.Info, RestoreSystemConfigForSlug)
	if err != nil {
		logger.Error(fmt.Sprintf("[system_config] Fatal: %v", err))
		return 1
	}
	return 0
}

type WatchCommandPlan struct {
	Action     string
	Reason     string
	Slug       string
	ConfigPath string
}

func OpenClawConfigPathFromEnv(lookup func(string) string) string {
	lookup = resolveEnvLookup(lookup)
	if explicit := strings.TrimSpace(lookup("OPENCLAW_CONFIG_PATH")); explicit != "" {
		return explicit
	}
	return filepath.Join(OpenClawDir(lookup), OpenClawConfigFilename)
}

func ResolveSystemConfigWatchPlan(lookup func(string) string) (WatchCommandPlan, error) {
	lookup = resolveEnvLookup(lookup)
	gatewayClass := lookup("GATEWAY_CLASS")
	if gatewayClass == "" {
		gatewayClass = lookup("GATEWAY_PROFILE")
	}
	if gatewayClass == "shared" || gatewayClass == "standard" || gatewayClass == "" {
		return WatchCommandPlan{Action: "skip", Reason: "shared-gateway"}, nil
	}
	slug, err := identity.UserClaimSlug(lookup)
	if err != nil {
		return WatchCommandPlan{}, err
	}
	if slug == "" {
		return WatchCommandPlan{}, errors.New("a user claim is required for durable config watch")
	}
	explicitPath := strings.TrimSpace(lookup("OPENCLAW_CONFIG_PATH"))
	if explicitPath == "" {
		return WatchCommandPlan{}, errors.New("OPENCLAW_CONFIG_PATH is required for durable config watch")
	}
	configPath := OpenClawConfigPathFromEnv(lookup)
	if !strings.HasSuffix(configPath, "/system_config/openclaw.json") {
		return WatchCommandPlan{}, fmt.Errorf("OPENCLAW_CONFIG_PATH is not the system_config checkout: %s", configPath)
	}
	return WatchCommandPlan{Action: "watch", Slug: slug, ConfigPath: configPath}, nil
}

type RunWatchCommandOptions struct {
	LookupEnv        func(string) string
	CreateWatcher    func(WatcherOptions) (*SystemConfigWatcher, error)
	Sync             func(string, SyncOptions) (SyncResult, error)
	Audit            func(string, AuditOptions) (AuditResult, error)
	AcquireSyncLease func(sysconfiglease.SyncLeaseOptions) (*sysconfiglease.SyncLease, error)
}

func StartSystemConfigWatch(opts RunWatchCommandOptions) (*SystemConfigWatcher, WatchCommandPlan, error) {
	lookup := resolveEnvLookup(opts.LookupEnv)
	logger := servicelogger.New("system-config-watch")
	plan, err := ResolveSystemConfigWatchPlan(lookup)
	if err != nil {
		return nil, WatchCommandPlan{}, err
	}
	if plan.Action == "skip" {
		return nil, plan, nil
	}
	openclawDir := filepath.Dir(filepath.Dir(plan.ConfigPath))
	createFn := opts.CreateWatcher
	if createFn == nil {
		createFn = CreateSystemConfigWatcher
	}
	syncFn := opts.Sync
	if syncFn == nil {
		syncFn = SyncSystemConfigForSlug
	}
	auditFn := opts.Audit
	if auditFn == nil {
		auditFn = AuditSystemConfigForSlug
	}
	acquireFn := opts.AcquireSyncLease
	if acquireFn == nil {
		acquireFn = sysconfiglease.AcquireSyncLease
	}

	watcher, err := createFn(WatcherOptions{
		ConfigPath: plan.ConfigPath,
		Sync: func() (WatchSyncResult, error) {
			disabled, dErr := sysconfiglease.IsSystemConfigWatchDisabled(openclawDir, plan.Slug)
			if dErr != nil {
				return WatchSyncResult{}, dErr
			}
			if disabled {
				return WatchSyncResult{Committed: false, Pushed: true}, nil
			}
			lease, err := acquireFn(sysconfiglease.SyncLeaseOptions{OpenClawDir: openclawDir})
			if err != nil || lease == nil {
				return WatchSyncResult{
					Committed: false,
					Pushed:    false,
					Pending:   true,
					ErrorCode: "writer-lock-busy",
				}, nil
			}
			defer func() { _ = lease.Release() }()
			disabledAfter, dErr := sysconfiglease.IsSystemConfigWatchDisabled(openclawDir, plan.Slug)
			if dErr != nil {
				return WatchSyncResult{}, dErr
			}
			if disabledAfter {
				return WatchSyncResult{Committed: false, Pushed: true}, nil
			}
			res, sErr := syncFn(plan.Slug, SyncOptions{
				OpenClawDir:   openclawDir,
				Log:           logger.Info,
				DurablePolicy: true,
				LookupEnv:     lookup,
				Source:        CommitSourceAutoWatch,
				LockHeld:      true,
			})
			if sErr != nil {
				return WatchSyncResult{}, sErr
			}
			return WatchSyncResult{
				Committed:            res.Committed,
				Pushed:               res.Pushed,
				Pending:              res.Pending,
				ProcessedFingerprint: res.ProcessedFingerprint,
				Rejected:             res.Rejected,
				ErrorCode:            res.ErrorCode,
			}, nil
		},
		Audit: func() (WatchAuditResult, error) {
			disabled, dErr := sysconfiglease.IsSystemConfigWatchDisabled(openclawDir, plan.Slug)
			if dErr != nil {
				return WatchAuditResult{}, dErr
			}
			if disabled {
				return WatchAuditResult{NeedsSync: false}, nil
			}
			res, aErr := auditFn(plan.Slug, AuditOptions{
				OpenClawDir: openclawDir,
				LookupEnv:   lookup,
			})
			if aErr != nil {
				return WatchAuditResult{}, aErr
			}
			return WatchAuditResult{NeedsSync: res.NeedsSync}, nil
		},
		Log: logger.Error,
		OnStatusChange: func(status WatcherStatus) {
			current := ReadFullStatus(openclawDir)
			at := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
			patch := map[string]any{
				"state":        string(status.State),
				"watcherState": "running",
			}
			if status.State == StateClean {
				patch["dirtySince"] = nil
			} else if ds, ok := current["dirtySince"].(string); ok && ds != "" {
				patch["dirtySince"] = ds
			} else {
				patch["dirtySince"] = at
			}
			if status.State == StateError {
				errCode := status.ErrorCode
				if errCode == "" {
					errCode = "watcher-sync-failed"
				}
				patch["lastErrorCode"] = errCode
				patch["lastErrorAt"] = at
			}
			_, _ = UpdateStatus(openclawDir, patch, time.Now)
		},
	})
	if err != nil {
		return nil, plan, err
	}
	return watcher, plan, nil
}

func RunSystemConfigWatchCommand(args []string) int {
	_ = args
	logger := servicelogger.New("system-config-watch")
	watcher, plan, err := StartSystemConfigWatch(RunWatchCommandOptions{LookupEnv: os.Getenv})
	if err != nil {
		logger.Error(fmt.Sprintf("[system_config] watcher fatal: %v", err))
		return 1
	}
	if plan.Action == "skip" {
		return 0
	}
	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	<-sigCtx.Done()
	watcher.Close()
	return 0
}

type ParsedOctogeeConfigArgs struct {
	Command        string
	SourcePath     string
	ApproveHash    string
	HasApproveHash bool
}

func configFlagValue(args []string, name string) (string, bool) {
	prefix := name + "="
	for _, arg := range args {
		if strings.HasPrefix(arg, prefix) {
			return arg[len(prefix):], true
		}
	}
	for i, arg := range args {
		if arg == name && i+1 < len(args) {
			return args[i+1], true
		}
	}
	return "", false
}

func ParseOctogeeConfigArgs(args []string) (ParsedOctogeeConfigArgs, error) {
	for _, arg := range args {
		if arg == "--help" || arg == "-h" {
			return ParsedOctogeeConfigArgs{Command: "help"}, nil
		}
	}
	if len(args) == 0 || args[0] != "config" {
		return ParsedOctogeeConfigArgs{}, errors.New(OctogeeConfigUsage)
	}
	if len(args) >= 2 && args[1] == "status" && len(args) == 2 {
		return ParsedOctogeeConfigArgs{Command: "status"}, nil
	}
	if len(args) < 2 || args[1] != "adopt" {
		return ParsedOctogeeConfigArgs{}, errors.New(OctogeeConfigUsage)
	}
	rest := args[2:]
	sourcePath, ok := configFlagValue(rest, "--from")
	if !ok || sourcePath == "" {
		return ParsedOctogeeConfigArgs{}, errors.New("config adopt requires --from PATH")
	}
	approveHash, hasApprove := configFlagValue(rest, "--approve-hash")
	if hasApprove && approveHash == "" {
		hasApprove = false
	}
	return ParsedOctogeeConfigArgs{
		Command:        "adopt",
		SourcePath:     sourcePath,
		ApproveHash:    approveHash,
		HasApproveHash: hasApprove,
	}, nil
}

type OctogeeConfigDependencies struct {
	LookupEnv  func(string) string
	ReadStatus func(openclawDir string) map[string]any
	Adopt      func(AdoptionOptions) (AdoptionResult, error)
	Write      func(line string)
}

func renderOctogeeConfigStatus(status map[string]any) []string {
	stateVal, _ := status["state"].(string)
	if stateVal == "" {
		stateVal = "unavailable"
	}
	acceptedCommit, _ := status["acceptedCommit"].(string)
	if acceptedCommit == "" {
		acceptedCommit = "unavailable"
	}
	lastSyncedAt, _ := status["lastSyncedAt"].(string)
	if lastSyncedAt == "" {
		lastSyncedAt = "never"
	}
	lastErrorCode, _ := status["lastErrorCode"].(string)
	if lastErrorCode == "" {
		lastErrorCode = "none"
	}
	return []string{
		"state: " + stateVal,
		"accepted head: " + acceptedCommit,
		"last sync: " + lastSyncedAt,
		"last error: " + lastErrorCode,
	}
}

func RunOctogeeConfig(args []string, deps OctogeeConfigDependencies) error {
	parsed, err := ParseOctogeeConfigArgs(args)
	if err != nil {
		return err
	}
	write := deps.Write
	if write == nil {
		write = func(line string) {
			fmt.Println(line)
		}
	}
	if parsed.Command == "help" {
		write(OctogeeConfigUsage)
		return nil
	}
	lookup := resolveEnvLookup(deps.LookupEnv)
	dir := OpenClawDir(lookup)
	if parsed.Command == "status" {
		readStatus := deps.ReadStatus
		if readStatus == nil {
			readStatus = ReadFullStatus
		}
		for _, line := range renderOctogeeConfigStatus(readStatus(dir)) {
			write(line)
		}
		return nil
	}
	slug, err := identity.UserClaimSlug(lookup)
	if err != nil {
		return err
	}
	if slug == "" {
		return errors.New("a user claim is required for config adoption")
	}
	adoptFn := deps.Adopt
	if adoptFn == nil {
		adoptFn = AdoptSystemConfig
	}
	res, err := adoptFn(AdoptionOptions{
		Slug:           slug,
		SourcePath:     parsed.SourcePath,
		OpenClawDir:    dir,
		LookupEnv:      lookup,
		ApproveHash:    parsed.ApproveHash,
		HasApproveHash: parsed.HasApproveHash,
	})
	if err != nil {
		return err
	}
	mode := "preview"
	if res.Applied {
		mode = "applied"
	}
	write("adoption: " + mode)
	write("approval hash: " + res.ApprovalHash)
	write("changed paths:")
	for _, p := range res.ChangedPaths {
		write("- " + p)
	}
	if len(res.ChangedPaths) == 0 {
		write("- none")
	}
	if res.AcceptedCommit != "" {
		write("accepted head: " + res.AcceptedCommit)
	}
	return nil
}

func RunOctogeeConfigCommand(args []string) int {
	if err := RunOctogeeConfig(args, OctogeeConfigDependencies{}); err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	return 0
}

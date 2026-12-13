package prestopflush

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/servicelogger"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

const ephemeralPreStopReportTimeout = 1 * time.Second

type Config struct {
	BuilderSlug  string
	GatewayClass string
	GatewayID    string
}

func ResolveConfig(lookup func(string) string) Config {
	if lookup == nil {
		lookup = os.Getenv
	}
	rawGW := lookup("GATEWAY_ID")
	if rawGW == "" {
		rawGW = "local"
	}
	if rawGW == "local" {
		rawGW = "default"
	}
	slug, _ := identity.UserClaimSlug(lookup)
	return Config{
		GatewayID:    rawGW,
		GatewayClass: lookup("GATEWAY_CLASS"),
		BuilderSlug:  slug,
	}
}

type GatewayPreStopFlushDeps struct {
	GatewayID        string
	GatewayClass     string
	QuiesceSessions  func(context.Context) error
	FlushFiles       func(context.Context) error
	SyncBlobs        func(context.Context) error
	SyncSystemConfig func(context.Context) (string, error)
	SyncRuntimeState func(context.Context) error
	ReleaseGiteaKey  func(context.Context) error
	Log              func(string)
	Now              func() int64
}

func runStep(ctx context.Context, nowFn func() int64, logFn func(string), name string, fn func(context.Context) (string, error)) (fleetbroker.PreStopFlushStep, string) {
	started := nowFn()
	if fn == nil {
		return fleetbroker.PreStopFlushStep{Name: name, Status: "skipped", DurationMs: 0}, ""
	}
	commit, err := fn(ctx)
	dur := nowFn() - started
	if err != nil {
		msg := err.Error()
		logFn(fmt.Sprintf("[prestop-flush] %s failed in %dms: %s", name, dur, msg))
		return fleetbroker.PreStopFlushStep{Name: name, Status: "failed", Error: msg, DurationMs: dur}, ""
	}
	logFn(fmt.Sprintf("[prestop-flush] %s done in %dms", name, dur))
	return fleetbroker.PreStopFlushStep{Name: name, Status: "done", DurationMs: dur}, commit
}

func wrapSimpleStep(fn func(context.Context) error) func(context.Context) (string, error) {
	if fn == nil {
		return nil
	}
	return func(ctx context.Context) (string, error) {
		return "", fn(ctx)
	}
}

func RunGatewayPreStopFlush(ctx context.Context, deps GatewayPreStopFlushDeps) fleetbroker.PreStopFlushResult {
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = func() int64 { return time.Now().UnixMilli() }
	}
	logFn := deps.Log
	if logFn == nil {
		logFn = func(string) {}
	}
	started := nowFn()
	gwClassDisplay := deps.GatewayClass
	if gwClassDisplay == "" {
		gwClassDisplay = "unknown"
	}
	logFn(fmt.Sprintf("[prestop-flush] starting gateway=%s class=%s", deps.GatewayID, gwClassDisplay))

	quiesceStep, _ := runStep(ctx, nowFn, logFn, "session-quiesce", wrapSimpleStep(deps.QuiesceSessions))

	var runtimeStep fleetbroker.PreStopFlushStep
	var rtWG sync.WaitGroup
	rtWG.Add(1)
	go func() {
		defer rtWG.Done()
		runtimeStep, _ = runStep(ctx, nowFn, logFn, "runtime-state", wrapSimpleStep(deps.SyncRuntimeState))
	}()

	workspaceStep, _ := runStep(ctx, nowFn, logFn, "customer-files", wrapSimpleStep(deps.FlushFiles))
	blobsStep, _ := runStep(ctx, nowFn, logFn, "blob-sync", wrapSimpleStep(deps.SyncBlobs))
	sysCfgStep, acceptedCommit := runStep(ctx, nowFn, logFn, "system-config", deps.SyncSystemConfig)
	rtWG.Wait()

	durableSteps := []fleetbroker.PreStopFlushStep{workspaceStep, blobsStep, sysCfgStep, runtimeStep}
	safeToRelease := quiesceStep.Status != "failed"
	for _, st := range durableSteps {
		if st.Status == "failed" {
			safeToRelease = false
			break
		}
	}
	var releaseFn func(context.Context) (string, error)
	if safeToRelease {
		releaseFn = wrapSimpleStep(deps.ReleaseGiteaKey)
	}
	keyStep, _ := runStep(ctx, nowFn, logFn, "gitea-key-release", releaseFn)

	steps := append([]fleetbroker.PreStopFlushStep{quiesceStep}, durableSteps...)
	steps = append(steps, keyStep)
	dur := nowFn() - started
	ok := true
	for _, st := range steps {
		if st.Status == "failed" {
			ok = false
			break
		}
	}
	logFn(fmt.Sprintf("[prestop-flush] complete ok=%v durationMs=%d", ok, dur))
	return fleetbroker.PreStopFlushResult{
		OK:                 ok,
		DurationMs:         dur,
		SystemConfigCommit: acceptedCommit,
		Steps:              steps,
	}
}

type FullFlushOptions struct {
	LookupEnv        func(string) string
	Broker           *fleetbroker.Client
	SessionReader    SessionReader
	AnchorOps        runtimerestore.AnchorOps
	CheckpointSched  ScheduleCheckpointer
	PersistProjects  func(context.Context, string) error
	SyncPath         func(context.Context, string) error
	BlobStoreForSlug func(string) BlobStore
	SyncSystemConfig func(string, sysconfig.SyncOptions) (sysconfig.SyncResult, error)
	Log              func(string)
	MarkPreStop      func() error
}

func RunFullFlush(ctx context.Context, opts FullFlushOptions) (fleetbroker.PreStopFlushResult, error) {
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	logFn := opts.Log
	if logFn == nil {
		logFn = servicelogger.New("prestop-flush").Info
	}
	openclawDir := sysconfig.OpenClawDir(lookup)
	cfg := ResolveConfig(lookup)

	markFn := opts.MarkPreStop
	if markFn == nil {
		markFn = func() error {
			return MarkPreStopStarted(PodPreStopMarker(openclawDir, lookup))
		}
	}
	if err := markFn(); err != nil {
		logFn(fmt.Sprintf("[prestop-flush] could not tell the supervisor that the flush started, so its key resync may register a released key again: %v", err))
	}

	broker := opts.Broker
	if broker == nil {
		broker = fleetbroker.NewClient(cfg.GatewayID, strings.TrimSpace(lookup("GATEWAY_REVISION_ID")), fleetbroker.ClientOptions{LookupEnv: lookup})
	}
	ephemeralHome := lookup("GATEWAY_EPHEMERAL_HOME") == "true"
	var reportTimeout time.Duration
	if ephemeralHome {
		reportTimeout = ephemeralPreStopReportTimeout
	}
	if err := broker.RecordPreStopFlush(ctx, fleetbroker.PreStopFlushEvent{
		GatewayClass: cfg.GatewayClass,
		Phase:        "started",
		Reason:       "prestop",
	}, reportTimeout); err != nil {
		logFn(fmt.Sprintf("[prestop-flush] broker start report failed: %v", err))
	}

	stateDir := runtimerestore.OpenClawStateRoot(lookup)
	sessionReader := opts.SessionReader
	if sessionReader == nil {
		sessionReader = NodeSessionReader{LookupEnv: lookup}
	}
	quiesceFn := func(c context.Context) error {
		slugs := []string{cfg.BuilderSlug}
		if cfg.BuilderSlug == "" {
			slugs = ListOnDiskUserSlugs(openclawDir)
		}
		var failures []string
		for _, slug := range slugs {
			res, err := QuiesceUserSessions(c, slug, QuiesceOptions{
				Timeout:  PreStopSessionQuiesceTimeout,
				StateDir: stateDir,
				Reader:   sessionReader,
				LogFn:    logFn,
			})
			if err != nil {
				failures = append(failures, fmt.Sprintf("%s: %v", slug, err))
			} else if !res.Drained {
				failures = append(failures, fmt.Sprintf("%s: %d session(s) still running", slug, res.RunningCount))
			}
		}
		if len(failures) > 0 {
			return fmt.Errorf("[prestop-flush] session quiesce incomplete: %s", strings.Join(failures, "; "))
		}
		return nil
	}

	persistFn := opts.PersistProjects
	flushFilesFn := func(c context.Context) error {
		if cfg.BuilderSlug != "" {
			var pFn func(context.Context, string) error
			if identity.IsIsolatedGatewayClassValue(cfg.GatewayClass) {
				if persistFn != nil {
					pFn = persistFn
				} else {
					pFn = func(pc context.Context, s string) error {
						return PersistUserProjects(pc, s, PersistenceDeps{LookupEnv: lookup})
					}
				}
			}
			return FlushUserFiles(c, openclawDir, cfg.BuilderSlug, pFn, opts.SyncPath)
		}
		if cfg.GatewayClass == "shared" {
			slugs, err := broker.ProvisionedUserSlugs(c)
			if err != nil {
				return err
			}
			pFn := persistFn
			if pFn == nil {
				pFn = func(pc context.Context, s string) error {
					return PersistSharedUserFiles(pc, s, PersistenceDeps{LookupEnv: lookup})
				}
			}
			return FlushAllUserFiles(c, openclawDir, slugs, true, pFn, opts.SyncPath)
		}
		return FlushAllUserFiles(c, openclawDir, nil, false, nil, opts.SyncPath)
	}

	storeForSlug := opts.BlobStoreForSlug
	if storeForSlug == nil {
		bStore := NewBrokeredBlobStore(broker, nil)
		storeForSlug = func(string) BlobStore { return bStore }
	}
	customersDir := filepath.Join(openclawDir, "customers")
	syncBlobsFn := func(c context.Context) error {
		if cfg.BuilderSlug != "" {
			return BlobSyncForSlug(c, customersDir, cfg.BuilderSlug, storeForSlug(cfg.BuilderSlug), true, logFn)
		}
		return BlobSyncAll(c, customersDir, storeForSlug, true, logFn)
	}

	var syncSysCfgFn func(context.Context) (string, error)
	if cfg.BuilderSlug != "" {
		syncSysCfgFn = func(c context.Context) (string, error) {
			cpOpts := sysconfig.SyncOptions{
				OpenClawDir: openclawDir,
				LookupEnv:   lookup,
				Log:         logFn,
			}
			var res sysconfig.SyncResult
			var err error
			if opts.SyncSystemConfig != nil {
				res, err = opts.SyncSystemConfig(cfg.BuilderSlug, cpOpts)
			} else {
				res, err = sysconfig.CheckpointDurableSystemConfigForSlug(cfg.BuilderSlug, cpOpts)
			}
			if err != nil {
				return "", err
			}
			return res.AcceptedCommit, nil
		}
	}

	var syncRuntimeFn func(context.Context) error
	if ephemeralHome {
		schedCP := opts.CheckpointSched
		if schedCP == nil {
			schedCP = DefaultScheduleCheckpointer(lookup)
		}
		anchorOps := opts.AnchorOps
		if anchorOps == nil {
			anchorOps = runtimerestore.NodeAnchorOps{LookupEnv: lookup}
		}
		syncRuntimeFn = func(c context.Context) error {
			if cfg.BuilderSlug == "" {
				return errors.New("Ephemeral gateway checkpoint requires the claimed user")
			}
			cfgPath := sysconfig.OpenClawConfigPathFromEnv(lookup)
			rawCfg, err := os.ReadFile(cfgPath)
			if err != nil {
				return err
			}
			var parsedCfg map[string]any
			if err := json.Unmarshal(rawCfg, &parsedCfg); err != nil {
				return err
			}
			var anchorErr, schedErr error
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				anchorErr = CheckpointUserStoreAnchors(c, CheckpointUserAnchorsDeps{
					StateDir:  stateDir,
					Slug:      cfg.BuilderSlug,
					GatewayID: cfg.GatewayID,
					Config:    parsedCfg,
					Broker:    broker,
					Ops:       anchorOps,
				})
			}()
			go func() {
				defer wg.Done()
				schedErr = schedCP(c, cfg.BuilderSlug, cfg.GatewayID)
			}()
			wg.Wait()
			return errors.Join(anchorErr, schedErr)
		}
	}

	releaseKeyFn := func(c context.Context) error {
		var keys []LocalUserPubKey
		if cfg.BuilderSlug != "" {
			if pk := ReadLocalUserPubKey(openclawDir, cfg.BuilderSlug); pk != "" {
				keys = []LocalUserPubKey{{Slug: cfg.BuilderSlug, PubKey: pk}}
			}
		} else {
			var err error
			keys, err = ListLocalUserPubKeys(openclawDir)
			if err != nil {
				return err
			}
		}
		var failures []string
		for _, k := range keys {
			if _, err := broker.ReleaseGitKey(c, k.Slug, k.PubKey); err != nil {
				failures = append(failures, fmt.Sprintf("%s: %v", k.Slug, err))
			}
		}
		if len(failures) > 0 {
			return fmt.Errorf("[prestop-flush] Gitea key release failed: %s", strings.Join(failures, "; "))
		}
		return nil
	}

	result := RunGatewayPreStopFlush(ctx, GatewayPreStopFlushDeps{
		GatewayID:        cfg.GatewayID,
		GatewayClass:     cfg.GatewayClass,
		QuiesceSessions:  quiesceFn,
		FlushFiles:       flushFilesFn,
		SyncBlobs:        syncBlobsFn,
		SyncSystemConfig: syncSysCfgFn,
		SyncRuntimeState: syncRuntimeFn,
		ReleaseGiteaKey:  releaseKeyFn,
		Log:              logFn,
	})

	if err := broker.RecordPreStopFlush(ctx, fleetbroker.PreStopFlushEvent{
		GatewayClass: cfg.GatewayClass,
		Phase:        "completed",
		Reason:       "prestop",
		Result:       &result,
	}, reportTimeout); err != nil {
		logFn(fmt.Sprintf("[prestop-flush] broker completion report failed: %v", err))
	}
	return result, nil
}

func RunCommand(args []string) int {
	_ = args
	logger := servicelogger.New("prestop-flush")
	res, err := RunFullFlush(context.Background(), FullFlushOptions{Log: logger.Info})
	if err != nil {
		logger.Error(fmt.Sprintf("prestop-flush fatal: %v", err))
		return 1
	}
	if !res.OK {
		return 1
	}
	return 0
}

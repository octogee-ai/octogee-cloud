package provisioner

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/prestopflush"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/servicelogger"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/surgeopenclaw"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

type FleetControllerEntrypointConfig struct {
	BuilderSlug string
	GatewayID   string
	Port        int
	PublicKey   string
	Version     string
}

func ResolveFleetControllerEntrypointConfig(lookup func(string) string) FleetControllerEntrypointConfig {
	if lookup == nil {
		lookup = os.Getenv
	}
	rawGW := strings.TrimSpace(lookup("GATEWAY_ID"))
	if rawGW == "" {
		rawGW = "local"
	}
	if rawGW == "local" {
		rawGW = "default"
	}
	slug, _ := identity.UserClaimSlug(lookup)
	port := 3003
	if pRaw := strings.TrimSpace(lookup("FLEET_CONTROLLER_PORT")); pRaw != "" {
		if parsed, err := strconv.Atoi(pRaw); err == nil && parsed > 0 {
			port = parsed
		}
	}
	ver := strings.TrimSpace(lookup("GATEWAY_IMAGE_TAG"))
	if ver == "" {
		ver = strings.TrimSpace(lookup("BUILD_SHA"))
	}
	if ver == "" {
		ver = "unknown"
	}
	return FleetControllerEntrypointConfig{
		BuilderSlug: slug,
		GatewayID:   rawGW,
		Port:        port,
		PublicKey:   strings.TrimSpace(lookup("FLEET_CONTROLLER_PUBLIC_KEY")),
		Version:     ver,
	}
}

func RunMain(ctx context.Context, lookup func(string) string, logger *servicelogger.Logger) error {
	if lookup == nil {
		lookup = os.Getenv
	}
	if logger == nil {
		logger = servicelogger.New("provisioner")
	}
	logFn := func(msg string) {
		logger.Info(msg)
	}
	cfg := ResolveFleetControllerEntrypointConfig(lookup)
	if cfg.PublicKey == "" {
		return fmt.Errorf("fleet controller public key unavailable: expected FLEET_CONTROLLER_PUBLIC_KEY")
	}

	openclawDir := sysconfig.OpenClawDir(lookup)
	_ = os.Remove(prestopflush.PodPreStopMarker(openclawDir, lookup).File)

	gwClass := strings.TrimSpace(lookup("GATEWAY_CLASS"))
	isolated := identity.IsIsolatedGatewayClassValue(gwClass)
	ephemeralHome := lookup("GATEWAY_EPHEMERAL_HOME") == "true"
	revisionID := strings.TrimSpace(lookup("GATEWAY_REVISION_ID"))
	if revisionID == "" {
		revisionID = cfg.GatewayID
	}

	openclawBuildInfo, needsAsyncVersionProbe := PublishInitialRuntimeStatusWithOptions(InitialRuntimeStatusOptions{
		OpenClawDir: openclawDir,
		BinaryPath:  "/usr/local/bin/openclaw",
		LookupEnv:   lookup,
		Now:         time.Now,
	})
	openclawVersion := openclawBuildInfo.Version
	var liveOpenClawVersion atomic.Value
	liveOpenClawVersion.Store(openclawVersion)
	getOpenClawVersion := func() string {
		if v, ok := liveOpenClawVersion.Load().(string); ok && v != "" {
			return v
		}
		return "unknown"
	}
	rpc := CreateFleetControllerMutationGatedRPC(openclawDir, GatewayRPCOptions{
		LookupEnv: lookup,
		Log:       logFn,
	})
	defer func() { _ = rpc.Close() }()

	broker := NewProvisionerBroker(cfg.GatewayID, revisionID, lookup, nil)
	rt := NewRuntimeTracker()
	lifecycle := NewLifecycleService(
		cfg.GatewayID,
		gwClass,
		openclawDir,
		isolated,
		cfg.BuilderSlug,
		broker,
		rpc,
		rt,
		lookup,
		logFn,
	)

	var persistProjects func(context.Context, string) error
	var checkpointWS func(context.Context, string) error
	var syncBlobsSlug func(context.Context, string) error
	if isolated {
		persistProjects = func(callCtx context.Context, slug string) error {
			return prestopflush.PersistUserProjects(callCtx, slug, prestopflush.PersistenceDeps{LookupEnv: lookup})
		}
		checkpointWS = func(callCtx context.Context, slug string) error {
			return CheckpointBuilderWorkspace(callCtx, slug, lookup, nil)
		}
	} else if gwClass == "shared" {
		persistProjects = func(callCtx context.Context, slug string) error {
			return prestopflush.PersistSharedUserFiles(callCtx, slug, prestopflush.PersistenceDeps{LookupEnv: lookup})
		}
		syncBlobsSlug = func(callCtx context.Context, slug string) error {
			return prestopflush.BlobSyncForSlug(callCtx, lifecycle.CustomersDir, slug, prestopflush.NewBrokeredBlobStore(broker.Base, nil), true, logFn)
		}
	}

	flushFn := CreateFleetControllerRequestedFlush(FlushDeps{
		GatewayID:       cfg.GatewayID,
		GatewayClass:    gwClass,
		BuilderSlug:     cfg.BuilderSlug,
		Isolated:        isolated,
		OpenClawDir:     openclawDir,
		Broker:          broker,
		LookupEnv:       lookup,
		PersistProjects: persistProjects,
		CheckpointWS:    checkpointWS,
		SyncBlobs:       syncBlobsSlug,
		Log:             logFn,
	})

	var permitFn func(context.Context, string) (string, error)
	if !isolated {
		permitFn = broker.ReadMigrationTargetImportPermit
	}

	var (
		settledMu       sync.Mutex
		profilesSettled bool
	)
	setProfilesSettled := func(v bool) {
		settledMu.Lock()
		profilesSettled = v
		settledMu.Unlock()
	}
	getProfilesSettled := func() bool {
		settledMu.Lock()
		defer settledMu.Unlock()
		return profilesSettled
	}

	assignedSlugsForSweep := func(callCtx context.Context) ([]string, error) {
		if !isolated {
			return lifecycle.ReadDesiredUsers(callCtx)
		}
		if cfg.BuilderSlug != "" {
			return []string{cfg.BuilderSlug}, nil
		}
		return nil, errors.New("isolated gateway has no configured user")
	}
	var arriving func(string) bool
	if !isolated {
		arriving = rt.Arriving
	}
	sweeper := NewBrokerProfileSweeper(openclawDir, rpc, lookup, assignedSlugsForSweep, arriving, logFn)

	gatewayPort := strings.TrimSpace(lookup("OPENCLAW_GATEWAY_PORT"))
	if gatewayPort == "" {
		gatewayPort = strings.TrimSpace(lookup("GATEWAY_PORT"))
	}
	if gatewayPort == "" {
		gatewayPort = DefaultGatewayPort
	}
	healthURL := fmt.Sprintf("http://127.0.0.1:%s/healthz", gatewayPort)
	probeHealthz := func(probeCtx context.Context) bool {
		return ProbeOpenClawHealth(probeCtx, nil, healthURL, 2*time.Second) &&
			identity.WorkspaceIdentityReady(lookup)
	}
	dashboardRequired := lookup("OPENCLAW_DASHBOARD_BRIDGE_REQUIRED") == "true"

	waitGatewayReady := func(waitCtx context.Context) error {
		if rt.Status() == "ready" {
			return nil
		}
		if err := WaitForOpenClawHealthz(waitCtx, probeHealthz, 0); err != nil {
			return err
		}
		if err := WaitForBrokerProfilesSettled(waitCtx, sweeper.SweepOnce, func(r BrokerProfileReadiness) {
			setProfilesSettled(r.Settled)
		}); err != nil {
			return err
		}
		if err := WaitForDashboardBridgeReady(waitCtx, openclawDir, cfg.GatewayID, dashboardRequired, logFn); err != nil {
			return err
		}
		rt.SetStatus("ready")
		logFn(fmt.Sprintf("[fleet] OpenClaw healthz, workspace identities, broker profiles, and Dashboard bridge ready; transitioning gateways/%s to status=ready", cfg.GatewayID))
		return nil
	}

	podUID := identity.CurrentPodUID(lookup)
	readinessGate := surgeopenclaw.NewReadinessGate(openclawDir, podUID)
	var processGate *surgeopenclaw.Gate
	if isolated {
		processGate = surgeopenclaw.NewGate(openclawDir, logFn)
	}

	migHTTP := NewMigrationHTTPState(
		cfg.GatewayID,
		cfg.PublicKey,
		openclawDir,
		lifecycle,
		rpc,
		rt,
		readinessGate,
		processGate,
		flushFn,
		permitFn,
		waitGatewayReady,
		lookup,
		logFn,
	)

	if NativeRunner {
		migHTTP.finalCandidate = &finalTransferCandidate{}
		if err := migHTTP.clearInheritedMount(ctx); err != nil {
			return fmt.Errorf("cannot verify inherited user mount: %w", err)
		}
	}

	var stateStore func() *runtimerestore.PostgresAnchor
	if gwClass == "shared" {
		report := &stateStoreReport{ops: runtimerestore.NodeAnchorOps{LookupEnv: lookup}, file: runtimerestore.LocalStateStorePath(runtimerestore.OpenClawStateRoot(lookup)), log: logFn}
		go report.run(ctx, 30*time.Second)
		stateStore = report.current
	}

	internalKey := lookup("OPENCLAW_GATEWAY_TOKEN")
	subscriptions := newNativeSubscriptionManager(openclawDir, lookup, rpc, internalKey, logFn)
	defer subscriptions.close()
	if isolated {
		profiles := newIsolatedProfileSync(openclawDir, cfg.GatewayID, rpc, broker, subscriptions)
		lifecycle.SyncProfiles = profiles.reconcile
	}
	handler := NewHTTPHandler(ServerOptions{
		SubscriptionCall:   subscriptions.call,
		SyncProfiles:       lifecycle.SyncProfiles,
		GatewayID:          cfg.GatewayID,
		Version:            cfg.Version,
		OpenClawVersion:    openclawVersion,
		OpenClawVersionFn:  getOpenClawVersion,
		OpenClawDir:        openclawDir,
		PublicKey:          cfg.PublicKey,
		InternalServiceKey: internalKey,
		StartedAtMs:        time.Now().UnixMilli(),
		LookupEnv:          lookup,
		Runtime:            rt,
		Lifecycle:          lifecycle,
		Migration:          migHTTP,
		ProbeHealthz:       probeHealthz,
		BrokerSettledFn:    getProfilesSettled,
		StateStore:         stateStore,
		Log:                logFn,
	})

	addr := fmt.Sprintf("0.0.0.0:%d", cfg.Port)
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 30 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()
	logFn(fmt.Sprintf("[fleet] listening on %s; gatewayId=%s; reconcile-loop=push", addr, cfg.GatewayID))

	whenReadyCh := make(chan struct{})
	go func() {
		if err := waitGatewayReady(ctx); err == nil {
			close(whenReadyCh)
		}
	}()

	var publisher *SystemConfigStatusPublisher
	var builderAutosave *ProjectAutosaveLoop
	if cfg.BuilderSlug != "" {
		publisher = StartSystemConfigStatusPublisher(ctx, openclawDir, func(callCtx context.Context) (map[string]any, error) {
			return RefreshSystemConfigRuntimeHealth(callCtx, RuntimeHealthOptions{
				OpenClawDir:             openclawDir,
				LookupEnv:               lookup,
				OpenClawVersionFn:       getOpenClawVersion,
				FallbackOpenClawForkSha: openclawBuildInfo.Commit,
				ProbeHealthy: func(pCtx context.Context) bool {
					return ProbeOpenClawHealth(pCtx, nil, lookup("OPENCLAW_HEALTH_URL"), 2*time.Second)
				},
			})
		}, broker.RecordSystemConfigStatus, logFn, 5*time.Second)
		publisher.PublishNow(ctx)
		if isolated {
			builderAutosave = StartProjectAutosave(ctx, func(callCtx context.Context) error {
				return PersistAssignedIsolatedUser(callCtx, cfg.BuilderSlug, rt, broker.Base.ProvisionedUserSlugs, persistProjects, logFn)
			}, logFn, ephemeralHome, 30*time.Second)
		}
	}

	if needsAsyncVersionProbe {
		go StartAsyncOpenClawVersionProbe(ctx, openclawDir, "/usr/local/bin/openclaw", ProbeOpenClawVersion, func(probed string) {
			liveOpenClawVersion.Store(probed)
			if publisher != nil {
				publisher.PublishNow(ctx)
			}
		})
	}

	var sharedAutosave *ProjectAutosaveLoop
	if gwClass == "shared" {
		go migHTTP.runDrainedChat(ctx)
		sharedAutosave = StartProjectAutosave(ctx, func(callCtx context.Context) error {
			PersistAssignedSharedUsers(callCtx, readinessGate, rt, broker.Base.ProvisionedUserSlugs, func(c context.Context, slug string) error {
				return AutosaveSharedUserFiles(c, slug, lookup, nil)
			}, logFn)
			return nil
		}, logFn, false, 30*time.Second)
	}

	schedObserver := StartGatewayScheduleObserver(ctx, ScheduleObserverDeps{
		RPC:    rpc,
		Broker: broker,
		Log:    logFn,
		OnConfigChange: func() {
			if publisher != nil {
				publisher.PublishNow(ctx)
			}
		},
	}, 30*time.Second)

	tokenRefresh := StartBrokerTokenRefreshAfterGatewayReady(ctx, rpc, openclawDir, whenReadyCh, logFn)

	stopReconcile := lifecycle.StartReconcileLoop(ctx, readinessGate, true)

	blobInterval := 5 * time.Minute
	if rawInt := strings.TrimSpace(lookup("BLOB_SYNC_INTERVAL_MS")); rawInt != "" {
		if ms, err := strconv.Atoi(rawInt); err == nil && ms > 0 {
			blobInterval = time.Duration(ms) * time.Millisecond
		}
	}
	stopBlobLoop := StartBlobSyncLoop(ctx, NewAssignedBrokeredBlobSyncAll(openclawDir, rt, broker.Base, logFn), logFn, blobInterval)

	var stopUsage func()
	if !isolated {
		agentPrefix := strings.TrimSpace(lookup("AGENT_PREFIX"))
		if agentPrefix == "" {
			agentPrefix = "octogee-"
		}
		stopUsage = StartUsageEventTailer(ctx, UsageEventTailerOptions{
			AgentPrefix: agentPrefix,
			AgentsDir:   filepath.Join(openclawDir, "agents"),
			Submit: func(callCtx context.Context, ev UsageEvent) error {
				return broker.RecordUsageEvent(callCtx, ev.AgentID, ev.Usage)
			},
			Log:       logFn,
			GatewayID: cfg.GatewayID,
		})
	}

	sweepCtx, cancelSweep := context.WithCancel(ctx)
	var sweepWG sync.WaitGroup
	sweepWG.Add(1)
	go func() {
		defer sweepWG.Done()
		sweeper.run(sweepCtx, isolated, whenReadyCh, setProfilesSettled)
	}()

	select {
	case <-ctx.Done():
	case err := <-errCh:
		cancelSweep()
		sweepWG.Wait()
		return err
	}

	cancelSweep()
	sweepWG.Wait()
	if stopUsage != nil {
		stopUsage()
	}
	stopBlobLoop()
	stopReconcile()
	tokenRefresh.Close()
	schedObserver.Close()
	if sharedAutosave != nil {
		sharedAutosave.Close()
	}
	if builderAutosave != nil {
		builderAutosave.Close()
	}
	if publisher != nil {
		publisher.Close()
	}
	shutCtx, cancelShut := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelShut()
	_ = srv.Shutdown(shutCtx)
	return nil
}

func Run(args []string) int {
	_ = args
	logger := servicelogger.New("provisioner")
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := RunMain(ctx, os.Getenv, logger); err != nil {
		logger.ErrorWithFields("Fatal", map[string]any{"error": err.Error()})
		return 1
	}
	return 0
}

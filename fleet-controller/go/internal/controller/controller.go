package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/octogee-ai/octogee-cloud/core/go/k8sauth"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/productpolicy"
	"github.com/octogee-ai/octogee-cloud/core/go/provisioningsync"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/core/go/usageledger"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/convergence"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/heartbeat"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/leader"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/sleepdriver"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

const (
	defaultHTTPPort                = 8080
	defaultNamespace               = "default"
	defaultGatewayChart            = "/charts/octogee-gateway"
	defaultHeartbeatPollInterval   = 5 * time.Second
	defaultReconcileInterval       = 5 * time.Second
	defaultReaperInterval          = 60 * time.Second
	defaultRetirementSweepInterval = 60 * time.Second
	defaultSweepExpiredLimit       = 500
)

type Options struct {
	Env              map[string]string
	Store            *platformstate.Store
	UsageLedger      *usageledger.PostgresUsageLedger
	K8sClient        *kube.Client
	AdminServer      *adminapi.Server
	SleepDriver      sleepdriver.SandboxSleepDriver
	SleepConfig      sleepdriver.EnvConfig
	Now              func() time.Time
	Log              func(string)
	DisableListening bool
}

func envMapFromOS() map[string]string {
	out := map[string]string{}
	for _, entry := range os.Environ() {
		if idx := strings.IndexByte(entry, '='); idx > 0 {
			out[entry[:idx]] = entry[idx+1:]
		}
	}
	return out
}

func parsePositiveIntEnv(env map[string]string, key string, fallback int) int {
	raw := strings.TrimSpace(env[key])
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return fallback
	}
	return n
}

func parsePositiveDurationMs(env map[string]string, key string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(env[key])
	if raw == "" {
		return fallback
	}
	ms, err := strconv.Atoi(raw)
	if err != nil || ms <= 0 {
		return fallback
	}
	return time.Duration(ms) * time.Millisecond
}

func fleetEncryptor(env map[string]string) (secretstore.Encryptor, error) {
	root := strings.TrimSpace(env["ENCRYPTION_ROOT_KEY"])
	if root == "" {
		root = strings.TrimSpace(env["PLATFORM_SECRET_ROOT_KEY"])
	}
	prev := strings.TrimSpace(env["ENCRYPTION_ROOT_KEY_PREVIOUS"])
	if key := strings.TrimSpace(env["OCTOGEE_KMS_KEY_NAME"]); key != "" {
		var fallback secretstore.Encryptor
		if root != "" {
			var err error
			fallback, err = secretstore.NewRootKeyEncryptor(root, prev)
			if err != nil {
				return nil, err
			}
		}
		return secretstore.NewCloudKMSEncryptorWithOptions(key, secretstore.CloudKMSOptions{
			Fallback: fallback,
		})
	}
	if root == "" {
		return nil, nil
	}
	return secretstore.NewRootKeyEncryptor(root, prev)
}

func openStoreFromEnv(ctx context.Context, env map[string]string, appName string) (*platformstate.Store, error) {
	settings, err := platformstate.SettingsFromEnv(env)
	if err != nil {
		return nil, err
	}
	pool, err := platformstate.NewPool(ctx, settings, appName)
	if err != nil {
		return nil, err
	}
	schema := strings.TrimSpace(env["PLATFORM_STATE_SCHEMA"])
	if schema == "" {
		schema = platformstate.DefaultSchema
	}
	if targetID := strings.TrimSpace(env["DEPLOYMENT_TARGET_ID"]); targetID != "" {
		if err := platformstate.AssertDeploymentTarget(ctx, pool, targetID, schema); err != nil {
			pool.Close()
			return nil, err
		}
	}
	encryptor, err := fleetEncryptor(env)
	if err != nil {
		pool.Close()
		return nil, err
	}
	return platformstate.NewStore(platformstate.StoreOptions{
		Pool:      pool,
		Schema:    schema,
		Encryptor: encryptor,
	}), nil
}

func EdgeDefaultBackendHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok\n"))
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("404 not found\n"))
	})
}

func RunEdgeDefaultBackend(ctx context.Context, addr string, logFn func(string)) error {
	if addr == "" {
		addr = "0.0.0.0:8080"
	}
	if logFn == nil {
		logFn = controllerLog(servicelogger.New("edge-default-backend"))
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           EdgeDefaultBackendHandler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		err := srv.ListenAndServe()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		logFn("[edge-default-backend] stopped")
		return <-errCh
	}
}

func RunSweepExpired(ctx context.Context, env map[string]string, storeOverride *platformstate.Store, now func() time.Time, out io.Writer) (platformstate.ExpirySweepResult, error) {
	if env == nil {
		env = envMapFromOS()
	}
	if now == nil {
		now = time.Now
	}
	if out == nil {
		out = os.Stdout
	}
	store := storeOverride
	closeAfter := false
	if store == nil {
		opened, err := openStoreFromEnv(ctx, env, "platform-state-expiry")
		if err != nil {
			return platformstate.ExpirySweepResult{}, err
		}
		store = opened
		closeAfter = true
	}
	if closeAfter {
		defer store.Close()
	}
	limit := parsePositiveIntEnv(env, "PLATFORM_EXPIRY_SWEEP_LIMIT", defaultSweepExpiredLimit)
	res, err := store.SweepExpired(ctx, now().UnixMilli(), limit)
	if err != nil {
		return platformstate.ExpirySweepResult{}, err
	}
	raw, _ := json.Marshal(res)
	_, _ = fmt.Fprintln(out, string(raw))
	return res, nil
}

// The Helm hook runs while the old controller can still finish its claims.
// This point-in-time check cannot fence a new claim during the rollout.
func checkPrewarmUpgrade(ctx context.Context, pool *pgxpool.Pool, schema string) error {
	table := pgx.Identifier{schema, "operations"}.Sanitize()
	var exists bool
	if err := pool.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", table).Scan(&exists); err != nil {
		return fmt.Errorf("check for Fleet journal: %w", err)
	}
	if !exists {
		return nil // First installation.
	}
	// Compare JSON types too. The worker requires the string version.
	var count int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM `+table+`
		WHERE kind = 'prewarm-gateway' AND status = 'running'
		  AND input->>'mode' = 'guest-release'
		  AND output->'retainedVersion' IS DISTINCT FROM to_jsonb($1::text)`, retainedPrewarmVersion).Scan(&count); err != nil {
		return fmt.Errorf("check running guest-release prewarms: %w", err)
	}
	if count != 0 {
		return fmt.Errorf("incompatible running guest-release prewarms (count=%d). Let the current Fleet controller finish them before retrying the upgrade", count)
	}
	return nil
}

func RunMigratePlatformState(ctx context.Context, env map[string]string) (platformstate.MigrationResult, error) {
	if env == nil {
		env = envMapFromOS()
	}
	deploymentTargetID := strings.TrimSpace(env["DEPLOYMENT_TARGET_ID"])
	if deploymentTargetID == "" {
		return platformstate.MigrationResult{}, errors.New("DEPLOYMENT_TARGET_ID is required to migrate the platform database")
	}
	settings, err := platformstate.SettingsFromEnv(env)
	if err != nil {
		return platformstate.MigrationResult{}, err
	}
	pool, err := platformstate.NewPool(ctx, settings, "platform-state-migrate")
	if err != nil {
		return platformstate.MigrationResult{}, err
	}
	defer pool.Close()

	schema := strings.TrimSpace(env["PLATFORM_STATE_SCHEMA"])
	if schema == "" {
		schema = platformstate.DefaultSchema
	}
	if cutoverSource := strings.TrimSpace(env["PLATFORM_DB_CUTOVER_IMPORT_SOURCE_PROJECT"]); cutoverSource != "" {
		if err := platformstate.AssertDeploymentTarget(ctx, pool, deploymentTargetID, schema); err != nil {
			return platformstate.MigrationResult{}, err
		}
		var ok int
		query := fmt.Sprintf("SELECT 1 FROM \"%s_cutover\".import_ledger WHERE singleton AND target_id = $1 AND source_project = $2 AND row_count > 0 AND completed_at > 0", strings.ReplaceAll(schema, "\"", "\"\""))
		if qErr := pool.QueryRow(ctx, query, deploymentTargetID, cutoverSource).Scan(&ok); qErr != nil || ok != 1 {
			return platformstate.MigrationResult{}, fmt.Errorf("no completed platform state import for %s", deploymentTargetID)
		}
	}
	if err := checkPrewarmUpgrade(ctx, pool, schema); err != nil {
		return platformstate.MigrationResult{}, err
	}
	return platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{
		Schema:             schema,
		DeploymentTargetID: deploymentTargetID,
		RuntimeRole:        strings.TrimSpace(env["PLATFORM_DB_RUNTIME_USER"]),
	})
}

type Runtime struct {
	metrics       *adminapi.MetricsRegistry
	server        *adminapi.Server
	elector       *leader.Elector
	store         *platformstate.Store
	ownsStore     bool
	loopsMu       sync.Mutex
	loopCancel    context.CancelFunc
	loopRunner    *loops.BackgroundLoopRunner
	loopPoller    *heartbeat.Poller
	loopStopWatch func()
	log           func(string)
	doneCh        chan struct{}
	shutdownOnce  sync.Once
	shutdownErr   error
}

// Keep the injectable string sink used by tests and the leader elector, but
// preserve the top-level fields of controller-generated event records.
func controllerLog(logger *servicelogger.Logger) func(string) {
	return func(line string) {
		var fields servicelogger.Fields
		if strings.HasPrefix(line, "{") && json.Unmarshal([]byte(line), &fields) == nil && strings.HasPrefix(textField(fields, "schema"), "octogee.") {
			message := valueOr(textField(fields, "message"), textField(fields, "recordType"))
			switch {
			case fields["severity"] == "ERROR" || fields["recordType"] == "operation_stall":
				logger.Error(message, fields)
			case fields["severity"] == "WARNING" || fields["severity"] == "WARN":
				logger.Warn(message, fields)
			default:
				logger.Info(message, fields)
			}
			return
		}
		switch {
		case strings.HasPrefix(line, "[glm-controller] failed "), strings.HasPrefix(line, "[glm-controller] http server error:"), strings.HasPrefix(line, "[glm-controller] shutdown:"), strings.HasPrefix(line, "record platform release:"), strings.HasPrefix(line, "[leader-election] lease release failed"), strings.HasPrefix(line, "[leader-election] tick error"), strings.HasPrefix(line, "[retire-gateway]"):
			logger.Error(line)
		case strings.HasPrefix(line, "[glm-controller] ⚠"), strings.HasPrefix(line, "[glm-controller] skipping DB-backed"):
			logger.Warn(line)
		default:
			logger.Info(line)
		}
	}
}

func Start(ctx context.Context, opts Options) (*Runtime, error) {
	env := opts.Env
	if env == nil {
		env = envMapFromOS()
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := servicelogger.New("glm-controller")
	logFn := opts.Log
	if logFn == nil {
		logFn = controllerLog(logger)
	}

	namespace := namespaceFor(env)
	gatewayNamespace := GatewayNamespaceFor(env)
	target, authority, err := deploymentAuthority(env, namespace)
	if err != nil {
		return nil, err
	}
	releaseEnv, clusterName := target.Environment, target.ClusterName
	fleet, err := newFleetPool(target, env[fleetConfigEnv])
	if err != nil {
		return nil, err
	}
	cells, err := operatorCells(env)
	if err != nil {
		return nil, err
	}
	var platformArtifact map[string]any
	if env["PLATFORM_GATEWAY_IMAGE_REPOSITORY"] != "" || opts.Store == nil {
		platformArtifact, err = artifact(env["PLATFORM_GATEWAY_IMAGE_REPOSITORY"], env["PLATFORM_GATEWAY_IMAGE_TAG"], env["PLATFORM_GATEWAY_BUILDER_IMAGE_TAG"], env["PLATFORM_GATEWAY_EDGE_IMAGE_REPOSITORY"], env["PLATFORM_GATEWAY_EDGE_IMAGE_TAG"], env["OPENCLAW_FORK_SHA"])
		if err != nil {
			return nil, err
		}
	}
	store := opts.Store
	ownsStore := false
	if store == nil {
		opened, err := openStoreFromEnv(ctx, env, "glm-controller")
		if err != nil {
			return nil, fmt.Errorf("connect platform state store: %w", err)
		}
		store = opened
		ownsStore = true
	}

	// Runtime cannot read the migration ledger. Check the validated table
	// contract before any worker relies on a persisted lease or receipt.
	if pool := store.Pool(); pool != nil {
		var one int
		if err := pool.QueryRow(ctx, `SELECT 1 FROM pg_catalog.pg_constraint c
			JOIN pg_catalog.pg_class r ON r.oid = c.conrelid
			JOIN pg_catalog.pg_namespace n ON n.oid = r.relnamespace
			WHERE n.nspname = $1 AND c.convalidated AND (r.relname, c.conname, c.contype) IN (
				('migration_transfer_tasks', 'gateway_transfer_lease', 'c'),
				('gateways', 'gateway_allocation_owner', 'c'),
				('users', 'users_assignment_fk', 'f'))
			HAVING count(*) = 3`, store.Schema()).Scan(&one); err != nil {
			if ownsStore {
				store.Close()
			}
			return nil, fmt.Errorf("gateway ownership and transfer lease constraints must be validated before controller startup (migration 46): %w", err)
		}
	}

	usage := opts.UsageLedger
	if usage == nil && store.Pool() != nil {
		schema := strings.TrimSpace(env["PLATFORM_STATE_SCHEMA"])
		if schema == "" {
			schema = platformstate.DefaultSchema
		}
		usage = usageledger.NewPostgresUsageLedger(store.Pool(), schema)
	}

	k8sClient := opts.K8sClient
	if k8sClient == nil {
		if cfg, cfgErr := kube.InClusterConfigFromEnv(""); cfgErr == nil {
			if tr, trErr := kube.NewInClusterTransport(cfg); trErr == nil {
				ns := cfg.Namespace
				if ns == "" {
					ns = namespace
				}
				k8sClient = kube.NewClient(ns, tr)
			}
		}
	}

	gatewayK8sClient := k8sClient
	if k8sClient != nil && gatewayNamespace != "" && gatewayNamespace != namespace && k8sClient.Namespace != gatewayNamespace {
		gatewayK8sClient = kube.NewClient(gatewayNamespace, k8sClient.Transport)
	}

	var informerCache *kube.FleetInformerCache
	if gatewayK8sClient != nil {
		informerCache = kube.NewFleetInformerCache(gatewayK8sClient, nowFn)
	}

	metrics := adminapi.NewMetricsRegistry()
	var allowedOrigins []string
	if rawOrigins := strings.TrimSpace(env["PUBLIC_APP_ORIGINS"]); rawOrigins != "" {
		parsed, err := adminapi.ParsePublicAppOrigins(rawOrigins)
		if err != nil {
			if ownsStore {
				store.Close()
			}
			return nil, err
		}
		allowedOrigins = parsed
	}
	allowLocal := env["OCTOGEE_ALLOW_LOCAL_ORIGINS"] == "true"

	identity, err := adminapi.IdentityFromEnvironment(env, nil, nowFn)
	if err != nil && opts.AdminServer == nil {
		if strings.TrimSpace(env["INTERNAL_SERVICE_KEY"]) == "" {
			logFn("[glm-controller] ⚠ admin identity warning: " + err.Error())
		}
	}

	provisioning, err := provisioningsync.New(store, env)
	if err != nil {
		if ownsStore {
			store.Close()
		}
		return nil, err
	}
	var provisioningClient adminapi.UserProvisioningClient
	var releaseKeys convergence.GatewayGitKeyReleaser
	if provisioning != nil {
		provisioningClient = provisioning
		releaseKeys = provisioning
	}
	readSizingKey, err := productpolicy.SizingKeysFromEnv(env)
	if err != nil {
		if ownsStore {
			store.Close()
		}
		return nil, err
	}
	var reviewProduct func(context.Context, string) (bool, error)
	var reviewOpenShellProduct func(context.Context, string) (bool, error)
	var reviewSleepCaller func(context.Context, string) (k8sauth.ReviewResult, error)
	if k8sClient != nil {
		reviewer := k8sauth.NewKubernetesTokenReviewer(k8sauth.KubernetesTokenReviewerOptions{
			Audience: "octogee-builder-owner-rebuild",
		})
		reviewProduct = adminapi.NewBuilderOwnerProductReview(namespace, reviewer)

		osAudience := strings.TrimSpace(env["OCTOGEE_BUILDER_OPENSHELL_SA_AUDIENCE"])
		if osAudience == "" {
			osAudience = adminapi.DefaultBuilderOwnerOpenShellAudience
		}
		osReviewer := k8sauth.NewKubernetesTokenReviewer(k8sauth.KubernetesTokenReviewerOptions{
			Audience: osAudience,
		})
		reviewOpenShellProduct = adminapi.NewBuilderOwnerOpenShellReview(namespace, osAudience, osReviewer)

		sleepReviewer := k8sauth.NewKubernetesTokenReviewer(k8sauth.KubernetesTokenReviewerOptions{
			Audience: adminapi.SleepControlAudience,
		})
		reviewSleepCaller = adminapi.NewSleepCallerReview(sleepReviewer)
	}
	openShellDefaultImage := strings.TrimSpace(env[builderOpenShellDefaultImageEnv])
	if openShellDefaultImage == "" {
		openShellDefaultImage = strings.TrimSpace(env[builderOpenShellImageEnv])
	}

	var diagBatch func(context.Context, []string) (map[string]kube.GatewayPodDiagnostics, error)
	if informerCache != nil {
		diagBatch = func(ctx context.Context, ids []string) (map[string]kube.GatewayPodDiagnostics, error) {
			out := make(map[string]kube.GatewayPodDiagnostics, len(ids))
			multiNS := gatewayNamespace != "" && gatewayNamespace != namespace
			for _, id := range ids {
				if diag, ok := informerCache.ReadGatewayPodDiagnostics(id); ok && diag != nil {
					if multiNS && diag.TotalPods == 0 && diag.Status == kube.PodStatusMissing && k8sClient != nil {
						if legacy, err := k8sClient.ObserveGatewayPodsInNamespace(ctx, namespace, id); err == nil && (legacy.TotalPods > 0 || legacy.Status != kube.PodStatusMissing) {
							out[id] = legacy
							continue
						}
					}
					out[id] = *diag
				}
			}
			return out, nil
		}
	}

	leaderCfg := leader.ConfigFromEnv(env, namespace)
	startedAtMs := nowFn().UnixMilli()
	chartPath := strings.TrimSpace(env["GATEWAY_CHART"])
	if chartPath == "" {
		chartPath = defaultGatewayChart
	}
	chartFP := "unknown"
	if fp, fpErr := helm.ComputeChartFingerprint(chartPath); fpErr == nil {
		chartFP = fp
	}
	authEnsurer := &kube.AuthSecretEnsurer{Client: k8sClient}
	sharedSecrets := &kube.SharedGatewaySecretsEnsurer{Client: k8sClient}
	var registerTurnKey func(context.Context, string, string, string, string) error
	var inspectTurnState func(context.Context, string) (helm.TurnCapabilityGatewayState, error)
	if store != nil {
		registerTurnKey = func(ctx context.Context, gatewayID, expectedGatewayRevision, pubPEM, kid string) error {
			return registerTurnCapabilityKey(ctx, store, nowFn, gatewayID, expectedGatewayRevision, pubPEM, kid)
		}
		inspectTurnState = func(ctx context.Context, gatewayID string) (helm.TurnCapabilityGatewayState, error) {
			return inspectTurnCapabilityGatewayState(ctx, store, gatewayID)
		}
	}
	helmRunner := helm.NewSubprocessRunner(helm.RunnerDeps{
		AuthEnsurer:                authEnsurer,
		SAEnsurer:                  &kube.ServiceAccountEnsurer{Client: k8sClient},
		SharedSecretsEnsurer:       sharedSecrets,
		RegisterTurnPublicKey:      registerTurnKey,
		InspectTurnCapabilityState: inspectTurnState,
		K8sClient:                  k8sClient,
		K8sCache:                   informerCache,
		Logger:                     logger,
		Now:                        nowFn,
	})
	deployments := &deploymentReconciler{fleet: fleet, routinesDir: "/app/fleet-controller", emit: logFn, releaseEnvironment: releaseEnv, runner: helmRunner, sharedSecrets: sharedSecrets, registerTurnKey: registerTurnKey, inspectTurnState: inspectTurnState, cache: informerCache, store: store, env: env, namespace: namespace, gatewayNamespace: gatewayNamespace, chart: chartPath, chartFP: chartFP, metrics: metrics, logger: logger, now: nowFn}
	if project := env["GATEWAY_COMPUTE_PROJECT_ID"]; project != "" {
		deployments.vm = newControllerGCEVmClient(project, store)
	}
	if provisioning != nil {
		deployments.initializeSharedConfig = provisioning.InitializeSharedSystemConfig
	}
	deployments.registry, _ = authority.(*registryAuthority)
	deployments.k8s = k8sClient
	if k8sClient != nil {
		deployments.apiEgress = kube.NewCachedAPIServerEgressResolver(k8sClient, 5*time.Minute, nowFn).Resolve
	}
	deployments.surge = &surge.SurgeRuntimeClient{PrivateKey: env["FLEET_CONTROLLER_PRIVATE_KEY"], Port: valueOr(env["FLEET_CONTROLLER_PORT"], "3003"), Now: nowFn}
	sleepCfg := sleepdriver.ConfigFromLookup(func(k string) string { return env[k] }).Merge(opts.SleepConfig)
	drv := opts.SleepDriver
	if drv == nil {
		var sleepClient sleepdriver.KubeRESTClient
		var sleepTransport kube.HTTPTransport
		if k8sClient != nil {
			sleepClient = k8sClient
			sleepTransport = k8sClient.Transport
		}
		var drvErr error
		drv, drvErr = sleepdriver.NewFromConfig(sleepCfg, sleepClient, sleepTransport)
		if drvErr != nil {
			if ownsStore {
				store.Close()
			}
			return nil, fmt.Errorf("configure sleep driver: %w", drvErr)
		}
	}
	targetGatewayNS := deployments.gatewayNS()
	if warmDrv, ok := drv.(*sleepdriver.WarmPoolGCSDriver); ok {
		warmDrv.SetControlPlaneNamespace(namespace)
		if store != nil {
			warmDrv.SetLifecycleHooks(
				func(bCtx context.Context, info sleepdriver.WarmPodBindInfo) error {
					return bindWarmPodSlotInStore(bCtx, store, nowFn, info)
				},
				func(fCtx context.Context, gatewayID, slotID, podUID string) error {
					return unbindWarmPodSlotInStore(fCtx, store, gatewayID, slotID, podUID)
				},
			)
		}
	}
	sleepSupervisor := &SupervisorSleepClient{
		PrivateKey: env["FLEET_CONTROLLER_PRIVATE_KEY"],
		Port:       valueOr(env["FLEET_CONTROLLER_PORT"], "3003"),
		Namespace:  targetGatewayNS,
		Now:        nowFn,
	}
	sleepOrchestrator := adminapi.NewSleepWakeOrchestrator(adminapi.SleepWakeOrchestratorDeps{
		Store:          &adminapi.PlatformSleepWakeStore{Store: store},
		Driver:         drv,
		Supervisor:     sleepSupervisor,
		TryLockGateway: deployments.tryGatewayMutation,
		Namespace:      targetGatewayNS,
		OwnerIdentity:  leaderCfg.Identity,
		Now:            nowFn,
		Log:            logFn,
	})
	deployments.sleepDriver = drv
	deployments.vmSleep = sleepSupervisor
	deployments.wakeGateway = func(wCtx context.Context, gatewayID, reason string) error {
		_, _, wErr := sleepOrchestrator.Wake(wCtx, gatewayID, adminapi.WakeRequest{Reason: reason})
		return wErr
	}
	deployments.beforeWrite = deployments.prepareGateway
	deployments.record = deployments.recordDeployment

	rt := &Runtime{
		metrics:   metrics,
		store:     store,
		ownsStore: ownsStore,
		log:       logFn,
		doneCh:    make(chan struct{}),
	}

	registerLeaderLoops := func(leaderCtx context.Context) {
		rt.stopLeaderLoops()
		if leaderCtx.Err() != nil {
			return
		}
		if store == nil || store.Pool() == nil {
			logFn("[glm-controller] skipping DB-backed leader background loops without PostgreSQL pool")
			return
		}
		leadershipStartedAt := nowFn().UnixMilli()
		if platformArtifact != nil {
			var source *string
			if s := textField(platformArtifact, "openclawSourceSha"); s != "" {
				source = &s
			}
			if err := store.ControllerState.PutPlatformRelease(leaderCtx, platformstate.PlatformReleaseRecord{SchemaVersion: 1, PayloadHash: helm.CanonicalFingerprint(platformArtifact), ImageTag: textField(platformArtifact, "imageTag"), OpenClawSourceSHA: source, WrittenAt: leadershipStartedAt}); err != nil {
				logFn("record platform release: " + err.Error())
				return
			}
		}
		if _, err := loops.ResumeOrphanedOperations(leaderCtx, loops.ResumeOrphanedDeps{
			Store:               store,
			ControllerStartedAt: leadershipStartedAt,
			Now:                 nowFn,
			Logger:              logger,
		}); err != nil {
			logFn("[glm-controller] failed to recover orphaned operations: " + err.Error())
		}

		idleSleepMs := sleepCfg.IdleMs
		if idleSleepMs <= 0 {
			idleSleepMs = int64(parsePositiveDurationMs(env, "SLEEP_IDLE_MS", time.Duration(loops.DefaultIdleSleepMs)*time.Millisecond) / time.Millisecond)
		}
		var reaperKubeClient sleepdriver.KubeRESTClient
		if k8sClient != nil {
			reaperKubeClient = k8sClient
		}
		sleepReaper := loops.NewSleepReaper(loops.SleepReaperDeps{
			Store:          &loops.PlatformSleepReaperStore{Store: store},
			Driver:         drv,
			KubeClient:     reaperKubeClient,
			Supervisor:     sleepSupervisor,
			WakeGateway:    deployments.wakeGateway,
			TryLockGateway: deployments.tryGatewayMutation,
			Namespace:      targetGatewayNS,
			OwnerIdentity:  leaderCfg.Identity,
			IdleSleepMs:    idleSleepMs,
			Now:            nowFn,
			Logger:         logger,
		})
		if _, err := sleepReaper.RunExpiredTransitionReaperTick(leaderCtx); err != nil {
			logFn("[glm-controller] failed to reap expired sleep transitions on leader startup: " + err.Error())
		}

		runner := loops.NewBackgroundLoopRunner(logger)
		if fleet != nil {
			_ = runner.Register(loops.BackgroundLoopSpec{Name: "openshell-workspaces", Interval: 15 * time.Second, Tick: deployments.fleetTick})
		}
		deployments.wakeOperations = func() {
			runner.Trigger("journal-operations")
		}
		if k8sClient != nil && informerCache != nil {
			_ = runner.Register(loops.BackgroundLoopSpec{Name: "isolated-pod-blocker", Interval: time.Minute, Tick: deployments.observePodBlockers})
			_ = runner.Register(loops.BackgroundLoopSpec{Name: "shared-state-store-cleanup", Interval: 10 * time.Minute, Tick: deployments.sharedStateCleanup(logFn).tick})
			observer := newDisruptionObserver(deployments, metrics, clusterName, logFn)
			observer.onDisruption = func() {
				runner.Trigger("convergence-reconcile")
				runner.Trigger("journal-operations")
			}
			_ = runner.Register(loops.BackgroundLoopSpec{Name: "disruption-observer", Interval: parsePositiveDurationMs(env, "DISRUPTION_OBSERVER_MS", 15*time.Second), Tick: observer.tick})
		}
		sweep := &gitHolderSweep{host: deployments.cleanupGit, live: deployments.liveGitHolders, mode: env["GITEA_GATEWAY_KEY_GC_MODE"], now: nowFn, log: logFn}
		if provisioning != nil {
			sweep.service = provisioning
		}
		_ = runner.Register(loops.BackgroundLoopSpec{Name: "git-key-holders", Interval: time.Minute, Tick: sweep.tick})
		if provisioning != nil {
			_ = runner.Register(loops.BackgroundLoopSpec{Name: "provisioning-sync", Interval: 5 * time.Second, Tick: func(ctx context.Context) error {
				return loops.Retrying(provisioning.Run(ctx))
			}})
		}
		recovery := &adminapi.ServerDeps{Store: store, Now: nowFn, StrandedSourceRPC: deployments.strandedSourceRPC}
		_ = runner.Register(loops.BackgroundLoopSpec{Name: "stranded-source-retry", Interval: time.Minute, Tick: recovery.RetryStrandedSources(loops.NewStrandedSourceTracker())})
		_ = runner.Register(loops.BackgroundLoopSpec{Name: "scheduler-handoff-release", Interval: time.Minute, Tick: func(ctx context.Context) error { return migration.ReconcileSchedulerHolds(ctx, store, nowFn) }})
		_ = runner.Register(loops.BackgroundLoopSpec{Name: "native-return-hold-reaper", Interval: time.Minute, Tick: deployments.releaseNativeHolds})
		_ = runner.Register(loops.BackgroundLoopSpec{Name: "journal-operations", Interval: 5 * time.Second, Tick: deployments.operationTick})
		poller := heartbeat.NewPoller(deployments.heartbeatDeps(logger))
		_ = runner.Register(loops.BackgroundLoopSpec{
			Name:     "heartbeat-poller",
			Interval: parsePositiveDurationMs(env, "HEARTBEAT_POLL_MS", defaultHeartbeatPollInterval),
			Tick: func(tCtx context.Context) error {
				return poller.PollOnce(tCtx)
			},
		})
		pendingHelm := pendingReleases{}
		_ = runner.Register(loops.BackgroundLoopSpec{
			Name:     "convergence-reconcile",
			Interval: parsePositiveDurationMs(env, "RECONCILE_INTERVAL_MS", defaultReconcileInterval),
			Tick: func(tCtx context.Context) error {
				tickErr := deployments.tick(tCtx, pendingHelm, metrics, logger)
				if tickErr == nil {
					tickErr = runConvergenceHealthTick(tCtx, store, metrics, informerCache)
				}
				metrics.RecordReconcile(tickErr == nil, nowFn().UnixMilli())
				return tickErr
			},
		})
		_ = runner.Register(loops.BackgroundLoopSpec{Name: "operation-stall", Interval: time.Minute, Tick: func(ctx context.Context) error { return deployments.observeStalls(ctx, metrics) }})
		_ = runner.Register(loops.BackgroundLoopSpec{
			Name:     "stuck-op-reaper",
			Interval: defaultReaperInterval,
			Tick: func(tCtx context.Context) error {
				_, rErr := loops.RunStuckOpReaperTick(tCtx, loops.ReaperDeps{
					Store:         store,
					Now:           nowFn,
					Logger:        logger,
					SkipOperation: deployments.isOperationInFlight,
				})
				return rErr
			},
		})
		_ = runner.Register(loops.BackgroundLoopSpec{
			Name:     "sleep-transition-reaper",
			Interval: parsePositiveDurationMs(env, "SLEEP_TRANSITION_REAPER_MS", 30*time.Second),
			Tick: func(tCtx context.Context) error {
				_, rErr := sleepReaper.RunExpiredTransitionReaperTick(tCtx)
				return rErr
			},
		})
		_ = runner.Register(loops.BackgroundLoopSpec{
			Name:     "sleep-due-wakes",
			Interval: parsePositiveDurationMs(env, "SLEEP_DUE_WAKE_POLL_MS", 15*time.Second),
			Tick: func(tCtx context.Context) error {
				_, wErr := sleepReaper.RunDueScheduledWakesTick(tCtx)
				return wErr
			},
		})
		if !sleepdriver.IsNoop(drv) {
			_ = runner.Register(loops.BackgroundLoopSpec{
				Name:     "sleep-idle-reaper",
				Interval: parsePositiveDurationMs(env, "SLEEP_IDLE_REAPER_MS", 30*time.Second),
				Tick: func(tCtx context.Context) error {
					_, iErr := sleepReaper.RunIdleSleepTick(tCtx)
					return iErr
				},
			})
		}
		if drv.Name() == sleepdriver.WarmPoolGCSDriverName && k8sClient != nil {
			if targetReplicas := loops.ParseWarmPoolReplicas(env); targetReplicas > 0 {
				warmPoolCtrl := loops.NewWarmPoolController(loops.WarmPoolConfig{
					Client:                deployments.k8sForNamespace(targetGatewayNS),
					Namespace:             targetGatewayNS,
					ControlPlaneNamespace: namespace,
					SharedSecretsEnsurer:  sharedSecrets,
					ChartPath:             chartPath,
					ReleaseEnvironment:    releaseEnv,
					TargetReplicas:        targetReplicas,
					Env:                   env,
					Logger:                logger,
					Now:                   nowFn,
					ResolveCurrentImages: func(rCtx context.Context) (string, string, error) {
						return resolveCurrentWarmPoolImages(rCtx, store, platformArtifact)
					},
				})
				_ = runner.Register(loops.BackgroundLoopSpec{
					Name:     "warm-pool-s",
					Interval: parsePositiveDurationMs(env, "WARM_POOL_RECONCILE_MS", loops.DefaultWarmPoolReconcilePeriod),
					Tick: func(tCtx context.Context) error {
						_, wErr := warmPoolCtrl.ReconcileOnce(tCtx)
						return wErr
					},
				})
			}
		}
		_ = runner.Register(loops.BackgroundLoopSpec{
			Name:     "retired-shared-gateway-sweep",
			Interval: defaultRetirementSweepInterval,
			Tick: func(tCtx context.Context) error {
				_, _, sErr := convergence.SweepRetiredSharedGateways(tCtx, convergence.RetirementSweepDeps{
					Store:         store,
					IsReapedError: loops.IsReapedOperationError,
					IsDrainError:  convergence.IsRetirementDrain,
					GitKeys:       releaseKeys,
					Logger:        logger,
				})
				return sErr
			},
		})

		loopCtx, loopCancel := context.WithCancel(leaderCtx)
		if startErr := runner.Start(loopCtx); startErr != nil {
			loopCancel()
			logFn("[glm-controller] failed to start leader background loops: " + startErr.Error())
			return
		}
		stopWatch, watchErr := deployments.startGatewayWakeWatcher(loopCtx, platformstate.WatchOptions{})
		if watchErr != nil {
			logFn("[glm-controller] failed to start gateway wake watcher: " + watchErr.Error())
		}
		rt.loopsMu.Lock()
		rt.loopCancel = loopCancel
		rt.loopRunner = runner
		rt.loopPoller = poller
		rt.loopStopWatch = stopWatch
		rt.loopsMu.Unlock()
		logFn("[glm-controller] started leader background loops")
	}

	var elector *leader.Elector
	var leaderStatusFn func() leader.Status
	if leaderCfg.Enabled && k8sClient == nil {
		if ownsStore {
			store.Close()
		}
		return nil, errors.New("Kubernetes client is required for leader election")
	}
	if leaderCfg.Enabled && k8sClient != nil {
		elector = leader.NewElector(leader.ElectorDeps{
			Client:               k8sClient,
			Namespace:            leaderCfg.Namespace,
			LeaseName:            leaderCfg.LeaseName,
			Identity:             leaderCfg.Identity,
			LeaseDurationSeconds: leaderCfg.LeaseDurationSeconds,
			RenewDeadlineSeconds: leaderCfg.RenewDeadlineSeconds,
			RetryPeriod:          leaderCfg.RetryPeriod,
			Now:                  nowFn,
			Log:                  logFn,
			OnStartedLeading:     registerLeaderLoops,
			OnStoppedLeading:     rt.stopLeaderLoops,
		})
		leaderStatusFn = elector.Status
	} else {
		leaderStatusFn = func() leader.Status {
			return leader.Status{
				IsLeader:       true,
				Identity:       leaderCfg.Identity,
				HolderIdentity: leaderCfg.Identity,
				LeaseName:      leaderCfg.LeaseName,
			}
		}
	}
	rt.elector = elector

	if opts.AdminServer != nil {
		rt.server = opts.AdminServer
	} else {
		rateMax := parsePositiveIntEnv(env, "ADMIN_RATE_LIMIT_MAX", adminapi.DefaultAdminRateLimitMax)
		// Sign-in is optional when either managed host is not configured.
		signInChat, _ := deployments.cleanupChat()
		signInGit, _ := deployments.cleanupGit()
		rt.server = adminapi.NewServer(adminapi.ServerDeps{
			CheckFreshBuilderRelease:       deployments.checkFreshBuilderRelease,
			CreateUserAccount:              operatorAccounts{store: store, cells: cells, now: nowFn}.create,
			SelectAdmissionCell:            cells.selectCell,
			SignIn:                         adminapi.SignInHosts{Chat: signInChat, Git: signInGit},
			ProvisioningClient:             provisioningClient,
			LogsSource:                     newCloudLogs(target),
			GatewayGitKeys:                 releaseKeys,
			RebuildPreflight:               deployments.surge.RebuildPreflight,
			CheckUncommittedBuilderTarget:  deployments.checkUncommittedBuilderTarget,
			QuarantineOrphanedAgentsRPC:    deployments.quarantineOrphanedAgentsRPC,
			StrandedSourceRPC:              deployments.strandedSourceRPC,
			CleanupRetargetStores:          deployments.cleanupRetargetStores,
			SharedTargetHolds:              deployments.sharedTargetHolds,
			Store:                          store,
			UsageLedger:                    usage,
			Identity:                       identity,
			InternalServiceKey:             strings.TrimSpace(env["INTERNAL_SERVICE_KEY"]),
			Metrics:                        metrics,
			LeaderStatus:                   leaderStatusFn,
			AllowedOrigins:                 allowedOrigins,
			AllowLocalOrigins:              allowLocal,
			AdminRateLimitMax:              rateMax,
			Namespace:                      namespace,
			ReleaseEnvironment:             releaseEnv,
			TestHomeArchiveGrant:           env["GATEWAY_TEST_HOME_ARCHIVE_GRANT"],
			ReleaseAuthority:               authority,
			ListGatewayBuilds:              deployments.registry.listGatewayBuilds,
			GatewayServiceAccount:          strings.TrimSpace(env["GATEWAY_SERVICE_ACCOUNT"]),
			ControllerStartedAt:            startedAtMs,
			PlatformArtifact:               platformArtifact,
			InstalledSharedRelease:         deployments.installedSharedRelease,
			ObserveGatewayPods:             deployments.observeGatewayPods,
			ReadGatewayPodDiagnosticsBatch: diagBatch,
			ReviewBuilderOwnerProduct:      reviewProduct,
			ReviewBuilderOwnerOpenShell:    reviewOpenShellProduct,
			ReviewSleepCaller:              reviewSleepCaller,
			SleepDriver:                    drv,
			SleepSupervisor:                sleepSupervisor,
			SleepOrchestrator:              sleepOrchestrator,
			OpenShellDefaultImage:          openShellDefaultImage,
			ResolveOwnerOpenShell: func(id string, spec map[string]any, now int64) (*helm.OpenShellConfig, bool) {
				if !ownerOpenShellAllowed(env, id) {
					return nil, false
				}
				cfg, err := resolveBuilderOpenShellConfigAt(env, id, env["GATEWAY_VM_SPEC_JSON"], spec, now)
				return cfg, err == nil
			},
			ReadSizingKey: readSizingKey,
			VerifyHome:    deployments.verifyHome,
			ProvisionGatewayAuthSecret: func(ctx context.Context, id, sa string) error {
				if store != nil && store.Pool() != nil {
					if root, rErr := store.Gateways.GetRoot(ctx, id); rErr == nil && root != nil {
						return deployments.prepareGateway(withGatewayNamespace(ctx, targetGatewayNS), *root)
					}
				}
				_, err := authEnsurer.EnsureGatewayAuthSecret(ctx, targetGatewayNS, id, "", "")
				return err
			},
			Log:      logFn,
			Now:      nowFn,
			WakeLoop: rt.triggerLoop,
		})
	}

	shortFP := chartFP
	if len(shortFP) > 12 {
		shortFP = shortFP[:12]
	}
	logFn(fmt.Sprintf("[glm-controller] boot sha=%s oc=%s namespace=%s gatewayNamespace=%s gatewayChart=%s chartFingerprint=%s sleepDriver=%s",
		valueOr(env["BUILD_SHA"], "unknown"),
		valueOr(env["OPENCLAW_VERSION"], "n/a"),
		namespace,
		gatewayNamespace,
		filepath.Base(chartPath),
		shortFP,
		drv.Name(),
	))

	httpPort := parsePositiveIntEnv(env, "HTTP_PORT", defaultHTTPPort)
	if !opts.DisableListening {
		addr := fmt.Sprintf(":%d", httpPort)
		go func() {
			if err := rt.server.ListenAndServe(addr); err != nil {
				logFn("[glm-controller] http server error: " + err.Error())
			}
		}()
	}

	if elector != nil {
		logFn(fmt.Sprintf("[glm-controller] leader election enabled lease=%s identity=%s duration=%ds renewDeadline=%ds retryPeriod=%s",
			leaderCfg.LeaseName, leaderCfg.Identity, leaderCfg.LeaseDurationSeconds, leaderCfg.RenewDeadlineSeconds, leaderCfg.RetryPeriod))
		elector.Start(ctx)
	} else {
		registerLeaderLoops(ctx)
	}

	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := rt.Shutdown(shutCtx); err != nil {
			logFn("[glm-controller] shutdown: " + err.Error())
		}
	}()

	return rt, nil
}

func (rt *Runtime) Wait() {
	<-rt.doneCh
}

func (rt *Runtime) Server() *adminapi.Server {
	return rt.server
}

func (rt *Runtime) triggerLoop(name string) {
	rt.loopsMu.Lock()
	runner := rt.loopRunner
	rt.loopsMu.Unlock()
	if runner != nil {
		runner.Trigger(name)
	}
}

func (rt *Runtime) stopLeaderLoops() {
	rt.loopsMu.Lock()
	cancel := rt.loopCancel
	runner := rt.loopRunner
	poller := rt.loopPoller
	stopWatch := rt.loopStopWatch
	rt.loopCancel = nil
	rt.loopRunner = nil
	rt.loopPoller = nil
	rt.loopStopWatch = nil
	rt.loopsMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if stopWatch != nil {
		stopWatch()
	}
	if runner != nil {
		runner.Stop()
	}
	if poller != nil {
		poller.WaitBackgroundEvictions()
	}
	// Stop waits for the writers. A former leader must no longer advertise
	// the previous fleet snapshot or last successful sweep.
	if rt.metrics != nil {
		rt.metrics.ClearLeaderGauges()
	}
}

// Shutdown starts one drain. A caller timing out must not close the store
// under live writers, publish completion, or prevent another caller waiting.
func (rt *Runtime) Shutdown(ctx context.Context) error {
	rt.shutdownOnce.Do(func() { go rt.drain() })
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-rt.doneCh:
		return rt.shutdownErr
	}
}

func (rt *Runtime) drain() {
	defer close(rt.doneCh)
	if rt.server != nil {
		rt.shutdownErr = rt.server.Shutdown(context.Background())
	}
	if rt.elector != nil {
		rt.shutdownErr = errors.Join(rt.shutdownErr, rt.elector.Stop(context.Background()))
	} else {
		rt.stopLeaderLoops()
	}
	if rt.ownsStore && rt.store != nil {
		rt.store.Close()
	}
}

func (d *deploymentReconciler) discoverGatewayNamespaces(ctx context.Context) map[string]string {
	namespaces := d.gatewayNamespaces()
	if len(namespaces) <= 1 {
		return nil
	}
	out := map[string]string{}
	if d.runner != nil {
		if deployed, conflicts, err := d.readDeployedInstances(ctx); err == nil {
			for id, inst := range deployed {
				if conflicts[id] == nil {
					out[id] = d.targetNamespaceFor(&inst)
				}
			}
		}
	}
	if d.k8s != nil {
		podNS := map[string]string{}
		ambiguous := map[string]bool{}
		for _, ns := range namespaces {
			list, err := d.k8s.ListResources(ctx, "v1", "Pod", ns, "app=octogee-gateway")
			if err != nil || list == nil {
				continue
			}
			for _, p := range list.Items {
				id := valueOr(p.Metadata.Labels["gateway-id"], p.Metadata.Labels["octogee.io/gateway-id"])
				if id == "" {
					continue
				}
				if prev, ok := podNS[id]; ok && prev != ns {
					ambiguous[id] = true
				} else {
					podNS[id] = ns
				}
			}
		}
		for id, ns := range podNS {
			if !ambiguous[id] && out[id] == "" {
				out[id] = ns
			}
		}
	}
	return out
}

func filterHeartbeatGatewayIDs(roots []platformstate.GatewayRoot, runtimes []platformstate.FleetRegistryRecord, sleepStates []platformstate.GatewaySleepState) ([]string, map[string]platformstate.FleetRegistryRecord, map[string]bool) {
	records := make(map[string]platformstate.FleetRegistryRecord, len(runtimes))
	for _, rec := range runtimes {
		records[rec.GatewayID] = rec
	}
	sleepByID := make(map[string]string, len(sleepStates))
	for _, ss := range sleepStates {
		sleepByID[ss.GatewayID] = ss.SleepState
	}
	isolated := make(map[string]bool)
	var ids []string
	for _, root := range roots {
		if ss := sleepByID[root.GatewayID]; ss == platformstate.SleepStateSleeping || ss == platformstate.SleepStateSleepingPrep {
			continue
		}
		if rec, ok := records[root.GatewayID]; ok && rec.Lifecycle != "retired" && (root.DesiredStatus == "running" || root.DesiredStatus == "draining") {
			isolated[root.GatewayID] = root.GatewayClass == "isolated"
			ids = append(ids, root.GatewayID)
		}
	}
	return ids, records, isolated
}

func (d *deploymentReconciler) heartbeatDeps(logger *servicelogger.Logger) heartbeat.PollerDeps {
	store, nowFn := d.store, d.now
	port := valueOr(d.env["FLEET_CONTROLLER_PORT"], "3003")
	var records map[string]platformstate.FleetRegistryRecord
	var isolated map[string]bool
	var skipped skippedHeartbeats
	var nsMu sync.RWMutex
	var gatewayNSByID map[string]string
	resolveNS := func(id string) string {
		nsMu.RLock()
		ns := gatewayNSByID[id]
		nsMu.RUnlock()
		if ns != "" {
			return ns
		}
		return d.gatewayNS()
	}
	client := &heartbeat.FleetStateClient{PrivateKey: d.env["FLEET_CONTROLLER_PRIVATE_KEY"], ResolveBaseURL: func(id string) string { return fleetURL(records[id], resolveNS(id), port) }, Logger: logger, Now: nowFn}
	client.WakeCoach = func(id string) (string, string) {
		rt := records[id]
		if slug := wakeCoachSlug(rt); isolated[id] && slug != "" {
			// Never join an in-flight probe for a prior assignment or mount.
			return slug, fmt.Sprintf("%x", sha256.Sum256([]byte(rt.WakeAssignment+":"+rt.WakeGeneration())))
		}
		return "", ""
	}
	return heartbeat.PollerDeps{
		ListGatewayIDs: func(ctx context.Context) ([]string, error) {
			roots, err := store.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{})
			if err != nil {
				return nil, err
			}
			runtimes, err := store.FleetRegistry.List(ctx, "")
			if err != nil {
				return nil, err
			}
			discoveredNS := d.discoverGatewayNamespaces(ctx)
			nsMu.Lock()
			gatewayNSByID = discoveredNS
			nsMu.Unlock()
			var sleepStates []platformstate.GatewaySleepState
			if store.SleepState != nil {
				sleepStates, err = store.SleepState.List(ctx)
				if err != nil {
					return nil, err
				}
			}
			var ids []string
			ids, records, isolated = filterHeartbeatGatewayIDs(roots, runtimes, sleepStates)
			return ids, nil
		},
		FetchFleetState: client.FetchFleetState,
		OwnsEviction:    func(_ context.Context, id string) (bool, error) { return isolated[id], nil },
		EvictSlug:       d.evictDeparted,
		WriteHeartbeat: func(ctx context.Context, id string, rec heartbeat.GatewayHeartbeatRecord) error {
			ns := resolveNS(id)
			report := heartbeatReport(id, ns, rec)
			if runtime := records[id]; value(runtime.Runtime) == "gce-vm" {
				report["internalUrl"] = fleetURL(runtime, ns, "18789")
				if isolated[id] {
					now := nowFn().UnixMilli()
					recordWakeCoach(report, runtime, rec, now)
					if runtime.Lifecycle == "provisioning" && runtime.WakeAssignment == "" && runtime.VMInstance["firstOperatorHome"] != nil {
						// Preserve negative evidence too. Heartbeats are deep merged.
						report["emptyPrelaunchRoster"] = rec.EmptyRoster && !rec.HasAssignment && rec.CoachMount == "" &&
							heldPrelaunchReport(report, number(runtime.VM["startedAt"]), now, false)
					}
				}
			}
			rt := records[id]
			// Even an identical legacy response must refresh a heartbeat
			// that predates this boot or came from a nonparticipating writer.
			_, gated := report["coachReadyForBoot"]
			fresh := rt.WakeReceiptCurrent() && number(rt.Heartbeat["lastHeartbeatAt"]) >= number(rt.VM["startedAt"])
			// An assigned guest reporting no mount can race a confirmation
			// even if it was empty at poll start. Fence that observation in
			// the database. Idle unassigned guests retain normal deduplication.
			if empty, prelaunch := report["emptyPrelaunchRoster"].(bool); prelaunch && (!empty || !currentEmptyPrelaunch(rt.Heartbeat)) {
				// A negative sample can overlap an empty poll even if the
				// roster was already occupied when we began.
				fresh = false
			}
			unmounted := gated && rt.HasWakeOwner() && rec.HasAssignment && len(rec.MountedCustomers) == 0
			if !unmounted && (!gated || fresh) && sameHeartbeat(rt.Heartbeat, report, nowFn().UnixMilli()) {
				return nil
			}
			before, after := rt.Heartbeat, report
			var result error
			if gated {
				written, err := store.RecordWakeHeartbeat(ctx, rt, report)
				if err != nil {
					return err
				}
				if written.Skipped != "" {
					skipped.log(logger, id, written.Skipped, nowFn())
					return heartbeat.ErrObservationSuperseded
				}
				// A replay can revoke readiness on top of a newer heartbeat.
				// Notify on the committed transition, not the poll snapshot.
				before, after = written.Before, written.After
				if written.RevocationOnly {
					result = heartbeat.ErrObservationSuperseded
				}
			} else if err := store.FleetRegistry.RecordHeartbeat(ctx, id, report); err != nil {
				return err
			}
			if heartbeatWakeKey(before) != heartbeatWakeKey(after) {
				d.notifyGatewayTransition(ctx, id)
			}
			return result
		},
		ReadAssignedSlugs: store.Users.ListSlugsByGateway,
		ListActiveMigrations: func(ctx context.Context) ([]heartbeat.ActiveMigrationSource, error) {
			ops, err := store.Journal.ListOperationsByKind(ctx, "migrate-user", "pending", "running")
			if err != nil {
				return nil, err
			}
			var out []heartbeat.ActiveMigrationSource
			for _, op := range ops {
				out = append(out, heartbeat.ActiveMigrationSource{
					FromGatewayID: textField(op.Input, "fromGatewayId"),
					ToGatewayID:   textField(op.Input, "toGatewayId"),
				})
			}
			return out, nil
		},
		Logger: logger,
	}
}

// vmDiskSample accepts only the observation belonging to the current VM.
// Preserve its observation time so stale reports still trigger the alert.
func vmDiskSample(rt platformstate.FleetRegistryRecord) (adminapi.VMDiskUsageSample, bool) {
	var sample adminapi.VMDiskUsageSample
	id, _ := rt.VM["instanceId"].(string)
	if rt.Runtime == nil || *rt.Runtime != "gce-vm" || rt.VM["status"] != "RUNNING" || id == "" || rt.VMDisk["instanceId"] != id {
		return sample, false
	}
	// The registry decodes JSONB numbers as float64. Missing free space
	// must never be interpreted as a full disk.
	size, hasSize := rt.VMDisk["sizeBytes"].(float64)
	free, hasFree := rt.VMDisk["freeBytes"].(float64)
	observed, hasTime := rt.VMDisk["observedAt"].(float64)
	if !hasSize || !hasFree || !hasTime || size <= 0 || size > 1<<53-1 || free < 0 || free > size ||
		size != float64(int64(size)) || free != float64(int64(free)) || observed != float64(int64(observed)) {
		return sample, false
	}
	sample = adminapi.VMDiskUsageSample{GatewayID: rt.GatewayID, SizeBytes: int64(size), FreeBytes: int64(free), ObservedAt: int64(observed)}
	// Agents on older images report the home disk alone.
	bootSize, _ := rt.VMDisk["bootSizeBytes"].(float64)
	bootFree, _ := rt.VMDisk["bootFreeBytes"].(float64)
	if bootSize > 0 && bootSize <= 1<<53-1 && bootFree >= 0 && bootFree <= bootSize && bootSize == float64(int64(bootSize)) && bootFree == float64(int64(bootFree)) {
		sample.BootSizeBytes, sample.BootFreeBytes = int64(bootSize), int64(bootFree)
	}
	return sample, true
}

func runConvergenceHealthTick(ctx context.Context, store *platformstate.Store, metrics *adminapi.MetricsRegistry, cache *kube.FleetInformerCache) error {
	roots, err := store.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{})
	if err != nil {
		return err
	}
	runtimes, err := store.FleetRegistry.List(ctx, "")
	if err != nil {
		return err
	}
	sleepByID := map[string]string{}
	if store.SleepState != nil {
		sleepRows, sErr := store.SleepState.List(ctx)
		if sErr != nil {
			return sErr
		}
		for _, ss := range sleepRows {
			sleepByID[ss.GatewayID] = ss.SleepState
		}
	}
	rtByID := map[string]platformstate.FleetRegistryRecord{}
	var disks []adminapi.VMDiskUsageSample
	for _, rt := range runtimes {
		rtByID[rt.GatewayID] = rt
		if sample, ok := vmDiskSample(rt); ok {
			disks = append(disks, sample)
		}
	}
	// Replace the entire series set, including when the last VM stops.
	metrics.RecordVMDiskUsage(disks)
	var samples []adminapi.GatewayHealthSample
	for _, root := range roots {
		if root.DesiredStatus != "running" || cache == nil || !cache.HasSynced() {
			continue
		}
		// Sleeping and waking gateways intentionally have 0 replicas while
		// managed by the sleep driver; suppress false outage alerting.
		if ss := sleepByID[root.GatewayID]; ss == platformstate.SleepStateSleeping || ss == platformstate.SleepStateWaking {
			continue
		}
		// A VM has no deployment. A missing Deployment after a successful
		// sync means zero replicas, including when the registry says serving.
		runtime := value(rtByID[root.GatewayID].Runtime)
		if runtime != "cluster" && !(runtime == "" && root.GatewayClass == "shared") {
			continue
		}
		_, avail, _, depOK := cache.ReadDeploymentReplicas("octogee-gateway-" + root.GatewayID)
		if !depOK && root.GatewayClass == "isolated" && value(root.SizingTier) == "s" {
			for _, pod := range cache.ListGatewayPods(root.GatewayID) {
				if pod.Metadata.Labels["octogee.ai/pool-state"] == "claimed" && podConditionReady(pod) {
					avail++
				}
			}
		}
		samples = append(samples, adminapi.GatewayHealthSample{
			GatewayID:           root.GatewayID,
			AvailableReplicas:   avail,
			InitialProvisioning: root.LiveRelease == nil,
		})
	}
	metrics.RecordGatewayHealth(samples)
	return nil
}

func valueOr(v, fallback string) string {
	trimmed := strings.TrimSpace(v)
	if trimmed == "" {
		return fallback
	}
	return trimmed
}

func newControllerGCEVmClient(project string, store *platformstate.Store) *compute.GCEVmClient {
	client := compute.NewGCEVmClient(compute.NewComputeHTTPClient(project, &compute.MetadataTokenProvider{}, nil))
	if store != nil {
		client.Claim = func(ctx context.Context, project, zone, name string, send func(context.Context) error) error {
			return store.WithVMClaim(ctx, project, zone, name, func(ctx context.Context, _ *platformstate.Store) error {
				return send(ctx)
			})
		}
	}
	return client
}

func registerTurnCapabilityKey(ctx context.Context, store *platformstate.Store, nowFn func() time.Time, gatewayID, expectedGatewayRevision, pubPEM, kid string) error {
	if store == nil {
		return nil
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	err := store.Gateways.PutTurnCapabilityKey(ctx, gatewayID, kid, pubPEM, nowFn().UnixMilli(), expectedGatewayRevision)
	if err != nil {
		var missing *platformstate.MissingRecordError
		var stale *platformstate.FenceMismatchError
		if errors.As(err, &missing) || errors.As(err, &stale) {
			return fmt.Errorf("gateway changed during turn capability key registration: %w", err)
		}
		return err
	}
	return nil
}

func inspectTurnCapabilityGatewayState(ctx context.Context, store *platformstate.Store, gatewayID string) (helm.TurnCapabilityGatewayState, error) {
	if store == nil {
		return helm.TurnCapabilityGatewayState{}, errors.New("platformstate store is nil")
	}
	root, err := store.Gateways.GetRoot(ctx, gatewayID)
	if err != nil {
		return helm.TurnCapabilityGatewayState{}, err
	}
	if root == nil {
		return helm.TurnCapabilityGatewayState{GatewayExists: false}, nil
	}
	desired := strings.ToLower(strings.TrimSpace(root.DesiredStatus))
	retiring := root.RetirementClaim != nil || desired == "retiring" || desired == "retired"
	keyRec, err := store.Gateways.GetTurnCapabilityKey(ctx, gatewayID)
	if err != nil {
		return helm.TurnCapabilityGatewayState{}, err
	}
	registeredKID := ""
	if keyRec != nil {
		registeredKID = strings.TrimSpace(keyRec.KID)
	}
	return helm.TurnCapabilityGatewayState{
		GatewayExists:   true,
		GatewayRetiring: retiring,
		RegisteredKeyID: registeredKID,
	}, nil
}

func bindWarmPodSlotInStore(ctx context.Context, store *platformstate.Store, nowFn func() time.Time, info sleepdriver.WarmPodBindInfo) error {
	if store == nil || store.Pool() == nil {
		return nil
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	return store.Transaction(ctx, platformstate.TransactionOptions{Label: "warm-pool.pre-bind"}, func(tx *platformstate.Store) error {
		root, err := tx.Gateways.GetRoot(ctx, info.GatewayID)
		if err != nil {
			return err
		}
		if root == nil {
			return &platformstate.MissingRecordError{Record: platformstate.RecordKey{Aggregate: "gateway", Key: info.GatewayID}}
		}
		if root.DesiredStatus == "retired" || root.RetirementClaim != nil {
			return fmt.Errorf("gateway %s is retiring and cannot bind warm slot %s", info.GatewayID, info.SlotID)
		}
		existingRT, err := tx.FleetRegistry.Get(ctx, info.GatewayID)
		if err != nil {
			return err
		}
		if info.TurnCapabilityKeyID != "" && info.TurnCapabilityPublicKeyPEM != "" {
			if err := tx.Gateways.PutTurnCapabilityKey(ctx, info.GatewayID, info.TurnCapabilityKeyID, info.TurnCapabilityPublicKeyPEM, nowFn().UnixMilli(), root.Revision); err != nil {
				return err
			}
		}
		if existingRT == nil {
			rtRow := initialRegistry(info.GatewayID, nowFn().UnixMilli())
			rtRow["release"] = root.DesiredRelease
			rtRow["lifecycle"] = "serving"
			rtRow["runtime"] = "cluster"
			if err := tx.FleetRegistry.Create(ctx, rtRow); err != nil {
				return err
			}
		}
		nextWriter := map[string]any{}
		if root.EphemeralWriter != nil {
			nextWriter = maps.Clone(root.EphemeralWriter)
		}
		nextWriter["podName"] = info.PodName
		nextWriter["podUid"] = info.PodUID
		nextWriter["warmServiceAccountUid"] = info.ServiceAccountUID
		nextWriter["warmTurnSecretUid"] = info.TurnSecretUID
		nextWriter["warmRelease"] = info.Release
		delete(nextWriter, "exclusion")
		delete(nextWriter, "node")

		patch := map[string]any{
			"ephemeralWriter": nextWriter,
		}
		if strings.TrimSpace(info.ServiceAccountName) != "" {
			patch["serviceAccountName"] = strings.TrimSpace(info.ServiceAccountName)
		}
		return tx.Gateways.PatchRoot(ctx, info.GatewayID, patch, &platformstate.GatewayRootFence{Revision: root.Revision})
	})
}

func unbindWarmPodSlotInStore(ctx context.Context, store *platformstate.Store, gatewayID, slotID, podUID string) error {
	if store == nil || store.Pool() == nil {
		return nil
	}
	return store.Transaction(ctx, platformstate.TransactionOptions{Label: "warm-pool.post-freeze"}, func(tx *platformstate.Store) error {
		root, err := tx.Gateways.GetRoot(ctx, gatewayID)
		if err != nil || root == nil {
			return err
		}
		if slotID == "" || podUID == "" || root.EphemeralWriter["podName"] != sleepdriver.WarmSlotPodPrefix+slotID ||
			root.EphemeralWriter["podUid"] != podUID {
			return errors.New("warm slot changed before unbind")
		}
		defaultSA := helm.ReleaseNameForGateway(gatewayID)
		if value(root.ServiceAccountName) == defaultSA {
			return nil
		}
		return tx.Gateways.PatchRoot(ctx, gatewayID, map[string]any{
			"serviceAccountName": defaultSA,
		}, &platformstate.GatewayRootFence{Revision: root.Revision})
	})
}

func formatWarmImageRef(repo, tag string) string {
	return sleepdriver.FormatImageRef(repo, tag)
}

func resolveCurrentWarmPoolImages(ctx context.Context, store *platformstate.Store, platformArtifact map[string]any) (string, string, error) {
	extract := func(payload map[string]any) (string, string) {
		if payload == nil {
			return "", ""
		}
		var gwImg, edgeImg string
		if profiles, ok := payload["profileImages"].(map[string]any); ok {
			iso, ok := profiles["isolated"].(map[string]any)
			if !ok {
				iso, _ = profiles["builder"].(map[string]any)
			}
			if iso != nil {
				gwImg = formatWarmImageRef(textField(iso, "imageRepository"), textField(iso, "imageTag"))
			}
		}
		if gwImg == "" {
			gwImg = formatWarmImageRef(textField(payload, "imageRepository"), textField(payload, "imageTag"))
		}
		if edge, ok := payload["gatewayEdgeImage"].(map[string]any); ok {
			edgeImg = formatWarmImageRef(textField(edge, "imageRepository"), textField(edge, "imageTag"))
		}
		return gwImg, edgeImg
	}
	var listErr error
	if store != nil && store.Pool() != nil {
		roots, err := store.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{GatewayClass: "shared"})
		if err != nil {
			listErr = err
		} else {
			var bestGW, bestEdge string
			var bestRelCreatedAt, bestRootCreatedAt int64
			var bestGatewayID string
			for _, r := range roots {
				if r.DesiredStatus != "running" || r.LiveRelease == nil || *r.LiveRelease != r.DesiredRelease {
					continue
				}
				rel, err := store.Gateways.GetRelease(ctx, r.GatewayID, r.DesiredRelease)
				if err != nil || rel == nil {
					continue
				}
				gw, edge := extract(rel.Payload)
				if gw == "" || edge == "" {
					continue
				}
				better := bestGW == "" ||
					rel.CreatedAt > bestRelCreatedAt ||
					(rel.CreatedAt == bestRelCreatedAt && r.CreatedAt > bestRootCreatedAt) ||
					(rel.CreatedAt == bestRelCreatedAt && r.CreatedAt == bestRootCreatedAt && r.GatewayID > bestGatewayID)
				if better {
					bestGW, bestEdge = gw, edge
					bestRelCreatedAt, bestRootCreatedAt = rel.CreatedAt, r.CreatedAt
					bestGatewayID = r.GatewayID
				}
			}
			if bestGW != "" && bestEdge != "" {
				return bestGW, bestEdge, nil
			}
		}
	}
	if gw, edge := extract(platformArtifact); gw != "" && edge != "" {
		return gw, edge, nil
	}
	return "", "", listErr
}

package adminapi

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/k8sauth"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/usageledger"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/convergence"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/leader"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/sleepdriver"
)

type ServerDeps struct {
	GatewayGitKeys                 convergence.GatewayGitKeyReleaser
	TestHomeArchiveGrant           string
	SignIn                         SignInHosts
	ObserveGatewayPods             func(context.Context, string) (kube.GatewayPodDiagnostics, error)
	CheckUncommittedBuilderTarget  func(context.Context, string, string, string, string, string) error
	QuarantineOrphanedAgentsRPC    func(context.Context, QuarantineOrphanedAgentsRequest) (map[string]any, error)
	StrandedSourceRPC              StrandedRPC
	CleanupRetargetStores          func(context.Context, RetargetStores, func() error) (map[string]any, error)
	SharedTargetHolds              func(ctx context.Context, gatewayID, podUID, slug string) (bool, error)
	RebuildPreflight               func(context.Context, string, string, map[string]any) (map[string]any, error)
	Store                          *platformstate.Store
	UsageLedger                    *usageledger.PostgresUsageLedger
	Identity                       IdentityProvider
	InternalServiceKey             string
	UserAuthLookup                 UserAuthReader
	Metrics                        *MetricsRegistry
	WatchClient                    WatchClient
	LeaderStatus                   func() leader.Status
	AllowedOrigins                 []string
	AllowLocalOrigins              bool
	AdminRateLimitMax              int
	AdminRateLimitWindow           time.Duration
	FleetEventLinger               time.Duration
	Namespace                      string
	ReleaseEnvironment             string
	GatewayServiceAccount          string
	ControllerStartedAt            int64
	PlatformArtifact               map[string]any
	InstalledSharedRelease         func(context.Context, platformstate.GatewayRoot, platformstate.GatewayRelease) SharedInstallationStatus
	CheckFreshBuilderRelease       func(map[string]any) error
	ReleaseAuthority               ReleaseAuthority
	ListGatewayBuilds              func(ctx context.Context, service string, limit int) ([]GatewayBuildSummary, error)
	ProvisionGatewayAuthSecret     func(ctx context.Context, gatewayID, gatewayServiceAccount string) error
	ReadGatewayPodDiagnosticsBatch func(ctx context.Context, gatewayIDs []string) (map[string]kube.GatewayPodDiagnostics, error)
	ReviewBuilderOwnerProduct      func(ctx context.Context, token string) (bool, error)
	ReviewBuilderOwnerOpenShell    func(ctx context.Context, token string) (bool, error)
	ReviewSleepCaller              func(ctx context.Context, token string) (k8sauth.ReviewResult, error)
	SleepAllowedServiceAccounts    []string
	SleepDriver                    sleepdriver.SandboxSleepDriver
	SleepSupervisor                sleepdriver.SupervisorLifecycleClient
	SleepOrchestrator              *SleepWakeOrchestrator
	SleepTrigger                   func(ctx context.Context, gatewayID, reason string, force bool) (SleepResponse, int, error)
	SleepSSEKeepaliveInterval      time.Duration
	OpenShellDefaultImage          string
	ResolveOwnerOpenShell          func(id string, spec map[string]any, now int64) (*helm.OpenShellConfig, bool)
	ProvisioningClient             UserProvisioningClient
	LogsSource                     LogEntriesSource
	CreateUserAccount              func(ctx context.Context, uid, name, email string) error
	SelectAdmissionCell            func(context.Context, *platformstate.Store) (*string, error)
	Log                            func(string)
	Now                            func() time.Time
	WakeLoop                       func(name string)

	Auditor       *MutationAuditor
	AccountMeta   *ResolvedUserAccountStore
	VerifyHome    func(context.Context, platformstate.PlatformUserRecord, map[string]any) error
	ReadSizingKey func(context.Context, string) (string, error)
	StateFeed     *StateChangeFeed
	FleetEvents   *FleetEventHub
}

type Server struct {
	deps       *ServerDeps
	handler    http.Handler
	httpServer *http.Server
}

func NewServer(deps ServerDeps) *Server {
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Log == nil {
		deps.Log = func(string) {}
	}
	if deps.Metrics == nil {
		deps.Metrics = NewMetricsRegistry()
	}
	if deps.Auditor == nil {
		deps.Auditor = &MutationAuditor{Store: deps.Store, Now: deps.Now}
	}
	if deps.AccountMeta == nil {
		deps.AccountMeta = NewResolvedUserAccountStore()
	}
	if deps.WatchClient == nil && deps.Store != nil {
		deps.WatchClient = &StoreWatchClient{Store: deps.Store}
	}
	if deps.StateFeed == nil && (deps.Store != nil || deps.WatchClient != nil) {
		deps.StateFeed = NewStateChangeFeed(deps.Store, deps.Log, StateChangeFeedOptions{
			WatchClient: deps.WatchClient,
		})
	}
	if deps.FleetEvents == nil && (deps.Store != nil || deps.WatchClient != nil) {
		deps.FleetEvents = NewFleetEventHub(deps.Store, deps.WatchClient, deps.FleetEventLinger, deps.Log, deps.Now)
	}
	if deps.AdminRateLimitMax <= 0 {
		deps.AdminRateLimitMax = DefaultAdminRateLimitMax
	}
	if deps.AdminRateLimitWindow <= 0 {
		deps.AdminRateLimitWindow = DefaultAdminRateLimitWindow
	}
	if deps.SleepOrchestrator == nil && deps.Store != nil {
		deps.SleepOrchestrator = NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{
			Store:      &PlatformSleepWakeStore{Store: deps.Store},
			Driver:     deps.SleepDriver,
			Supervisor: deps.SleepSupervisor,
			Namespace:  deps.Namespace,
			Now:        deps.Now,
			Log:        deps.Log,
		})
	}

	rootMux := http.NewServeMux()
	rootMux.HandleFunc("GET /healthz", handleHealthz(deps.LeaderStatus))
	rootMux.HandleFunc("GET /health", handleHealthz(deps.LeaderStatus))
	rootMux.HandleFunc("GET /metrics", handleMetrics(deps.Metrics))

	if deps.ReviewBuilderOwnerProduct != nil {
		ownerMux := http.NewServeMux()
		ownerMux.HandleFunc("GET /source", handleOwnerRebuildSource(&deps))
		ownerMux.HandleFunc("POST /prepare", handlePrepareRebuild(&deps, true))
		ownerMux.HandleFunc("POST /preview", handleReviewRebuild(&deps, true, false))
		ownerMux.HandleFunc("GET /operations/{id}", handleDurableRebuildOperationGet(&deps, true))
		ownerMux.HandleFunc("POST /confirm", handleReviewRebuild(&deps, true, true))

		ipLim := NewRateLimiter(300, time.Minute, deps.Now)
		uidLim := NewRateLimiter(30, time.Minute, deps.Now)
		mw := NewRequireBuilderOwnerRebuild(deps.Identity, deps.ReviewBuilderOwnerProduct, ipLim, uidLim, deps.Log)
		rootMux.Handle("/internal/builder-owner-rebuild/", http.StripPrefix("/internal/builder-owner-rebuild", mw(DryRunAdmitMiddleware(withLoopWakeup(deps.WakeLoop, ownerMux)))))
	}

	if deps.ReviewBuilderOwnerOpenShell != nil {
		osOwnerMux := http.NewServeMux()
		osOwnerMux.HandleFunc("GET /status", handleOwnerOpenShellStatus(&deps))
		osOwnerMux.HandleFunc("PUT /config", refuseDryRun(handleOwnerOpenShellConfigPut(&deps)))
		osOwnerMux.HandleFunc("POST /rules", refuseDryRun(handleOwnerOpenShellRulesPost(&deps)))

		osServiceMux := http.NewServeMux()
		osServiceMux.HandleFunc("POST /agent-auto-apply", refuseDryRun(handleAgentOpenShellAutoApply(&deps)))

		osIPLim := NewRateLimiter(300, time.Minute, deps.Now)
		osUIDLim := NewRateLimiter(60, time.Minute, deps.Now)
		ownerMW := NewRequireBuilderOwnerOpenShell(deps.Identity, deps.ReviewBuilderOwnerOpenShell, osIPLim, osUIDLim, deps.Log)
		serviceMW := NewRequireBuilderOwnerOpenShellService(deps.ReviewBuilderOwnerOpenShell, osIPLim, deps.Log)

		osRootMux := http.NewServeMux()
		osRootMux.Handle("POST /agent-auto-apply", serviceMW(DryRunAdmitMiddleware(withLoopWakeup(deps.WakeLoop, osServiceMux))))
		osRootMux.Handle("/", ownerMW(DryRunAdmitMiddleware(withLoopWakeup(deps.WakeLoop, osOwnerMux))))
		rootMux.Handle("/internal/builder-owner-openshell/", http.StripPrefix("/internal/builder-owner-openshell", osRootMux))
	}

	sleepMux := http.NewServeMux()
	sleepMux.HandleFunc("GET /events", handleSleepEvents(&deps))
	sleepMux.HandleFunc("POST /{gatewayId}/wake", handleSleepWake(&deps))
	sleepMux.HandleFunc("POST /activity", handleSleepActivity(&deps))
	sleepAuth := NewRequireSleepControlMiddleware(SleepAuthConfig{
		Review:       deps.ReviewSleepCaller,
		Namespace:    deps.Namespace,
		AllowedSAs:   deps.SleepAllowedServiceAccounts,
		LeaderStatus: deps.LeaderStatus,
		Log:          deps.Log,
	})
	rootMux.Handle("/internal/sleep/", http.StripPrefix("/internal/sleep", sleepAuth(sleepMux)))

	adminMux := http.NewServeMux()
	adminMux.HandleFunc("GET /fleet-events", handleFleetEvents(deps.FleetEvents, deps.Now))
	adminMux.HandleFunc("GET /state-changes", handleStateChanges(deps.StateFeed))
	adminMux.HandleFunc("GET /users/{uid}/deletions/{deletionId}", handleGetUserDeletion(deps.Store))
	adminMux.HandleFunc("GET /users/{uid}/account", handleGetUserAccount(deps.Store, deps.AccountMeta))
	adminMux.HandleFunc("PUT /users/{uid}/account", refuseDryRun(handlePutUserAccount(&deps)))
	adminMux.HandleFunc("GET /users/{uid}/desired-placement", handleGetDesiredPlacement(deps.Store, deps.Now))
	adminMux.HandleFunc("PUT /users/{uid}/desired-placement", refuseDryRun(handlePutDesiredPlacement(deps.Store, deps.Now)))
	adminMux.HandleFunc("POST /users/{uid}/revert-to-shared", refuseDryRun(handleRevertToShared(deps.Store, deps.Now)))

	adminMux.HandleFunc("GET /sizing-profiles", handleListSizingProfiles(deps.Store))
	adminMux.HandleFunc("GET /sizing-profiles/{name}", handleGetSizingProfile(deps.Store))
	adminMux.HandleFunc("PUT /sizing-profiles/{name}", handlePutSizingProfile(deps.Store, deps.Auditor))

	adminMux.HandleFunc("GET /users", handleListUsers(&deps))
	adminMux.HandleFunc("POST /users", handleCreateUserAccount(&deps))
	adminMux.HandleFunc("GET /users/stats", handleUsersStats(&deps))
	adminMux.HandleFunc("GET /users/{uid}", handleGetUserDetail(&deps))
	adminMux.HandleFunc("GET /users/{uid}/usage", handleGetUserUsage(&deps))
	adminMux.HandleFunc("GET /users/{uid}/placements", handleGetUserPlacements(&deps))
	adminMux.HandleFunc("GET /users/{uid}/audit", handleGetUserAudit(&deps))
	adminMux.HandleFunc("GET /users/{uid}/broker-diagnostics", handleGetUserBrokerDiagnostics(&deps))
	adminMux.HandleFunc("GET /user-archives", handleListUserArchives(&deps))
	adminMux.HandleFunc("GET /user-by-slug/{slug}", handleUserBySlug(&deps))
	adminMux.HandleFunc("POST /users/{uid}/delete", handleDeleteUser(&deps))
	adminMux.HandleFunc("POST /users/{uid}/one-time-passwords", handleUserSignIn(&deps))

	adminMux.HandleFunc("POST /users/{uid}/first-placement", handlePlacementWrite(&deps, true))
	adminMux.HandleFunc("POST /users/{uid}/assign", handlePlacementWrite(&deps, false))
	adminMux.HandleFunc("PATCH /users/{uid}/placement", handlePatchUserPlacement(&deps))
	adminMux.HandleFunc("POST /users/{uid}/isolated-gateway", handleOperatorIsolated(&deps))
	adminMux.HandleFunc("POST /users/{uid}/migrate", handleMigrateUser(&deps))
	adminMux.HandleFunc("POST /users/{uid}/unassign", handleUnassignUser(&deps))

	adminMux.HandleFunc("GET /users/{uid}/provisioning", handleProvisioningGetUser(&deps))
	adminMux.HandleFunc("POST /users/{uid}/provisioning/retry", handleProvisioningRetryUser(&deps))
	adminMux.HandleFunc("GET /provisioning", handleProvisioningList(&deps))
	adminMux.HandleFunc("GET /logs", handleAdminLogs(&deps))

	adminMux.HandleFunc("GET /gateways", handleListGateways(&deps))
	adminMux.HandleFunc("POST /gateways", handleCreateGateway(&deps))
	adminMux.HandleFunc("GET /gateways/{id}/details", handleGetGatewayDetails(&deps))
	adminMux.HandleFunc("PATCH /gateways/{id}", handlePatchGateway(&deps))
	adminMux.HandleFunc("DELETE /gateways/{id}", handleDeleteGateway(&deps))
	adminMux.HandleFunc("POST /gateways/{id}/restart", handleRestartGateway(&deps))
	adminMux.HandleFunc("POST /gateways/{id}/wake", handleAdminWakeGateway(&deps))
	adminMux.HandleFunc("POST /gateways/{id}/sleep", handleAdminSleepGateway(&deps))
	adminMux.HandleFunc("POST /gateways/{id}/deploy", handleDeployGateway(&deps))
	adminMux.HandleFunc("GET /gateways/{id}/releases", handleListGatewayReleases(&deps))
	adminMux.HandleFunc("POST /gateways/{id}/releases/{n}/rollback", handleRollbackGatewayRelease(&deps))
	adminMux.HandleFunc("POST /gateways/{id}/recover-source", handleRecoverGatewaySource(&deps))
	adminMux.HandleFunc("POST /gateways/{id}/recover-restore", handleRecoverGatewayRestore(&deps))
	adminMux.HandleFunc("GET /builds", handleListBuilds(&deps))
	adminMux.HandleFunc("GET /release-status", handleReleaseStatus(&deps))
	adminMux.HandleFunc("GET /gateway-releases/{sourceSha}", handleGetGatewayReleaseBySHA(&deps))

	adminMux.HandleFunc("GET /fleet/state", handleGetFleetState(&deps))
	adminMux.HandleFunc("GET /fleet-settings", handleFleetImport(&deps))
	adminMux.HandleFunc("PATCH /fleet-settings", handleFleetImport(&deps))
	adminMux.HandleFunc("PATCH /placement/autoscaling", handleFleetSettings(&deps, true))
	adminMux.HandleFunc("GET /platform-runtime-config", handleFleetSettings(&deps, false))
	adminMux.HandleFunc("PATCH /platform-runtime-config", handleFleetSettings(&deps, false))
	adminMux.HandleFunc("GET /placement", handleGetPlacement(&deps))
	adminMux.HandleFunc("GET /user-distribution", handleGetUserDistribution(&deps))

	adminMux.HandleFunc("POST /shared-gateways", handleSharedPoolAdd(&deps))
	adminMux.HandleFunc("POST /shared-gateways/{id}/desired-status", handleSharedPoolDesiredStatus(&deps))
	adminMux.HandleFunc("POST /shared-gateways/{id}/retire", handleSharedPoolRetire(&deps))
	adminMux.HandleFunc("POST /shared-gateways/replacements/{sourceGatewayId}/finish", handleFinishSharedReplacement(&deps))
	adminMux.HandleFunc("POST /shared-gateways/{id}/add-operations/{operationId}/complete", handleCompleteSharedAdd(&deps))
	adminMux.HandleFunc("POST /shared-gateways/{id}/users/{uid}/recover", handleMissingShared(&deps))
	adminMux.HandleFunc("POST /shared-gateways/{id}/roll-recovery", handleSharedRollRecovery(&deps))

	adminMux.HandleFunc("GET /isolated-gateways/retired", handleListRetiredIsolatedGateways(&deps))
	adminMux.HandleFunc("POST /isolated-gateways/{id}/retirement/rearm", handleIsolatedRetirementAction(&deps, "rearm-gateway-retirement"))
	adminMux.HandleFunc("POST /isolated-gateways/{id}/delete-retired", handleIsolatedRetirementAction(&deps, "delete-retired-gateway"))
	adminMux.HandleFunc("POST /isolated-gateways/{id}/prewarm-guest-release", handlePrewarm(&deps))
	adminMux.HandleFunc("POST /isolated-gateways/{id}/retire-owned", handleRetireOwned(&deps))
	adminMux.HandleFunc("POST /isolated-gateways/{id}/recover-unreachable", handleIsolatedRepair(&deps, "recover"))
	adminMux.HandleFunc("POST /isolated-gateways/{id}/quarantine-orphaned-agents", handleQuarantineOrphanedAgents(&deps))

	adminMux.HandleFunc("POST /users/{uid}/activation-lease/advance", handleLeaseCommand(&deps, "advance"))
	adminMux.HandleFunc("POST /users/{uid}/activation-lease/complete", handleLeaseCommand(&deps, "complete"))
	adminMux.HandleFunc("POST /users/{uid}/activation-lease/fail", handleLeaseCommand(&deps, "fail"))
	adminMux.HandleFunc("POST /users/{uid}/activation-lease/fail-and-park", handleIsolatedRepair(&deps, "rollback"))
	adminMux.HandleFunc("POST /users/{uid}/activation-lease/sizing-transition", handleLeaseCommand(&deps, "sizing-transition"))
	adminMux.HandleFunc("POST /users/{uid}/activation-lease/return", handleLeaseReturn(&deps))
	adminMux.HandleFunc("POST /users/{uid}/activation-lease/return/retry", handleReturnRetry(&deps))
	adminMux.HandleFunc("POST /users/{uid}/isolated-gateway/allocate", handleAllocate(&deps))
	adminMux.HandleFunc("POST /users/{uid}/isolated-gateway/repark", handleIsolatedRepair(&deps, "repark"))
	adminMux.HandleFunc("POST /users/{uid}/home/prepare", handlePrepareHome(&deps))

	adminMux.HandleFunc("POST /users/{uid}/runtime-reset", handleRecoveredRuntimeReset(&deps))
	adminMux.HandleFunc("POST /users/{uid}/placement-migrations", handlePlacementMove(&deps))
	adminMux.HandleFunc("POST /placement-migrations/{operationId}/supersede", handleSupersedeDrain(&deps))
	adminMux.HandleFunc("GET /users/{uid}/retained-release", handleRetainedRelease(&deps))
	adminMux.HandleFunc("POST /users/{uid}/restore-serving", handleStrandedSource(&deps, "restore"))
	adminMux.HandleFunc("GET /users/{uid}/schedule-restore", handleStrandedSource(&deps, "read"))
	adminMux.HandleFunc("POST /users/{uid}/schedule-restore/retry", handleStrandedSource(&deps, "retry"))
	adminMux.HandleFunc("POST /users/{uid}/schedule-restore/release", handleStrandedSource(&deps, "release"))
	adminMux.HandleFunc("POST /users/{uid}/vm/archive", handleComputer(&deps, true))
	adminMux.HandleFunc("POST /users/{uid}/vm/replace", handleComputer(&deps, false))
	adminMux.HandleFunc("POST /gateways/{id}/vm/replace", handleComputer(&deps, false))

	adminMux.HandleFunc("GET /operations", handleListOperations(&deps))
	adminMux.HandleFunc("GET /operations/parked", handleListParkedOperations(&deps))
	adminMux.HandleFunc("GET /operations/lookup", handleLookupOperations(&deps))
	adminMux.HandleFunc("GET /operations/{id}", handleGetOperation(&deps))
	adminMux.HandleFunc("POST /operations/{id}/resume-parked", handleResumeParkedOperation(&deps))
	adminMux.HandleFunc("POST /operations/{id}/cancel", handleCancelMove(&deps))
	adminMux.HandleFunc("POST /operations/{id}/recover-missing-schedules", handleRecoverMissingSchedules(&deps))
	adminMux.HandleFunc("POST /operations/{id}/retry-shared-rebuild", handleRetrySharedRebuild(&deps))
	adminMux.HandleFunc("GET /operations/{id}/rollback-durable-rebuild", handleRollbackRebuild(&deps))
	adminMux.HandleFunc("POST /operations/{id}/rollback-durable-rebuild", handleRollbackRebuild(&deps))
	adminMux.HandleFunc("POST /operations/{id}/retarget-shared-rebuild", handleRetargetSharedRebuild(&deps))

	adminMux.HandleFunc("POST /users/{uid}/durable-rebuild/environment", handleEnvironmentRebuild(&deps))
	adminMux.HandleFunc("POST /users/{uid}/durable-rebuild/wake", handlePinnedWake(&deps))
	adminMux.HandleFunc("POST /users/{uid}/durable-rebuild/prepare", handlePrepareRebuild(&deps, false))
	adminMux.HandleFunc("POST /users/{uid}/durable-rebuild/preview", handleReviewRebuild(&deps, false, false))
	adminMux.HandleFunc("GET /users/{uid}/durable-rebuild/operations/{id}", handleDurableRebuildOperationGet(&deps, false))
	adminMux.HandleFunc("POST /users/{uid}/durable-rebuild/confirm", handleReviewRebuild(&deps, false, true))

	preLimit := deps.AdminRateLimitMax * 2
	if preLimit < 1200 {
		preLimit = 1200
	}
	preAuthLimiter := NewRateLimiter(preLimit, deps.AdminRateLimitWindow, deps.Now)
	actorLimiter := NewRateLimiter(deps.AdminRateLimitMax, deps.AdminRateLimitWindow, deps.Now)
	adminAuth := NewRequireAdminMiddleware(AuthMiddlewareDeps{
		Identity:           deps.Identity,
		InternalServiceKey: deps.InternalServiceKey,
		Store:              deps.Store,
		UserLookup:         deps.UserAuthLookup,
		Log:                deps.Log,
	}, preAuthLimiter, actorLimiter)

	adminChain := withLeaderHeaders(deps.LeaderStatus, adminAuth(DryRunAdmitMiddleware(withLoopWakeup(deps.WakeLoop, adminMux))))
	rootMux.Handle("/api/admin/", http.StripPrefix("/api/admin", adminChain))

	handler := CORSMiddleware(deps.AllowedOrigins, deps.AllowLocalOrigins, rootMux)
	return &Server{
		deps:    &deps,
		handler: handler,
		// Shutdown may win the race against the HTTP startup goroutine.
		httpServer: &http.Server{
			Handler:           handler,
			ReadHeaderTimeout: 15 * time.Second,
			IdleTimeout:       75 * time.Second,
		},
	}
}

func (s *Server) Handler() http.Handler {
	return s.handler
}

type statusCaptureWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusCaptureWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusCaptureWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func loopsForWritePath(path string) []string {
	switch {
	case strings.HasSuffix(path, "/placement-migrations"),
		strings.HasSuffix(path, "/migrate"),
		strings.HasSuffix(path, "/confirm"),
		strings.HasSuffix(path, "/resume-parked"),
		strings.HasSuffix(path, "/cancel"),
		strings.HasSuffix(path, "/recover-missing-schedules"),
		strings.HasSuffix(path, "/retry-shared-rebuild"),
		strings.HasSuffix(path, "/rollback-durable-rebuild"),
		strings.HasSuffix(path, "/retarget-shared-rebuild"),
		strings.HasSuffix(path, "/prewarm-guest-release"),
		strings.HasSuffix(path, "/retire-owned"),
		strings.HasSuffix(path, "/retire"),
		strings.HasSuffix(path, "/delete"),
		strings.HasSuffix(path, "/restart"),
		strings.HasSuffix(path, "/recover-source"),
		strings.HasSuffix(path, "/recover-restore"),
		strings.HasSuffix(path, "/return/retry"):
		return []string{"journal-operations"}
	case strings.HasSuffix(path, "/isolated-gateway/allocate"),
		strings.HasSuffix(path, "/isolated-gateway"),
		strings.HasSuffix(path, "/isolated-gateway/repark"),
		strings.HasSuffix(path, "/durable-rebuild/prepare"),
		strings.HasSuffix(path, "/durable-rebuild/wake"),
		strings.HasSuffix(path, "/prepare"),
		strings.HasSuffix(path, "/deploy"),
		strings.HasSuffix(path, "/rollback"),
		strings.HasSuffix(path, "/desired-status"),
		strings.HasSuffix(path, "/roll-recovery"),
		strings.HasSuffix(path, "/recover-unreachable"),
		strings.HasSuffix(path, "/activation-lease/return"),
		strings.HasSuffix(path, "/activation-lease/fail-and-park"),
		strings.HasSuffix(path, "/vm/replace"),
		strings.HasSuffix(path, "/vm/archive"),
		path == "/config",
		path == "/rules",
		path == "/agent-auto-apply",
		path == "/gateways",
		strings.HasPrefix(path, "/gateways/"),
		path == "/shared-gateways":
		return []string{"convergence-reconcile", "journal-operations"}
	default:
		return nil
	}
}

func withLoopWakeup(wake func(string), next http.Handler) http.Handler {
	if wake == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead || r.URL.Query().Get("dryRun") == "true" {
			next.ServeHTTP(w, r)
			return
		}
		loops := loopsForWritePath(r.URL.Path)
		if len(loops) == 0 {
			next.ServeHTTP(w, r)
			return
		}
		rec := &statusCaptureWriter{ResponseWriter: w}
		next.ServeHTTP(rec, r)
		if rec.status == 0 || (rec.status >= 200 && rec.status < 300) {
			for _, name := range loops {
				wake(name)
			}
		}
	})
}

func (s *Server) ListenAndServe(addr string) error {
	s.httpServer.Addr = addr
	s.deps.Log(fmt.Sprintf("[glm-controller] http server listening on %s", addr))
	err := s.httpServer.ListenAndServe()
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}

func (s *Server) Serve(ln net.Listener) error {
	err := s.httpServer.Serve(ln)
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}

func (s *Server) Shutdown(ctx context.Context) error {
	if s.deps.StateFeed != nil {
		s.deps.StateFeed.Close()
	}
	if s.deps.FleetEvents != nil {
		s.deps.FleetEvents.Close()
	}
	if s.httpServer != nil {
		return s.httpServer.Shutdown(ctx)
	}
	return nil
}

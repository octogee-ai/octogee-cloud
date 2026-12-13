package adminapi

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/usageledger"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/leader"
)

type ServerDeps struct {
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
	ReleaseAuthority               ReleaseAuthority
	ListGatewayBuilds              func(ctx context.Context, service string, limit int) ([]GatewayBuildSummary, error)
	ProvisionGatewayAuthSecret     func(ctx context.Context, gatewayID, gatewayServiceAccount string) error
	ReadGatewayPodDiagnosticsBatch func(ctx context.Context, gatewayIDs []string) (map[string]kube.GatewayPodDiagnostics, error)
	ReviewBuilderOwnerProduct      func(ctx context.Context, token string) (bool, error)
	ProvisioningClient             UserProvisioningClient
	LogsSource                     LogEntriesSource
	CreateUserAccount              func(ctx context.Context, uid, name, email string) error
	Log                            func(string)
	Now                            func() time.Time

	Auditor     *MutationAuditor
	AccountMeta *ResolvedUserAccountStore
	StateFeed   *StateChangeFeed
	FleetEvents *FleetEventHub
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

	rootMux := http.NewServeMux()
	rootMux.HandleFunc("GET /healthz", handleHealthz(deps.LeaderStatus))
	rootMux.HandleFunc("GET /health", handleHealthz(deps.LeaderStatus))
	rootMux.HandleFunc("GET /metrics", handleMetrics(deps.Metrics))

	if deps.ReviewBuilderOwnerProduct != nil {
		ownerMux := http.NewServeMux()
		ownerMux.HandleFunc("GET /source", handleOwnerRebuildSource(&deps))
		ownerMux.HandleFunc("POST /prepare", handleEnqueueUserAction(&deps, "prepare-durable-rebuild-target", http.StatusAccepted))
		ownerMux.HandleFunc("POST /preview", handleEnqueueUserAction(&deps, "preview-durable-rebuild", http.StatusOK))
		ownerMux.HandleFunc("GET /operations/{id}", handleDurableRebuildOperationGet(&deps, true))
		ownerMux.HandleFunc("POST /confirm", handleEnqueueUserAction(&deps, "confirm-durable-rebuild", http.StatusAccepted))

		ipLim := NewRateLimiter(300, time.Minute, deps.Now)
		uidLim := NewRateLimiter(30, time.Minute, deps.Now)
		mw := NewRequireBuilderOwnerRebuild(deps.Identity, deps.ReviewBuilderOwnerProduct, ipLim, uidLim, deps.Log)
		rootMux.Handle("/internal/builder-owner-rebuild/", http.StripPrefix("/internal/builder-owner-rebuild", mw(DryRunAdmitMiddleware(ownerMux))))
	}

	adminMux := http.NewServeMux()
	adminMux.HandleFunc("GET /fleet-events", handleFleetEvents(deps.FleetEvents, deps.Now))
	adminMux.HandleFunc("GET /state-changes", handleStateChanges(deps.StateFeed))
	adminMux.HandleFunc("GET /users/{uid}/deletions/{deletionId}", handleGetUserDeletion(deps.Store))
	adminMux.HandleFunc("GET /users/{uid}/account", handleGetUserAccount(deps.Store, deps.AccountMeta))
	adminMux.HandleFunc("PUT /users/{uid}/account", handlePutUserAccount(deps.Store, deps.AccountMeta, deps.Now))
	adminMux.HandleFunc("GET /users/{uid}/desired-placement", handleGetDesiredPlacement(deps.Store, deps.Now))
	adminMux.HandleFunc("PUT /users/{uid}/desired-placement", handlePutDesiredPlacement(deps.Store, deps.Now))
	adminMux.HandleFunc("POST /users/{uid}/revert-to-shared", handleRevertToShared(deps.Store, deps.Now))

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
	adminMux.HandleFunc("POST /users/{uid}/one-time-passwords", handleEnqueueUserAction(&deps, "one-time-password", http.StatusOK))

	adminMux.HandleFunc("POST /users/{uid}/first-placement", handleFirstPlacement(&deps))
	adminMux.HandleFunc("POST /users/{uid}/assign", handleAssignUser(&deps))
	adminMux.HandleFunc("PATCH /users/{uid}/placement", handlePatchUserPlacement(&deps))
	adminMux.HandleFunc("POST /users/{uid}/isolated-gateway", handleEnqueueUserAction(&deps, "move-to-isolated-gateway", http.StatusAccepted))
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
	adminMux.HandleFunc("POST /gateways/{id}/deploy", handleDeployGateway(&deps))
	adminMux.HandleFunc("GET /gateways/{id}/releases", handleListGatewayReleases(&deps))
	adminMux.HandleFunc("POST /gateways/{id}/releases/{n}/rollback", handleRollbackGatewayRelease(&deps))
	adminMux.HandleFunc("POST /gateways/{id}/recover-source", handleRecoverGatewaySource(&deps))
	adminMux.HandleFunc("POST /gateways/{id}/recover-restore", handleRecoverGatewayRestore(&deps))
	adminMux.HandleFunc("POST /rollouts", handleRollout(&deps))
	adminMux.HandleFunc("GET /builds", handleListBuilds(&deps))
	adminMux.HandleFunc("GET /release-status", handleReleaseStatus(&deps))
	adminMux.HandleFunc("GET /gateway-releases/{sourceSha}", handleGetGatewayReleaseBySHA(&deps))

	adminMux.HandleFunc("GET /fleet/state", handleGetFleetState(&deps))
	adminMux.HandleFunc("GET /placement", handleGetPlacement(&deps))
	adminMux.HandleFunc("GET /user-distribution", handleGetUserDistribution(&deps))
	adminMux.HandleFunc("GET /placement-automation", handleGetPlacementAutomation(&deps))
	adminMux.HandleFunc("POST /placement-automation/owner", handleSetPlacementAutomationOwner(&deps))

	adminMux.HandleFunc("POST /shared-gateways", handleSharedPoolAdd(&deps))
	adminMux.HandleFunc("POST /shared-gateways/{id}/desired-status", handleSharedPoolDesiredStatus(&deps))
	adminMux.HandleFunc("POST /shared-gateways/{id}/retire", handleSharedPoolRetire(&deps))
	adminMux.HandleFunc("POST /shared-gateways/replacements/{sourceGatewayId}/finish", handleEnqueueUserAction(&deps, "finish-shared-gateway-replacement", http.StatusOK))
	adminMux.HandleFunc("POST /shared-gateways/{id}/add-operations/{operationId}/complete", handleEnqueueGatewayAction(&deps, "complete-shared-gateway-add"))
	adminMux.HandleFunc("POST /shared-gateways/{id}/users/{uid}/recover", handleEnqueueUserAction(&deps, "recover-shared-user", http.StatusAccepted))
	adminMux.HandleFunc("POST /shared-gateways/{id}/roll-recovery", handleEnqueueGatewayAction(&deps, "supersede-rolling-shared-gateway"))

	adminMux.HandleFunc("GET /isolated-gateways/retired", handleListRetiredIsolatedGateways(&deps))
	adminMux.HandleFunc("POST /isolated-gateways/{id}/retirement/rearm", handleIsolatedRetirementAction(&deps, "rearm-gateway-retirement"))
	adminMux.HandleFunc("POST /isolated-gateways/{id}/delete-retired", handleIsolatedRetirementAction(&deps, "delete-retired-gateway"))
	adminMux.HandleFunc("POST /isolated-gateways/{id}/prewarm-guest-release", handleEnqueueGatewayAction(&deps, "prewarm-guest-release"))
	adminMux.HandleFunc("POST /isolated-gateways/{id}/retire-owned", handleEnqueueGatewayAction(&deps, "retire-owned-isolated-gateway"))
	adminMux.HandleFunc("POST /isolated-gateways/{id}/recover-unreachable", handleEnqueueGatewayAction(&deps, "recover-unreachable-isolated-gateway"))

	adminMux.HandleFunc("POST /users/{uid}/activation-lease/advance", handleEnqueueUserAction(&deps, "advance-activation-lease", http.StatusAccepted))
	adminMux.HandleFunc("POST /users/{uid}/activation-lease/complete", handleEnqueueUserAction(&deps, "complete-activation-lease", http.StatusAccepted))
	adminMux.HandleFunc("POST /users/{uid}/activation-lease/fail", handleEnqueueUserAction(&deps, "fail-activation-lease", http.StatusAccepted))
	adminMux.HandleFunc("POST /users/{uid}/activation-lease/fail-and-park", handleEnqueueUserAction(&deps, "fail-and-park-activation-lease", http.StatusAccepted))
	adminMux.HandleFunc("POST /users/{uid}/activation-lease/sizing-transition", handleEnqueueUserAction(&deps, "sizing-transition-activation-lease", http.StatusAccepted))
	adminMux.HandleFunc("POST /users/{uid}/activation-lease/return", handleEnqueueUserAction(&deps, "return-activation-lease", http.StatusAccepted))
	adminMux.HandleFunc("POST /users/{uid}/activation-lease/return/retry", handleEnqueueUserAction(&deps, "retry-activation-lease-return", http.StatusAccepted))
	adminMux.HandleFunc("POST /users/{uid}/isolated-gateway/allocate", handleEnqueueUserAction(&deps, "allocate-isolated-gateway", http.StatusAccepted))
	adminMux.HandleFunc("POST /users/{uid}/isolated-gateway/repark", handleEnqueueUserAction(&deps, "repark-isolated-gateway", http.StatusAccepted))
	adminMux.HandleFunc("POST /users/{uid}/home/prepare", handleEnqueueUserAction(&deps, "prepare-user-home", http.StatusAccepted))

	adminMux.HandleFunc("POST /users/{uid}/runtime-reset", handleEnqueueUserAction(&deps, "runtime-reset", http.StatusAccepted))
	adminMux.HandleFunc("POST /users/{uid}/placement-migrations", handleEnqueueUserAction(&deps, "placement-migration", http.StatusAccepted))
	adminMux.HandleFunc("POST /placement-migrations/{operationId}/supersede", handleEnqueueUserAction(&deps, "supersede-shared-drain-move", http.StatusAccepted))
	adminMux.HandleFunc("GET /users/{uid}/retained-release", handleUserReadPlaceholder(&deps, "retained-release"))
	adminMux.HandleFunc("POST /users/{uid}/restore-serving", handleEnqueueUserAction(&deps, "restore-serving", http.StatusOK))
	adminMux.HandleFunc("GET /users/{uid}/schedule-restore", handleUserReadPlaceholder(&deps, "schedule-restore"))
	adminMux.HandleFunc("POST /users/{uid}/schedule-restore/retry", handleEnqueueUserAction(&deps, "retry-schedule-restore", http.StatusAccepted))
	adminMux.HandleFunc("POST /users/{uid}/schedule-restore/release", handleEnqueueUserAction(&deps, "release-schedule-restore", http.StatusAccepted))
	adminMux.HandleFunc("POST /users/{uid}/vm/archive", handleEnqueueUserAction(&deps, "archive-computer-home", http.StatusAccepted))
	adminMux.HandleFunc("POST /users/{uid}/vm/replace", handleEnqueueUserAction(&deps, "replace-computer", http.StatusAccepted))
	adminMux.HandleFunc("POST /gateways/{id}/vm/replace", handleEnqueueGatewayAction(&deps, "replace-computer"))

	adminMux.HandleFunc("GET /operations", handleListOperations(&deps))
	adminMux.HandleFunc("GET /operations/parked", handleListParkedOperations(&deps))
	adminMux.HandleFunc("GET /operations/lookup", handleLookupOperations(&deps))
	adminMux.HandleFunc("GET /operations/{id}", handleGetOperation(&deps))
	adminMux.HandleFunc("POST /operations/{id}/resume-parked", handleResumeParkedOperation(&deps))
	adminMux.HandleFunc("POST /operations/{id}/retry-shared-rebuild", handleOperationAction(&deps, "retry-shared-rebuild", false))
	adminMux.HandleFunc("POST /operations/{id}/rollback-durable-rebuild", handleOperationAction(&deps, "rollback-durable-rebuild", false))
	adminMux.HandleFunc("POST /operations/{id}/retarget-shared-rebuild", handleOperationAction(&deps, "retarget-shared-rebuild", false))
	adminMux.HandleFunc("POST /operations/{id}/maintain-held-shared/{action}", handleOperationAction(&deps, "maintain-held-shared", true))
	adminMux.HandleFunc("POST /operations/{id}/held-native-offline/{phase}", handleOperationAction(&deps, "held-native-offline", true))
	adminMux.HandleFunc("POST /operations/{id}/reconcile-held-native-source", handleOperationAction(&deps, "reconcile-held-native-source", true))
	adminMux.HandleFunc("POST /operations/{id}/hold-native-return-for-shared-drain", handleOperationAction(&deps, "hold-native-return-for-shared-drain", true))

	adminMux.HandleFunc("POST /users/{uid}/durable-rebuild/environment", handleEnqueueUserAction(&deps, "environment-builder-rebuild", http.StatusAccepted))
	adminMux.HandleFunc("POST /users/{uid}/durable-rebuild/wake", handleEnqueueUserAction(&deps, "pinned-durable-rebuild-wake", http.StatusAccepted))
	adminMux.HandleFunc("POST /users/{uid}/durable-rebuild/prepare", handleEnqueueUserAction(&deps, "prepare-durable-rebuild-target", http.StatusAccepted))
	adminMux.HandleFunc("POST /users/{uid}/durable-rebuild/preview", handleEnqueueUserAction(&deps, "preview-durable-rebuild", http.StatusOK))
	adminMux.HandleFunc("GET /users/{uid}/durable-rebuild/operations/{id}", handleDurableRebuildOperationGet(&deps, false))
	adminMux.HandleFunc("POST /users/{uid}/durable-rebuild/confirm", handleEnqueueUserAction(&deps, "confirm-durable-rebuild", http.StatusAccepted))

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

	adminChain := withLeaderHeaders(deps.LeaderStatus, adminAuth(DryRunAdmitMiddleware(adminMux)))
	rootMux.Handle("/api/admin/", http.StripPrefix("/api/admin", adminChain))

	handler := CORSMiddleware(deps.AllowedOrigins, deps.AllowLocalOrigins, rootMux)
	return &Server{
		deps:    &deps,
		handler: handler,
	}
}

func (s *Server) Handler() http.Handler {
	return s.handler
}

func (s *Server) ListenAndServe(addr string) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           s.handler,
		ReadHeaderTimeout: 15 * time.Second,
	}
	s.httpServer = srv
	s.deps.Log(fmt.Sprintf("[glm-controller] http server listening on %s", addr))
	err := srv.ListenAndServe()
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}

func (s *Server) Serve(ln net.Listener) error {
	srv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 15 * time.Second,
	}
	s.httpServer = srv
	err := srv.Serve(ln)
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

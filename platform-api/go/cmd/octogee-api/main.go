package main

import (
	"context"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/k8sauth"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/core/go/usageledger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/brokers"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/internalroutes"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

type gatewayAndSidecarMux struct {
	next          http.Handler
	gatewayCredMW func(http.Handler) http.Handler
	sidecarMW     func(http.Handler) http.Handler
}

func (g *gatewayAndSidecarMux) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := middleware.NormalizeTenantPolicyPath(r.URL.Path)
	if _, ok := middleware.GatewayCredentialRoutes[path]; ok && g.gatewayCredMW != nil {
		g.gatewayCredMW(g.next).ServeHTTP(w, r)
		return
	}
	if _, ok := middleware.SidecarBrokerRoutes[path]; ok && g.sidecarMW != nil {
		g.sidecarMW(g.next).ServeHTTP(w, r)
		return
	}
	g.next.ServeHTTP(w, r)
}

func stripMount(prefix string, h http.Handler) http.Handler {
	return http.StripPrefix(prefix, h)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	logger := servicelogger.New("api")
	metrics := server.NewMetrics()
	namespace := strings.TrimSpace(os.Getenv("K8S_NAMESPACE"))
	if namespace == "" {
		namespace = "octogee"
	}

	dbSettings, err := platformstate.SettingsFromOS()
	if err != nil {
		logger.Error("Failed to read database settings", servicelogger.Fields{"error": err.Error()})
		os.Exit(1)
	}
	pool, err := platformstate.NewPool(ctx, dbSettings, "octogee-api")
	if err != nil {
		logger.Error("Failed to connect to database", servicelogger.Fields{"error": err.Error()})
		os.Exit(1)
	}
	defer pool.Close()

	rootKey := strings.TrimSpace(os.Getenv("SECRET_STORE_ROOT_KEY"))
	prevRootKey := strings.TrimSpace(os.Getenv("SECRET_STORE_ROOT_KEY_PREVIOUS"))
	var encryptor secretstore.Encryptor
	var keyRing *secretstore.KeyRing
	if rootKey != "" {
		encryptor, err = secretstore.NewRootKeyEncryptor(rootKey, prevRootKey)
		if err != nil {
			logger.Error("Failed to initialize secret encryptor", servicelogger.Fields{"error": err.Error()})
			os.Exit(1)
		}
		keyRing, err = secretstore.NewKeyRing(rootKey, prevRootKey)
		if err != nil {
			logger.Error("Failed to initialize secret keyring", servicelogger.Fields{"error": err.Error()})
			os.Exit(1)
		}
	}

	store := platformstate.NewStore(platformstate.StoreOptions{
		Pool:      pool,
		Encryptor: encryptor,
	})
	var secrets secretstore.SecretStore
	if keyRing != nil {
		secrets = secretstore.NewPostgresSecretStore(pool, keyRing)
	}
	ledger := usageledger.NewPostgresUsageLedger(pool)

	var gitHost *hosts.GiteaGitHost
	if giteaURL := strings.TrimSpace(os.Getenv("GITEA_URL")); giteaURL != "" {
		giteaToken := strings.TrimSpace(os.Getenv("GITEA_ADMIN_TOKEN"))
		giteaUser := strings.TrimSpace(os.Getenv("GITEA_ADMIN_USER"))
		giteaPass := strings.TrimSpace(os.Getenv("GITEA_ADMIN_PASSWORD"))
		gitHost, err = hosts.NewGiteaGitHost(hosts.GitHostConfig{
			APIBaseURL: strings.TrimRight(giteaURL, "/") + "/api/v1",
			Token: func() string {
				return giteaToken
			},
			AdminBasicAuth: func() *hosts.GiteaAdminBasicAuth {
				if giteaUser == "" || giteaPass == "" {
					return nil
				}
				return &hosts.GiteaAdminBasicAuth{Username: giteaUser, Password: giteaPass}
			},
		})
		if err != nil {
			logger.Warn("Gitea client initialization failed", servicelogger.Fields{"error": err.Error()})
		}
	}

	var chatHost *hosts.MattermostChatHost
	if mmURL := strings.TrimSpace(os.Getenv("MATTERMOST_URL")); mmURL != "" {
		chatHost = hosts.NewMattermostChatHost(hosts.ChatHostConfig{
			BaseURL:    mmURL,
			AdminToken: strings.TrimSpace(os.Getenv("MATTERMOST_ADMIN_TOKEN")),
		})
	}

	var blobs fleetbroker.BlobStore
	backend := strings.TrimSpace(os.Getenv("BLOB_STORE_BACKEND"))
	if backend == "gcs" {
		if gcsStore, err := fleetbroker.NewGCSBlobStoreFromEnv(nil); err == nil {
			blobs = gcsStore
		} else {
			logger.Warn("GCS blob store unavailable", servicelogger.Fields{"error": err.Error()})
		}
	} else if endpoint := strings.TrimSpace(os.Getenv("BLOB_S3_ENDPOINT")); endpoint != "" {
		if s3Store, err := fleetbroker.NewS3BlobStore(fleetbroker.S3BlobStoreOptions{
			Endpoint:        endpoint,
			PublicEndpoint:  strings.TrimSpace(os.Getenv("BLOB_S3_PUBLIC_ENDPOINT")),
			Bucket:          strings.TrimSpace(os.Getenv("BLOB_S3_BUCKET")),
			WorkspaceBucket: strings.TrimSpace(os.Getenv("BLOB_S3_WORKSPACE_BUCKET")),
			Region:          strings.TrimSpace(os.Getenv("AWS_REGION")),
			AccessKeyID:     strings.TrimSpace(os.Getenv("AWS_ACCESS_KEY_ID")),
			SecretAccessKey: strings.TrimSpace(os.Getenv("AWS_SECRET_ACCESS_KEY")),
		}); err == nil {
			blobs = s3Store
		} else {
			logger.Warn("S3 blob store unavailable", servicelogger.Fields{"error": err.Error()})
		}
	}

	tenantAdapter := &middleware.PlatformStateTenantAdapter{Store: store}
	k8sReviewer := middleware.NewKubernetesReviewerAdapter(k8sauth.NewKubernetesTokenReviewer(k8sauth.KubernetesTokenReviewerOptions{
		ReviewerTokenPath: k8sauth.InClusterIdentityTokenPath,
		CAPath:            k8sauth.InClusterIdentityCAPath,
		Audience:          k8sauth.TenantBindingAudience,
	}))
	var gceReviewer middleware.Reviewer
	if vmCfg, verr := middleware.ParseGatewayVMIdentity(os.Getenv); verr == nil && vmCfg != nil {
		gceReviewer = middleware.NewGCEIdentityReviewer(middleware.GCEIdentityReviewerOptions{
			Audience:            k8sauth.TenantBindingAudience,
			ProjectID:           vmCfg.ProjectID,
			ServiceAccountEmail: vmCfg.ServiceAccountEmail,
			Namespace:           namespace,
		})
	}
	reviewer := middleware.NewIssuerDispatchingReviewer(k8sReviewer, gceReviewer)

	gwCredReviewer := middleware.NewKubernetesReviewerAdapter(k8sauth.NewKubernetesTokenReviewer(k8sauth.KubernetesTokenReviewerOptions{
		ReviewerTokenPath: k8sauth.InClusterIdentityTokenPath,
		CAPath:            k8sauth.InClusterIdentityCAPath,
		Audience:          k8sauth.GatewayCredentialTokenAudience,
	}))
	sidecarReviewer := middleware.NewKubernetesReviewerAdapter(k8sauth.NewKubernetesTokenReviewer(k8sauth.KubernetesTokenReviewerOptions{
		ReviewerTokenPath: k8sauth.InClusterIdentityTokenPath,
		CAPath:            k8sauth.InClusterIdentityCAPath,
		Audience:          k8sauth.SidecarBrokerTokenAudience,
	}))

	healthState := middleware.NewTenantBindingHealthState()
	middleware.StartTenantBindingSelfCheck(ctx, healthState, middleware.TenantBindingSelfCheckOptions{
		Reviewer: reviewer,
		Logger:   logger,
	})

	upstreamRoutes, err := middleware.ParseInternalUpstreamRoutes(os.Getenv("INTERNAL_UPSTREAM_ROUTES"))
	if err != nil {
		logger.Error("Invalid INTERNAL_UPSTREAM_ROUTES", servicelogger.Fields{"error": err.Error()})
		os.Exit(1)
	}
	productRoutes := middleware.MergeInternalUpstreamTenantRoutes(middleware.ProductTenantRoutes{}, upstreamRoutes)

	userVerifier := middleware.DefaultTokenVerifierFromEnv(nil)
	fleetStore := &fleetbroker.PlatformStateFleetStore{Store: store}
	byokStore := &brokers.PlatformStateByokStore{Store: store, Ledger: ledger}
	fullPlatformAdapter := &internalroutes.FullPlatformStateAdapter{Store: store}
	tokenStore := &brokers.PlatformStateTokenStore{Store: store}
	hostedGrants := &brokers.HostedModelGrants{Ledger: ledger}
	productModelAccess := brokers.ProductModelAccessFromEnv(nil)

	var ttlSec *int64
	if rawTTL := strings.TrimSpace(os.Getenv("GATEWAY_MODEL_KEY_TOKEN_TTL_SECONDS")); rawTTL != "" {
		if parsed, perr := strconv.ParseInt(rawTTL, 10, 64); perr == nil && parsed > 0 {
			ttlSec = &parsed
		}
	}

	routesMux := http.NewServeMux()
	routesMux.Handle("/internal/user-identity/", stripMount("/internal/user-identity", middleware.NewUserIdentityBrokerHandler(middleware.UserIdentityBrokerOptions{
		VerifyToken:    userVerifier,
		Logger:         logger,
		GatewayLimiter: middleware.NewRateLimiter(6000, time.Minute, nil, logger),
		UserLimiter:    middleware.NewRateLimiter(120, time.Minute, nil, logger),
		LoadUser: func(ctx context.Context, uid string) (map[string]any, error) {
			acc, err := store.UserAccounts.Get(ctx, uid)
			if err != nil || acc == nil {
				return nil, err
			}
			return map[string]any{"uid": acc.UID, "name": acc.Name, "email": acc.Email}, nil
		},
	})))

	routesMux.Handle("/internal/fleet/", stripMount("/internal/fleet", fleetbroker.NewHandler(fleetbroker.FleetDeps{
		Store:     fleetStore,
		Blobs:     blobs,
		Secrets:   secrets,
		GitHost:   gitHost,
		ChatHost:  chatHost,
		Logger:    logger,
		Namespace: namespace,
	})))

	routesMux.Handle("/internal/gitea/", stripMount("/internal/gitea", internalroutes.NewGiteaAdminHandler(internalroutes.GiteaAdminDeps{
		GitHost: gitHost,
		Store:   fleetStore,
	})))

	routesMux.Handle("/internal/platform/", stripMount("/internal/platform", internalroutes.NewPlatformStateAPIHandler(internalroutes.PlatformStateAPIDeps{
		Store:    fullPlatformAdapter,
		ChatHost: chatHost,
		GitHost:  gitHost,
		Secrets:  secrets,
	})))

	routesMux.Handle("/internal/computer/", stripMount("/internal/computer", internalroutes.NewGatewayVmContextHandler(internalroutes.GatewayVmContextDeps{
		Store: &vmContextStoreAdapter{store: store},
	})))

	routesMux.Handle("/api/openclaw-release/", stripMount("/api/openclaw-release", internalroutes.NewOpenClawReleaseHandler(internalroutes.OpenClawReleaseDeps{
		Store:  &openClawReleaseStoreAdapter{store: store},
		Verify: userVerifier,
		Logger: logger,
	})))

	routesMux.Handle("/api/agent-import-reaper/", stripMount("/api/agent-import-reaper", internalroutes.NewAgentImportReaperHandler(internalroutes.AgentImportReaperDeps{
		Store:       &reaperStoreAdapter{store: store},
		Blobs:       blobs,
		BearerToken: strings.TrimSpace(os.Getenv("AGENT_IMPORT_REAPER_BEARER_TOKEN")),
		Logger:      logger,
	})))

	routesMux.Handle("/internal/model-keys/", stripMount("/internal/model-keys", brokers.NewModelKeyIssuerHandler(brokers.ModelKeyIssuerDeps{
		Tokens:      tokenStore,
		GrantMint:   hostedGrants,
		BearerToken: strings.TrimSpace(os.Getenv("GATEWAY_MODEL_KEY_ISSUER_BEARER_TOKEN")),
		TTLSeconds:  ttlSec,
		Limiter:     middleware.NewRateLimiter(1200, time.Minute, nil, logger),
	})))

	routesMux.Handle("/internal/byok/", stripMount("/internal/byok", brokers.NewByokBrokerHandler(brokers.ByokBrokerDeps{
		Store:        byokStore,
		Secrets:      secrets,
		TokenStore:   tokenStore,
		GrantMint:    hostedGrants,
		AccessReader: productModelAccess,
	})))

	routesMux.Handle("/internal/openclaw/", stripMount("/internal/openclaw", brokers.NewOpenClawRuntimeHandler(brokers.OpenClawRuntimeDeps{
		Store: &runtimeStoreAdapter{store: store},
		ReadModelAccess: func(ctx context.Context, uid string) (string, error) {
			if productModelAccess != nil {
				return productModelAccess.ReadModelAccess(ctx, uid)
			}
			return "catalog", nil
		},
	})))

	routesMux.Handle("/internal/openclaw-control/", stripMount("/internal/openclaw-control", brokers.NewOpenClawControlBrokerHandler(brokers.OpenClawControlDeps{
		Store: &controlStoreAdapter{store: store},
	})))

	routesMux.Handle("/internal/connectors/", stripMount("/internal/connectors", brokers.NewConnectorTokenBrokerHandler(brokers.ConnectorTokenBrokerDeps{
		Store:     fleetStore,
		Encryptor: encryptor,
	})))

	authDeps := brokers.AuthBrokersDeps{
		Store:             &authBrokersStoreAdapter{store: store},
		AutomationLimiter: middleware.NewRateLimiter(240, time.Minute, nil, logger),
	}
	routesMux.Handle("/internal/workspace-commit/", stripMount("/internal/workspace-commit", brokers.NewWorkspaceCommitProofBrokerHandler(authDeps)))
	routesMux.Handle("/internal/workspace-git/", stripMount("/internal/workspace-git", middleware.RequireAuthenticatedUser(userVerifier, brokers.NewWorkspaceGitAuthorizationBrokerHandler(authDeps))))
	routesMux.Handle("/internal/automations/", stripMount("/internal/automations", middleware.RequireAuthenticatedUser(userVerifier, brokers.NewAutomationAuthorizationBrokerHandler(authDeps))))
	routesMux.Handle("/internal/owner-automations/", stripMount("/internal/owner-automations", brokers.NewOwnerAutomationAuthorizationBrokerHandler(authDeps)))
	routesMux.Handle("/internal/channel-agent-readiness/", stripMount("/internal/channel-agent-readiness", middleware.RequireAuthenticatedUser(userVerifier, brokers.NewChannelReadinessAuthorizationBrokerHandler(authDeps))))

	routesMux.Handle("/internal/agent-imports/", stripMount("/internal/agent-imports", middleware.RequireAuthenticatedUser(userVerifier, brokers.NewAgentImportBrokerHandler(brokers.AgentImportDeps{
		Store: &agentImportStoreAdapter{store: store},
		Blobs: blobs,
	}))))

	credProtected := &gatewayAndSidecarMux{
		next: routesMux,
		gatewayCredMW: func(next http.Handler) http.Handler {
			return middleware.NewGatewayCredentialAuthMiddleware(middleware.GatewayCredentialAuthOptions{
				Reviewer:    gwCredReviewer,
				Store:       tenantAdapter,
				TokenHeader: k8sauth.GatewayCredentialTokenHeader,
				Audience:    k8sauth.GatewayCredentialTokenAudience,
				Namespace:   namespace,
				Logger:      logger,
			}, next)
		},
		sidecarMW: func(next http.Handler) http.Handler {
			return middleware.NewGatewayCredentialAuthMiddleware(middleware.GatewayCredentialAuthOptions{
				Reviewer:    sidecarReviewer,
				Store:       tenantAdapter,
				TokenHeader: k8sauth.SidecarBrokerTokenHeader,
				Audience:    k8sauth.SidecarBrokerTokenAudience,
				Namespace:   namespace,
				Logger:      logger,
			}, next)
		},
	}

	enforced := middleware.NewTenantEnforcementMiddleware(middleware.TenantEnforcementOptions{
		Store:           tenantAdapter,
		ReadFlowGateway: brokers.SubscriptionFlowGatewayReader(byokStore),
		ProductRoutes:   productRoutes,
		Logger:          logger,
	}, credProtected)

	proxied, err := middleware.NewInternalUpstreamProxyMiddleware(middleware.InternalUpstreamProxyOptions{
		Routes:     upstreamRoutes,
		SigningKey: strings.TrimSpace(os.Getenv("INTERNAL_PROXY_SIGNING_KEY")),
		Logger:     logger,
	}, enforced)
	if err != nil {
		logger.Error("Failed to initialize internal upstream proxy", servicelogger.Fields{"error": err.Error()})
		os.Exit(1)
	}

	bound := middleware.NewTenantBindingMiddleware(middleware.TenantBindingMiddlewareOptions{
		Reviewer:  reviewer,
		Store:     tenantAdapter,
		Namespace: namespace,
		Metrics:   metrics,
		Logger:    logger,
	}, proxied)

	appHandler := server.Wrap(bound, server.Options{
		Logger:  logger,
		Metrics: metrics,
		ReadyCheck: func(ctx context.Context) error {
			return pool.Ping(ctx)
		},
	})

	addr := strings.TrimSpace(os.Getenv("PORT"))
	if addr == "" {
		addr = "3001"
	}
	if !strings.Contains(addr, ":") {
		addr = ":" + addr
	}

	httpServer := &http.Server{
		Addr:              addr,
		Handler:           appHandler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		logger.Info("octogee-api Go Wave 1 server listening", servicelogger.Fields{"addr": addr})
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("HTTP server error", servicelogger.Fields{"error": err.Error()})
			os.Exit(1)
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutdownCtx)
}

type vmContextStoreAdapter struct {
	store *platformstate.Store
}

func (a *vmContextStoreAdapter) ListUsersByGateway(ctx context.Context, gwID string) ([]platformstate.PlatformUserRecord, error) {
	return a.store.Users.ListByGateway(ctx, gwID, platformstate.IsolatedGatewayFilter{})
}

func (a *vmContextStoreAdapter) GetGatewayRoot(ctx context.Context, gwID string) (*platformstate.GatewayRoot, error) {
	return a.store.Gateways.GetRoot(ctx, gwID)
}

func (a *vmContextStoreAdapter) GetFleetRegistry(ctx context.Context, gwID string) (*platformstate.FleetRegistryRecord, error) {
	return a.store.FleetRegistry.Get(ctx, gwID)
}

func (a *vmContextStoreAdapter) GetWorkspace(ctx context.Context, slug string) (*platformstate.WorkspaceRecord, error) {
	return a.store.Workspaces.Get(ctx, slug)
}

func (a *vmContextStoreAdapter) ConsumeVmApproval(ctx context.Context, req internalroutes.VerifyVmApprovalInput) (map[string]any, error) {
	entry, err := a.store.Config.GetPlatformConfig(ctx, "vm-approval:"+req.ApprovalID)
	if err != nil || entry == nil {
		return map[string]any{"approved": false, "reason": "approval_not_found"}, nil
	}
	_ = a.store.Config.DeletePlatformConfig(ctx, "vm-approval:"+req.ApprovalID)
	return map[string]any{"approved": true, "approvalId": req.ApprovalID}, nil
}

type openClawReleaseStoreAdapter struct {
	store *platformstate.Store
}

func (a *openClawReleaseStoreAdapter) GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	return a.store.Users.Get(ctx, uid)
}

func (a *openClawReleaseStoreAdapter) GetGatewayRoot(ctx context.Context, gwID string) (*platformstate.GatewayRoot, error) {
	return a.store.Gateways.GetRoot(ctx, gwID)
}

func (a *openClawReleaseStoreAdapter) ListSharedGatewayRoots(ctx context.Context) ([]platformstate.GatewayRoot, error) {
	return a.store.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{GatewayClass: "shared"})
}

func (a *openClawReleaseStoreAdapter) GetGatewayRelease(ctx context.Context, gwID string, release int) (*platformstate.GatewayRelease, error) {
	return a.store.Gateways.GetRelease(ctx, gwID, release)
}

func (a *openClawReleaseStoreAdapter) GetPlatformReleaseImageTag(ctx context.Context) (string, error) {
	rel, err := a.store.ControllerState.GetPlatformRelease(ctx)
	if err != nil || rel == nil {
		return "", err
	}
	return rel.ImageTag, nil
}

type reaperStoreAdapter struct {
	store *platformstate.Store
}

func (a *reaperStoreAdapter) ListExpiredAgentImports(_ context.Context, _ int64, _ int) ([]platformstate.AgentImportRecord, error) {
	return nil, nil
}

func (a *reaperStoreAdapter) DeleteAgentImport(ctx context.Context, uid, importID string) error {
	return a.store.Jobs.DeleteAgentImport(ctx, uid, importID)
}

type runtimeStoreAdapter struct {
	store *platformstate.Store
}

func (a *runtimeStoreAdapter) GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	return a.store.Users.Get(ctx, uid)
}

func (a *runtimeStoreAdapter) FindUserByMattermostUserID(ctx context.Context, mmUserID string) (*platformstate.PlatformUserRecord, error) {
	return a.store.Users.FindByMattermostUserID(ctx, mmUserID)
}

func (a *runtimeStoreAdapter) FindUserBySlug(ctx context.Context, slug string) (*platformstate.PlatformUserRecord, error) {
	return a.store.Users.FindBySlug(ctx, slug)
}

func (a *runtimeStoreAdapter) GetUserSecret(ctx context.Context, uid, secretID string) (*platformstate.UserSecret, error) {
	return a.store.Secrets.Get(ctx, uid, secretID)
}

func (a *runtimeStoreAdapter) GetGatewayRoot(ctx context.Context, gwID string) (*platformstate.GatewayRoot, error) {
	return a.store.Gateways.GetRoot(ctx, gwID)
}

func (a *runtimeStoreAdapter) GetGatewayTicket(ctx context.Context, ticketID string) (*platformstate.GatewayTicket, error) {
	return a.store.Access.GetGatewayTicket(ctx, ticketID)
}

func (a *runtimeStoreAdapter) CreateGatewayTicket(ctx context.Context, ticket platformstate.GatewayTicket) error {
	return a.store.Access.CreateGatewayTicket(ctx, ticket)
}

func (a *runtimeStoreAdapter) DeleteGatewayTicket(ctx context.Context, ticketID, revision string) error {
	return a.store.Access.DeleteGatewayTicket(ctx, ticketID, revision)
}

func (a *runtimeStoreAdapter) GetWorkspace(ctx context.Context, slug string) (*platformstate.WorkspaceRecord, error) {
	return a.store.Workspaces.Get(ctx, slug)
}

func (a *runtimeStoreAdapter) GetWorkspaceProject(ctx context.Context, workspaceSlug, projectSlug string) (*platformstate.WorkspaceProject, error) {
	return a.store.Workspaces.GetProject(ctx, workspaceSlug, projectSlug)
}

func (a *runtimeStoreAdapter) GetWorkspaceChannel(ctx context.Context, scope platformstate.WorkspaceChannelScope, channelID string) (*platformstate.WorkspaceChannel, error) {
	return a.store.Workspaces.GetChannel(ctx, scope, channelID)
}

func (a *runtimeStoreAdapter) ListWorkspaceChannels(ctx context.Context, scope platformstate.WorkspaceChannelScope) ([]platformstate.WorkspaceChannel, error) {
	return a.store.Workspaces.ListChannels(ctx, scope)
}

type controlStoreAdapter struct {
	store *platformstate.Store
}

func (a *controlStoreAdapter) GetGatewayRoot(ctx context.Context, gwID string) (*platformstate.GatewayRoot, error) {
	return a.store.Gateways.GetRoot(ctx, gwID)
}

func (a *controlStoreAdapter) GetControlTicket(ctx context.Context, ticketHash string) (*platformstate.ControlTicket, error) {
	return a.store.Access.GetControlTicket(ctx, ticketHash)
}

func (a *controlStoreAdapter) MarkControlTicketRedeemed(ctx context.Context, ticketHash string, redeemedAt int64) error {
	return a.store.Access.MarkControlTicketRedeemed(ctx, ticketHash, redeemedAt)
}

func (a *controlStoreAdapter) GetControlSession(ctx context.Context, sessionHash string) (*platformstate.ControlSession, error) {
	return a.store.Access.GetControlSession(ctx, sessionHash)
}

func (a *controlStoreAdapter) PutControlSession(ctx context.Context, cs platformstate.ControlSession) error {
	return a.store.Access.PutControlSession(ctx, cs)
}

func (a *controlStoreAdapter) GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	return a.store.Users.Get(ctx, uid)
}

func (a *controlStoreAdapter) GetWorkspace(ctx context.Context, slug string) (*platformstate.WorkspaceRecord, error) {
	return a.store.Workspaces.Get(ctx, slug)
}

type authBrokersStoreAdapter struct {
	store *platformstate.Store
}

func (a *authBrokersStoreAdapter) GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	return a.store.Users.Get(ctx, uid)
}

func (a *authBrokersStoreAdapter) ListUsersByGateway(ctx context.Context, gwID string) ([]platformstate.PlatformUserRecord, error) {
	return a.store.Users.ListByGateway(ctx, gwID, platformstate.IsolatedGatewayFilter{})
}

func (a *authBrokersStoreAdapter) GetUserSecret(ctx context.Context, uid, secretID string) (*platformstate.UserSecret, error) {
	return a.store.Secrets.Get(ctx, uid, secretID)
}

func (a *authBrokersStoreAdapter) GetWorkspace(ctx context.Context, slug string) (*platformstate.WorkspaceRecord, error) {
	return a.store.Workspaces.Get(ctx, slug)
}

func (a *authBrokersStoreAdapter) GetWorkspaceProject(ctx context.Context, workspaceSlug, projectSlug string) (*platformstate.WorkspaceProject, error) {
	return a.store.Workspaces.GetProject(ctx, workspaceSlug, projectSlug)
}

func (a *authBrokersStoreAdapter) GetWorkspaceChannel(ctx context.Context, scope platformstate.WorkspaceChannelScope, channelID string) (*platformstate.WorkspaceChannel, error) {
	return a.store.Workspaces.GetChannel(ctx, scope, channelID)
}

type agentImportStoreAdapter struct {
	store *platformstate.Store
}

func (a *agentImportStoreAdapter) GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	return a.store.Users.Get(ctx, uid)
}

func (a *agentImportStoreAdapter) GetWorkspace(ctx context.Context, slug string) (*platformstate.WorkspaceRecord, error) {
	return a.store.Workspaces.Get(ctx, slug)
}

func (a *agentImportStoreAdapter) GetAgentImport(ctx context.Context, uid, importID string) (*platformstate.AgentImportRecord, error) {
	return a.store.Jobs.GetAgentImport(ctx, uid, importID)
}

func (a *agentImportStoreAdapter) PutAgentImport(ctx context.Context, rec platformstate.AgentImportRecord) error {
	return a.store.Jobs.PutAgentImport(ctx, rec)
}

func (a *agentImportStoreAdapter) GetAgentImportPointer(ctx context.Context, uid, pointer string) (*platformstate.AgentImportPointer, error) {
	return a.store.Jobs.GetAgentImportPointer(ctx, uid, pointer)
}

func (a *agentImportStoreAdapter) PutAgentImportPointer(ctx context.Context, uid, pointer string, val platformstate.AgentImportPointer) error {
	return a.store.Jobs.PutAgentImportPointer(ctx, uid, pointer, val)
}

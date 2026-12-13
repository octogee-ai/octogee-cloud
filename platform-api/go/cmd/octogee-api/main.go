package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/k8sauth"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/core/go/usageledger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/artifacts"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/brokers"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/internalroutes"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/projects"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/publicroutes"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/voice"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/whiteboard"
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

func firstNonEmptyEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func ignoreCompatArgs(args []string) []string {
	if len(args) > 1 && strings.HasSuffix(args[1], "main.js") {
		out := make([]string, 0, len(args)-1)
		out = append(out, args[0])
		out = append(out, args[2:]...)
		return out
	}
	return args
}

type wsUpgradeMux struct {
	next       http.Handler
	whiteboard http.Handler
	voiceRelay http.Handler
	openAILive http.Handler
}

func isWebSocketUpgradeRequest(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket")
}

func (m *wsUpgradeMux) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !isWebSocketUpgradeRequest(r) {
		m.next.ServeHTTP(w, r)
		return
	}
	p := r.URL.Path
	if strings.HasPrefix(p, whiteboard.WhiteboardWSPrefix) && m.whiteboard != nil {
		m.whiteboard.ServeHTTP(w, r)
		return
	}
	if p == voice.OpenAILiveRelayPath && m.openAILive != nil {
		m.openAILive.ServeHTTP(w, r)
		return
	}
	if voice.MatchesVoiceRelayUpgradePath(p) && m.voiceRelay != nil {
		m.voiceRelay.ServeHTTP(w, r)
		return
	}
	server.WriteError(w, http.StatusNotFound, "websocket_route_not_found")
}

func main() {
	_ = ignoreCompatArgs(os.Args)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	logger := servicelogger.New("api")
	if extraCAs := strings.TrimSpace(os.Getenv("NODE_EXTRA_CA_CERTS")); extraCAs != "" {
		if _, err := server.ConfigureDefaultHTTPTransportExtraCAs(extraCAs); err != nil {
			logger.Warn("Failed to load NODE_EXTRA_CA_CERTS", servicelogger.Fields{"path": extraCAs, "error": err.Error()})
		} else {
			logger.Info("Loaded extra CA certificates into TLS root pool", servicelogger.Fields{"path": extraCAs})
		}
	}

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

	giteaURL := firstNonEmptyEnv("GITEA_URL")
	giteaToken := firstNonEmptyEnv("GITEA_ADMIN_TOKEN", "GITEA_TOKEN")
	var gitHost *hosts.GiteaGitHost
	if giteaURL != "" {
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

	mmURL := firstNonEmptyEnv("MM_INTERNAL_URL", "MATTERMOST_URL")
	mmAdminToken := firstNonEmptyEnv("MM_ADMIN_TOKEN", "MATTERMOST_ADMIN_TOKEN")
	var chatHost *hosts.MattermostChatHost
	if mmURL != "" {
		chatHost = hosts.NewMattermostChatHost(hosts.ChatHostConfig{
			BaseURL:    mmURL,
			AdminToken: mmAdminToken,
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

	featurePolicy, ferr := publicroutes.FeaturePolicyFromEnv(os.Getenv, logger)
	if ferr != nil {
		logger.Error("Invalid feature flag configuration", servicelogger.Fields{"error": ferr.Error()})
		os.Exit(1)
	}
	readSizingKey := func(ctx context.Context, uid string) (string, error) {
		u, uerr := store.Users.Get(ctx, uid)
		if uerr != nil || u == nil || u.Gateway == nil {
			return "", uerr
		}
		return u.Gateway.GatewayProfile, nil
	}
	apiPublicURL := strings.TrimSpace(os.Getenv("API_PUBLIC_URL"))

	userGWAdapter := &userGatewaysStoreAdapter{store: store, pool: pool}
	mmProxyAdapter := &mmProxyStoreAdapter{store: store}
	mmProxyDeps := publicroutes.MattermostProxyDeps{
		Store:         mmProxyAdapter,
		VerifyToken:   userVerifier,
		APIPublicURL:  apiPublicURL,
		MMInternalURL: mmURL,
		CredsCache:    publicroutes.NewMMCredsCache(nil),
		MintLimiter:   middleware.NewRateLimiter(120, time.Minute, nil, logger),
		Logger:        logger,
	}

	profileAppearanceSource := publicroutes.PlatformStateUserProfileAppearance(userGWAdapter, blobs)
	openClawControlHandler := brokers.NewOpenClawControlBrokerHandler(brokers.OpenClawControlDeps{
		Store: &controlStoreAdapter{store: store},
		LoadProfile: func(ctx context.Context, uid string) (map[string]any, error) {
			app, aerr := publicroutes.LoadOpenClawProfileAppearance(ctx, userGWAdapter, mmURL, nil, profileAppearanceSource, uid)
			if aerr != nil {
				return nil, aerr
			}
			var avatarOut any
			if app.Avatar != nil {
				rawAvatar, rerr := app.Avatar.Read(ctx)
				if rerr == nil && len(rawAvatar) > 0 {
					avatarOut = map[string]any{
						"revision":     app.Avatar.Revision,
						"avatarBase64": base64.StdEncoding.EncodeToString(rawAvatar),
					}
				}
			}
			return map[string]any{
				"displayName": app.DisplayName,
				"avatar":      avatarOut,
			}, nil
		},
	})
	nativeAccessHandler := publicroutes.NewWorkspaceNativeAccessHandler(publicroutes.WorkspaceNativeAccessDeps{
		Store:                   userGWAdapter,
		ReadSizingKey:           readSizingKey,
		VerifyToken:             userVerifier,
		ResolveToolConversation: resolveToolConversationFn(store, pool, userGWAdapter, readSizingKey),
		UserAccessLimiter:       middleware.NewRateLimiter(360, time.Minute, nil, logger),
		ToolConvLimiter:         middleware.NewRateLimiter(1200, time.Minute, nil, logger),
	})
	combinedControlMux := http.NewServeMux()
	combinedControlMux.Handle("/", openClawControlHandler)
	combinedControlMux.Handle("/workspace-access", nativeAccessHandler)
	combinedControlMux.Handle("/tool-conversation", nativeAccessHandler)

	voiceCfg, verr := voice.ParseVoiceRelayConfig(os.Getenv)
	if verr != nil {
		logger.Error("Invalid voice relay configuration", servicelogger.Fields{"error": verr.Error()})
		os.Exit(1)
	}
	voiceOpenAIKey := strings.TrimSpace(os.Getenv("VOICE_OPENAI_API_KEY"))
	var voiceCatalog voice.VoiceCatalog
	if voiceOpenAIKey != "" {
		voiceCatalog = &voice.OpenAIVoiceCatalog{APIKey: voiceOpenAIKey}
	} else {
		voiceCatalog = &voice.RelayVoiceCatalog{Config: voiceCfg}
	}
	voiceTicketStore := &voice.PlatformStateVoiceStore{Store: store}
	voiceRelayRoutes := voice.NewVoiceRelayRoutesHandler(voice.VoiceRelayDeps{
		Config:       voiceCfg,
		NativeOpenAI: voiceOpenAIKey != "",
		Logger:       logger,
	})
	voiceConvRoutes := voice.NewVoiceConversationHandler(voice.VoiceConversationDeps{
		Store: voiceTicketStore,
	})
	combinedVoiceInternalMux := http.NewServeMux()
	combinedVoiceInternalMux.Handle("/status", voiceRelayRoutes)
	combinedVoiceInternalMux.Handle("/tts", voiceRelayRoutes)
	combinedVoiceInternalMux.Handle("/conversation", voiceConvRoutes)
	combinedVoiceInternalMux.Handle("/bind", voiceConvRoutes)
	combinedVoiceInternalMux.Handle("/end", voiceConvRoutes)
	combinedVoiceInternalMux.Handle("/turn", voiceConvRoutes)
	combinedVoiceInternalMux.Handle("/archive", voiceConvRoutes)

	voicePublicHandler := voice.NewPublicVoiceHandler(voice.VoiceRoutesDeps{
		Store:          voiceTicketStore,
		FeaturePolicy:  featurePolicy,
		Catalog:        voiceCatalog,
		VerifyToken:    userVerifier,
		APIPublicURL:   apiPublicURL,
		TicketLimiter:  middleware.NewRateLimiter(20, time.Minute, nil, logger),
		PreviewLimiter: middleware.NewRateLimiter(20, time.Minute, nil, logger),
		Logger:         logger,
	})

	wbTickets := whiteboard.NewTicketStore(whiteboard.TicketStoreOptions{})
	wbServer := whiteboard.NewCrdtServer(whiteboard.CrdtServerOptions{Logger: logger})
	defer wbServer.Close()
	wbTicketHandler := whiteboard.NewTicketHandler(whiteboard.TicketRouterDeps{
		Tickets:       wbTickets,
		ResolveTarget: whiteboardTargetResolver(store, pool),
		VerifyToken:   userVerifier,
	})
	wbUpgradeHandler := whiteboard.NewUpgradeHandler(whiteboard.UpgradeHandlerDeps{
		Tickets:        wbTickets,
		Server:         wbServer,
		AllowedOrigins: []string{strings.TrimSpace(os.Getenv("APP_URL"))},
		Logger:         logger,
	})

	projectsAdapter := &projects.PlatformStateProjectsStore{
		Store:      store,
		Encryptor:  encryptor,
		ChatHost:   chatHost,
		GitHost:    gitHost,
		GiteaURL:   giteaURL,
		GiteaToken: giteaToken,
	}
	projectsDeps := projects.ProjectsDeps{
		Store:           projectsAdapter,
		Blobs:           blobs,
		DeliveryIntents: projects.NewPostgresDeliveryIntentsStore(pool),
		FeaturePolicy:   featurePolicy,
		VerifyToken:     userVerifier,
		CreateLimiter:   middleware.NewRateLimiter(30, time.Minute, nil, logger),
		Logger:          logger,
	}
	platformDeps := internalroutes.PlatformStateAPIDeps{Store: fullPlatformAdapter, ChatHost: chatHost, GitHost: gitHost, Secrets: secrets, Intents: projectsDeps.DeliveryIntents}
	projectsDeps.ProvisionAgent = platformDeps.ProvisionProjectAgent
	platformDeps.ProjectCreator = projects.NewProductProjectHandler(projectsDeps)
	projectsHandler := projects.NewProjectsHandler(projectsDeps)
	githubWorkspaceHandler := projects.NewGithubWorkspaceRoutesHandler(projectsDeps)
	projectHomeUIHandler := projects.NewProjectHomeUIHandler(projects.ProjectHomeUIDeps{
		MMInternalURL: mmURL,
		Limiter:       middleware.NewRateLimiter(30, time.Minute, nil, logger),
	})

	workspaceMux := http.NewServeMux()
	workspaceMux.Handle("/whiteboard/", wbTicketHandler)
	workspaceMux.Handle("/github/", githubWorkspaceHandler)
	workspaceMux.Handle("/import-repo", githubWorkspaceHandler)

	artifactJobsStore := artifacts.NewPostgresArtifactJobStore(pool, "platform")
	artifactRegistry := artifacts.NewRegistry(artifactJobsStore, artifacts.RegistryOptions{})
	var artifactBlobs artifacts.ArtifactBlobStore
	if blobs != nil {
		artifactBlobs = &artifacts.FleetBlobArtifactStore{Store: blobs}
	}
	var artifactAccess artifacts.AccessAuthorizer
	var artifactSource artifacts.SourceReader
	if mmURL != "" && mmAdminToken != "" {
		if acc, aerr := artifacts.NewMattermostAccess(mmURL, mmAdminToken, &artifactWorkspaceResolverAdapter{store: store}, nil); aerr == nil {
			artifactAccess = acc
		} else {
			logger.Warn("Mattermost artifact access disabled", servicelogger.Fields{"error": aerr.Error()})
		}
		if src, serr := artifacts.NewMattermostSourceReader(mmURL, mmAdminToken, nil); serr == nil {
			artifactSource = src
		} else {
			logger.Warn("Mattermost artifact source reader disabled", servicelogger.Fields{"error": serr.Error()})
		}
	}
	artifactsPublic := artifacts.NewPublicHandler(artifacts.PublicDeps{
		Registry:    artifactRegistry,
		Blobs:       artifactBlobs,
		Access:      artifactAccess,
		VerifyToken: userVerifier,
		LoadMMUserID: func(ctx context.Context, uid string) (string, error) {
			u, uerr := store.Users.Get(ctx, uid)
			if uerr != nil || u == nil || u.MattermostUserID == nil {
				return "", uerr
			}
			return *u.MattermostUserID, nil
		},
		PostLimiter: middleware.NewRateLimiter(60, time.Minute, nil, logger),
		GetLimiter:  middleware.NewRateLimiter(240, time.Minute, nil, logger),
		PageLimiter: middleware.NewRateLimiter(600, time.Minute, nil, logger),
	})
	artifactsWorker := artifacts.NewWorkerHandler(artifacts.WorkerDeps{
		Registry: artifactRegistry,
		Blobs:    artifactBlobs,
		Source:   artifactSource,
	})

	adminAdapter := &publicroutes.AdminPlatformStateAdapter{
		Store:  store,
		Pool:   pool,
		Ledger: ledger,
	}
	adminHandler := publicroutes.NewAdminHandler(publicroutes.AdminDeps{
		Store:       adminAdapter,
		VerifyToken: userVerifier,
		Logger:      logger,
		Limiter:     middleware.NewRateLimiter(300, time.Minute, nil, logger),
		Namespace:   namespace,
	})

	featuresHandler := publicroutes.NewFeaturesHandler(publicroutes.FeaturesDeps{
		Policy:      featurePolicy,
		VerifyToken: userVerifier,
		RequireUser: func(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
			return store.Users.Get(ctx, uid)
		},
		RateLimiter: middleware.NewRateLimiter(120, time.Minute, nil, logger),
	})

	userGatewaysHandler := publicroutes.NewUserGatewaysHandler(publicroutes.UserGatewaysDeps{
		Store:         userGWAdapter,
		FeaturePolicy: featurePolicy,
		VerifyToken:   userVerifier,
		ReadSizingKey: readSizingKey,
		APIPublicURL:  apiPublicURL,
		ListLimiter:   middleware.NewRateLimiter(120, time.Minute, nil, logger),
		TicketLimiter: middleware.NewRateLimiter(60, time.Minute, nil, logger),
	})

	mmCommandsHandler := publicroutes.NewMattermostCommandsHandler(publicroutes.MattermostCommandsDeps{
		Store:           userGWAdapter,
		RouterPublicKey: strings.TrimSpace(os.Getenv("AGENT_CONTROL_ROUTER_PUBLIC_KEY")),
		CommandTokenMatches: func(ctx context.Context, teamID, trigger, token string) (bool, error) {
			if chatHost == nil {
				return false, errors.New("mattermost host unavailable")
			}
			return chatHost.CommandTokenMatches(ctx, teamID, trigger, token)
		},
		APIPublicURL:    apiPublicURL,
		UnsignedLimiter: middleware.NewRateLimiter(60, time.Minute, nil, logger),
		PerUserLimiter:  middleware.NewRateLimiter(30, time.Minute, nil, logger),
		Logger:          logger,
	})

	routesMux := http.NewServeMux()
	publicroutes.MountClusterRoutes(routesMux, publicroutes.ClusterMountConfig{
		MMRestProxyHandler:         publicroutes.NewMattermostRestProxyHandler(mmProxyDeps),
		MattermostMintHandler:      publicroutes.NewMattermostMintHandler(mmProxyDeps),
		MattermostTokenHandler:     publicroutes.NewMattermostTokenHandler(mmProxyDeps),
		OpenClawTicketHandler:      publicroutes.NewOpenClawTicketHandler(mmProxyDeps),
		AdminHandler:               adminHandler,
		UserGatewaysHandler:        userGatewaysHandler,
		FeaturesHandler:            featuresHandler,
		VoiceHandler:               voicePublicHandler,
		ProjectsHandler:            projectsHandler,
		WorkspaceHandler:           workspaceMux,
		ChatArtifactsPublicHandler: artifactsPublic,
		ChatArtifactsWorkerHandler: artifactsWorker,
		MattermostCommandsHandler:  mmCommandsHandler,
		ProjectHomeUIHandler:       projectHomeUIHandler,
		ProjectHomeEnabled:         strings.TrimSpace(os.Getenv("PROJECT_HOME_ENABLED")) == "true",
	})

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

	var readRuntimePolicies func(context.Context, []string) (map[string]fleetbroker.RuntimePolicy, error)
	if productModelAccess != nil {
		readRuntimePolicies = productModelAccess.ReadRuntimePolicies
	}
	routesMux.Handle("/internal/fleet/", stripMount("/internal/fleet", fleetbroker.NewHandler(fleetbroker.FleetDeps{
		OnProjectReady:      platformDeps.DeliverProjectAgent,
		ReadRuntimePolicies: readRuntimePolicies,
		ProvisioningService: fleetbroker.NewProvisioningService(os.Getenv("PROVISIONING_SERVICE_URL"), os.Getenv("PROVISIONING_SERVICE_TOKEN_PATH"), os.Getenv("API_PUBLIC_URL")),
		Store:               fleetStore,
		Blobs:               blobs,
		Secrets:             secrets,
		GitHost:             gitHost,
		ChatHost:            chatHost,
		Logger:              logger,
		Namespace:           namespace,
	})))

	routesMux.Handle("/internal/gitea/", stripMount("/internal/gitea", internalroutes.NewGiteaAdminHandler(internalroutes.GiteaAdminDeps{
		GitHost: gitHost,
		Store:   fleetStore,
	})))

	routesMux.Handle("/internal/platform/", stripMount("/internal/platform", internalroutes.NewPlatformStateAPIHandler(platformDeps)))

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

	routesMux.Handle("/internal/openclaw-control/", stripMount("/internal/openclaw-control", combinedControlMux))
	routesMux.Handle("/internal/voice/", stripMount("/internal/voice", combinedVoiceInternalMux))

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

	authorizeVoiceUpgrade := func(r *http.Request) (voice.VoiceUpgradeAuthResult, error) {
		if bound, ok := middleware.BoundTenantFromContext(r.Context()); ok && bound.Kind == "gateway" {
			claimed := strings.TrimSpace(r.URL.Query().Get("gatewayId"))
			if claimed != "" && claimed != bound.GatewayID {
				return voice.VoiceUpgradeAuthResult{OK: false, Status: http.StatusForbidden}, nil
			}
			return voice.VoiceUpgradeAuthResult{OK: true, GatewayID: bound.GatewayID}, nil
		}
		if ticketStr := strings.TrimSpace(r.URL.Query().Get("ticket")); ticketStr != "" {
			sum := sha256.Sum256([]byte(ticketStr))
			ticket, terr := store.Access.GetGatewayTicket(r.Context(), hex.EncodeToString(sum[:]))
			if terr == nil && ticket != nil && ticket.ExpiresAt > time.Now().UnixMilli() {
				return voice.VoiceUpgradeAuthResult{OK: true, GatewayID: ticket.GatewayID}, nil
			}
		}
		return voice.VoiceUpgradeAuthResult{OK: false, Status: http.StatusForbidden}, nil
	}

	voiceRelayUpgradeHandler := voice.NewVoiceRelayUpgradeHandler(voice.VoiceRelayUpgradeDeps{
		Config:    voiceCfg,
		Authorize: authorizeVoiceUpgrade,
		Logger:    logger,
	})
	openAILiveUpgradeHandler := voice.NewOpenAILiveUpgradeHandler(voice.OpenAILiveDeps{
		APIKey:    voiceOpenAIKey,
		Authorize: authorizeVoiceUpgrade,
		Logger:    logger,
	})

	wsRouter := &wsUpgradeMux{
		next:       proxied,
		whiteboard: wbUpgradeHandler,
		voiceRelay: voiceRelayUpgradeHandler,
		openAILive: openAILiveUpgradeHandler,
	}

	bound := middleware.NewTenantBindingMiddleware(middleware.TenantBindingMiddlewareOptions{
		Reviewer:  reviewer,
		Store:     tenantAdapter,
		Namespace: namespace,
		Metrics:   metrics,
		Logger:    logger,
	}, wsRouter)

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
		logger.Info("octogee-api Go server listening", servicelogger.Fields{
			"addr": addr,
			"env":  namespace,
			"sha":  strings.TrimSpace(os.Getenv("BUILD_SHA")),
		})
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

type userGatewaysStoreAdapter struct {
	store *platformstate.Store
	pool  *pgxpool.Pool
}

func (a *userGatewaysStoreAdapter) GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	return a.store.Users.Get(ctx, uid)
}

func (a *userGatewaysStoreAdapter) FindUserByMattermostUserID(ctx context.Context, mmUserID string) (*platformstate.PlatformUserRecord, error) {
	return a.store.Users.FindByMattermostUserID(ctx, mmUserID)
}

func (a *userGatewaysStoreAdapter) GetUserSecret(ctx context.Context, uid, secretID string) (*platformstate.UserSecret, error) {
	return a.store.Secrets.Get(ctx, uid, secretID)
}

func (a *userGatewaysStoreAdapter) GetGatewayRoot(ctx context.Context, gatewayID string) (*platformstate.GatewayRoot, error) {
	return a.store.Gateways.GetRoot(ctx, gatewayID)
}

func (a *userGatewaysStoreAdapter) ListGatewayRootsByOwner(ctx context.Context, ownerUID string) ([]platformstate.GatewayRoot, error) {
	return a.store.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{OwnerUID: ownerUID})
}

func (a *userGatewaysStoreAdapter) GetGatewayRelease(ctx context.Context, gatewayID string, release int) (*platformstate.GatewayRelease, error) {
	return a.store.Gateways.GetRelease(ctx, gatewayID, release)
}

func (a *userGatewaysStoreAdapter) GetGatewayAssignment(ctx context.Context, gatewayID, uid string) (*platformstate.GatewayAssignment, error) {
	return a.store.Gateways.GetAssignment(ctx, gatewayID, uid)
}

func (a *userGatewaysStoreAdapter) GetFleetRegistry(ctx context.Context, gatewayID string) (*platformstate.FleetRegistryRecord, error) {
	return a.store.FleetRegistry.Get(ctx, gatewayID)
}

func (a *userGatewaysStoreAdapter) GetWorkspace(ctx context.Context, slug string) (*platformstate.WorkspaceRecord, error) {
	return a.store.Workspaces.Get(ctx, slug)
}

func (a *userGatewaysStoreAdapter) FindWorkspaceByMattermostTeamID(ctx context.Context, teamID string) (*platformstate.WorkspaceRecord, error) {
	return a.store.Workspaces.FindByMattermostTeamID(ctx, teamID)
}

func (a *userGatewaysStoreAdapter) ListWorkspaceMembersForUID(ctx context.Context, uid string) ([]platformstate.WorkspaceMember, error) {
	if a.pool == nil {
		return nil, nil
	}
	rows, err := a.pool.Query(ctx, `SELECT workspace_slug, uid, role FROM platform.workspace_members WHERE uid = $1`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []platformstate.WorkspaceMember
	for rows.Next() {
		var m platformstate.WorkspaceMember
		if scanErr := rows.Scan(&m.WorkspaceSlug, &m.UID, &m.Role); scanErr != nil {
			return nil, scanErr
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (a *userGatewaysStoreAdapter) GetWorkspaceMember(ctx context.Context, slug, uid string) (*platformstate.WorkspaceMember, error) {
	if a.pool == nil {
		return nil, nil
	}
	var m platformstate.WorkspaceMember
	err := a.pool.QueryRow(ctx, `SELECT workspace_slug, uid, role FROM platform.workspace_members WHERE workspace_slug = $1 AND uid = $2 LIMIT 1`, slug, uid).Scan(&m.WorkspaceSlug, &m.UID, &m.Role)
	if err != nil {
		return nil, nil
	}
	return &m, nil
}

func (a *userGatewaysStoreAdapter) ListProjectMembersForUID(ctx context.Context, uid string) ([]string, error) {
	if a.pool == nil {
		return nil, nil
	}
	rows, err := a.pool.Query(ctx, `SELECT DISTINCT workspace_slug FROM platform.workspace_project_members WHERE uid = $1`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var slug string
		if scanErr := rows.Scan(&slug); scanErr != nil {
			return nil, scanErr
		}
		out = append(out, slug)
	}
	return out, rows.Err()
}

func (a *userGatewaysStoreAdapter) CreateControlTicket(ctx context.Context, ticket platformstate.ControlTicket) error {
	return a.store.Access.CreateControlTicket(ctx, ticket)
}

func (a *userGatewaysStoreAdapter) RecordAccessDenial(ctx context.Context, at int64, gatewayID string, uid *string, reason string, detail map[string]any) error {
	_, err := a.store.Access.RecordAccessDenial(ctx, at, gatewayID, uid, reason, detail)
	return err
}

type mmProxyStoreAdapter struct {
	store *platformstate.Store
}

func (a *mmProxyStoreAdapter) GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	return a.store.Users.Get(ctx, uid)
}

func (a *mmProxyStoreAdapter) GetUserSecret(ctx context.Context, uid, secretID string) (*platformstate.UserSecret, error) {
	return a.store.Secrets.Get(ctx, uid, secretID)
}

func (a *mmProxyStoreAdapter) GetWorkspace(ctx context.Context, slug string) (*platformstate.WorkspaceRecord, error) {
	return a.store.Workspaces.Get(ctx, slug)
}

func (a *mmProxyStoreAdapter) GetWorkspaceChannel(ctx context.Context, scope platformstate.WorkspaceChannelScope, channelID string) (*platformstate.WorkspaceChannel, error) {
	return a.store.Workspaces.GetChannel(ctx, scope, channelID)
}

func (a *mmProxyStoreAdapter) CreateGatewayTicket(ctx context.Context, ticket platformstate.GatewayTicket) error {
	return a.store.Access.CreateGatewayTicket(ctx, ticket)
}

func whiteboardTargetResolver(store *platformstate.Store, pool *pgxpool.Pool) whiteboard.TargetResolver {
	return func(ctx context.Context, slug, projectSlug, callerUID, callerWorkspaceSlug, access string) (whiteboard.TargetResolution, error) {
		ws, err := store.Workspaces.Get(ctx, slug)
		if err != nil || ws == nil {
			return whiteboard.TargetResolution{Status: http.StatusNotFound, Error: "Workspace not found"}, err
		}
		proj, err := store.Workspaces.GetProject(ctx, slug, projectSlug)
		if err != nil || proj == nil {
			return whiteboard.TargetResolution{Status: http.StatusNotFound, Error: "Project not found"}, err
		}
		if proj.Archived != nil && *proj.Archived {
			if access == "write" {
				return whiteboard.TargetResolution{Status: http.StatusConflict, Error: "Project is archived", Reason: "archived"}, nil
			}
		}
		if ws.OwnerUID == callerUID || callerWorkspaceSlug == slug {
			return whiteboard.TargetResolution{OK: true}, nil
		}
		if pool != nil {
			var found int
			if perr := pool.QueryRow(ctx, `SELECT 1 FROM platform.workspace_project_members WHERE workspace_slug = $1 AND project_slug = $2 AND uid = $3 LIMIT 1`, slug, projectSlug, callerUID).Scan(&found); perr == nil && found == 1 {
				return whiteboard.TargetResolution{OK: true}, nil
			}
		}
		return whiteboard.TargetResolution{Status: http.StatusForbidden, Error: "Access denied"}, nil
	}
}

func resolveToolConversationFn(
	store *platformstate.Store,
	pool *pgxpool.Pool,
	gwStore publicroutes.UserGatewaysStore,
	readSizingKey func(ctx context.Context, uid string) (string, error),
) func(ctx context.Context, claim publicroutes.ToolConversationClaim) (map[string]any, error) {
	return func(ctx context.Context, claim publicroutes.ToolConversationClaim) (map[string]any, error) {
		if pool == nil || store == nil {
			return nil, nil
		}
		var wsSlug, projSlug string
		var archivedAt *int64
		err := pool.QueryRow(
			ctx,
			`SELECT workspace_slug, project_slug, archived_at FROM platform.workspace_channels WHERE channel_id = $1 OR channel_host_channel_id = $1 LIMIT 1`,
			claim.ChannelID,
		).Scan(&wsSlug, &projSlug, &archivedAt)
		if err != nil || wsSlug == "" || projSlug != "" || archivedAt != nil {
			return nil, nil
		}
		ws, err := store.Workspaces.Get(ctx, wsSlug)
		if err != nil || ws == nil {
			return nil, err
		}
		owner, err := store.Users.Get(ctx, ws.OwnerUID)
		caller, uerr := store.Users.Get(ctx, claim.UID)
		if err != nil || uerr != nil || owner == nil || caller == nil {
			return nil, nil
		}
		if owner.AccountLifecycle != nil && owner.AccountLifecycle.Status != "" && owner.AccountLifecycle.Status != "active" {
			return nil, nil
		}
		if caller.AccountLifecycle != nil && caller.AccountLifecycle.Status != "" && caller.AccountLifecycle.Status != "active" {
			return nil, nil
		}
		root, err := store.Gateways.GetRoot(ctx, claim.GatewayID)
		if err != nil || root == nil {
			return nil, nil
		}
		sizingKey, _ := readSizingKey(ctx, ws.OwnerUID)
		if !publicroutes.PerUserControlIdentity(root) || sizingKey == "" {
			return nil, nil
		}
		scope := publicroutes.GatewayWorkspaceScope{GatewayID: claim.GatewayID, WorkspaceSlug: ws.Slug, OwnerUID: ws.OwnerUID}
		access, err := publicroutes.ResolvePrincipalAccess(ctx, gwStore, scope, claim.UID, sizingKey)
		if err != nil || access.Kind == "denied" {
			return nil, nil
		}
		callerMM := ""
		if caller.MattermostUserID != nil {
			callerMM = *caller.MattermostUserID
		}
		out := map[string]any{
			"uid":            claim.UID,
			"gatewayId":      claim.GatewayID,
			"workspaceSlug":  ws.Slug,
			"channelId":      claim.ChannelID,
			"callerMmUserId": callerMM,
		}
		if claim.Purpose != "control" {
			agentID := "octogee-" + ws.Slug + "-coach"
			out["agentId"] = agentID
			out["sessionKey"] = "agent:" + agentID + ":mattermost:channel:" + claim.ChannelID
		}
		return out, nil
	}
}

type artifactWorkspaceResolverAdapter struct {
	store *platformstate.Store
}

func (a *artifactWorkspaceResolverAdapter) FindWorkspaceByMattermostTeamID(ctx context.Context, teamID string) (*platformstate.WorkspaceRecord, error) {
	return a.store.Workspaces.FindByMattermostTeamID(ctx, teamID)
}

func (a *artifactWorkspaceResolverAdapter) GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	return a.store.Users.Get(ctx, uid)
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

var _ = bytes.Buffer{}

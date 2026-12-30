package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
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
	"github.com/octogee-ai/octogee-cloud/core/go/modelcatalog"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/productpolicy"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/core/go/usageledger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/artifacts"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/brokers"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/connections"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/connectors"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/internalroutes"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/projects"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/publicroutes"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/sleepwake"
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

func authenticatedUserBroker(prefix string, verify middleware.TokenVerifier, h http.Handler) http.Handler {
	return stripMount(prefix, middleware.LimitAuthenticationFailures(middleware.RequireAuthenticatedUser(verify, h)))
}

func gatewayTurnCapabilityKeyLookup(
	getKey func(context.Context, string) (*platformstate.GatewayTurnCapabilityKey, error),
) brokers.GatewayTurnKeyLookup {
	return func(ctx context.Context, gatewayID string) (string, error) {
		entry, err := getKey(ctx, gatewayID)
		if err != nil {
			var missing *platformstate.MissingRecordError
			if errors.As(err, &missing) {
				return "", nil
			}
			return "", err
		}
		if entry == nil {
			return "", nil
		}
		return entry.PublicKeyPEM, nil
	}
}

func firstNonEmptyFrom(getenv func(string) string, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func firstNonEmptyEnv(keys ...string) string {
	return firstNonEmptyFrom(os.Getenv, keys...)
}

func newSecretStoreFromEnv(pool *pgxpool.Pool, getenv func(string) string) (secretstore.SecretStore, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	switch firstNonEmptyFrom(getenv, "SECRET_STORE_BACKEND") {
	case "secret-manager":
		return secretstore.NewGCPSecretManagerStore(secretstore.GCPSecretManagerOptions{
			Location: strings.TrimSpace(getenv("GCP_REGION")),
			Getenv:   getenv,
		}), nil
	case "", "postgres":
		if key := firstNonEmptyFrom(getenv, "SECRET_STORE_ROOT_KEY", "ENCRYPTION_ROOT_KEY"); key != "" {
			keyRing, err := secretstore.NewKeyRing(key, firstNonEmptyFrom(getenv, "SECRET_STORE_PREVIOUS_ROOT_KEY", "SECRET_STORE_ROOT_KEY_PREVIOUS"))
			if err != nil {
				return nil, err
			}
			return secretstore.NewPostgresSecretStore(pool, keyRing), nil
		}
		return nil, nil
	default:
		return nil, errors.New("invalid SECRET_STORE_BACKEND")
	}
}

// The API chart leaves GITEA_URL empty to follow the pod namespace.
// Resolve the same origin as the gateway workspace and system-config clients.
func deploymentGiteaURL(namespace string) string {
	if explicit := firstNonEmptyEnv("GITEA_URL"); explicit != "" {
		return strings.TrimRight(explicit, "/")
	}
	if !callbackNamespace.MatchString(namespace) {
		return ""
	}
	return "http://octogee-gitea-http." + namespace + ".svc.cluster.local:3000"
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
	mattermost http.Handler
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
	if p == publicroutes.MattermostWSPath && m.mattermost != nil {
		m.mattermost.ServeHTTP(w, r)
		return
	}
	if strings.HasPrefix(p, whiteboard.WhiteboardWSPrefix) && m.whiteboard != nil {
		m.whiteboard.ServeHTTP(w, r)
		return
	}
	if p == voice.OpenAILiveRelayPath && m.openAILive != nil {
		m.openAILive.ServeHTTP(w, r)
		return
	}
	if p == voice.VoiceRelaySTTPath && m.voiceRelay != nil {
		m.voiceRelay.ServeHTTP(w, r)
		return
	}
	server.WriteError(w, http.StatusNotFound, "websocket_route_not_found")
}

func authorizeVoiceUpgrade(r *http.Request) (voice.VoiceUpgradeAuthResult, error) {
	bound, ok := middleware.BoundTenantFromContext(r.Context())
	if !ok || bound.Kind != "gateway" {
		return voice.VoiceUpgradeAuthResult{OK: false, Status: http.StatusForbidden}, nil
	}
	if claimed := r.URL.Query().Get("gatewayId"); claimed != "" && claimed != bound.GatewayID {
		return voice.VoiceUpgradeAuthResult{OK: false, Status: http.StatusForbidden}, nil
	}
	return voice.VoiceUpgradeAuthResult{OK: true, GatewayID: bound.GatewayID}, nil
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
	gatewayNamespace := strings.TrimSpace(os.Getenv("GATEWAY_NAMESPACE"))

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

	var encryptor secretstore.Encryptor
	prevRootKey := firstNonEmptyEnv("ENCRYPTION_ROOT_KEY_PREVIOUS", "SECRET_STORE_PREVIOUS_ROOT_KEY", "SECRET_STORE_ROOT_KEY_PREVIOUS")
	if keyName := firstNonEmptyEnv("OCTOGEE_KMS_KEY_NAME"); keyName != "" {
		var fallbackEnc secretstore.Encryptor
		if rootKey := firstNonEmptyEnv("ENCRYPTION_ROOT_KEY", "SECRET_STORE_ROOT_KEY"); rootKey != "" {
			fallbackEnc, err = secretstore.NewRootKeyEncryptor(rootKey, prevRootKey)
		}
		if err == nil {
			encryptor, err = secretstore.NewCloudKMSEncryptorWithOptions(keyName, secretstore.CloudKMSOptions{
				Fallback: fallbackEnc,
			})
		}
	} else if key := firstNonEmptyEnv("ENCRYPTION_ROOT_KEY", "SECRET_STORE_ROOT_KEY"); key != "" {
		encryptor, err = secretstore.NewRootKeyEncryptor(key, prevRootKey)
	}
	if err != nil {
		logger.Error("Failed to initialize credential encryptor", servicelogger.Fields{"error": err.Error()})
		os.Exit(1)
	}
	if closer, ok := encryptor.(io.Closer); ok {
		defer closer.Close()
	}
	store := platformstate.NewStore(platformstate.StoreOptions{
		Pool:      pool,
		Encryptor: encryptor,
	})
	secrets, err := newSecretStoreFromEnv(pool, os.Getenv)
	if err != nil {
		logger.Error("Failed to initialize secret store", servicelogger.Fields{"error": err.Error()})
		os.Exit(1)
	}
	ledger := usageledger.NewPostgresUsageLedger(pool)

	giteaURL := deploymentGiteaURL(namespace)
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

	fleetStore := &fleetbroker.PlatformStateFleetStore{Store: store}
	tenantAdapter := &middleware.PlatformStateTenantAdapter{Store: store, RestoreGit: func(ctx context.Context, b middleware.BoundTenant, uid, slug string) bool {
		_, err := fleetbroker.RestoreAuthority(ctx, fleetStore, b, uid, slug, time.Now().UnixMilli())
		return err == nil
	}}
	vmConfig, err := middleware.ParseGatewayVMIdentity(os.Getenv)
	if err != nil {
		logger.Error("Invalid gateway VM identity configuration", servicelogger.Fields{"error": err.Error()})
		os.Exit(1)
	}
	var vm *middleware.GCEIdentityReviewerOptions
	if vmConfig != nil {
		vm = &middleware.GCEIdentityReviewerOptions{
			ProjectID:            vmConfig.ProjectID,
			ServiceAccountEmail:  vmConfig.ServiceAccountEmail,
			Namespace:            namespace,
			DisableSidecarBroker: middleware.RejectGCESidecarBrokerFromEnv(os.Getenv),
		}
	}
	reviewers := middleware.NewGatewayIdentityReviewers(k8sauth.KubernetesTokenReviewerOptions{
		ReviewerTokenPath: k8sauth.InClusterIdentityTokenPath,
		CAPath:            k8sauth.InClusterIdentityCAPath,
	}, vm)

	healthState := middleware.NewTenantBindingHealthState()
	middleware.StartTenantBindingSelfCheck(ctx, healthState, middleware.TenantBindingSelfCheckOptions{
		Reviewer: reviewers.Tenant,
		Logger:   logger,
	})

	upstreamRoutes, err := middleware.ParseInternalUpstreamRoutes(os.Getenv("INTERNAL_UPSTREAM_ROUTES"))
	if err != nil {
		logger.Error("Invalid INTERNAL_UPSTREAM_ROUTES", servicelogger.Fields{"error": err.Error()})
		os.Exit(1)
	}
	productRoutes := middleware.MergeInternalUpstreamTenantRoutes(middleware.ProductTenantRoutes{TenantBoundAPIRoutes: middleware.SubscriptionRoutes()}, upstreamRoutes)

	mmCredsCache := publicroutes.NewMMCredsCache(nil)
	userVerifier, err := middleware.UserVerifierFromEnv(store, middleware.WithOnAccountRevoked(func(_ context.Context, uid string) {
		mmCredsCache.Invalidate(uid)
	}))
	if err != nil {
		logger.Error("Invalid user identity configuration")
		os.Exit(1)
	}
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
	sizingEnv := map[string]string{"PRODUCT_SIZING_KEYS_URL": os.Getenv("PRODUCT_SIZING_KEYS_URL")}
	if v := os.Getenv("PRODUCT_MODEL_ACCESS_TOKEN_PATH"); v != "" {
		sizingEnv["PRODUCT_MODEL_ACCESS_TOKEN_PATH"] = v
	}
	readSizingKey, err := productpolicy.SizingKeysFromEnv(sizingEnv)
	if err != nil {
		logger.Error("Invalid sizing policy configuration")
		os.Exit(1)
	}
	apiPublicURL := strings.TrimSpace(os.Getenv("API_PUBLIC_URL"))

	userGWAdapter := &publicroutes.UserGatewayStore{DB: store}
	mmProxyAdapter := &mmProxyStoreAdapter{store: store}
	// Event routing must never inherit the general namespace fallback.
	events := newProductEvents(os.Getenv("K8S_NAMESPACE"), productEventPins{
		testNamespace: os.Getenv("PRODUCT_EVENTS_TEST_NAMESPACE"),
		testIP:        os.Getenv("PRODUCT_EVENTS_TEST_CLUSTER_IP"),
		prodIP:        os.Getenv("PRODUCT_EVENTS_PROD_CLUSTER_IP"),
	}, os.Getenv("PRODUCT_EVENTS_WEBHOOK_URL"), os.Getenv("INTERNAL_PROXY_SIGNING_KEY"), logger)
	if events == nil && os.Getenv("PRODUCT_EVENTS_WEBHOOK_URL") != "" {
		logger.Warn("Product notifications disabled for unverified service configuration")
	}
	turnVerifier, err := brokers.TurnVerifierFromEnvWithLookup(os.Getenv, gatewayTurnCapabilityKeyLookup(store.Gateways.GetTurnCapabilityKey))
	if err != nil {
		logger.Error("Invalid turn capability public key configuration", servicelogger.Fields{"error": err.Error()})
		os.Exit(1)
	}
	runtimeDeps := brokers.OpenClawRuntimeDeps{
		NotifyFinalReply: events.finalReply,
		ReadSizingKey:    readSizingKey,
		DB:               store, Store: &brokers.RuntimeStore{DB: store}, MMInternalURL: mmURL,
		ModelLabels:  modelcatalog.Labels,
		TurnVerifier: turnVerifier,
		ReadModelAccess: func(ctx context.Context, uid string) (string, error) {
			if productModelAccess != nil {
				return productModelAccess.ReadModelAccess(ctx, uid)
			}
			return "catalog", nil
		},
	}
	sleepWaker := sleepwake.NewClientFromEnv(os.Getenv, logger)
	mmProxyDeps := publicroutes.MattermostProxyDeps{
		WakeObservations: &publicroutes.MattermostWakeObservations{},
		ActivityScope:    runtimeDeps.ActivityScope,
		Store:            mmProxyAdapter,
		SleepWakeStore:   mmProxyAdapter,
		SleepWaker:       sleepWaker,
		VerifyToken:      userVerifier,
		APIPublicURL:     apiPublicURL,
		MMInternalURL:    mmURL,
		CredsCache:       mmCredsCache,
		MintLimiter:      middleware.NewRateLimiter(120, time.Minute, nil, logger),
		Logger:           logger,
	}
	mmProxyDeps.OnPostCreated = events.postObserver(os.Getenv("PRODUCT_EVENTS_INCLUDE_CHAT_POSTS"))
	profileAppearanceSource := publicroutes.PlatformStateUserProfileAppearance(userGWAdapter, blobs)
	openClawControlHandler := brokers.NewOpenClawControlBrokerHandler(brokers.OpenClawControlDeps{
		Runtime: runtimeDeps,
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
		ResolveToolConversation: runtimeDeps.ToolConversation,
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
		Store: voiceTicketStore, ResolveConversation: runtimeDeps.VoiceConversation,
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
		Store: voiceTicketStore, ResolveConversation: runtimeDeps.StartVoiceConversation, ResolveChannel: runtimeDeps.VoiceChannel,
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

	connectorReader := &connectors.Reader{Store: store.Secrets, Encryptor: encryptor}
	projectsAdapter := &projects.PlatformStateProjectsStore{
		TokenReader: connectorReader.ReadAccessToken,
		Store:       store,
		Encryptor:   encryptor,
		ChatHost:    chatHost,
		GitHost:     gitHost,
		GiteaURL:    giteaURL,
		GiteaToken:  giteaToken,
	}
	projectsDeps := projects.ProjectsDeps{
		Store:             projectsAdapter,
		SaveWorkspaceBlob: internalroutes.NewWorkspaceBlobWriter(blobs),
		DeliveryIntents:   projects.NewPostgresDeliveryIntentsStore(pool, "platform"),
		FeaturePolicy:     featurePolicy,
		VerifyToken:       userVerifier,
		CreateLimiter:     middleware.NewRateLimiter(30, time.Minute, nil, logger),
		Logger:            logger,
	}
	platformDeps := internalroutes.PlatformStateAPIDeps{RevokeConnectorGrants: connectorReader.RevokeForDeletion, ReadFreshToken: connectorReader.ReadFreshToken, Github: projects.NewGithubClient(nil), Store: fullPlatformAdapter, ChatHost: chatHost, GitHost: gitHost, WebhookOrigin: strings.TrimSpace(os.Getenv("PRODUCT_EVENTS_WEBHOOK_URL")), Secrets: secrets, Intents: projectsDeps.DeliveryIntents}
	var readRuntimePolicies func(context.Context, []string) (map[string]fleetbroker.RuntimePolicy, error)
	if productModelAccess != nil {
		readRuntimePolicies = productModelAccess.ReadRuntimePolicies
		platformDeps.ReadRuntimePolicies = readRuntimePolicies
	}
	projectsDeps.ProjectPullRequest = platformDeps.ProjectPullRequest
	if gitHost != nil {
		projectsDeps.SeedCheckout = gitHost.SeedCheckpoint
	}
	projectsDeps.ProvisionAgent = platformDeps.ProvisionProjectAgent
	projectsDeps.WelcomeIssue = platformDeps.ProjectWelcomeIssue
	if path := os.Getenv("OCTOGEE_PROJECT_SEED_CATALOG"); path != "" {
		projectsDeps.Seeds, err = projects.LoadSeedCatalog(path)
		if err != nil {
			logger.Error("Invalid project seed templates", servicelogger.Fields{"error": err.Error()})
			os.Exit(1)
		}
	} else {
		projectsDeps.Seeds = projects.BuiltInSeedCatalog()
	}
	projectsHandler := projects.NewProjectsHandler(projectsDeps)
	githubWorkspaceHandler := projects.NewGithubWorkspaceRoutesHandler(projectsDeps)
	projectHomeUIHandler := projects.NewProjectHomeUIHandler(projects.ProjectHomeUIDeps{
		MMInternalURL: mmURL,
		Limiter:       middleware.NewRateLimiter(30, time.Minute, nil, logger),
	})

	sessions := publicroutes.WorkspaceSessions{DB: store, Gateways: userGWAdapter, Chat: chatHost, VerifyToken: userVerifier, MMInternalURL: mmURL, MMAdminToken: mmAdminToken}.Handler()
	workspaceMux := http.NewServeMux()
	workspaceMux.Handle("/display-name", sessions)
	workspaceMux.Handle("/whiteboard/", wbTicketHandler)
	workspaceMux.Handle("/github/", githubWorkspaceHandler)
	workspaceMux.Handle("/import-repo", githubWorkspaceHandler)
	workspaceMux.Handle("/", middleware.RequireAuthenticatedUser(userVerifier, internalroutes.NewPublicWorkspaceHandler(platformDeps, blobs)))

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
		Store: store,
		Pool:  pool,
	}
	adminHandler := publicroutes.NewAdminHandler(publicroutes.AdminDeps{
		Store:       adminAdapter,
		VerifyToken: userVerifier,
		Logger:      logger,
		Limiter:     middleware.NewRateLimiter(300, time.Minute, nil, logger),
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
		APIPublicURL:         apiPublicURL,
		SleepWaker:           sleepWaker,
		GetGatewaySleepState: userGWAdapter.GetGatewaySleepState,
		Logger:               logger,
	})

	routesMux := http.NewServeMux()
	for _, path := range []string{"/api/channels", "/api/channels/", "/api/project-home", "/api/project-home/"} {
		routesMux.Handle(path, sessions)
	}
	picker := brokers.ModelPicker{Runtime: runtimeDeps, VerifyToken: userVerifier, TriggerCredentialSync: platformDeps.TriggerCredentialSync}.Handler()
	for _, route := range []string{"/api/agent-models", "/api/agent-models/", "/api/channel-session-models/"} {
		routesMux.Handle(route, picker)
	}
	connectionRoutes := connections.NewHandler(connections.Deps{TriggerCredentialSync: platformDeps.TriggerCredentialSync, ProductEvents: events.emitEvent, Store: store, VerifyToken: userVerifier, Secrets: secrets, Encryptor: encryptor, Reader: connectorReader})
	for _, path := range []string{"/api/connect", "/api/model-credentials"} {
		routesMux.Handle(path, connectionRoutes)
		routesMux.Handle(path+"/", connectionRoutes)
	}
	publicroutes.MountClusterRoutes(routesMux, publicroutes.ClusterMountConfig{
		MMRestProxyHandler:         publicroutes.NewMattermostRestProxyHandler(mmProxyDeps),
		MattermostMintHandler:      publicroutes.NewMattermostMintHandler(mmProxyDeps),
		MattermostTokenHandler:     publicroutes.NewMattermostTokenHandler(mmProxyDeps),
		StepUpAuthHandler:          publicroutes.NewStepUpAuthHandler(publicroutes.StepUpAuthDeps{Store: userGWAdapter, VerifyToken: userVerifier, Limiter: middleware.NewRateLimiter(60, time.Minute, nil, logger)}),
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
		LoadUser:       middleware.UserIdentityDocument(store),
	})))

	provisioning := fleetbroker.NewProvisioningService(os.Getenv("PROVISIONING_SERVICE_URL"), os.Getenv("PROVISIONING_SERVICE_TOKEN_PATH"), os.Getenv("API_PUBLIC_URL"))
	routesMux.Handle("/internal/fleet/", stripMount("/internal/fleet", fleetbroker.NewHandler(fleetbroker.FleetDeps{
		WebLedger:           ledger,
		WorkspaceAccess:     brokers.WorkspaceAccess{Runtime: runtimeDeps},
		AgentChat:           brokers.AgentChat{Runtime: runtimeDeps, Host: chatHost, Product: productModelAccess, RenderAvatar: publicroutes.RenderAvatarPNG, Limiter: middleware.NewRateLimiter(240, time.Minute, nil, logger)},
		OnUserProvisioned:   events.provisioned,
		OnProjectReady:      platformDeps.DeliverProjectAgent,
		ReadRuntimePolicies: readRuntimePolicies,
		ProvisioningService: provisioning,
		Store:               fleetStore,
		Blobs:               blobs,
		WorkspaceBlobUpload: internalroutes.NewWorkspaceBlobUpload(fleetStore, blobs),
		Secrets:             secrets,
		GitHost:             gitHost,
		ChatHost:            chatHost,
		Logger:              logger,
		Namespace:           namespace,
	})))

	routesMux.Handle("/internal/gitea/", stripMount("/internal/gitea", internalroutes.NewGiteaAdminHandler(internalroutes.GiteaAdminDeps{ProvisioningService: provisioning,
		GitHost: gitHost,
		Store:   fleetStore,
	})))

	routesMux.Handle("/internal/platform/", stripMount("/internal/platform", newInternalPlatformHandler(platformDeps, projectsDeps)))

	routesMux.Handle("/internal/computer/", stripMount("/internal/computer", internalroutes.NewGatewayVmContextHandler(internalroutes.GatewayVmContextDeps{
		Store: fullPlatformAdapter,
	})))

	routesMux.Handle("/api/openclaw-release/", stripMount("/api/openclaw-release", internalroutes.NewOpenClawReleaseHandler(internalroutes.OpenClawReleaseDeps{
		Store:  &openClawReleaseStoreAdapter{store: store},
		Verify: userVerifier,
		Logger: logger,
	})))

	mountImportReaper(routesMux, internalroutes.AgentImportReaperDeps{
		Store: &reaperStoreAdapter{store: store}, Blobs: blobs, Logger: logger,
		BearerToken: firstNonEmptyEnv("AGENT_IMPORT_REAPER_BEARER_TOKEN", "SOCIAL_NOTIFICATION_BEARER_TOKEN"),
	})

	routesMux.Handle("/internal/model-keys/", stripMount("/internal/model-keys", brokers.NewModelKeyIssuerHandler(brokers.ModelKeyIssuerDeps{
		Tokens:      tokenStore,
		GrantMint:   hostedGrants,
		BearerToken: strings.TrimSpace(os.Getenv("GATEWAY_MODEL_KEY_ISSUER_BEARER_TOKEN")),
		TTLSeconds:  ttlSec,
		Limiter:     middleware.NewRateLimiter(1200, time.Minute, nil, logger),
	})))

	routesMux.Handle("/internal/byok/", stripMount("/internal/byok", brokers.NewByokBrokerHandler(brokers.ByokBrokerDeps{
		TurnVerifier: runtimeDeps.VerifyAgentOwner,
		Store:        byokStore,
		Secrets:      secrets,
		TokenStore:   tokenStore,
		GrantMint:    hostedGrants,
		AccessReader: productModelAccess,
	})))

	routesMux.Handle("/internal/openclaw/", stripMount("/internal/openclaw", brokers.NewOpenClawRuntimeHandler(runtimeDeps)))

	routesMux.Handle("/internal/openclaw-control/", stripMount("/internal/openclaw-control", combinedControlMux))
	routesMux.Handle("/internal/voice/", stripMount("/internal/voice", combinedVoiceInternalMux))

	sleepTokenReviewer := k8sauth.NewKubernetesTokenReviewer(k8sauth.KubernetesTokenReviewerOptions{
		ReviewerTokenPath: k8sauth.InClusterIdentityTokenPath,
		CAPath:            k8sauth.InClusterIdentityCAPath,
		Audience:          sleepwake.Audience,
	})
	sleepRoutesMux := http.NewServeMux()
	sleepRoutesMux.Handle("/verify-edge-ticket", publicroutes.NewSleepEdgeTicketVerifyHandler(publicroutes.SleepEdgeTicketVerifyDeps{
		Store: mmProxyAdapter,
		Review: func(ctx context.Context, token string) (k8sauth.ReviewResult, error) {
			return sleepTokenReviewer.Review(ctx, token)
		},
		Namespace:  namespace,
		AllowedSAs: []string{"gateway-router"},
		Logger:     logger,
	}))
	sleepRoutesMux.Handle("/mattermost-webhook", publicroutes.NewSleepMattermostWebhookHandler(publicroutes.SleepMattermostWebhookDeps{
		WakeObservations: mmProxyDeps.WakeObservations,
		Store:            mmProxyAdapter,
		SleepWaker:       sleepWaker,
		Secret:           os.Getenv(publicroutes.SleepWakeWebhookSecretEnv),
		Logger:           logger,
	}))
	routesMux.Handle("/internal/sleep/", stripMount("/internal/sleep", sleepRoutesMux))

	routesMux.Handle("/internal/connectors/", stripMount("/internal/connectors", brokers.NewConnectorTokenBrokerHandler(brokers.ConnectorTokenBrokerDeps{
		Store: fleetStore, ReadFreshToken: connectorReader.ReadFreshToken,
	})))

	authDeps := brokers.AuthBrokersDeps{
		ResolveFileTarget:  brokers.NewWorkspaceFileResolver(fullPlatformAdapter),
		TurnVerifier:       turnVerifier,
		VerifyOwnerTurn:    runtimeDeps.VerifyOwnerAutomation,
		Store:              &authBrokersStoreAdapter{store: store},
		VerifyChannelReady: runtimeDeps.ChannelReadiness,
		AutomationLimiter:  middleware.NewRateLimiter(240, time.Minute, nil, logger),
	}
	routesMux.Handle("/internal/workspace-commit/", stripMount("/internal/workspace-commit", brokers.NewWorkspaceCommitProofBrokerHandler(authDeps)))
	routesMux.Handle("/internal/workspace-git/", authenticatedUserBroker("/internal/workspace-git", userVerifier, brokers.NewWorkspaceGitAuthorizationBrokerHandler(authDeps)))
	routesMux.Handle("/internal/automations/", authenticatedUserBroker("/internal/automations", userVerifier, brokers.NewAutomationAuthorizationBrokerHandler(authDeps)))
	routesMux.Handle("/internal/owner-automations/", stripMount("/internal/owner-automations", brokers.NewOwnerAutomationAuthorizationBrokerHandler(authDeps)))
	routesMux.Handle("/internal/channel-agent-readiness/", authenticatedUserBroker("/internal/channel-agent-readiness", userVerifier, brokers.NewChannelReadinessAuthorizationBrokerHandler(authDeps)))

	imports := brokers.AgentImportDeps{Store: &agentImportStoreAdapter{store: store}, DB: store, Blobs: blobs, Features: featurePolicy}
	imports.BindProduct(productModelAccess, chatHost)
	imports.ReadGithubToken = func(ctx context.Context, uid string) (string, error) {
		token, _, err := connectorReader.ReadFreshToken(ctx, uid, "github")
		return token, err
	}
	imports.ListGithubRepos = platformDeps.ListGithubSources
	imports.ReadGithubSize = func(ctx context.Context, owner, repo, token string) (int64, error) {
		body, status, err := platformDeps.Github.GetRepo(ctx, owner, repo, token)
		size, ok := body["size"].(float64)
		if err != nil || status != 200 || !ok || size < 0 || size >= 1<<53 || size != float64(int64(size)) {
			return 0, errors.New("GitHub repository size unavailable")
		}
		return int64(size), nil
	}
	routesMux.Handle("/internal/agent-imports/", authenticatedUserBroker("/internal/agent-imports", userVerifier, brokers.NewAgentImportBrokerHandler(imports)))

	credProtected := &gatewayAndSidecarMux{
		next: routesMux,
		gatewayCredMW: func(next http.Handler) http.Handler {
			return middleware.NewGatewayCredentialAuthMiddleware(middleware.GatewayCredentialAuthOptions{
				Reviewer:         reviewers.Gateway,
				Store:            tenantAdapter,
				TokenHeader:      k8sauth.GatewayCredentialTokenHeader,
				Audience:         k8sauth.GatewayCredentialTokenAudience,
				Namespace:        namespace,
				GatewayNamespace: gatewayNamespace,
				Logger:           logger,
			}, next)
		},
		sidecarMW: func(next http.Handler) http.Handler {
			return middleware.NewGatewayCredentialAuthMiddleware(middleware.GatewayCredentialAuthOptions{
				Reviewer:         reviewers.Sidecar,
				Store:            tenantAdapter,
				TokenHeader:      k8sauth.SidecarBrokerTokenHeader,
				Audience:         k8sauth.SidecarBrokerTokenAudience,
				Namespace:        namespace,
				GatewayNamespace: gatewayNamespace,
				Logger:           logger,
			}, next)
		},
	}

	enforced, err := middleware.NewTenantRouter(middleware.TenantEnforcementOptions{
		Store:           tenantAdapter,
		OnAccess:        middleware.TenantAccessLogger(logger),
		ReadFlowGateway: brokers.SubscriptionFlowGatewayReader(byokStore),
		ProductRoutes:   productRoutes,
		Logger:          logger,
	}, middleware.InternalUpstreamProxyOptions{
		Routes:     upstreamRoutes,
		SigningKey: strings.TrimSpace(os.Getenv("INTERNAL_PROXY_SIGNING_KEY")),
		Logger:     logger,
	}, credProtected)
	if err != nil {
		logger.Error("Failed to initialize internal upstream proxy", servicelogger.Fields{"error": err.Error()})
		os.Exit(1)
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

	mmWSProxy := publicroutes.NewMattermostWSProxy(publicroutes.MattermostWSDeps{
		MMInternalURL:           mmURL,
		ShutdownCtx:             ctx,
		Store:                   mmProxyAdapter,
		VerifyToken:             userVerifier,
		VerifyAuthChallengeUser: publicroutes.NewMattermostWSChallengeUserVerifier(mmURL, mmCredsCache, mmProxyAdapter, nil),
		Logger:                  logger,
	})
	defer mmWSProxy.Close()

	wsRouter := &wsUpgradeMux{
		next:       enforced,
		whiteboard: wbUpgradeHandler,
		voiceRelay: voiceRelayUpgradeHandler,
		openAILive: openAILiveUpgradeHandler,
		mattermost: mmWSProxy,
	}

	bound := middleware.NewTenantBindingMiddleware(middleware.TenantBindingMiddlewareOptions{
		Reviewer:         reviewers.Tenant,
		Store:            tenantAdapter,
		Namespace:        namespace,
		GatewayNamespace: gatewayNamespace,
		Metrics:          metrics,
		Logger:           logger,
	}, wsRouter)

	appHandler := server.Wrap(bound, server.Options{
		TenantBinding: healthState.Get,
		Logger:        logger,
		Metrics:       metrics,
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
		IdleTimeout:       75 * time.Second,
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

	// Older workspaces may have no /ui command or a stale callback. New
	// workspace commands are created by the provisioning service.
	if chatHost != nil && mmAdminToken != "" {
		go func() {
			summary, err := convergeControlUICommands(ctx, os.Getenv("K8S_NAMESPACE"), chatHost, store.Workspaces.FindByMattermostTeamID)
			if err != nil {
				logger.Warn("Mattermost /ui command reconciliation did not finish")
				return
			}
			logger.Info("Mattermost /ui command reconciliation finished", summary)
		}()
	}

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutdownCtx)
}

type mmProxyStoreAdapter struct {
	store *platformstate.Store
}

func (a *mmProxyStoreAdapter) GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	return a.store.Users.Get(ctx, uid)
}

func (a *mmProxyStoreAdapter) GetUserAccount(ctx context.Context, uid string) (*platformstate.UserAccountRecord, error) {
	return a.store.UserAccounts.Get(ctx, uid)
}

func (a *mmProxyStoreAdapter) GetAgentIdentity(ctx context.Context, uid string) (map[string]any, error) {
	return a.store.Workspaces.GetAgentIdentity(ctx, uid)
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

func (a *mmProxyStoreAdapter) GetGatewayTicket(ctx context.Context, ticketID string) (*platformstate.GatewayTicket, error) {
	return a.store.Access.GetGatewayTicket(ctx, ticketID)
}

func (a *mmProxyStoreAdapter) GetControlTicket(ctx context.Context, ticketHash string) (*platformstate.ControlTicket, error) {
	return a.store.Access.GetControlTicket(ctx, ticketHash)
}

func (a *mmProxyStoreAdapter) FindWorkspaceChannelByMattermostID(ctx context.Context, mmChannelID string) (*platformstate.WorkspaceChannel, error) {
	return a.store.Workspaces.FindChannelByMattermostID(ctx, mmChannelID)
}

func (a *mmProxyStoreAdapter) FindUserByMattermostUserID(ctx context.Context, mmUserID string) (*platformstate.PlatformUserRecord, error) {
	return a.store.Users.FindByMattermostUserID(ctx, mmUserID)
}

func (a *mmProxyStoreAdapter) RecordMattermostWake(ctx context.Context, gatewayID string, observedAt time.Time) (int64, error) {
	return a.recordWake(ctx, gatewayID, observedAt, nil)
}

func (a *mmProxyStoreAdapter) RecordMattermostWebhook(ctx context.Context, gatewayID string, observedAt time.Time, key [32]byte) (int64, error) {
	return a.recordWake(ctx, gatewayID, observedAt, &key)
}

func (a *mmProxyStoreAdapter) recordWake(ctx context.Context, gatewayID string, observedAt time.Time, key *[32]byte) (int64, error) {
	at, err := a.observeWake(ctx, gatewayID, observedAt, key)
	if err != nil {
		return 0, err
	}
	err = a.store.SleepState.RequestMattermostWake(ctx, gatewayID, at)
	// Only a pinned webhook receipt can supply a durable timestamp
	// for an immediate wake when the schedule update fails.
	if err != nil && key == nil {
		return 0, err
	}
	return at, err
}

func (a *mmProxyStoreAdapter) PreserveMattermostReceipt(ctx context.Context, gatewayID string, observedAt time.Time, key [32]byte) error {
	_, err := a.observeWake(ctx, gatewayID, observedAt, &key)
	return err
}

func (a *mmProxyStoreAdapter) observeWake(ctx context.Context, gatewayID string, observedAt time.Time, key *[32]byte) (int64, error) {
	// Preserve queue and connection wait time without comparing wall clocks
	// from the API and controller. The replay boundary uses PostgreSQL time.
	conn, err := a.store.Pool().Acquire(ctx)
	if err != nil {
		return 0, err
	}
	at, err := wakeTime(observedAt, time.Now, func() (int64, error) {
		var now int64
		err := conn.QueryRow(ctx, `SELECT floor(extract(epoch FROM statement_timestamp()) * 1000)::bigint`).Scan(&now)
		return now, err
	})
	conn.Release()
	if err != nil {
		return 0, err
	}
	if key != nil {
		at, err = a.store.SleepState.RememberWebhookTime(ctx, gatewayID, *key, at)
		if err != nil {
			return 0, err
		}
	}
	return at, nil
}

// The database clock sample falls between sending the query and receiving
// the result. Use the latest possible event time to avoid dropping a real
// wake. Resample a slow round trip and intersect the two upper bounds so a
// pause before the first query cannot push an old post into a later cycle.
func wakeTime(observed time.Time, now func() time.Time, sample func() (int64, error)) (int64, error) {
	var latest int64
	for attempt := 0; attempt < 2; attempt++ {
		start := now()
		db, err := sample()
		if err != nil {
			return 0, err
		}
		upper := max(int64(1), db-max(int64(0), start.Sub(observed).Milliseconds()))
		if attempt == 0 || upper < latest {
			latest = upper
		}
		if now().Sub(start) < time.Millisecond {
			break
		}
	}
	return latest, nil
}

func (a *mmProxyStoreAdapter) GetGatewaySleepState(ctx context.Context, gatewayID string) (*platformstate.GatewaySleepState, error) {
	return a.store.SleepState.Get(ctx, gatewayID)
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

type artifactWorkspaceResolverAdapter struct {
	store *platformstate.Store
}

func (a *artifactWorkspaceResolverAdapter) FindWorkspaceByMattermostTeamID(ctx context.Context, teamID string) (*platformstate.WorkspaceRecord, error) {
	return a.store.Workspaces.FindByMattermostTeamID(ctx, teamID)
}

func (a *artifactWorkspaceResolverAdapter) GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	return a.store.Users.Get(ctx, uid)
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

func (a *reaperStoreAdapter) ListExpiredAgentImports(ctx context.Context, now int64, limit int) ([]platformstate.AgentImportRecord, error) {
	return a.store.Jobs.ListExpiredAgentImports(ctx, now, limit)
}

func (a *reaperStoreAdapter) DeleteAgentImport(ctx context.Context, uid, importID string) error {
	return a.store.Jobs.DeleteAgentImport(ctx, uid, importID)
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

func (a *authBrokersStoreAdapter) FindChannelByMattermostID(ctx context.Context, id string) (*platformstate.WorkspaceChannel, error) {
	return a.store.Workspaces.FindChannelByMattermostID(ctx, id)
}

func (a *authBrokersStoreAdapter) ListProjectMembers(ctx context.Context, workspaceSlug, projectSlug, uid string) ([]platformstate.WorkspaceProjectMember, error) {
	return a.store.Workspaces.ListProjectMembers(ctx, workspaceSlug, projectSlug, uid)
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

func mountImportReaper(mux *http.ServeMux, deps internalroutes.AgentImportReaperDeps) {
	handler := internalroutes.NewAgentImportReaperHandler(deps)
	mux.Handle("/api/agent-import-reaper", handler)
	mux.Handle("/api/agent-import-reaper/{$}", handler)
}

func newInternalPlatformHandler(platform internalroutes.PlatformStateAPIDeps, project projects.ProjectsDeps) http.Handler {
	platform.ProjectCreator = projects.NewProductProjectHandler(project)
	platform.ProjectRetrier = projects.NewProductProjectRetryHandler(project)
	return internalroutes.NewPlatformStateAPIHandler(platform)
}

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	coreturncap "github.com/octogee-ai/octogee-cloud/core/go/turncap"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/chatproxy"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/edgeroutes"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/egress"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/internalroutes"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/logging"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/metrics"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/mobilegateway"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawcontrol"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/rollroster"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/turncap"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/vmroutes"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/voice"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/webauthn"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/workspace"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/builderidentity"
)

func ValidateRequiredEnv(getenv func(string) string, isProd bool) []string {
	if !isProd {
		return nil
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	if strings.TrimSpace(getenv("GCP_PROJECT_ID")) == "" {
		return []string{"GCP_PROJECT_ID"}
	}
	return nil
}

func normalizeOrigin(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return raw
	}
	return u.Scheme + "://" + u.Host
}

type Config struct {
	Getenv                  func(string) string
	Logger                  *logging.Logger
	Metrics                 *metrics.EdgeMetrics
	IdentityProvider        auth.UserIdentityProvider
	RosterStore             *rollroster.Store
	RosterSubscription      rollroster.SubscribeFunc
	ControlSurface          *openclawcontrol.Surface
	ControlBroker           openclawcontrol.Broker
	MobileBroker            mobilegateway.Broker
	ControlAuthCache        *openclawcontrol.AuthorizationCache
	ChatProxy               *chatproxy.ChatProxy
	MMHTTPProxy             http.Handler
	VMEgressService         *egress.VmEgressService
	PasskeyHost             *webauthn.PasskeyLinkHost
	WebAuthnProxy           *webauthn.CdpProxy
	VMEgressHandler         http.Handler
	VMPasskeysHandler       http.Handler
	VMSessionsHandler       http.Handler
	InternalVMHandler       http.Handler
	VMEgressRouter          *vmroutes.VMEgressRouter
	VMPasskeysRouter        *vmroutes.VMPasskeysRouter
	WorkspaceGitHandler     http.Handler
	AgentProfileHandler     http.Handler
	WorkspaceRolesHandler   http.Handler
	AutomationsHandler      http.Handler
	AgentImportsHandler     http.Handler
	AgentExportsHandler     http.Handler
	ByosubAuthHandler       http.Handler
	ByosubHealthHandler     http.Handler
	ChannelReadinessHandler http.Handler
	ChannelRunHandler       http.Handler
	ChatModelHandler        http.Handler
	TerminalRouter          *edgeroutes.TerminalRouter
	ToolSurface             *edgeroutes.ToolSurface
	ProjectPersistence      *internalroutes.PersistenceService
	ProjectPersistHandler   http.Handler
	WorkspaceCommitHandler  http.Handler
	OwnerAutomationsHandler http.Handler
	TurnRegistry            *turncap.Registry
	TurnCapabilityHandler   http.Handler
	ConnectorsHandler       http.Handler
	ConnectorApprovals      http.Handler
	ByotSyncHandler         http.Handler
	VoiceEventRelay         *voice.VoiceEventRelay
	VoiceMigrationRegistry  *voice.VoiceMigrationRegistry
	VoiceMigrationHandler   http.Handler
	VoiceRouteConfig        *voice.VoiceRouteConfig
	ClaimedOwnerUID         func() string
	ClaimedOwnerSlug        func() string
	DashboardBridgeOn       *bool
	DisableBackgroundBoot   bool
	InternalTokenReviewer   *auth.TokenReviewer
	Now                     func() time.Time
}

type Server struct {
	cfg              Config
	getenv           func(string) string
	logger           *logging.Logger
	metrics          *metrics.EdgeMetrics
	wsRouter         *ws.UpgradeRouter
	wsTracker        *ws.ConnTracker
	draining         atomic.Bool
	trustHops        int
	allowedOrigins   []string
	gatewayID        string
	revisionID       string
	gatewayClass     string
	rosterGate       *rollroster.UpgradeGate
	handler          http.Handler
	activity         *ActivityTracker
	tokenReviewer    *auth.TokenReviewer
	brokeredIDProv   *auth.BrokeredUserIdentityProvider
	controlSurface   *openclawcontrol.Surface
	controlAuthCache *openclawcontrol.AuthorizationCache
	dashboardEnabled bool

	mu                sync.Mutex
	stopFns           []func()
	capabilityHB      *openclawcontrol.CapabilityHeartbeat
	egressStarted     bool
	cdpStarted        bool
	chatDemandStarted bool
}

func gatewayIDFromContext(r *http.Request) string {
	return edgeroutes.GatewayIDFromContext(r)
}

func withGatewayID(r *http.Request, gwID string) *http.Request {
	return edgeroutes.WithGatewayID(r, gwID)
}

func New(cfg Config) (*Server, error) {
	getenv := cfg.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	logger := cfg.Logger
	if logger == nil {
		logger = logging.NewServiceLogger("gateway-edge")
	}
	edgeMetrics := cfg.Metrics
	if edgeMetrics == nil {
		edgeMetrics = metrics.NewEdgeMetrics()
	}
	trustHops, err := auth.TrustProxyHopsFromEnv(getenv("OCTOGEE_TRUST_PROXY_HOPS"))
	if err != nil {
		return nil, err
	}
	allowedOrigins, err := auth.ParsePublicAppOrigins(getenv("PUBLIC_APP_ORIGINS"))
	if err != nil {
		return nil, err
	}

	gatewayID := strings.TrimSpace(getenv("GATEWAY_ID"))
	revisionID := strings.TrimSpace(getenv("GATEWAY_REVISION_ID"))
	gatewayClass := "shared"
	if auth.IsIsolatedGatewayClassValue(getenv("GATEWAY_CLASS")) {
		gatewayClass = "isolated"
	}

	dashboardEnabled := getenv("OPENCLAW_DASHBOARD_BRIDGE_ENABLED") == "true"
	if cfg.DashboardBridgeOn != nil {
		dashboardEnabled = *cfg.DashboardBridgeOn
	}
	agentProfileEnabled := getenv("GATEWAY_AGENT_PROFILE_ENABLED") == "true"

	var idProvider auth.UserIdentityProvider = cfg.IdentityProvider
	var brokeredIDProv *auth.BrokeredUserIdentityProvider
	if bp, ok := idProvider.(*auth.BrokeredUserIdentityProvider); ok {
		brokeredIDProv = bp
	}
	if idProvider == nil && strings.TrimSpace(getenv("OPENCLAW_RUNTIME_BROKER_URL")) != "" {
		bp, err := auth.NewBrokeredUserIdentityProvider(auth.BrokeredUserIdentityOptions{
			GatewayID: gatewayID,
			BrokerURL: getenv("OPENCLAW_RUNTIME_BROKER_URL"),
			Getenv:    getenv,
		})
		if err != nil {
			return nil, err
		}
		idProvider = bp
		brokeredIDProv = bp
	}

	rosterStore := cfg.RosterStore
	var rosterUpgradeGate *rollroster.UpgradeGate
	var stopRosterSub func()
	if rosterStore == nil && revisionID != "" && gatewayID != "" {
		sub := cfg.RosterSubscription
		if sub == nil {
			brokerURL := strings.TrimSpace(getenv("FLEET_BROKER_URL"))
			if brokerURL == "" {
				brokerURL = strings.TrimSpace(getenv("OCTOGEE_API_URL"))
			}
			if brokerURL == "" {
				ns := strings.TrimSpace(getenv("CONTROL_PLANE_NAMESPACE"))
				if ns == "" {
					ns = strings.TrimSpace(getenv("K8S_NAMESPACE"))
				}
				if ns == "" {
					ns = "octogee"
				}
				brokerURL = fmt.Sprintf("http://octogee-api.%s.svc.cluster.local:3001", ns)
			}
			sub = rollroster.CreateBrokerSubscription(rollroster.BrokerOptions{
				BrokerURL:  brokerURL,
				GatewayID:  gatewayID,
				RevisionID: revisionID,
				Getenv:     getenv,
			})
		}
		rosterStore = rollroster.NewStore(rollroster.StoreOptions{
			Subscribe: sub,
			Log:       func(msg string) { logger.Warn(msg, nil) },
		})
	}
	if rosterStore != nil && revisionID != "" && gatewayID != "" {
		rosterUpgradeGate = rollroster.NewUpgradeGate(rollroster.GateOptions{
			Store:          rosterStore,
			GatewayID:      gatewayID,
			SelfRevisionID: revisionID,
			Log:            func(msg string) { logger.Warn(msg, nil) },
		})
	}

	var controlSurface *openclawcontrol.Surface = cfg.ControlSurface
	controlAuthCache := cfg.ControlAuthCache
	if dashboardEnabled && controlSurface == nil {
		broker := cfg.ControlBroker
		if broker == nil && strings.TrimSpace(getenv("OPENCLAW_RUNTIME_BROKER_URL")) != "" {
			broker = openclawcontrol.NewHTTPBroker(getenv("OPENCLAW_RUNTIME_BROKER_URL"), nil, "", getenv)
		}
		if controlAuthCache == nil && broker != nil {
			controlAuthCache = openclawcontrol.NewAuthorizationCache(broker, 30*time.Second)
		}
		var storeFacade *rollroster.Store = rosterStore
		claimedOwnerUID := cfg.ClaimedOwnerUID
		if claimedOwnerUID == nil && gatewayClass == "isolated" {
			claimedOwnerUID = builderidentity.ClaimedOwnerUID(getenv)
		}
		serving := openclawcontrol.NewWorkspaceServingResolver(gatewayClass, claimedOwnerUID, storeFacade)
		appOrigin := normalizeOrigin(strings.TrimSpace(getenv("APP_URL")))
		if appOrigin == "" {
			appOrigin = normalizeOrigin(strings.TrimSpace(getenv("APP_PUBLIC_URL")))
		}
		cs, err := openclawcontrol.NewSurface(openclawcontrol.SurfaceOptions{
			GatewayID:        gatewayID,
			RevisionID:       revisionID,
			GatewayClass:     gatewayClass,
			AppOrigin:        appOrigin,
			APIOrigin:        normalizeOrigin(strings.TrimSpace(getenv("API_PUBLIC_URL"))),
			Broker:           broker,
			AuthCache:        controlAuthCache,
			WorkspaceServing: serving,
			Metrics:          edgeMetrics,
			Logger:           logger,
			Getenv:           getenv,
			TrustHops:        trustHops,
		})
		if err != nil {
			return nil, err
		}
		controlSurface = cs
	}

	turnReg := cfg.TurnRegistry
	if turnReg == nil {
		var turnSigner *coreturncap.Signer
		if keyPEM := strings.TrimSpace(getenv("TURN_CAPABILITY_SIGNING_KEY")); keyPEM != "" {
			var serr error
			turnSigner, serr = coreturncap.NewSignerFromPEM(keyPEM)
			if serr != nil {
				return nil, fmt.Errorf("invalid TURN_CAPABILITY_SIGNING_KEY: %w", serr)
			}
		}
		turnReg = turncap.NewRegistry(turncap.RegistryConfig{
			GatewayID: gatewayID,
			Signer:    turnSigner,
		})
	}
	turnCapH := cfg.TurnCapabilityHandler
	if turnCapH == nil {
		turnCapH = turncap.NewLoopbackHandler(turncap.HandlerDeps{
			Registry:     turnReg,
			GatewayToken: strings.TrimSpace(getenv("OPENCLAW_GATEWAY_TOKEN")),
		})
	}

	cp := cfg.ChatProxy
	if cp == nil {
		mmURL := strings.TrimSpace(getenv("MM_INTERNAL_URL"))
		if mmURL == "" {
			mmURL = "https://mm-test.invalid"
		}
		var interactionHandler http.HandlerFunc
		if gwID := getenv("GATEWAY_ID"); gwID != "" && getenv("AGENT_CONTROL_ROUTER_PUBLIC_KEY") != "" {
			ih, err := chatproxy.NewMattermostInteractionHandler(chatproxy.InteractionProxyConfig{
				GatewayID:       gwID,
				RouterPublicKey: getenv("AGENT_CONTROL_ROUTER_PUBLIC_KEY"),
				TargetOrigin:    getenv("OPENCLAW_GATEWAY_URL"),
				Log:             func(msg string, fields logging.Fields) { logger.Warn(msg, fields) },
			})
			if err == nil {
				interactionHandler = ih
			}
		}
		var rb chatproxy.RuntimeBroker
		if brokerURL := strings.TrimSpace(getenv("OPENCLAW_RUNTIME_BROKER_URL")); brokerURL != "" && gatewayID != "" {
			rb = chatproxy.NewHTTPRuntimeBroker(brokerURL, gatewayID, nil, "", getenv)
		}
		cp = chatproxy.NewChatProxy(chatproxy.ProxyConfig{
			GatewayID:          gatewayID,
			MMInternalURL:      mmURL,
			OpenClawGatewayURL: getenv("OPENCLAW_GATEWAY_URL"),
			RuntimeBroker:      rb,
			UpgradeGate:        rosterUpgradeGate,
			Metrics:            edgeMetrics,
			Logger:             logger,
			InteractionHandler: interactionHandler,
			TurnRegistry:       turnReg,
			Getenv:             getenv,
		})
	}

	vmCtrlURL, err := vmroutes.ResolveVMControlURL(getenv)
	if err != nil {
		return nil, err
	}

	egSvc := cfg.VMEgressService
	if egSvc == nil {
		var browserApply func(egress.Mode)
		if vmCtrlURL != "" {
			bSync := egress.NewBrowserModeSync(
				egress.ControlAPIModePoster(vmCtrlURL, nil, nil, getenv),
				func(msg string, meta map[string]any) { logger.Warn(msg, meta) },
				func(msg string, meta map[string]any) { logger.Error(msg, meta) },
				nil,
			)
			browserApply = bSync.Apply
		} else {
			browserApply = func(mode egress.Mode) {
				if vmroutes.IsGatewayVM(getenv) {
					logger.Error("[computer-egress] no desktop control URL; the VM's browser cannot follow the egress mode", map[string]any{"mode": string(mode)})
				}
			}
		}
		egSvc = egress.NewVmEgressService(egress.ServiceOptions{
			Store:   egress.NewBrokerStore(egress.BrokerStoreOptions{Getenv: getenv}),
			Browser: browserApply,
			Log:     func(msg string, meta map[string]any) { logger.Info(msg, meta) },
		})
	}

	passHost := cfg.PasskeyHost
	if passHost == nil {
		passHost = webauthn.NewPasskeyLinkHost(webauthn.PasskeyLinkHostOptions{
			Log: func(msg string, meta map[string]any) { logger.Warn(msg, meta) },
		})
	}

	cdpProxy := cfg.WebAuthnProxy
	if cdpProxy == nil {
		cdpURL := strings.TrimSpace(getenv("GATEWAY_COMPUTER_CDP_URL"))
		if cdpURL == "" {
			cdpURL = vmroutes.DefaultCDPURL
		}
		cdpProxy = webauthn.NewCdpProxy(webauthn.CdpProxyOptions{
			CdpURL:            cdpURL,
			Handle:            passHost.Request,
			PlatformAvailable: passHost.PlatformAuthenticator,
			Log:               func(msg string, meta map[string]any) { logger.Info(msg, meta) },
		})
	}

	requireUID := func(next http.Handler) http.Handler {
		if idProvider == nil {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				auth.WriteJSONError(w, http.StatusUnauthorized, "Authentication required")
			})
		}
		return auth.RequireAuthenticatedUID(idProvider, next)
	}
	authFailures := auth.NewAuthenticationFailureLimit(1200, time.Minute, trustHops)
	authenticated := func(limits ...auth.UserRequestLimit) func(http.Handler) http.Handler {
		perUser := auth.NewUserRequestLimits(limits...)
		return func(next http.Handler) http.Handler {
			if idProvider == nil {
				return requireUID(next)
			}
			return authFailures.RequireAuthenticatedUID(idProvider, perUser.Middleware(next))
		}
	}
	adminResolver := vmroutes.DefaultAdminAccessResolver(vmroutes.NativeAdminAccessOptions{Getenv: getenv})

	egRouter := cfg.VMEgressRouter
	if egRouter == nil {
		egRouter = vmroutes.NewVMEgressRouter(vmroutes.EgressRouterOptions{
			Service:       egSvc,
			Getenv:        getenv,
			ResolveAccess: adminResolver,
			AuthMW:        authenticated(auth.UserRequestLimit{Method: http.MethodGet, Path: "/egress", Limit: 180}, auth.UserRequestLimit{Method: http.MethodPost, Path: "/egress/mode", Limit: 60}, auth.UserRequestLimit{Method: http.MethodPost, Path: "/egress/ticket", Limit: 60}),
			Log:           func(msg string, meta map[string]any) { logger.Warn(msg, meta) },
		})
	}
	pkRouter := cfg.VMPasskeysRouter
	if pkRouter == nil {
		pkRouter = vmroutes.NewVMPasskeysRouter(vmroutes.PasskeysRouterOptions{
			Host:          passHost,
			Available:     func() bool { return vmroutes.IsGatewayVM(getenv) },
			Getenv:        getenv,
			ResolveAccess: adminResolver,
			AuthMW:        authenticated(auth.UserRequestLimit{Method: http.MethodPost, Path: "/passkeys/ticket", Limit: 60}),
			Log:           func(msg string, meta map[string]any) { logger.Warn(msg, meta) },
		})
	}

	sudoHTTP := vmroutes.NewVMSudoRouter(vmroutes.SudoRouterOptions{
		SocketPath:    vmroutes.SudoGrantSocketPath,
		Getenv:        getenv,
		ResolveAccess: adminResolver,
		AuthMW:        authenticated(auth.UserRequestLimit{Method: http.MethodGet, Path: "/sudo", Limit: 180}, auth.UserRequestLimit{Method: http.MethodPost, Path: "/sudo/authorize", Limit: 60}),
		Log:           func(msg string, meta map[string]any) { logger.Warn(msg, meta) },
	}).Handler(gatewayIDFromContext)

	egHTTP := cfg.VMEgressHandler
	if egHTTP == nil {
		egHTTP = egRouter.Handler(gatewayIDFromContext)
	}
	pkHTTP := cfg.VMPasskeysHandler
	if pkHTTP == nil {
		pkHTTP = pkRouter.Handler(gatewayIDFromContext)
	}
	sessHTTP := cfg.VMSessionsHandler
	if sessHTTP == nil {
		cdpURL := strings.TrimSpace(getenv("GATEWAY_COMPUTER_CDP_URL"))
		if cdpURL == "" {
			cdpURL = vmroutes.DefaultCDPURL
		}
		sessHTTP = vmroutes.NewVMSessionsHandler(vmroutes.VMSessionsDeps{
			LocalGatewayID: func() string { return getenv("GATEWAY_ID") },
			Available:      vmroutes.IsGatewayVM(getenv),
			ResolveAccess:  adminResolver,
			ApplyCookies: func(ctx context.Context, cookies []vmroutes.CdpCookie) (vmroutes.CdpCookieOutcome, error) {
				return vmroutes.ApplyCookiesOverCdp(ctx, cookies, vmroutes.ApplyCookiesDeps{CdpURL: cdpURL})
			},
			AuthMW: authenticated(auth.UserRequestLimit{Method: http.MethodPost, Path: "/sessions/import", Limit: 60}),
			Log:    func(msg string, meta map[string]any) { logger.Info(msg, meta) },
		}, gatewayIDFromContext)
	}

	tokenReviewer := cfg.InternalTokenReviewer
	if tokenReviewer == nil {
		tokenReviewer = auth.NewTokenReviewer(auth.K8sReviewerOptions{Getenv: getenv})
	}
	var internalReviewer auth.Reviewer = tokenReviewer.Review
	if cfg.InternalTokenReviewer == nil {
		dispatched, revErr := auth.NewGatewayInternalReviewer(getenv, tokenReviewer.Review)
		if revErr == nil {
			internalReviewer = dispatched
		} else {
			internalReviewer = nil
		}
	}

	internalVM := cfg.InternalVMHandler
	if internalVM == nil {
		internalAuth := func(next http.Handler) http.Handler {
			return auth.RequireGatewayInternalAuth(auth.InternalAuthOptions{
				Reviewer: internalReviewer,
				Getenv:   getenv,
			}, next)
		}
		internalVM = vmroutes.NewInternalVMHandler(vmroutes.InternalVMRouterDeps{
			ControlURL:   vmCtrlURL,
			Getenv:       getenv,
			InternalAuth: internalAuth,
			Log:          func(msg string, meta map[string]any) { logger.Warn(msg, meta) },
		})
	}

	wsGitH := cfg.WorkspaceGitHandler
	if wsGitH == nil {
		wsGitH = workspace.NewWorkspaceGitHandler(workspace.GitHandlerDeps{
			Getenv: getenv,
			Logger: logger,
		}, gatewayIDFromContext)
	}
	agentProfH := cfg.AgentProfileHandler
	if agentProfH == nil && agentProfileEnabled {
		agentProfH = workspace.NewWorkspaceAgentProfileHandler(workspace.AgentProfileDeps{
			Getenv: getenv,
			Logger: logger,
		}, gatewayIDFromContext)
	}
	wsRolesH := cfg.WorkspaceRolesHandler
	if wsRolesH == nil {
		wsRolesH = workspace.NewWorkspaceRolesHandler(workspace.WorkspaceRolesDeps{
			AuthMW: authenticated(),
			Getenv: getenv,
		}, gatewayIDFromContext)
	}

	claimedSlug := cfg.ClaimedOwnerSlug
	if claimedSlug == nil {
		claimedSlug = func() string { return "" }
		if auth.IsIsolatedGatewayClassValue(getenv("GATEWAY_CLASS")) {
			claimedSlug = builderidentity.ClaimedSlug(getenv)
		}
	}

	projPersistH := cfg.ProjectPersistHandler
	if projPersistH == nil {
		svc := cfg.ProjectPersistence
		if svc == nil {
			svc = internalroutes.NewPersistenceService(internalroutes.ProjectPersistenceDeps{
				Getenv:           getenv,
				Logger:           logger,
				Reviewer:         internalReviewer,
				ClaimedOwnerSlug: claimedSlug,
			})
		}
		projPersistH = internalroutes.NewProjectPersistenceHandler(svc)
	}
	wsCommitH := cfg.WorkspaceCommitHandler
	if wsCommitH == nil {
		wsCommitH = internalroutes.NewWorkspaceCommitHandler(internalroutes.WorkspaceCommitDeps{
			Getenv:               getenv,
			Logger:               logger,
			TurnSignerConfigured: turnReg.HasSigner,
		})
	}
	ownerAutoH := cfg.OwnerAutomationsHandler
	if ownerAutoH == nil {
		ownerAutoH = internalroutes.NewInternalOwnerAutomationsHandler(internalroutes.OwnerAutomationDeps{
			Getenv:               getenv,
			Logger:               logger,
			TurnSignerConfigured: turnReg.HasSigner,
			TurnVerifier:         turnReg.Verifier(),
		})
	}
	connectorsH := cfg.ConnectorsHandler
	if connectorsH == nil {
		connectorsH = internalroutes.NewInternalConnectorsHandler(internalroutes.ConnectorsDeps{
			Getenv:           getenv,
			Logger:           logger,
			Reviewer:         internalReviewer,
			ClaimedOwnerSlug: claimedSlug,
		})
	}
	connApprovalsH := cfg.ConnectorApprovals
	if connApprovalsH == nil {
		connApprovalsH = internalroutes.NewInternalConnectorApprovalsHandler(internalroutes.ConnectorApprovalsDeps{
			Getenv: getenv,
			Logger: logger,
		}, gatewayIDFromContext)
	}
	byotSyncH := cfg.ByotSyncHandler
	if byotSyncH == nil {
		byotSyncH = internalroutes.NewByotSyncHandler(internalroutes.ByotSyncDeps{
			Getenv: getenv,
			Logger: logger,
		})
	}

	automationsH := cfg.AutomationsHandler
	if automationsH == nil {
		automationsH = edgeroutes.NewAutomationsHandler(edgeroutes.AutomationsConfig{
			AuthMW: authenticated(auth.UserRequestLimit{Method: http.MethodPost, Path: "/rpc", Limit: 120}),
			Getenv: getenv,
		})
	}
	agentImportsH := cfg.AgentImportsHandler
	if agentImportsH == nil {
		agentImportsH = edgeroutes.NewAgentImportsHandler(edgeroutes.AgentImportsConfig{
			AuthMW: authenticated(),
			Getenv: getenv,
		})
	}
	agentExportsH := cfg.AgentExportsHandler
	if agentExportsH == nil {
		agentExportsH = edgeroutes.NewAgentExportsHandler(edgeroutes.AgentExportsConfig{
			AuthMW: authenticated(auth.UserRequestLimit{Method: http.MethodGet, Path: "/agents", Limit: 120}, auth.UserRequestLimit{Method: http.MethodGet, Path: "/repos", Limit: 120}, auth.UserRequestLimit{Method: http.MethodGet, Path: "/latest", Limit: 120}, auth.UserRequestLimit{Method: http.MethodPost, Path: "/preview", Limit: 30}, auth.UserRequestLimit{Method: http.MethodPost, Path: "/*/apply", Limit: 30}),
			Getenv: getenv,
		})
	}
	byosubAuthH := cfg.ByosubAuthHandler
	if byosubAuthH == nil {
		byosubAuthH = edgeroutes.NewByosubAuthHandler(edgeroutes.ByosubAuthConfig{
			AuthMW: authenticated(auth.UserRequestLimit{Method: http.MethodPost, Path: "/connect", Limit: 12}, auth.UserRequestLimit{Method: http.MethodGet, Path: "/status/*", Limit: 120}, auth.UserRequestLimit{Method: http.MethodPost, Path: "/sso/submit", Limit: 12}),
			Getenv: getenv,
		})
	}
	byosubHealthH := cfg.ByosubHealthHandler
	if byosubHealthH == nil {
		byosubHealthH = edgeroutes.NewByosubHealthHandler(edgeroutes.ByosubHealthConfig{
			AuthMW: authenticated(auth.UserRequestLimit{Method: http.MethodGet, Path: "/health", Limit: 120}),
			Getenv: getenv,
		})
	}
	chReadinessH := cfg.ChannelReadinessHandler
	if chReadinessH == nil {
		chReadinessH = edgeroutes.NewChannelAgentReadinessHandler(edgeroutes.ChannelAgentReadinessConfig{
			Getenv: getenv,
		})
	}
	chReadinessH = auth.NewRateLimiter(600, time.Minute).Middleware(func(r *http.Request) string { return auth.ClientAddressKey(r, trustHops) }, chReadinessH)
	var chRunH http.Handler = cfg.ChannelRunHandler
	if chRunH == nil && gatewayID != "" && strings.TrimSpace(getenv("OPENCLAW_RUNTIME_BROKER_URL")) != "" {
		chRunH = edgeroutes.NewChannelRunControlsHandler(edgeroutes.ChannelRunControlsConfig{
			AuthMW: authenticated(auth.UserRequestLimit{Limit: 45}),
			Getenv: getenv,
		})
	}
	chatModelH := cfg.ChatModelHandler
	if chatModelH == nil {
		chatModelH = edgeroutes.NewChatModelHandler(edgeroutes.ChatModelConfig{
			AuthMW: authenticated(auth.UserRequestLimit{Method: http.MethodGet, Limit: 60}, auth.UserRequestLimit{Method: http.MethodPost, Limit: 30}),
			Log:    func(msg string, meta map[string]any) { logger.Warn(msg, meta) },
			Getenv: getenv,
		})
	}

	termRouter := cfg.TerminalRouter
	if termRouter == nil {
		termRouter = edgeroutes.NewTerminalRouter(edgeroutes.TerminalConfig{
			Available:     edgeroutes.TerminalAvailable(getenv),
			ResolveAccess: adminResolver,
			DefaultAgentID: func() string {
				if slug := claimedSlug(); slug != "" {
					return "octogee-" + slug + "-coach"
				}
				return ""
			},
			AuthMW: authenticated(auth.UserRequestLimit{Limit: 30}),
			Log:    func(msg string, meta map[string]any) { logger.Warn(msg, meta) },
			Getenv: getenv,
		})
	}
	toolSurface := cfg.ToolSurface
	if toolSurface == nil {
		toolSurface = edgeroutes.NewToolSurface(edgeroutes.ToolSurfaceConfig{
			Getenv:        getenv,
			ResolveAccess: adminResolver,
			AuthMW:        authenticated(auth.UserRequestLimit{Method: http.MethodPost, Path: "/ticket", Limit: 60}, auth.UserRequestLimit{Method: http.MethodGet, Path: "/__openclaw__/assistant-media", Limit: 360}),
			Log:           func(msg string, meta map[string]any) { logger.Warn(msg, meta) },
			EgressReport: func() *edgeroutes.DesktopEgressReport {
				st := egSvc.Status()
				if st.Listener == egress.ListenerOff {
					return nil
				}
				return &edgeroutes.DesktopEgressReport{
					Mode:     string(st.Mode),
					Shell:    string(st.Shell),
					Listener: string(st.Listener),
				}
			},
		})
	}

	voiceMigReg := cfg.VoiceMigrationRegistry
	if voiceMigReg == nil {
		voiceMigReg = voice.NewVoiceMigrationRegistry(0, nil)
	}
	voiceRelay := cfg.VoiceEventRelay
	voiceMigH := cfg.VoiceMigrationHandler
	gwTok := strings.TrimSpace(getenv("OPENCLAW_GATEWAY_TOKEN"))
	if gwTok != "" {
		if voiceRelay == nil {
			if vr, vrErr := voice.NewVoiceEventRelay(gwTok, 0, nil, func(msg string, fields map[string]any) { logger.Warn(msg, fields) }); vrErr == nil {
				voiceRelay = vr
			}
		}
		if voiceMigH == nil {
			if vm, vmErr := voice.NewVoiceMigrationHandler(gwTok, voiceMigReg); vmErr == nil {
				voiceMigH = vm
			}
		}
	}

	wsTracker := ws.NewConnTracker()
	wsRouter := ws.NewUpgradeRouter()
	wsRouter.SetTracker(wsTracker)
	cp.SetWSTracker(wsTracker)
	allowWSOrigin := func(origin string, hasOrigin bool) bool {
		return auth.IsAllowedWSOrigin(origin, hasOrigin, getenv)
	}
	egRouter.RegisterWS(wsRouter, allowWSOrigin)
	pkRouter.RegisterWS(wsRouter, allowWSOrigin)
	toolSurface.RegisterWS(wsRouter, allowWSOrigin)
	if edgeroutes.TerminalAvailable(getenv) {
		termRouter.RegisterWS(wsRouter, allowWSOrigin)
	}
	if controlSurface != nil {
		controlSurface.AttachWSRoutes(wsRouter)
	}
	if cfg.VoiceRouteConfig != nil {
		vc := *cfg.VoiceRouteConfig
		if vc.UpgradeGate == nil {
			vc.UpgradeGate = rosterUpgradeGate
		}
		if vc.MigrationRegistry == nil {
			vc.MigrationRegistry = voiceMigReg
		}
		voice.RegisterVoiceWSRoute(wsRouter, vc)
	} else if voiceRelay != nil && cp.RuntimeBroker() != nil {
		relayBase := strings.TrimSpace(getenv("VOICE_RELAY_URL"))
		if relayBase == "" {
			relayBase = strings.TrimSpace(getenv("OPENCLAW_RUNTIME_BROKER_URL"))
		}
		rb := cp.RuntimeBroker()
		voice.RegisterVoiceWSRoute(wsRouter, voice.VoiceRouteConfig{
			RedeemTicket: func(ctx context.Context, ticket string) (*voice.RedeemedVoiceTicket, int, error) {
				out, err := rb.RedeemOpenClawWS(ctx, ticket, "voice-ws")
				if err != nil {
					return nil, http.StatusServiceUnavailable, err
				}
				if out.Kind == "unauthorized" {
					return nil, http.StatusUnauthorized, nil
				}
				if out.Kind != "redeemed" || out.Redeemed == nil || out.Redeemed.VoiceConversation == nil {
					return nil, http.StatusServiceUnavailable, nil
				}
				vc := out.Redeemed.VoiceConversation
				return &voice.RedeemedVoiceTicket{
					UID:                 out.Redeemed.UID,
					GatewayID:           out.Redeemed.GatewayID,
					ExpectedAgentID:     out.Redeemed.ExpectedAgentID,
					OwnerUID:            vc.OwnerUID,
					WorkspaceSlug:       vc.WorkspaceSlug,
					ChannelID:           vc.ChannelID,
					ThreadRootPostID:    vc.ThreadRootPostID,
					SessionKey:          vc.SessionKey,
					VoiceGrant:          out.Redeemed.VoiceGrant,
					VoiceGrantExpiresAt: out.Redeemed.VoiceGrantExpiresAt,
				}, http.StatusOK, nil
			},
			EventSourceFor:    voiceRelay.Source,
			IsAgentReady:      voiceRelay.Readiness,
			UpgradeGate:       rosterUpgradeGate,
			AllowOrigin:       allowWSOrigin,
			RelayBaseURL:      relayBase,
			MigrationRegistry: voiceMigReg,
			Getenv:            getenv,
			Log:               func(msg string, fields map[string]any) { logger.Info(msg, fields) },
		})
	}

	activity := NewActivityTracker(cfg.Now)
	wsRouter.SetOnAccept(activity.TrackWS)
	cp.SetOnWSOpen(activity.TrackWS)

	srv := &Server{
		cfg:              cfg,
		getenv:           getenv,
		logger:           logger,
		metrics:          edgeMetrics,
		wsRouter:         wsRouter,
		wsTracker:        wsTracker,
		trustHops:        trustHops,
		allowedOrigins:   allowedOrigins,
		gatewayID:        gatewayID,
		revisionID:       revisionID,
		gatewayClass:     gatewayClass,
		rosterGate:       rosterUpgradeGate,
		activity:         activity,
		tokenReviewer:    tokenReviewer,
		brokeredIDProv:   brokeredIDProv,
		controlSurface:   controlSurface,
		controlAuthCache: controlAuthCache,
		dashboardEnabled: dashboardEnabled,
	}
	if stopRosterSub != nil {
		srv.stopFns = append(srv.stopFns, stopRosterSub)
	}

	mobileBroker := cfg.MobileBroker
	if mobileBroker == nil {
		mobileBroker = mobilegateway.NewHTTPBroker(gatewayID, getenv)
	}
	mobileRPC := func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
		return openclawrpc.InvokeLocalOpenClaw(ctx, gatewayID, getenv, nil, 15*time.Second, method, params)
	}
	mobileSetupH := authenticated(auth.UserRequestLimit{Method: http.MethodPost, Limit: 30})(mobilegateway.NewSetupHandler(mobilegateway.Options{
		GatewayID: gatewayID,
		Getenv:    getenv,
		Broker:    mobileBroker,
		RPC:       mobileRPC,
		Log:       func(message string, fields map[string]any) { logger.Warn(message, fields) },
	}))
	mobileEnrollments := mobilegateway.NewEnrollments()
	var mobileLimiter *openclawcontrol.ResourceLimiter
	if controlSurface != nil {
		mobileLimiter = controlSurface.MobileLimiter()
	}
	mobileResourceH := mobilegateway.NewResourceHandler(mobilegateway.ResourceOptions{
		Limiter:     mobileLimiter,
		Enrollments: mobileEnrollments,
		GatewayID:   gatewayID,
		Getenv:      getenv,
		Broker:      mobileBroker,
		RPC:         mobileRPC,
		Log:         func(message string, fields map[string]any) { logger.Warn(message, fields) },
		TrustHops:   trustHops,
	})
	if controlSurface != nil {
		mobilegateway.AttachSocket(wsRouter, mobilegateway.SocketOptions{
			GatewayID:   gatewayID,
			Getenv:      getenv,
			Broker:      mobileBroker,
			RPC:         mobileRPC,
			Surface:     controlSurface,
			Enrollments: mobileEnrollments,
			TrustHops:   trustHops,
		})
	}

	assetLimiter := auth.NewDashboardAssetLimiter(trustHops)
	lifecycleInternalAuth := func(next http.Handler) http.Handler {
		return auth.RequireGatewayInternalAuth(auth.InternalAuthOptions{
			AllowSharedGateway: true,
			Reviewer:           internalReviewer,
			Getenv:             getenv,
		}, next)
	}
	activitySummaryH := lifecycleInternalAuth(http.HandlerFunc(srv.handleActivitySummary))
	postWakeH := lifecycleInternalAuth(http.HandlerFunc(srv.handlePostWake))

	expressCore := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if path == "/metrics" && r.Method == http.MethodGet {
			metrics.Handler(edgeMetrics.Registry).ServeHTTP(w, r)
			return
		}
		if (path == "/health" || path == "/api/health") && r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			if srv.draining.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"status":    "draining",
					"service":   "gateway-edge",
					"timestamp": time.Now().UTC().Format(time.RFC3339),
				})
				return
			}
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"status":    "ok",
				"service":   "gateway-edge",
				"timestamp": time.Now().UTC().Format(time.RFC3339),
			})
			return
		}
		if path == InternalActivitySummaryPath {
			activitySummaryH.ServeHTTP(w, r)
			return
		}
		if path == InternalLifecyclePostWake {
			postWakeH.ServeHTTP(w, r)
			return
		}

		afterGate := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p := r.URL.Path

			switch {
			case p == "/internal/workspace" || strings.HasPrefix(p, "/internal/workspace/"):
				dispatchSubpath(wsCommitH, w, r, "/internal/workspace")
				return
			case p == "/internal/owner-automations" || strings.HasPrefix(p, "/internal/owner-automations/"):
				dispatchSubpath(ownerAutoH, w, r, "/internal/owner-automations")
				return
			case p == "/internal/turn-capability" || strings.HasPrefix(p, "/internal/turn-capability/"):
				dispatchSubpath(turnCapH, w, r, "/internal/turn-capability")
				return
			case p == "/internal/projects" || strings.HasPrefix(p, "/internal/projects/"):
				dispatchSubpath(projPersistH, w, r, "/internal/projects")
				return
			case p == "/internal/connectors" || strings.HasPrefix(p, "/internal/connectors/"):
				dispatchSubpath(connectorsH, w, r, "/internal/connectors")
				return
			case p == "/internal/computer" || strings.HasPrefix(p, "/internal/computer/"):
				dispatchSubpath(internalVM, w, r, "/internal/computer")
				return
			}

			if gwID, sub, ok := matchMountedGatewaySubpath(p, "/internal"); ok {
				r2 := withGatewayID(r.Clone(r.Context()), gwID)
				if sub == "/connector-approvals" || strings.HasPrefix(sub, "/connector-approvals/") {
					tail := strings.TrimPrefix(sub, "/connector-approvals")
					if tail == "" {
						tail = "/"
					}
					r2.URL.Path = tail
					connApprovalsH.ServeHTTP(w, r2)
					return
				}
				r2.URL.Path = sub
				byotSyncH.ServeHTTP(w, r2)
				return
			}

			if _, sub, ok := matchOpenClawControlPath(p); ok && controlSurface != nil && strings.HasPrefix(sub, "/openclaw/mobile/") {
				if r.Method == http.MethodPost && strings.HasSuffix(sub, "/setup") && strings.Count(sub, "/") == 4 {
					mobileSetupH.ServeHTTP(w, r)
				} else {
					mobileResourceH.ServeHTTP(w, r)
				}
				return
			}

			if gwID, sub, ok := matchOpenClawControlPath(p); ok && controlSurface != nil {
				_ = gwID
				controlSurface.HTTPHandler(trustHops).ServeHTTP(w, r)
				return
			} else if ok {
				_ = sub
			}

			if gwID, sub, ok := matchMountedGatewaySubpath(p, "/chat-run"); ok && chRunH != nil {
				r2 := withGatewayID(r.Clone(r.Context()), gwID)
				r2.URL.Path = sub
				chRunH.ServeHTTP(w, r2)
				return
			}

			if gwID, sub, ok := matchMountedGatewaySubpath(p, "/chat-model"); ok && (sub == "/" || sub == "") {
				r2 := withGatewayID(r.Clone(r.Context()), gwID)
				r2.URL.Path = "/"
				chatModelH.ServeHTTP(w, r2)
				return
			}

			if gwID, sub, ok := matchMountedGatewaySubpath(p, "/workspace/agent-profile"); ok && agentProfH != nil && (sub == "/" || sub == "") {
				r2 := withGatewayID(r.Clone(r.Context()), gwID)
				r2.URL.Path = "/"
				agentProfH.ServeHTTP(w, r2)
				return
			}

			if gwID, sub, ok := matchMountedGatewaySubpath(p, "/byosub"); ok {
				if sub != "/health" {
					r2 := withGatewayID(r.Clone(r.Context()), gwID)
					r2.URL.Path = sub
					byosubAuthH.ServeHTTP(w, r2)
					return
				}
			}

			if gwID, sub, ok := matchMountedAPI(p, "/channel-agent-readiness"); ok {
				r2 := withGatewayID(r.Clone(r.Context()), gwID)
				r2.URL.Path = sub
				chReadinessH.ServeHTTP(w, r2)
				return
			}

			if gwID, sub, ok := matchMountedAPI(p, "/workspace"); ok {
				r2 := withGatewayID(r.Clone(r.Context()), gwID)
				r2.URL.Path = sub
				wsGitH.ServeHTTP(w, r2)
				return
			}

			if gwID, sub, ok := matchMountedAPI(p, "/byosub"); ok && sub == "/health" {
				r2 := withGatewayID(r.Clone(r.Context()), gwID)
				r2.URL.Path = sub
				byosubHealthH.ServeHTTP(w, r2)
				return
			}

			if gwID, sub, ok := matchMountedAPI(p, "/automations"); ok {
				r2 := withGatewayID(r.Clone(r.Context()), gwID)
				r2.URL.Path = sub
				automationsH.ServeHTTP(w, r2)
				return
			}

			if gwID, sub, ok := matchMountedAPI(p, "/agent-imports"); ok {
				r2 := withGatewayID(r.Clone(r.Context()), gwID)
				r2.URL.Path = sub
				agentImportsH.ServeHTTP(w, r2)
				return
			}

			if gwID, sub, ok := matchMountedAPI(p, "/agent-exports"); ok {
				r2 := withGatewayID(r.Clone(r.Context()), gwID)
				r2.URL.Path = sub
				agentExportsH.ServeHTTP(w, r2)
				return
			}

			if gwID, sub, ok := matchMountedAPI(p, "/workspace-roles"); ok {
				r2 := withGatewayID(r.Clone(r.Context()), gwID)
				r2.URL.Path = sub
				wsRolesH.ServeHTTP(w, r2)
				return
			}

			if gwID, sub, ok := matchMountedAPI(p, "/terminal"); ok {
				r2 := withGatewayID(r.Clone(r.Context()), gwID)
				r2.URL.Path = sub
				termRouter.Handler().ServeHTTP(w, r2)
				return
			}

			if gwID, sub, ok := matchMountedAPI(p, "/tools"); ok {
				r2 := withGatewayID(r.Clone(r.Context()), gwID)
				r2.URL.Path = sub
				toolSurface.Handler().ServeHTTP(w, r2)
				return
			}

			if gwID, sub, ok := matchMountedAPI(p, "/computer"); ok {
				r2 := withGatewayID(r.Clone(r.Context()), gwID)
				r2.URL.Path = sub
				switch {
				case strings.HasPrefix(sub, "/egress"):
					egHTTP.ServeHTTP(w, r2)
					return
				case strings.HasPrefix(sub, "/passkeys"):
					pkHTTP.ServeHTTP(w, r2)
					return
				case strings.HasPrefix(sub, "/sudo"):
					sudoHTTP.ServeHTTP(w, r2)
					return
				case strings.HasPrefix(sub, "/sessions"):
					sessHTTP.ServeHTTP(w, r2)
					return
				}
			}

			if cfg.MMHTTPProxy != nil && (strings.HasPrefix(p, "/api/v4/") || strings.HasPrefix(chatproxy.StripGatewayPrefix(p), "/api/v4/")) {
				r2 := r.Clone(r.Context())
				chatproxy.ApplyGatewayPrefixStrip(r2)
				cfg.MMHTTPProxy.ServeHTTP(w, r2)
				return
			}

			auth.WriteJSONError(w, http.StatusNotFound, "Not found")
		})

		if rosterStore != nil && revisionID != "" && gatewayID != "" {
			rollroster.HTTPMiddleware(rollroster.GateOptions{
				Store:          rosterStore,
				GatewayID:      gatewayID,
				SelfRevisionID: revisionID,
				Log:            func(msg string) { logger.Warn(msg, nil) },
			}, afterGate).ServeHTTP(w, r)
			return
		}
		afterGate.ServeHTTP(w, r)
	})

	wrappedExpress := auth.SecurityHeadersMiddleware(
		auth.CorsMiddleware(allowedOrigins, getenv,
			metricsMiddleware(edgeMetrics,
				logging.RequestLoggerMiddleware(logger,
					assetLimiter.Middleware(expressCore)))))

	srv.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			if srv.draining.Load() {
				w.Header().Set("Retry-After", "2")
				w.Header().Set("Connection", "close")
				http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
				return
			}
			origURL := r.URL.Path
			if cp.HandleWSUpgrade(w, r) {
				return
			}
			stripped := chatproxy.ApplyGatewayPrefixStrip(r)
			if wsRouter.Dispatch(w, r) {
				return
			}
			logger.Warn(fmt.Sprintf("[ws-upgrade] no route matched — 404 strippedPath=%s originalUrl=%s",
				chatproxy.RedactWSPath(stripped), chatproxy.RedactWSPath(origURL)), nil)
			http.Error(w, "Not Found", http.StatusNotFound)
			return
		}
		if srv.draining.Load() && chatproxy.StripGatewayPrefix(r.URL.Path) == "/healthz" && r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"draining"}`))
			return
		}
		if !isActivityExemptPath(r.URL.Path) {
			doneHTTP := activity.BeginHTTP()
			defer doneHTTP()
		}
		if r.URL.Path == voice.VoiceEventRelayPath && voiceRelay != nil {
			voiceRelay.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == voice.VoiceMigrationPath && voiceMigH != nil {
			voiceMigH.ServeHTTP(w, r)
			return
		}
		if cp.HandleHTTP(w, r) {
			return
		}
		wrappedExpress.ServeHTTP(w, r)
	})

	srv.cfg.VMEgressService = egSvc
	srv.cfg.VMEgressRouter = egRouter
	srv.cfg.VMPasskeysRouter = pkRouter
	srv.cfg.PasskeyHost = passHost
	srv.cfg.WebAuthnProxy = cdpProxy
	srv.cfg.ChatProxy = cp
	srv.cfg.TerminalRouter = termRouter
	srv.cfg.ToolSurface = toolSurface
	srv.cfg.VoiceEventRelay = voiceRelay
	srv.cfg.VoiceMigrationRegistry = voiceMigReg
	srv.cfg.VoiceMigrationHandler = voiceMigH
	srv.cfg.TurnRegistry = turnReg
	srv.cfg.TurnCapabilityHandler = turnCapH
	return srv, nil
}

func dispatchSubpath(h http.Handler, w http.ResponseWriter, r *http.Request, prefix string) {
	r2 := r.Clone(r.Context())
	sub := strings.TrimPrefix(r.URL.Path, prefix)
	if sub == "" {
		sub = "/"
	}
	r2.URL.Path = sub
	h.ServeHTTP(w, r2)
}

func (s *Server) Handler() http.Handler {
	return s.handler
}

func (s *Server) WSRouter() *ws.UpgradeRouter {
	return s.wsRouter
}

func (s *Server) BeginDrain() {
	s.draining.Store(true)
}

func (s *Server) Drain(ctx context.Context) int {
	s.BeginDrain()
	return s.wsTracker.Drain(ctx, "server shutting down")
}

func (s *Server) StartBackground(ctx context.Context) {
	if s.cfg.DisableBackgroundBoot {
		return
	}
	if vmroutes.IsGatewayVM(s.getenv) {
		s.mu.Lock()
		if !s.cdpStarted && s.cfg.WebAuthnProxy != nil {
			s.cdpStarted = true
			s.cfg.WebAuthnProxy.Start()
		}
		if !s.egressStarted && s.cfg.VMEgressService != nil {
			s.egressStarted = true
			go func() {
				if _, err := s.cfg.VMEgressService.Boot(ctx, egress.BootOptions{}); err != nil && !errors.Is(err, context.Canceled) {
					s.logger.Error("[computer-egress] SOCKS5 listener failed to start; the VM's Chromium has no egress", map[string]any{"err": err.Error()})
				}
			}()
		}
		s.mu.Unlock()
		stopPairing := edgeroutes.StartDesktopNodePairing(edgeroutes.DesktopNodePairingLoop{
			DesktopNodePairingDeps: edgeroutes.DesktopNodePairingDeps{
				Invoke: func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
					return openclawrpc.InvokeLocalOpenClaw(ctx, strings.TrimSpace(s.getenv("GATEWAY_ID")), s.getenv, nil, 15*time.Second, method, params)
				},
				Log:          func(message string, fields map[string]any) { s.logger.Info(message, fields) },
				IdentityPath: s.getenv("OCTOGEE_DESKTOP_NODE_IDENTITY_PATH"),
				NodeName:     s.getenv("OCTOGEE_DESKTOP_NODE_NAME"),
			},
			Getenv: s.getenv,
		})
		s.mu.Lock()
		s.stopFns = append(s.stopFns, stopPairing)
		s.mu.Unlock()
	}
	if brokerURL := strings.TrimSpace(s.getenv("OPENCLAW_RUNTIME_BROKER_URL")); brokerURL != "" && s.gatewayID != "" {
		s.mu.Lock()
		if !s.chatDemandStarted {
			s.chatDemandStarted = true
			broker := chatproxy.NewHTTPRuntimeBroker(brokerURL, s.gatewayID, nil, "", s.getenv)
			s.stopFns = append(s.stopFns, chatproxy.StartChatActivityDemand(ctx, broker, s.getenv, func(level, message string) {
				if level == "info" {
					s.logger.Info(message)
					return
				}
				s.logger.Warn(message)
			}))
		}
		s.mu.Unlock()
	}
	if s.dashboardEnabled {
		hb, err := openclawcontrol.NewCapabilityHeartbeat(s.getenv, 0, func(err error) {
			s.logger.Error("OpenClaw Dashboard capability heartbeat failed", map[string]any{"errorType": err.Error()})
		})
		if err == nil && hb != nil {
			s.mu.Lock()
			s.capabilityHB = hb
			s.stopFns = append(s.stopFns, hb.Stop)
			s.mu.Unlock()
		}
	}
}

func (s *Server) Close() {
	s.mu.Lock()
	stops := s.stopFns
	s.stopFns = nil
	cdp := s.cfg.WebAuthnProxy
	egSvc := s.cfg.VMEgressService
	s.mu.Unlock()

	for _, fn := range stops {
		if fn != nil {
			fn()
		}
	}
	if cdp != nil {
		cdp.Stop()
	}
	if egSvc != nil {
		_ = egSvc.Stop()
	}
}

func matchOpenClawControlPath(p string) (string, string, bool) {
	if !strings.HasPrefix(p, "/api/g/") {
		return "", "", false
	}
	rest := p[len("/api/g/"):]
	idx := strings.IndexByte(rest, '/')
	if idx <= 0 {
		return "", "", false
	}
	gwID := rest[:idx]
	if !auth.IsValidGatewayID(gwID) {
		return "", "", false
	}
	tail := rest[idx:]
	if tail == "/openclaw" || strings.HasPrefix(tail, "/openclaw/") {
		return gwID, tail, true
	}
	return "", "", false
}

func matchMountedGatewaySubpath(p, mount string) (string, string, bool) {
	if !strings.HasPrefix(p, "/api/g/") {
		return "", "", false
	}
	rest := p[len("/api/g/"):]
	idx := strings.IndexByte(rest, '/')
	if idx <= 0 {
		return "", "", false
	}
	gwID := rest[:idx]
	if !auth.IsValidGatewayID(gwID) {
		return "", "", false
	}
	tail := rest[idx:]
	if tail == mount || strings.HasPrefix(tail, mount+"/") {
		sub := strings.TrimPrefix(tail, mount)
		if sub == "" {
			sub = "/"
		}
		return gwID, sub, true
	}
	return "", "", false
}

func matchMountedAPI(p, mount string) (string, string, bool) {
	if strings.HasPrefix(p, "/api"+mount+"/") || p == "/api"+mount {
		sub := strings.TrimPrefix(p, "/api"+mount)
		if sub == "" {
			sub = "/"
		}
		return "", sub, true
	}
	return matchMountedGatewaySubpath(p, mount)
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) Unwrap() http.ResponseWriter {
	return sr.ResponseWriter
}

// Request labels live for the life of the process. Use only known mounts,
// never gateway IDs, workspace paths, post IDs or arbitrary method names.
func metricRoute(path string) string {
	switch path {
	case "/health", "/api/health":
		return path
	}
	if strings.HasPrefix(path, "/internal/") {
		mount, _, _ := strings.Cut(strings.TrimPrefix(path, "/internal/"), "/")
		switch mount {
		case "workspace", "owner-automations", "turn-capability", "projects", "connectors", "computer", "activity-summary", "lifecycle":
			return "/internal/" + mount
		}
		return "unmatched"
	}
	tail := chatproxy.StripGatewayPrefix(path)
	if strings.HasPrefix(tail, "/api/v4/") {
		return "/api/v4"
	}
	prefix := "/api"
	gateway := tail != path
	if gateway {
		prefix = "/api/g/:gatewayId"
	} else if strings.HasPrefix(path, "/api/") {
		tail = strings.TrimPrefix(path, "/api")
	} else {
		return "unmatched"
	}
	mount, _, _ := strings.Cut(strings.TrimPrefix(tail, "/"), "/")
	switch mount {
	case "internal", "openclaw", "chat-run", "chat-model":
		if gateway {
			return prefix + "/" + mount
		}
	case "channel-agent-readiness", "workspace", "byosub", "automations", "agent-imports", "agent-exports", "workspace-roles", "terminal", "tools", "computer":
		return prefix + "/" + mount
	}
	return "unmatched"
}

func metricMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodConnect, http.MethodOptions, http.MethodTrace:
		return method
	default:
		return "OTHER"
	}
}

func metricsMiddleware(m *metrics.EdgeMetrics, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metrics" {
			next.ServeHTTP(w, r)
			return
		}
		started := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		labels := map[string]string{
			"method": metricMethod(r.Method),
			"route":  metricRoute(r.URL.Path),
			"status": fmt.Sprintf("%d", rec.status),
		}
		m.HTTPRequestDuration.Observe(labels, time.Since(started).Seconds())
		m.HTTPRequestsTotal.Inc(labels)
	})
}

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/chatproxy"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/egress"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/logging"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/metrics"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawcontrol"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/rollroster"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/vmroutes"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/webauthn"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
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

type Config struct {
	Getenv                func(string) string
	Logger                *logging.Logger
	Metrics               *metrics.EdgeMetrics
	IdentityProvider      auth.UserIdentityProvider
	RosterStore           *rollroster.Store
	RosterSubscription    rollroster.SubscribeFunc
	ControlSurface        *openclawcontrol.Surface
	ControlBroker         openclawcontrol.Broker
	ControlAuthCache      *openclawcontrol.AuthorizationCache
	ChatProxy             *chatproxy.ChatProxy
	MMHTTPProxy           http.Handler
	VMEgressService       *egress.VmEgressService
	PasskeyHost           *webauthn.PasskeyLinkHost
	WebAuthnProxy         *webauthn.CdpProxy
	VMEgressHandler       http.Handler
	VMPasskeysHandler     http.Handler
	VMSessionsHandler     http.Handler
	InternalVMHandler     http.Handler
	VMEgressRouter        *vmroutes.VMEgressRouter
	VMPasskeysRouter      *vmroutes.VMPasskeysRouter
	ClaimedOwnerUID       func() string
	DashboardBridgeOn     *bool
	DisableBackgroundBoot bool
}

type Server struct {
	cfg            Config
	getenv         func(string) string
	logger         *logging.Logger
	metrics        *metrics.EdgeMetrics
	wsRouter       *ws.UpgradeRouter
	trustHops      int
	allowedOrigins []string
	gatewayID      string
	revisionID     string
	gatewayClass   string
	rosterGate     *rollroster.UpgradeGate
	handler        http.Handler

	mu            sync.Mutex
	stopFns       []func()
	egressStarted bool
	cdpStarted    bool
}

type gwCtxKey struct{}

func gatewayIDFromContext(r *http.Request) string {
	if v, ok := r.Context().Value(gwCtxKey{}).(string); ok {
		return v
	}
	return ""
}

func withGatewayID(r *http.Request, gwID string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), gwCtxKey{}, gwID))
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

	var idProvider auth.UserIdentityProvider = cfg.IdentityProvider
	if idProvider == nil && strings.TrimSpace(getenv("OPENCLAW_RUNTIME_BROKER_URL")) != "" {
		bp, err := auth.NewBrokeredUserIdentityProvider(auth.BrokeredUserIdentityOptions{
			BrokerURL: getenv("OPENCLAW_RUNTIME_BROKER_URL"),
			Getenv:    getenv,
		})
		if err == nil {
			idProvider = bp
		}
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
				ns := strings.TrimSpace(getenv("K8S_NAMESPACE"))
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
	if dashboardEnabled && controlSurface == nil {
		broker := cfg.ControlBroker
		if broker == nil && strings.TrimSpace(getenv("OPENCLAW_RUNTIME_BROKER_URL")) != "" {
			broker = openclawcontrol.NewHTTPBroker(getenv("OPENCLAW_RUNTIME_BROKER_URL"), nil, "", getenv)
		}
		authCache := cfg.ControlAuthCache
		if authCache == nil && broker != nil {
			authCache = openclawcontrol.NewAuthorizationCache(broker, 30*time.Second)
		}
		var storeFacade *rollroster.Store = rosterStore
		serving := openclawcontrol.NewWorkspaceServingResolver(gatewayClass, cfg.ClaimedOwnerUID, storeFacade)
		cs, err := openclawcontrol.NewSurface(openclawcontrol.SurfaceOptions{
			GatewayID:        gatewayID,
			RevisionID:       revisionID,
			GatewayClass:     gatewayClass,
			AppOrigin:        strings.TrimSpace(getenv("APP_PUBLIC_URL")),
			APIOrigin:        strings.TrimSpace(getenv("API_PUBLIC_URL")),
			Broker:           broker,
			AuthCache:        authCache,
			WorkspaceServing: serving,
			Metrics:          edgeMetrics,
			Logger:           logger,
			Getenv:           getenv,
		})
		if err != nil {
			return nil, err
		}
		controlSurface = cs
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
	adminResolver := vmroutes.DefaultAdminAccessResolver(vmroutes.NativeAdminAccessOptions{Getenv: getenv})

	egRouter := cfg.VMEgressRouter
	if egRouter == nil {
		egRouter = vmroutes.NewVMEgressRouter(vmroutes.EgressRouterOptions{
			Service:       egSvc,
			Getenv:        getenv,
			ResolveAccess: adminResolver,
			AuthMW:        requireUID,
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
			AuthMW:        requireUID,
			Log:           func(msg string, meta map[string]any) { logger.Warn(msg, meta) },
		})
	}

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
			AuthMW: requireUID,
			Log:    func(msg string, meta map[string]any) { logger.Info(msg, meta) },
		}, gatewayIDFromContext)
	}

	internalVM := cfg.InternalVMHandler
	if internalVM == nil {
		internalAuth := func(next http.Handler) http.Handler {
			return auth.RequireGatewayInternalAuth(auth.InternalAuthOptions{Getenv: getenv}, next)
		}
		internalVM = vmroutes.NewInternalVMHandler(vmroutes.InternalVMRouterDeps{
			ControlURL:   vmCtrlURL,
			Getenv:       getenv,
			InternalAuth: internalAuth,
			Log:          func(msg string, meta map[string]any) { logger.Warn(msg, meta) },
		})
	}

	wsRouter := ws.NewUpgradeRouter()
	allowWSOrigin := func(origin string, hasOrigin bool) bool {
		return auth.IsAllowedWSOrigin(origin, hasOrigin, getenv)
	}
	egRouter.RegisterWS(wsRouter, allowWSOrigin)
	pkRouter.RegisterWS(wsRouter, allowWSOrigin)
	if controlSurface != nil {
		controlSurface.AttachWSRoutes(wsRouter)
	}

	srv := &Server{
		cfg:            cfg,
		getenv:         getenv,
		logger:         logger,
		metrics:        edgeMetrics,
		wsRouter:       wsRouter,
		trustHops:      trustHops,
		allowedOrigins: allowedOrigins,
		gatewayID:      gatewayID,
		revisionID:     revisionID,
		gatewayClass:   gatewayClass,
		rosterGate:     rosterUpgradeGate,
	}
	if stopRosterSub != nil {
		srv.stopFns = append(srv.stopFns, stopRosterSub)
	}

	assetLimiter := auth.NewDashboardAssetLimiter(trustHops)

	expressCore := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if path == "/metrics" && r.Method == http.MethodGet {
			metrics.Handler(edgeMetrics.Registry).ServeHTTP(w, r)
			return
		}
		if (path == "/health" || path == "/api/health") && r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"status":    "ok",
				"service":   "gateway-edge",
				"timestamp": time.Now().UTC().Format(time.RFC3339),
			})
			return
		}

		afterGate := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p := r.URL.Path
			if strings.HasPrefix(p, "/internal/computer") {
				r2 := r.Clone(r.Context())
				sub := strings.TrimPrefix(p, "/internal/computer")
				if sub == "" {
					sub = "/"
				}
				r2.URL.Path = sub
				internalVM.ServeHTTP(w, r2)
				return
			}

			if gwID, sub, ok := matchOpenClawControlPath(p); ok && controlSurface != nil {
				_ = gwID
				controlSurface.HTTPHandler(trustHops).ServeHTTP(w, r)
				return
			} else if ok {
				_ = sub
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
		if cp.HandleHTTP(w, r) {
			return
		}
		wrappedExpress.ServeHTTP(w, r)
	})

	srv.cfg.VMEgressService = egSvc
	srv.cfg.PasskeyHost = passHost
	srv.cfg.WebAuthnProxy = cdpProxy
	srv.cfg.ChatProxy = cp
	return srv, nil
}

func (s *Server) Handler() http.Handler {
	return s.handler
}

func (s *Server) WSRouter() *ws.UpgradeRouter {
	return s.wsRouter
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
	}
	if s.getenv("OPENCLAW_DASHBOARD_BRIDGE_ENABLED") == "true" {
		stopHB, err := openclawcontrol.StartCapabilityHeartbeat(s.getenv, 0, func(err error) {
			s.logger.Error("OpenClaw Dashboard capability heartbeat failed", map[string]any{"errorType": err.Error()})
		})
		if err == nil && stopHB != nil {
			s.mu.Lock()
			s.stopFns = append(s.stopFns, stopHB)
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

func matchMountedAPI(p, mount string) (string, string, bool) {
	if strings.HasPrefix(p, "/api"+mount+"/") || p == "/api"+mount {
		sub := strings.TrimPrefix(p, "/api"+mount)
		if sub == "" {
			sub = "/"
		}
		return "", sub, true
	}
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

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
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
			"method": r.Method,
			"route":  r.URL.Path,
			"status": fmt.Sprintf("%d", rec.status),
		}
		m.HTTPRequestDuration.Observe(labels, time.Since(started).Seconds())
		m.HTTPRequestsTotal.Inc(labels)
	})
}

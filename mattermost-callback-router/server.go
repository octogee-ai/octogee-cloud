package main

import (
	"context"
	"net/http"
	"strings"
	"time"
)

const defaultGatewayEdgePort = 3001

type serverOptions struct {
	ctx          context.Context
	env          map[string]string
	log          func(string, map[string]any)
	warn         func(string, map[string]any)
	info         func(string, map[string]any)
	edgePort     int
	apiOrigin    string
	targetOrigin func(string) string
	transport    http.RoundTripper
}

func newMattermostCallbackRouterHandler(opts serverOptions) (http.Handler, error) {
	var resolveVmOrigin func(string) string
	if vmRoutesFile := opts.env["GATEWAY_VM_ROUTES_FILE"]; vmRoutesFile != "" {
		edgePort := opts.edgePort
		if edgePort == 0 {
			edgePort = defaultGatewayEdgePort
		}
		resolver := newVmRoutesResolver(vmRoutesFile, edgePort, opts.warn, opts.info)
		resolveVmOrigin = resolver.resolve
	}
	var sleepWake *sleepWakeClient
	sleepCfg, sleepEnabled, err := parseSleepWakeConfigFromEnv(opts.env)
	if err != nil {
		return nil, err
	}
	if sleepEnabled {
		sleepCfg.transport = opts.transport
		sleepCfg.log = opts.log
		sleepCfg.warn = opts.warn
		sleepCfg.info = opts.info
		sleepWake, err = newSleepWakeClient(opts.ctx, sleepCfg)
		if err != nil {
			return nil, err
		}
	}
	namespace := strings.TrimSpace(opts.env["K8S_NAMESPACE"])
	if namespace == "" {
		namespace = "default"
	}
	gatewayNamespace := strings.TrimSpace(opts.env["GATEWAY_NAMESPACE"])
	if gatewayNamespace == "" {
		gatewayNamespace = namespace
	}
	handler, err := newAgentControlCallbackRouter(routerConfig{
		namespace:        namespace,
		gatewayNamespace: gatewayNamespace,
		signingKey:       opts.env["AGENT_CONTROL_ROUTER_KEY"],
		resolveVmOrigin:  resolveVmOrigin,
		apiOrigin:        opts.apiOrigin,
		targetOrigin:     opts.targetOrigin,
		sleepWake:        sleepWake,
		transport:        opts.transport,
		log:              opts.log,
	})
	if err != nil {
		if sleepWake != nil {
			sleepWake.Close()
		}
		return nil, err
	}
	return handler, nil
}

func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       75 * time.Second,
	}
}

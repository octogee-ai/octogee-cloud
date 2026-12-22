package main

import (
	"net/http"
	"time"
)

const defaultGatewayEdgePort = 3001

type serverOptions struct {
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
	namespace := opts.env["K8S_NAMESPACE"]
	if namespace == "" {
		namespace = "default"
	}
	return newAgentControlCallbackRouter(routerConfig{
		namespace:       namespace,
		signingKey:      opts.env["AGENT_CONTROL_ROUTER_KEY"],
		resolveVmOrigin: resolveVmOrigin,
		apiOrigin:       opts.apiOrigin,
		targetOrigin:    opts.targetOrigin,
		transport:       opts.transport,
		log:             opts.log,
	})
}

func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       75 * time.Second,
	}
}

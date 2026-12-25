package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"
)

const GatewayEdgePort = 3001

type ServerOptions struct {
	Getenv                 func(string) string
	Log                    LogFunc
	Warn                   LogFunc
	Info                   LogFunc
	EdgePort               int
	UpstreamConnectTimeout time.Duration
	UpstreamIdleTimeout    time.Duration
	DialContext            func(ctx context.Context, network, addr string) (net.Conn, error)
}

func GatewayTargetOrigin(namespace string, edgePort int, resolveVMOrigin func(string) string) func(surface, serviceID string) string {
	return func(_ string, serviceID string) string {
		if resolveVMOrigin != nil {
			if vmOrigin := resolveVMOrigin(serviceID); vmOrigin != "" {
				return vmOrigin
			}
		}
		return fmt.Sprintf("http://%s.%s.svc.cluster.local:%d", GatewayEdgeServiceName(serviceID), namespace, edgePort)
	}
}

func NewServer(opts ServerOptions) *Router {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	namespace := strings.TrimSpace(getenv("K8S_NAMESPACE"))
	if namespace == "" {
		namespace = "default"
	}
	gatewayNamespace := strings.TrimSpace(getenv("GATEWAY_NAMESPACE"))
	if gatewayNamespace == "" {
		gatewayNamespace = namespace
	}
	edgePort := opts.EdgePort
	if edgePort == 0 {
		edgePort = GatewayEdgePort
	}
	var resolveVMOrigin func(string) string
	if vmRoutesFile := getenv("GATEWAY_VM_ROUTES_FILE"); vmRoutesFile != "" {
		resolveVMOrigin = NewVmRoutesResolver(VmRoutesOptions{
			FilePath: vmRoutesFile,
			EdgePort: edgePort,
			Log:      opts.Warn,
			LogInfo:  opts.Info,
		})
	}
	var allowedOrigins []string
	if rawOrigins := strings.TrimSpace(getenv("PUBLIC_APP_ORIGINS")); rawOrigins != "" {
		valid, invalid := ParsePublicAppOriginsLenient(rawOrigins)
		allowedOrigins = valid
		if len(invalid) > 0 && opts.Warn != nil {
			opts.Warn("[gateway-router] skipping invalid PUBLIC_APP_ORIGINS entries", map[string]any{
				"invalid":    invalid,
				"validCount": len(valid),
			})
		}
	}
	allowLocalOrigins := getenv("OCTOGEE_ALLOW_LOCAL_ORIGINS") == "true"
	return NewRouter(RouterOptions{
		Namespace:              gatewayNamespace,
		Log:                    opts.Log,
		TargetOriginForGateway: GatewayTargetOrigin(gatewayNamespace, edgePort, resolveVMOrigin),
		UpstreamConnectTimeout: opts.UpstreamConnectTimeout,
		UpstreamIdleTimeout:    opts.UpstreamIdleTimeout,
		DialContext:            opts.DialContext,
		AllowedOrigins:         allowedOrigins,
		AllowLocalOrigins:      allowLocalOrigins,
	})
}

func NewHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

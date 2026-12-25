package main

import (
	"context"
	"errors"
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

func isTimeoutOrCanceled(ctx context.Context, err error) bool {
	if ctx != nil && ctx.Err() != nil {
		return true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func fallbackGatewayServiceAddr(addr, gatewayNamespace, controlPlaneNamespace string) (string, bool) {
	if gatewayNamespace == "" || controlPlaneNamespace == "" || gatewayNamespace == controlPlaneNamespace {
		return "", false
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", false
	}
	suffix := "." + gatewayNamespace + ".svc.cluster.local"
	if !strings.HasPrefix(host, "gateway-edge-") || !strings.HasSuffix(host, suffix) {
		return "", false
	}
	fallbackHost := strings.TrimSuffix(host, suffix) + "." + controlPlaneNamespace + ".svc.cluster.local"
	return net.JoinHostPort(fallbackHost, port), true
}

func namespaceFallbackDialer(
	base func(ctx context.Context, network, addr string) (net.Conn, error),
	gatewayNamespace, controlPlaneNamespace string,
) func(ctx context.Context, network, addr string) (net.Conn, error) {
	if gatewayNamespace == "" || controlPlaneNamespace == "" || gatewayNamespace == controlPlaneNamespace {
		return base
	}
	if base == nil {
		base = (&net.Dialer{}).DialContext
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := base(ctx, network, addr)
		if err == nil {
			return conn, nil
		}
		if isTimeoutOrCanceled(ctx, err) {
			return nil, err
		}
		fallbackAddr, ok := fallbackGatewayServiceAddr(addr, gatewayNamespace, controlPlaneNamespace)
		if !ok {
			return nil, err
		}
		fallbackConn, fallbackErr := base(ctx, network, fallbackAddr)
		if fallbackErr == nil {
			return fallbackConn, nil
		}
		return nil, err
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
	dialContext := namespaceFallbackDialer(opts.DialContext, gatewayNamespace, namespace)
	return NewRouter(RouterOptions{
		Namespace:              gatewayNamespace,
		Log:                    opts.Log,
		TargetOriginForGateway: GatewayTargetOrigin(gatewayNamespace, edgePort, resolveVMOrigin),
		UpstreamConnectTimeout: opts.UpstreamConnectTimeout,
		UpstreamIdleTimeout:    opts.UpstreamIdleTimeout,
		DialContext:            dialContext,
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

package openclawrpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/workspaceidentity"
)

type LocalRPCCaller func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error)

func PodClientAddress() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil || ip.IsLoopback() {
				continue
			}
			if ip4 := ip.To4(); ip4 != nil {
				return ip4.String()
			}
		}
	}
	return ""
}

func ResolveOpenClawGatewayURL(getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	if u := strings.TrimSpace(getenv("OPENCLAW_GATEWAY_URL")); u != "" {
		return u
	}
	port := strings.TrimSpace(getenv("OPENCLAW_GATEWAY_PORT"))
	if port == "" {
		port = "18789"
	}
	return "http://127.0.0.1:" + port
}

func InvokeLocalOpenClaw(ctx context.Context, gatewayID string, getenv func(string) string, dialContext func(ctx context.Context, network, addr string) (net.Conn, error), timeout time.Duration, method string, params map[string]any) (json.RawMessage, error) {
	rpc, err := OpenLocalRPC(ctx, gatewayID, getenv, dialContext, timeout)
	if err != nil {
		return nil, err
	}
	defer rpc.Close()
	return rpc.Call(ctx, method, params)
}

func OpenLocalRPC(ctx context.Context, gatewayID string, getenv func(string) string, dialContext func(ctx context.Context, network, addr string) (net.Conn, error), timeout time.Duration) (*MultiplexClient, error) {
	if !auth.IsValidGatewayID(gatewayID) {
		return nil, errors.New("GATEWAY_ID is required")
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	id, err := DefaultDeviceIdentity()
	if err != nil {
		return nil, err
	}
	conn, err := OpenAuthenticatedUpstream(ctx, AuthenticatedUpstreamOptions{
		GatewayID:       gatewayID,
		URL:             ResolveOpenClawGatewayURL(getenv),
		Timeout:         timeout,
		Identity:        id,
		ServiceClientIP: PodClientAddress(),
		DialContext:     dialContext,
		Getenv:          getenv,
	})
	if err != nil {
		return nil, err
	}
	return AttachUpstreamRPCClient(conn, timeout), nil
}

type NativeUserSocket struct {
	Conn   *ws.Conn
	Scopes map[string]bool
	RPC    *MultiplexClient
}

func (s *NativeUserSocket) Close() {
	if s.RPC != nil {
		s.RPC.Close()
	}
	if s.Conn != nil {
		_ = s.Conn.Close()
	}
}

type NativeUserSocketOptions struct {
	UID         string
	GatewayID   string
	Getenv      func(string) string
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
	Timeout     time.Duration
	Caps        []string
	RawConn     bool
}

func OpenNativeUserSocket(ctx context.Context, opts NativeUserSocketOptions) (*NativeUserSocket, error) {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	if getenv("OPENCLAW_CONTROL_IDENTITY") != "per-user" || !auth.IsIsolatedGatewayClassValue(getenv("GATEWAY_CLASS")) || getenv("GATEWAY_ID") != opts.GatewayID {
		return nil, errors.New("Native workspace permissions require the local per-user isolated gateway")
	}
	secret := strings.TrimSpace(getenv("OPENCLAW_GATEWAY_TOKEN"))
	if secret == "" {
		return nil, errors.New("OPENCLAW_GATEWAY_TOKEN is required")
	}
	if !workspaceidentity.Ready(getenv) {
		return nil, errors.New("OpenClaw workspace identities are not initialized for this boot")
	}
	rawBase := ResolveOpenClawGatewayURL(getenv)
	u, err := url.Parse(rawBase)
	if err != nil {
		return nil, err
	}
	if u.Scheme == "https" {
		u.Scheme = "wss"
	} else {
		u.Scheme = "ws"
	}
	u.Path = "/"
	u.RawQuery = ""

	origin, err := OpenClawProxyOrigin(getenv)
	if err != nil {
		return nil, err
	}
	clientIP := PodClientAddress()
	if clientIP == "" {
		clientIP = "127.0.0.1"
	}
	hdr, err := OpenClawProxyIdentityHeaders(opts.UID, clientIP, "https", "")
	if err != nil {
		return nil, err
	}
	hdr.Set("Origin", origin)

	devID, err := DeriveDeviceIdentity([]byte(secret), OpenClawDeviceSubject(opts.GatewayID, opts.UID))
	if err != nil {
		return nil, err
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	conn, payload, err := OpenUpstream(ctx, UpstreamParams{
		URL:               u.String(),
		ProxyHeaders:      hdr,
		nativeProxyDevice: &devID,
		Timeout:           timeout,
		DialContext:       opts.DialContext,
		Caps:              opts.Caps,
	})
	if err != nil {
		return nil, err
	}
	scopes, err := effectiveNativeScopes(payload)
	if err != nil {
		conn.Terminate()
		return nil, err
	}
	var rpc *MultiplexClient
	if !opts.RawConn {
		rpc = AttachUpstreamRPCClient(conn, timeout)
	}
	return &NativeUserSocket{
		Conn:   conn,
		Scopes: scopes,
		RPC:    rpc,
	}, nil
}

func FormatRPCError(err error) string {
	var we *WireError
	if errors.As(err, &we) {
		return fmt.Sprintf("%s: %s", we.Code, we.Message)
	}
	return err.Error()
}

// OpenClaw can grant a strict subset of the requested scopes, including none.
func effectiveNativeScopes(payload json.RawMessage) (map[string]bool, error) {
	var hello struct {
		Auth struct {
			Scopes []*string `json:"scopes"`
		} `json:"auth"`
	}
	invalid := errors.New("OpenClaw did not return effective scopes")
	if json.Unmarshal(payload, &hello) != nil || hello.Auth.Scopes == nil {
		return nil, invalid
	}
	scopes := make(map[string]bool, len(hello.Auth.Scopes))
	for _, scope := range hello.Auth.Scopes {
		if scope == nil {
			return nil, invalid
		}
		scopes[*scope] = true
	}
	return scopes, nil
}

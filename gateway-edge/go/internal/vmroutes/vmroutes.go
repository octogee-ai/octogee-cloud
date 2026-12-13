package vmroutes

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/chatproxy"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/egress"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/webauthn"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

const (
	EgressWSPrefix   = "/computer/egress/"
	PasskeyWSPrefix  = "/computer/passkeys/"
	DefaultCDPURL    = "http://127.0.0.1:9222"
	maxCookies       = 2000
	maxDomains       = 200
	maxFieldLen      = 4096
	maxPathLen       = 2048
	maxPayloadBytes  = 2 * 1024 * 1024
	maxPort          = 65535
	unspecifiedPort  = -1
	noteMaxLen       = 500
	vmControlTimeout = 150 * time.Second
)

func IsGatewayVM(getenv func(string) string) bool {
	if getenv == nil {
		getenv = os.Getenv
	}
	cls := strings.TrimSpace(getenv("GATEWAY_CLASS"))
	if cls == "builder" {
		cls = "isolated"
	}
	if cls != "isolated" {
		return false
	}
	kind := getenv("GATEWAY_RUNTIME_KIND")
	return kind == "gce-vm" || (kind == "cluster" && getenv("GATEWAY_COMPUTER_DESKTOP") == "x11")
}

type WorkspaceNativeIdentity struct {
	UID           string  `json:"uid"`
	GatewayID     string  `json:"gatewayId"`
	WorkspaceSlug string  `json:"workspaceSlug"`
	TargetUID     *string `json:"targetUid,omitempty"`
}

type WorkspaceNativeAccessError struct {
	Status  int
	Message string
}

func (e *WorkspaceNativeAccessError) Error() string {
	return e.Message
}

type WorkspaceIdentityOptions struct {
	GatewayID     string
	Authorization string
	TargetUID     *string
	BaseURL       string
	Getenv        func(string) string
	TokenPath     string
	Client        *http.Client
}

func ResolveWorkspaceNativeIdentity(ctx context.Context, opts WorkspaceIdentityOptions) (WorkspaceNativeIdentity, error) {
	if !strings.HasPrefix(opts.Authorization, "Bearer ") {
		return WorkspaceNativeIdentity{}, &WorkspaceNativeAccessError{Status: 401, Message: "Unauthenticated"}
	}
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	raw := opts.BaseURL
	if raw == "" {
		raw = getenv("OPENCLAW_RUNTIME_BROKER_URL")
	}
	if raw == "" {
		return WorkspaceNativeIdentity{}, errors.New("OPENCLAW_RUNTIME_BROKER_URL is required")
	}
	base, err := auth.TrustedBrokerBaseURL(raw, getenv)
	if err != nil {
		return WorkspaceNativeIdentity{}, err
	}
	reqBody := map[string]any{"gatewayId": opts.GatewayID}
	if opts.TargetUID != nil && *opts.TargetUID != "" {
		reqBody["targetUid"] = *opts.TargetUID
	}
	payload, _ := json.Marshal(reqBody)
	hdr := make(http.Header)
	hdr.Set("Authorization", opts.Authorization)
	hdr.Set("Content-Type", "application/json")
	resp, err := auth.InternalFetch(ctx, http.MethodPost, base+"/internal/openclaw-control/workspace-access", hdr, payload, auth.InternalFetchOptions{
		TokenPath:             opts.TokenPath,
		Client:                opts.Client,
		RequireProjectedToken: true,
		Timeout:               5 * time.Second,
	})
	if err != nil {
		return WorkspaceNativeIdentity{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		st := 503
		if resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode == 404 {
			st = resp.StatusCode
		}
		return WorkspaceNativeIdentity{}, &WorkspaceNativeAccessError{Status: st, Message: "Workspace access unavailable"}
	}
	var out WorkspaceNativeIdentity
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return WorkspaceNativeIdentity{}, errors.New("Workspace broker returned an invalid identity")
	}
	if out.GatewayID != opts.GatewayID || out.UID == "" || out.WorkspaceSlug == "" {
		return WorkspaceNativeIdentity{}, errors.New("Workspace broker returned an invalid identity")
	}
	if (out.TargetUID == nil) != (opts.TargetUID == nil) || (out.TargetUID != nil && *out.TargetUID != *opts.TargetUID) {
		return WorkspaceNativeIdentity{}, errors.New("Workspace broker returned an invalid identity")
	}
	return out, nil
}

type NativeAdminAccessOutcome struct {
	Kind          string
	GatewayID     string
	WorkspaceSlug string
	CanControl    bool
}

type AdminAccessResolver func(ctx context.Context, gatewayID, authorization string) (NativeAdminAccessOutcome, error)

type NativeAdminAccessOptions struct {
	Getenv      func(string) string
	TokenPath   string
	Client      *http.Client
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
	ScopeProbe  func(ctx context.Context, uid, gatewayID string) ([]string, error)
}

func DefaultAdminAccessResolver(opts NativeAdminAccessOptions) AdminAccessResolver {
	return func(ctx context.Context, gatewayID, authorization string) (NativeAdminAccessOutcome, error) {
		getenv := opts.Getenv
		if getenv == nil {
			getenv = os.Getenv
		}
		ident, err := ResolveWorkspaceNativeIdentity(ctx, WorkspaceIdentityOptions{
			GatewayID:     gatewayID,
			Authorization: authorization,
			Getenv:        getenv,
			TokenPath:     opts.TokenPath,
			Client:        opts.Client,
		})
		if err != nil {
			var accessErr *WorkspaceNativeAccessError
			if errors.As(err, &accessErr) && (accessErr.Status == 401 || accessErr.Status == 403 || accessErr.Status == 404) {
				switch accessErr.Status {
				case 401:
					return NativeAdminAccessOutcome{Kind: "unauthenticated"}, nil
				case 404:
					return NativeAdminAccessOutcome{Kind: "not_found"}, nil
				default:
					return NativeAdminAccessOutcome{Kind: "forbidden"}, nil
				}
			}
			return NativeAdminAccessOutcome{}, err
		}

		var scopes []string
		if opts.ScopeProbe != nil {
			scopes, err = opts.ScopeProbe(ctx, ident.UID, ident.GatewayID)
		} else {
			scopes, err = probeOpenClawUserScopes(ctx, ident.UID, ident.GatewayID, getenv, opts.DialContext)
		}
		if err != nil {
			return NativeAdminAccessOutcome{}, err
		}
		for _, s := range scopes {
			if s == "operator.admin" {
				return NativeAdminAccessOutcome{
					Kind:          "allowed",
					GatewayID:     ident.GatewayID,
					WorkspaceSlug: ident.WorkspaceSlug,
					CanControl:    true,
				}, nil
			}
		}
		return NativeAdminAccessOutcome{Kind: "forbidden"}, nil
	}
}

func probeOpenClawUserScopes(ctx context.Context, uid, gatewayID string, getenv func(string) string, dialContext func(context.Context, string, string) (net.Conn, error)) ([]string, error) {
	cls := strings.TrimSpace(getenv("GATEWAY_CLASS"))
	if cls == "builder" {
		cls = "isolated"
	}
	if getenv("OPENCLAW_CONTROL_IDENTITY") != "per-user" || cls != "isolated" || getenv("GATEWAY_ID") != gatewayID {
		return nil, errors.New("Native workspace permissions require the local per-user isolated gateway")
	}
	secret := strings.TrimSpace(getenv("OPENCLAW_GATEWAY_TOKEN"))
	if secret == "" {
		return nil, errors.New("OPENCLAW_GATEWAY_TOKEN is required")
	}
	upstreamHTTP := strings.TrimSpace(getenv("OPENCLAW_GATEWAY_URL"))
	if upstreamHTTP == "" {
		upstreamHTTP = fmt.Sprintf("http://127.0.0.1:%s", func() string {
			if p := strings.TrimSpace(getenv("OPENCLAW_GATEWAY_PORT")); p != "" {
				return p
			}
			return "18789"
		}())
	}
	u, err := url.Parse(upstreamHTTP)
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

	proxyOrigin := strings.TrimSpace(getenv("API_PUBLIC_URL"))
	if proxyOrigin == "" {
		proxyOrigin = u.Scheme + "://" + u.Host
	}
	devID, err := openclawrpc.DeriveDeviceIdentity([]byte(secret), fmt.Sprintf("octogee-user:%s:%s", gatewayID, uid))
	if err != nil {
		return nil, err
	}
	hdr := make(http.Header)
	hdr.Set("Origin", proxyOrigin)
	hdr.Set("X-Octogee-OpenClaw-User", uid)
	hdr.Set("X-Forwarded-For", "127.0.0.1")
	conn, payload, err := openclawrpc.OpenUpstream(ctx, openclawrpc.UpstreamParams{
		URL:          u.String(),
		Token:        secret,
		ProxyHeaders: hdr,
		Identity:     devID,
		Timeout:      30 * time.Second,
		DialContext:  dialContext,
	})
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	var hello struct {
		Auth *struct {
			Scopes []string `json:"scopes"`
		} `json:"auth"`
	}
	if json.Unmarshal(payload, &hello) == nil && hello.Auth != nil {
		return hello.Auth.Scopes, nil
	}
	return nil, nil
}

func accessDeniedStatus(kind string) int {
	if kind == "unauthenticated" {
		return 401
	}
	if kind == "not_found" {
		return 404
	}
	return 403
}

func controllingAccess(access NativeAdminAccessOutcome) bool {
	return access.Kind == "allowed" && access.CanControl
}

type wsSession struct {
	uid         string
	gatewayID   string
	reauthorize func(context.Context) bool
}

func authorizeSession(ctx context.Context, sess *wsSession, timeout time.Duration) string {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if sess.reauthorize(cctx) {
		return "allowed"
	}
	return "revoked"
}

func monitorSessionAuthorization(sess *wsSession, interval, timeout time.Duration, onEnded func(result string)) func() {
	if interval <= 0 {
		interval = 10 * time.Second
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	done := make(chan struct{})
	var once sync.Once
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				res := authorizeSession(context.Background(), sess, timeout)
				if res != "allowed" {
					onEnded(res)
					return
				}
			}
		}
	}()
	return func() {
		once.Do(func() { close(done) })
	}
}

func writeJSONStatus(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeJSONNoStore(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSONStatus(w, status, payload)
}

func wsTicketFromPath(path, prefix string) string {
	if !strings.HasPrefix(path, prefix) {
		return ""
	}
	cand := strings.TrimPrefix(path, prefix)
	if idx := strings.IndexByte(cand, '?'); idx >= 0 {
		cand = cand[:idx]
	}
	if !isUUID(cand) {
		return ""
	}
	return strings.ToLower(cand)
}

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[1-5][0-9a-fA-F]{3}-[89abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}$`)

func isUUID(s string) bool {
	return uuidPattern.MatchString(s)
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

type EgressRouterOptions struct {
	Service               *egress.VmEgressService
	Getenv                func(string) string
	ResolveAccess         AdminAccessResolver
	Tickets               *chatproxy.WSTicketStore[*wsSession]
	AuthMW                func(http.Handler) http.Handler
	AuthorizationInterval time.Duration
	Log                   func(msg string, meta map[string]any)
}

type VMEgressRouter struct {
	opts    EgressRouterOptions
	tickets *chatproxy.WSTicketStore[*wsSession]
}

func NewVMEgressRouter(opts EgressRouterOptions) *VMEgressRouter {
	if opts.Getenv == nil {
		opts.Getenv = os.Getenv
	}
	if opts.ResolveAccess == nil {
		opts.ResolveAccess = DefaultAdminAccessResolver(NativeAdminAccessOptions{Getenv: opts.Getenv})
	}
	if opts.Tickets == nil {
		opts.Tickets = chatproxy.NewWSTicketStore[*wsSession](30*time.Second, time.Now)
	}
	if opts.AuthorizationInterval <= 0 {
		opts.AuthorizationInterval = 10 * time.Second
	}
	if opts.Log == nil {
		opts.Log = func(string, map[string]any) {}
	}
	return &VMEgressRouter{opts: opts, tickets: opts.Tickets}
}

func (vr *VMEgressRouter) authorize(w http.ResponseWriter, r *http.Request, gatewayID string) (string, bool) {
	if gatewayID == "" || gatewayID != vr.opts.Getenv("GATEWAY_ID") || vr.opts.Service.Status().Listener == egress.ListenerOff {
		writeJSONStatus(w, 404, map[string]string{"error": "computer_unavailable"})
		return "", false
	}
	authHdr := r.Header.Get("Authorization")
	access, err := vr.opts.ResolveAccess(r.Context(), gatewayID, authHdr)
	if err != nil {
		vr.opts.Log("VM egress status failed", map[string]any{"error": err.Error()})
		writeJSONStatus(w, 503, map[string]string{"error": "egress_unavailable"})
		return "", false
	}
	if !controllingAccess(access) {
		writeJSONStatus(w, accessDeniedStatus(access.Kind), map[string]string{"error": "forbidden"})
		return "", false
	}
	return authHdr, true
}

func (vr *VMEgressRouter) Handler(gatewayIDFn func(*http.Request) string) http.Handler {
	wrapAuth := func(h http.HandlerFunc) http.Handler {
		if vr.opts.AuthMW != nil {
			return vr.opts.AuthMW(h)
		}
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gwID := ""
		if gatewayIDFn != nil {
			gwID = gatewayIDFn(r)
		}
		path := r.URL.Path
		switch {
		case r.Method == http.MethodGet && path == "/egress":
			wrapAuth(func(w http.ResponseWriter, r *http.Request) {
				if _, ok := vr.authorize(w, r, gwID); !ok {
					return
				}
				writeJSONNoStore(w, 200, vr.opts.Service.Status())
			}).ServeHTTP(w, r)
		case r.Method == http.MethodPost && path == "/egress/mode":
			wrapAuth(func(w http.ResponseWriter, r *http.Request) {
				if _, ok := vr.authorize(w, r, gwID); !ok {
					return
				}
				raw, err := io.ReadAll(io.LimitReader(r.Body, 4096))
				if err != nil {
					writeJSONStatus(w, 400, map[string]string{"error": "invalid_mode"})
					return
				}
				var body map[string]any
				if json.Unmarshal(raw, &body) != nil || len(body) != 1 {
					writeJSONStatus(w, 400, map[string]string{"error": "invalid_mode"})
					return
				}
				modeStr, ok := body["mode"].(string)
				if !ok || !egress.IsValidMode(modeStr) {
					writeJSONStatus(w, 400, map[string]string{"error": "invalid_mode"})
					return
				}
				st, err := vr.opts.Service.SetMode(r.Context(), egress.Mode(modeStr))
				if err != nil {
					vr.opts.Log("VM egress mode change failed", map[string]any{"error": err.Error()})
					writeJSONStatus(w, 503, map[string]string{"error": "egress_unavailable"})
					return
				}
				writeJSONNoStore(w, 200, st)
			}).ServeHTTP(w, r)
		case r.Method == http.MethodPost && path == "/egress/ticket":
			wrapAuth(func(w http.ResponseWriter, r *http.Request) {
				authHdr, ok := vr.authorize(w, r, gwID)
				if !ok {
					return
				}
				uid, _ := auth.UIDFromContext(r.Context())
				ticketStr, expiresAt := vr.tickets.Issue(&wsSession{
					uid:       uid,
					gatewayID: gwID,
					reauthorize: func(ctx context.Context) bool {
						acc, err := vr.opts.ResolveAccess(ctx, gwID, authHdr)
						return err == nil && controllingAccess(acc)
					},
				})
				writeJSONNoStore(w, 200, map[string]any{
					"ticket":    ticketStr,
					"expiresAt": expiresAt.UTC().Format(time.RFC3339Nano),
				})
			}).ServeHTTP(w, r)
		default:
			http.NotFound(w, r)
		}
	})
}

func (vr *VMEgressRouter) RegisterWS(router *ws.UpgradeRouter, allowedOrigins func(string, bool) bool) {
	var redeemedMu sync.Mutex
	redeemed := make(map[*http.Request]*wsSession)

	router.Add(ws.Route{
		Match: func(path string) bool {
			return strings.HasPrefix(chatproxy.StripGatewayPrefix(path), EgressWSPrefix)
		},
		ExtractTicket: func(path string) (string, bool) {
			t := wsTicketFromPath(chatproxy.StripGatewayPrefix(path), EgressWSPrefix)
			return t, t != ""
		},
		AllowOrigin:     allowedOrigins,
		MaxPayloadBytes: egress.MaxFrameBytes,
		Authorize: func(r *http.Request) error {
			path := strings.SplitN(r.URL.Path, "?", 2)[0]
			ticket := wsTicketFromPath(chatproxy.StripGatewayPrefix(path), EgressWSPrefix)
			sess, ok := vr.tickets.Redeem(ticket)
			if !ok || vr.opts.Service.Status().Listener == egress.ListenerOff || authorizeSession(r.Context(), sess, 5*time.Second) != "allowed" {
				return &ws.AuthorizeError{StatusCode: 401, ErrorCode: "EGRESS_ACCESS_DENIED"}
			}
			redeemedMu.Lock()
			redeemed[r] = sess
			redeemedMu.Unlock()
			return nil
		},
		OnUpgrade: func(conn *ws.Conn, r *http.Request, _ string) {
			redeemedMu.Lock()
			sess := redeemed[r]
			delete(redeemed, r)
			redeemedMu.Unlock()
			if sess == nil {
				_ = conn.WriteClose(1008, "Egress session missing")
				_ = conn.Close()
				return
			}
			stop := monitorSessionAuthorization(sess, vr.opts.AuthorizationInterval, 5*time.Second, func(result string) {
				vr.opts.Log("VM egress authorization ended", map[string]any{"uid": sess.uid, "result": result})
				code := uint16(1011)
				if result == "revoked" {
					code = 1008
				}
				_ = conn.WriteClose(code, "Egress authorization ended")
				_ = conn.Close()
			})
			conn.OnClose(func(uint16, string) { stop() })
			vr.opts.Service.AttachShell(egress.NewWSTunnelSocket(conn))
			vr.opts.Log("VM egress desktop connected", map[string]any{"uid": sess.uid})
		},
	})
}

type PasskeysRouterOptions struct {
	Host                  *webauthn.PasskeyLinkHost
	Available             func() bool
	Getenv                func(string) string
	ResolveAccess         AdminAccessResolver
	Tickets               *chatproxy.WSTicketStore[*wsSession]
	AuthMW                func(http.Handler) http.Handler
	AuthorizationInterval time.Duration
	Log                   func(msg string, meta map[string]any)
}

type VMPasskeysRouter struct {
	opts    PasskeysRouterOptions
	tickets *chatproxy.WSTicketStore[*wsSession]
}

func NewVMPasskeysRouter(opts PasskeysRouterOptions) *VMPasskeysRouter {
	if opts.Getenv == nil {
		opts.Getenv = os.Getenv
	}
	if opts.ResolveAccess == nil {
		opts.ResolveAccess = DefaultAdminAccessResolver(NativeAdminAccessOptions{Getenv: opts.Getenv})
	}
	if opts.Tickets == nil {
		opts.Tickets = chatproxy.NewWSTicketStore[*wsSession](30*time.Second, time.Now)
	}
	if opts.AuthorizationInterval <= 0 {
		opts.AuthorizationInterval = 10 * time.Second
	}
	if opts.Log == nil {
		opts.Log = func(string, map[string]any) {}
	}
	if opts.Available == nil {
		opts.Available = func() bool { return IsGatewayVM(opts.Getenv) }
	}
	return &VMPasskeysRouter{opts: opts, tickets: opts.Tickets}
}

func (pr *VMPasskeysRouter) authorize(w http.ResponseWriter, r *http.Request, gatewayID string) (string, bool) {
	if gatewayID == "" || gatewayID != pr.opts.Getenv("GATEWAY_ID") || !pr.opts.Available() {
		writeJSONStatus(w, 404, map[string]string{"error": "computer_unavailable"})
		return "", false
	}
	authHdr := r.Header.Get("Authorization")
	access, err := pr.opts.ResolveAccess(r.Context(), gatewayID, authHdr)
	if err != nil {
		pr.opts.Log("VM passkey ticket failed", map[string]any{"error": err.Error()})
		writeJSONStatus(w, 503, map[string]string{"error": "passkeys_unavailable"})
		return "", false
	}
	if !controllingAccess(access) {
		writeJSONStatus(w, accessDeniedStatus(access.Kind), map[string]string{"error": "forbidden"})
		return "", false
	}
	return authHdr, true
}

func (pr *VMPasskeysRouter) Handler(gatewayIDFn func(*http.Request) string) http.Handler {
	wrapAuth := func(h http.HandlerFunc) http.Handler {
		if pr.opts.AuthMW != nil {
			return pr.opts.AuthMW(h)
		}
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/passkeys/ticket" {
			http.NotFound(w, r)
			return
		}
		gwID := ""
		if gatewayIDFn != nil {
			gwID = gatewayIDFn(r)
		}
		wrapAuth(func(w http.ResponseWriter, r *http.Request) {
			authHdr, ok := pr.authorize(w, r, gwID)
			if !ok {
				return
			}
			uid, _ := auth.UIDFromContext(r.Context())
			ticketStr, expiresAt := pr.tickets.Issue(&wsSession{
				uid:       uid,
				gatewayID: gwID,
				reauthorize: func(ctx context.Context) bool {
					acc, err := pr.opts.ResolveAccess(ctx, gwID, authHdr)
					return err == nil && controllingAccess(acc)
				},
			})
			writeJSONNoStore(w, 200, map[string]any{
				"ticket":    ticketStr,
				"expiresAt": expiresAt.UTC().Format(time.RFC3339Nano),
			})
		}).ServeHTTP(w, r)
	})
}

func (pr *VMPasskeysRouter) RegisterWS(router *ws.UpgradeRouter, allowedOrigins func(string, bool) bool) {
	var redeemedMu sync.Mutex
	redeemed := make(map[*http.Request]*wsSession)

	router.Add(ws.Route{
		Match: func(path string) bool {
			return strings.HasPrefix(chatproxy.StripGatewayPrefix(path), PasskeyWSPrefix)
		},
		ExtractTicket: func(path string) (string, bool) {
			t := wsTicketFromPath(chatproxy.StripGatewayPrefix(path), PasskeyWSPrefix)
			return t, t != ""
		},
		AllowOrigin:     allowedOrigins,
		MaxPayloadBytes: webauthn.LinkMaxMessageBytes,
		Authorize: func(r *http.Request) error {
			path := strings.SplitN(r.URL.Path, "?", 2)[0]
			ticket := wsTicketFromPath(chatproxy.StripGatewayPrefix(path), PasskeyWSPrefix)
			sess, ok := pr.tickets.Redeem(ticket)
			if !ok || !pr.opts.Available() || authorizeSession(r.Context(), sess, 5*time.Second) != "allowed" {
				return &ws.AuthorizeError{StatusCode: 401, ErrorCode: "PASSKEY_ACCESS_DENIED"}
			}
			redeemedMu.Lock()
			redeemed[r] = sess
			redeemedMu.Unlock()
			return nil
		},
		OnUpgrade: func(conn *ws.Conn, r *http.Request, _ string) {
			redeemedMu.Lock()
			sess := redeemed[r]
			delete(redeemed, r)
			redeemedMu.Unlock()
			if sess == nil {
				_ = conn.WriteClose(1008, "Passkey session missing")
				_ = conn.Close()
				return
			}
			stop := monitorSessionAuthorization(sess, pr.opts.AuthorizationInterval, 5*time.Second, func(result string) {
				pr.opts.Log("VM passkey authorization ended", map[string]any{"uid": sess.uid, "result": result})
				code := uint16(1011)
				if result == "revoked" {
					code = 1008
				}
				_ = conn.WriteClose(code, "Passkey authorization ended")
				_ = conn.Close()
			})
			conn.OnClose(func(uint16, string) { stop() })
			pr.opts.Host.Attach(webauthn.NewWSPasskeySocket(conn))
			pr.opts.Log("VM passkey desktop linked", map[string]any{"uid": sess.uid})
		},
	})
}

type CdpCookiePartitionKey struct {
	TopLevelSite         string `json:"topLevelSite"`
	HasCrossSiteAncestor bool   `json:"hasCrossSiteAncestor"`
}

type CdpCookie struct {
	Name         string                 `json:"name"`
	Value        string                 `json:"value"`
	Domain       string                 `json:"domain"`
	Path         string                 `json:"path"`
	Secure       bool                   `json:"secure"`
	HTTPOnly     bool                   `json:"httpOnly"`
	Expires      *float64               `json:"expires,omitempty"`
	SameSite     string                 `json:"sameSite,omitempty"`
	PartitionKey *CdpCookiePartitionKey `json:"partitionKey,omitempty"`
	SourceScheme string                 `json:"sourceScheme,omitempty"`
	SourcePort   *int                   `json:"sourcePort,omitempty"`
}

type CdpCookieOutcome struct {
	Stored  int             `json:"stored"`
	Dropped []DroppedCookie `json:"dropped"`
}

type DroppedCookie struct {
	Name   string `json:"name"`
	Domain string `json:"domain"`
}

type RejectedCookie struct {
	Name   string `json:"name"`
	Domain string `json:"domain"`
	Reason string `json:"reason"`
}

type CdpCookieTransport interface {
	Send(frame map[string]any) error
	ReadFrame(ctx context.Context) (map[string]any, error)
	Close() error
}

type wsCookieTransport struct {
	conn *ws.Conn
}

func (t *wsCookieTransport) Send(frame map[string]any) error {
	raw, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	return t.conn.WriteText(string(raw))
}

func (t *wsCookieTransport) ReadFrame(_ context.Context) (map[string]any, error) {
	_, data, err := t.conn.ReadMessage()
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (t *wsCookieTransport) Close() error {
	return t.conn.Close()
}

type ApplyCookiesDeps struct {
	CdpURL     string
	HTTPClient *http.Client
	Connect    func(ctx context.Context, wsURL string) (CdpCookieTransport, error)
	Timeout    time.Duration
}

func AssertLoopbackCdp(rawURL string, allowedSchemes []string, label string) (*url.URL, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("CDP %s URL is invalid", label)
	}
	schemeOK := false
	for _, s := range allowedSchemes {
		if u.Scheme == s {
			schemeOK = true
			break
		}
	}
	hostname := strings.TrimSuffix(strings.TrimPrefix(u.Hostname(), "["), "]")
	if !schemeOK || (hostname != "127.0.0.1" && hostname != "::1") {
		return nil, fmt.Errorf("CDP %s URL must be loopback (got %s)", label, rawURL)
	}
	return u, nil
}

type storedCookieRaw struct {
	Name         string                 `json:"name"`
	Value        string                 `json:"value"`
	Domain       string                 `json:"domain"`
	Path         string                 `json:"path"`
	Secure       bool                   `json:"secure"`
	HTTPOnly     bool                   `json:"httpOnly"`
	SameSite     string                 `json:"sameSite"`
	SourceScheme string                 `json:"sourceScheme"`
	SourcePort   *int                   `json:"sourcePort"`
	PartitionKey *CdpCookiePartitionKey `json:"partitionKey"`
}

func CompareStoredCookies(requested []CdpCookie, jar []storedCookieRaw) CdpCookieOutcome {
	dropped := make([]DroppedCookie, 0)
	for _, c := range requested {
		found := false
		for _, entry := range jar {
			if entry.Name != c.Name ||
				!strings.EqualFold(entry.Domain, c.Domain) ||
				entry.Path != c.Path ||
				entry.Value != c.Value ||
				entry.Secure != c.Secure ||
				entry.HTTPOnly != c.HTTPOnly {
				continue
			}
			if c.SameSite != "" && entry.SameSite != c.SameSite {
				continue
			}
			if c.SourceScheme != "" && entry.SourceScheme != c.SourceScheme {
				continue
			}
			if c.SourcePort != nil && (entry.SourcePort == nil || *entry.SourcePort != *c.SourcePort) {
				continue
			}
			if c.PartitionKey == nil {
				if entry.PartitionKey != nil && entry.PartitionKey.TopLevelSite != "" {
					continue
				}
			} else {
				if entry.PartitionKey == nil ||
					entry.PartitionKey.TopLevelSite != c.PartitionKey.TopLevelSite ||
					entry.PartitionKey.HasCrossSiteAncestor != c.PartitionKey.HasCrossSiteAncestor {
					continue
				}
			}
			found = true
			break
		}
		if !found {
			dropped = append(dropped, DroppedCookie{Name: c.Name, Domain: c.Domain})
		}
	}
	return CdpCookieOutcome{
		Stored:  len(requested) - len(dropped),
		Dropped: dropped,
	}
}

func ApplyCookiesOverCdp(ctx context.Context, cookies []CdpCookie, deps ApplyCookiesDeps) (CdpCookieOutcome, error) {
	if len(cookies) == 0 {
		return CdpCookieOutcome{Stored: 0, Dropped: []DroppedCookie{}}, nil
	}
	if _, err := AssertLoopbackCdp(deps.CdpURL, []string{"http"}, "endpoint"); err != nil {
		return CdpCookieOutcome{}, err
	}
	timeout := deps.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	client := deps.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	connect := deps.Connect
	if connect == nil {
		connect = func(cctx context.Context, wsURL string) (CdpCookieTransport, error) {
			c, _, err := ws.Dial(cctx, wsURL, ws.DialOptions{HandshakeTimeout: timeout})
			if err != nil {
				return nil, err
			}
			return &wsCookieTransport{conn: c}, nil
		}
	}

	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	listReq, err := http.NewRequestWithContext(cctx, http.MethodGet, strings.TrimRight(deps.CdpURL, "/")+"/json/list", nil)
	if err != nil {
		return CdpCookieOutcome{}, err
	}
	resp, err := client.Do(listReq)
	if err != nil {
		return CdpCookieOutcome{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return CdpCookieOutcome{}, fmt.Errorf("CDP target list failed with status %d", resp.StatusCode)
	}
	var targets []struct {
		Type                 string `json:"type"`
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&targets); err != nil {
		return CdpCookieOutcome{}, err
	}
	wsURL := ""
	for _, tgt := range targets {
		if tgt.Type == "page" && tgt.WebSocketDebuggerURL != "" {
			wsURL = tgt.WebSocketDebuggerURL
			break
		}
		if wsURL == "" && tgt.WebSocketDebuggerURL != "" {
			wsURL = tgt.WebSocketDebuggerURL
		}
	}
	if wsURL == "" {
		return CdpCookieOutcome{}, errors.New("No CDP page target is available")
	}
	if _, err := AssertLoopbackCdp(wsURL, []string{"ws", "wss"}, "websocket"); err != nil {
		return CdpCookieOutcome{}, err
	}

	transport, err := connect(cctx, wsURL)
	if err != nil {
		return CdpCookieOutcome{}, err
	}
	defer transport.Close()

	call := func(id int, method string, params any) (map[string]any, error) {
		frame := map[string]any{"id": id, "method": method}
		if params != nil {
			frame["params"] = params
		}
		if err := transport.Send(frame); err != nil {
			return nil, fmt.Errorf("CDP %s failed: %w", method, err)
		}
		for {
			msg, err := transport.ReadFrame(cctx)
			if err != nil {
				return nil, fmt.Errorf("CDP %s failed: %w", method, err)
			}
			idFloat, ok := msg["id"].(float64)
			if !ok || int(idFloat) != id {
				continue
			}
			if errVal, has := msg["error"]; has && errVal != nil {
				b, _ := json.Marshal(errVal)
				return nil, fmt.Errorf("CDP %s failed: %s", method, string(b))
			}
			res, _ := msg["result"].(map[string]any)
			if res == nil {
				res = map[string]any{}
			}
			return res, nil
		}
	}

	if _, err := call(1, "Network.setCookies", map[string]any{"cookies": cookies}); err != nil {
		return CdpCookieOutcome{}, err
	}
	allRes, err := call(2, "Network.getAllCookies", nil)
	if err != nil {
		return CdpCookieOutcome{}, err
	}
	jarBytes, _ := json.Marshal(allRes["cookies"])
	var jar []storedCookieRaw
	_ = json.Unmarshal(jarBytes, &jar)
	return CompareStoredCookies(cookies, jar), nil
}

var (
	domainPattern       = regexp.MustCompile(`^[a-z0-9-]{1,63}(?:\.[a-z0-9-]{1,63})+$`)
	forbiddenImportHost = []string{
		"octogee.com",
		"firebaseapp.com",
		"web.app",
		"firebase.com",
		"firebaseio.com",
		"identitytoolkit.googleapis.com",
		"securetoken.googleapis.com",
	}
	sameSiteAllowed      = map[string]bool{"Strict": true, "Lax": true, "None": true}
	sourceSchemesAllowed = map[string]bool{"Unset": true, "NonSecure": true, "Secure": true}
)

func IsForbiddenImportHost(host string) bool {
	norm := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(host)), ".")
	if norm == "" {
		return true
	}
	for _, s := range forbiddenImportHost {
		if norm == s || strings.HasSuffix(norm, "."+s) {
			return true
		}
	}
	return false
}

func normalizedDomains(raw any) ([]string, bool) {
	arr, ok := raw.([]any)
	if !ok || len(arr) == 0 || len(arr) > maxDomains {
		return nil, false
	}
	out := make([]string, 0, len(arr))
	for _, entry := range arr {
		s, ok := entry.(string)
		if !ok {
			return nil, false
		}
		d := strings.ToLower(strings.TrimSpace(s))
		if len(d) > 253 || strings.HasPrefix(d, "-") || !domainPattern.MatchString(d) {
			return nil, false
		}
		out = append(out, d)
	}
	return out, true
}

func hostMatchesDomain(host string, domains map[string]bool) bool {
	norm := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(host)), ".")
	for d := range domains {
		if norm == d || strings.HasSuffix(norm, "."+d) {
			return true
		}
	}
	return false
}

func parseCookieEntry(raw any, domains map[string]bool) (*CdpCookie, *RejectedCookie) {
	m, ok := raw.(map[string]any)
	name := ""
	host := ""
	if m != nil {
		if s, ok := m["name"].(string); ok {
			name = s
		}
		if s, ok := m["domain"].(string); ok {
			host = s
		}
	}
	reject := func(reason string) (*CdpCookie, *RejectedCookie) {
		return nil, &RejectedCookie{Name: name, Domain: host, Reason: reason}
	}
	if !ok {
		return reject("invalid_fields")
	}
	val, valOK := m["value"].(string)
	path, pathOK := m["path"].(string)
	secure, secOK := m["secure"].(bool)
	httpOnly, httpOK := m["httpOnly"].(bool)
	if len(name) < 1 || len(name) > maxFieldLen ||
		!valOK || len(val) > maxFieldLen ||
		len(host) < 1 || len(host) > 253 ||
		!pathOK || len(path) < 1 || len(path) > maxPathLen || !strings.HasPrefix(path, "/") ||
		!secOK || !httpOK {
		return reject("invalid_fields")
	}
	var expires *float64
	if expRaw, has := m["expires"]; has && expRaw != nil {
		expNum, isNum := expRaw.(float64)
		if !isNum || math.IsNaN(expNum) || math.IsInf(expNum, 0) {
			return reject("invalid_fields")
		}
		if expNum > 0 {
			expires = &expNum
		}
	}
	sameSite := ""
	if ssRaw, has := m["sameSite"]; has && ssRaw != nil {
		ssStr, isStr := ssRaw.(string)
		if !isStr || !sameSiteAllowed[ssStr] {
			return reject("invalid_fields")
		}
		sameSite = ssStr
	}
	sourceScheme := ""
	if scRaw, has := m["sourceScheme"]; has && scRaw != nil {
		scStr, isStr := scRaw.(string)
		if !isStr || !sourceSchemesAllowed[scStr] {
			return reject("invalid_fields")
		}
		sourceScheme = scStr
	}
	var sourcePort *int
	if spRaw, has := m["sourcePort"]; has && spRaw != nil {
		spNum, isNum := spRaw.(float64)
		if !isNum || spNum != float64(int(spNum)) {
			return reject("invalid_fields")
		}
		p := int(spNum)
		if p != unspecifiedPort && (p < 1 || p > maxPort) {
			return reject("invalid_fields")
		}
		sourcePort = &p
	}

	if IsForbiddenImportHost(host) {
		return reject("forbidden_origin")
	}
	if !hostMatchesDomain(host, domains) {
		return reject("unlisted_domain")
	}

	var partKey *CdpCookiePartitionKey
	if pkRaw, has := m["partitionKey"]; has && pkRaw != nil {
		pkMap, isMap := pkRaw.(map[string]any)
		if !isMap {
			return reject("invalid_fields")
		}
		for k := range pkMap {
			if k != "topLevelSite" && k != "hasCrossSiteAncestor" {
				return reject("invalid_fields")
			}
		}
		topLevel, tlOK := pkMap["topLevelSite"].(string)
		crossSite, csOK := pkMap["hasCrossSiteAncestor"].(bool)
		if !tlOK || len(topLevel) > 253 || !csOK {
			return reject("invalid_fields")
		}
		origin, err := url.Parse(topLevel)
		if err != nil || origin.Scheme != "https" || origin.Hostname() == "" {
			return reject("invalid_fields")
		}
		if IsForbiddenImportHost(origin.Hostname()) {
			return reject("forbidden_origin")
		}
		partKey = &CdpCookiePartitionKey{TopLevelSite: topLevel, HasCrossSiteAncestor: crossSite}
	}

	return &CdpCookie{
		Name:         name,
		Value:        val,
		Domain:       host,
		Path:         path,
		Secure:       secure,
		HTTPOnly:     httpOnly,
		Expires:      expires,
		SameSite:     sameSite,
		PartitionKey: partKey,
		SourceScheme: sourceScheme,
		SourcePort:   sourcePort,
	}, nil
}

type VMSessionsDeps struct {
	LocalGatewayID func() string
	Available      bool
	ResolveAccess  AdminAccessResolver
	ApplyCookies   func(ctx context.Context, cookies []CdpCookie) (CdpCookieOutcome, error)
	AuthMW         func(http.Handler) http.Handler
	Log            func(msg string, meta map[string]any)
}

func NewVMSessionsHandler(deps VMSessionsDeps, gatewayIDFn func(*http.Request) string) http.Handler {
	if deps.Log == nil {
		deps.Log = func(string, map[string]any) {}
	}
	wrapAuth := func(h http.HandlerFunc) http.Handler {
		if deps.AuthMW != nil {
			return deps.AuthMW(h)
		}
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/sessions/import" {
			http.NotFound(w, r)
			return
		}
		wrapAuth(func(w http.ResponseWriter, r *http.Request) {
			gwID := ""
			if gatewayIDFn != nil {
				gwID = gatewayIDFn(r)
			}
			localGW := ""
			if deps.LocalGatewayID != nil {
				localGW = deps.LocalGatewayID()
			}
			if !deps.Available || gwID == "" || gwID != localGW {
				writeJSONStatus(w, 404, map[string]string{"error": "computer_unavailable"})
				return
			}
			access, err := deps.ResolveAccess(r.Context(), gwID, r.Header.Get("Authorization"))
			if err != nil {
				deps.Log("VM sessions access broker unavailable", map[string]any{"error": err.Error()})
				writeJSONStatus(w, 503, map[string]string{"error": "access_unavailable"})
				return
			}
			switch access.Kind {
			case "unauthenticated":
				writeJSONStatus(w, 401, map[string]string{"error": "Unauthenticated"})
				return
			case "forbidden":
				writeJSONStatus(w, 403, map[string]string{"error": "forbidden"})
				return
			case "not_found":
				writeJSONStatus(w, 404, map[string]string{"error": "computer_unavailable"})
				return
			}
			if !access.CanControl {
				writeJSONStatus(w, 403, map[string]string{"error": "forbidden"})
				return
			}

			raw, err := io.ReadAll(io.LimitReader(r.Body, maxPayloadBytes+1))
			if err != nil {
				writeJSONStatus(w, 400, map[string]string{"error": "invalid_payload"})
				return
			}
			if len(raw) > maxPayloadBytes {
				writeJSONStatus(w, 413, map[string]string{"error": "payload_too_large"})
				return
			}
			var body map[string]any
			if json.Unmarshal(raw, &body) != nil || body == nil {
				writeJSONStatus(w, 400, map[string]string{"error": "invalid_payload"})
				return
			}
			for k := range body {
				if k != "domains" && k != "cookies" {
					writeJSONStatus(w, 400, map[string]string{"error": "invalid_payload"})
					return
				}
			}
			domains, ok := normalizedDomains(body["domains"])
			if !ok {
				writeJSONStatus(w, 400, map[string]string{"error": "invalid_domains"})
				return
			}
			for _, d := range domains {
				if IsForbiddenImportHost(d) {
					writeJSONStatus(w, 400, map[string]string{"error": "forbidden_domain"})
					return
				}
			}
			cookiesArr, ok := body["cookies"].([]any)
			if !ok || len(cookiesArr) == 0 || len(cookiesArr) > maxCookies {
				writeJSONStatus(w, 400, map[string]string{"error": "invalid_cookies"})
				return
			}

			domainSet := make(map[string]bool, len(domains))
			for _, d := range domains {
				domainSet[d] = true
			}
			accepted := make([]CdpCookie, 0, len(cookiesArr))
			rejected := make([]RejectedCookie, 0)
			for _, entry := range cookiesArr {
				c, rej := parseCookieEntry(entry, domainSet)
				if rej != nil {
					rejected = append(rejected, *rej)
				} else if c != nil {
					accepted = append(accepted, *c)
				}
			}

			uid, _ := auth.UIDFromContext(r.Context())
			outcome, err := deps.ApplyCookies(r.Context(), accepted)
			if err != nil {
				deps.Log("VM sessions import failed to apply", map[string]any{"gatewayId": access.GatewayID, "uid": uid, "error": err.Error()})
				writeJSONStatus(w, 502, map[string]string{"error": "computer_unreachable"})
				return
			}
			for _, dropped := range outcome.Dropped {
				rejected = append(rejected, RejectedCookie{Name: dropped.Name, Domain: dropped.Domain, Reason: "not_stored"})
			}
			deps.Log("VM sessions import applied", map[string]any{
				"event":         "computer.sessions.import",
				"gatewayId":     access.GatewayID,
				"uid":           uid,
				"workspaceSlug": access.WorkspaceSlug,
				"domains":       domains,
				"applied":       outcome.Stored,
				"rejected":      len(rejected),
			})
			writeJSONNoStore(w, 200, map[string]any{
				"applied":  outcome.Stored,
				"rejected": rejected,
			})
		}).ServeHTTP(w, r)
	})
}

var accentRe = regexp.MustCompile(`^#[0-9a-f]{6}$`)

func ResolveVMControlURL(getenv func(string) string) (string, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	raw := strings.TrimSpace(getenv("GATEWAY_COMPUTER_CONTROL_URL"))
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" ||
		(u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost" && u.Hostname() != "::1") ||
		(u.Path != "" && u.Path != "/") ||
		u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("GATEWAY_COMPUTER_CONTROL_URL must be a bare http:// loopback origin (got %s)", raw)
	}
	return u.Scheme + "://" + u.Host, nil
}

func ParseStyleRequest(body map[string]any) (string, string, bool) {
	if body == nil {
		return "", "", false
	}
	style, ok := body["style"].(string)
	if !ok || (style != "familiar" && style != "omarchy") {
		return "", "", false
	}
	accRaw, has := body["accent"]
	if !has || accRaw == nil {
		return style, "", true
	}
	accStr, ok := accRaw.(string)
	if style != "familiar" || !ok || !accentRe.MatchString(accStr) {
		return "", "", false
	}
	return style, accStr, true
}

func ParseNoteRequest(body map[string]any) (string, bool) {
	if body == nil {
		return "", false
	}
	raw, ok := body["note"].(string)
	if !ok {
		return "", false
	}
	note := strings.TrimSpace(raw)
	if len(note) == 0 || len(note) > noteMaxLen {
		return "", false
	}
	return note, true
}

type InternalVMRouterDeps struct {
	ControlURL    string
	Client        *http.Client
	ControlSecret func() string
	Getenv        func(string) string
	InternalAuth  func(http.Handler) http.Handler
	Log           func(msg string, meta map[string]any)
}

func NewInternalVMHandler(deps InternalVMRouterDeps) http.Handler {
	if deps.Client == nil {
		deps.Client = http.DefaultClient
	}
	if deps.Log == nil {
		deps.Log = func(string, map[string]any) {}
	}
	forward := func(w http.ResponseWriter, r *http.Request, path string, body map[string]any) {
		if deps.ControlURL == "" {
			writeJSONStatus(w, 404, map[string]string{"error": "computer_unavailable"})
			return
		}
		hdr := egress.BuildDesktopControlHeaders(deps.ControlSecret, deps.Getenv)
		if hdr == nil {
			deps.Log("desktop control API secret unavailable", map[string]any{"path": path})
			writeJSONStatus(w, 503, map[string]string{"error": "computer_unreachable"})
			return
		}
		payload, _ := json.Marshal(body)
		ctx, cancel := context.WithTimeout(r.Context(), vmControlTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, deps.ControlURL+path, bytes.NewReader(payload))
		if err != nil {
			writeJSONStatus(w, 503, map[string]string{"error": "computer_unreachable"})
			return
		}
		req.Header = hdr
		resp, err := deps.Client.Do(req)
		if err != nil {
			deps.Log("desktop control API unreachable", map[string]any{"path": path, "error": err.Error()})
			writeJSONStatus(w, 503, map[string]string{"error": "computer_unreachable"})
			return
		}
		defer resp.Body.Close()
		textBytes, _ := io.ReadAll(resp.Body)
		var answer any
		if json.Unmarshal(textBytes, &answer) != nil {
			msg := string(textBytes)
			if len(msg) > 200 {
				msg = msg[:200]
			}
			answer = map[string]string{"error": msg}
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			deps.Log("desktop control API refused a request", map[string]any{"path": path, "status": resp.StatusCode, "answer": answer})
		}
		writeJSONNoStore(w, resp.StatusCode, answer)
	}

	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 64*1024))
		_ = json.Unmarshal(raw, &body)
		switch r.URL.Path {
		case "/style":
			style, accent, ok := ParseStyleRequest(body)
			if !ok {
				writeJSONStatus(w, 400, map[string]string{"error": "invalid_style"})
				return
			}
			out := map[string]any{"style": style}
			if accent != "" {
				out["accent"] = accent
			}
			forward(w, r, "/style", out)
		case "/desk/note":
			note, ok := ParseNoteRequest(body)
			if !ok {
				writeJSONStatus(w, 400, map[string]string{"error": "invalid_note"})
				return
			}
			forward(w, r, "/desk/note", map[string]any{"note": note})
		default:
			http.NotFound(w, r)
		}
	})
	if deps.InternalAuth != nil {
		return deps.InternalAuth(h)
	}
	return h
}

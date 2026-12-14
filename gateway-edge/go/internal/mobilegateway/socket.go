package mobilegateway

import (
	"context"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawcontrol"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

type SocketOptions struct {
	GatewayID   string
	Getenv      func(string) string
	Broker      Broker
	RPC         RPC
	Surface     *openclawcontrol.Surface
	Enrollments *Enrollments
	Now         func() time.Time
	TrustHops   int
}

type candidates struct {
	mu          sync.Mutex
	enrollments map[string]int
	addresses   map[string]int
}

func (c *candidates) acquire(address, id string) (func(), bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.addresses[address] >= 12 || c.enrollments[id] >= 6 {
		return nil, false
	}
	c.addresses[address]++
	c.enrollments[id]++
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.addresses[address]--; c.addresses[address] == 0 {
				delete(c.addresses, address)
			}
			if c.enrollments[id]--; c.enrollments[id] == 0 {
				delete(c.enrollments, id)
			}
		})
	}, true
}

type admitted struct {
	binding *Binding
	release func()
}

func socketRoute(r *http.Request, gatewayID string) (string, string, bool) {
	uri := r.RequestURI
	if strings.HasPrefix(uri, "/openclaw/mobile/") {
		uri = "/g/" + gatewayID + uri
	}
	return Route(uri, gatewayID)
}

func AttachSocket(router *ws.UpgradeRouter, opts SocketOptions) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Enrollments == nil {
		opts.Enrollments = NewEnrollments()
	}
	held := &candidates{enrollments: map[string]int{}, addresses: map[string]int{}}
	var pending sync.Map
	router.Add(ws.Route{
		Match: func(p string) bool { return strings.HasPrefix(p, "/openclaw/mobile/") },
		AllowOrigin: func(origin string, has bool) bool {
			want, err := Origin(opts.Getenv)
			return !has || (err == nil && origin == want)
		},
		MaxPayloadBytes: openclawcontrol.MaxUpstreamWSFrameBytes,
		Authorize: func(r *http.Request) error {
			id, _, ok := socketRoute(r, opts.GatewayID)
			if !ok || !Enabled(opts.Getenv) {
				return &ws.AuthorizeError{StatusCode: http.StatusUnauthorized, ErrorCode: "MOBILE_FORBIDDEN"}
			}
			release, ok := held.acquire(auth.ClientIP(r, opts.TrustHops), id)
			if !ok {
				return &ws.AuthorizeError{StatusCode: http.StatusUnauthorized, ErrorCode: "MOBILE_LIMITED"}
			}
			binding, err := opts.Broker.Call(r.Context(), "inspect", id, nil)
			if err != nil {
				release()
				return &ws.AuthorizeError{StatusCode: http.StatusUnauthorized, ErrorCode: "MOBILE_UNAUTHORIZED"}
			}
			pending.Store(r, admitted{binding: binding, release: release})
			time.AfterFunc(10*time.Second, func() {
				if value, ok := pending.LoadAndDelete(r); ok {
					value.(admitted).release()
				}
			})
			return nil
		},
		OnAcceptFailed: func(r *http.Request) {
			if value, ok := pending.LoadAndDelete(r); ok {
				value.(admitted).release()
			}
		},
		OnUpgrade: func(conn *ws.Conn, r *http.Request, _ string) {
			value, ok := pending.LoadAndDelete(r)
			if !ok {
				_ = conn.WriteClose(ws.ClosePolicyViolation, "mobile-unauthorized")
				return
			}
			grant := value.(admitted)
			defer grant.release()
			_, path, _ := socketRoute(r, opts.GatewayID)
			origin, err := Origin(opts.Getenv)
			b := grant.binding
			sess := openclawcontrol.Session{SessionID: b.ID, UID: b.UID, GatewayID: b.GatewayID, RevisionID: b.GatewayID, WorkspaceSlug: b.WorkspaceSlug}
			if strings.HasPrefix(path, "/desktop/observe?") {
				defer opts.Enrollments.register(b.ID, conn)()
				opts.Surface.BridgeMobileDesktop(conn, sess, path, func(ctx context.Context) bool {
					current, err := opts.Broker.Call(ctx, "authorize", b.ID, nil)
					return err == nil && checkNative(ctx, opts.Broker, opts.RPC, opts.Enrollments, current, "operator") == nil
				})
				return
			}
			if path != "/" || err != nil {
				_ = conn.WriteClose(ws.ClosePolicyViolation, "invalid-mobile-path")
				return
			}
			defer opts.Enrollments.register(b.ID, conn)()
			t := newTransport(b, opts.Broker, opts.RPC, opts.Enrollments, opts.Now, origin, "/g/"+opts.GatewayID+"/openclaw/mobile/"+b.ID, func(reason string) {
				_ = conn.WriteClose(ws.ClosePolicyViolation, reason)
				conn.Terminate()
			})
			defer t.stop()
			opts.Surface.BridgeMobileSocket(conn, r, sess, t)
		},
	})
}

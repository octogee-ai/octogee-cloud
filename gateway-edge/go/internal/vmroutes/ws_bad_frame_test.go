package vmroutes

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/webauthn"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

func TestDesktopLinksAreReleasedAfterABadFrame(t *testing.T) {
	getenv := func(key string) string {
		return map[string]string{"GATEWAY_ID": "gw-vm-1", "GATEWAY_CLASS": "isolated", "GATEWAY_RUNTIME_KIND": "gce-vm"}[key]
	}
	hangUp := func(c *net.TCPConn) { _ = c.CloseWrite() }
	reset := func(c *net.TCPConn) { _ = c.SetLinger(0); _ = c.Close() }
	frames := map[string]struct {
		wire      string
		then      func(*net.TCPConn)
		closeCode uint16
	}{
		"cut off in the length":       {wire: "\x82\xfe\x01", then: hangUp},
		"cut off in the payload":      {wire: "\x82\x84\x00\x00\x00\x00ab", then: hangUp},
		"connection reset":            {wire: "\x82", then: reset},
		"reserved bit":                {wire: "\xc2\x81\x00\x00\x00\x00a", closeCode: 1002},
		"unmasked":                    {wire: "\x82\x01a", closeCode: 1002},
		"fragmented ping":             {wire: "\x09\x80\x00\x00\x00\x00", closeCode: 1002},
		"ping over 125 bytes":         {wire: "\x89\xfe\x00\x7e\x00\x00\x00\x00", closeCode: 1002},
		"length no message can have":  {wire: "\x82\xff\xff\xff\xff\xff\xff\xff\xff\xff", closeCode: 1009},
		"message over the size limit": {wire: "\x82\xff\x00\x00\x00\x00\x7f\xff\xff\xff", closeCode: 1009},
	}
	for route, prefix := range map[string]string{"/egress/ticket": EgressWSPrefix, "/passkeys/ticket": PasskeyWSPrefix} {
		for name, tc := range frames {
			t.Run(strings.Split(route, "/")[1]+" "+name, func(t *testing.T) {
				var checks atomic.Int64
				access := func(_ context.Context, gatewayID, _ string) (NativeAdminAccessOutcome, error) {
					checks.Add(1)
					return NativeAdminAccessOutcome{Kind: "allowed", GatewayID: gatewayID, WorkspaceSlug: "ws-1", CanControl: true}, nil
				}
				authMW := func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						next.ServeHTTP(w, r.WithContext(auth.WithAuthenticatedUser(r.Context(), "uid-1", nil)))
					})
				}
				const interval = 20 * time.Millisecond
				egressRouter := NewVMEgressRouter(EgressRouterOptions{Service: bootEgressFixture(t), Getenv: getenv, ResolveAccess: access, AuthMW: authMW, AuthorizationInterval: interval})
				passkeyRouter := NewVMPasskeysRouter(PasskeysRouterOptions{
					Host: webauthn.NewPasskeyLinkHost(webauthn.PasskeyLinkHostOptions{}), Available: func() bool { return true },
					Getenv: getenv, ResolveAccess: access, AuthMW: authMW, AuthorizationInterval: interval,
				})
				upgrades, connections := ws.NewUpgradeRouter(), ws.NewConnTracker()
				upgrades.SetTracker(connections)
				anyOrigin := func(string, bool) bool { return true }
				egressRouter.RegisterWS(upgrades, anyOrigin)
				passkeyRouter.RegisterWS(upgrades, anyOrigin)
				gateway := func(*http.Request) string { return "gw-vm-1" }
				mux := http.NewServeMux()
				mux.Handle("/egress/", egressRouter.Handler(gateway))
				mux.Handle("/passkeys/", passkeyRouter.Handler(gateway))
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if !upgrades.Dispatch(w, r) {
						mux.ServeHTTP(w, r)
					}
				}))
				defer srv.Close()

				req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+route, nil)
				req.Header.Set("Authorization", "Bearer token")
				resp, err := srv.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				var issued struct{ Ticket string }
				err = json.NewDecoder(resp.Body).Decode(&issued)
				_ = resp.Body.Close()
				if err != nil || issued.Ticket == "" {
					t.Fatalf("ticket: %d, %v", resp.StatusCode, err)
				}
				conn, _, err := ws.Dial(t.Context(), "ws"+strings.TrimPrefix(srv.URL, "http")+prefix+issued.Ticket, ws.DialOptions{})
				if err != nil {
					t.Fatal(err)
				}
				wire := conn.NetConn().(*net.TCPConn)
				defer wire.Close()
				if _, err := io.WriteString(wire, tc.wire); err != nil {
					t.Fatal(err)
				}
				if tc.then != nil {
					tc.then(wire)
				}

				_ = wire.SetReadDeadline(time.Now().Add(2 * time.Second))
				reply, readErr := io.ReadAll(wire)
				if tc.closeCode != 0 && (len(reply) < 4 || reply[0] != 0x88 || binary.BigEndian.Uint16(reply[2:]) != tc.closeCode) {
					t.Errorf("the desktop was sent %q, want close code %d", reply, tc.closeCode)
				}
				if name != "connection reset" && readErr != nil {
					t.Errorf("the connection stayed open: %v", readErr)
				}
				for deadline := time.Now().Add(time.Second); connections.Active() != 0 && time.Now().Before(deadline); {
					time.Sleep(time.Millisecond)
				}
				if open := connections.Active(); open != 0 {
					t.Errorf("%d connections are still counted as open", open)
				}
				time.Sleep(2 * interval)
				settled := checks.Load()
				time.Sleep(5 * interval)
				if later := checks.Load(); later != settled {
					t.Errorf("access was checked %d more times after the desktop was gone", later-settled)
				}
			})
		}
	}
}

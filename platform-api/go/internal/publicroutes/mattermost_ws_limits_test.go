package publicroutes

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/ws"
)

// viaProxy is an upgrade that reached the service through a trusted proxy for one client address.
func viaProxy(client string) http.Header {
	headers := wsHeaders("")
	headers.Set("X-Forwarded-For", client+", 10.0.0.2")
	return headers
}

func fromAddr(handler http.Handler, addr string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = addr
		handler.ServeHTTP(w, r)
	})
}

// dialRawWS also returns the browser's end of the connection, to drain without answering pings.
func dialRawWS(t *testing.T, handler http.Handler, headers http.Header) (*ws.Conn, net.Conn) {
	t.Helper()
	var raw net.Conn
	dial := pipeDialHandler(t, handler)
	conn, err := ws.Dial(t.Context(), "ws://api.local"+MattermostWSPath, ws.DialOptions{Headers: headers, Dial: func(ctx context.Context, network, addr string) (_ net.Conn, err error) {
		raw, err = dial(ctx, network, addr)
		return raw, err
	}})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	return conn, raw
}

func TestMattermostWSConnectionCapsAndRelease(t *testing.T) {
	const trusted = "10.0.0.1:44321"
	for _, tc := range []struct {
		name          string
		perIP, total  int
		clients       [2]string
		blocked, free string
		want          int
	}{
		{"per client", 2, 10, [2]string{"198.51.100.10", "198.51.100.10"}, "198.51.100.10", "203.0.113.5", http.StatusTooManyRequests},
		{"in total", 5, 2, [2]string{"198.51.100.1", "198.51.100.2"}, "198.51.100.3", "", http.StatusServiceUnavailable},
	} {
		for name, upgrades := range map[string]int{"default upgrade rate": 0, "own upgrade rate": 100} {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					upstream := &fakeMattermost{}
					proxy := newWSProxy(t, upstream, func(deps *MattermostWSDeps) {
						deps.MaxConnsPerIP, deps.MaxConnections = tc.perIP, tc.total
						if upgrades > 0 {
							deps.UpgradeLimiter = middleware.NewRateLimiter(upgrades, time.Minute, nil, nil)
						}
					})
					handler := fromAddr(proxy, trusted)
					first := dialWS(t, handler, viaProxy(tc.clients[0]))
					dialWS(t, handler, viaProxy(tc.clients[1]))
					synctest.Wait()
					if got := wsUpgradeStatus(handler, http.MethodGet, viaProxy(tc.blocked)); got != tc.want {
						t.Fatalf("status over the cap = %d, want %d", got, tc.want)
					}
					// A client that connects directly cannot pass for another one.
					if got := wsUpgradeStatus(fromAddr(proxy, tc.blocked+":55555"), http.MethodGet, viaProxy("203.0.113.99")); got != tc.want {
						t.Fatalf("status over the cap with a forged address = %d, want %d", got, tc.want)
					}
					upstream.wantDials(t, 2)
					if tc.free != "" {
						dialWS(t, handler, viaProxy(tc.free))
					}
					_ = first.WriteClose(1000, "done")
					synctest.Wait()
					dialWS(t, handler, viaProxy(tc.blocked))
				})
			})
		}
	}
}

func TestMattermostWSUpgradeRateLimit(t *testing.T) {
	for name, caps := range map[string][2]int{"default connection caps": {}, "own connection caps": {10, 20}} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				upstream := &fakeMattermost{}
				proxy := newWSProxy(t, upstream, func(deps *MattermostWSDeps) {
					deps.UpgradeLimiter = middleware.NewRateLimiter(2, time.Minute, nil, nil)
					deps.MaxConnsPerIP, deps.MaxConnections = caps[0], caps[1]
				})
				handler := fromAddr(proxy, "10.0.0.1:44321")
				upgrade := func(client string) {
					t.Helper()
					_ = dialWS(t, handler, viaProxy(client)).WriteClose(1000, "done")
					synctest.Wait()
				}
				upgrade("198.51.100.20")
				upgrade("198.51.100.20")
				for _, wait := range []time.Duration{0, time.Minute - time.Nanosecond} {
					time.Sleep(wait)
					rec := wsUpgradeResponse(handler, http.MethodGet, viaProxy("198.51.100.20"))
					if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
						t.Fatalf("third upgrade after %s = %d with Retry-After %q, want 429", wait, rec.Code, rec.Header().Get("Retry-After"))
					}
				}
				upstream.wantDials(t, 2)
				upgrade("198.51.100.21")
				time.Sleep(time.Nanosecond)
				upgrade("198.51.100.20")
			})
		})
	}
}

// Each way of signing in must leave both sides with a deadline of their own.
func TestMattermostWSClosesWhenOneSideGoesSilent(t *testing.T) {
	const idle, ping = 100 * time.Millisecond, 30 * time.Millisecond
	greet := func(conn *ws.Conn) { _ = conn.WriteText([]byte(wsHello)) }
	for _, tc := range []struct {
		name, bearer, challenge string
		adjust                  func(*MattermostWSDeps)
		onOpen                  func(*ws.Conn)
	}{
		{name: "signed in at the upgrade", bearer: "alice-oidc", adjust: signedInAsAlice},
		{name: "signed in by challenge", challenge: "alice-pat", adjust: signedInAsAlice},
		{name: "signed in by Mattermost's hello", onOpen: greet},
		{name: "idle timeout under its older name", bearer: "alice-oidc", adjust: func(deps *MattermostWSDeps) {
			signedInAsAlice(deps)
			deps.ReadIdleTimeout, deps.IdleTimeout = 0, idle
		}},
	} {
		// The silent side still reads but answers no ping, so only its own deadline can end the connection.
		t.Run(tc.name+"/browser", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				upstream := &fakeMattermost{onOpen: tc.onOpen}
				proxy := newWSProxy(t, upstream, func(deps *MattermostWSDeps) {
					deps.ReadIdleTimeout, deps.PingInterval = idle, ping
					if tc.adjust != nil {
						tc.adjust(deps)
					}
				})
				browser, raw := dialRawWS(t, proxy, wsHeaders(tc.bearer))
				if tc.challenge != "" {
					sendText(t, browser, challengeFrame(tc.challenge))
				}
				start := time.Now()
				go func() { _, _ = io.Copy(io.Discard, raw) }()
				wantClosedAfter(t, upstream.closed, start, idle, "browser_idle_timeout")
			})
		})
		t.Run(tc.name+"/Mattermost", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				upstream := &fakeMattermost{onOpen: tc.onOpen, silent: true}
				proxy := newWSProxy(t, upstream, func(deps *MattermostWSDeps) {
					deps.ReadIdleTimeout, deps.PingInterval = idle, ping
					if tc.adjust != nil {
						tc.adjust(deps)
					}
				})
				browser := dialWS(t, proxy, wsHeaders(tc.bearer))
				start := time.Now()
				if tc.challenge != "" {
					sendText(t, browser, challengeFrame(tc.challenge))
				}
				wantClose(t, browser, wsCloseGoingAway, "upstream_closed")
				if elapsed := time.Since(start); elapsed != idle {
					t.Fatalf("closed after %s, want %s", elapsed, idle)
				}
			})
		})
	}
}

// A browser that reads nothing leaves a ping stuck. That must delay neither the close nor its slot.
func TestMattermostWSClosesABrowserThatStoppedReading(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := &fakeMattermost{}
		proxy := newWSProxy(t, upstream, func(deps *MattermostWSDeps) {
			signedInAsAlice(deps)
			deps.ReadIdleTimeout, deps.PingInterval, deps.MaxConnections = 100*time.Millisecond, 30*time.Millisecond, 1
		})
		start := time.Now()
		dialRawWS(t, proxy, wsHeaders("alice-oidc"))
		wantClosedAfter(t, upstream.closed, start, 100*time.Millisecond, "browser_idle_timeout")
		synctest.Wait()
		if got := wsUpgradeStatus(proxy, http.MethodGet, wsHeaders("")); got != wsUpgradeAdmitted {
			t.Fatalf("status after the idle close = %d, want the slot back", got)
		}
	})
}

func wantClosedAfter(t *testing.T, closed <-chan error, start time.Time, want time.Duration, reason string) {
	t.Helper()
	select {
	case err := <-closed:
		wantCloseError(t, err, wsCloseGoingAway, reason)
		if elapsed := time.Since(start); elapsed != want {
			t.Fatalf("closed after %s, want %s", elapsed, want)
		}
	case <-time.After(10 * want):
		t.Fatalf("still open %s after the browser went silent, want a close after %s", 10*want, want)
	}
}

// A frame from the browser restarts its deadline.
func TestMattermostWSBrowserFrameExtendsItsIdleDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := &fakeMattermost{reply: func(*ws.Conn, byte, string) {}}
		proxy := newWSProxy(t, upstream, func(deps *MattermostWSDeps) {
			signedInAsAlice(deps)
			deps.ReadIdleTimeout, deps.PingInterval = 100*time.Millisecond, 30*time.Millisecond
		})
		browser, raw := dialRawWS(t, proxy, wsHeaders("alice-oidc"))
		go func() { _, _ = io.Copy(io.Discard, raw) }()
		time.Sleep(70 * time.Millisecond)
		start := time.Now()
		sendText(t, browser, `{"seq":1,"action":"ping"}`)
		wantClosedAfter(t, upstream.closed, start, 100*time.Millisecond, "browser_idle_timeout")
	})
}

// A browser that only answers pings stays connected, whichever way it signed in.
func TestMattermostWSKeepsQuietConnectionsThatAnswerPings(t *testing.T) {
	const status, hello = `{"status":"OK","seq_reply":1}`, `{"event":"hello","data":{"connection_id":"conn-1"}}`
	signIn := challengeFrame("alice-pat")
	echo := func(conn *ws.Conn, _ byte, data string) {
		if data == signIn {
			_ = conn.WriteText([]byte(status))
			_ = conn.WriteText([]byte(hello))
			return
		}
		_ = conn.WriteText([]byte("echo:" + data))
	}
	greet := func(conn *ws.Conn) { _ = conn.WriteText([]byte(wsHello)) }
	cookie := wsHeaders("")
	cookie.Set("Cookie", "MMAUTHTOKEN=cookie-secret; other=should-not-forward")
	for _, tc := range []struct {
		name      string
		headers   http.Header
		onOpen    func(*ws.Conn)
		adjust    func(*MattermostWSDeps)
		cookie    string
		challenge bool
	}{
		{name: "ping interval left at its default", headers: wsHeaders(""), onOpen: greet},
		{name: "ping interval as long as the idle timeout", headers: wsHeaders(""), onOpen: greet, adjust: func(deps *MattermostWSDeps) { deps.PingInterval = deps.ReadIdleTimeout }},
		{name: "ping interval shorter than the idle timeout", headers: wsHeaders(""), onOpen: greet, adjust: func(deps *MattermostWSDeps) { deps.PingInterval = 45 * time.Millisecond }},
		{name: "signed in by cookie", headers: cookie, onOpen: greet, cookie: "MMAUTHTOKEN=cookie-secret"},
		{name: "signed in at the upgrade, without a hello", headers: wsHeaders("alice-oidc"), adjust: signedInAsAlice},
		{name: "signed in by challenge", headers: wsHeaders(""), adjust: signedInAsAlice, challenge: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				upstream := &fakeMattermost{onOpen: tc.onOpen, reply: echo}
				proxy := newWSProxy(t, upstream, func(deps *MattermostWSDeps) {
					deps.PreAuthDeadline, deps.ReadIdleTimeout = 40*time.Millisecond, 120*time.Millisecond
					// Shorter than the quiet second below, so each ping needs a deadline of its own.
					deps.WriteTimeout = 200 * time.Millisecond
					if tc.adjust != nil {
						tc.adjust(deps)
					}
				})
				client := dialWS(t, proxy, tc.headers)
				if tc.onOpen != nil {
					wantText(t, client, wsHello)
				}
				var relayed []string
				if tc.challenge {
					sendText(t, client, signIn)
					wantText(t, client, status)
					wantText(t, client, hello)
					relayed = append(relayed, signIn)
				}
				const frame = `{"seq":1,"action":"ping"}`
				go func() {
					time.Sleep(time.Second)
					_ = client.WriteText([]byte(frame))
				}()
				wantText(t, client, "echo:"+frame)
				_ = client.WriteClose(1000, "done")
				wantRelayed(t, proxy, upstream, append(relayed, frame)...)
				if got := upstream.headers.Get("Cookie"); got != tc.cookie {
					t.Fatalf("upstream cookie = %q, want %q", got, tc.cookie)
				}
			})
		})
	}
}

// The proxy is built with its defaults: 15 seconds to sign in.
func TestMattermostWSSignInDeadline(t *testing.T) {
	t.Run("traffic does not extend it", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			upstream := &fakeMattermost{reply: func(conn *ws.Conn, _ byte, data string) { _ = conn.WriteText([]byte("ack:" + data)) }}
			proxy := newWSProxy(t, upstream, nil)
			client := dialWS(t, proxy, wsHeaders(""))
			_ = client.SetReadDeadline(time.Time{})
			start := time.Now()
			go func() {
				for client.WritePing(nil) == nil && client.WriteText([]byte(`{"seq":1,"action":"ping"}`)) == nil {
					// The bubble's clock stops when the test returns, so a sleep that outlasts it never ends.
					select {
					case <-t.Context().Done():
						return
					case <-time.After(time.Second):
					}
				}
			}()
			wantClose(t, client, wsClosePolicyViolation, "auth_timeout")
			if elapsed := time.Since(start); elapsed != 15*time.Second {
				t.Fatalf("closed after %s, want 15s", elapsed)
			}
			if err := <-upstream.closed; err == nil {
				t.Fatal("upstream stayed open")
			}
		})
	})
	t.Run("a shorter idle timeout does not cut it short", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			client := dialWS(t, newWSProxy(t, &fakeMattermost{}, func(deps *MattermostWSDeps) {
				deps.ReadIdleTimeout = 5 * time.Second
				// Mattermost's own deadline starts once it is connected. Keep it from falling on the same instant.
				dial := deps.DialContext
				deps.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
					time.Sleep(time.Second)
					return dial(ctx, network, addr)
				}
			}), wsHeaders(""))
			_ = client.SetReadDeadline(time.Time{})
			start := time.Now()
			wantClose(t, client, wsClosePolicyViolation, "auth_timeout")
			if elapsed := time.Since(start); elapsed != 15*time.Second {
				t.Fatalf("closed after %s, want 15s", elapsed)
			}
		})
	})
	t.Run("it holds before the upstream is dialed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			upstream := &fakeMattermost{}
			proxy := newWSProxy(t, upstream, func(deps *MattermostWSDeps) {
				deps.PreAuthDeadline = 2 * time.Second
				deps.VerifyAuthChallenge = func(context.Context, string) error { return errors.New("unused") }
			})
			client := dialWS(t, proxy, wsHeaders(""))
			start := time.Now()
			wantClose(t, client, wsClosePolicyViolation, "auth_timeout")
			if elapsed := time.Since(start); elapsed != 2*time.Second {
				t.Fatalf("closed after %s, want 2s", elapsed)
			}
			upstream.wantDials(t, 0)
		})
	})
	t.Run("it may be set under its older name", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			client := dialWS(t, newWSProxy(t, &fakeMattermost{}, func(deps *MattermostWSDeps) { deps.InitialAuthTimeout = 2 * time.Second }), wsHeaders(""))
			start := time.Now()
			wantClose(t, client, wsClosePolicyViolation, "auth_timeout")
			if elapsed := time.Since(start); elapsed != 2*time.Second {
				t.Fatalf("closed after %s, want 2s", elapsed)
			}
		})
	})
	for name, frames := range map[string][]string{
		"Mattermost's hello ends it":                {`{"event":"hello"}`},
		"Mattermost's hello after a status ends it": {`{"status":"OK","seq_reply":1}`, `{"event":"hello","data":{"connection_id":"conn-live"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				upstream := &fakeMattermost{
					onOpen: func(conn *ws.Conn) {
						for _, frame := range frames {
							_ = conn.WriteText([]byte(frame))
						}
					},
					reply: func(conn *ws.Conn, _ byte, data string) { _ = conn.WriteText([]byte("ack:" + data)) },
				}
				client := dialWS(t, newWSProxy(t, upstream, nil), wsHeaders(""))
				_ = client.SetReadDeadline(time.Time{})
				for _, frame := range frames {
					wantText(t, client, frame)
				}
				time.Sleep(16 * time.Second)
				sendText(t, client, "after-hello")
				wantText(t, client, "ack:after-hello")
				_ = client.WriteClose(1000, "done")
			})
		})
	}
}

package provisioner

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func sendMockGatewayChallenge(conn net.Conn, br *bufio.Reader) error {
	httpReq, err := http.ReadRequest(br)
	if err != nil {
		return err
	}
	wsKey := httpReq.Header.Get("Sec-WebSocket-Key")
	h := sha1.Sum([]byte(wsKey + wsRFC6455GUID))
	accept := base64.StdEncoding.EncodeToString(h[:])
	if _, err := fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept); err != nil {
		return err
	}

	challenge, _ := json.Marshal(map[string]any{
		"type":    "event",
		"event":   "connect.challenge",
		"payload": map[string]any{"nonce": "nonce-pool-test"},
	})
	return writeServerWSFrame(conn, 0x1, challenge)
}

func serveConcurrentMockGatewayWS(conn net.Conn, onReq func(method string, params map[string]any) (bool, any, string, bool)) {
	defer func() { _ = conn.Close() }()
	br := bufio.NewReader(conn)
	if err := sendMockGatewayChallenge(conn, br); err != nil {
		return
	}

	var writeMu sync.Mutex
	var handlersWG sync.WaitGroup
	defer handlersWG.Wait()

	for {
		opcode, payload, err := readServerWSFrame(br)
		if err != nil || opcode == 0x8 {
			return
		}
		var frame wsWireFrame
		if json.Unmarshal(payload, &frame) != nil || frame.Type != "req" {
			continue
		}
		if frame.Method == "connect" {
			resp := map[string]any{
				"type":    "res",
				"id":      frame.ID,
				"ok":      true,
				"payload": map[string]any{"type": "hello-ok", "protocol": OpenClawProtocolVersion},
			}
			raw, _ := json.Marshal(resp)
			writeMu.Lock()
			_ = writeServerWSFrame(conn, 0x1, raw)
			writeMu.Unlock()
			continue
		}
		pm, _ := frame.Params.(map[string]any)
		handlersWG.Add(1)
		go func(id, method string, params map[string]any) {
			defer handlersWG.Done()
			ok, resPayload, errMsg, drop := onReq(method, params)
			if drop {
				_ = conn.Close()
				return
			}
			resp := map[string]any{"type": "res", "id": id, "ok": ok}
			if ok {
				resp["payload"] = resPayload
			} else {
				resp["error"] = map[string]any{"code": "UNAVAILABLE", "message": errMsg}
			}
			raw, _ := json.Marshal(resp)
			writeMu.Lock()
			_ = writeServerWSFrame(conn, 0x1, raw)
			writeMu.Unlock()
		}(frame.ID, frame.Method, pm)
	}
}

func TestGatewayRPCClientPoolsConnectionAndMultiplexesConcurrentCalls(t *testing.T) {
	id, err := LoadOrCreateDeviceIdentity(filepath.Join(t.TempDir(), "device.json"))
	if err != nil {
		t.Fatal(err)
	}

	var dials atomic.Int32
	var active atomic.Int32
	var maxActive atomic.Int32
	twoInFlight := make(chan struct{})
	release := make(chan struct{})
	var onceTwo sync.Once

	rpc := NewGatewayRPCClient(GatewayRPCOptions{
		URL:      "ws://pipe.local:18789",
		Token:    "tok-pool",
		Identity: &id,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			dials.Add(1)
			c, s := net.Pipe()
			go serveConcurrentMockGatewayWS(s, func(method string, params map[string]any) (bool, any, string, bool) {
				if method == "cron.list" {
					cur := active.Add(1)
					for {
						prev := maxActive.Load()
						if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
							break
						}
					}
					if cur >= 2 {
						onceTwo.Do(func() { close(twoInFlight) })
					}
					select {
					case <-release:
					case <-time.After(2 * time.Second):
					}
					active.Add(-1)
					return true, map[string]any{"total": float64(3)}, "", false
				}
				return true, map[string]any{"ok": true}, "", false
			})
			return c, nil
		},
	})
	defer func() { _ = rpc.Close() }()

	if _, err := rpc.SecretsReload(context.Background()); err != nil {
		t.Fatalf("first sequential RPC failed: %v", err)
	}
	if _, err := rpc.SecretsReload(context.Background()); err != nil {
		t.Fatalf("second sequential RPC failed: %v", err)
	}
	if got := dials.Load(); got != 1 {
		t.Fatalf("expected sequential RPCs to reuse 1 connection, got %d dials", got)
	}

	go func() {
		select {
		case <-twoInFlight:
		case <-time.After(2 * time.Second):
		}
		close(release)
	}()

	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := rpc.CronJobCount(context.Background(), "octogee-alice-coach", true)
			if err != nil {
				errs <- err
				return
			}
			if n != 3 {
				errs <- fmt.Errorf("unexpected total %d", n)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if got := dials.Load(); got != 1 {
		t.Fatalf("expected concurrent RPCs to multiplex on 1 connection, got %d dials", got)
	}
	if got := maxActive.Load(); got < 2 {
		t.Fatalf("expected >=2 concurrent in-flight RPCs on the shared socket, got %d", got)
	}
}

func TestGatewayRPCClientReconnectsTransparentlyAfterDisconnect(t *testing.T) {
	id, err := LoadOrCreateDeviceIdentity(filepath.Join(t.TempDir(), "device.json"))
	if err != nil {
		t.Fatal(err)
	}

	var dials atomic.Int32
	var mu sync.Mutex
	var serverConns []net.Conn

	rpc := NewGatewayRPCClient(GatewayRPCOptions{
		URL:      "ws://pipe.local:18789",
		Token:    "tok-pool",
		Identity: &id,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			dialNum := dials.Add(1)
			c, s := net.Pipe()
			mu.Lock()
			serverConns = append(serverConns, s)
			mu.Unlock()
			var reqCount atomic.Int32
			go serveConcurrentMockGatewayWS(s, func(method string, params map[string]any) (bool, any, string, bool) {
				n := reqCount.Add(1)
				if dialNum == 2 && n == 2 {
					return false, nil, "", true
				}
				if method == "secrets.reload" {
					return true, map[string]any{"ok": true}, "", false
				}
				return false, nil, "app error", false
			})
			return c, nil
		},
	})

	if _, err := rpc.SecretsReload(context.Background()); err != nil {
		t.Fatalf("initial RPC failed: %v", err)
	}
	if got := dials.Load(); got != 1 {
		t.Fatalf("expected 1 dial, got %d", got)
	}

	mu.Lock()
	_ = serverConns[0].Close()
	mu.Unlock()

	if _, err := rpc.SecretsReload(context.Background()); err != nil {
		t.Fatalf("RPC after idle disconnect failed: %v", err)
	}
	if got := dials.Load(); got != 2 {
		t.Fatalf("expected reconnect after idle disconnect (2 dials), got %d", got)
	}

	if _, err := rpc.SecretsReload(context.Background()); err != nil {
		t.Fatalf("RPC after mid-flight disconnect failed: %v", err)
	}
	if got := dials.Load(); got != 3 {
		t.Fatalf("expected transparent retry after mid-flight disconnect (3 dials), got %d", got)
	}

	if _, err := rpc.SecretsReload(context.Background()); err != nil {
		t.Fatalf("RPC reusing third connection failed: %v", err)
	}
	if got := dials.Load(); got != 3 {
		t.Fatalf("expected reuse of third connection (3 dials), got %d", got)
	}

	if err := rpc.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	_, err = rpc.SecretsReload(context.Background())
	var wire *OpenclawWireError
	if !errors.As(err, &wire) || wire.Code != "connect-failed" {
		t.Fatalf("expected connect-failed after Close, got %v", err)
	}
}

func answeringGateway(t *testing.T, answer func(method string, params map[string]any) any) GatewayRPCClient {
	t.Helper()
	id, err := LoadOrCreateDeviceIdentity(filepath.Join(t.TempDir(), "device.json"))
	if err != nil {
		t.Fatal(err)
	}
	rpc := NewGatewayRPCClient(GatewayRPCOptions{
		URL:      "ws://pipe.local:18789",
		Token:    "tok-answer",
		Identity: &id,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			c, s := net.Pipe()
			go serveConcurrentMockGatewayWS(s, func(method string, params map[string]any) (bool, any, string, bool) {
				payload := answer(method, params)
				return payload != nil, payload, "unexpected " + method, false
			})
			return c, nil
		},
	})
	t.Cleanup(func() { _ = rpc.Close() })
	return rpc
}

func TestAgentMovesAcceptOnlyCompleteStorePreservingReceipts(t *testing.T) {
	type obj = map[string]any
	const coach, project = "octogee-alice-coach", "octogee-alice-proj-web-coach"
	specs := []GatewayRetainedAgentSpec{
		{AgentID: coach, Name: "Coach", Workspace: "/customers/alice", StoreID: "store-a", Schema: "alice_coach"},
		{AgentID: project, Name: "Web", Workspace: "/customers/alice/projects/web", StoreID: "store-b", Schema: "alice_web"},
	}
	detached := func(id string, changes obj) obj {
		receipt := obj{"ok": true, "agentId": id, "removedBindings": 1, "removed": []any{}, "failed": []any{}}
		maps.Copy(receipt, changes)
		return receipt
	}
	restored := func(spec GatewayRetainedAgentSpec, changes obj) obj {
		receipt := obj{"agentId": spec.AgentID, "name": spec.Name, "workspace": spec.Workspace, "storeId": spec.StoreID, "schema": spec.Schema, "agentDir": "/agents/" + spec.AgentID}
		maps.Copy(receipt, changes)
		return receipt
	}
	var payload any
	var asked obj
	rpc := answeringGateway(t, func(method string, params obj) any {
		asked = obj{method: params}
		return payload
	})
	one := func() error { return rpc.AgentsDetach(t.Context(), coach) }
	many := func() error { return rpc.AgentsDetachMany(t.Context(), []string{coach, project}) }
	restore := func() error { _, err := rpc.AgentsRestoreMany(t.Context(), specs); return err }
	batch := func(results ...any) obj { return obj{"ok": true, "results": results} }
	roster := func(agents ...any) obj { return obj{"ok": true, "reloadApplied": true, "agents": agents} }
	failure := []any{obj{"path": "/state/agent.sqlite", "reason": "held"}}
	for _, tc := range []struct {
		name    string
		call    func() error
		payload any
		ok      bool
	}{
		{"detached", one, detached(coach, nil), true},
		{"detached with an explicit clean purge", one, detached(coach, obj{"purgeFailed": false}), true},
		{"session store purge failed", one, detached(coach, obj{"purgeFailed": true}), false},
		{"unreadable purge result", one, detached(coach, obj{"purgeFailed": "false"}), false},
		{"cleanup failed", one, detached(coach, obj{"failed": failure}), false},
		{"unreadable cleanup result", one, detached(coach, obj{"failed": "none"}), false},
		{"store removed", one, detached(coach, obj{"removed": failure}), false},
		{"another agent", one, detached(project, nil), false},
		{"no cleanup report", one, obj{"ok": true, "agentId": coach}, false},

		{"batch detached", many, batch(detached(coach, nil), detached(project, nil)), true},
		{"batch purge failed", many, batch(detached(coach, nil), detached(project, obj{"purgeFailed": true})), false},
		{"batch cleanup failed", many, batch(detached(coach, nil), detached(project, obj{"failed": failure})), false},
		{"batch store removed", many, batch(detached(coach, nil), detached(project, obj{"removed": failure})), false},
		{"batch agent refused", many, batch(detached(coach, nil), detached(project, obj{"ok": false})), false},
		{"batch agent repeated", many, batch(detached(coach, nil), detached(coach, nil)), false},
		{"batch agent missing", many, batch(detached(coach, nil)), false},

		{"restored in any order", restore, roster(restored(specs[1], nil), restored(specs[0], nil)), true},
		{"restored on another store", restore, roster(restored(specs[0], nil), restored(specs[1], obj{"storeId": "store-c"})), false},
		{"restored on another schema", restore, roster(restored(specs[0], nil), restored(specs[1], obj{"schema": "bob_web"})), false},
		{"restored in another workspace", restore, roster(restored(specs[0], obj{"workspace": "/customers/bob"}), restored(specs[1], nil)), false},
		{"restored one agent twice", restore, roster(restored(specs[0], nil), restored(specs[0], nil)), false},
		{"restored but not applied", restore, obj{"ok": true, "agents": []any{restored(specs[0], nil), restored(specs[1], nil)}}, false},
	} {
		payload = tc.payload
		err := tc.call()
		var wire *OpenclawWireError
		if tc.ok && err != nil || !tc.ok && (!errors.As(err, &wire) || wire.Code != "invalid-response") {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	payload = detached(coach, nil)
	if err := one(); err != nil || !reflect.DeepEqual(asked, obj{"agents.detach": obj{"agentId": coach}}) {
		t.Fatalf("detach asked for %v: %v", asked, err)
	}
}

func TestActiveSessionsAsksTheGatewayForLiveWorkOnly(t *testing.T) {
	var payload any
	var requested map[string]any
	rpc := answeringGateway(t, func(method string, params map[string]any) any {
		if method != "sessions.list" {
			return nil
		}
		requested = params
		return payload
	})

	payload = map[string]any{"sessions": []any{map[string]any{"key": "agent:a:main", "agentId": "a", "hasActiveRun": true}}}
	active, err := rpc.ActiveSessions(context.Background(), "a")
	if err != nil || len(active) != 1 || active[0].Key != "agent:a:main" {
		t.Fatalf("active=%v err=%v", active, err)
	}
	want := map[string]any{"agentId": "a", "activeOnly": true, "archived": "all", "includeGlobal": true, "includeUnknown": true}
	if !reflect.DeepEqual(requested, want) {
		t.Fatalf("params=%v", requested)
	}

	payload = map[string]any{"sessions": []any{}}
	if active, err := rpc.ActiveSessions(context.Background(), "a"); err != nil || len(active) != 0 {
		t.Fatalf("idle: active=%v err=%v", active, err)
	}
	payload = map[string]any{"ok": true}
	if _, err := rpc.ActiveSessions(context.Background(), "a"); err == nil {
		t.Fatal("a payload without sessions read as idle")
	}
}

func TestWakeProbeBlockedWrite(t *testing.T) {
	id, err := GenerateDeviceIdentity()
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		var dials atomic.Int32
		private, peer := net.Pipe()
		rpc := NewGatewayRPCClient(GatewayRPCOptions{
			URL: "ws://pipe.local:18789", Token: "fixture", Identity: &id,
			DialContext: func(context.Context, string, string) (net.Conn, error) {
				if dials.Add(1) == 2 {
					return private, nil
				}
				c, s := net.Pipe()
				go serveMockGatewayWS(s, OpenClawProtocolVersion, func(method string, params map[string]any) (bool, any, string) {
					if method != "channels.status" {
						return false, nil, "unexpected " + method
					}
					accounts := map[string]any{}
					if params["channel"] == "mattermost" {
						accounts["mattermost"] = []any{map[string]any{
							"accountId": "alice-coach", "connected": true, "running": true, "lifecycle": "ready", "lastConnectedAt": 12345,
						}}
					}
					return true, map[string]any{"channelAccounts": accounts}, ""
				})
				return c, nil
			},
		})
		defer func() { _ = rpc.Close(); synctest.Wait() }()
		defer peer.Close()
		required := func() {
			t.Helper()
			if _, err := rpc.ChannelsStatus(t.Context()); err != nil {
				t.Fatal(err)
			}
			if gen := rpc.ChannelsStatusConnectionGeneration(); gen != 1 {
				t.Fatalf("required status connection changed to generation %d", gen)
			}
		}
		required()
		var probes wakeCoachProbes
		probe := func() int64 { return probes.connectedAt(t.Context(), rpc, "alice", "assignment-a") }
		done := make(chan int64, 1)
		start := time.Now()
		if err := peer.SetDeadline(start.Add(2 * wakeProbeTimeout)); err != nil {
			t.Fatal(err)
		}
		go func() { done <- probe() }()
		if err := sendMockGatewayChallenge(peer, bufio.NewReader(peer)); err != nil {
			t.Fatal(err)
		}
		// Consume just the first byte of the authentication frame. net.Pipe
		// cannot complete the header write while the rest remains unread.
		var first [1]byte
		if n, err := peer.Read(first[:]); err != nil || n != 1 || first[0] != 0x81 {
			t.Fatalf("expected start of authentication frame, got %x (%v)", first[:n], err)
		}
		required()
		if time.Since(start) >= wakeProbeTimeout {
			t.Fatal("required status call stalled behind authentication")
		}
		if got := <-done; got != 0 || time.Since(start) != wakeProbeTimeout {
			t.Fatalf("blocked probe returned %d after %s", got, time.Since(start))
		}
		synctest.Wait()
		if n, err := peer.Read(first[:]); n != 0 || !errors.Is(err, io.EOF) {
			t.Fatalf("private socket still open after deadline: read %d bytes (%v)", n, err)
		}
		if got := probe(); got != 12345 || dials.Load() != 3 {
			t.Fatalf("expected a fresh probe after timeout, got %d with %d dials", got, dials.Load())
		}
		required()
	})
}

func TestWakeProbeDoesNotInterruptChannelStatus(t *testing.T) {
	id, err := GenerateDeviceIdentity()
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"required-first", "probe-first", "probe-timeout"} {
		t.Run(scenario, func(t *testing.T) {
			var dials atomic.Int32
			started, release := make(chan struct{}), make(chan struct{})
			var first sync.Once
			rpc := NewGatewayRPCClient(GatewayRPCOptions{
				URL: "ws://pipe.local:18789", Token: "fixture", Identity: &id,
				DialContext: func(context.Context, string, string) (net.Conn, error) {
					dials.Add(1)
					c, s := net.Pipe()
					go serveMockGatewayWS(s, OpenClawProtocolVersion, func(method string, params map[string]any) (bool, any, string) {
						if method != "channels.status" {
							return false, nil, "unexpected " + method
						}
						probe := params["channel"] == "mattermost"
						if probe == (scenario != "required-first") {
							first.Do(func() { close(started); <-release })
						}
						return true, map[string]any{"channelAccounts": map[string]any{}}, ""
					})
					return c, nil
				},
			})
			defer rpc.Close()
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()

			slow, fast := rpc.MattermostStatus, rpc.ChannelsStatus
			if scenario == "required-first" {
				slow, fast = fast, slow
			}
			timeout := 3 * time.Second
			if scenario == "probe-timeout" {
				// Prime the required connection before the optional query stalls.
				if _, err := rpc.ChannelsStatus(t.Context()); err != nil {
					t.Fatal(err)
				}
				timeout = 250 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			done := make(chan error, 1)
			go func() { _, err := slow(ctx); done <- err }()
			select {
			case <-started:
			case err := <-done:
				t.Fatalf("first request never reached gateway: %v", err)
			}
			if scenario == "probe-timeout" {
				if err := <-done; err == nil || ctx.Err() != context.DeadlineExceeded {
					t.Fatalf("expected a slow Mattermost timeout, got %v (%v)", err, ctx.Err())
				}
				unblock()
			} else {
				// The competing request must complete before the first is released.
				quick, stop := context.WithTimeout(t.Context(), 500*time.Millisecond)
				defer stop()
				reply := make(chan error, 1)
				go func() { _, err := fast(quick); reply <- err }()
				select {
				case err := <-reply:
					if err != nil {
						t.Fatalf("competing status request failed: %v", err)
					}
				case <-quick.Done():
					t.Fatal("competing status request blocked behind stalled query")
				}
				unblock()
				if err := <-done; err != nil {
					t.Fatalf("first status request failed: %v", err)
				}
			}
			if _, err := rpc.ChannelsStatus(t.Context()); err != nil {
				t.Fatal(err)
			}
			if gen := rpc.ChannelsStatusConnectionGeneration(); gen != 1 || dials.Load() != 2 {
				t.Fatalf("required status connection disrupted or shared with probe: generation=%d, dials=%d", gen, dials.Load())
			}
		})
	}
}

func reloadTestClient(t *testing.T, handle func() (bool, any, string, bool)) GatewayRPCClient {
	t.Helper()
	id, err := GenerateDeviceIdentity()
	if err != nil {
		t.Fatal(err)
	}
	return NewGatewayRPCClient(GatewayRPCOptions{
		URL: "ws://pipe.local:18789", Token: "fixture", Identity: &id,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			c, s := net.Pipe()
			go serveConcurrentMockGatewayWS(s, func(method string, _ map[string]any) (bool, any, string, bool) {
				if method != "secrets.reload" {
					return false, nil, "unexpected " + method, false
				}
				return handle()
			})
			return c, nil
		},
	})
}

func TestGatewayRPCClientSerializesSecretsReload(t *testing.T) {
	t.Run("success", func(t *testing.T) { checkQueuedReloads(t, false, false) })
	t.Run("cancel-active", func(t *testing.T) { checkQueuedReloads(t, true, false) })
	t.Run("lost-reply", func(t *testing.T) { checkQueuedReloads(t, true, true) })
}

func checkQueuedReloads(t *testing.T, cancelActive, lostReply bool) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		blocked := make(chan struct{})
		release := sync.OnceFunc(func() { close(blocked) })
		rpc := reloadTestClient(t, func() (bool, any, string, bool) {
			switch calls.Add(1) {
			case 1:
				<-blocked
			case 2:
				// A request following a timeout may join the old snapshot.
				if lostReply {
					return true, map[string]any{"ok": true, "warningCount": 42}, "", false
				}
			}
			return true, map[string]any{"ok": true, "warningCount": 0}, "", false
		})
		defer rpc.Close()
		defer release()

		reload := func(ctx context.Context) <-chan error {
			done := make(chan error, 1)
			go func() {
				got, err := rpc.SecretsReload(ctx)
				if err == nil && got.WarningCount != 0 {
					err = errors.New("caller accepted the earlier snapshot after a lost reply")
				}
				done <- err
			}()
			synctest.Wait()
			return done
		}
		active, stop := context.WithCancel(t.Context())
		defer stop()
		first := reload(active)
		if got := calls.Load(); got != 1 {
			t.Fatalf("first reload made %d calls, want 1", got)
		}

		// Each caller has run until blocked before we cancel or release anything.
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		queued := reload(ctx)
		second := reload(t.Context())
		if got := calls.Load(); got != 1 {
			t.Fatalf("overlapping reloads reached the gateway: %d", got)
		}
		cancel()
		synctest.Wait()
		select {
		case err := <-queued:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("queued reload returned %v, want context.Canceled", err)
			}
		default:
			t.Fatal("queued reload did not unblock on cancellation")
		}

		if cancelActive {
			stop()
			synctest.Wait()
			if got := calls.Load(); got != 1 {
				t.Fatalf("active cancellation let %d reloads reach the gateway before its first reply", got)
			}
			select {
			case err := <-first:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("active reload returned %v, want context.Canceled", err)
				}
			default:
				t.Fatal("active caller did not unblock on cancellation")
			}
		}
		want := int32(2)
		if lostReply {
			// Leave the old handler blocked through the client's own timeout.
			want = 3
		} else {
			release()
		}
		if !cancelActive {
			if err := <-first; err != nil {
				t.Fatal(err)
			}
		}
		select {
		case err := <-second:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(DefaultCallTimeout + time.Second):
			t.Fatal("queued reload remained blocked after the RPC timeout")
		}
		if got := calls.Load(); got != want {
			t.Fatalf("got %d reload calls, want %d", got, want)
		}
		if lostReply {
			if _, err := rpc.SecretsReload(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := calls.Load(); got != want+1 {
				t.Fatalf("after recovery got %d calls, want %d", got, want+1)
			}
		}
	})
}

func TestReloadAfterRejection(t *testing.T) {
	testReloadRecovery(t, false)
}

func TestCancelReloadDuringRecovery(t *testing.T) {
	testReloadRecovery(t, true)
}

func testReloadRecovery(t *testing.T, loseReply bool) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		blocked := make(chan struct{})
		release := sync.OnceFunc(func() { close(blocked) })
		rpc := reloadTestClient(t, func() (bool, any, string, bool) {
			switch calls.Add(1) {
			case 1:
				return false, nil, "rejected", loseReply
			case 2:
				if loseReply {
					<-blocked
				}
			}
			return true, map[string]any{"ok": true}, "", false
		})
		defer rpc.Close()
		defer release()
		if _, err := rpc.SecretsReload(t.Context()); err == nil {
			t.Fatal("first reload unexpectedly succeeded")
		}
		if loseReply {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { _, err := rpc.SecretsReload(ctx); done <- err }()
			synctest.Wait()
			if calls.Load() != 2 {
				t.Fatal("recovery request did not reach the gateway")
			}
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("recovery returned %v", err)
			}
			release()
			synctest.Wait()
		} else if _, err := rpc.SecretsReload(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("unexpected confirmation request, got %d calls, want 2", got)
		}
	})
}

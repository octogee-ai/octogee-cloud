package provisioner

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
)

func TestFleetStatePrivateCoach(t *testing.T) {
	pub, key := testEd25519Pair(t)
	root := t.TempDir()
	config := filepath.Join(root, "openclaw.json")
	h := NewHTTPHandler(ServerOptions{GatewayID: "gw", PublicKey: pub, OpenClawDir: root, LookupEnv: func(string) string { return "" }})
	check := func(slug string, signed bool, status int, want any) {
		t.Helper()
		raw := fmt.Sprintf(`{"requestId":"id","gatewayId":"gw","privateProjectCoachSlug":%q}`, slug)
		signer := key
		if !signed {
			signer = nil
		}
		state := readFleetState(t, h, signer, raw, status)
		if state["privateProjectCoachWorkspace"] != want {
			t.Errorf("slug %q: result %v", slug, state)
		}
	}
	check("alice", true, 503, nil)
	check("", true, 200, nil)
	workspace := filepath.Join(root, "customers", "alice", ".system", "project-coaches", "app1")
	for _, agents := range []string{
		`{"entries":{"octogee-alice-proj-app1-coach":{"workspace":%q}}}`,
		`{"list":[{"id":"octogee-alice-proj-app1-coach","workspace":%q}]}`,
	} {
		if err := os.WriteFile(config, []byte(fmt.Sprintf(`{"agents":`+agents+`}`, workspace)), 0600); err != nil {
			t.Fatal(err)
		}
		check("alice", true, 200, true)
		check("bob", true, 200, false)
		check("alice", false, 401, nil)
		if err := os.WriteFile(config, []byte(fmt.Sprintf(`{"agents":`+agents+`}`, filepath.Join(root, "customers", "alice", "projects", "app1"))), 0600); err != nil {
			t.Fatal(err)
		}
		check("alice", true, 200, false)
	}
}

func fleetStateRequest(key ed25519.PrivateKey, raw string) *http.Request {
	req := httptest.NewRequest("POST", "/fleet-state/gw", strings.NewReader(raw))
	if key != nil {
		req.Header.Set(SignatureHeader, SignFleetHTTPRequest(key, FleetHTTPRequest{Method: req.Method, Path: req.URL.Path, JobID: "id", RawBody: raw}, time.Now().UnixMilli()))
	}
	return req
}

func readFleetState(t *testing.T, h http.Handler, key ed25519.PrivateKey, raw string, status int) map[string]any {
	t.Helper()
	req := fleetStateRequest(key, raw)
	out := httptest.NewRecorder()
	h.ServeHTTP(out, req)
	var state map[string]any
	if json.Unmarshal(out.Body.Bytes(), &state) != nil || out.Code != status {
		t.Fatalf("status %d result %s", out.Code, out.Body)
	}
	return state
}

type wakeStatusRPC struct {
	GatewayRPCClient
	status func(context.Context) (any, error)
}

func (r wakeStatusRPC) MattermostStatus(ctx context.Context) (any, error) {
	return r.status(ctx)
}

// Hold HTTP delivery until the test allows this poll to complete.
type heldFleetResponse struct {
	*httptest.ResponseRecorder
	writing, deliver chan struct{}
}

func (r heldFleetResponse) WriteHeader(status int) {
	close(r.writing)
	<-r.deliver
	r.ResponseRecorder.WriteHeader(status)
}

func TestFleetStateWakeCoach(t *testing.T) {
	pub, key := testEd25519Pair(t)
	root := t.TempDir()
	when := int64(1_700_000_000_000)
	_, err := identity.WriteUserClaim(root, identity.UserClaimRecord{SchemaVersion: 1, GatewayID: "gw", OwnerUID: "u1", BuilderSlug: "alice", ClaimedAt: when, OverlayAppliedAt: &when})
	if err != nil {
		t.Fatal(err)
	}
	kind := "gce-vm"
	lookup := func(k string) string {
		switch k {
		case "GATEWAY_RUNTIME_KIND":
			return kind
		case "GITEA_URL":
			return "https://gitea.example.invalid"
		}
		return ""
	}
	rt := NewRuntimeTracker()
	rt.SetStatus("ready")
	rpc := wakeStatusRPC{status: func(context.Context) (any, error) { t.Error("unexpected channel probe"); return nil, nil }}
	l := NewLifecycleService("gw", "isolated", root, true, "alice", nil, rpc, rt, lookup, nil)
	opts := ServerOptions{GatewayID: "gw", PublicKey: pub, OpenClawDir: root, LookupEnv: lookup, Lifecycle: l, Runtime: rt}
	h := NewHTTPHandler(opts)
	const scope = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const wake = `{"requestId":"id","gatewayId":"gw","wakeCoachSlug":"alice","wakeCoachScope":"` + scope + `"}`
	if state := readFleetState(t, h, key, wake, 200); state["coachConfirmedAt"] != float64(0) {
		t.Errorf("unmounted workspace: %v", state)
	}
	mountFixtureWorkspace(t, l, "alice")
	// Keep the same transport proof between two mounts regardless of poll speed.
	initial := time.UnixMilli(when).Add(-time.Second)
	remount := time.UnixMilli(when).Add(time.Second)
	if err := os.Chtimes(filepath.Join(l.CustomersDir, "alice", MountedMarkerFile), initial, initial); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		body string
		key  ed25519.PrivateKey
		code int
		want any
	}{
		{`{"requestId":"id","gatewayId":"gw"}`, key, 200, nil},
		{wake, nil, 401, nil},
		{`{"requestId":"id","gatewayId":"gw","wakeCoachSlug":"alice"}`, key, 200, float64(0)},
		{strings.Replace(wake, "alice", "bob", 1), key, 200, float64(0)},
	} {
		if state := readFleetState(t, h, c.key, c.body, c.code); state["coachConfirmedAt"] != c.want {
			t.Errorf("unexpected Coach receipt: %v", state)
		}
	}
	check := func(t *testing.T, want int64) {
		t.Helper()
		state := readFleetState(t, h, key, wake, 200)
		users, _ := state["customers"].([]any)
		if state["status"] != "ready" || len(users) != 1 || users[0] != "alice" || state["coachConfirmedAt"] != float64(want) {
			t.Errorf("want Coach receipt %d and intact ready heartbeat, got %v", want, state)
		}
	}
	kind = "cluster"
	check(t, 0)
	kind = "gce-vm"
	coach := map[string]any{"accountId": "alice-coach", "running": true, "connected": true, "lifecycle": "ready", "lastConnectedAt": when}
	project := map[string]any{"accountId": "alice-proj-demo", "running": true, "connected": true, "lifecycle": "ready", "lastConnectedAt": when + 100}
	accounts := map[string]any{"mattermost": []any{project, coach}}
	snapshot := map[string]any{"channelAccounts": accounts}
	// A reload of another connector makes an all-channels snapshot
	// partial. The workspace's own Mattermost account is ready.
	device, err := GenerateDeviceIdentity()
	if err != nil {
		t.Fatal(err)
	}
	client := CreateFleetControllerMutationGatedRPC(root, GatewayRPCOptions{
		URL: "ws://pipe.local:18789", Token: "fixture", Identity: &device,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			client, server := net.Pipe()
			go serveMockGatewayWS(server, 4, func(method string, params map[string]any) (bool, any, string) {
				if method != "channels.status" || params["channel"] != "mattermost" {
					return true, map[string]any{"partial": true}, ""
				}
				return true, snapshot, ""
			})
			return client, nil
		},
	})
	defer client.Close()
	l.RPC = client
	check(t, when)
	coach["lastConnectedAt"] = when - 60000
	coach["lastTransportActivityAt"] = when
	check(t, when)
	snapshot["partial"] = true
	check(t, 0)
	delete(snapshot, "partial")
	accounts["mattermost"] = []any{coach, map[string]any{"accountId": "alice-coach", "connected": false}}
	check(t, 0)
	accounts["mattermost"] = []any{project, coach}
	for field, value := range map[string]any{
		"running": false, "connected": false, "lifecycle": "starting",
		"lastConnectedAt": float64(when) + 0.5, "ingressUnavailable": true, "accountId": "bob-coach",
	} {
		t.Run(field, func(t *testing.T) {
			old := coach[field]
			coach[field] = value
			check(t, 0)
			coach[field] = old
		})
	}
	l.RPC = wakeStatusRPC{status: func(context.Context) (any, error) { return snapshot, context.DeadlineExceeded }}
	check(t, 0)

	for _, tc := range []struct {
		name                                       string
		waiterFirst, separateHandler, disconnected bool
		cancel                                     int
	}{
		{name: "leader-first"},
		{name: "waiter-first", waiterFirst: true},
		{name: "disconnected", disconnected: true},
		{name: "shared-lifecycle", separateHandler: true},
		{name: "cancel-leader", cancel: 1},
		{name: "cancel-waiter", cancel: 2},
	} {
		t.Run("overlap-"+tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				var calls atomic.Int32
				l.RPC = wakeStatusRPC{status: func(ctx context.Context) (any, error) {
					calls.Add(1)
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-release:
						return snapshot, nil
					}
				}}
				coach["connected"] = !tc.disconnected
				defer func() { coach["connected"] = true }()
				peer := h
				if tc.separateHandler {
					peer = NewHTTPHandler(opts)
				}
				type response struct {
					ready  chan struct{}
					rec    heldFleetResponse
					cancel context.CancelFunc
				}
				poll := func(handler http.Handler) response {
					ctx, cancel := context.WithCancel(t.Context())
					resp := response{make(chan struct{}), heldFleetResponse{httptest.NewRecorder(), make(chan struct{}), make(chan struct{})}, cancel}
					t.Cleanup(cancel)
					req := fleetStateRequest(key, wake).WithContext(ctx)
					go func() {
						handler.ServeHTTP(resp.rec, req)
						close(resp.ready)
					}()
					synctest.Wait()
					return resp
				}
				first, second := poll(h), poll(peer)
				// A signed Bob request would stop at Alice's mount check. Exercise
				// the shared probe itself while Alice's channel snapshot is pending.
				other := make(chan int64, 1)
				go func() { other <- l.wakeCoach.connectedAt(t.Context(), l.RPC, "bob", scope) }()
				synctest.Wait()
				if len(other) == 0 {
					t.Error("a different owner waited for Alice's probe")
				}
				if tc.cancel == 1 {
					first.cancel()
				}
				if tc.cancel == 2 {
					second.cancel()
				}
				synctest.Wait()
				for i, r := range []response{first, second} {
					select {
					case <-r.rec.writing:
						if tc.cancel != i+1 {
							t.Errorf("poll %d returned before the shared probe", i+1)
						}
					default:
						if tc.cancel == i+1 {
							t.Errorf("canceled poll %d still waiting", i+1)
						}
					}
				}
				close(release)
				if at := <-other; at != 0 {
					t.Errorf("a different owner inherited Alice's receipt %d", at)
				}
				verify := func(r response, canceled bool) {
					close(r.rec.deliver)
					<-r.ready
					want := when
					if canceled || tc.disconnected {
						want = 0
					}
					var s map[string]any
					if r.rec.Code != 200 || json.Unmarshal(r.rec.Body.Bytes(), &s) != nil || s["coachConfirmedAt"] != float64(want) {
						t.Errorf("want Coach receipt %d, got %s", want, r.rec.Body)
					}
				}
				if tc.waiterFirst {
					verify(second, tc.cancel == 2)
					verify(first, tc.cancel == 1)
				} else {
					verify(first, tc.cancel == 1)
					verify(second, tc.cancel == 2)
				}
				if calls.Load() != 1 {
					t.Errorf("made %d channel probes for overlapping Fleet polls", calls.Load())
				}
			})
		})
	}

	t.Run("assignment-changed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			release := make(chan struct{})
			var calls atomic.Int32
			l.RPC = wakeStatusRPC{status: func(context.Context) (any, error) {
				calls.Add(1)
				<-release
				return snapshot, nil
			}}
			request := func(body string) chan *httptest.ResponseRecorder {
				out := make(chan *httptest.ResponseRecorder, 1)
				req := fleetStateRequest(key, body)
				go func() {
					rec := httptest.NewRecorder()
					h.ServeHTTP(rec, req)
					out <- rec
				}()
				synctest.Wait()
				return out
			}
			first := request(wake)
			next := strings.Replace(wake, scope, strings.Repeat("b", 64), 1)
			second := request(next)
			close(release)
			synctest.Wait()
			for _, tc := range []struct {
				resp chan *httptest.ResponseRecorder
				want int64
			}{{first, when}, {second, 0}, {request(next), when}} {
				resp := <-tc.resp
				var state map[string]any
				if resp.Code != 200 || json.Unmarshal(resp.Body.Bytes(), &state) != nil || state["coachConfirmedAt"] != float64(tc.want) {
					t.Errorf("assignment changed: want confirmation %d, got %s", tc.want, resp.Body)
				}
			}
			if calls.Load() != 2 {
				t.Errorf("expected independent observations, got %d", calls.Load())
			}
		})
	})

	ordinary := `{"requestId":"id","gatewayId":"gw"}`
	before := readFleetState(t, h, key, ordinary, 200)["coachMount"]
	if before == nil || before == "" || before != readFleetState(t, h, key, ordinary, 200)["coachMount"] {
		t.Fatal("missing or unstable mount identity")
	}
	l.RPC = wakeStatusRPC{status: func(context.Context) (any, error) {
		if err := writeMigrationMarker(l.CustomersDir, "alice", MountedMarkerFile, remount); err != nil {
			t.Errorf("replace mounted marker: %v", err)
			return nil, err
		}
		return snapshot, nil
	}}
	check(t, 0)
	if after := readFleetState(t, h, key, ordinary, 200)["coachMount"]; after == before || after == "" || after == nil {
		t.Fatal("reused identity across remount")
	}
	l.RPC = wakeStatusRPC{status: func(context.Context) (any, error) { return snapshot, nil }}
	check(t, 0) // Same channel, but its last challenge predates the new mount.
	coach["lastTransportActivityAt"] = remount.UnixMilli()
	check(t, 0) // A proof in the marker's millisecond is ambiguous.
	fresh := remount.UnixMilli() + 1
	coach["lastTransportActivityAt"] = fresh
	check(t, fresh)

	// A stalled write may not acknowledge cancellation before the
	// heartbeat deadline. Another probe should never pile up behind it.
	unblock := make(chan struct{})
	defer close(unblock)
	l.RPC = wakeStatusRPC{status: func(ctx context.Context) (any, error) {
		select {
		case <-unblock:
		case <-time.After(4 * time.Second):
			t.Error("stalled channel probe held up fleet health")
		}
		return snapshot, nil
	}}
	check(t, 0)
	l.RPC = client
	check(t, 0)
}

// A parked VM can resume without dropping a socket. Neither elapsed time,
// a delivered message nor a pre-resume challenge confirms current ingress.
func TestWakeCoachSurvivingSocket(t *testing.T) {
	const boot int64 = 500_000
	var probes wakeCoachProbes
	row := map[string]any{"accountId": "alice-coach", "connected": true, "running": true, "lifecycle": "ready", "lastConnectedAt": boot - 100_000, "lastInboundAt": boot + 1}
	rpc := wakeStatusRPC{status: func(context.Context) (any, error) {
		return map[string]any{"channelAccounts": map[string]any{"mattermost": []any{row}}}, nil
	}}
	for _, tc := range []struct {
		proof any
		want  int64
	}{
		{nil, boot - 100_000}, {boot - 1, boot - 1}, {boot - 1, boot - 1},
		{float64(boot) + 0.5, boot - 100_000}, {"500001", boot - 100_000},
		{1 << 53, 0}, {boot, boot}, {boot + 30_000, boot + 30_000},
	} {
		row["lastTransportActivityAt"] = tc.proof
		if got := probes.connectedAt(t.Context(), rpc, "alice", "same"); got != tc.want {
			t.Errorf("login predates boot, transport=%v: got %d, want %d", tc.proof, got, tc.want)
		}
	}
	for k, bad := range map[string]any{"lastError": "disconnected", "lastConnectedAt": nil, "accountId": "other-coach", "running": false, "connected": false, "ingressUnavailable": true, "lifecycle": "starting"} {
		old := row[k]
		row[k] = bad
		if got := probes.connectedAt(t.Context(), rpc, "alice", "same"); got != 0 {
			t.Errorf("transport accepted despite %s=%v", k, bad)
		}
		row[k] = old
	}
}

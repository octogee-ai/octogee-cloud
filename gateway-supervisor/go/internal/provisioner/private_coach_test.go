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
	"testing"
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

func readFleetState(t *testing.T, h http.Handler, key ed25519.PrivateKey, raw string, status int) map[string]any {
	t.Helper()
	req := httptest.NewRequest("POST", "/fleet-state/gw", strings.NewReader(raw))
	if key != nil {
		req.Header.Set(SignatureHeader, SignFleetHTTPRequest(key, FleetHTTPRequest{Method: req.Method, Path: req.URL.Path, JobID: "id", RawBody: raw}, time.Now().UnixMilli()))
	}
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

func TestFleetStateWakeCoach(t *testing.T) {
	pub, key := testEd25519Pair(t)
	root := t.TempDir()
	when := time.Now().UnixMilli()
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
	h := NewHTTPHandler(ServerOptions{GatewayID: "gw", PublicKey: pub, OpenClawDir: root, LookupEnv: lookup, Lifecycle: l, Runtime: rt})
	const wake = `{"requestId":"id","gatewayId":"gw","wakeCoachSlug":"alice"}`
	if state := readFleetState(t, h, key, wake, 200); state["coachConnectedAt"] != float64(0) {
		t.Errorf("unmounted workspace: %v", state)
	}
	mountFixtureWorkspace(t, l, "alice")
	for _, c := range []struct {
		body string
		key  ed25519.PrivateKey
		code int
		want any
	}{
		{`{"requestId":"id","gatewayId":"gw"}`, key, 200, nil},
		{wake, nil, 401, nil},
		{`{"requestId":"id","gatewayId":"gw","wakeCoachSlug":"bob"}`, key, 200, float64(0)},
	} {
		if state := readFleetState(t, h, c.key, c.body, c.code); state["coachConnectedAt"] != c.want {
			t.Errorf("unexpected Coach receipt: %v", state)
		}
	}
	check := func(t *testing.T, want int64) {
		t.Helper()
		state := readFleetState(t, h, key, wake, 200)
		users, _ := state["customers"].([]any)
		if state["status"] != "ready" || len(users) != 1 || users[0] != "alice" || state["coachConnectedAt"] != float64(want) {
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

package provisioner

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha1"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/giteabroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/surgeopenclaw"
)

func testEd25519Pair(t *testing.T) (string, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spki, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: spki}))
	return pubPEM, priv
}

func TestEd25519SignatureVerificationAndWindow(t *testing.T) {
	pubPEM, priv := testEd25519Pair(t)
	nowMs := int64(1_700_000_000_000)
	req := FleetHTTPRequest{
		Method:  "POST",
		Path:    "/fleet-state/gw-1",
		JobID:   "req-123",
		RawBody: `{"requestId":"req-123","gatewayId":"gw-1"}`,
	}
	sig := SignFleetHTTPRequest(priv, req, nowMs)
	if !VerifyFleetHTTPRequest(pubPEM, req, sig, nowMs) {
		t.Fatalf("expected valid signature to verify")
	}

	b64Wrapped := base64.StdEncoding.EncodeToString([]byte(pubPEM))
	if !VerifyFleetHTTPRequest(b64Wrapped, req, sig, nowMs+30_000) {
		t.Fatalf("expected base64-wrapped PEM key to verify within 60s window")
	}
	if VerifyFleetHTTPRequest(pubPEM, req, sig, nowMs+61_000) {
		t.Fatalf("expected expired signature outside 60s window to fail")
	}
	tampered := req
	tampered.RawBody = `{"requestId":"req-123","gatewayId":"gw-2"}`
	if VerifyFleetHTTPRequest(pubPEM, tampered, sig, nowMs) {
		t.Fatalf("expected tampered body to fail verification")
	}
}

func readServerWSFrame(br *bufio.Reader) (byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return 0, nil, err
	}
	opcode := hdr[0] & 0x0f
	masked := (hdr[1] & 0x80) != 0
	length := uint64(hdr[1] & 0x7f)
	if length == 126 {
		var ext [2]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(br, mask[:]); err != nil {
			return 0, nil, err
		}
	}
	payload := make([]byte, int(length))
	if _, err := io.ReadFull(br, payload); err != nil {
		return 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i&3]
		}
	}
	return opcode, payload, nil
}

func writeServerWSFrame(w io.Writer, opcode byte, payload []byte) error {
	var hdr [4]byte
	hdr[0] = 0x80 | opcode
	hdrLen := 2
	if len(payload) < 126 {
		hdr[1] = byte(len(payload))
	} else {
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(len(payload)))
		hdrLen = 4
	}
	if _, err := w.Write(hdr[:hdrLen]); err != nil {
		return err
	}
	if len(payload) > 0 {
		if _, err := w.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

func serveMockGatewayWS(conn net.Conn, protocol int, onReq func(method string, params map[string]any) (bool, any, string), inspect ...func(http.Header)) {
	defer func() { _ = conn.Close() }()
	br := bufio.NewReader(conn)
	httpReq, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	for _, check := range inspect {
		check(httpReq.Header)
	}
	wsKey := httpReq.Header.Get("Sec-WebSocket-Key")
	h := sha1.Sum([]byte(wsKey + wsRFC6455GUID))
	accept := base64.StdEncoding.EncodeToString(h[:])
	_, _ = fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)

	challenge, _ := json.Marshal(map[string]any{
		"type":    "event",
		"event":   "connect.challenge",
		"payload": map[string]any{"nonce": "nonce-abc-123"},
	})
	_ = writeServerWSFrame(conn, 0x1, challenge)

	var writeMu sync.Mutex
	for {
		opcode, payload, err := readServerWSFrame(br)
		if err != nil || opcode == 0x8 {
			return
		}
		var frame wsWireFrame
		if json.Unmarshal(payload, &frame) != nil || frame.Type != "req" {
			continue
		}
		var ok bool
		var resPayload any
		var errMsg string
		if frame.Method == "connect" {
			pm, _ := frame.Params.(map[string]any)
			ok = pm["minProtocol"] == float64(4) && pm["maxProtocol"] == float64(4)
			errMsg = "protocol mismatch"
			resPayload = map[string]any{"type": "hello-ok", "protocol": protocol}
		} else {
			pm, _ := frame.Params.(map[string]any)
			ok, resPayload, errMsg = onReq(frame.Method, pm)
		}
		resp := map[string]any{"type": "res", "id": frame.ID, "ok": ok}
		if ok {
			resp["payload"] = resPayload
		} else {
			resp["error"] = map[string]any{"code": "UNAVAILABLE", "message": errMsg}
		}
		raw, _ := json.Marshal(resp)
		writeMu.Lock()
		_ = writeServerWSFrame(conn, 0x1, raw)
		writeMu.Unlock()
	}
}

func TestGatewayRPCRefusesWrongProtocol(t *testing.T) {
	id, err := LoadOrCreateDeviceIdentity(filepath.Join(t.TempDir(), "device.json"))
	if err != nil {
		t.Fatal(err)
	}
	rpc := NewGatewayRPCClient(GatewayRPCOptions{
		URL: "ws://pipe.local:18789", Identity: &id,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			client, server := net.Pipe()
			go serveMockGatewayWS(server, 3, func(string, map[string]any) (bool, any, string) {
				return true, map[string]any{"config": map[string]any{}, "hash": "h1"}, ""
			})
			return client, nil
		},
	})
	defer func() { _ = rpc.Close() }()
	if _, err = rpc.ConfigGet(t.Context()); err == nil || !strings.Contains(err.Error(), "unexpected gateway protocol") {
		t.Fatalf("expected incompatible server hello, got %v", err)
	}
}

func TestIsolatedPrelaunchRPC(t *testing.T) {
	root := t.TempDir()
	env := map[string]string{
		"GATEWAY_CLASS": "isolated", "GATEWAY_ID": "gw", "OPENCLAW_DIR": root,
		"OPENCLAW_CONTROL_IDENTITY": "per-user", "API_PUBLIC_URL": "http://localhost:3001/",
		"OPENCLAW_CONTROL_ORIGIN": "https://ignored.invalid",
	}
	_, err := identity.WriteUserClaim(root, identity.UserClaimRecord{SchemaVersion: 1, GatewayID: "gw", BuilderSlug: "alice", OwnerUID: "u1", ClaimedAt: 1700000000000})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"workspace-identity-boot", "workspace-identity-ready"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("this-boot"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	headers := make(chan http.Header, 1)
	opts := GatewayRPCOptions{LookupEnv: func(k string) string { return env[k] }, AllowLegacyGatewayTokenFallback: true,
		DialContext: func(_ context.Context, _, address string) (net.Conn, error) {
			if address != "127.0.0.1:18789" {
				t.Fatal("RPC destination changed")
			}
			c, s := net.Pipe()
			go serveMockGatewayWS(s, 4, func(method string, p map[string]any) (bool, any, string) {
				return method == "octogee.brokerProfiles.materialize", map[string]any{"ok": true}, "unexpected RPC"
			}, func(h http.Header) { headers <- h })
			return c, nil
		}}
	address := func() (string, error) { return "192.0.2.10", nil }
	rpc := newGatewayRPCClient(opts, address)
	defer rpc.Close()
	if err := rpc.BrokerProfilesMaterialize(t.Context(), []string{"octogee-alice-coach"}); err != nil {
		t.Fatal(err)
	}
	h := <-headers
	if h.Get("Origin") != "http://localhost:3001" || h.Get("X-Forwarded-Proto") != "https" || h.Get("X-Forwarded-For") != "192.0.2.10" || h.Get(OpenClawProxyUserHeader) != OpenClawProvisionerServiceIdentity || h.Get(OpenClawProxyAttestationHeader) != OpenClawProxyAttestationValue {
		t.Fatal("isolated startup RPC headers disagree with the configured public origin and service identity")
	}
	opts.DialContext = func(context.Context, string, string) (net.Conn, error) {
		t.Fatal("dialed without valid public origin or current boot identity")
		return nil, io.ErrClosedPipe
	}
	for _, raw := range []string{"", "localhost:3001", "ws://localhost", "http://:3001", "https://user@example.invalid", "https://example.invalid/path", "https://example.invalid/?query", "https://example.invalid/#frag", "https://example.invalid:99999"} {
		env["API_PUBLIC_URL"] = raw
		c := NewGatewayRPCClient(opts)
		err := c.BrokerProfilesMaterialize(t.Context(), []string{"octogee-alice-coach"})
		c.Close()
		if err == nil || !strings.Contains(err.Error(), "API_PUBLIC_URL") {
			t.Fatal("missing rejection of invalid public origin")
		}
	}
	env["API_PUBLIC_URL"] = "https://API.example.invalid:443"
	if got, err := provisionerProxyHeaders(opts.LookupEnv, address); err != nil || got["origin"] != "https://api.example.invalid" {
		t.Fatal("HTTPS origin not canonicalized")
	}
	noAddress := newGatewayRPCClient(opts, func() (string, error) { return "", io.ErrClosedPipe })
	defer noAddress.Close()
	if err := noAddress.BrokerProfilesMaterialize(t.Context(), []string{"octogee-alice-coach"}); err == nil {
		t.Fatal("accepted missing pod address")
	}
	if err := os.WriteFile(filepath.Join(root, "workspace-identity-ready"), []byte("prior-boot"), 0600); err != nil {
		t.Fatal(err)
	}
	c := newGatewayRPCClient(opts, address)
	defer c.Close()
	if err := c.BrokerProfilesMaterialize(t.Context(), []string{"octogee-alice-coach"}); err == nil {
		t.Fatal("accepted prior boot")
	}
}

func TestBrokerProfilesWithNetPipe(t *testing.T) {
	for _, mode := range []string{"ready", "unacknowledged", "unrostered"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			id, err := LoadOrCreateDeviceIdentity(filepath.Join(root, "device.json"))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "openclaw.json"), []byte(`{"agents":{"entries":{"octogee-alice-coach":{},"octogee-alice-proj-app-coach":{},"octogee-unmatched-route":{},"octogee-bob-coach":{}}}}`), 0600); err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			var calls []string
			rpc := NewGatewayRPCClient(GatewayRPCOptions{URL: "ws://pipe.local:18789", Identity: &id,
				DialContext: func(context.Context, string, string) (net.Conn, error) {
					c, s := net.Pipe()
					go serveMockGatewayWS(s, 4, func(method string, p map[string]any) (bool, any, string) {
						if method == "secrets.reload" {
							return true, map[string]any{"ok": true}, ""
						}
						if method == "config.get" {
							return true, map[string]any{"config": map[string]any{}, "hash": "fixture"}, ""
						}
						ids, ok := p["agentIds"].([]any)
						if method != "octogee.brokerProfiles.materialize" || len(p) != 1 || !ok {
							t.Error("unexpected broker profile wire format")
						}
						mu.Lock()
						calls = append(calls, fmt.Sprint(ids))
						mu.Unlock()
						if mode == "unacknowledged" {
							return true, map[string]any{"ok": "true"}, ""
						}
						if mode == "unrostered" && len(ids) > 0 && ids[len(ids)-1] == "octogee-alice-proj-app-coach" {
							return false, nil, "fixture refusal detail"
						}
						return true, map[string]any{"ok": true}, ""
					})
					return c, nil
				},
			})
			defer rpc.Close()
			lookup := func(key string) string {
				if key == "PLATFORM_OPENAI_BASE_URL" {
					return "https://example.invalid"
				}
				return ""
			}
			sweep := NewBrokerProfileSweeper(root, WrapSystemConfigMutationGatedRPC(rpc, root), lookup, func(context.Context) ([]string, error) { return []string{"alice"}, nil }, nil, func(msg string) {
				if strings.Contains(msg, "fixture refusal detail") {
					t.Error("leaked remote refusal")
				}
			})
			state := sweep.SweepOnce(t.Context())
			mu.Lock()
			defer mu.Unlock()
			if len(calls) == 0 || calls[0] != "[octogee-alice-coach octogee-alice-proj-app-coach]" {
				t.Fatalf("expected one request for the two assigned IDs, got %v", calls)
			}
			if mode == "ready" {
				if !state.Settled || len(calls) != 1 {
					t.Fatal("valid response failed to settle profiles")
				}
			} else if state.Settled || len(calls) != 3 || mode == "unacknowledged" && len(state.Deferred) != 2 || mode == "unrostered" && (len(state.Deferred) != 1 || state.Deferred[0] != "octogee-alice-proj-app-coach") {
				t.Fatal("batch fallback failed to preserve per-agent refusal")
			}
		})
	}
}

func TestGatewayRPCWithNetPipeAndAutomation(t *testing.T) {
	tmp := t.TempDir()
	idPath := filepath.Join(tmp, "device.json")
	id, err := LoadOrCreateDeviceIdentity(idPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(id.DeviceID) != 64 {
		t.Fatalf("unexpected device ID length: %s", id.DeviceID)
	}

	var calls []string
	var mu sync.Mutex
	rpc := NewGatewayRPCClient(GatewayRPCOptions{
		URL:      "ws://pipe.local:18789",
		Token:    "tok-secret",
		Identity: &id,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			c1, c2 := net.Pipe()
			go serveMockGatewayWS(c2, 4, func(method string, params map[string]any) (bool, any, string) {
				mu.Lock()
				calls = append(calls, method)
				mu.Unlock()
				switch method {
				case "config.get":
					return true, map[string]any{
						"config":             map[string]any{"agents": map[string]any{"entries": map[string]any{}}},
						"hash":               "h1",
						"configRevisionHash": "rev1",
						"appliedConfigHash":  "rev1",
					}, ""
				case "channels.status":
					return true, map[string]any{
						"channelAccounts": map[string]any{
							"mattermost": map[string]any{
								"alice-coach": map[string]any{"running": true, "connected": true},
							},
						},
					}, ""
				case "cron.add":
					return true, map[string]any{"created": true, "job": map[string]any{"id": "job-99"}}, ""
				case "cron.scratch.set":
					return true, map[string]any{"ok": true}, ""
				default:
					return true, map[string]any{"ok": true}, ""
				}
			})
			return c1, nil
		},
	})
	defer func() { _ = rpc.Close() }()

	gated := WrapSystemConfigMutationGatedRPC(rpc, tmp)
	cfg, err := gated.ConfigGet(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Hash != "h1" {
		t.Fatalf("unexpected hash: %s", cfg.Hash)
	}
	if _, err := gated.ConfigPatch(context.Background(), map[string]any{"test": true}, "h1", nil); err != nil {
		t.Fatal(err)
	}
	st1, err := gated.ChannelsStatus(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !mattermostAccountHealthy(st1, "alice-coach") {
		t.Fatalf("expected alice-coach channel healthy")
	}
	if gen := gated.ChannelsStatusConnectionGeneration(); gen != 1 {
		t.Fatalf("expected generation 1, got %d", gen)
	}
	job, err := ProvisionDefaultAgentAutomation(context.Background(), gated, "alice", "abcdefghijklmnopqrstuvwxyz")
	if err != nil {
		t.Fatal(err)
	}
	if job.ID != "job-99" {
		t.Fatalf("unexpected job ID: %s", job.ID)
	}
}

func TestUsageEventTailerTailsNewLinesOnly(t *testing.T) {
	tmp := t.TempDir()
	sessDir := filepath.Join(tmp, "agents", "octogee-alice-coach", "sessions")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(sessDir, "sess1.jsonl")
	histLine := `{"type":"message","message":{"role":"assistant","model":"m1","usage":{"input":1,"output":2,"cacheRead":0,"cacheWrite":0,"totalTokens":3,"cost":{"total":0.01,"input":0.005,"output":0.005,"cacheRead":0,"cacheWrite":0}}}}` + "\n"
	if err := os.WriteFile(logFile, []byte(histLine), 0o644); err != nil {
		t.Fatal(err)
	}

	var events []UsageEvent
	tailer := NewUsageEventTailer(UsageEventTailerOptions{
		AgentPrefix: "octogee-",
		AgentsDir:   filepath.Join(tmp, "agents"),
		Submit: func(ctx context.Context, ev UsageEvent) error {
			events = append(events, ev)
			return nil
		},
	})
	tailer.PollOnce(context.Background())
	if len(events) != 0 {
		t.Fatalf("expected initial poll to skip historical lines, got %d", len(events))
	}

	newLine := `{"type":"message","message":{"role":"assistant","model":"claude-4","usage":{"input":10,"output":20,"cacheRead":5,"cacheWrite":1,"totalTokens":36,"cost":{"total":0.25,"input":0.10,"output":0.15,"cacheRead":0,"cacheWrite":0}}}}` + "\n"
	f, err := os.OpenFile(logFile, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(newLine)
	_ = f.Close()

	tailer.PollOnce(context.Background())
	if len(events) != 1 {
		t.Fatalf("expected 1 new usage event, got %d", len(events))
	}
	if events[0].AgentID != "octogee-alice-coach" || events[0].Usage.Model != "claude-4" || events[0].Usage.TotalTokens != 36 {
		t.Fatalf("unexpected event: %+v", events[0])
	}
}

func TestDashboardObserveAndSnapshotFingerprint(t *testing.T) {
	tmp := t.TempDir()
	now := time.Now().UTC().Truncate(time.Millisecond)
	obs, err := ObserveDashboardControl(tmp, "gw-1", now.UnixMilli())
	if err != nil || obs.DashboardControlState != "missing" {
		t.Fatalf("expected missing dashboard state, got %+v err=%v", obs, err)
	}
	capDoc := map[string]any{
		"protocol":   "openclaw-dashboard-bridge",
		"version":    1,
		"revisionId": "gw-1",
		"instanceId": "inst-12345678",
		"observedAt": now.Format("2006-01-02T15:04:05.000Z"),
	}
	raw, _ := json.Marshal(capDoc)
	if err := os.WriteFile(filepath.Join(tmp, "dashboard_bridge.capability.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	obs2, err := ObserveDashboardControl(tmp, "gw-1", now.UnixMilli()+1000)
	if err != nil || obs2.DashboardControlState != "ready" {
		t.Fatalf("expected ready dashboard state, got %+v err=%v", obs2, err)
	}

	expired, err := ObserveDashboardControl(tmp, "gw-1", now.UnixMilli()+15001)
	if err != nil || expired.DashboardControlState != "stale" {
		t.Fatalf("expired capability accepted: %+v err=%v", expired, err)
	}

	snap1 := &BrokerUserSnapshot{
		UID:                "u1",
		Slug:               "alice",
		ContextTemplateKey: "default",
		PlanInputs:         map[string]any{"plan": "free"},
		Channels:           []ChannelBinding{{Scope: "workspace", Kind: "general", ChannelID: "ch1"}},
		CoachToken:         "tok1",
		FreeTierModelRef:   "openai/gpt-5",
	}
	fp1 := SnapshotConfigFingerprint(snap1)
	if len(fp1) != 16 {
		t.Fatalf("expected 16 hex char fingerprint, got %q", fp1)
	}
	snap2 := *snap1
	snap2.FreeTierModelRef = "anthropic/claude"
	if fp2 := SnapshotConfigFingerprint(&snap2); fp1 == fp2 {
		t.Fatalf("expected fingerprint to change when FreeTierModelRef changes")
	}
	snap3 := *snap1
	snap3.ResolvedPolicy = map[string]any{"modelAccess": "house_only"}
	if SnapshotConfigFingerprint(&snap3) == fp1 {
		t.Fatal("a changed plan policy left the fingerprint unchanged")
	}
	desired, err := DesiredUsers([]*BrokerUserSnapshot{snap1}, []fleetbroker.AssignmentRosterEntry{{UID: "u1", State: "serving", Epoch: 1}}, nil)
	if err != nil || desired["alice"].Lane != "create" || !desired["alice"].EnsureAllowed {
		t.Fatalf("unexpected desired users result: %+v err=%v", desired, err)
	}
}

func TestConfigPatchCompositionAndReplacePaths(t *testing.T) {
	current := map[string]any{
		"agents": map[string]any{
			"entries": map[string]any{
				"octogee-alice-coach": map[string]any{
					"model": map[string]any{"primary": "p1", "fallbacks": []any{"f1"}},
				},
			},
		},
		"channels": map[string]any{
			"mattermost": map[string]any{
				"accounts": map[string]any{
					"alice-coach":    map[string]any{"allowFrom": []any{"mm1"}},
					"alice-proj-old": map[string]any{"allowFrom": []any{"mm1"}},
				},
			},
		},
	}
	paths := UserConfigAgentRosterReplacePaths(current, "alice", []string{SafeDefaultAgentID})
	joined := strings.Join(paths, ",")
	if !strings.Contains(joined, "bindings") || !strings.Contains(joined, "agents.entries.octogee-alice-coach.model.fallbacks") || !strings.Contains(joined, "channels.mattermost.accounts.alice-coach.allowFrom") {
		t.Fatalf("unexpected replacePaths: %v", paths)
	}
	nulls := StaleProjectAgentAccountNulls(current, "alice", []string{"alice-coach"})
	if _, ok := nulls["alice-proj-old"]; !ok || nulls["alice-proj-old"] != nil {
		t.Fatalf("expected stale project account nullification, got %+v", nulls)
	}
	stalePending := make(map[string]string)
	if s1 := SelectStableContentStale([]string{"alice"}, map[string]string{"alice": "fp2"}, map[string]string{"alice": "fp1"}, stalePending); len(s1) != 0 {
		t.Fatalf("expected 1st stale observation to wait for confirmation")
	}
	if s2 := SelectStableContentStale([]string{"alice"}, map[string]string{"alice": "fp2"}, map[string]string{"alice": "fp1"}, stalePending); len(s2) != 1 || s2[0] != "alice" {
		t.Fatalf("expected 2nd stale observation to return alice, got %v", s2)
	}
}

func TestHTTPHandlersAndTransferArchiveStreaming(t *testing.T) {
	pubPEM, priv := testEd25519Pair(t)
	tmp := t.TempDir()
	gwID := "isolated-alice"
	slug := "alice"
	podUID := "pod-123"
	lookup := func(k string) string {
		switch k {
		case "POD_UID":
			return podUID
		case "GATEWAY_CLASS":
			return "isolated"
		case "OPENCLAW_GATEWAY_TOKEN":
			return "gw-tok-1"
		default:
			return ""
		}
	}
	custDir := filepath.Join(tmp, "customers", slug)
	if err := os.MkdirAll(filepath.Join(custDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(custDir, "notes.txt"), []byte("hello archive"), 0o644); err != nil {
		t.Fatal(err)
	}
	rt := NewRuntimeTracker()
	rt.SetStatus("ready")
	lifecycle := NewLifecycleService(gwID, "isolated", tmp, true, slug, nil, nil, rt, lookup, nil)
	rGate := surgeopenclaw.NewReadinessGate(tmp, podUID)
	pGate := surgeopenclaw.NewGate(tmp, nil)
	if _, err := pGate.Ensure(podUID, false); err != nil {
		t.Fatal(err)
	}
	migHTTP := NewMigrationHTTPState(gwID, pubPEM, tmp, lifecycle, nil, rt, rGate, pGate, nil, nil, nil, lookup, nil)
	h := NewHTTPHandler(ServerOptions{
		GatewayID:          gwID,
		Version:            "v1",
		OpenClawVersion:    "2026.7",
		OpenClawDir:        tmp,
		PublicKey:          pubPEM,
		InternalServiceKey: "gw-tok-1",
		LookupEnv:          lookup,
		Runtime:            rt,
		Lifecycle:          lifecycle,
		Migration:          migHTTP,
		ProbeHealthz:       func(context.Context) bool { return true },
		BrokerSettledFn:    func() bool { return true },
	})

	healthReq := httptest.NewRequest(http.MethodGet, "/health", nil)
	healthRec := httptest.NewRecorder()
	h.ServeHTTP(healthRec, healthReq)
	if healthRec.Code != http.StatusOK || strings.Contains(healthRec.Body.String(), "alice") {
		t.Fatalf("unexpected /health response code=%d body=%s", healthRec.Code, healthRec.Body.String())
	}

	fsBody := fmt.Sprintf(`{"requestId":"r1","gatewayId":%q}`, gwID)
	fsReq := httptest.NewRequest(http.MethodPost, "/fleet-state/"+gwID, strings.NewReader(fsBody))
	fsReq.RequestURI = "/fleet-state/" + gwID
	fsReq.Header.Set(SignatureHeader, SignFleetHTTPRequest(priv, FleetHTTPRequest{Method: http.MethodPost, Path: "/fleet-state/" + gwID, JobID: "r1", RawBody: fsBody}, time.Now().UnixMilli()))
	fsRec := httptest.NewRecorder()
	h.ServeHTTP(fsRec, fsReq)
	if fsRec.Code != http.StatusOK || !strings.Contains(fsRec.Body.String(), gwID) {
		t.Fatalf("expected 200 fleet-state, got %d: %s", fsRec.Code, fsRec.Body.String())
	}

	badDocReq := httptest.NewRequest(http.MethodPost, "/agent-import/doctor", strings.NewReader(`{"candidate":{"token":"leaked"}}`))
	badDocReq.Header.Set("Authorization", "Bearer gw-tok-1")
	badDocRec := httptest.NewRecorder()
	h.ServeHTTP(badDocRec, badDocReq)
	if badDocRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 rejecting secret in candidate, got %d", badDocRec.Code)
	}

	expBody := fmt.Sprintf(`{"migrationId":"mig-1","slug":%q,"mode":"pre"}`, slug)
	expReq := httptest.NewRequest(http.MethodPost, "/migrate/export", strings.NewReader(expBody))
	expReq.RequestURI = "/migrate/export"
	expReq.Header.Set(SignatureHeader, SignFleetHTTPRequest(priv, FleetHTTPRequest{
		Method:  http.MethodPost,
		Path:    "/migrate/export",
		JobID:   GatewayScopedJobID("mig-1", gwID),
		RawBody: expBody,
	}, time.Now().UnixMilli()))
	expRec := httptest.NewRecorder()
	h.ServeHTTP(expRec, expReq)
	if expRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /migrate/export, got %d: %s", expRec.Code, expRec.Body.String())
	}
	shaHdr := expRec.Header().Get("X-Octogee-Archive-SHA256")
	if len(shaHdr) != 64 {
		t.Fatalf("expected archive SHA256 header, got %q", shaHdr)
	}

	destDir := t.TempDir()
	destMig := NewMigrationHTTPState(gwID, pubPEM, destDir, lifecycle, nil, rt, rGate, pGate, nil, nil, nil, lookup, nil)
	destH := NewHTTPHandler(ServerOptions{GatewayID: gwID, OpenClawDir: destDir, PublicKey: pubPEM, Runtime: rt, Lifecycle: lifecycle, Migration: destMig, LookupEnv: lookup})
	impReq := httptest.NewRequest(http.MethodPost, "/migrate/import", bytes.NewReader(expRec.Body.Bytes()))
	impReq.RequestURI = "/migrate/import"
	impReq.Header.Set("X-Migration-Id", "mig-1")
	impReq.Header.Set("X-Migration-Slug", slug)
	impReq.Header.Set("X-Octogee-Archive-SHA256", shaHdr)
	impReq.Header.Set(SignatureHeader, SignFleetHTTPRequest(priv, FleetHTTPRequest{
		Method:  http.MethodPost,
		Path:    "/migrate/import",
		JobID:   GatewayScopedJobID("mig-1", gwID),
		RawBody: slug,
	}, time.Now().UnixMilli()))
	impRec := httptest.NewRecorder()
	destH.ServeHTTP(impRec, impReq)
	if impRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /migrate/import, got %d: %s", impRec.Code, impRec.Body.String())
	}
	restoredBytes, err := os.ReadFile(filepath.Join(destDir, "customers", slug, "notes.txt"))
	if err != nil || string(restoredBytes) != "hello archive" {
		t.Fatalf("unexpected restored file: content=%q err=%v", string(restoredBytes), err)
	}

	handoffBody := fmt.Sprintf(`{"migrationId":"mig-1","targetPodUid":%q}`, podUID)
	handoffReq := httptest.NewRequest(http.MethodPost, "/complete-surge-handoff/"+gwID, strings.NewReader(handoffBody))
	handoffReq.RequestURI = "/complete-surge-handoff/" + gwID
	handoffReq.Header.Set(SignatureHeader, SignFleetHTTPRequest(priv, FleetHTTPRequest{
		Method:  http.MethodPost,
		Path:    "/complete-surge-handoff/" + gwID,
		JobID:   GatewayScopedJobID("mig-1", gwID),
		RawBody: handoffBody,
	}, time.Now().UnixMilli()))
	handoffRec := httptest.NewRecorder()
	h.ServeHTTP(handoffRec, handoffReq)
	if handoffRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /complete-surge-handoff, got %d: %s", handoffRec.Code, handoffRec.Body.String())
	}
	if rel, _ := rGate.Released(); !rel {
		t.Fatalf("expected ReadinessGate to be released after handoff")
	}
}

func TestProjectAgentBindingIdentity(t *testing.T) {
	mm, token := "user", "fixture"
	project := []BrokerProjectAgent{{ProjectID: "app", MMUserID: &mm, Token: &token, Enabled: true}}
	entries := BuildProjectAgentEntries("alice", "/customer", "/agents", project, "model", false, func(string) string { return "" })
	bindings := BuildUserBindings("alice", []ChannelBinding{{Scope: "project", ProjectID: "app", ChannelID: "channel"}}, project)
	if len(entries) != 1 || entries[0]["id"] != "octogee-alice-proj-app-coach" || len(bindings) != 3 {
		t.Fatal(entries, bindings)
	}
	for _, binding := range bindings[1:] {
		if binding["agentId"] != entries[0]["id"] || asMap(binding["match"])["accountId"] != "alice-proj-app" {
			t.Fatal(binding)
		}
	}
}

func TestSharedImportEvictionWindow(t *testing.T) {
	l := LifecycleService{CustomersDir: t.TempDir()}
	now := time.Now()
	// A slow transfer may legitimately still be waiting for cutover after
	// 50 minutes. An abandoned pin must eventually stop protecting the home.
	for slug, age := range map[string]time.Duration{"current": 50 * time.Minute, "expired": 55 * time.Minute} {
		if err := WriteMigratingInPin(l.CustomersDir, slug, now.Add(-age).UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	if got := l.GetEvictObservedSlugs(); len(got) != 1 || got[0] != "expired" {
		t.Fatalf("eviction candidates = %v, want only expired", got)
	}
}

func mountFixtureWorkspace(t *testing.T, l *LifecycleService, slug string) {
	t.Helper()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(os.MkdirAll(filepath.Join(l.CustomersDir, slug), 0700))
	check(WriteMountedMarker(l.CustomersDir, slug))
	meta := l.metadataPath(slug, "")
	check(os.MkdirAll(meta, 0700))
	wantURL, err := giteabroker.GiteaHTTPRemoteURL(l.LookupEnv, giteabroker.WorkspaceGiteaOrg(slug), giteabroker.WorkspaceRepo)
	check(err)
	check(os.WriteFile(filepath.Join(l.CustomersDir, slug, ".git"), []byte("gitdir: "+meta+"\n"), 0600))
	check(os.WriteFile(meta+".octogee-trusted-v3", []byte("octogee-customer-git-v3\ngitea:"+giteabroker.WorkspaceRepo+"\n"), 0600))
	check(os.WriteFile(filepath.Join(meta, "config"), []byte("[remote \"origin\"]\n\turl = "+wantURL+"\n"), 0600))
	l.Runtime.MarkMounted(slug)
}

func TestReconcileOnceClearsServingAndExpiredMigratingInPins(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	check(err)
	now := time.Now()
	fixture := filepath.Join(root, "fixture")
	check(os.WriteFile(fixture, []byte("fixture"), 0600))
	usersPayload := `{"users":[
		{"uid":"u-expired-served","slug":"expired-served","gatewayId":"gw","status":"complete","persona":null,"planInputs":{},"contextTemplateKey":"fixture"},
		{"uid":"u-expired-dormant","slug":"expired-dormant","gatewayId":"gw","status":"complete","persona":null,"planInputs":{},"contextTemplateKey":"fixture","runtimeMutationFenced":true},
		{"uid":"u-serving-active","slug":"serving-active","gatewayId":"gw","status":"complete","persona":null,"planInputs":{},"contextTemplateKey":"fixture"},
		{"uid":"u-dormant","slug":"dormant","gatewayId":"gw","status":"complete","persona":null,"planInputs":{},"contextTemplateKey":"fixture"},
		{"uid":"u-restore-pending","slug":"restore-pending","gatewayId":"gw","status":"complete","persona":null,"planInputs":{},"contextTemplateKey":"fixture"},
		{"uid":"u-inflight","slug":"inflight","gatewayId":"gw","status":"complete","persona":null,"planInputs":{},"contextTemplateKey":"fixture"}
	]}`
	rosterPayload := `{"assignments":[
		{"uid":"u-expired-served","epoch":1,"state":"serving"},
		{"uid":"u-expired-dormant","epoch":6,"state":"serving","restorePending":true},
		{"uid":"u-serving-active","epoch":2,"state":"serving"},
		{"uid":"u-dormant","epoch":3,"state":"serving"},
		{"uid":"u-restore-pending","epoch":4,"state":"serving","restorePending":true},
		{"uid":"u-inflight","epoch":5,"state":"serving"}
	]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/fleet/assigned-users":
			fmt.Fprint(w, usersPayload)
		case "/internal/fleet/assignment-roster":
			fmt.Fprint(w, rosterPayload)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	env := func(key string) string {
		return map[string]string{
			"OPENCLAW_DIR":                          root,
			"GATEWAY_ID":                            "gw",
			"GATEWAY_CLASS":                         "shared",
			"GITEA_URL":                             "https://gitea.example.invalid",
			"OCTOGEE_API_URL":                       srv.URL,
			"FLEET_BROKER_URL":                      srv.URL,
			"OCTOGEE_API_SA_TOKEN_PATH":             fixture,
			"OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": fixture,
		}[key]
	}
	mountedWithPin := []struct {
		slug         string
		mounted      bool
		coachEnabled bool
		age          time.Duration
		wantPin      bool
	}{
		{"expired-served", true, true, 95 * time.Minute, false},
		{"expired-dormant", false, false, 95 * time.Minute, false},
		{"serving-active", true, true, 5 * time.Minute, false},
		{"dormant", true, false, 5 * time.Minute, true},
		{"restore-pending", true, true, 5 * time.Minute, true},
		{"inflight", true, true, 5 * time.Minute, true},
		{"active-unmounted", false, false, 5 * time.Minute, true},
	}
	agentList := make([]any, 0, len(mountedWithPin))
	accounts := map[string]any{}
	bindings := make([]any, 0, len(mountedWithPin))
	for _, tc := range mountedWithPin {
		if !tc.mounted {
			continue
		}
		coachID := "octogee-" + tc.slug + "-coach"
		acctID := tc.slug + "-coach"
		agentList = append(agentList, map[string]any{"id": coachID})
		accounts[acctID] = map[string]any{"enabled": tc.coachEnabled}
		bindings = append(bindings, map[string]any{"agentId": coachID, "match": map[string]any{"channel": "mattermost", "accountId": acctID}})
	}
	cfg := map[string]any{
		"agents":   map[string]any{"list": agentList},
		"bindings": bindings,
		"channels": map[string]any{"mattermost": map[string]any{"accounts": accounts}},
	}
	cfgRaw, err := json.Marshal(cfg)
	check(err)
	rpc := &deliveryRPC{root: root, cfg: cfg}
	rt := NewRuntimeTracker()
	l := NewLifecycleService("gw", "shared", root, false, "", NewProvisionerBroker("gw", "gw", env, srv.Client()), rpc, rt, env, func(string) {})
	check(os.WriteFile(l.OpenClawConfig, cfgRaw, 0600))
	rt.BeginSlugProvisioning("inflight")
	defer rt.FinishSlugProvisioning("inflight")

	for _, tc := range mountedWithPin {
		check(WriteMigratingInPin(l.CustomersDir, tc.slug, now.Add(-tc.age).UnixMilli()))
		if tc.mounted {
			mountFixtureWorkspace(t, l, tc.slug)
		}
	}
	check(l.ReconcileOnce(t.Context()))

	for _, tc := range mountedWithPin {
		_, err := os.Lstat(filepath.Join(l.CustomersDir, tc.slug, MigratingInPinFile))
		exists := err == nil
		if exists != tc.wantPin {
			t.Errorf("%s: pin exists=%t want=%t (err=%v)", tc.slug, exists, tc.wantPin, err)
		}
	}
}

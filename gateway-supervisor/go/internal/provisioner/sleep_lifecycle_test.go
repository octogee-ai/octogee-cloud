package provisioner

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/giteabroker"
)

type sleepLifecycleFakeRPC struct {
	GatewayRPCClient

	mu                 sync.Mutex
	activeSessions     []GatewaySessionSummary
	terminals          []GatewayTerminalSummary
	mmSuspendRes       MattermostSuspendResult
	mmSuspendErr       error
	mmResumeRes        MattermostResumeResult
	mmResumeErr        error
	mmResumeParams     []MattermostResumeParams
	dbSuspendRes       DatabaseSuspendResult
	dbSuspendErr       error
	dbSuspendCheckWals []bool
	dbResumeRes        DatabaseResumeResult
	dbResumeErr        error
	cronReconcileRes   CronReconcileResult
	cronReconcileErr   error
	cronCalls          [][2]int64
	callOrder          []string
	coachDisconnected  bool
}

func (r *sleepLifecycleFakeRPC) record(name string) {
	r.mu.Lock()
	r.callOrder = append(r.callOrder, name)
	r.mu.Unlock()
}

func (r *sleepLifecycleFakeRPC) ActiveSessions(_ context.Context, _ string) ([]GatewaySessionSummary, error) {
	r.record("sessions.list")
	return r.activeSessions, nil
}

func (r *sleepLifecycleFakeRPC) TerminalList(_ context.Context) ([]GatewayTerminalSummary, error) {
	r.record("terminal.list")
	return r.terminals, nil
}

func (r *sleepLifecycleFakeRPC) ChannelsMattermostSuspend(_ context.Context) (MattermostSuspendResult, error) {
	r.record("channels.mattermost.suspend")
	if r.mmSuspendErr != nil {
		return MattermostSuspendResult{}, r.mmSuspendErr
	}
	return r.mmSuspendRes, nil
}

func (r *sleepLifecycleFakeRPC) ChannelsMattermostResume(_ context.Context, params MattermostResumeParams) (MattermostResumeResult, error) {
	r.record("channels.mattermost.resume")
	r.mu.Lock()
	r.mmResumeParams = append(r.mmResumeParams, params)
	r.mu.Unlock()
	if r.mmResumeErr != nil {
		return MattermostResumeResult{}, r.mmResumeErr
	}
	return r.mmResumeRes, nil
}

func (r *sleepLifecycleFakeRPC) DatabaseSuspend(_ context.Context, checkpointWal bool) (DatabaseSuspendResult, error) {
	r.record("database.suspend")
	r.mu.Lock()
	r.dbSuspendCheckWals = append(r.dbSuspendCheckWals, checkpointWal)
	r.mu.Unlock()
	if r.dbSuspendErr != nil {
		return DatabaseSuspendResult{}, r.dbSuspendErr
	}
	return r.dbSuspendRes, nil
}

func (r *sleepLifecycleFakeRPC) DatabaseResume(_ context.Context) (DatabaseResumeResult, error) {
	r.record("database.resume")
	if r.dbResumeErr != nil {
		return DatabaseResumeResult{}, r.dbResumeErr
	}
	return r.dbResumeRes, nil
}

func (r *sleepLifecycleFakeRPC) CronReconcileAfterSleep(_ context.Context, sleptAtMs, wokeAtMs int64) (CronReconcileResult, error) {
	r.record("cron.reconcileAfterSleep")
	r.mu.Lock()
	r.cronCalls = append(r.cronCalls, [2]int64{sleptAtMs, wokeAtMs})
	r.mu.Unlock()
	if r.cronReconcileErr != nil {
		return CronReconcileResult{}, r.cronReconcileErr
	}
	return r.cronReconcileRes, nil
}

func makeFleetKeyPair(t *testing.T) (ed25519.PrivateKey, string) {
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
	return priv, pubPEM
}

func makeJWTWithExp(expUnix int64) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`))
	body, _ := json.Marshal(map[string]any{"exp": expUnix})
	pl := base64.RawURLEncoding.EncodeToString(body)
	return hdr + "." + pl + ".sig"
}

func signedLifecycleRequest(t *testing.T, priv ed25519.PrivateKey, path, jobID string, payload any) *http.Request {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	sig := SignFleetHTTPRequest(priv, FleetHTTPRequest{
		Method:  http.MethodPost,
		Path:    path,
		JobID:   jobID,
		RawBody: string(raw),
	}, time.Now().UnixMilli())
	req.Header.Set(SignatureHeader, sig)
	return req
}

func (r *sleepLifecycleFakeRPC) MattermostStatus(_ context.Context) (any, error) {
	r.record("channels.status")
	return map[string]any{"channelAccounts": map[string]any{"mattermost": []any{map[string]any{
		"accountId": "alice-coach", "running": true, "connected": !r.coachDisconnected, "lifecycle": "ready", "lastConnectedAt": time.Now().UnixMilli(),
	}}}}, nil
}

// Exercise suspension through the real operator client, including schema and lease ownership.
func (r *sleepLifecycleFakeRPC) attachSuspension(t *testing.T, prepare, status string) {
	t.Helper()
	id, err := LoadOrCreateDeviceIdentity(filepath.Join(t.TempDir(), "device.json"))
	if err != nil {
		t.Fatal(err)
	}
	r.GatewayRPCClient = NewGatewayRPCClient(GatewayRPCOptions{
		URL: "ws://pipe.local:18789", Identity: &id,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			client, server := net.Pipe()
			go serveMockGatewayWS(server, 4, func(method string, params map[string]any) (bool, any, string) {
				r.record(method)
				switch method {
				case "gateway.suspend.prepare":
					if params["requestId"] == "" || params["requestId"] == nil || params["drain"] == true || params["terminalPolicy"] == "terminate" {
						return false, nil, "sleep must preserve work"
					}
					if prepare == "busy" {
						return true, map[string]any{"status": "busy", "reason": "active-work"}, ""
					}
					return true, map[string]any{"status": prepare, "suspensionId": "lease-74", "expiresAtMs": time.Now().Add(2 * time.Minute).UnixMilli()}, ""
				case "gateway.suspend.status":
					return params["suspensionId"] == "lease-74", map[string]any{"status": status, "expiresAtMs": time.Now().Add(2 * time.Minute).UnixMilli()}, "foreign lease"
				case "gateway.suspend.resume":
					return params["suspensionId"] == "lease-74", map[string]any{"status": "running", "ok": true, "resumed": true}, "foreign lease"
				}
				return false, nil, "unexpected call"
			})
			return client, nil
		},
	})
	t.Cleanup(func() { _ = r.GatewayRPCClient.Close() })
}

func TestPrepareSleepRejectsBusyAndExternalChannelsUnlessForced(t *testing.T) {
	priv, pubPEM := makeFleetKeyPair(t)
	dir := t.TempDir()

	healthChecks := 0
	edgeSummary := map[string]any{
		"activeWebSockets":        2,
		"activeControlUISessions": 1,
		"activeDesktopStreams":    0,
		"activeVoiceSessions":     1,
		"activeExecStreams":       0,
		"activeHttpRequests":      0,
		"lastActivityAtMs":        time.Now().UnixMilli(),
		"busy":                    true,
		"busyReasons":             []string{"edge_ws", "voice_session"},
	}

	edgeClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			if req.URL.Path == "/internal/activity-summary" {
				_ = json.NewEncoder(rec).Encode(edgeSummary)
				return rec.Result(), nil
			}
			if req.URL.Path == PostWakePath || req.URL.Path == "/health" {
				_ = json.NewEncoder(rec).Encode(map[string]bool{"ok": true})
				return rec.Result(), nil
			}
			rec.WriteHeader(http.StatusNotFound)
			return rec.Result(), nil
		}),
	}

	rpc := &sleepLifecycleFakeRPC{
		mmResumeRes:    MattermostResumeResult{Resumed: true, ChannelsChecked: 1},
		activeSessions: []GatewaySessionSummary{{Key: "agent:octogee-alice-coach:main", HasActiveRun: true}},
		terminals:      []GatewayTerminalSummary{{SessionID: "term-1", Status: "running"}},
		mmSuspendRes: MattermostSuspendResult{
			Suspended:             true,
			SuspendedAtMs:         1798216000000,
			LastSeenPostByChannel: map[string]string{"ch_abc123": "post_9876"},
		},
		dbSuspendRes: DatabaseSuspendResult{
			Suspended:            true,
			WalCheckpointed:      true,
			AdvisoryLockReleased: true,
		},
	}

	env := map[string]string{
		"GATEWAY_ID":                "gw-starter-1",
		"GATEWAY_CLASS":             "isolated",
		"POD_UID":                   "pod-uid-1",
		"GATEWAY_EDGE_INTERNAL_URL": "http://127.0.0.1:3001",
	}
	lookup := func(k string) string { return env[k] }
	rt := NewRuntimeTracker()
	rt.SetStatus("ready")
	lifecycle := NewLifecycleService("gw-starter-1", "isolated", dir, true, "alice", nil, rpc, rt, lookup, nil)

	// Seed a cached Gitea token so we can verify prepare-sleep flushes it.
	lifecycle.Gitea.SeedHTTPToken("alice", &giteabroker.HTTPToken{
		Username:            "alice",
		Token:               "secret-gitea-token",
		AuthorizationHeader: "Bearer secret-gitea-token",
		RemoteBaseURL:       "http://gitea:3000",
		ExpiresAt:           float64(time.Now().Add(time.Hour).UnixMilli()),
	})

	handler := NewHTTPHandler(ServerOptions{
		GatewayID:          "gw-starter-1",
		OpenClawDir:        dir,
		PublicKey:          pubPEM,
		InternalServiceKey: "internal-key-123",
		LookupEnv:          lookup,
		Runtime:            rt,
		Lifecycle:          lifecycle,
		SleepLifecycle: &SleepLifecycleOptions{
			HTTPClient: edgeClient,
		},
		ProbeHealthz: func(context.Context) bool {
			healthChecks++
			return true
		},
	})

	// 1. Unauthenticated request is rejected with 401.
	unauthReq := httptest.NewRequest(http.MethodPost, "/internal/lifecycle/prepare-sleep", bytes.NewReader([]byte(`{"epoch":42,"gatewayId":"gw-starter-1"}`)))
	unauthRec := httptest.NewRecorder()
	handler.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth, got %d", unauthRec.Code)
	}

	// 2. Busy request (force: false) returns 409 Conflict with structured active reasons.
	busyReq := signedLifecycleRequest(t, priv, "/internal/lifecycle/prepare-sleep", PrepareSleepJobID(42, "gw-starter-1"), map[string]any{
		"epoch":       42,
		"gatewayId":   "gw-starter-1",
		"idleSinceMs": 1798215900000,
		"force":       false,
	})
	busyRec := httptest.NewRecorder()
	handler.ServeHTTP(busyRec, busyReq)
	if busyRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 busy, got %d: %s", busyRec.Code, busyRec.Body.String())
	}
	var busyBody struct {
		Ready  bool     `json:"ready"`
		Reason string   `json:"reason"`
		Active []string `json:"active"`
		Detail string   `json:"detail"`
	}
	if err := json.Unmarshal(busyRec.Body.Bytes(), &busyBody); err != nil {
		t.Fatal(err)
	}
	if busyBody.Ready || busyBody.Reason != "busy" || busyBody.Detail == "" {
		t.Fatalf("unexpected 409 body: %+v", busyBody)
	}
	for _, want := range []string{"edge_ws", "voice_session", "llm_turn", "terminal_pty"} {
		if !slices.Contains(busyBody.Active, want) {
			t.Fatalf("expected active to contain %q, got %v", want, busyBody.Active)
		}
	}

	// 3. Clear edge/session/terminal activity, but report active external channel -> 409 external_channel_active.
	edgeSummary["activeWebSockets"] = 0
	edgeSummary["activeControlUISessions"] = 0
	edgeSummary["activeVoiceSessions"] = 0
	edgeSummary["busy"] = false
	edgeSummary["busyReasons"] = []string{}
	rpc.activeSessions = nil
	rpc.terminals = nil
	rpc.mmSuspendRes.ActiveExternalChannels = []string{"slack"}

	extReq := signedLifecycleRequest(t, priv, "/internal/lifecycle/prepare-sleep", PrepareSleepJobID(42, "gw-starter-1"), map[string]any{
		"epoch":     42,
		"gatewayId": "gw-starter-1",
		"force":     false,
	})
	extRec := httptest.NewRecorder()
	handler.ServeHTTP(extRec, extReq)
	if extRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for external channel active, got %d: %s", extRec.Code, extRec.Body.String())
	}
	var extBody struct {
		Ready  bool     `json:"ready"`
		Reason string   `json:"reason"`
		Active []string `json:"active"`
	}
	if err := json.Unmarshal(extRec.Body.Bytes(), &extBody); err != nil {
		t.Fatal(err)
	}
	if extBody.Ready || !slices.Contains(extBody.Active, "external_channel_active") {
		t.Fatalf("expected external_channel_active, got %+v", extBody)
	}

	// A reaper escalation can bypass an idle edge socket, never a live Coach.
	rpc.activeSessions = []GatewaySessionSummary{{Key: "agent:octogee-alice-coach:main", HasActiveRun: true}}
	rpc.mmSuspendRes.ActiveExternalChannels = nil
	rpc.callOrder = nil
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, signedLifecycleRequest(t, priv, PrepareSleepPath, PrepareSleepJobID(42, "gw-starter-1"), PrepareSleepRequest{Epoch: 42, GatewayID: "gw-starter-1", Force: true}))
	if rec.Code != http.StatusConflict || slices.Contains(rpc.callOrder, "channels.mattermost.suspend") {
		t.Fatalf("force interrupted a Coach: %d %v", rec.Code, rpc.callOrder)
	}
	rpc.activeSessions = nil

	// 4. Clean idle prepare-sleep succeeds with 200 OK, checkpoints WAL, and flushes cached tokens.
	rpc.mmResumeParams = nil
	rpc.callOrder = nil

	rpc.attachSuspension(t, "ready", "ready")
	okReq := signedLifecycleRequest(t, priv, "/internal/lifecycle/prepare-sleep", PrepareSleepJobID(42, "gw-starter-1"), map[string]any{
		"epoch":       42,
		"gatewayId":   "gw-starter-1",
		"idleSinceMs": 1798215900000,
		"force":       false,
	})
	okRec := httptest.NewRecorder()
	handler.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected 200 prepare-sleep, got %d: %s", okRec.Code, okRec.Body.String())
	}
	var okBody struct {
		Ready                 bool              `json:"ready"`
		Epoch                 int64             `json:"epoch"`
		LastSeenPostByChannel map[string]string `json:"lastSeenPostByChannel"`
		NextScheduledWakeAt   *int64            `json:"nextScheduledWakeAt"`
		WalCheckpointed       bool              `json:"walCheckpointed"`
		DatabaseSuspended     bool              `json:"databaseSuspended"`
		MattermostSuspended   bool              `json:"mattermostSuspended"`
	}
	if err := json.Unmarshal(okRec.Body.Bytes(), &okBody); err != nil {
		t.Fatal(err)
	}
	if !okBody.Ready || okBody.Epoch != 42 || okBody.LastSeenPostByChannel["ch_abc123"] != "post_9876" ||
		!okBody.WalCheckpointed || !okBody.DatabaseSuspended || !okBody.MattermostSuspended {
		t.Fatalf("unexpected 200 prepare-sleep body: %+v", okBody)
	}
	if len(rpc.dbSuspendCheckWals) == 0 || !rpc.dbSuspendCheckWals[len(rpc.dbSuspendCheckWals)-1] {
		t.Fatalf("expected database.suspend with checkpointWal=true")
	}
	if tok := lifecycle.Gitea.CachedHTTPToken("alice"); tok != nil {
		t.Fatalf("expected cached Gitea HTTP token to be flushed before sleep")
	}

	// A lost prepare reply can be recovered without parking a second time.
	retry := httptest.NewRecorder()
	handler.ServeHTTP(retry, signedLifecycleRequest(t, priv, PrepareSleepPath, PrepareSleepJobID(42, "gw-starter-1"), PrepareSleepRequest{Epoch: 42, GatewayID: "gw-starter-1"}))
	if retry.Code != http.StatusOK || retry.Body.String() != okRec.Body.String() {
		t.Fatalf("duplicate prepare: %d %s", retry.Code, retry.Body)
	}

	// Wake before requesting another sleep, using the same runtime.
	rpc.dbResumeRes = DatabaseResumeResult{Resumed: true}
	rpc.cronReconcileRes = CronReconcileResult{Reconciled: true}
	wakeRec := httptest.NewRecorder()
	handler.ServeHTTP(wakeRec, signedLifecycleRequest(t, priv, PostWakePath, PostWakeJobID(42, "gw-starter-1"), PostWakeRequest{Epoch: 42, GatewayID: "gw-starter-1", SleptAtMs: 1798216000000}))
	if wakeRec.Code != 200 {
		t.Fatalf("wake failed: %d %s", wakeRec.Code, wakeRec.Body)
	}
	want := []string{"channels.mattermost.suspend", "sessions.list", "database.suspend", "gateway.suspend.prepare", "gateway.suspend.status", "gateway.suspend.status", "gateway.suspend.resume", "database.resume", "channels.mattermost.resume", "channels.status", "cron.reconcileAfterSleep"}
	if idx := slices.Index(rpc.callOrder, "channels.mattermost.suspend"); idx < 0 || !slices.Equal(rpc.callOrder[idx:], want) {
		t.Fatalf("invalid admission sequence: %v", rpc.callOrder)
	}

	duplicate := httptest.NewRecorder()
	handler.ServeHTTP(duplicate, signedLifecycleRequest(t, priv, PostWakePath, PostWakeJobID(42, "gw-starter-1"), PostWakeRequest{Epoch: 42, GatewayID: "gw-starter-1", SleptAtMs: 1798216000000}))
	if duplicate.Code != http.StatusOK || len(rpc.cronCalls) != 1 || len(rpc.mmResumeParams) != 1 {
		t.Fatalf("duplicate wake repeated scheduled work: %d %v", duplicate.Code, rpc.callOrder)
	}

	if healthChecks != 2 {
		t.Fatalf("expected a fresh readiness check for both wake requests, got %d", healthChecks)
	}

	// 5. Force can bypass an idle socket and external channels.
	edgeSummary["busy"] = true
	edgeSummary["activeWebSockets"] = 3
	edgeSummary["busyReasons"] = []string{"edge_ws"}
	rpc.mmSuspendRes.ActiveExternalChannels = []string{"discord"}
	forceReq := signedLifecycleRequest(t, priv, "/internal/lifecycle/prepare-sleep", PrepareSleepJobID(43, "gw-starter-1"), map[string]any{
		"epoch":     43,
		"gatewayId": "gw-starter-1",
		"force":     true,
	})
	forceRec := httptest.NewRecorder()
	handler.ServeHTTP(forceRec, forceReq)
	if forceRec.Code != http.StatusOK {
		t.Fatalf("expected 200 with force=true, got %d: %s", forceRec.Code, forceRec.Body.String())
	}
	rpc.callOrder = nil
	stale := httptest.NewRecorder()
	handler.ServeHTTP(stale, signedLifecycleRequest(t, priv, PostWakePath, PostWakeJobID(42, "gw-starter-1"), PostWakeRequest{Epoch: 42, GatewayID: "gw-starter-1", SleptAtMs: 1798216000000}))
	if stale.Code != http.StatusConflict || len(rpc.callOrder) != 0 {
		t.Fatalf("stale wake reached new suspension: %d %v", stale.Code, rpc.callOrder)
	}
}

func TestPostWakeRebindsPodUIDPreventsSurgeReady500AndResumesRuntime(t *testing.T) {
	priv, pubPEM := makeFleetKeyPair(t)
	tmpDir := t.TempDir()
	openclawDir := filepath.Join(tmpDir, "openclaw")
	if err := os.MkdirAll(openclawDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Downward API Pod UID file starts as old pod UID.
	podUIDFile := filepath.Join(tmpDir, "pod-uid")
	if err := os.WriteFile(podUIDFile, []byte("old-pod-uid-0001\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Projected SA token on disk (fresh JWT).
	saTokenFile := filepath.Join(tmpDir, "api-sa-token")
	if err := os.WriteFile(saTokenFile, []byte(makeJWTWithExp(time.Now().Add(time.Hour).Unix())), 0o600); err != nil {
		t.Fatal(err)
	}

	// Seed ProcessGate and ReadinessGate bound to old-pod-uid-0001.
	env := map[string]string{
		"GATEWAY_ID":                "gw-starter-1",
		"GATEWAY_CLASS":             "isolated",
		"POD_UID":                   "old-pod-uid-0001", // stays frozen like a restored Pod Snapshot env var!
		"OCTOGEE_POD_UID_FILE":      podUIDFile,
		"OCTOGEE_API_SA_TOKEN_PATH": saTokenFile,
		"GATEWAY_EDGE_INTERNAL_URL": "http://127.0.0.1:3001",
	}
	lookup := func(k string) string { return env[k] }

	var edgePostWakeCalls int
	var edgeHealthCalls int
	edgeClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch req.URL.Path {
			case "/internal/lifecycle/post-wake":
				edgePostWakeCalls++
				_ = json.NewEncoder(rec).Encode(map[string]any{
					"ok":                       true,
					"cachesFlushed":            true,
					"tokensReloaded":           true,
					"reloadedTokenCount":       2,
					"dashboardBridgeRefreshed": true,
				})
			case "/health":
				edgeHealthCalls++
				_ = json.NewEncoder(rec).Encode(map[string]any{"status": "ok"})
			default:
				rec.WriteHeader(http.StatusNotFound)
			}
			return rec.Result(), nil
		}),
	}

	rpc := &sleepLifecycleFakeRPC{
		dbResumeRes: DatabaseResumeResult{
			Resumed:              true,
			AdvisoryLockAcquired: true,
		},
		mmResumeRes: MattermostResumeResult{
			Resumed:         true,
			ReconnectedMs:   35,
			ChannelsChecked: 3,
			ReplayedEvents:  2,
		},
		cronReconcileRes: CronReconcileResult{
			Reconciled:      true,
			DueJobsEnqueued: 1,
		},
	}

	rt := NewRuntimeTracker()
	rt.SetStatus("ready")
	lifecycle := NewLifecycleService("gw-starter-1", "isolated", openclawDir, true, "alice", nil, rpc, rt, lookup, nil)
	if _, err := lifecycle.ProcessGate.Ensure("old-pod-uid-0001", true); err != nil {
		t.Fatal(err)
	}
	if _, err := lifecycle.ProcessGate.MarkRunning("old-pod-uid-0001", ""); err != nil {
		t.Fatal(err)
	}
	if err := lifecycle.ReadinessGate.Release("old-pod-uid-0001"); err != nil {
		t.Fatal(err)
	}

	var openclawHealthProbes int
	handler := NewHTTPHandler(ServerOptions{
		GatewayID:          "gw-starter-1",
		OpenClawDir:        openclawDir,
		PublicKey:          pubPEM,
		InternalServiceKey: "internal-key-456",
		LookupEnv:          lookup,
		Runtime:            rt,
		Lifecycle:          lifecycle,
		ProbeHealthz: func(context.Context) bool {
			openclawHealthProbes++
			return true
		},
		SleepLifecycle: &SleepLifecycleOptions{
			HTTPClient: edgeClient,
		},
	})

	// Simulate GKE Pod Snapshot restore onto a new Pod UID: Downward API file updates while POD_UID env stays frozen.
	const newPodUID = "9f2b1c4d-0000-4000-8000-000000000001"
	if err := os.WriteFile(podUIDFile, []byte(newPodUID+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Before post-wake, /surge-ready would mismatch the old ProcessGate PodUID.
	preSurge := httptest.NewRecorder()
	handler.ServeHTTP(preSurge, httptest.NewRequest(http.MethodGet, "/surge-ready", nil))
	if preSurge.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 before post-wake rebind, got %d", preSurge.Code)
	}

	// Invoke POST /internal/lifecycle/post-wake.
	wakeReq := signedLifecycleRequest(t, priv, "/internal/lifecycle/post-wake", PostWakeJobID(43, "gw-starter-1"), map[string]any{
		"epoch":                 43,
		"gatewayId":             "gw-starter-1",
		"wakeMode":              "snapshot",
		"sleptAtMs":             1798216000000,
		"wokeAtMs":              1798216900000,
		"lastSeenPostByChannel": map[string]string{"ch_abc123": "post_9876"},
	})
	wakeRec := httptest.NewRecorder()
	handler.ServeHTTP(wakeRec, wakeReq)
	if wakeRec.Code != http.StatusOK {
		t.Fatalf("expected 200 post-wake, got %d: %s", wakeRec.Code, wakeRec.Body.String())
	}

	var wakeBody struct {
		Ready                    bool   `json:"ready"`
		Epoch                    int64  `json:"epoch"`
		PodUID                   string `json:"podUid"`
		TokensRefreshed          bool   `json:"tokensRefreshed"`
		DatabaseResumed          bool   `json:"databaseResumed"`
		MattermostResumed        bool   `json:"mattermostResumed"`
		ReplayedPosts            int    `json:"replayedPosts"`
		CronReconciled           bool   `json:"cronReconciled"`
		DashboardBridgeRefreshed bool   `json:"dashboardBridgeRefreshed"`
	}
	if err := json.Unmarshal(wakeRec.Body.Bytes(), &wakeBody); err != nil {
		t.Fatal(err)
	}
	if !wakeBody.Ready || wakeBody.Epoch != 43 || wakeBody.PodUID != newPodUID ||
		!wakeBody.TokensRefreshed || !wakeBody.DatabaseResumed || !wakeBody.MattermostResumed ||
		wakeBody.ReplayedPosts != 2 || !wakeBody.CronReconciled || !wakeBody.DashboardBridgeRefreshed {
		t.Fatalf("unexpected post-wake response: %+v", wakeBody)
	}

	if edgePostWakeCalls != 1 || edgeHealthCalls < 1 || openclawHealthProbes < 1 {
		t.Fatalf("expected edge post-wake, edge health, and openclaw healthz probes to run: edgeWake=%d edgeHealth=%d ocHealth=%d",
			edgePostWakeCalls, edgeHealthCalls, openclawHealthProbes)
	}
	if len(rpc.mmResumeParams) != 1 || rpc.mmResumeParams[0].SinceMs != 1798216000000 ||
		!rpc.mmResumeParams[0].ImmediateReconnect || rpc.mmResumeParams[0].LastSeenPostByChannel["ch_abc123"] != "post_9876" {
		t.Fatalf("unexpected mattermost resume params: %+v", rpc.mmResumeParams)
	}
	if len(rpc.cronCalls) != 1 || rpc.cronCalls[0] != [2]int64{1798216000000, 1798216900000} {
		t.Fatalf("unexpected cron reconcile calls: %+v", rpc.cronCalls)
	}

	// After post-wake, /surge-ready MUST return 200 OK (never 500)!
	postSurge := httptest.NewRecorder()
	handler.ServeHTTP(postSurge, httptest.NewRequest(http.MethodGet, "/surge-ready", nil))
	if postSurge.Code != http.StatusOK {
		t.Fatalf("expected 200 from /surge-ready after post-wake rebind, got %d: %s", postSurge.Code, postSurge.Body.String())
	}

	// /health also reports the new Pod UID from the Downward API file.
	healthRec := httptest.NewRecorder()
	handler.ServeHTTP(healthRec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if healthRec.Code != http.StatusOK {
		t.Fatalf("expected 200 from /health, got %d", healthRec.Code)
	}
	var healthBody struct {
		PodUID string `json:"podUid"`
	}
	if err := json.Unmarshal(healthRec.Body.Bytes(), &healthBody); err != nil {
		t.Fatal(err)
	}
	if healthBody.PodUID != newPodUID {
		t.Fatalf("expected /health podUid=%q, got %q", newPodUID, healthBody.PodUID)
	}
}

func TestSleepLifecycleFailureModesFailClosed(t *testing.T) {
	tmpDir := t.TempDir()
	saTokenFile := filepath.Join(tmpDir, "expired-sa-token")
	if err := os.WriteFile(saTokenFile, []byte(makeJWTWithExp(time.Now().Add(-time.Hour).Unix())), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"GATEWAY_ID":                "gw-fail-1",
		"GATEWAY_CLASS":             "isolated",
		"POD_UID":                   "pod-fail-1",
		"OCTOGEE_API_SA_TOKEN_PATH": saTokenFile,
		"GATEWAY_EDGE_INTERNAL_URL": "http://127.0.0.1:3001",
	}
	lookup := func(k string) string { return env[k] }
	edgeClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch req.URL.Path {
			case "/internal/activity-summary":
				_ = json.NewEncoder(rec).Encode(map[string]any{"busy": false, "busyReasons": []string{}})
			case "/internal/lifecycle/post-wake":
				_ = json.NewEncoder(rec).Encode(map[string]any{"ok": true, "cachesFlushed": true, "tokensReloaded": true, "dashboardBridgeRefreshed": false})
			case "/health":
				_ = json.NewEncoder(rec).Encode(map[string]any{"status": "ok"})
			default:
				rec.WriteHeader(http.StatusNotFound)
			}
			return rec.Result(), nil
		}),
	}
	rpc := &sleepLifecycleFakeRPC{
		mmSuspendRes:     MattermostSuspendResult{Suspended: true, SuspendedAtMs: 1000, LastSeenPostByChannel: map[string]string{"c1": "p1"}},
		mmResumeRes:      MattermostResumeResult{Resumed: true, ChannelsChecked: 1},
		dbSuspendRes:     DatabaseSuspendResult{Suspended: false},
		dbResumeRes:      DatabaseResumeResult{Resumed: true},
		cronReconcileRes: CronReconcileResult{Reconciled: true},
	}
	internalKey := t.Name()
	ocHealthy := false
	handler := NewHTTPHandler(ServerOptions{
		GatewayID:          "gw-fail-1",
		OpenClawDir:        tmpDir,
		Lifecycle:          NewLifecycleService("gw-fail-1", "isolated", tmpDir, true, "alice", nil, rpc, NewRuntimeTracker(), lookup, nil),
		InternalServiceKey: internalKey,
		LookupEnv:          lookup,
		ProbeHealthz:       func(context.Context) bool { return ocHealthy },
		SleepLifecycle: &SleepLifecycleOptions{
			RPC:        rpc,
			HTTPClient: edgeClient,
		},
	})

	// 1. database.suspend failure returns 503 and rolls back Mattermost suspend.
	prepReq := httptest.NewRequest(http.MethodPost, PrepareSleepPath, bytes.NewReader([]byte(`{"epoch":1,"gatewayId":"gw-fail-1"}`)))
	prepReq.Header.Set(InternalServiceKeyHeader, internalKey)
	prepRec := httptest.NewRecorder()
	handler.ServeHTTP(prepRec, prepReq)
	if prepRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when database.suspend returns suspended=false, got %d", prepRec.Code)
	}
	if len(rpc.mmResumeParams) != 1 || !rpc.mmResumeParams[0].ImmediateReconnect {
		t.Fatalf("expected rollback channels.mattermost.resume on database.suspend failure, got %+v", rpc.mmResumeParams)
	}

	for _, tc := range []struct {
		prepare, status string
		rollback        []string
	}{
		{"busy", "", []string{"gateway.suspend.prepare", "database.resume", "channels.mattermost.resume"}},
		{"ready", "draining", []string{"gateway.suspend.prepare", "gateway.suspend.status", "gateway.suspend.resume", "database.resume", "channels.mattermost.resume"}},
	} {
		t.Run(tc.prepare+tc.status, func(t *testing.T) {
			rpc.attachSuspension(t, tc.prepare, tc.status)
			rpc.dbSuspendRes = DatabaseSuspendResult{Suspended: true, WalCheckpointed: true}
			rpc.callOrder = nil
			req := httptest.NewRequest(http.MethodPost, PrepareSleepPath, bytes.NewBufferString(`{"epoch":1,"gatewayId":"gw-fail-1"}`))
			req.Header.Set(InternalServiceKeyHeader, internalKey)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			idx := slices.Index(rpc.callOrder, "gateway.suspend.prepare")
			if rec.Code != 409 || idx < 0 || !slices.Equal(rpc.callOrder[idx:], tc.rollback) {
				t.Fatalf("admitted active work or failed to unwind: %d %v", rec.Code, rpc.callOrder)
			}
		})
	}

	// 2. Expired SA token on disk fails closed on post-wake with 503.
	wakeReq := httptest.NewRequest(http.MethodPost, PostWakePath, bytes.NewReader([]byte(`{"epoch":2,"gatewayId":"gw-fail-1","sleptAtMs":1000,"wokeAtMs":2000}`)))
	wakeReq.Header.Set(InternalServiceKeyHeader, internalKey)
	wakeRec := httptest.NewRecorder()
	handler.ServeHTTP(wakeRec, wakeReq)
	if wakeRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 with expired SA token on disk, got %d: %s", wakeRec.Code, wakeRec.Body.String())
	}

	// 3. Refresh SA token on disk, but OpenClaw :18789 healthz is down -> 503.
	if err := os.WriteFile(saTokenFile, []byte(makeJWTWithExp(time.Now().Add(time.Hour).Unix())), 0o600); err != nil {
		t.Fatal(err)
	}
	wakeReq2 := httptest.NewRequest(http.MethodPost, PostWakePath, bytes.NewReader([]byte(`{"epoch":2,"gatewayId":"gw-fail-1","sleptAtMs":1000,"wokeAtMs":2000}`)))
	wakeReq2.Header.Set(InternalServiceKeyHeader, internalKey)
	wakeRec2 := httptest.NewRecorder()
	handler.ServeHTTP(wakeRec2, wakeReq2)
	if wakeRec2.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when OpenClaw healthz is down, got %d: %s", wakeRec2.Code, wakeRec2.Body.String())
	}

	// 4. When OpenClaw healthz is healthy, post-wake succeeds via X-Internal-Service-Key.
	ocHealthy = true
	checkDenied := func(path, body string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
		req.Header.Set(InternalServiceKeyHeader, internalKey)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code < 400 {
			t.Errorf("unexpected readiness: %s", rec.Body)
		}
	}
	// A distinct sleep window must resume Mattermost again.
	rpc.mmResumeRes.ChannelsChecked = 0
	checkDenied(PostWakePath, `{"epoch":3,"gatewayId":"gw-fail-1","sleptAtMs":3000,"wokeAtMs":4000}`)
	rpc.mmResumeRes.ChannelsChecked = 1
	rpc.coachDisconnected = true
	checkDenied(PostWakePath, `{"epoch":3,"gatewayId":"gw-fail-1","sleptAtMs":3000,"wokeAtMs":4000}`)
	rpc.coachDisconnected = false
	env["GATEWAY_CLASS"] = "shared"
	rpc.callOrder = nil
	checkDenied(PrepareSleepPath, `{"epoch":4,"gatewayId":"gw-fail-1","force":true}`)
	checkDenied(PostWakePath, `{"epoch":4,"gatewayId":"gw-fail-1","sleptAtMs":1000}`)
	if len(rpc.callOrder) > 0 {
		t.Errorf("shared gateway hit global RPCs: %v", rpc.callOrder)
	}
	env["GATEWAY_CLASS"] = "isolated"
	wakeReq3 := httptest.NewRequest(http.MethodPost, PostWakePath, bytes.NewReader([]byte(`{"epoch":3,"gatewayId":"gw-fail-1","sleptAtMs":3000,"wokeAtMs":4000}`)))
	wakeReq3.Header.Set(InternalServiceKeyHeader, internalKey)
	wakeRec3 := httptest.NewRecorder()
	handler.ServeHTTP(wakeRec3, wakeReq3)
	if wakeRec3.Code != http.StatusOK {
		t.Fatalf("expected 200 once token fresh and healthz healthy, got %d: %s", wakeRec3.Code, wakeRec3.Body.String())
	}
}

// Fleet persists the replay start before preparation. Its transition reaper
// can take over with a new epoch while retaining the same outstanding window.
func TestSleepLifecycleFleetRecoveryAfterRestart(t *testing.T) {
	first, call := newSleepRetryHandler(t)
	first.cronReconcileErr = errors.New("cron unavailable")
	call(PostWakePath, 21, false, http.StatusServiceUnavailable)

	restored, retry := newSleepRetryHandler(t)
	retry(PostWakePath, 22, false, http.StatusOK)
	if len(restored.mmResumeParams) != 1 || restored.mmResumeParams[0].SinceMs != first.wakeSince || restored.mmResumeParams[0].LastSeenPostByChannel["channel"] != first.wakeCursor || !slices.Equal(first.cronCalls, restored.cronCalls) || len(restored.cronCalls) != 1 {
		t.Fatalf("fresh supervisor lost the Fleet replay interval: %+v, %v", restored.mmResumeParams, restored.cronCalls)
	}
}

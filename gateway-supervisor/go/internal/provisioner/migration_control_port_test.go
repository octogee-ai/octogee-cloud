package provisioner

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type controlRPC struct {
	GatewayRPCClient
	mu           sync.Mutex
	configErr    error
	schedulerErr error
	undrained    bool
	activeErr    error
	onPoll       func()
	activePolls  map[string]int
	events       []string
	scheduler    []map[string]any
	chat         *chatProcess
	unconfigured string
}

func (r *controlRPC) record(event string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
}

func (r *controlRPC) recorded() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

func (r *controlRPC) ConfigGet(context.Context) (ConfigGetResult, error) {
	if r.configErr != nil {
		return ConfigGetResult{}, r.configErr
	}
	accounts := map[string]any{"chris-coach": map[string]any{}, "chris-proj-web": map[string]any{}, "dana-coach": map[string]any{}}
	delete(accounts, r.unconfigured)
	return ConfigGetResult{ConfigRevisionHash: "r1", AppliedConfigHash: "r1", Config: map[string]any{"channels": map[string]any{"mattermost": map[string]any{"accounts": accounts}}}}, nil
}

func (r *controlRPC) ActiveSessions(_ context.Context, agentID string) ([]GatewaySessionSummary, error) {
	if r.onPoll != nil {
		r.onPoll()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.activeErr != nil {
		return nil, r.activeErr
	}
	if r.activePolls[agentID] == 0 {
		return []GatewaySessionSummary{}, nil
	}
	r.activePolls[agentID]--
	return []GatewaySessionSummary{{Key: "agent:" + agentID + ":mattermost:group:room", AgentID: agentID, HasActiveRun: true}}, nil
}

func (r *controlRPC) ChannelsStop(ctx context.Context, channel, account string) error {
	r.record("stop " + channel + ":" + account)
	if r.chat != nil {
		return r.chat.stop(ctx, account)
	}
	return nil
}

func (r *controlRPC) ChannelsStart(_ context.Context, channel, account string) (bool, error) {
	r.record("start " + channel + ":" + account)
	if r.chat != nil {
		if err := r.chat.start(account); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (r *controlRPC) SchedulerMigration(_ context.Context, params map[string]any) (map[string]any, error) {
	r.mu.Lock()
	r.scheduler = append(r.scheduler, params)
	r.events = append(r.events, "scheduler "+jobText(params, "phase"))
	r.mu.Unlock()
	if r.schedulerErr != nil {
		return nil, r.schedulerErr
	}
	return map[string]any{"operationId": params["operationId"], "phase": params["phase"], "agentIds": []any{"octogee-chris-coach"}, "drained": !r.undrained}, nil
}

type controlHarness struct {
	t       *testing.T
	key     ed25519.PrivateKey
	dir     string
	env     map[string]string
	rpc     *controlRPC
	state   *MigrationHTTPState
	handler http.Handler
	mu      sync.Mutex
	voice   []map[string]string
	onVoice func()
	logs    []string
	servers []*httptest.Server
}

// inBubble runs body on a fake clock. The servers started outside the bubble, and
// a connection kept open to one would hold the clock still.
func (h *controlHarness) inBubble(body func()) {
	h.t.Helper()
	for _, srv := range h.servers {
		srv.Config.SetKeepAlivesEnabled(false)
	}
	outer := h.t
	defer func() { h.t = outer }()
	synctest.Test(outer, func(t *testing.T) {
		h.t = t
		body()
	})
}

func newControlHarness(t *testing.T) *controlHarness {
	t.Helper()
	pub, key := testEd25519Pair(t)
	h := &controlHarness{t: t, key: key, dir: t.TempDir(), rpc: &controlRPC{}}
	voice := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		h.mu.Lock()
		h.voice = append(h.voice, body)
		h.mu.Unlock()
		h.rpc.record("voice " + body["phase"])
		if h.onVoice != nil {
			h.onVoice()
		}
		_, _ = w.Write([]byte(`{"activeCalls":0}`))
	}))
	t.Cleanup(voice.Close)
	h.servers = append(h.servers, voice)
	h.env = map[string]string{"GATEWAY_EDGE_INTERNAL_URL": voice.URL, "OPENCLAW_GATEWAY_TOKEN": "gateway-token"}
	lookup := func(k string) string { return h.env[k] }
	logFn := func(line string) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.logs = append(h.logs, line)
	}
	h.state = NewMigrationHTTPState("gw-a", pub, h.dir, nil, h.rpc, NewRuntimeTracker(), nil, nil, nil, nil, nil, lookup, logFn)
	h.handler = NewHTTPHandler(ServerOptions{GatewayID: "gw-a", PublicKey: pub, LookupEnv: lookup, Migration: h.state})
	return h
}

func (h *controlHarness) withSharedLifecycle(broker http.HandlerFunc) {
	srv := httptest.NewServer(broker)
	h.t.Cleanup(srv.Close)
	h.servers = append(h.servers, srv)
	h.env["GITEA_ADMIN_BROKER_URL"] = srv.URL
	h.env["OCTOGEE_API_SA_TOKEN_PATH"] = filepath.Join(h.dir, "no-projected-token")
	h.state.Lifecycle = NewLifecycleService("gw-a", "shared", h.dir, false, "", nil, h.rpc, h.state.Runtime, h.state.LookupEnv, h.state.Log)
}

func (h *controlHarness) sign(path, jobID, raw string, at time.Time) string {
	return SignFleetHTTPRequest(h.key, FleetHTTPRequest{Method: http.MethodPost, Path: path, JobID: jobID, RawBody: raw}, at.UnixMilli())
}

func (h *controlHarness) post(path, raw, signature string) (int, map[string]any) {
	h.t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(raw))
	req.Header.Set("content-type", "application/json")
	if signature != "" {
		req.Header.Set(SignatureHeader, signature)
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return rec.Code, body
}

func (h *controlHarness) signed(route string, body map[string]any) (int, map[string]any) {
	h.t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		h.t.Fatal(err)
	}
	path := "/" + route + "/gw-a"
	id, _ := body["migrationId"].(string)
	return h.post(path, string(raw), h.sign(path, GatewayScopedJobID(id, "gw-a"), string(raw), time.Now()))
}

func (h *controlHarness) voiceCalls() []map[string]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.voice)
}

func (h *controlHarness) loggedLines() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.logs)
}

func (h *controlHarness) write(rel, contents string) {
	h.t.Helper()
	path := filepath.Join(h.dir, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func (h *controlHarness) exists(rel string) bool {
	_, err := os.Lstat(filepath.Join(h.dir, rel))
	return err == nil
}

func sameJSON(t *testing.T, got map[string]any, want string) bool {
	t.Helper()
	var expected map[string]any
	if err := json.Unmarshal([]byte(want), &expected); err != nil {
		t.Fatal(err)
	}
	return reflect.DeepEqual(got, expected)
}

var ordinaryMigrationRoutes = []string{
	"quiesce", "flush", "verify", "restore", "unmount", "export-paths", "prepare-import", "activate-import",
	"migration-progress", "resume", "scheduler", "scheduler-ready", "schedules", "target-import-hold",
}

func TestMigrationRoutesRefuseASignatureThatDoesNotCoverThisRequest(t *testing.T) {
	raw := `{"migrationId":"mig-1","slug":"chris","timeoutMs":5000,"reason":"idle","mode":"pre","phase":"hold","source":"gw-old","status":"done","op":"snapshot","uid":"uid-chris","snapshot":{}}`
	for _, route := range ordinaryMigrationRoutes {
		path := "/" + route + "/gw-a"
		cases := []struct {
			name      string
			signature func(h *controlHarness) string
		}{
			{"malformed", func(*controlHarness) string { return "deadbeef" }},
			{"older than the freshness window", func(h *controlHarness) string {
				return h.sign(path, "mig-1@gw-a", raw, time.Now().Add(-61*time.Second))
			}},
			{"minted for a sibling gateway", func(h *controlHarness) string { return h.sign(path, "mig-1@gw-b", raw, time.Now()) }},
			{"minted for another body", func(h *controlHarness) string {
				return h.sign(path, "mig-1@gw-a", strings.Replace(raw, "chris", "dana", 1), time.Now())
			}},
		}
		if route != "quiesce" {
			cases = append(cases, struct {
				name      string
				signature func(h *controlHarness) string
			}{"replayed from the quiesce route", func(h *controlHarness) string {
				return h.sign("/quiesce/gw-a", "mig-1@gw-a", raw, time.Now())
			}})
		}
		for _, tc := range cases {
			t.Run(route+" "+tc.name, func(t *testing.T) {
				h := newControlHarness(t)
				called := false
				h.state.FlushLocalState = func(context.Context, string, string, string) (map[string]any, error) {
					called = true
					return map[string]any{"ok": true}, nil
				}
				status, body := h.post(path, raw, tc.signature(h))
				if status != http.StatusUnauthorized || !sameJSON(t, body, `{"error":"invalid signature"}`) {
					t.Fatalf("%d %v", status, body)
				}
				if called || len(h.rpc.recorded()) != 0 || len(h.voiceCalls()) != 0 {
					t.Fatalf("effects after refusal: flush=%v rpc=%v voice=%v", called, h.rpc.recorded(), h.voiceCalls())
				}
			})
		}
	}
}

func TestQuiesceRejectsAMalformedRequestBeforeAnyEffect(t *testing.T) {
	for _, tc := range []struct {
		name, raw, jobID, want string
	}{
		{"invalid JSON", `{not json`, "x@gw-a", `{"error":"invalid JSON body"}`},
		{"missing migration and user", `{}`, "x@gw-a", `{"error":"missing migrationId/slug"}`},
		{"user outside the slug grammar", `{"migrationId":"m","slug":"../etc"}`, "m@gw-a", `{"error":"invalid slug"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newControlHarness(t)
			status, body := h.post("/quiesce/gw-a", tc.raw, h.sign("/quiesce/gw-a", tc.jobID, tc.raw, time.Now()))
			if status != http.StatusBadRequest || !sameJSON(t, body, tc.want) {
				t.Fatalf("%d %v", status, body)
			}
			if len(h.rpc.recorded()) != 0 {
				t.Fatalf("effects %v", h.rpc.recorded())
			}
		})
	}
}

func TestQuiesceHoldsVoiceThenStopsOnlyTheUsersChannels(t *testing.T) {
	h := newControlHarness(t)
	status, body := h.signed("quiesce", map[string]any{"migrationId": "mig-1", "slug": "chris", "timeoutMs": 5000})
	if status != http.StatusOK || !sameJSON(t, body, `{"migrationId":"mig-1","slug":"chris","drained":true,"runningCount":0}`) {
		t.Fatalf("%d %v", status, body)
	}
	if got := h.rpc.recorded(); !slices.Equal(got[:1], []string{"voice hold"}) || !slices.Equal(slices.Sorted(slices.Values(got[1:])), []string{"stop mattermost:chris-coach", "stop mattermost:chris-proj-web"}) {
		t.Fatalf("events %v", got)
	}
	if v := h.voiceCalls(); len(v) != 1 || v[0]["slug"] != "chris" || v[0]["operationId"] != "mig-1" {
		t.Fatalf("voice %v", v)
	}
}

func TestQuiesceWaitsForALiveReplyBeforeStoppingChannels(t *testing.T) {
	const project = "octogee-chris-proj-web-coach"
	stops := func(h *controlHarness) int {
		n := 0
		for _, event := range h.rpc.recorded() {
			if strings.HasPrefix(event, "stop ") {
				n++
			}
		}
		return n
	}
	setup := func(t *testing.T) *controlHarness {
		h := newControlHarness(t)
		if err := os.MkdirAll(filepath.Join(h.dir, "agents", project), 0700); err != nil {
			t.Fatal(err)
		}
		return h
	}

	t.Run("resume cannot overtake the last idle poll", func(t *testing.T) {
		h := setup(t)
		h.withSharedLifecycle(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"username":"chris","token":"fixture","authorizationHeader":"Bearer fixture","remoteBaseUrl":"https://git.example.test","expiresAt":4102444800000}`))
		})
		env := map[string]any{"migrationId": "mig-1", "slug": "chris", "timeoutMs": 5000}
		resumeStatus := 0
		h.rpc.onPoll = sync.OnceFunc(func() {
			resumeStatus, _ = h.signed("resume", env)
			if !h.state.tryLockSlug("other") {
				t.Error("unrelated user blocked")
			} else {
				h.state.unlockSlug("other")
			}
		})
		if status, _ := h.signed("quiesce", env); status != 200 || resumeStatus != 409 || stops(h) != 2 {
			t.Fatal(status, resumeStatus, h.rpc.recorded())
		}
		if status, body := h.signed("resume", env); status != 200 {
			t.Fatal("resume after quiesce", status, body)
		}
	})

	t.Run("a reply that outlasts the window leaves the channels running", func(t *testing.T) {
		h := setup(t)
		h.rpc.activePolls = map[string]int{project: 1000}
		status, body := h.signed("quiesce", map[string]any{"migrationId": "mig-1", "slug": "chris", "timeoutMs": 20})
		if status != http.StatusOK || !sameJSON(t, body, `{"migrationId":"mig-1","slug":"chris","drained":false,"runningCount":1}`) {
			t.Fatalf("%d %v", status, body)
		}
		if stops(h) != 0 {
			t.Fatalf("stopped a replying user: %v", h.rpc.recorded())
		}
	})

	t.Run("a reply that finishes inside the window drains", func(t *testing.T) {
		h := setup(t)
		h.rpc.activePolls = map[string]int{project: 1}
		h.inBubble(func() {
			status, body := h.signed("quiesce", map[string]any{"migrationId": "mig-1", "slug": "chris", "timeoutMs": 5000})
			if status != http.StatusOK || body["drained"] != true || h.rpc.activePolls[project] != 0 {
				h.t.Fatalf("%d %v %v", status, body, h.rpc.activePolls)
			}
			if stops(h) != 2 {
				h.t.Fatalf("events %v", h.rpc.recorded())
			}
		})
	})

	t.Run("an unreadable gateway is not idle", func(t *testing.T) {
		h := setup(t)
		h.rpc.activeErr = errors.New("gateway unreachable")
		status, body := h.signed("quiesce", map[string]any{"migrationId": "mig-1", "slug": "chris", "timeoutMs": 20})
		if status != http.StatusInternalServerError || stops(h) != 0 {
			t.Fatalf("%d %v %v", status, body, h.rpc.recorded())
		}
	})
}

func TestQuiesceHoldsTheSchedulerOnlyForASchedulerHandoff(t *testing.T) {
	t.Run("a scheduler handoff holds under its own identity, partial scope included", func(t *testing.T) {
		h := newControlHarness(t)
		status, _ := h.signed("quiesce", map[string]any{"migrationId": "mig-1", "slug": "chris", "timeoutMs": 5000, "schedulerHandoff": true, "schedulerMigrationId": "mig-1:scheduler:1", "retainNonportable": true})
		if status != http.StatusOK || len(h.rpc.scheduler) != 1 {
			t.Fatalf("%d %v", status, h.rpc.scheduler)
		}
		p := h.rpc.scheduler[0]
		if p["operationId"] != "mig-1:scheduler:1" || p["phase"] != "hold" || p["retainNonportable"] != true {
			t.Fatalf("params %v", p)
		}
		if got := h.rpc.recorded(); got[1] != "scheduler hold" || !strings.HasPrefix(got[2], "stop ") {
			t.Fatalf("scheduler not held before channels stopped: %v", got)
		}
	})
	t.Run("the partial flag alone touches no scheduler", func(t *testing.T) {
		h := newControlHarness(t)
		status, _ := h.signed("quiesce", map[string]any{"migrationId": "mig-1", "slug": "chris", "timeoutMs": 5000, "retainNonportable": true})
		if status != http.StatusOK || len(h.rpc.scheduler) != 0 {
			t.Fatalf("%d %v", status, h.rpc.scheduler)
		}
	})
	t.Run("a scheduler that does not drain keeps the channels running", func(t *testing.T) {
		h := newControlHarness(t)
		h.rpc.undrained = true
		status, body := h.signed("quiesce", map[string]any{"migrationId": "mig-1", "slug": "chris", "timeoutMs": 5000, "schedulerHandoff": true})
		if status != http.StatusConflict || body["error"] != "scheduler hold failed" || body["retryable"] != true {
			t.Fatalf("%d %v", status, body)
		}
		for _, e := range h.rpc.recorded() {
			if strings.HasPrefix(e, "stop ") {
				t.Fatalf("channels stopped: %v", h.rpc.recorded())
			}
		}
	})
}

func TestFlushRunsOnlyTheConfiguredFlushUnderTheSignedEnvelope(t *testing.T) {
	commit := strings.Repeat("a", 40)
	type call struct{ slug, reason, commit string }
	for _, tc := range []struct {
		name       string
		body       map[string]any
		unset      bool
		result     map[string]any
		err        error
		wantStatus int
		wantBody   string
		wantCall   *call
	}{
		{name: "no flush configured", body: map[string]any{}, unset: true, wantStatus: 501, wantBody: `{"error":"flush not configured"}`},
		{name: "an idle flush", body: map[string]any{"reason": "idle"}, result: map[string]any{"ok": true, "durationMs": 12, "steps": []any{map[string]any{"name": "customer-files", "status": "done", "durationMs": 10}}},
			wantStatus: 200, wantBody: `{"migrationId":"mig-1","slug":"chris","ok":true,"durationMs":12,"steps":[{"name":"customer-files","status":"done","durationMs":10}]}`, wantCall: &call{"chris", "idle", ""}},
		{name: "a convergence flush carries the signed source checkpoint", body: map[string]any{"reason": "migration-converge", "expectedSystemConfigCommit": commit}, result: map[string]any{"ok": true, "systemConfigCommit": strings.Repeat("b", 40)},
			wantStatus: 200, wantCall: &call{"chris", "migration-converge", commit}},
		{name: "a convergence flush without a checkpoint", body: map[string]any{"reason": "migration-converge"}, wantStatus: 400, wantBody: `{"error":"invalid expectedSystemConfigCommit"}`},
		{name: "a convergence flush with a checkpoint that is not a commit", body: map[string]any{"reason": "migration-converge", "expectedSystemConfigCommit": "not-a-sha"}, wantStatus: 400, wantBody: `{"error":"invalid expectedSystemConfigCommit"}`},
		{name: "a checkpoint outside convergence", body: map[string]any{"reason": "idle", "expectedSystemConfigCommit": commit}, wantStatus: 400, wantBody: `{"error":"unexpected expectedSystemConfigCommit"}`},
		{name: "a flush that fails", body: map[string]any{"reason": "migration-converge", "expectedSystemConfigCommit": commit}, err: errors.New("durable checkpoint unavailable"),
			wantStatus: 500, wantBody: `{"error":"flush failed","message":"durable checkpoint unavailable"}`, wantCall: &call{"chris", "migration-converge", commit}},
		{name: "a flush step that fails", body: map[string]any{"reason": "migration-converge", "expectedSystemConfigCommit": commit}, result: map[string]any{"ok": false, "steps": []any{map[string]any{"name": "system-config", "status": "failed", "error": "writer-lock-busy"}}},
			wantStatus: 500, wantBody: `{"migrationId":"mig-1","slug":"chris","ok":false,"steps":[{"name":"system-config","status":"failed","error":"writer-lock-busy"}]}`, wantCall: &call{"chris", "migration-converge", commit}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newControlHarness(t)
			var calls []call
			if !tc.unset {
				h.state.FlushLocalState = func(_ context.Context, slug, reason, commit string) (map[string]any, error) {
					calls = append(calls, call{slug, reason, commit})
					return tc.result, tc.err
				}
			}
			body := map[string]any{"migrationId": "mig-1", "slug": "chris"}
			for k, v := range tc.body {
				body[k] = v
			}
			status, got := h.signed("flush", body)
			if status != tc.wantStatus || tc.wantBody != "" && !sameJSON(t, got, tc.wantBody) {
				t.Fatalf("%d %v", status, got)
			}
			if tc.wantCall == nil && len(calls) != 0 || tc.wantCall != nil && (len(calls) != 1 || calls[0] != *tc.wantCall) {
				t.Fatalf("calls %v", calls)
			}
		})
	}
}

func TestVerifyReadsReadinessFromTheMountAlone(t *testing.T) {
	wired := `{"agents":{"list":[{"id":"octogee-chris-coach"}]},"channels":{"mattermost":{"accounts":{"chris-coach":{}}}},"bindings":[{"agentId":"octogee-chris-coach","match":{"channel":"mattermost","accountId":"chris-coach"}}]}`
	for _, tc := range []struct {
		name   string
		marked bool
		want   int
		ready  bool
	}{{"a mounted user is ready", true, 200, true}, {"a user without the mount marker is not", false, 409, false}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newControlHarness(t)
			h.write("openclaw.json", wired)
			if err := os.MkdirAll(filepath.Join(h.dir, "customers", "chris"), 0o700); err != nil {
				t.Fatal(err)
			}
			if tc.marked {
				if err := WriteMountedMarker(filepath.Join(h.dir, "customers"), "chris"); err != nil {
					t.Fatal(err)
				}
			}
			status, body := h.signed("verify", map[string]any{"migrationId": "mig-before-cutover", "slug": "chris"})
			checks := map[string]any{"customerDir": true, "coachWired": true, "mountMarked": tc.marked}
			if status != tc.want || body["ready"] != tc.ready || !reflect.DeepEqual(body["checks"], checks) {
				t.Fatalf("%d %v", status, body)
			}
		})
	}
}

func TestRestoreRefusesASnapshotThatDoesNotMatchTheSignedBody(t *testing.T) {
	snapshot := func(overrides map[string]any) map[string]any {
		s := map[string]any{"uid": "uid-chris", "slug": "chris", "contextTemplateKey": "default", "planInputs": map[string]any{"tier": "basic"}, "persona": map[string]any{"vibe": "garage"}, "gatewayId": "gw-a", "status": "complete"}
		for k, v := range overrides {
			s[k] = v
		}
		return s
	}
	for _, tc := range []struct {
		name     string
		uid      string
		snapshot any
		want     int
	}{
		{"a matching snapshot", "uid-chris", snapshot(nil), 200},
		{"another user's slug", "uid-chris", snapshot(map[string]any{"slug": "mallory"}), 400},
		{"another user's uid", "uid-chris", snapshot(map[string]any{"uid": "uid-mallory"}), 400},
		{"a uid the signed body does not name", "uid-dana", snapshot(nil), 400},
		{"no snapshot", "uid-chris", nil, 400},
		{"a snapshot that is not an object", "uid-chris", "chris", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newControlHarness(t)
			status, body := h.signed("restore", map[string]any{"migrationId": "mig-1", "slug": "chris", "uid": tc.uid, "snapshot": tc.snapshot})
			if status != tc.want || tc.want == 400 && !sameJSON(t, body, `{"error":"snapshot mismatch"}`) {
				t.Fatalf("%d %v", status, body)
			}
		})
	}
}

func TestUnmountWithoutATransferInProgressRemovesNothing(t *testing.T) {
	h := newControlHarness(t)
	h.write("customers/chris/notes.md", "kept")
	if err := WriteMountedMarker(filepath.Join(h.dir, "customers"), "chris"); err != nil {
		t.Fatal(err)
	}
	status, body := h.signed("unmount", map[string]any{"migrationId": "mig-1", "slug": "chris"})
	if status != http.StatusConflict || !sameJSON(t, body, `{"error":"migration import busy or held"}`) {
		t.Fatalf("%d %v", status, body)
	}
	if !h.exists("customers/chris/notes.md") || !HasMountedMarker(filepath.Join(h.dir, "customers"), "chris") || len(h.rpc.recorded()) != 0 {
		t.Fatalf("unmount had effects: %v", h.rpc.recorded())
	}
}

func TestExportPathsNameOnlyTheUsersStateForTheTransferMode(t *testing.T) {
	sources := func(body map[string]any) []string {
		var out []string
		for _, s := range body["sources"].([]any) {
			out = append(out, asMap(s)["path"].(string))
		}
		return out
	}
	for _, tc := range []struct {
		mode string
		want []string
	}{
		{"keys", []string{"customer-keys/chris"}},
		{"pre", []string{"customers/chris", "git-metadata/chris", "agents/octogee-chris-coach", "agents/octogee-chris-proj-web-coach", "memory/octogee-chris-coach.sqlite"}},
		{"final", []string{"customers/chris", "git-metadata/chris", "agents/octogee-chris-coach", "agents/octogee-chris-proj-web-coach", "memory/octogee-chris-coach.sqlite"}},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			h := newControlHarness(t)
			for _, rel := range []string{"customers/chris/a", "customers/dana/a", "customers/chrisx/a", "customer-keys/chris/k", "customer-keys/dana/k", "git-metadata/chris/projects/app.git/index", "git-metadata/dana/index",
				"agents/octogee-chris-coach/a", "agents/octogee-chris-proj-web-coach/a", "agents/octogee-dana-coach/a", "agents/discord-helper/a", "memory/octogee-chris-coach.sqlite", "memory/discord-helper.sqlite", "memory/octogee-dana-coach.sqlite"} {
				h.write(rel, "x")
			}
			status, body := h.signed("export-paths", map[string]any{"migrationId": "mig-1", "slug": "chris", "mode": tc.mode})
			if status != 200 || body["migrationId"] != "mig-1" || body["slug"] != "chris" || !slices.Equal(sources(body), tc.want) {
				t.Fatalf("%d %v", status, body)
			}
			for _, s := range body["sources"].([]any) {
				if asMap(s)["cwd"] != h.dir {
					t.Fatalf("cwd %v", s)
				}
			}
		})
	}
	t.Run("an unknown mode", func(t *testing.T) {
		h := newControlHarness(t)
		h.write("customers/chris/a", "x")
		status, body := h.signed("export-paths", map[string]any{"migrationId": "mig-1", "slug": "chris", "mode": "bogus"})
		if status != 400 || !sameJSON(t, body, `{"error":"invalid migration mode"}`) {
			t.Fatalf("%d %v", status, body)
		}
	})
}

func TestPrepareImportChecksTheModeAndPinsOnlyAStateImport(t *testing.T) {
	pin := filepath.Join("customers", "chris", MigratingInPinFile)
	for _, tc := range []struct {
		name    string
		mode    any
		want    int
		pinned  bool
		created string
	}{
		{"no mode", nil, 400, false, ""},
		{"an unknown mode", "default", 400, false, ""},
		{"a key import", "keys", 200, false, "customer-keys/chris"},
		{"a state import", "pre", 200, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newControlHarness(t)
			body := map[string]any{"migrationId": "mig-1", "slug": "chris"}
			if tc.mode != nil {
				body["mode"] = tc.mode
			}
			status, got := h.signed("prepare-import", body)
			if status != tc.want || tc.want == 400 && !sameJSON(t, got, `{"error":"invalid migration mode"}`) || tc.want == 200 && !sameJSON(t, got, `{"migrationId":"mig-1","slug":"chris","imported":true}`) {
				t.Fatalf("%d %v", status, got)
			}
			if h.exists(pin) != tc.pinned || tc.created != "" && !h.exists(tc.created) {
				t.Fatalf("pinned=%v created=%v", h.exists(pin), tc.created)
			}
			if tc.want == 400 && h.exists("customer-keys") {
				t.Fatal("prepared before the mode was checked")
			}
		})
	}
}

func TestMigrationProgressLogsWellFormedProgressOnly(t *testing.T) {
	for _, tc := range []struct {
		name   string
		extra  map[string]any
		want   int
		logged string
	}{
		{"a rollback phase", map[string]any{"phase": "rollback:unmount-target", "status": "running"}, 200, "Migration rollback:unmount-target slug=chris status=running source=gw-old"},
		{"running", map[string]any{"status": "running"}, 200, "Migration quiesce-source slug=chris status=running source=gw-old"},
		{"pending", map[string]any{"status": "pending"}, 200, "Migration quiesce-source slug=chris status=pending source=gw-old"},
		{"done", map[string]any{"status": "done"}, 200, "Migration quiesce-source slug=chris status=done source=gw-old"},
		{"failed", map[string]any{"status": "failed"}, 200, "Migration quiesce-source slug=chris status=failed source=gw-old"},
		{"an unknown status", map[string]any{"status": "green"}, 400, ""},
		{"no phase", map[string]any{"phase": ""}, 400, ""},
		{"no source", map[string]any{"source": ""}, 400, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newControlHarness(t)
			body := map[string]any{"migrationId": "mig-1", "slug": "chris", "source": "gw-old", "phase": "quiesce-source", "status": "done", "elapsedMs": 123}
			for k, v := range tc.extra {
				body[k] = v
			}
			status, got := h.signed("migration-progress", body)
			if status != tc.want || tc.want == 200 && !sameJSON(t, got, `{"ok":true}`) || tc.want == 400 && !sameJSON(t, got, `{"error":"invalid migration progress"}`) {
				t.Fatalf("%d %v", status, got)
			}
			if logs := h.loggedLines(); tc.logged != "" && !slices.Contains(logs, tc.logged) || tc.logged == "" && slices.ContainsFunc(logs, func(l string) bool { return strings.HasPrefix(l, "Migration ") }) {
				t.Fatalf("logs %q", logs)
			}
		})
	}
}

func TestSchedulerReadinessComesFromAConnectedGatewayRPC(t *testing.T) {
	h := newControlHarness(t)
	if status, body := h.signed("scheduler-ready", map[string]any{"migrationId": "m1", "slug": "chris"}); status != 200 || !sameJSON(t, body, `{"ready":true}`) || len(h.rpc.scheduler) != 0 {
		t.Fatalf("%d %v %v", status, body, h.rpc.scheduler)
	}
	h.rpc.configErr = errors.New("OpenClaw workspace identities are not initialized for this boot")
	if status, body := h.signed("scheduler-ready", map[string]any{"migrationId": "m1", "slug": "chris"}); status != 500 || !sameJSON(t, body, `{"error":"scheduler readiness failed","message":"OpenClaw workspace identities are not initialized for this boot"}`) {
		t.Fatalf("%d %v", status, body)
	}
}

func TestSchedulerCommandsRunUnderTheSignedHandoffIdentity(t *testing.T) {
	base := func(extra map[string]any) map[string]any {
		body := map[string]any{"migrationId": "handoff-1", "slug": "chris", "phase": "hold"}
		for k, v := range extra {
			body[k] = v
		}
		return body
	}
	t.Run("hold", func(t *testing.T) {
		h := newControlHarness(t)
		status, body := h.signed("scheduler", base(nil))
		if status != 200 || !sameJSON(t, body, `{"operationId":"handoff-1","phase":"hold","agentIds":["octogee-chris-coach"],"drained":true}`) || len(h.rpc.scheduler) != 1 || h.rpc.scheduler[0]["operationId"] != "handoff-1" {
			t.Fatalf("%d %v %v", status, body, h.rpc.scheduler)
		}
	})
	for _, requester := range []any{"shared-operator", nil} {
		t.Run("a partial export forwards the destination requester", func(t *testing.T) {
			h := newControlHarness(t)
			status, _ := h.signed("scheduler", base(map[string]any{"phase": "export", "retainNonportable": true, "targetRequesterProfileId": requester}))
			p := h.rpc.scheduler
			if status != 200 || len(p) != 1 || p[0]["phase"] != "export" || p[0]["retainNonportable"] != true || p[0]["targetRequesterProfileId"] != requester {
				t.Fatalf("%d %v", status, p)
			}
		})
	}
	t.Run("the staging requester probe forwards only its identity", func(t *testing.T) {
		h := newControlHarness(t)
		status, _ := h.signed("scheduler", base(map[string]any{"phase": "stage-requester"}))
		if status != 200 || len(h.rpc.scheduler) != 1 || !reflect.DeepEqual(h.rpc.scheduler[0], map[string]any{"operationId": "handoff-1", "phase": "stage-requester"}) {
			t.Fatalf("%d %v", status, h.rpc.scheduler)
		}
	})
	t.Run("a scheduler still draining is not ready", func(t *testing.T) {
		h := newControlHarness(t)
		h.rpc.undrained = true
		if status, _ := h.signed("scheduler", base(nil)); status != http.StatusConflict {
			t.Fatal(status)
		}
	})
	for _, invalid := range []map[string]any{
		{"resolveAgentScope": true},
		{"phase": "export", "resolveAgentScope": false},
		{"phase": "export", "resolveAgentScope": true, "agentIds": []any{"octogee-chris-coach"}},
		{"retainNonportable": "yes"},
		{"phase": "retire", "retainNonportable": true},
		{"phase": "stage", "agentIds": []any{"octogee-chris-coach"}},
	} {
		t.Run("refuses before the runtime", func(t *testing.T) {
			h := newControlHarness(t)
			status, body := h.signed("scheduler", base(invalid))
			if status != 400 || !sameJSON(t, body, `{"error":"invalid scheduler migration request"}`) || len(h.rpc.scheduler) != 0 {
				t.Fatalf("%v: %d %v", invalid, status, body)
			}
		})
	}
	for _, tc := range []struct {
		err       error
		retryable bool
	}{
		{&OpenclawWireError{Code: "connect-failed", Message: "socket closed before cron.migration response"}, true},
		{&OpenclawWireError{Code: "timeout", Message: "cron.migration response timed out after 30000ms"}, true},
		{&OpenclawWireError{Code: "rpc-error", Message: "Cron migration snapshot contains unsettled runs"}, true},
		{&OpenclawWireError{Code: "rpc-error", Message: "Cron migration requires an explicit owner for legacy default-agent jobs"}, false},
		{schedulerRefusal("Cannot hold scheduler for chris: no user agents"), false},
		{errors.New("ENOENT: no such file or directory, open '/home/node/.openclaw/openclaw.json'"), true},
	} {
		t.Run("says whether a failure may yet succeed: "+tc.err.Error(), func(t *testing.T) {
			h := newControlHarness(t)
			h.rpc.schedulerErr = tc.err
			status, body := h.signed("scheduler", base(nil))
			if status != 500 || body["error"] != "scheduler migration failed" || body["message"] != tc.err.Error() || body["retryable"] != tc.retryable {
				t.Fatalf("%d %v", status, body)
			}
		})
	}
}

func TestResumeRefreshesSourceControlBeforeAnyResumeEffect(t *testing.T) {
	token := `{"username":"chris","token":"t","authorizationHeader":"Bearer t","remoteBaseUrl":"https://git.example.test","expiresAt":4102444800000}`
	t.Run("a source resumes its own channels and voice and reports nothing", func(t *testing.T) {
		h := newControlHarness(t)
		h.withSharedLifecycle(func(w http.ResponseWriter, r *http.Request) {
			h.rpc.record("token " + r.URL.Path)
			_, _ = w.Write([]byte(token))
		})
		status, body := h.signed("resume", map[string]any{"migrationId": "mig-1", "slug": "chris"})
		if status != 200 || !sameJSON(t, body, `{"migrationId":"mig-1","slug":"chris","resumed":true}`) {
			t.Fatalf("%d %v", status, body)
		}
		got := h.rpc.recorded()
		if len(got) != 4 || got[0] != "token /internal/gitea/http-token" || got[3] != "voice resume" || !slices.Equal(slices.Sorted(slices.Values(got[1:3])), []string{"start mattermost:chris-coach", "start mattermost:chris-proj-web"}) {
			t.Fatalf("events %v", got)
		}
	})
	t.Run("a source control refusal stops the resume", func(t *testing.T) {
		h := newControlHarness(t)
		h.withSharedLifecycle(func(w http.ResponseWriter, r *http.Request) {
			h.rpc.record("token " + r.URL.Path)
			http.Error(w, "key reclaim denied", http.StatusForbidden)
		})
		status, body := h.signed("resume", map[string]any{"migrationId": "mig-1", "slug": "chris"})
		if status != 500 || !sameJSON(t, body, `{"error":"source control unavailable"}`) {
			t.Fatalf("%d %v", status, body)
		}
		if got := h.rpc.recorded(); !slices.Equal(got, []string{"token /internal/gitea/http-token"}) {
			t.Fatalf("events %v", got)
		}
	})
	t.Run("an unknown role is refused before any effect", func(t *testing.T) {
		h := newControlHarness(t)
		h.withSharedLifecycle(func(w http.ResponseWriter, r *http.Request) { h.rpc.record("token") })
		if status, body := h.signed("resume", map[string]any{"migrationId": "mig-1", "slug": "chris", "role": "owner"}); status != 400 || !sameJSON(t, body, `{"error":"invalid role"}`) || len(h.rpc.recorded()) != 0 {
			t.Fatalf("%d %v %v", status, body, h.rpc.recorded())
		}
	})
}
